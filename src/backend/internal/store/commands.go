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

// 命令状态（§4）：queued → sent → acked | failed。
//
// 回执可来自 queued：Flush 的投递顺序是 send → MarkCommandSent（dispatcher.Flush），
// 两者之间存在落库窗口；Agent 回执可能先于 MarkCommandSent 到达，此时命令仍为 queued。
// 这类回执必须照常落终态（否则命令永久停留 sent、任务永久 queued，重连前不再补发），
// MarkCommandSent 的 queued → sent CAS 随后自然失效。终态到终态的翻写仍被禁止
// （迟到/重复回执不改写已 acked/failed）。
const (
	CommandStatusQueued    = "queued"
	CommandStatusSent      = "sent"
	CommandStatusAcked     = "acked"
	CommandStatusFailed    = "failed"
	CommandStatusAbandoned = "abandoned"
)

// Command 是 commands 表的一行；同时充当离线命令队列与操作日志（§4）。
// CreatedAt/UpdatedAt 仅在 RecentCommands（命令日志）场景填充，其余查询不要求。
type Command struct {
	ID        int64
	RequestID string
	TraceID   string
	ServerID  int64
	Type      string
	Data      json.RawMessage
	Status    string
	Error     string
	Attempts  int
	CreatedAt string
	UpdatedAt string
}

// EnqueueCommand 入队一条命令（queued），返回命令 id。
func (s *Store) EnqueueCommand(
	ctx context.Context,
	requestID, traceID string,
	serverID int64,
	typ string,
	data json.RawMessage,
) (int64, error) {
	res, err := s.conn.ExecContext(ctx,
		`INSERT INTO commands (request_id, trace_id, server_id, type, data) VALUES (?, ?, ?, ?, ?)`,
		requestID, traceID, serverID, typ, string(data))
	if err != nil {
		return 0, fmt.Errorf("enqueue command: %w", err)
	}
	return res.LastInsertId()
}

// QueuedCommands 取一台服务器全部待发命令（按 id 升序）。
func (s *Store) QueuedCommands(ctx context.Context, serverID int64) ([]Command, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, data, status, attempts FROM commands
		 WHERE server_id = ? AND status = ? ORDER BY id`, serverID, CommandStatusQueued)
	if err != nil {
		return nil, fmt.Errorf("query queued commands: %w", err)
	}
	defer rows.Close()
	var cmds []Command
	for rows.Next() {
		var c Command
		var data string
		if err := rows.Scan(
			&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data, &c.Status, &c.Attempts,
		); err != nil {
			return nil, fmt.Errorf("scan command: %w", err)
		}
		c.Data = json.RawMessage(data)
		cmds = append(cmds, c)
	}
	return cmds, rows.Err()
}

// PendingCommandsByType lists commands still awaiting delivery or a receipt.
func (s *Store) PendingCommandsByType(ctx context.Context, serverID int64, typ string) ([]Command, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id, request_id, trace_id, data, status, error, attempts, updated_at FROM commands
		 WHERE server_id = ? AND type = ? AND status IN (?, ?) ORDER BY status, id`,
		serverID, typ, CommandStatusQueued, CommandStatusSent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var commands []Command
	for rows.Next() {
		command := Command{ServerID: serverID, Type: typ}
		var data string
		if err := rows.Scan(
			&command.ID, &command.RequestID, &command.TraceID, &data,
			&command.Status, &command.Error, &command.Attempts, &command.UpdatedAt,
		); err != nil {
			return nil, err
		}
		command.Data = json.RawMessage(data)
		commands = append(commands, command)
	}
	return commands, rows.Err()
}

