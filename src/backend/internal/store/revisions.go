package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"lattix/shared"
)

const (
	RevisionStatusApplying          = "applying"
	RevisionStatusWaitingForAgent   = "waiting_for_agent"
	RevisionStatusActive            = "active"
	RevisionStatusActiveUnconfirmed = "active_unconfirmed"
	RevisionStatusActiveFailed      = "active_failed"
	RevisionStatusFailed            = "failed"
	RevisionStatusCancelled         = "cancelled"
)

const (
	RevisionTaskPending   = "pending"
	RevisionTaskQueued    = "queued"
	RevisionTaskAcked     = "acked"
	RevisionTaskFailed    = "failed"
	RevisionTaskAbandoned = "abandoned"
)

const (
	RevisionPieceService = "service"
	RevisionPieceForward = "forward"
	RevisionPiecePortal  = "portal"
	RevisionPieceBridge  = "bridge"
	RevisionPieceEntry   = "entry_endpoint"
)

type ChainRevisionHop struct {
	HopID            int64  `json:"hop_id"`
	ServerID         int64  `json:"server_id"`
	Role             string `json:"role"`
	Transport        string `json:"transport"`
	ForwardPort      int    `json:"forward_port"`
	Address          string `json:"address,omitempty"` // 所选公网地址引用（空 = 跟随服务器默认；消费时 ResolveServerAddress 实时解析回退）
	PortalPort       int    `json:"portal_port"`
	PortalPublicKey  string `json:"portal_public_key,omitempty"`
	PortalServerName string `json:"portal_server_name,omitempty"`
	TunnelUUID       string `json:"tunnel_uuid,omitempty"`
}

type ChainRevisionSnapshot struct {
	Name                   string             `json:"name"`
	ServiceNodeID          int64              `json:"service_node_id"`
	ServiceServerID        int64              `json:"service_server_id"`
	EndpointID             int64              `json:"endpoint_id,omitempty"`
	AwaitEntryEndpoint     bool               `json:"await_entry_endpoint,omitempty"` // Template sync waits for a newly selected entry listener.
	EntryEndpointStaged    bool               `json:"entry_endpoint_staged,omitempty"`
	ServiceEndpointID      int64              `json:"service_endpoint_id,omitempty"` // hy2 出口侧共享监听（P4）
	ServiceUUID            string             `json:"service_uuid,omitempty"`
	ServiceConfig          json.RawMessage    `json:"service_config"`
	ServiceRealized        json.RawMessage    `json:"service_realized,omitempty"`
	TrafficMultiplierMilli int                `json:"traffic_multiplier_milli"`
	Hops                   []ChainRevisionHop `json:"hops"`
	ApplyKeys              []string           `json:"apply_keys,omitempty"`
	// ServiceExternal 非空 = 未托管外部直链出口：无出口业务节点（ServiceNodeID=0），
	// 入口 Endpoint 的路由以该规格渲染外部协议 outbound，末位托管跳 forward 拨该节点。
	// 随修订冻结，编辑服务器链接不影响已发布数据面。
	ServiceExternal *shared.ExternalExit `json:"service_external,omitempty"`
	// TopologyEdit = 该修订来自建链/编辑（而非故障切换）：工作拓扑替换时才需要
	// 协调编排图（换跳清图/根不变保图），切换修订必须保留图。
	TopologyEdit bool `json:"topology_edit,omitempty"`
}

const (
	RollbackStatusInProgress = "in_progress"
	RollbackStatusCompleted  = "completed"
	RollbackStatusFailed     = "failed"
)

// ChainRollbackState 是失败 revision 的 Last-Known-Good 回滚持久状态。
type ChainRollbackState struct {
	Status             string   `json:"status"`
	TargetRevisionID   int64    `json:"target_revision_id"`
	Reason             string   `json:"reason,omitempty"`
	DirtyPieces        []string `json:"dirty_pieces,omitempty"`         // 新 revision 已下发且不属于已发布 revision 的脏 piece（入队清理）
	RestoredPieces     []string `json:"restored_pieces,omitempty"`      // 被新 revision 覆盖的已发布 piece（重新下发旧配置恢复）
	ResetPieces        []string `json:"reset_pieces,omitempty"`         // 需在 RetryChain 重新下发的 apply 任务
	EndpointID         int64    `json:"endpoint_id,omitempty"`          // 需要恢复路由的已发布入口端点
	ServiceEndpointID  int64    `json:"service_endpoint_id,omitempty"`  // 需要恢复路由的已发布 hy2 出口共享监听
	CleanupEndpointIDs []int64  `json:"cleanup_endpoint_ids,omitempty"` // 失败 revision 新增、需下线/移除路由的端点
	Error              string   `json:"error,omitempty"`
	UpdatedAt          string   `json:"updated_at,omitempty"`
}

// RevisionEdit is consumed by ReplaceWorkingChainTopology. A new revision,
// all planned tasks, the working topology and its graphs commit together.
type RevisionEdit struct {
	Tasks               []ChainRevisionTask
	GraphWrites         []HopGraphWrite
	SyncSeq             *int
	ExpectedDesiredID   int64
	ExpectedPublishedID int64
}

type ChainRevision struct {
	Edit        *RevisionEdit `json:"-"`
	ID          int64
	ChainID     int64
	RevisionNo  int
	Status      string
	Forced      bool
	Snapshot    ChainRevisionSnapshot
	Error       string
	CreatedAt   time.Time
	PublishedAt *time.Time
}

type ChainRevisionTask struct {
	ID         int64
	RevisionID int64
	TaskKey    string
	Phase      string
	Action     string
	Kind       string
	HopID      int64
	ServerID   int64
	Status     string
	CommandID  int64
	Error      string
}

type InitialChainHop struct {
	ServerID    int64
	Role        string
	Transport   string
	ForwardPort int
	Address     string // 所选公网地址引用（空 = 跟随服务器默认地址）
	TunnelUUID  string
}

type InitialChainDeployment struct {
	GraphWrites            []HopGraphWrite
	Name                   string
	ServiceServerID        int64
	ServiceProtocol        string
	ServicePort            *int
	ServiceConfig          json.RawMessage
	EndpointID             int64
	ServiceEndpointID      int64
	ServiceUUID            string
	TrafficMultiplierMilli int
	Hops                   []InitialChainHop
	// ServiceExternal 非空 = 外部直链出口：不建出口业务节点（node_id=0，
	// service_node_id=0，无 service piece），末位跳为外部服务器。
	ServiceExternal *shared.ExternalExit
}

type InitialChainDeploymentResult struct {
	ChainID    int64
	NodeID     int64
	RevisionID int64
	Hops       []ChainRevisionHop
	ApplyKeys  []string
}

