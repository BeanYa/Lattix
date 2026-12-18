package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"lattix/shared"
)

// 链状态机（§21.1）：pending → applying → active | failed；
// 任一跳 server 离线推导 degraded（在线且跳均 active 后恢复 active）。
const (
	ChainStatusPending           = "pending"
	ChainStatusApplying          = "applying"
	ChainStatusActive            = "active"
	ChainStatusDegraded          = "degraded"
	ChainStatusFailed            = "failed"
	ChainStatusWaitingForAgent   = "waiting_for_agent"
	ChainStatusActiveUnconfirmed = "active_unconfirmed"
	ChainStatusActiveFailed      = "active_failed"
	ChainStatusCleanupPending    = "cleanup_pending"
	ChainStatusExchangeFailed    = "exchange_failed"
	ChainStatusInvalid           = "invalid"
	ChainStatusDeleted           = "deleted"
)

// 跳角色（§21.1）：entry / middle / exit。
const (
	HopRoleEntry  = "entry"
	HopRoleMiddle = "middle"
	HopRoleExit   = "exit"
)

// 跳状态（§21.1）：pending → applying → active | failed（与节点状态机同语义）。
const (
	HopStatusPending  = "pending"
	HopStatusApplying = "applying"
	HopStatusActive   = "active"
	HopStatusFailed   = "failed"
)

// Chain 是 chains 表的一行（§21 链级状态机）。
type Chain struct {
	ID                     int64
	Name                   string
	ServiceNodeID          int64
	EndpointID             int64
	ServiceEndpointID      int64
	ServiceUUID            string
	PublishedRevisionID    int64
	DesiredRevisionID      int64
	TrafficMultiplierMilli int
	Status                 string
	Error                  string
	CreatedAt              time.Time
}

// ChainHop 是 chain_hops 表的一行（§21 逐跳状态与独立重试）。
// TunnelUUID 仅反向链 portal 所在跳（上游机）非空，同时充当该跳→下一跳为反向链的标记。
type ChainHop struct {
	ID               int64
	ChainID          int64
	Seq              int
	ServerID         int64
	Role             string
	NodeID           int64 // 仅出口跳：业务 nodes.id
	Status           string
	Error            string
	ForwardPort      int    // entry 跳 = 订阅端口（监听侧）
	Address          string // 本跳所选公网地址（空 = 跟随服务器默认地址；引用语义，消费时 ResolveServerAddress 实时校验回退）
	PortalPort       int
	PortalPublicKey  string
	PortalServerName string // portal 回执的 Reality SNI（bridge spec 用，空回退白名单首位）
	TunnelUUID       string
	CreatedAt        time.Time
}

const chainCols = `id, name, service_node_id, endpoint_id, service_endpoint_id, service_uuid, published_revision_id, desired_revision_id,
	traffic_multiplier_milli, status, error, created_at`