// ResetSentCommands 重连时将 sent 未终态的命令重置为 queued 重新补发（§2 重发语义）。
func (s *Store) ResetSentCommands(ctx context.Context, serverID int64) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE server_id = ? AND status = ?`,
		CommandStatusQueued, serverID, CommandStatusSent)
	return err
}

// MarkCommandSent 标记命令已投递到连接（attempts +1）。
func (s *Store) MarkCommandSent(ctx context.Context, id int64) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, attempts = attempts + 1, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status IN (?, ?)`,
		CommandStatusSent, id, CommandStatusQueued, CommandStatusSent)
	return err
}

// CommandByRequestID 按 WS request_id 取命令（响应归属校验用）。
func (s *Store) CommandByRequestID(ctx context.Context, requestID string) (*Command, error) {
	var c Command
	var data string
	err := s.conn.QueryRowContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, data, status, error, attempts, updated_at
		 FROM commands WHERE request_id = ?`, requestID).
		Scan(
			&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data,
			&c.Status, &c.Error, &c.Attempts, &c.UpdatedAt,
		)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query command: %w", err)
	}
	c.Data = json.RawMessage(data)
	return &c, nil
}

// CommandByID 按主键取命令（清理任务自愈判定命令悬空/终态用）。
func (s *Store) CommandByID(ctx context.Context, id int64) (*Command, error) {
	var c Command
	var data string
	err := s.conn.QueryRowContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, data, status, error, attempts, updated_at
		 FROM commands WHERE id = ?`, id).
		Scan(&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data, &c.Status, &c.Error, &c.Attempts, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query command by id: %w", err)
	}
	c.Data = json.RawMessage(data)
	return &c, nil
}

// MarkCommandAcked 标记命令已被对端确认执行成功（queued/sent → acked，§4）。
// 返回 false 表示命令已是终态（如已死信/已回执），迟到/重复回执不得翻回终态。
func (s *Store) MarkCommandAcked(ctx context.Context, id int64) (bool, error) {
	return s.transitionFromDeliverable(ctx, id, CommandStatusAcked)
}

// MarkCommandFailed 标记命令执行失败（queued/sent → failed，§4）；返回值语义同 MarkCommandAcked。
func (s *Store) MarkCommandFailed(ctx context.Context, id int64) (bool, error) {
	return s.transitionFromDeliverable(ctx, id, CommandStatusFailed)
}

// MarkCommandFailedWithError 标记命令失败并写入失败原因（queued/sent → failed）。
// 失败原因来自 apply_result.error（agent 回执）或死信说明，供命令日志 API 展示。
func (s *Store) MarkCommandFailedWithError(ctx context.Context, id int64, errMsg string) (bool, error) {
	res, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status IN (?, ?)`,
		CommandStatusFailed, errMsg, id, CommandStatusQueued, CommandStatusSent)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RewriteQueuedCommandData 仅在命令仍为 queued 时替换其 payload（用于 Agent 能力
// 降级后剥离旧排队命令中的设备凭据字段；sent 命令须先 ResetSentCommands）。
func (s *Store) RewriteQueuedCommandData(ctx context.Context, id int64, data json.RawMessage) (bool, error) {
	res, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET data = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = ?`,
		string(data), id, CommandStatusQueued)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RecentCommands 取一台服务器最近 limit 条命令（操作日志，§4）。
// 不返回 payload（可能含 token 等敏感字段）；按 id 降序（最新在前）。
func (s *Store) RecentCommands(ctx context.Context, serverID int64, limit int) ([]Command, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, status, error, attempts, created_at, updated_at
		 FROM commands WHERE server_id = ? ORDER BY id DESC LIMIT ?`, serverID, limit)
	if err != nil {
		return nil, fmt.Errorf("query recent commands: %w", err)
	}
	defer rows.Close()
	var cmds []Command
	for rows.Next() {
		var c Command
		var createdAt, updatedAt string
		if err := rows.Scan(
			&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type,
			&c.Status, &c.Error, &c.Attempts, &createdAt, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan command: %w", err)
		}
		c.CreatedAt = createdAt
		c.UpdatedAt = updatedAt
		cmds = append(cmds, c)
	}
	return cmds, rows.Err()
}

// transitionFromDeliverable 在命令仍可投递（queued/sent）时迁移至终态，返回是否实际迁移。
// queued 分支覆盖 Flush 的 send → MarkCommandSent 落库窗口：回执先到的命令仍是 queued。
func (s *Store) transitionFromDeliverable(ctx context.Context, id int64, to string) (bool, error) {
	res, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status IN (?, ?)`,
		to, id, CommandStatusQueued, CommandStatusSent)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RequeueSentCommand 把「已投递但回执丢失」的 sent 命令复位为 queued（§2 重发语义）：