// CreateInitialChainDeployment persists a new chain and its complete first
// deployment plan atomically. No scheduler-visible aggregate exists until all
// revision tasks have been stored successfully.
func (s *Store) CreateInitialChainDeployment(
	ctx context.Context,
	input InitialChainDeployment,
) (InitialChainDeploymentResult, error) {
	var out InitialChainDeploymentResult
	if len(input.Hops) == 0 {
		return out, errors.New("initial chain deployment requires at least one hop")
	}
	if input.Hops[len(input.Hops)-1].TunnelUUID != "" {
		return out, errors.New("initial chain exit hop cannot open a tunnel to a missing downstream hop")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return out, fmt.Errorf("begin initial chain deployment: %w", err)
	}
	defer tx.Rollback()

	if input.ServiceExternal == nil {
		nodeResult, err := tx.ExecContext(ctx,
			`INSERT INTO nodes (name, server_id, protocol, port, config_template) VALUES (?, ?, ?, ?, ?)`,
			input.Name, input.ServiceServerID, input.ServiceProtocol, input.ServicePort, string(input.ServiceConfig))
		if err != nil {
			return out, fmt.Errorf("insert initial chain service node: %w", err)
		}
		out.NodeID, err = nodeResult.LastInsertId()
		if err != nil {
			return out, fmt.Errorf("read initial chain service node id: %w", err)
		}
	}

	chainResult, err := tx.ExecContext(ctx,
		`INSERT INTO chains (name, service_node_id, endpoint_id, service_endpoint_id, service_uuid, traffic_multiplier_milli)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		input.Name, out.NodeID, input.EndpointID, input.ServiceEndpointID, input.ServiceUUID, input.TrafficMultiplierMilli)
	if err != nil {
		return out, fmt.Errorf("insert initial chain: %w", err)
	}
	out.ChainID, err = chainResult.LastInsertId()
	if err != nil {
		return out, fmt.Errorf("read initial chain id: %w", err)
	}

	out.Hops = make([]ChainRevisionHop, 0, len(input.Hops))
	for seq, hop := range input.Hops {
		nodeID := int64(0)
		if seq == len(input.Hops)-1 && input.ServiceExternal == nil {
			nodeID = out.NodeID
		}
		hopResult, err := tx.ExecContext(ctx,
			`INSERT INTO chain_hops (chain_id, seq, server_id, role, node_id, forward_port, address, tunnel_uuid)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			out.ChainID, seq, hop.ServerID, hop.Role, nodeID, hop.ForwardPort, hop.Address, hop.TunnelUUID)
		if err != nil {
			return out, fmt.Errorf("insert initial chain hop %d: %w", seq, err)
		}
		hopID, err := hopResult.LastInsertId()
		if err != nil {
			return out, fmt.Errorf("read initial chain hop %d id: %w", seq, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO chain_hop_identities (id, chain_id, server_id) VALUES (?, ?, ?)`,
			hopID, out.ChainID, hop.ServerID); err != nil {
			return out, fmt.Errorf("insert initial chain hop %d identity: %w", seq, err)
		}
		out.Hops = append(out.Hops, ChainRevisionHop{
			HopID: hopID, ServerID: hop.ServerID, Role: hop.Role, Transport: hop.Transport,
			ForwardPort: hop.ForwardPort, Address: hop.Address, TunnelUUID: hop.TunnelUUID,
		})
	}

	out.ApplyKeys = []string{}
	if input.ServiceExternal == nil && (input.EndpointID == 0 || len(out.Hops) > 1) {
		out.ApplyKeys = append(out.ApplyKeys, fmt.Sprintf("%s/%d", RevisionPieceService, out.NodeID))
	}
	// 入口终结 2 跳 hy2（P4 §3.2）：hop0 免 forward 管道，与 dispatch.materializeRevision
	// 同源（编辑路径 PlanRevision 与创建路径初始 ApplyKeys 必须一致，否则误重发）。
	skipEntryForward := len(out.Hops) == 2 && out.Hops[0].Transport == "hy2"
	for i, hop := range out.Hops {
		if i < len(out.Hops)-1 && !(i == 0 && skipEntryForward) {
			out.ApplyKeys = append(out.ApplyKeys, fmt.Sprintf("%s/%d", RevisionPieceForward, hop.HopID))
		}
		if hop.TunnelUUID != "" {
			out.ApplyKeys = append(out.ApplyKeys,
				fmt.Sprintf("%s/%d", RevisionPiecePortal, hop.HopID),
				fmt.Sprintf("%s/%d", RevisionPieceBridge, out.Hops[i+1].HopID))
		}
	}

	snapshot := ChainRevisionSnapshot{
		Name: input.Name, ServiceNodeID: out.NodeID, ServiceServerID: input.ServiceServerID,
		EndpointID: input.EndpointID, ServiceEndpointID: input.ServiceEndpointID, ServiceUUID: input.ServiceUUID,
		ServiceConfig: input.ServiceConfig, TrafficMultiplierMilli: input.TrafficMultiplierMilli,
		Hops: out.Hops, ApplyKeys: out.ApplyKeys, ServiceExternal: input.ServiceExternal,
	}
	rawSnapshot, err := json.Marshal(snapshot)
	if err != nil {
		return out, fmt.Errorf("encode initial chain revision: %w", err)
	}
	revisionResult, err := tx.ExecContext(ctx,
		`INSERT INTO chain_revisions (chain_id, revision_no, snapshot) VALUES (?, 1, ?)`,
		out.ChainID, string(rawSnapshot))
	if err != nil {
		return out, fmt.Errorf("insert initial chain revision: %w", err)
	}
	out.RevisionID, err = revisionResult.LastInsertId()
	if err != nil {
		return out, fmt.Errorf("read initial chain revision id: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE chains SET desired_revision_id=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		out.RevisionID, out.ChainID); err != nil {
		return out, fmt.Errorf("link initial chain revision: %w", err)
	}

	serverByHopID := make(map[int64]int64, len(out.Hops))
	for _, hop := range out.Hops {
		serverByHopID[hop.HopID] = hop.ServerID
	}
	for _, key := range out.ApplyKeys {
		kind, rawID, ok := strings.Cut(key, "/")
		if !ok {
			return out, fmt.Errorf("invalid initial chain task key %q", key)
		}
		pieceID, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil {
			return out, fmt.Errorf("invalid initial chain task key %q: %w", key, err)
		}
		var serverID int64
		switch kind {
		case RevisionPieceService:
			if pieceID != out.NodeID {
				return out, fmt.Errorf("initial chain service task %q has an invalid node", key)
			}
			serverID = input.ServiceServerID
		case RevisionPieceForward, RevisionPiecePortal, RevisionPieceBridge:
			var found bool
			serverID, found = serverByHopID[pieceID]
			if !found {
				return out, fmt.Errorf("initial chain task %q has no hop server", key)
			}
		default:
			return out, fmt.Errorf("initial chain task %q has an invalid kind", key)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chain_revision_tasks
			(revision_id, task_key, phase, action, kind, hop_id, server_id, status)
			VALUES (?, ?, 'apply', 'apply', ?, ?, ?, ?)`,
			out.RevisionID, key, kind, pieceID, serverID, RevisionTaskPending); err != nil {
			return out, fmt.Errorf("insert initial chain task %q: %w", key, err)
		}
	}

	if err := writeHopGraphsTx(ctx, tx, out.ChainID, input.GraphWrites); err != nil {
		return out, err
	}

	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit initial chain deployment: %w", err)
	}
	return out, nil
}

func (s *Store) CreateHopIdentity(ctx context.Context, chainID, serverID int64) (int64, error) {
	res, err := s.conn.ExecContext(ctx, `INSERT INTO chain_hop_identities (chain_id, server_id) VALUES (?, ?)`, chainID, serverID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) CreateChainRevision(ctx context.Context, chainID int64, snapshot ChainRevisionSnapshot) (*ChainRevision, error) {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := insertChainRevisionTx(ctx, tx, chainID, raw)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.ChainRevisionByID(ctx, id)
}

func insertChainRevisionTx(ctx context.Context, tx sqlTx, chainID int64, raw []byte) (int64, error) {
	var next int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision_no),0)+1 FROM chain_revisions WHERE chain_id=?`, chainID).Scan(&next); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO chain_revisions (chain_id, revision_no, snapshot) VALUES (?, ?, ?)`, chainID, next, string(raw))
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `UPDATE chains SET desired_revision_id=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, id, chainID); err != nil {
		return 0, err
	}
	return id, nil
}

func scanRevision(row interface{ Scan(...any) error }) (*ChainRevision, error) {
	var revision ChainRevision
	var forced int
	var snapshot string
	var published sql.NullTime
	if err := row.Scan(&revision.ID, &revision.ChainID, &revision.RevisionNo, &revision.Status, &forced,
		&snapshot, &revision.Error, &revision.CreatedAt, &published); err != nil {
		return nil, err
	}
	revision.Forced = forced != 0
	if err := json.Unmarshal([]byte(snapshot), &revision.Snapshot); err != nil {
		return nil, fmt.Errorf("decode revision snapshot: %w", err)
	}
	if published.Valid {
		revision.PublishedAt = &published.Time
	}
	return &revision, nil
}

func (s *Store) ChainRevisionByID(ctx context.Context, id int64) (*ChainRevision, error) {
	revision, err := scanRevision(s.conn.QueryRowContext(ctx, `SELECT id, chain_id, revision_no, status, forced,
		snapshot, error, created_at, published_at FROM chain_revisions WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return revision, err
}