func scanChain(row interface{ Scan(...any) error }) (*Chain, error) {
	var c Chain
	if err := row.Scan(&c.ID, &c.Name, &c.ServiceNodeID, &c.EndpointID, &c.ServiceEndpointID, &c.ServiceUUID,
		&c.PublishedRevisionID, &c.DesiredRevisionID,
		&c.TrafficMultiplierMilli, &c.Status, &c.Error, &c.CreatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

const chainHopCols = `id, chain_id, seq, server_id, role, node_id, status, error, forward_port, address, portal_port, portal_public_key, portal_server_name, tunnel_uuid, created_at`

func scanChainHop(row interface{ Scan(...any) error }) (*ChainHop, error) {
	var h ChainHop
	err := row.Scan(&h.ID, &h.ChainID, &h.Seq, &h.ServerID, &h.Role, &h.NodeID, &h.Status, &h.Error,
		&h.ForwardPort, &h.Address, &h.PortalPort, &h.PortalPublicKey, &h.PortalServerName, &h.TunnelUUID, &h.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func scanChainHops(rows *sql.Rows) ([]ChainHop, error) {
	defer rows.Close()
	out := []ChainHop{}
	for rows.Next() {
		h, err := scanChainHop(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chain hop: %w", err)
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

// InsertChain 插入一条链（pending），返回链 id。
func (s *Store) InsertChain(ctx context.Context, name string) (int64, error) {
	res, err := s.conn.ExecContext(ctx, `INSERT INTO chains (name) VALUES (?)`, name)
	if err != nil {
		return 0, fmt.Errorf("insert chain: %w", err)
	}
	return res.LastInsertId()
}

func (s *Store) SetChainServiceNode(ctx context.Context, chainID, nodeID int64) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE chains SET service_node_id=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, nodeID, chainID)
	return err
}

// InsertChainHop 插入一个跳（pending）。forwardPort 仅入口跳用户指定时非 0；
// tunnelUUID 仅反向链 portal 所在跳（上游机）非空。address 为可选的本跳所选公网地址
// （空 = 跟随服务器默认地址，§9 引用语义）。
func (s *Store) InsertChainHop(ctx context.Context, chainID int64, seq int, serverID int64, role string, nodeID int64, forwardPort int, tunnelUUID string, address ...string) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	hopAddress := ""
	if len(address) > 0 {
		hopAddress = address[0]
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO chain_hops (chain_id, seq, server_id, role, node_id, forward_port, address, tunnel_uuid) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		chainID, seq, serverID, role, nodeID, forwardPort, hopAddress, tunnelUUID)
	if err != nil {
		return 0, fmt.Errorf("insert chain hop: %w", err)
	}
	hopID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chain_hop_identities (id, chain_id, server_id) VALUES (?, ?, ?)`,
		hopID, chainID, serverID); err != nil {
		return 0, fmt.Errorf("insert chain hop identity: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return hopID, nil
}

// ChainByID 按 id 查找链。
func (s *Store) ChainByID(ctx context.Context, id int64) (*Chain, error) {
	c, err := scanChain(s.conn.QueryRowContext(ctx,
		`SELECT `+chainCols+` FROM chains WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query chain: %w", err)
	}
	return c, nil
}

// ListChains 列出全部链（按 id 升序）。
func (s *Store) ListChains(ctx context.Context) ([]Chain, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT `+chainCols+` FROM chains WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list chains: %w", err)
	}
	defer rows.Close()
	out := []Chain{}
	for rows.Next() {
		c, err := scanChain(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chain: %w", err)
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ChainByServiceNode 返回以指定节点为出口业务节点的未删链（P4 用户扇出改道用）；
// 未命中返回 nil, nil（独立节点不属于任何链）。
func (s *Store) ChainByServiceNode(ctx context.Context, nodeID int64) (*Chain, error) {
	c, err := scanChain(s.conn.QueryRowContext(ctx,
		`SELECT `+chainCols+` FROM chains WHERE service_node_id=? AND deleted_at IS NULL ORDER BY id LIMIT 1`, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query chain by service node: %w", err)
	}
	return c, nil
}

// ChainHops 列出一条链的全部跳（按 seq 升序：seq 0 = 入口，末位 = 出口）。
func (s *Store) ChainHops(ctx context.Context, chainID int64) ([]ChainHop, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+chainHopCols+` FROM chain_hops WHERE chain_id = ? ORDER BY seq`, chainID)
	if err != nil {
		return nil, fmt.Errorf("list chain hops: %w", err)
	}
	return scanChainHops(rows)
}

// ChainHopByID 按 id 查找跳。
func (s *Store) ChainHopByID(ctx context.Context, id int64) (*ChainHop, error) {
	h, err := scanChainHop(s.conn.QueryRowContext(ctx,
		`SELECT `+chainHopCols+` FROM chain_hops WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query chain hop: %w", err)
	}
	return h, nil
}

// ChainHopsByServerID 按 server 查跳（degraded 推导用，§21.1）。
func (s *Store) ChainHopsByServerID(ctx context.Context, serverID int64) ([]ChainHop, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+chainHopCols+` FROM chain_hops WHERE server_id = ? ORDER BY chain_id, seq`, serverID)
	if err != nil {
		return nil, fmt.Errorf("list chain hops by server: %w", err)
	}
	return scanChainHops(rows)
}

// ChainHopByNodeID 按业务节点查出口跳（apply_node 回执路由链编排用；无关联返回 ErrNotFound）。
func (s *Store) ChainHopByNodeID(ctx context.Context, nodeID int64) (*ChainHop, error) {
	h, err := scanChainHop(s.conn.QueryRowContext(ctx,
		`SELECT `+chainHopCols+` FROM chain_hops WHERE node_id = ?`, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query chain hop by node: %w", err)
	}
	return h, nil
}

// SetChainStatus 更新链状态与错误定位（error 定位到跳，§21）。
// 可选 fromStatus 参数开启 CAS 守卫：仅当链当前处于该状态时写入，否则返回
// ErrChainStatusChanged（链状态机 Transition 使用，防并发覆盖）。
func (s *Store) SetChainStatus(ctx context.Context, id int64, status, errMsg string, fromStatus ...string) error {
	query := `UPDATE chains SET status = ?, error = ? WHERE id = ?`
	args := []any{status, errMsg, id}
	if len(fromStatus) > 0 {
		query += ` AND status = ?`
		args = append(args, fromStatus[0])
	}
	result, err := s.conn.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return nerr
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, id, fromStatus[0])
		}
	}
	return nil
}

// hopStatusFromSet 返回允许转入目标状态的跳前置状态集合（与节点状态机同语义，§21.1）：
// pending 仅重试复位；applying 覆盖首次下发/重试重放；active/failed 覆盖编排与失败定位。
func hopStatusFromSet(status string) []string {
	switch status {
	case HopStatusPending:
		return []string{HopStatusFailed}
	case HopStatusApplying:
		return []string{HopStatusPending, HopStatusFailed, HopStatusApplying}
	case HopStatusActive:
		return []string{HopStatusPending, HopStatusApplying}
	case HopStatusFailed:
		return []string{HopStatusPending, HopStatusApplying, HopStatusActive}
	}
	return nil
}

// SetChainHopStatus 更新跳状态与错误详情；非法前置状态拒绝写入（返回 ErrStateTransition）。
func (s *Store) SetChainHopStatus(ctx context.Context, id int64, status, errMsg string) error {
	from := hopStatusFromSet(status)
	if len(from) == 0 {
		return fmt.Errorf("%w: unknown hop status %q", ErrStateTransition, status)
	}
	placeholders := strings.Repeat("?,", len(from))
	placeholders = placeholders[:len(placeholders)-1]
	query := `UPDATE chain_hops SET status = ?, error = ? WHERE id = ? AND status IN (` + placeholders + `)`
	args := []any{status, errMsg, id}
	for _, state := range from {
		args = append(args, state)
	}
	result, err := s.conn.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: hop %d cannot transition to %s", ErrStateTransition, id, status)
	}
	return nil
}

// SetChainHopPortalRealized 写回 portal 回执的生效端口、公钥与 Reality SNI（§21.1）。
func (s *Store) SetChainHopPortalRealized(ctx context.Context, id int64, port int, publicKey, serverName string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE chain_hops SET portal_port = ?, portal_public_key = ?, portal_server_name = ? WHERE id = ?`,
		port, publicKey, serverName, id)
	return err
}

// SetChainHopForwardPort 写回 forward 回执的生效端口（entry 跳 = 订阅端口，监听侧）。
// SetChainHopAddress 写回本跳所选公网地址（编排图当前节点同步用）。
func (s *Store) SetChainHopAddress(ctx context.Context, id int64, address string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE chain_hops SET address = ? WHERE id = ?`, address, id)
	return err
}

func (s *Store) SetChainHopForwardPort(ctx context.Context, id int64, port int) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE chain_hops SET forward_port = ? WHERE id = ?`, port, id)
	return err
}

// DeleteChain soft-deletes a chain after cleanup commands have been queued.
// Revision and traffic history remain available for audit/accounting.
// 可选 fromStatus 参数开启 CAS 守卫：仅当链仍处于调用方已校验的状态时删除，
// 否则整体回滚并返回 ErrChainStatusChanged（并发编辑/发布保护）。
func (s *Store) DeleteChain(ctx context.Context, id int64, fromStatus ...string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	reason := "chain deleted"
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE id IN (SELECT command_id FROM chain_revision_tasks WHERE revision_id IN
			(SELECT id FROM chain_revisions WHERE chain_id=?)) AND status IN (?, ?)`,
		CommandStatusAbandoned, reason, id, CommandStatusQueued, CommandStatusSent); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE revision_id IN (SELECT id FROM chain_revisions WHERE chain_id=?) AND status IN (?, ?)`,
		RevisionTaskAbandoned, reason, id, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if err := deleteChainHopGraphsForChainTx(tx, id); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_revision_rollbacks
		WHERE revision_id IN (SELECT id FROM chain_revisions WHERE chain_id=?)`, id); err != nil {
		return fmt.Errorf("delete chain rollbacks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_orchestration_states WHERE chain_id=?`, id); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_hops WHERE chain_id=?`, id); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_hop_identities
		SET archived_at=COALESCE(archived_at, CURRENT_TIMESTAMP) WHERE chain_id=?`, id); err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	deleteQuery := `UPDATE chains SET status=?, desired_revision_id=0,
		deleted_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP WHERE id=?`
	deleteArgs := []any{ChainStatusDeleted, id}
	if len(fromStatus) > 0 {
		deleteQuery += ` AND status=?`
		deleteArgs = append(deleteArgs, fromStatus[0])
	}
	result, err := tx.ExecContext(ctx, deleteQuery, deleteArgs...)
	if err != nil {
		return fmt.Errorf("delete chain: %w", err)
	}
	if len(fromStatus) > 0 {
		if n, nerr := result.RowsAffected(); nerr != nil {
			return fmt.Errorf("delete chain: %w", nerr)
		} else if n == 0 {
			return fmt.Errorf("%w: chain %d not in status %s", ErrChainStatusChanged, id, fromStatus[0])
		}
	}
	return tx.Commit()
}

// ChainHopPieces 返回一个跳的配置件 kind 列表（逐跳反向下发 remove_chain_hop 与
// xray.cleanup 期望集合计算共用，§21.1）：forward（入口/中间跳）、
// bridge（反向链下游机：上一跳 tunnel_uuid 非空）、portal（反向链上游机：本跳
// tunnel_uuid 非空）。返回顺序即拆除顺序。
func ChainHopPieces(hops []ChainHop, i int) []string {
	kinds := []string{}
	if hops[i].Role != HopRoleExit {
		kinds = append(kinds, shared.HopKindForward)
	}
	if i > 0 && hops[i-1].TunnelUUID != "" {
		kinds = append(kinds, shared.HopKindBridge)
	}
	if hops[i].TunnelUUID != "" {
		kinds = append(kinds, shared.HopKindPortal)
	}
	return kinds
}

// ChainExitNodeIDs 返回全部链出口业务节点 id 集合（订阅排除单机条目用，§21）。
func (s *Store) ChainExitNodeIDs(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT service_node_id FROM chains WHERE service_node_id!=0 AND deleted_at IS NULL
		UNION SELECT json_extract(r.snapshot,'$.service_node_id') FROM chains c
		JOIN chain_revisions r ON r.id=c.published_revision_id
		WHERE c.deleted_at IS NULL AND json_extract(r.snapshot,'$.service_node_id')>0`)
	if err != nil {
		return nil, fmt.Errorf("list chain exit nodes: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan chain exit node: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ServiceSharedExitNodeIDs 返回 hy2 出口共享链（service_endpoint_id != 0）的出口业务
// 节点 id 集合（P4，评审 #2）：这些节点的监听由共享端点承载（节点自身 vc.Port=0、
// 经阶段 1 镜像 realized 转 active），repair/rebuild 的 apply_node 重放必须排除，
// 否则 agent 会建第二个 hy2 inbound 并对同一 port_hop 段重复建 DNAT。
func (s *Store) ServiceSharedExitNodeIDs(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT DISTINCT service_node_id FROM chains
			WHERE service_node_id != 0 AND service_endpoint_id != 0 AND deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("list service-shared exit nodes: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan service-shared exit node: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// CommandsByType 列出指定类型的全部命令（链编排器从 commands 表推导 piece 进度用，§21.1）。
func (s *Store) CommandsByType(ctx context.Context, typ string) ([]Command, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, data, status, attempts
		 FROM commands WHERE type = ? ORDER BY id`, typ)
	if err != nil {
		return nil, fmt.Errorf("list commands by type: %w", err)
	}
	defer rows.Close()
	out := []Command{}
	for rows.Next() {
		var c Command
		var data string
		if err := rows.Scan(
			&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data, &c.Status, &c.Attempts,
		); err != nil {
			return nil, fmt.Errorf("scan command: %w", err)
		}
		c.Data = json.RawMessage(data)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChainServerEdge 是已发布链修订中的一个跳间服务器连接关系（上游 hop → 下游 hop）。
type ChainServerEdge struct {
	ChainID            int64
	UpstreamServerID   int64
	DownstreamServerID int64
}

// PublishedChainServerEdges 一次查询读取全部已发布链修订，返回 hop[i-1] → hop[i]
// 的服务器拓扑边（供在线快照逐服务器中继地址过滤构建，避免按链 N+1 查询）。
func (s *Store) PublishedChainServerEdges(ctx context.Context) ([]ChainServerEdge, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT c.id, r.snapshot FROM chains c
		JOIN chain_revisions r ON r.id = c.published_revision_id
		WHERE c.deleted_at IS NULL AND c.published_revision_id <> 0 ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("list published chain edges: %w", err)
	}
	defer rows.Close()
	var out []ChainServerEdge
	for rows.Next() {
		var chainID int64
		var raw []byte
		if err := rows.Scan(&chainID, &raw); err != nil {
			return nil, fmt.Errorf("scan published chain edge: %w", err)
		}
		var snapshot ChainRevisionSnapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil || len(snapshot.Hops) < 2 {
			continue
		}
		for i := 1; i < len(snapshot.Hops); i++ {
			upstreamID := snapshot.Hops[i-1].ServerID
			downstreamID := snapshot.Hops[i].ServerID
			if upstreamID <= 0 || downstreamID <= 0 || upstreamID == downstreamID {
				continue
			}
			out = append(out, ChainServerEdge{
				ChainID: chainID, UpstreamServerID: upstreamID, DownstreamServerID: downstreamID,
			})
		}
	}
	return out, rows.Err()
}