// 清理任务自愈复用同一条命令重发（request_id 不变，remove_* 幂等），attempts 在下次
// MarkCommandSent 时递增，也用于防止旧超时检查复位一次更新的投递。
func (s *Store) RequeueSentCommand(ctx context.Context, id int64, attempts int) (bool, error) {
	res, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = ? AND attempts = ?`,
		CommandStatusQueued, id, CommandStatusSent, attempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeadLetterCommand 将超过投递上限的命令终态化（queued/sent → failed，§2 死信）。
// 返回是否实际迁移：并发回执可能已把命令落为 acked（queued 回执窗口），此时不得再按
// 死信做后续状态机收尾。
func (s *Store) DeadLetterCommand(ctx context.Context, id int64, reason string) (bool, error) {
	res, err := s.conn.ExecContext(ctx,
		`UPDATE commands SET status = ?, error = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status IN (?, ?)`,
		CommandStatusFailed, reason, id, CommandStatusQueued, CommandStatusSent)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// commandDeleteBatch 是单次 DELETE 的行数上限：保留期清理分批提交，
// 避免一次删除 10 万行时长时间持有 SQLite 的写锁（WAL 下写仍独占）。
const commandDeleteBatch = 2000

// DeleteTerminalCommands 删除 created_at 早于 cutoff 的终态命令，最多 max 行。
// queued/sent 是离线补发队列，永不清理；终态命令只是操作日志。
// types 非空时只清理这些命令类型（探测类命令单独用更短的保留期）。
func (s *Store) DeleteTerminalCommands(ctx context.Context, cutoff time.Time, max int, types ...string) (int64, error) {
	if max <= 0 {
		max = commandDeleteBatch
	}
	// 类型过滤拼进子查询：占位符绑定参数，不接受字符串拼接。
	typeClause := ""
	args := []any{CommandStatusAcked, CommandStatusFailed, CommandStatusAbandoned}
	if len(types) > 0 {
		placeholders := make([]string, 0, len(types))
		for _, typ := range types {
			placeholders = append(placeholders, "?")
			args = append(args, typ)
		}
		typeClause = " AND type IN (" + strings.Join(placeholders, ", ") + ")"
	}
	args = append(args, cutoff.UTC().Format(sqliteTimestampLayout), max)
	res, err := s.conn.ExecContext(ctx, `DELETE FROM commands WHERE id IN (
		SELECT id FROM commands
		WHERE status IN (?, ?, ?)`+typeClause+` AND created_at < ?
		ORDER BY id LIMIT ?)`, args...)
	if err != nil {
		return 0, fmt.Errorf("delete terminal commands: %w", err)
	}
	return res.RowsAffected()
}

// CountTerminalCommands 返回 created_at 早于 cutoff 的终态命令数（运营可见性/测试用）。
func (s *Store) CountTerminalCommands(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := s.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM commands
		WHERE status IN (?, ?, ?) AND created_at < ?`,
		CommandStatusAcked, CommandStatusFailed, CommandStatusAbandoned,
		cutoff.UTC().Format(sqliteTimestampLayout)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count terminal commands: %w", err)
	}
	return n, nil
}

// sqliteTimestampLayout 与 CURRENT_TIMESTAMP 的落库格式一致（UTC，秒级）。
const sqliteTimestampLayout = "2006-01-02 15:04:05"