func (s *Store) DesiredChainRevision(ctx context.Context, chainID int64) (*ChainRevision, error) {
	revision, err := scanRevision(s.conn.QueryRowContext(ctx, `SELECT r.id, r.chain_id, r.revision_no, r.status, r.forced,
		r.snapshot, r.error, r.created_at, r.published_at FROM chain_revisions r
		JOIN chains c ON c.desired_revision_id=r.id WHERE c.id=?`, chainID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return revision, err
}

func (s *Store) PublishedChainRevision(ctx context.Context, chainID int64) (*ChainRevision, error) {
	revision, err := scanRevision(s.conn.QueryRowContext(ctx, `SELECT r.id, r.chain_id, r.revision_no, r.status, r.forced,
		r.snapshot, r.error, r.created_at, r.published_at FROM chain_revisions r
		JOIN chains c ON c.published_revision_id=r.id WHERE c.id=?`, chainID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return revision, err
}

// LatestChainRevision 返回该链最近一条修订（exchange_failed 尚无已发布修订时的兜底编辑基线）。
func (s *Store) LatestChainRevision(ctx context.Context, chainID int64) (*ChainRevision, error) {
	revision, err := scanRevision(s.conn.QueryRowContext(ctx, `SELECT id, chain_id, revision_no, status, forced,
		snapshot, error, created_at, published_at FROM chain_revisions
		WHERE chain_id=? ORDER BY revision_no DESC, id DESC LIMIT 1`, chainID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return revision, err
}

func (s *Store) ChainDeploymentRevisions(ctx context.Context, chainID int64) ([]ChainRevision, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT r.id, r.chain_id, r.revision_no, r.status, r.forced,
		r.snapshot, r.error, r.created_at, r.published_at FROM chain_revisions r
		JOIN chains c ON c.id=r.chain_id
		WHERE c.id=? AND (r.id=c.published_revision_id OR r.id=c.desired_revision_id)
		ORDER BY r.revision_no`, chainID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revisions []ChainRevision
	for rows.Next() {
		revision, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		revisions = append(revisions, *revision)
	}
	return revisions, rows.Err()
}

func (s *Store) ChainsReferencingServer(ctx context.Context, serverID int64) ([]Chain, error) {
	chains, err := s.ListChains(ctx)
	if err != nil {
		return nil, err
	}
	var out []Chain
	for _, chain := range chains {
		if chain.Status == ChainStatusDeleted {
			continue
		}
		revisions, err := s.ChainDeploymentRevisions(ctx, chain.ID)
		if err != nil {
			return nil, err
		}
		found := false
		for _, revision := range revisions {
			for _, hop := range revision.Snapshot.Hops {
				if hop.ServerID == serverID {
					found = true
					break
				}
			}
		}
		if !found {
			hops, err := s.ChainHops(ctx, chain.ID)
			if err != nil {
				return nil, err
			}
			for _, hop := range hops {
				if hop.ServerID == serverID {
					found = true
					break
				}
			}
		}
		if found {
			out = append(out, chain)
		}
	}
	return out, nil
}

// InvalidateChainForServerDeletion 服务器删除时级联失效链。可选 fromStatus 开启 CAS：
// 仅当链仍处于链状态机已校验的状态时写入 invalid，否则回滚并返回 ErrChainStatusChanged。
func (s *Store) InvalidateChainForServerDeletion(ctx context.Context, chainID, serverID int64, reason string, fromStatus ...string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id IN (SELECT command_id FROM chain_revision_tasks WHERE revision_id IN
			(SELECT id FROM chain_revisions WHERE chain_id=?)) AND status IN (?, ?)`,
		CommandStatusAbandoned, reason, chainID, CommandStatusQueued, CommandStatusSent); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id IN (SELECT id FROM chain_revisions WHERE chain_id=?) AND status IN (?, ?)`,
		RevisionTaskAbandoned, reason, chainID, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revisions SET status=?, error=?
		WHERE chain_id=? AND id=(SELECT desired_revision_id FROM chains WHERE id=?)`,
		RevisionStatusCancelled, reason, chainID, chainID); err != nil {
		return err
	}
	chainQuery := `UPDATE chains SET status=?, error=?, desired_revision_id=0,
		updated_at=CURRENT_TIMESTAMP WHERE id=?`
	chainArgs := []any{ChainStatusInvalid, reason, chainID}
	if len(fromStatus) > 0 {
		chainQuery += ` AND status=?`
		chainArgs = append(chainArgs, fromStatus[0])
	}
	result, err := tx.ExecContext(ctx, chainQuery, chainArgs...)
	if err != nil {
		return err
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, chainID, fromStatus[0])
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks
		WHERE revision_id IN (SELECT id FROM chain_revisions WHERE chain_id=?)`, chainID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_hops WHERE chain_id=?`, chainID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_hop_identities
		SET archived_at=COALESCE(archived_at, CURRENT_TIMESTAMP) WHERE chain_id=?`, chainID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkChainExchangeFailed 服务器类型转换无法自动适配链路时将链标记为 exchange_failed：
// 废弃未完成的 desired_revision 与在途任务/命令，但保留 chain_hops 供管理员在链路页查看与编辑。
func (s *Store) MarkChainExchangeFailed(ctx context.Context, chainID int64, reason string, fromStatus ...string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id IN (SELECT command_id FROM chain_revision_tasks WHERE revision_id =
			(SELECT desired_revision_id FROM chains WHERE id=?)) AND status IN (?, ?)`,
		CommandStatusAbandoned, reason, chainID, CommandStatusQueued, CommandStatusSent); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id = (SELECT desired_revision_id FROM chains WHERE id=?) AND status IN (?, ?)`,
		RevisionTaskAbandoned, reason, chainID, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revisions SET status=?, error=?
		WHERE chain_id=? AND id=(SELECT desired_revision_id FROM chains WHERE id=?)`,
		RevisionStatusCancelled, reason, chainID, chainID); err != nil {
		return err
	}
	chainQuery := `UPDATE chains SET status=?, error=?, desired_revision_id=0,
		updated_at=CURRENT_TIMESTAMP WHERE id=?`
	chainArgs := []any{ChainStatusExchangeFailed, reason, chainID}
	if len(fromStatus) > 0 {
		chainQuery += ` AND status=?`
		chainArgs = append(chainArgs, fromStatus[0])
	}
	result, err := tx.ExecContext(ctx, chainQuery, chainArgs...)
	if err != nil {
		return err
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, chainID, fromStatus[0])
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks
		WHERE revision_id IN (SELECT id FROM chain_revisions WHERE chain_id=?)`, chainID); err != nil {
		return err
	}
	return tx.Commit()
}

// revisionStatusFromSet 返回允许转入目标状态的 revision 前置状态集合（与链状态机
// 同一套转换纪律，§21.1）：当前状态不在集合内时写入返回 ErrStateTransition，
// 防止迟到的失败回执覆盖已发布 revision（并发丢失更新，评审 P2-7）。
func revisionStatusFromSet(status string) []string {
	switch status {
	case RevisionStatusApplying:
		// 初始（schema 默认 applying）、重试复位、等待恢复与幂等重写。
		return []string{RevisionStatusApplying, RevisionStatusFailed,
			RevisionStatusActiveFailed, RevisionStatusWaitingForAgent}
	case RevisionStatusWaitingForAgent:
		return []string{RevisionStatusApplying}
	case RevisionStatusActive:
		// 正常发布（applying → active）、unconfirmed 确认（回执齐全）与幂等重发布。
		return []string{RevisionStatusApplying, RevisionStatusActiveUnconfirmed, RevisionStatusActive}
	case RevisionStatusActiveUnconfirmed:
		// 强制发布：编排中/失败/等待中的 revision 均可强制置 unconfirmed。
		return []string{RevisionStatusApplying, RevisionStatusActiveUnconfirmed, RevisionStatusFailed,
			RevisionStatusActiveFailed, RevisionStatusWaitingForAgent}
	case RevisionStatusFailed:
		return []string{RevisionStatusApplying, RevisionStatusWaitingForAgent}
	case RevisionStatusActiveFailed:
		return []string{RevisionStatusApplying, RevisionStatusActiveUnconfirmed, RevisionStatusWaitingForAgent}
	case RevisionStatusCancelled:
		// 被新编辑取代：失败链、离线等待中的 revision 均可废弃。
		return []string{RevisionStatusFailed, RevisionStatusActiveFailed, RevisionStatusWaitingForAgent}
	}
	return nil
}

// updateChainRevisionCAS 在 revisionStatusFromSet 前置守卫下更新 revision 状态/错误
// （snapshot 非 nil 时一并重写快照）：当前状态不在允许集合时返回 ErrStateTransition
// （例如迟到的失败回执试图覆盖已 active 的 revision）。
func (s *Store) updateChainRevisionCAS(ctx context.Context, revisionID int64, status, errorMessage string, snapshot *string) error {
	return updateChainRevisionCASTx(ctx, s.conn, revisionID, status, errorMessage, snapshot)
}

func updateChainRevisionCASTx(ctx context.Context, tx sqlTx, revisionID int64, status, errorMessage string, snapshot *string) error {
	from := revisionStatusFromSet(status)
	if len(from) == 0 {
		return fmt.Errorf("%w: unknown revision status %q", ErrStateTransition, status)
	}
	setClause := `status=?, error=?`
	args := []any{status, errorMessage}
	if snapshot != nil {
		setClause += `, snapshot=?`
		args = append(args, *snapshot)
	}
	placeholders := strings.Repeat("?,", len(from))
	placeholders = placeholders[:len(placeholders)-1]
	query := `UPDATE chain_revisions SET ` + setClause + ` WHERE id=? AND status IN (` + placeholders + `)`
	args = append(args, revisionID)
	for _, state := range from {
		args = append(args, state)
	}
	// An active snapshot can still be awaiting publication (or confirmation
	// after force-publish). Only the still-desired revision may fail here;
	// a late receipt cannot rewrite a confirmed published revision.
	if status == RevisionStatusFailed || status == RevisionStatusActiveFailed {
		query = `UPDATE chain_revisions SET ` + setClause + ` WHERE id=? AND (status IN (` + placeholders + `)
			OR (status=? AND EXISTS(SELECT 1 FROM chains
			WHERE desired_revision_id=chain_revisions.id AND (chain_revisions.forced=1
			OR (chain_revisions.published_at IS NULL AND published_revision_id<>chain_revisions.id)))))`
		args = append(args, RevisionStatusActive)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: revision %d cannot transition to %s", ErrStateTransition, revisionID, status)
	}
	return nil
}

// abandonRollbackWorkTx 在同一写事务内废弃 revision 的 phase='rollback' 任务及对应
// queued/sent 命令，并删除回滚状态行：RetryChain/ForcePublish/新编辑放弃路径共用，
// 杜绝旧回滚补偿命令晚于新编排命令执行而反转数据面。
func abandonRollbackWorkTx(ctx context.Context, tx sqlTx, revisionID int64, reason string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id IN (SELECT command_id FROM chain_revision_tasks
			WHERE revision_id=? AND phase='rollback' AND command_id>0) AND status IN (?, ?)`,
		CommandStatusAbandoned, reason, revisionID, CommandStatusQueued, CommandStatusSent); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id=? AND phase='rollback' AND status<>?`,
		RevisionTaskAbandoned, reason, revisionID, RevisionTaskAbandoned); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks WHERE revision_id=?`, revisionID); err != nil {
		return err
	}
	return nil
}

