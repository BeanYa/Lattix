package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"lattix/shared"
)

const (
	EndpointStatusPending  = "pending"
	EndpointStatusApplying = "applying"
	EndpointStatusActive   = "active"
	EndpointStatusFailed   = "failed"
)

var ErrEndpointConflict = errors.New("shared endpoint port conflicts with an incompatible managed listener")

type SharedEndpoint struct {
	ID                int64
	ServerID          int64
	Protocol          string
	Port              int
	ProfileHash       string
	ConfigTemplate    json.RawMessage
	RealizedConfig    json.RawMessage
	LastApplyResultID int64
	Status            string
	Error             string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

const endpointCols = `id, server_id, protocol, port, profile_hash, config_template,
	realized_config, last_apply_result_id, status, error, created_at, updated_at`

func scanEndpoint(row interface{ Scan(...any) error }) (*SharedEndpoint, error) {
	var endpoint SharedEndpoint
	var template string
	var realized sql.NullString
	if err := row.Scan(&endpoint.ID, &endpoint.ServerID, &endpoint.Protocol, &endpoint.Port,
		&endpoint.ProfileHash, &template, &realized, &endpoint.LastApplyResultID, &endpoint.Status, &endpoint.Error,
		&endpoint.CreatedAt, &endpoint.UpdatedAt); err != nil {
		return nil, err
	}
	endpoint.ConfigTemplate = json.RawMessage(template)
	if realized.Valid {
		endpoint.RealizedConfig = json.RawMessage(realized.String)
	}
	return &endpoint, nil
}

func (s *Store) SharedEndpointByID(ctx context.Context, id int64) (*SharedEndpoint, error) {
	endpoint, err := scanEndpoint(s.conn.QueryRowContext(ctx,
		`SELECT `+endpointCols+` FROM shared_endpoints WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return endpoint, err
}

// EnsureSharedEndpoint 入口侧 vless 共享端点用（hy2 出口共享见
// EnsureProtocolSharedEndpoint）：返回服务器上某端口的共享监听——同端口已有
// vless 监听时无论 profile 一律并入（入口参数以首位占用者为准）；同端口不同
// 协议视为冲突；未受管的 OS 监听由 Agent 绑定探测事后发现。
func (s *Store) EnsureSharedEndpoint(ctx context.Context, serverID int64, protocol string, port int,
	profileHash string, config json.RawMessage) (*SharedEndpoint, bool, error) {
	if serverID <= 0 || profileHash == "" || !json.Valid(config) {
		return nil, false, fmt.Errorf("invalid shared endpoint")
	}
	if port > 0 {
		rows, err := s.conn.QueryContext(ctx, `SELECT `+endpointCols+`
			FROM shared_endpoints WHERE server_id=? AND port=? ORDER BY id`, serverID, port)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			endpoint, err := scanEndpoint(rows)
			if err != nil {
				return nil, false, err
			}
			if endpoint.Protocol != protocol {
				return nil, false, ErrEndpointConflict
			}
			return endpoint, false, nil
		}
	}
	if port == 0 {
		endpoint, err := scanEndpoint(s.conn.QueryRowContext(ctx, `SELECT `+endpointCols+`
			FROM shared_endpoints WHERE server_id=? AND profile_hash=? AND protocol=? ORDER BY
			CASE status WHEN 'active' THEN 0 WHEN 'applying' THEN 1 ELSE 2 END, id LIMIT 1`,
			serverID, profileHash, protocol))
		if err == nil {
			return endpoint, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	result, err := s.conn.ExecContext(ctx, `INSERT INTO shared_endpoints
		(server_id, protocol, port, profile_hash, config_template) VALUES (?, ?, ?, ?, ?)`,
		serverID, protocol, port, profileHash, string(config))
	if err != nil {
		return nil, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	endpoint, err := s.SharedEndpointByID(ctx, id)
	return endpoint, true, err
}

// EnsureProtocolSharedEndpoint 返回服务器上指定协议的共享监听（hy2 出口侧共享，
// spec §3.2：同机多条 hy2 链共享同一监听与端口段，首条链路的证书/混淆/带宽/段参数
// 为准）：存在 pending/applying/active 的同协议端点即并入（显式 port 也并入，
// 端口以既有监听为准），否则以 config 创建。返回 (endpoint, created, error)。
func (s *Store) EnsureProtocolSharedEndpoint(ctx context.Context, serverID int64, protocol string,
	port int, config json.RawMessage) (*SharedEndpoint, bool, error) {
	if serverID <= 0 || protocol == "" || !json.Valid(config) {
		return nil, false, fmt.Errorf("invalid protocol shared endpoint")
	}
	existing, err := s.ProtocolSharedEndpoint(ctx, serverID, protocol)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	result, err := s.conn.ExecContext(ctx, `INSERT INTO shared_endpoints
		(server_id, protocol, port, profile_hash, config_template) VALUES (?, ?, ?, ?, ?)`,
		serverID, protocol, port, protocol, string(config)) // profile_hash 无并入语义，存协议名占位
	if err != nil {
		return nil, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	endpoint, err := s.SharedEndpointByID(ctx, id)
	return endpoint, true, err
}

// ProtocolSharedEndpoint selects the listener that EnsureProtocolSharedEndpoint
// reuses, so a caller can validate a requested graph before provisioning.
func (s *Store) ProtocolSharedEndpoint(ctx context.Context, serverID int64, protocol string) (*SharedEndpoint, error) {
	ep, err := scanEndpoint(s.conn.QueryRowContext(ctx, `SELECT `+endpointCols+`
		FROM shared_endpoints WHERE server_id=? AND protocol=? AND status IN ('pending','applying','active')
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'applying' THEN 1 ELSE 2 END, id LIMIT 1`, serverID, protocol))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return ep, err
}

// EnsureSharedEndpointInRanges 类似 EnsureSharedEndpoint，但复用已有端口时要求其落在 ranges 内
// （空 ranges = 不限制）；当原端点端口因服务器转为受限 NAT 而越界时新建 port=0 端点以重分配端口。
func (s *Store) EnsureSharedEndpointInRanges(ctx context.Context, serverID int64, protocol string,
	profileHash string, config json.RawMessage, ranges []shared.PortRange) (*SharedEndpoint, bool, error) {
	if serverID <= 0 || profileHash == "" || !json.Valid(config) {
		return nil, false, fmt.Errorf("invalid shared endpoint")
	}
	rows, err := s.conn.QueryContext(ctx, `SELECT `+endpointCols+`
		FROM shared_endpoints WHERE server_id=? AND profile_hash=? AND protocol=? ORDER BY
		CASE status WHEN 'active' THEN 0 WHEN 'applying' THEN 1 ELSE 2 END, id`,
		serverID, profileHash, protocol)
	if err != nil {
		return nil, false, err
	}
	var match *SharedEndpoint
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		if ep.Port == 0 || len(ranges) == 0 || shared.InListenRanges(ranges, ep.Port) {
			match = ep
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, err
	}
	rows.Close()
	if match != nil {
		return match, false, nil
	}
	result, err := s.conn.ExecContext(ctx, `INSERT INTO shared_endpoints
		(server_id, protocol, port, profile_hash, config_template) VALUES (?, ?, 0, ?, ?)`,
		serverID, protocol, profileHash, string(config))
	if err != nil {
		return nil, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	endpoint, err := s.SharedEndpointByID(ctx, id)
	return endpoint, true, err
}

// EnsureProtocolSharedEndpointInRanges 类似 EnsureProtocolSharedEndpoint，但校验既有同协议端点的
// 端口与 hy2 跳跃段是否满足当前范围与入站/跳跃能力；不兼容时新建 port=0 端点。
func (s *Store) EnsureProtocolSharedEndpointInRanges(ctx context.Context, serverID int64, protocol string,
	config json.RawMessage, ranges []shared.PortRange, allowPortHop bool) (*SharedEndpoint, bool, error) {
	if serverID <= 0 || protocol == "" || !json.Valid(config) {
		return nil, false, fmt.Errorf("invalid protocol shared endpoint")
	}
	rows, err := s.conn.QueryContext(ctx, `SELECT `+endpointCols+`
		FROM shared_endpoints WHERE server_id=? AND protocol=? AND status IN ('pending','applying','active')
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'applying' THEN 1 ELSE 2 END, id`,
		serverID, protocol)
	if err != nil {
		return nil, false, err
	}
	var match *SharedEndpoint
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		if ep.Port > 0 && len(ranges) > 0 && !shared.InListenRanges(ranges, ep.Port) {
			continue
		}
		var cfg struct {
			PortHop string `json:"port_hop"`
		}
		_ = json.Unmarshal(ep.ConfigTemplate, &cfg)
		if cfg.PortHop != "" {
			if !allowPortHop {
				continue
			}
			if len(ranges) > 0 {
				start, end, parseErr := shared.ParsePortHop(cfg.PortHop)
				if parseErr != nil || !shared.SpanInListenRanges(ranges, start, end) {
					continue
				}
			}
		}
		match = ep
		break
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, err
	}
	rows.Close()
	if match != nil {
		return match, false, nil
	}
	result, err := s.conn.ExecContext(ctx, `INSERT INTO shared_endpoints
		(server_id, protocol, port, profile_hash, config_template) VALUES (?, ?, 0, ?, ?)`,
		serverID, protocol, protocol, string(config))
	if err != nil {
		return nil, false, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	endpoint, err := s.SharedEndpointByID(ctx, id)
	return endpoint, true, err
}

// DeleteSharedEndpointIfUnused 在确认没有任何未删链或当前/已发布修订仍引用该共享端点时，
// 清除其流量汇总并删除端点行，防止已废弃的越界监听留在 Agent 或占用统计中。
func (s *Store) DeleteSharedEndpointIfUnused(ctx context.Context, id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var refs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chains c
		WHERE c.deleted_at IS NULL AND (
			c.endpoint_id = ? OR c.service_endpoint_id = ?
			OR EXISTS (
				SELECT 1 FROM chain_revisions r
				WHERE (r.id = c.published_revision_id OR r.id = c.desired_revision_id)
				AND (json_extract(r.snapshot, '$.endpoint_id') = ? OR json_extract(r.snapshot, '$.service_endpoint_id') = ?)
			)
		)`, id, id, id, id).Scan(&refs); err != nil {
		return false, err
	}
	if refs > 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM endpoint_traffic_totals WHERE endpoint_id=?`, id); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM shared_endpoints WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetSharedEndpointApplying 端点进入 applying（部署命令已下发/在途）。
// pending/failed/applying/active 均可转入：applying 幂等（重连自愈重复 reconcile 在途端点），
// active 为路由变化后重新部署（如删链后 reconcile 更新聚合路由）。
func (s *Store) SetSharedEndpointApplying(ctx context.Context, id int64) error {
	result, err := s.conn.ExecContext(ctx, `UPDATE shared_endpoints SET status=?, error='',
		updated_at=CURRENT_TIMESTAMP WHERE id=? AND status IN (?, ?, ?, ?)`,
		EndpointStatusApplying, id, EndpointStatusPending, EndpointStatusFailed,
		EndpointStatusApplying, EndpointStatusActive)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: endpoint %d cannot transition to applying", ErrStateTransition, id)
	}
	return nil
}

func (s *Store) SetSharedEndpointActive(ctx context.Context, id int64, realized json.RawMessage) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ep, err := scanEndpoint(tx.QueryRowContext(ctx, `SELECT `+endpointCols+` FROM shared_endpoints WHERE id=?`, id))
	if err != nil {
		return err
	}
	if ep.Status != EndpointStatusPending && ep.Status != EndpointStatusApplying && ep.Status != EndpointStatusActive {
		return fmt.Errorf("%w: endpoint %d cannot transition to active", ErrStateTransition, id)
	}
	if err := setSharedEndpointActiveTx(ctx, tx, ep, realized); err != nil {
		return err
	}
	if ep.Status != EndpointStatusActive {
		if err := enqueuePublishOutboxTx(ctx, tx, fmt.Sprintf("endpoint:%d:publish", id),
			OutboxKindEndpointPublished, id, map[string]any{"endpoint_id": id, "status": EndpointStatusActive}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ApplySharedEndpointResult applies only outcomes newer than the last accepted
// command. A successful newer command can supersede an earlier failed apply.
// The watermark, endpoint state, and any command-owned entry revision task
// commit together. Stale results still finish their own task without rewriting
// the endpoint or a replacement retry command.
func (s *Store) ApplySharedEndpointResult(ctx context.Context, id, commandID int64, success bool, detail string, realized json.RawMessage) (*SharedEndpoint, bool, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	ep, err := scanEndpoint(tx.QueryRowContext(ctx, `SELECT `+endpointCols+` FROM shared_endpoints WHERE id=?`, id))
	if err != nil {
		return nil, false, err
	}
	applied := commandID > ep.LastApplyResultID
	if applied {
		if success {
			err = setSharedEndpointActiveTx(ctx, tx, ep, realized)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE shared_endpoints SET status=?, error=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, EndpointStatusFailed, detail, id)
		}
		if err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE shared_endpoints SET last_apply_result_id=? WHERE id=?`, commandID, id); err != nil {
			return nil, false, err
		}
		targetStatus := EndpointStatusFailed
		if success {
			targetStatus = EndpointStatusActive
		}
		if ep.Status != targetStatus {
			if err := enqueuePublishOutboxTx(ctx, tx, fmt.Sprintf("endpoint:%d:apply:%d", id, commandID),
				OutboxKindEndpointPublished, id, map[string]any{
					"endpoint_id": id, "status": targetStatus, "command_id": commandID, "success": success,
				}); err != nil {
				return nil, false, err
			}
		}
	}
	// A tracked entry confirmation and its endpoint outcome are one receipt.
	// Correlate by command ID so an old receipt cannot finish a retried task.
	// Even a newer ordinary success cannot confirm this revision's route.
	if success && !applied && (ep.LastApplyResultID != commandID || ep.Status != EndpointStatusActive) {
		success = false
		detail = fmt.Sprintf("共享入口已有更新的部署结果（%s）：%s", ep.Status, ep.Error)
	}
	taskStatus := RevisionTaskAcked
	taskDetail := ""
	if !success {
		taskStatus, taskDetail = RevisionTaskFailed, detail
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE command_id=? AND kind=? AND status IN (?, ?)`,
		taskStatus, taskDetail, commandID, RevisionPieceEntry, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return ep, applied, nil
}

func setSharedEndpointActiveTx(ctx context.Context, tx sqlTx, ep *SharedEndpoint, realized json.RawMessage) error {
	var value struct {
		Port int `json:"port"`
	}
	if err := json.Unmarshal(realized, &value); err != nil || value.Port <= 0 {
		return fmt.Errorf("invalid shared endpoint realized config")
	}
	var conflictID int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM shared_endpoints
		WHERE server_id=? AND port=? AND id<>? LIMIT 1`, ep.ServerID, value.Port, ep.ID).Scan(&conflictID)
	if err == nil {
		return fmt.Errorf("%w: endpoint %d already owns port %d", ErrEndpointConflict, conflictID, value.Port)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// 保留合并（P2 遗留清理）：新一轮 realized 未携带 encryption（非 Encryption 模板重发
	// 或旧 agent 回写）时沿用库中已生效值，避免清空订阅依赖的 encryption 字段。
	realized = mergeEndpointRealized(realized, ep.RealizedConfig)
	_, err = tx.ExecContext(ctx, `UPDATE shared_endpoints SET port=?, realized_config=?, status=?,
		error='', updated_at=CURRENT_TIMESTAMP WHERE id=?`, value.Port, string(realized), EndpointStatusActive, ep.ID)
	return err
}

// mergeEndpointRealized 回写端点 realized 时保留既有 encryption：新值为空且旧值非空则沿用。
func mergeEndpointRealized(next, prev json.RawMessage) json.RawMessage {
	var n, p struct {
		Encryption string `json:"encryption"`
	}
	if json.Unmarshal(next, &n) != nil || n.Encryption != "" {
		return next
	}
	if json.Unmarshal(prev, &p) != nil || p.Encryption == "" {
		return next
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(next, &m) != nil {
		return next
	}
	enc, _ := json.Marshal(p.Encryption)
	m["encryption"] = enc
	merged, err := json.Marshal(m)
	if err != nil {
		return next
	}
	return merged
}

// SetSharedEndpointFailed 端点部署失败，携带错误详情。
// pending/applying/active 均可转入（active 失败保留：新一次部署失败定位到端点）。
func (s *Store) SetSharedEndpointFailed(ctx context.Context, id int64, message string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE shared_endpoints SET status=?, error=?,
		updated_at=CURRENT_TIMESTAMP WHERE id=? AND status IN (?, ?, ?)`,
		EndpointStatusFailed, message, id, EndpointStatusPending, EndpointStatusApplying, EndpointStatusActive)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: endpoint %d cannot transition to failed", ErrStateTransition, id)
	}
	if err := enqueuePublishOutboxTx(ctx, tx, fmt.Sprintf("endpoint:%d:failed", id),
		OutboxKindEndpointPublished, id, map[string]any{"endpoint_id": id, "status": EndpointStatusFailed}); err != nil {
		return err
	}
	return tx.Commit()
}

// SetSharedEndpointPending 将端点重置为 pending 并清除 realized 配置
// （最后一条路由链删除后下发 remove 命令时使用；端点记录保留供后续复用）。
// applying/active/failed 可复位（在途/生效/失败端点均可回到待部署）。
func (s *Store) SetSharedEndpointPending(ctx context.Context, id int64) error {
	result, err := s.conn.ExecContext(ctx, `UPDATE shared_endpoints SET status=?, realized_config=NULL,
		error='', updated_at=CURRENT_TIMESTAMP WHERE id=? AND status IN (?, ?, ?)`,
		EndpointStatusPending, id, EndpointStatusApplying, EndpointStatusActive, EndpointStatusFailed)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: endpoint %d cannot transition to pending", ErrStateTransition, id)
	}
	return nil
}

type UserChainAssignment struct {
	ID         int64
	UserID     int64
	ChainID    int64
	EndpointID int64
	AccessUUID string
	UserUUID   string
	CreatedAt  time.Time
}

// Identity 返回共享端点 xray 用户身份（email，dispatch 生成客户端 email 与路由 user）：
// 直接分配 → access:<assignment_id>；分组派生（ID=0）→ group:<user_uuid>:<chain_id>。
// 分组身份与直接身份前缀互斥，且按（用户,链路）唯一，不会在 xray 用户表中碰撞。
func (a UserChainAssignment) Identity() string {
	if a.ID == 0 {
		return fmt.Sprintf("group:%s:%d", a.UserUUID, a.ChainID)
	}
	return fmt.Sprintf("access:%d", a.ID)
}

func (s *Store) UserChainAssignments(ctx context.Context, userID int64) ([]UserChainAssignment, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT a.id, a.user_id, a.chain_id, c.endpoint_id,
		a.access_uuid, a.created_at FROM user_chain_assignments a
		JOIN chains c ON c.id=a.chain_id WHERE a.user_id=? AND c.deleted_at IS NULL ORDER BY a.chain_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserChainAssignment
	for rows.Next() {
		var item UserChainAssignment
		if err := rows.Scan(&item.ID, &item.UserID, &item.ChainID, &item.EndpointID,
			&item.AccessUUID, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ActiveEndpointAssignments returns every active client routed by one shared
// endpoint in a single query. This is the hot path for complete endpoint
// reconciliation, so it must not scale queries with the number of users.
// 分组用户（属于任意用户分组）的生效客户端来自分组派生链路（确定性 UUIDv5）；
// 其直接 user_chain_assignments 行被遮蔽。直接分配部分排除分组成员避免重复。
func (s *Store) ActiveEndpointAssignments(ctx context.Context, endpointID int64, now time.Time) ([]UserChainAssignment, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT a.id, a.user_id, a.chain_id, c.endpoint_id,
		a.access_uuid, u.uuid, a.created_at FROM user_chain_assignments a
		JOIN chains c ON c.id=a.chain_id
		JOIN users u ON u.id=a.user_id
		WHERE c.endpoint_id=? AND c.deleted_at IS NULL AND u.expired=0 AND u.disabled=0 AND u.quota_exhausted=0
		AND (u.effective_at IS NULL OR u.effective_at <= ?)
		AND NOT EXISTS (SELECT 1 FROM user_group_members g WHERE g.user_id = a.user_id)
		ORDER BY a.chain_id, a.id`, endpointID, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserChainAssignment{}
	for rows.Next() {
		var item UserChainAssignment
		if err := rows.Scan(&item.ID, &item.UserID, &item.ChainID, &item.EndpointID,
			&item.AccessUUID, &item.UserUUID, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	groupRows, err := s.conn.QueryContext(ctx, `SELECT DISTINCT u.id, u.uuid, lgc.chain_id, c.endpoint_id
		FROM user_group_members ugm
		JOIN user_group_links ugl ON ugl.user_group_id = ugm.user_group_id
		JOIN link_group_chains lgc ON lgc.group_id = ugl.link_group_id
		JOIN chains c ON c.id = lgc.chain_id
		JOIN users u ON u.id = ugm.user_id
		WHERE c.endpoint_id=? AND c.deleted_at IS NULL AND u.expired=0 AND u.disabled=0 AND u.quota_exhausted=0
		AND (u.effective_at IS NULL OR u.effective_at <= ?)
		ORDER BY lgc.chain_id, u.id`, endpointID, now.Unix())
	if err != nil {
		return nil, err
	}
	defer groupRows.Close()
	for groupRows.Next() {
		var item UserChainAssignment
		var userUUID string
		if err := groupRows.Scan(&item.UserID, &userUUID, &item.ChainID, &item.EndpointID); err != nil {
			return nil, err
		}
		item.UserUUID = userUUID
		item.AccessUUID = GroupAccessUUID(userUUID, item.ChainID)
		out = append(out, item)
	}
	if err := groupRows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ChainID != out[j].ChainID {
			return out[i].ChainID < out[j].ChainID
		}
		return out[i].UserID < out[j].UserID
	})
	return out, nil
}

func (s *Store) UserChainIDs(ctx context.Context, userID int64) ([]int64, error) {
	assignments, err := s.UserChainAssignments(ctx, userID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(assignments))
	for _, assignment := range assignments {
		ids = append(ids, assignment.ChainID)
	}
	return ids, nil
}

// ValidateAssignableChains verifies the complete requested set before the
// panel changes any legacy node assignments in the same request.
// 可分配 = 入口共享端点链（endpoint_id）或端到端 hy2 出口共享链（service_endpoint_id，P4）。
func (s *Store) ValidateAssignableChains(ctx context.Context, chainIDs []int64) error {
	seen := make(map[int64]bool, len(chainIDs))
	for _, chainID := range chainIDs {
		if seen[chainID] {
			continue
		}
		seen[chainID] = true
		var endpointID, serviceEndpointID int64
		if err := s.conn.QueryRowContext(ctx, `SELECT endpoint_id, service_endpoint_id FROM chains
			WHERE id=? AND deleted_at IS NULL`, chainID).Scan(&endpointID, &serviceEndpointID); err != nil {
			return fmt.Errorf("chain %d is not assignable: %w", chainID, err)
		}
		if endpointID == 0 && serviceEndpointID == 0 {
			return fmt.Errorf("chain %d has no shared endpoint", chainID)
		}
	}
	return nil
}

// SetUserChains replaces direct user-to-chain assignments while preserving
// access UUIDs for unchanged rows.
func (s *Store) SetUserChains(ctx context.Context, userID int64, chainIDs []int64) (added, removed []UserChainAssignment, err error) {
	if err := s.ValidateAssignableChains(ctx, chainIDs); err != nil {
		return nil, nil, err
	}
	current, err := s.UserChainAssignments(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	want := make(map[int64]bool, len(chainIDs))
	for _, id := range chainIDs {
		want[id] = true
	}
	have := make(map[int64]UserChainAssignment, len(current))
	for _, assignment := range current {
		have[assignment.ChainID] = assignment
		if !want[assignment.ChainID] {
			removed = append(removed, assignment)
		}
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	for _, assignment := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_chain_assignments WHERE id=?`, assignment.ID); err != nil {
			return nil, nil, err
		}
	}
	for chainID := range want {
		if _, ok := have[chainID]; ok {
			continue
		}
		var endpointID int64
		if err := tx.QueryRowContext(ctx, `SELECT endpoint_id FROM chains
			WHERE id=? AND deleted_at IS NULL`, chainID).Scan(&endpointID); err != nil {
			return nil, nil, fmt.Errorf("chain %d is not assignable: %w", chainID, err)
		}
		accessUUID := uuid.NewString()
		result, err := tx.ExecContext(ctx, `INSERT INTO user_chain_assignments
			(user_id, chain_id, access_uuid) VALUES (?, ?, ?)`, userID, chainID, accessUUID)
		if err != nil {
			return nil, nil, err
		}
		id, _ := result.LastInsertId()
		added = append(added, UserChainAssignment{ID: id, UserID: userID, ChainID: chainID,
			EndpointID: endpointID, AccessUUID: accessUUID})
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	sort.Slice(added, func(i, j int) bool { return added[i].ChainID < added[j].ChainID })
	return added, removed, nil
}

// UserUUIDByAssignment 返回共享端点分配（user_chain_assignments）所属的用户 UUID。
// 用于把 xray 共享端点身份（access:<assignment_id>）映射回业务用户（在线用户快照）。
func (s *Store) UserUUIDByAssignment(ctx context.Context, assignmentID int64) (string, error) {
	var uuid string
	err := s.conn.QueryRowContext(ctx,
		`SELECT u.uuid FROM user_chain_assignments a JOIN users u ON u.id=a.user_id WHERE a.id=?`,
		assignmentID).Scan(&uuid)
	return uuid, err
}

// SharedEndpointsByServer 返回指定服务器上的全部共享端点（端口段收窄越界校验用）。
func (s *Store) SharedEndpointsByServer(ctx context.Context, serverID int64) ([]SharedEndpoint, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+endpointCols+` FROM shared_endpoints WHERE server_id=? ORDER BY id`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var endpoints []SharedEndpoint
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, *ep)
	}
	return endpoints, rows.Err()
}

// ReferencedEndpointIDs 返回指定服务器上仍被至少一条有效链引用的共享端点 ID 集合：
// 有效链 = 未删除且非 invalid/exchange_failed；引用来源 = 链的 published revision 快照、
// 未取消且无 rollback 记录的 desired revision 快照，或链表当前 endpoint/service_endpoint。
// 未被任何有效链引用的孤儿 Pending/Failed 端点（如回滚清理后被新编辑/删链/失效删除
// rollback 行的失败 revision 新端点）不得被 60s/重连自愈重新部署成空监听。
func (s *Store) ReferencedEndpointIDs(ctx context.Context, serverID int64) (map[int64]bool, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT DISTINCT CAST(je.value AS INTEGER)
		FROM chains c
		JOIN chain_revisions r ON json_valid(r.snapshot) AND (
			r.id = c.published_revision_id
			OR (
				r.id = c.desired_revision_id AND r.status <> ?
				AND NOT EXISTS (SELECT 1 FROM chain_revision_rollbacks rb WHERE rb.revision_id = r.id)
			)
		), json_each(json_array(
			COALESCE(CAST(json_extract(r.snapshot, '$.endpoint_id') AS INTEGER), 0),
			COALESCE(CAST(json_extract(r.snapshot, '$.service_endpoint_id') AS INTEGER), 0)
		)) je
		WHERE c.deleted_at IS NULL AND c.status NOT IN (?, ?, ?)
		  AND CAST(je.value AS INTEGER) IN (SELECT id FROM shared_endpoints WHERE server_id = ?)
		UNION
		SELECT c.endpoint_id FROM chains c
		WHERE c.deleted_at IS NULL AND c.status NOT IN (?, ?, ?)
		  AND c.endpoint_id IN (SELECT id FROM shared_endpoints WHERE server_id = ?)
		UNION
		SELECT c.service_endpoint_id FROM chains c
		WHERE c.deleted_at IS NULL AND c.status NOT IN (?, ?, ?)
		  AND c.service_endpoint_id IN (SELECT id FROM shared_endpoints WHERE server_id = ?)`,
		RevisionStatusCancelled,
		ChainStatusDeleted, ChainStatusInvalid, ChainStatusExchangeFailed, serverID,
		ChainStatusDeleted, ChainStatusInvalid, ChainStatusExchangeFailed, serverID,
		ChainStatusDeleted, ChainStatusInvalid, ChainStatusExchangeFailed, serverID)
	if err != nil {
		return nil, fmt.Errorf("query referenced endpoints: %w", err)
	}
	defer rows.Close()
	referenced := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id > 0 {
			referenced[id] = true
		}
	}
	return referenced, rows.Err()
}

// NonActiveEndpointsByServer 返回指定服务器上状态非 active 且仍被有效链引用的共享端点
// （自愈补发用）：未被引用的孤儿 Pending/Failed 端点不会被 60s/重连自愈复活。
func (s *Store) NonActiveEndpointsByServer(ctx context.Context, serverID int64) ([]SharedEndpoint, error) {
	referenced, err := s.ReferencedEndpointIDs(ctx, serverID)
	if err != nil {
		return nil, err
	}
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+endpointCols+` FROM shared_endpoints WHERE server_id=? AND status<>?`, serverID, EndpointStatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var endpoints []SharedEndpoint
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		if !referenced[ep.ID] {
			continue
		}
		endpoints = append(endpoints, *ep)
	}
	return endpoints, rows.Err()
}

// ChainIDsByEndpoint 返回使用指定共享端点的链 ID 列表（端点→链状态联动用）。
func (s *Store) ChainIDsByEndpoint(ctx context.Context, endpointID int64) ([]int64, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id FROM chains WHERE endpoint_id=? AND status IN (?, ?, ?)`,
		endpointID, ChainStatusActive, ChainStatusDegraded, ChainStatusCleanupPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// StagedEntryEndpointRevisions returns the desired routes whose downstream
// components are ready, while their published routes still serve the old endpoint.
func (s *Store) StagedEntryEndpointRevisions(ctx context.Context, endpointID int64) (map[int64]*ChainRevision, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT r.id,r.chain_id,r.revision_no,r.status,r.forced,r.snapshot,r.error,r.created_at,r.published_at
		FROM chains c JOIN chain_revisions r ON r.id=c.desired_revision_id
		WHERE c.status IN (?, ?, ?, ?) AND json_extract(r.snapshot,'$.entry_endpoint_staged')=1
		AND json_extract(r.snapshot,'$.endpoint_id')=?
		AND NOT EXISTS (SELECT 1 FROM chain_revision_rollbacks rb WHERE rb.revision_id=r.id)`,
		ChainStatusApplying, ChainStatusActiveUnconfirmed, ChainStatusActive, ChainStatusDegraded, endpointID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	revisions := map[int64]*ChainRevision{}
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		revisions[r.ChainID] = r
	}
	return revisions, rows.Err()
}