// StaleSentCommands 返回超过 olderThan 仍停留在 sent 的未回执命令（有界批量，按
// updated_at/id 升序）。供调度侧陈旧 sent 超时恢复：重发或达投递上限后死信收敛
// 节点/链/端点状态机，防止命令/任务永久卡在 applying。
func (s *Store) StaleSentCommands(ctx context.Context, olderThan time.Time, limit int) ([]Command, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.conn.QueryContext(ctx,
		`SELECT id, request_id, trace_id, server_id, type, data, status, error, attempts, updated_at
		 FROM commands WHERE status = ? AND updated_at < ? ORDER BY updated_at, id LIMIT ?`,
		CommandStatusSent, olderThan.UTC().Format(sqliteTimestampLayout), limit)
	if err != nil {
		return nil, fmt.Errorf("query stale sent commands: %w", err)
	}
	defer rows.Close()
	var cmds []Command
	for rows.Next() {
		var c Command
		var data string
		if err := rows.Scan(&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data,
			&c.Status, &c.Error, &c.Attempts, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan stale sent command: %w", err)
		}
		c.Data = json.RawMessage(data)
		cmds = append(cmds, c)
	}
	return cmds, rows.Err()
}

// HasPendingApplySharedEndpoint 报告指定服务器上是否已有该端点的待执行/在途
// apply_shared_endpoint 命令（queued/sent）。自愈路径据此单飞去重，避免每轮 ticker
// 对同一异常端点重复入队部署命令风暴。
func (s *Store) HasPendingApplySharedEndpoint(ctx context.Context, serverID, endpointID int64) (bool, error) {
	var exists bool
	if err := s.conn.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM commands
		WHERE server_id = ? AND type = ? AND status IN (?, ?)
		  AND CAST(json_extract(data, '$.endpoint_id') AS INTEGER) = ?)`,
		serverID, shared.TypeApplySharedEndpoint, CommandStatusQueued, CommandStatusSent, endpointID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check pending shared endpoint command: %w", err)
	}
	return exists, nil
}

// StaleSentCommandsByPolicy 按命令类型与服务器在途长命令策略返回真正超时的 sent 命令：
//   - 长耗时命令类型仅当 updated_at < longCutoff 才视为 stale；
//   - 普通命令在无在途长命令的服务器上按 normalCutoff 判定；若同服务器存在 sent 的
//     长耗时命令（串行队列阻塞），有效超时提升为 max(normal, long)（对应更早的
//     longBumpCutoff = min(normalCutoff, longCutoff)）；
//   - SQL 层直接过滤未超时长命令，避免其占满 LIMIT 导致后续命令饥饿。
func (s *Store) StaleSentCommandsByPolicy(ctx context.Context, normalCutoff, longCutoff time.Time, longTypes []string, limit int) ([]Command, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if len(longTypes) == 0 {
		return s.StaleSentCommands(ctx, normalCutoff, limit)
	}
	normalAt := normalCutoff.UTC().Format(sqliteTimestampLayout)
	longAt := longCutoff.UTC().Format(sqliteTimestampLayout)
	longBumpAt := normalAt
	if longAt < longBumpAt {
		longBumpAt = longAt
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(longTypes)), ",")
	inLong := "(" + placeholders + ")"
	args := []any{CommandStatusSent}
	for _, typ := range longTypes {
		args = append(args, typ)
	}
	args = append(args, longAt) // long commands expired
	for _, typ := range longTypes {
		args = append(args, typ)
	}
	args = append(args, normalAt, CommandStatusSent)
	for _, typ := range longTypes {
		args = append(args, typ)
	}
	for _, typ := range longTypes {
		args = append(args, typ)
	}
	args = append(args, longBumpAt, CommandStatusSent)
	for _, typ := range longTypes {
		args = append(args, typ)
	}
	args = append(args, limit)
	query := `SELECT id, request_id, trace_id, server_id, type, data, status, error, attempts, updated_at
		FROM commands
		WHERE status = ?
		  AND (
			(type IN ` + inLong + ` AND updated_at < ?)
			OR (type NOT IN ` + inLong + ` AND updated_at < ?
				AND NOT EXISTS (SELECT 1 FROM commands l WHERE l.server_id = commands.server_id
					AND l.status = ? AND l.type IN ` + inLong + `))
			OR (type NOT IN ` + inLong + ` AND updated_at < ?
				AND EXISTS (SELECT 1 FROM commands l WHERE l.server_id = commands.server_id
					AND l.status = ? AND l.type IN ` + inLong + `))
		  )
		ORDER BY updated_at, id LIMIT ?`
	rows, err := s.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query stale sent commands by policy: %w", err)
	}
	defer rows.Close()
	var cmds []Command
	for rows.Next() {
		var c Command
		var data string
		if err := rows.Scan(&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data,
			&c.Status, &c.Error, &c.Attempts, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan stale sent command by policy: %w", err)
		}
		c.Data = json.RawMessage(data)
		cmds = append(cmds, c)
	}
	return cmds, rows.Err()
}

// HasSentCommandOfTypes 报告服务器是否存在指定类型且仍为 sent 的在途命令
// （用于同服务器串行队列中被长耗时命令阻塞的普通命令超时提升）。
func (s *Store) HasSentCommandOfTypes(ctx context.Context, serverID int64, types []string) (bool, error) {
	if len(types) == 0 {
		return false, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(types)), ",")
	args := []any{serverID, CommandStatusSent}
	for _, typ := range types {
		args = append(args, typ)
	}
	var exists bool
	if err := s.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands
		WHERE server_id = ? AND status = ? AND type IN (`+placeholders+`))`, args...).Scan(&exists); err != nil {
		return false, fmt.Errorf("check sent long commands: %w", err)
	}
	return exists, nil
}