// UpdateChainRevisionForForcePublish 原子完成强制发布前的 revision 状态/快照更新，
// 并在同一事务内废弃旧回滚任务/命令、删除回滚状态，防止回滚补偿命令覆盖强制发布结果。
func (s *Store) UpdateChainRevisionForForcePublish(ctx context.Context, revisionID int64, status, errorMessage string, snapshot ChainRevisionSnapshot) error {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rawSnapshot := string(raw)
	if err := updateChainRevisionCASTx(ctx, tx, revisionID, status, errorMessage, &rawSnapshot); err != nil {
		return err
	}
	if err := abandonRollbackWorkTx(ctx, tx, revisionID, "强制发布取代回滚"); err != nil {
		return err
	}
	return tx.Commit()
}

// PrepareRevisionForRetry 原子完成 RetryChain 的 revision 准备：
//   - CAS 校验 revision 仍为失败/等待态且链仍指向该 desired revision；
//   - 清除快照上的 EntryEndpointStaged（重试时按最新 realized 重新 stage）；
//   - 废弃旧回滚任务及其 queued/sent 命令并删除回滚状态；
//   - 复位 failed apply 任务为 pending 并将 revision 置 applying。
func (s *Store) PrepareRevisionForRetry(ctx context.Context, revisionID int64, reason string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	revision, err := scanRevision(tx.QueryRowContext(ctx, `SELECT id, chain_id, revision_no, status, forced,
		snapshot, error, created_at, published_at FROM chain_revisions WHERE id=?`, revisionID))
	if err != nil {
		return err
	}
	if revision.Status != RevisionStatusFailed && revision.Status != RevisionStatusActiveFailed &&
		revision.Status != RevisionStatusWaitingForAgent && revision.Status != RevisionStatusApplying {
		return fmt.Errorf("%w: revision %d cannot retry from %s", ErrStateTransition, revisionID, revision.Status)
	}
	var desiredID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(desired_revision_id,0) FROM chains WHERE id=?`, revision.ChainID).Scan(&desiredID); err != nil {
		return err
	}
	if desiredID != revisionID {
		return fmt.Errorf("%w: chain %d desired revision changed", ErrChainStatusChanged, revision.ChainID)
	}
	var snapshotRaw *string
	if revision.Snapshot.EntryEndpointStaged {
		revision.Snapshot.EntryEndpointStaged = false
		raw, err := json.Marshal(revision.Snapshot)
		if err != nil {
			return err
		}
		value := string(raw)
		snapshotRaw = &value
	}
	if err := updateChainRevisionCASTx(ctx, tx, revisionID, RevisionStatusApplying, "", snapshotRaw); err != nil {
		return err
	}
	if err := abandonRollbackWorkTx(ctx, tx, revisionID, reason); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
		updated_at=CURRENT_TIMESTAMP WHERE revision_id=? AND phase='apply' AND status=?`,
		RevisionTaskPending, revisionID, RevisionTaskFailed); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateChainRevision 写入 revision 状态、错误与快照（发布路径）。状态写入受
// revisionStatusFromSet 前置守卫，见 updateChainRevisionCAS。
func (s *Store) UpdateChainRevision(ctx context.Context, revisionID int64, status, errorMessage string, snapshot ChainRevisionSnapshot) error {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	rawSnapshot := string(raw)
	return s.updateChainRevisionCAS(ctx, revisionID, status, errorMessage, &rawSnapshot)
}

// SetChainRevisionStatus 更新 revision 状态与错误详情（CAS 前置守卫，见 updateChainRevisionCAS）。
func (s *Store) SetChainRevisionStatus(ctx context.Context, revisionID int64, status, errorMessage string) error {
	return s.updateChainRevisionCAS(ctx, revisionID, status, errorMessage, nil)
}