// EndpointChainCount 返回引用端点的未删链数量（entry_shared 聚合用；
// 不沿用 ChainIDsByEndpoint——它只统计处于运行时状态的链）。
func (s *Store) EndpointChainCount(ctx context.Context, endpointID int64) (int, error) {
	var count int
	err := s.conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM chains WHERE endpoint_id=? AND deleted_at IS NULL`, endpointID).Scan(&count)
	return count, err
}

// SharedEndpointReferencedByOthers 报告端点是否仍被失败 revision 之外的链/修订引用
// （回滚清理失败 revision 新增端点时区分「无其他引用 → 下线监听」与「共享 → reconcile 移除路由」）。
func (s *Store) SharedEndpointReferencedByOthers(ctx context.Context, endpointID, excludeRevisionID int64) (bool, error) {
	var refs int
	err := s.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM chains c
		WHERE c.deleted_at IS NULL AND (
			c.endpoint_id = ? OR c.service_endpoint_id = ?
			OR EXISTS (
				SELECT 1 FROM chain_revisions r WHERE r.id = c.published_revision_id
				AND (json_extract(r.snapshot, '$.endpoint_id') = ? OR json_extract(r.snapshot, '$.service_endpoint_id') = ?)
			)
			OR EXISTS (
				SELECT 1 FROM chain_revisions r WHERE r.id = c.desired_revision_id AND r.id <> ?
				AND NOT EXISTS (SELECT 1 FROM chain_revision_rollbacks rb WHERE rb.revision_id = r.id)
				AND (json_extract(r.snapshot, '$.endpoint_id') = ? OR json_extract(r.snapshot, '$.service_endpoint_id') = ?)
			)
		)`, endpointID, endpointID, endpointID, endpointID, excludeRevisionID, endpointID, endpointID).Scan(&refs)
	if err != nil {
		return false, err
	}
	return refs > 0, nil
}