// PendingApplySharedEndpointCommand 返回指定服务器/端点最新的未完成 apply_shared_endpoint
// 命令（queued/sent），用于 outbox reconcile 去重时比较其载荷是否已覆盖期望状态。
func (s *Store) PendingApplySharedEndpointCommand(ctx context.Context, serverID, endpointID int64) (*Command, error) {
	var c Command
	var data string
	err := s.conn.QueryRowContext(ctx, `SELECT id, request_id, trace_id, server_id, type, data, status, error, attempts, updated_at
		FROM commands WHERE server_id = ? AND type = ? AND status IN (?, ?)
		  AND CAST(json_extract(data, '$.endpoint_id') AS INTEGER) = ?
		ORDER BY id DESC LIMIT 1`,
		serverID, shared.TypeApplySharedEndpoint, CommandStatusQueued, CommandStatusSent, endpointID).
		Scan(&c.ID, &c.RequestID, &c.TraceID, &c.ServerID, &c.Type, &data, &c.Status, &c.Error, &c.Attempts, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query pending shared endpoint command: %w", err)
	}
	c.Data = json.RawMessage(data)
	return &c, nil
}

// CountEndpointCleanupCommands 统计某端点历史上已入队的 remove/apply shared endpoint
// 命令数（回滚 cleanup_endpoint 失败自愈重试上限判定，避免永久坏端点无限重试）。
func (s *Store) CountEndpointCleanupCommands(ctx context.Context, endpointID int64) (int, error) {
	if endpointID <= 0 {
		return 0, nil
	}
	var count int
	if err := s.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM commands
		WHERE type IN (?, ?) AND CAST(json_extract(data, '$.endpoint_id') AS INTEGER) = ?`,
		shared.TypeRemoveSharedEndpoint, shared.TypeApplySharedEndpoint, endpointID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count endpoint cleanup commands: %w", err)
	}
	return count, nil
}