// AbandonChainRevision 废弃被新编辑取代的失败/等待中 revision（§21 失败后编辑、
// §21.1 离线等待后再编辑）：未投递/在途的任务与命令置 abandoned（不再送达 Agent
// 产生过期配置），revision 置 cancelled；acked/failed 等终态不受影响。
func (s *Store) AbandonChainRevision(ctx context.Context, revisionID int64, reason string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id IN (SELECT command_id FROM chain_revision_tasks WHERE revision_id=?) AND status IN (?, ?)`,
		CommandStatusAbandoned, reason, revisionID, CommandStatusQueued, CommandStatusSent); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id=? AND status IN (?, ?)`,
		RevisionTaskAbandoned, reason, revisionID, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revisions SET status=?, error=? WHERE id=? AND status IN (?, ?, ?)`,
		RevisionStatusCancelled, reason, revisionID, RevisionStatusFailed, RevisionStatusActiveFailed,
		RevisionStatusWaitingForAgent); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks WHERE revision_id=?`, revisionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AddRevisionTask(ctx context.Context, task ChainRevisionTask) (int64, error) {
	res, err := s.conn.ExecContext(ctx, `INSERT INTO chain_revision_tasks
		(revision_id, task_key, phase, action, kind, hop_id, server_id, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(revision_id, task_key) DO NOTHING`, task.RevisionID, task.TaskKey, task.Phase,
		task.Action, task.Kind, task.HopID, task.ServerID, RevisionTaskPending)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) RevisionTasks(ctx context.Context, revisionID int64) ([]ChainRevisionTask, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT id, revision_id, task_key, phase, action, kind, hop_id,
		server_id, status, command_id, error FROM chain_revision_tasks WHERE revision_id=? ORDER BY id`, revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainRevisionTask
	for rows.Next() {
		var task ChainRevisionTask
		if err := rows.Scan(&task.ID, &task.RevisionID, &task.TaskKey, &task.Phase, &task.Action, &task.Kind,
			&task.HopID, &task.ServerID, &task.Status, &task.CommandID, &task.Error); err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

func (s *Store) EntryEndpointRevisionTask(ctx context.Context, revisionID int64) (ChainRevisionTask, error) {
	task := ChainRevisionTask{RevisionID: revisionID, TaskKey: RevisionPieceEntry, Kind: RevisionPieceEntry}
	err := s.conn.QueryRowContext(ctx, `SELECT id,status,command_id,error,hop_id FROM chain_revision_tasks WHERE revision_id=? AND task_key=?`, revisionID, task.TaskKey).
		Scan(&task.ID, &task.Status, &task.CommandID, &task.Error, &task.HopID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return task, err
}

func (s *Store) LinkRevisionTaskCommand(ctx context.Context, taskID, commandID int64) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET command_id=?, status=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		commandID, RevisionTaskQueued, taskID)
	return err
}

func (s *Store) LinkRevisionTaskByKey(ctx context.Context, revisionID int64, taskKey string, commandID int64) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET command_id=?, status=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id=? AND task_key=?`, commandID, RevisionTaskQueued, revisionID, taskKey)
	return err
}

// EnqueueRevisionTaskCommand atomically persists a command and links it to its
// revision task before the dispatcher can deliver it to an Agent.
func (s *Store) EnqueueRevisionTaskCommand(ctx context.Context, requestID, traceID string, serverID int64,
	typ string, data json.RawMessage, revisionID int64, taskKey string) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO commands (request_id, trace_id, server_id, type, data) VALUES (?, ?, ?, ?, ?)`,
		requestID, traceID, serverID, typ, string(data))
	if err != nil {
		return 0, fmt.Errorf("enqueue revision command: %w", err)
	}
	commandID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks
		SET command_id=?, status=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id=? AND task_key=? AND status=?`, commandID, RevisionTaskQueued,
		revisionID, taskKey, RevisionTaskPending)
	if err != nil {
		return 0, err
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("revision task %s is missing or not pending", taskKey)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return commandID, nil
}

func (s *Store) RevisionTaskByCommandID(ctx context.Context, commandID int64) (*ChainRevisionTask, error) {
	var task ChainRevisionTask
	err := s.conn.QueryRowContext(ctx, `SELECT id, revision_id, task_key, phase, action, kind, hop_id,
		server_id, status, command_id, error FROM chain_revision_tasks WHERE command_id=?`, commandID).
		Scan(&task.ID, &task.RevisionID, &task.TaskKey, &task.Phase, &task.Action, &task.Kind,
			&task.HopID, &task.ServerID, &task.Status, &task.CommandID, &task.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &task, err
}

// SetRevisionTaskResult 回写任务终态（acked/failed）。仅 pending/queued 可转入：
// abandoned 任务（编辑取代/删除级联）不得被迟到回执或死信回写翻回。
// An optional command ID also prevents a late receipt from completing a retried task.
func (s *Store) SetRevisionTaskResult(ctx context.Context, taskID int64, success bool, errorMessage string, commandID ...int64) error {
	status := RevisionTaskAcked
	if !success {
		status = RevisionTaskFailed
	}
	query := `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id=? AND status IN (?, ?)`
	args := []any{status, errorMessage, taskID, RevisionTaskPending, RevisionTaskQueued}
	if len(commandID) > 0 {
		query += ` AND command_id=?`
		args = append(args, commandID[0])
	}
	result, err := s.conn.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: revision task %d cannot transition to %s", ErrStateTransition, taskID, status)
	}
	return nil
}