// RollbackExclusiveEndpointIDs 返回该服务器上属于失败 revision 回滚清理集合、且无其他
// 已发布/活跃链引用的端点 ID 集合：60s 端点自愈与重连自愈必须排除它们，防止把已回滚
// 清理（remove_shared_endpoint）的端点重新 ReconcileSharedEndpoint 复活监听；新编辑/Retry
// 删除回滚状态后端点自动恢复参与部署。
func (s *Store) RollbackExclusiveEndpointIDs(ctx context.Context, serverID int64) (map[int64]bool, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT DISTINCT CAST(je.value AS INTEGER), rb.revision_id
		FROM chain_revision_rollbacks rb, json_each(rb.cleanup_endpoint_ids) je
		JOIN shared_endpoints ep ON ep.id = CAST(je.value AS INTEGER)
		WHERE ep.server_id = ? AND CAST(je.value AS INTEGER) > 0`, serverID)
	if err != nil {
		return nil, fmt.Errorf("query rollback cleanup endpoints: %w", err)
	}
	type pair struct{ endpointID, revisionID int64 }
	var pairs []pair
	for rows.Next() {
		var item pair
		if err := rows.Scan(&item.endpointID, &item.revisionID); err != nil {
			rows.Close()
			return nil, err
		}
		pairs = append(pairs, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	excluded := map[int64]bool{}
	checked := map[pair]bool{}
	for _, item := range pairs {
		if excluded[item.endpointID] || checked[item] {
			continue
		}
		checked[item] = true
		referenced, err := s.SharedEndpointReferencedByOthers(ctx, item.endpointID, item.revisionID)
		if err != nil {
			return nil, err
		}
		if !referenced {
			excluded[item.endpointID] = true
		}
	}
	return excluded, nil
}

func (s *Store) SharedEndpointIDsForAssignments(assignments ...[]UserChainAssignment) []int64 {
	set := map[int64]bool{}
	for _, list := range assignments {
		for _, assignment := range list {
			if assignment.EndpointID > 0 {
				set[assignment.EndpointID] = true
			}
		}
	}
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// ChainsByServiceEndpoint 返回引用指定出口共享监听（service_endpoint_id）的未删链（P4）。
func (s *Store) ChainsByServiceEndpoint(ctx context.Context, endpointID int64) ([]Chain, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+chainCols+` FROM chains WHERE service_endpoint_id=? AND deleted_at IS NULL ORDER BY id`, endpointID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chain
	for rows.Next() {
		c, err := scanChain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ActiveServiceEndpointUsers 返回端到端 hy2 链（引用该出口共享监听且无入口端点）的
// 业务用户 UUID 全集：直接分配 + 分组派生（镜像 ActiveEndpointAssignments 的生效规则：
// 排除 expired/disabled/quota_exhausted/未生效，分组成员的直接分配被分组派生遮蔽），供出口监听 users 填充。
func (s *Store) ActiveServiceEndpointUsers(ctx context.Context, endpointID int64, now time.Time) ([]string, error) {
	set := map[string]bool{}
	rows, err := s.conn.QueryContext(ctx, `SELECT u.uuid FROM user_chain_assignments a
		JOIN chains c ON c.id=a.chain_id
		JOIN users u ON u.id=a.user_id
		WHERE c.service_endpoint_id=? AND c.endpoint_id=0 AND c.deleted_at IS NULL
		AND u.expired=0 AND u.disabled=0 AND u.quota_exhausted=0 AND (u.effective_at IS NULL OR u.effective_at <= ?)
		AND NOT EXISTS (SELECT 1 FROM user_group_members g WHERE g.user_id = a.user_id)`,
		endpointID, now.Unix())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var uuid string
		if err := rows.Scan(&uuid); err != nil {
			rows.Close()
			return nil, err
		}
		set[uuid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	groupRows, err := s.conn.QueryContext(ctx, `SELECT DISTINCT u.uuid
		FROM user_group_members ugm
		JOIN user_group_links ugl ON ugl.user_group_id = ugm.user_group_id
		JOIN link_group_chains lgc ON lgc.group_id = ugl.link_group_id
		JOIN chains c ON c.id = lgc.chain_id
		JOIN users u ON u.id = ugm.user_id
		WHERE c.service_endpoint_id=? AND c.endpoint_id=0 AND c.deleted_at IS NULL
		AND u.expired=0 AND u.disabled=0 AND u.quota_exhausted=0 AND (u.effective_at IS NULL OR u.effective_at <= ?)`,
		endpointID, now.Unix())
	if err != nil {
		return nil, err
	}
	for groupRows.Next() {
		var uuid string
		if err := groupRows.Scan(&uuid); err != nil {
			groupRows.Close()
			return nil, err
		}
		set[uuid] = true
	}
	groupRows.Close()
	if err := groupRows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(set))
	for uuid := range set {
		out = append(out, uuid)
	}
	sort.Strings(out)
	return out, nil
}