// SyncRevisionTaskResult copies a terminal command result to its still-linked task.
// Retried or abandoned tasks are left alone. Only an updated cleanup task returns its revision ID.
func (s *Store) SyncRevisionTaskResult(ctx context.Context, commandID int64) (int64, error) {
	var revisionID int64
	var phase string
	err := s.conn.QueryRowContext(ctx, `UPDATE chain_revision_tasks
		SET status=cmd.status, error=cmd.error, updated_at=CURRENT_TIMESTAMP
		FROM commands AS cmd
		WHERE cmd.id=? AND chain_revision_tasks.command_id=cmd.id
		  AND chain_revision_tasks.status=? AND cmd.status IN (?, ?, ?)
		RETURNING revision_id, phase`,
		commandID, RevisionTaskQueued, CommandStatusAcked, CommandStatusFailed, CommandStatusAbandoned).
		Scan(&revisionID, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if phase == "cleanup" || phase == "rollback" {
		return revisionID, nil
	}
	return 0, nil
}

// AbandonRevisionTask 把仍未终结（pending/queued）的 revision 任务置 abandoned。
// CAS 守卫：仅当任务仍为未终结状态时生效（并发回执/级联不得翻写终态），返回是否实际废弃。
func (s *Store) AbandonRevisionTask(ctx context.Context, taskID int64, reason string) (bool, error) {
	result, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id=? AND status IN (?, ?)`,
		RevisionTaskAbandoned, reason, taskID, RevisionTaskPending, RevisionTaskQueued)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ResetQueuedRevisionTask 把 queued revision 任务复位为 pending 并解绑命令（清理任务自愈：
// command_id 悬空时重新入队）。CAS 守卫：command_id 必须仍为调用方观察到的值，
// 避免覆盖并发的入队/回写；返回是否实际复位。
func (s *Store) ResetQueuedRevisionTask(ctx context.Context, taskID, commandID int64) (bool, error) {
	result, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
		updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=? AND command_id=?`,
		RevisionTaskPending, taskID, RevisionTaskQueued, commandID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) ResetFailedRevisionTasks(ctx context.Context, revisionID int64) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
		updated_at=CURRENT_TIMESTAMP WHERE revision_id=? AND phase='apply' AND status=?`,
		RevisionTaskPending, revisionID, RevisionTaskFailed)
	return err
}

var ErrEntryEndpointUnconfirmed = errors.New("store: entry endpoint confirmation is no longer current")

// PublishChainRevision 发布 revision 并在同一事务内更新链状态（普通发布 → active，
// 强制发布 → active_unconfirmed）。可选 fromStatus 参数开启 CAS 守卫：链必须仍处于
// 调用方（链状态机）已校验的状态，否则整体回滚并返回 ErrChainStatusChanged。
func (s *Store) PublishChainRevision(ctx context.Context, revisionID int64, forced bool, fromStatus ...string) error {
	revision, err := s.ChainRevisionByID(ctx, revisionID)
	if err != nil {
		return err
	}
	status := RevisionStatusActive
	chainStatus := ChainStatusActive
	if forced {
		status = RevisionStatusActiveUnconfirmed
		chainStatus = ChainStatusActiveUnconfirmed
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previousPublishedID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(published_revision_id,0) FROM chains WHERE id=?`, revision.ChainID).Scan(&previousPublishedID); err != nil {
		return err
	}
	if !forced && revision.Snapshot.AwaitEntryEndpoint {
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chain_revision_tasks AS task
			JOIN shared_endpoints AS ep ON ep.id=?
			WHERE task.revision_id=? AND task.task_key=? AND task.status=?
			AND task.command_id>0 AND ep.last_apply_result_id=task.command_id
			AND ep.status=? AND COALESCE(json_extract(ep.realized_config,'$.port'),0)>0)`,
			revision.Snapshot.EndpointID, revisionID, RevisionPieceEntry, RevisionTaskAcked, EndpointStatusActive).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			detail := fmt.Sprintf("%s: revision %d endpoint %d", ErrEntryEndpointUnconfirmed, revisionID, revision.Snapshot.EndpointID)
			// Retain the desired revision and sync reservation, but durably make
			// a superseded acknowledgement retryable. The chain FSM consumes
			// this failure now or in ResumeChains after an interruption.
			if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
				WHERE revision_id=? AND task_key=? AND status=? AND EXISTS(
				SELECT 1 FROM chains WHERE desired_revision_id=?)`,
				RevisionTaskFailed, detail, revisionID, RevisionPieceEntry, RevisionTaskAcked, revisionID); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return fmt.Errorf("%w: revision %d endpoint %d", ErrEntryEndpointUnconfirmed, revisionID, revision.Snapshot.EndpointID)
		}
	}
	revisionFrom := revisionStatusFromSet(status)
	revisionQuery := `UPDATE chain_revisions SET status=?, forced=?, published_at=CURRENT_TIMESTAMP WHERE id=?`
	revisionArgs := []any{status, forced, revisionID}
	if len(revisionFrom) > 0 {
		placeholders := strings.Repeat("?,", len(revisionFrom))
		placeholders = placeholders[:len(placeholders)-1]
		revisionQuery += ` AND status IN (` + placeholders + `)`
		for _, state := range revisionFrom {
			revisionArgs = append(revisionArgs, state)
		}
	}
	revisionResult, err := tx.ExecContext(ctx, revisionQuery, revisionArgs...)
	if err != nil {
		return err
	}
	if len(revisionFrom) > 0 {
		if n, nerr := revisionResult.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: revision %d cannot transition to %s", ErrStateTransition, revisionID, status)
		}
	}
	desiredRevisionID := int64(0)
	if forced {
		desiredRevisionID = revisionID
	}
	chainQuery := `UPDATE chains SET name=?, service_node_id=?, endpoint_id=?, service_endpoint_id=?, service_uuid=?, traffic_multiplier_milli=?,
		published_revision_id=?, desired_revision_id=?, status=?, error='', updated_at=CURRENT_TIMESTAMP WHERE id=?`
	chainArgs := []any{
		revision.Snapshot.Name, revision.Snapshot.ServiceNodeID, revision.Snapshot.EndpointID,
		revision.Snapshot.ServiceEndpointID, revision.Snapshot.ServiceUUID, revision.Snapshot.TrafficMultiplierMilli,
		revisionID, desiredRevisionID, chainStatus, revision.ChainID,
	}
	if len(fromStatus) > 0 {
		chainQuery += ` AND status=?`
		chainArgs = append(chainArgs, fromStatus[0])
	}
	result, err := tx.ExecContext(ctx, chainQuery, chainArgs...)
	if err != nil {
		return err
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, revision.ChainID, fromStatus[0])
		}
	}
	if !forced {
		if _, err := tx.ExecContext(ctx, `UPDATE orchestration_bindings AS b SET template_revision=p.target_revision FROM orchestration_sync AS p WHERE p.deployment_id=? AND p.chain_id=b.chain_id AND p.seq=b.seq`, revisionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM orchestration_sync WHERE deployment_id=?`, revisionID); err != nil {
			return err
		}
	}
	// 发布副作用与发布状态同事务落 publish_outbox：崩溃后由后台 worker/启动自愈
	// 补齐订阅重建、受影响入口端点路由刷新与旧 revision 清理入队，绝不丢失。
	if err := enqueueChainPublishOutboxTx(ctx, tx, revision, previousPublishedID, forced); err != nil {
		return err
	}
	return tx.Commit()
}

// enqueueChainPublishOutboxTx 在发布事务内写入链路发布后的持久副作用条目。
func enqueueChainPublishOutboxTx(ctx context.Context, tx sqlTx, revision *ChainRevision, previousPublishedID int64, forced bool) error {
	prefix := fmt.Sprintf("chain:%d:publish:%d", revision.ChainID, revision.ID)
	payload := map[string]any{"chain_id": revision.ChainID, "revision_id": revision.ID, "forced": forced}
	if err := enqueuePublishOutboxTx(ctx, tx, prefix+":subscriptions", OutboxKindChainPublished, revision.ChainID, payload); err != nil {
		return err
	}
	endpointActions := map[int64]string{}
	addEndpoint := func(id int64, action string) {
		if id <= 0 {
			return
		}
		if existing, ok := endpointActions[id]; ok && existing == "reconcile" {
			return
		}
		endpointActions[id] = action
	}
	addEndpoint(revision.Snapshot.EndpointID, "reconcile")
	addEndpoint(revision.Snapshot.ServiceEndpointID, "reconcile")
	if previousPublishedID != 0 && previousPublishedID != revision.ID {
		var previousRaw string
		if err := tx.QueryRowContext(ctx, `SELECT snapshot FROM chain_revisions WHERE id=?`, previousPublishedID).Scan(&previousRaw); err == nil {
			var previous ChainRevisionSnapshot
			if json.Unmarshal([]byte(previousRaw), &previous) == nil {
				addEndpoint(previous.EndpointID, "cleanup_old")
				addEndpoint(previous.ServiceEndpointID, "cleanup_old")
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := enqueuePublishOutboxTx(ctx, tx, prefix+":cleanup",
			OutboxKindCleanupPublished, revision.ID,
			map[string]any{"chain_id": revision.ChainID, "revision_id": revision.ID, "previous_revision_id": previousPublishedID}); err != nil {
			return err
		}
	}
	for endpointID, action := range endpointActions {
		if err := enqueuePublishOutboxTx(ctx, tx,
			fmt.Sprintf("%s:endpoint:%d", prefix, endpointID), OutboxKindEndpointReconcile, endpointID,
			map[string]any{
				"chain_id": revision.ChainID, "revision_id": revision.ID,
				"previous_revision_id": previousPublishedID, "action": action,
			}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RevisionByCommandID(ctx context.Context, commandID int64) (*ChainRevision, *ChainRevisionTask, error) {
	task, err := s.RevisionTaskByCommandID(ctx, commandID)
	if err != nil {
		return nil, nil, err
	}
	revision, err := s.ChainRevisionByID(ctx, task.RevisionID)
	return revision, task, err
}

// ReplaceWorkingChainTopology 以编辑目标 revision 整体替换链工作拓扑（hops/出口节点），
// 并在同一事务内把链状态 CAS 写入 applying。可选 fromStatus 开启守卫：仅当链仍处于
// 调用方（链状态机）已校验的编辑前置状态时写入，否则回滚并返回 ErrChainStatusChanged。
func (s *Store) ReplaceWorkingChainTopology(ctx context.Context, revision *ChainRevision, protocol string, port *int, serviceChanged bool, fromStatus ...string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if edit := revision.Edit; edit != nil {
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(desired_revision_id,0)=? AND COALESCE(published_revision_id,0)=? FROM chains WHERE id=?`, edit.ExpectedDesiredID, edit.ExpectedPublishedID, revision.ChainID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrChainStatusChanged
		}
		raw, err := json.Marshal(revision.Snapshot)
		if err != nil {
			return err
		}
		id, err := insertChainRevisionTx(ctx, tx, revision.ChainID, raw)
		if err != nil {
			return err
		}
		revision.ID = id
		for _, task := range edit.Tasks {
			if _, err := tx.ExecContext(ctx, `INSERT INTO chain_revision_tasks(revision_id,task_key,phase,action,kind,hop_id,server_id,status) VALUES(?,?,?,?,?,?,?,?)`, id, task.TaskKey, task.Phase, task.Action, task.Kind, task.HopID, task.ServerID, RevisionTaskPending); err != nil {
				return err
			}
		}
		if edit.SyncSeq != nil {
			res, err := tx.ExecContext(ctx, `UPDATE orchestration_sync SET deployment_id=? WHERE chain_id=? AND seq=?`, id, revision.ChainID, *edit.SyncSeq)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return ErrTemplateConflict
			}
		}
	}
	if revision.Snapshot.TopologyEdit {
		if err := reconcileChainHopGraphsTx(tx, revision.ChainID, revision.Snapshot.Hops); err != nil {
			return fmt.Errorf("reconcile hop graphs: %w", err)
		}
	}
	if revision.Edit != nil {
		if err := writeHopGraphsTx(ctx, tx, revision.ChainID, revision.Edit.GraphWrites); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_hops WHERE chain_id=?`, revision.ChainID); err != nil {
		return err
	}
	for seq, hop := range revision.Snapshot.Hops {
		nodeID := int64(0)
		if seq == len(revision.Snapshot.Hops)-1 {
			nodeID = revision.Snapshot.ServiceNodeID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chain_hops
			(id, chain_id, seq, server_id, role, node_id, status, error, forward_port, address,
			 portal_port, portal_public_key, portal_server_name, tunnel_uuid)
			VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?)`, hop.HopID, revision.ChainID, seq,
			hop.ServerID, hop.Role, nodeID, HopStatusPending, hop.ForwardPort, hop.Address, hop.PortalPort,
			hop.PortalPublicKey, hop.PortalServerName, hop.TunnelUUID); err != nil {
			return fmt.Errorf("insert desired chain hop: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chain_hop_identities SET archived_at=NULL WHERE id=?`, hop.HopID); err != nil {
			return fmt.Errorf("restore chain hop identity: %w", err)
		}
	}
	nodeStatus := NodeStatusActive
	if serviceChanged {
		nodeStatus = NodeStatusPending
	}
	if revision.Snapshot.ServiceExternal == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET name=?, server_id=?, protocol=?, port=?, config_template=?,
			status=?, error=NULL WHERE id=?`, revision.Snapshot.Name, revision.Snapshot.ServiceServerID, protocol,
			port, string(revision.Snapshot.ServiceConfig), nodeStatus, revision.Snapshot.ServiceNodeID); err != nil {
			return err
		}
	}
	chainQuery := `UPDATE chains SET name=?, status=?, error='', updated_at=CURRENT_TIMESTAMP WHERE id=?`
	chainArgs := []any{revision.Snapshot.Name, ChainStatusApplying, revision.ChainID}
	if len(fromStatus) > 0 {
		chainQuery += ` AND status=?`
		chainArgs = append(chainArgs, fromStatus[0])
	}
	result, err := tx.ExecContext(ctx, chainQuery, chainArgs...)
	if err != nil {
		return err
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, revision.ChainID, fromStatus[0])
		}
	}
	return tx.Commit()
}

func (s *Store) NextChainHopID(ctx context.Context, chainID, serverID int64) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(value)+1 FROM (
		SELECT COALESCE(MAX(id),0) AS value FROM chain_hops
		UNION ALL SELECT COALESCE(MAX(id),0) FROM chain_hop_identities)`).Scan(&next); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chain_hop_identities (id, chain_id, server_id) VALUES (?, ?, ?)`, next, chainID, serverID); err != nil {
		return 0, err
	}
	return next, tx.Commit()
}

// PrepareChainRollback 在单个写事务内持久化 LKG 回滚计划（独立表 chain_revision_rollbacks，
// 保持 revision 快照不可变）：
//   - 记录回滚状态（脏 piece / 恢复 piece / reset 列表 / 目标已发布 revision）；
//   - 把本次已下发但将被回滚的 apply 任务复位为 pending（command_id 清空），确保
//     RetryChain 会重新下发这些 piece，且下一次编辑不会误复用已回滚的 acked 任务；
//   - 写入/重置 rollback 补偿任务（phase=rollback，action=remove/restore）；
//   - 复位入口端点 entry_endpoint 任务；
//   - 复位受影响节点/跳的 realized 状态，保证重试从一致状态重新编排。
func (s *Store) PrepareChainRollback(
	ctx context.Context,
	revisionID int64,
	state ChainRollbackState,
	rollbackTasks []ChainRevisionTask,
	resetTaskKeys []string,
	resetEntryEndpoint bool,
) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	revision, err := scanRevision(tx.QueryRowContext(ctx, `SELECT id, chain_id, revision_no, status, forced,
		snapshot, error, created_at, published_at FROM chain_revisions WHERE id=?`, revisionID))
	if err != nil {
		return err
	}
	if revision.Status != RevisionStatusFailed && revision.Status != RevisionStatusActiveFailed &&
		revision.Status != RevisionStatusWaitingForAgent {
		return fmt.Errorf("%w: revision %d cannot prepare rollback from %s", ErrStateTransition, revisionID, revision.Status)
	}
	// CAS/epoch 校验：链必须仍以该失败 revision 为 desired，且 published 仍指向
	// 回滚目标（RetryChain/ForcePublish/新编辑并发改写后整体拒绝）。
	var desiredID, publishedID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(desired_revision_id,0), COALESCE(published_revision_id,0)
		FROM chains WHERE id=?`, revision.ChainID).Scan(&desiredID, &publishedID); err != nil {
		return err
	}
	if desiredID != revisionID || (state.TargetRevisionID != 0 && publishedID != state.TargetRevisionID) {
		return fmt.Errorf("%w: chain %d revision epoch changed (desired=%d published=%d)",
			ErrChainStatusChanged, revision.ChainID, desiredID, publishedID)
	}
	desiredForwardPorts := map[int64]int{}
	for _, hop := range revision.Snapshot.Hops {
		desiredForwardPorts[hop.HopID] = hop.ForwardPort
	}
	dirtyRaw, _ := json.Marshal(nonNilStrings(state.DirtyPieces))
	restoredRaw, _ := json.Marshal(nonNilStrings(state.RestoredPieces))
	resetRaw, _ := json.Marshal(nonNilStrings(state.ResetPieces))
	cleanupEndpointsRaw, _ := json.Marshal(nonNilInt64s(state.CleanupEndpointIDs))
	if _, err := tx.ExecContext(ctx, `INSERT INTO chain_revision_rollbacks
		(revision_id, target_revision_id, status, reason, dirty_pieces, restored_pieces, reset_pieces,
		 endpoint_id, service_endpoint_id, cleanup_endpoint_ids, error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(revision_id) DO UPDATE SET
			target_revision_id=excluded.target_revision_id,
			status=excluded.status,
			reason=excluded.reason,
			dirty_pieces=excluded.dirty_pieces,
			restored_pieces=excluded.restored_pieces,
			reset_pieces=excluded.reset_pieces,
			endpoint_id=excluded.endpoint_id,
			service_endpoint_id=excluded.service_endpoint_id,
			cleanup_endpoint_ids=excluded.cleanup_endpoint_ids,
			error=excluded.error,
			updated_at=CURRENT_TIMESTAMP`,
		revisionID, state.TargetRevisionID, state.Status, state.Reason,
		string(dirtyRaw), string(restoredRaw), string(resetRaw), state.EndpointID,
		state.ServiceEndpointID, string(cleanupEndpointsRaw), state.Error); err != nil {
		return err
	}
	if resetEntryEndpoint {
		if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
			updated_at=CURRENT_TIMESTAMP WHERE revision_id=? AND task_key=? AND status IN (?, ?, ?, ?)`,
			RevisionTaskPending, revisionID, RevisionPieceEntry,
			RevisionTaskPending, RevisionTaskQueued, RevisionTaskAcked, RevisionTaskFailed); err != nil {
			return err
		}
	}
	for _, key := range resetTaskKeys {
		result, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
			updated_at=CURRENT_TIMESTAMP WHERE revision_id=? AND phase='apply' AND task_key=? AND status<>?`,
			RevisionTaskPending, revisionID, key, RevisionTaskAbandoned)
		if err != nil {
			return err
		}
		resetRows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		kind, rawID, ok := strings.Cut(key, "/")
		if !ok {
			continue
		}
		pieceID, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil {
			continue
		}
		if resetRows == 0 {
			var existing int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chain_revision_tasks
				WHERE revision_id=? AND phase='apply' AND task_key=?`, revisionID, key).Scan(&existing); err != nil {
				return err
			}
			if existing == 0 {
				serverID, hopID := revision.Snapshot.ServiceServerID, pieceID
				if kind != RevisionPieceService {
					for _, hop := range revision.Snapshot.Hops {
						if hop.HopID == pieceID {
							serverID = hop.ServerID
							break
						}
					}
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO chain_revision_tasks
					(revision_id, task_key, phase, action, kind, hop_id, server_id, status)
					VALUES (?, ?, 'apply', 'apply', ?, ?, ?, ?)
					ON CONFLICT(revision_id, task_key) DO NOTHING`,
					revisionID, key, kind, hopID, serverID, RevisionTaskPending); err != nil {
					return err
				}
			}
		}
		switch kind {
		case RevisionPieceService:
			if _, err := tx.ExecContext(ctx, `UPDATE nodes SET status=?, error=?
				WHERE id=? AND status IN (?, ?, ?)`, NodeStatusFailed,
				"已回滚到已发布 revision，等待重试", pieceID,
				NodeStatusPending, NodeStatusApplying, NodeStatusActive); err != nil {
				return err
			}
		case RevisionPieceForward:
			port := desiredForwardPorts[pieceID]
			if _, err := tx.ExecContext(ctx, `UPDATE chain_hops SET forward_port=? WHERE chain_id=? AND id=?`,
				port, revision.ChainID, pieceID); err != nil {
				return err
			}
		case RevisionPiecePortal:
			if _, err := tx.ExecContext(ctx, `UPDATE chain_hops SET portal_port=0, portal_public_key='',
				portal_server_name='' WHERE chain_id=? AND id=?`, revision.ChainID, pieceID); err != nil {
				return err
			}
		}
	}
	for _, task := range rollbackTasks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chain_revision_tasks
			(revision_id, task_key, phase, action, kind, hop_id, server_id, status)
			VALUES (?, ?, 'rollback', ?, ?, ?, ?, ?)
			ON CONFLICT(revision_id, task_key) DO UPDATE SET
				phase='rollback', action=excluded.action, kind=excluded.kind,
				hop_id=excluded.hop_id, server_id=excluded.server_id,
				status=CASE WHEN chain_revision_tasks.status IN (?, ?) THEN chain_revision_tasks.status ELSE ? END,
				command_id=CASE WHEN chain_revision_tasks.status IN (?, ?) THEN chain_revision_tasks.command_id ELSE 0 END,
				attempts=CASE WHEN chain_revision_tasks.status IN (?, ?) THEN chain_revision_tasks.attempts ELSE 0 END,
				error=CASE WHEN chain_revision_tasks.status IN (?, ?) THEN chain_revision_tasks.error ELSE '' END,
				updated_at=CURRENT_TIMESTAMP`,
			revisionID, task.TaskKey, task.Action, task.Kind, task.HopID, task.ServerID, RevisionTaskPending,
			RevisionTaskPending, RevisionTaskQueued, RevisionTaskPending,
			RevisionTaskPending, RevisionTaskQueued,
			RevisionTaskPending, RevisionTaskQueued,
			RevisionTaskPending, RevisionTaskQueued); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func nonNilInt64s(values []int64) []int64 {
	if values == nil {
		return []int64{}
	}
	return values
}

// UpdateChainRollbackState 更新回滚状态（仅当记录仍存在；RetryChain 删除后不会写回旧状态）。
func (s *Store) UpdateChainRollbackState(ctx context.Context, revisionID int64, state ChainRollbackState) (bool, error) {
	dirtyRaw, _ := json.Marshal(nonNilStrings(state.DirtyPieces))
	restoredRaw, _ := json.Marshal(nonNilStrings(state.RestoredPieces))
	resetRaw, _ := json.Marshal(nonNilStrings(state.ResetPieces))
	cleanupEndpointsRaw, _ := json.Marshal(nonNilInt64s(state.CleanupEndpointIDs))
	result, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_rollbacks SET
		target_revision_id=?, status=?, reason=?, dirty_pieces=?, restored_pieces=?, reset_pieces=?,
		endpoint_id=?, service_endpoint_id=?, cleanup_endpoint_ids=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id=?`,
		state.TargetRevisionID, state.Status, state.Reason, string(dirtyRaw), string(restoredRaw),
		string(resetRaw), state.EndpointID, state.ServiceEndpointID, string(cleanupEndpointsRaw),
		state.Error, revisionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ChainRollbackByRevision 读取失败 revision 的 LKG 回滚状态（无记录返回 ErrNotFound）。
func (s *Store) ChainRollbackByRevision(ctx context.Context, revisionID int64) (*ChainRollbackState, error) {
	var state ChainRollbackState
	var dirtyRaw, restoredRaw, resetRaw, cleanupEndpointsRaw string
	err := s.conn.QueryRowContext(ctx, `SELECT target_revision_id, status, reason, dirty_pieces,
		restored_pieces, reset_pieces, endpoint_id, service_endpoint_id, cleanup_endpoint_ids, error
		FROM chain_revision_rollbacks WHERE revision_id=?`,
		revisionID).Scan(&state.TargetRevisionID, &state.Status, &state.Reason, &dirtyRaw,
		&restoredRaw, &resetRaw, &state.EndpointID, &state.ServiceEndpointID, &cleanupEndpointsRaw, &state.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(dirtyRaw), &state.DirtyPieces)
	_ = json.Unmarshal([]byte(restoredRaw), &state.RestoredPieces)
	_ = json.Unmarshal([]byte(resetRaw), &state.ResetPieces)
	_ = json.Unmarshal([]byte(cleanupEndpointsRaw), &state.CleanupEndpointIDs)
	return &state, nil
}

// DeleteChainRollback 删除失败 revision 的回滚状态（RetryChain 开启新一轮编排时调用）。
func (s *Store) DeleteChainRollback(ctx context.Context, revisionID int64) error {
	_, err := s.conn.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks WHERE revision_id=?`, revisionID)
	return err
}

// ResetFailedRollbackTask 把失败的 rollback 任务（cleanup_endpoint 失败重试）复位为
// pending 并解绑旧命令；CAS 校验 command_id，避免覆盖并发回执/重入队。
func (s *Store) ResetFailedRollbackTask(ctx context.Context, taskID, commandID int64) (bool, error) {
	result, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, command_id=0, error='',
		updated_at=CURRENT_TIMESTAMP WHERE id=? AND phase='rollback' AND status=? AND command_id=?`,
		RevisionTaskPending, taskID, RevisionTaskFailed, commandID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RetryFailedRollbackTask 仅按当前 rollback 任务自身失败次数（attempts 列）有界重试：
// 复位 failed→pending 并递增 attempts，CAS 校验 command_id 防并发覆盖；历史复用端点的
// 正常 apply/remove 命令不会消耗重试预算。maxRetries 为最大重试次数（失败后再次入队的次数）。
func (s *Store) RetryFailedRollbackTask(ctx context.Context, taskID, commandID int64, maxRetries int) (bool, error) {
	result, err := s.conn.ExecContext(ctx, `UPDATE chain_revision_tasks SET attempts=attempts+1,
		status=?, command_id=0, error='', updated_at=CURRENT_TIMESTAMP
		WHERE id=? AND phase='rollback' AND status=? AND command_id=? AND attempts < ?`,
		RevisionTaskPending, taskID, RevisionTaskFailed, commandID, maxRetries)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
