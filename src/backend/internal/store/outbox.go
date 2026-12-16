package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 发布副作用持久化 Outbox（Phase 3A 可靠性加固，schema v40）。
//
// 链路/端点/节点发布提交时，后续副作用（触发受影响用户订阅重建、刷新受影响
// 入口端点路由、补入旧 revision 清理任务等）与发布状态在同一个 SQLite 写事务内
// 写入 publish_outbox，把「已提交但副作用未执行」的崩溃窗口彻底消除：
//   - 后台有界 worker 幂等消费（单条 handler 基于当前 DB 状态重建期望，可重复执行）；
//   - 失败按退避重试，attempts/last_error/available_at 持久化；
//   - 面板重启启动时自动扫描 pending 条目自愈补齐（含重置退避时间立即扫描）。
//
// 表/索引只在 migrations.go 中幂等创建，绝不写进迁移前执行的 Schema（旧库升级时
// 依赖新表的语句必须先确保表存在）。
const (
	OutboxStatusPending   = "pending"
	OutboxStatusDone      = "done"
	OutboxStatusDead      = "dead"
	OutboxStatusAbandoned = "abandoned"

	OutboxKindChainPublished    = "chain_published"
	OutboxKindEndpointPublished = "endpoint_published"
	OutboxKindNodePublished     = "node_published"
	OutboxKindEndpointReconcile = "endpoint_reconcile"
	OutboxKindCleanupPublished  = "cleanup_published"
)

// PublishOutboxEntry 是 publish_outbox 表的一行。
type PublishOutboxEntry struct {
	ID          int64
	EventKey    string
	Kind        string
	TargetID    int64
	Payload     json.RawMessage
	Status      string
	Attempts    int
	AvailableAt string
	LastError   string
	CreatedAt   string
	UpdatedAt   string
	DoneAt      string
}

const publishOutboxColumns = `id, event_key, kind, target_id, payload, status, attempts,
	available_at, last_error, created_at, updated_at, done_at`

// migratePublishOutbox 幂等创建 v40 publish_outbox 表与索引。
func migratePublishOutbox(tx sqlTx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS publish_outbox (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			event_key    TEXT    NOT NULL UNIQUE,
			kind         TEXT    NOT NULL,
			target_id    INTEGER NOT NULL DEFAULT 0,
			payload      TEXT    NOT NULL DEFAULT '{}',
			status       TEXT    NOT NULL DEFAULT 'pending',
			attempts     INTEGER NOT NULL DEFAULT 0,
			available_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_error   TEXT    NOT NULL DEFAULT '',
			created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			done_at      DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_publish_outbox_status_available
			ON publish_outbox(status, available_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_publish_outbox_kind_target
			ON publish_outbox(kind, target_id, status)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate publish_outbox: %w", err)
		}
	}
	return nil
}

// migrateChainRollbackTable 幂等创建 v40 chain_revision_rollbacks 表：LKG 回滚状态
// 独立于不可变 revision 快照持久化（不修改快照 JSON）。
func migrateChainRollbackTable(tx sqlTx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS chain_revision_rollbacks (
		revision_id        INTEGER PRIMARY KEY REFERENCES chain_revisions(id),
		target_revision_id INTEGER NOT NULL DEFAULT 0,
		status             TEXT    NOT NULL DEFAULT 'in_progress',
		reason             TEXT    NOT NULL DEFAULT '',
		dirty_pieces       TEXT    NOT NULL DEFAULT '[]',
		restored_pieces    TEXT    NOT NULL DEFAULT '[]',
		reset_pieces       TEXT    NOT NULL DEFAULT '[]',
		endpoint_id        INTEGER NOT NULL DEFAULT 0,
		service_endpoint_id INTEGER NOT NULL DEFAULT 0,
		cleanup_endpoint_ids TEXT  NOT NULL DEFAULT '[]',
		error              TEXT    NOT NULL DEFAULT '',
		updated_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("migrate chain_revision_rollbacks: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_chain_revision_rollbacks_status
		ON chain_revision_rollbacks(status)`); err != nil {
		return fmt.Errorf("migrate chain_revision_rollbacks index: %w", err)
	}
	return nil
}

// enqueuePublishOutboxTx 在调用方已持有的写事务内插入/重置一条待消费副作用。
// 同一 event_key 再次入队时重置为 pending 并清空失败状态与完成标记，保证幂等且
// 新的发布不会被历史上已完成的同 key 条目吞掉。
func enqueuePublishOutboxTx(ctx context.Context, tx sqlTx, eventKey, kind string, targetID int64, payload any) error {
	raw := []byte("{}")
	if payload != nil {
		switch value := payload.(type) {
		case json.RawMessage:
			if len(value) > 0 {
				raw = value
			}
		case []byte:
			if len(value) > 0 {
				raw = value
			}
		default:
			encoded, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("marshal publish outbox %s payload: %w", kind, err)
			}
			raw = encoded
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO publish_outbox
		(event_key, kind, target_id, payload, status, attempts, available_at, last_error, done_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 0, CURRENT_TIMESTAMP, '', NULL, CURRENT_TIMESTAMP)
		ON CONFLICT(event_key) DO UPDATE SET
			kind=excluded.kind, target_id=excluded.target_id, payload=excluded.payload,
			status=excluded.status, attempts=0, available_at=CURRENT_TIMESTAMP,
			last_error='', done_at=NULL, updated_at=CURRENT_TIMESTAMP`,
		eventKey, kind, targetID, string(raw), OutboxStatusPending); err != nil {
		return fmt.Errorf("enqueue publish outbox %s: %w", kind, err)
	}
	return nil
}

// EnqueuePublishOutbox 入队一条独立副作用（测试/补偿路径使用）。
func (s *Store) EnqueuePublishOutbox(ctx context.Context, eventKey, kind string, targetID int64, payload any) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := enqueuePublishOutboxTx(ctx, tx, eventKey, kind, targetID, payload); err != nil {
		return err
	}
	return tx.Commit()
}

func scanPublishOutbox(row interface{ Scan(...any) error }) (*PublishOutboxEntry, error) {
	var entry PublishOutboxEntry
	var payload string
	var doneAt sql.NullString
	if err := row.Scan(
		&entry.ID, &entry.EventKey, &entry.Kind, &entry.TargetID, &payload, &entry.Status,
		&entry.Attempts, &entry.AvailableAt, &entry.LastError, &entry.CreatedAt, &entry.UpdatedAt, &doneAt,
	); err != nil {
		return nil, err
	}
	entry.Payload = json.RawMessage(payload)
	if doneAt.Valid {
		entry.DoneAt = doneAt.String
	}
	return &entry, nil
}

// PublishOutboxDue 返回到期可消费的 pending 条目（按 id 升序，有界批量）。
func (s *Store) PublishOutboxDue(ctx context.Context, now time.Time, limit int) ([]PublishOutboxEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 32
	}
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+publishOutboxColumns+` FROM publish_outbox
		 WHERE status=? AND available_at<=? ORDER BY id LIMIT ?`,
		OutboxStatusPending, now.UTC().Format(sqliteTimestampLayout), limit)
	if err != nil {
		return nil, fmt.Errorf("query publish outbox: %w", err)
	}
	defer rows.Close()
	var entries []PublishOutboxEntry
	for rows.Next() {
		entry, err := scanPublishOutbox(rows)
		if err != nil {
			return nil, fmt.Errorf("scan publish outbox: %w", err)
		}
		entries = append(entries, *entry)
	}
	return entries, rows.Err()
}

// PublishOutboxPending 返回全部未完成条目（启动自愈/测试用）。
func (s *Store) PublishOutboxPending(ctx context.Context, limit int) ([]PublishOutboxEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+publishOutboxColumns+` FROM publish_outbox
		 WHERE status=? ORDER BY id LIMIT ?`, OutboxStatusPending, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending publish outbox: %w", err)
	}
	defer rows.Close()
	var entries []PublishOutboxEntry
	for rows.Next() {
		entry, err := scanPublishOutbox(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pending publish outbox: %w", err)
		}
		entries = append(entries, *entry)
	}
	return entries, rows.Err()
}

// ResetPublishOutboxBackoff 把 pending 条目的退避时间提前到当前时刻：面板重启时
// 立即扫描所有未完成条目，不被上次进程遗留的长时间退避延迟自愈。
func (s *Store) ResetPublishOutboxBackoff(ctx context.Context) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET available_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
		 WHERE status=? AND available_at>CURRENT_TIMESTAMP`, OutboxStatusPending)
	if err != nil {
		return fmt.Errorf("reset publish outbox backoff: %w", err)
	}
	return nil
}

// CompletePublishOutbox 标记单条 outbox 条目已消费完成（幂等）。
func (s *Store) CompletePublishOutbox(ctx context.Context, id int64) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET status=?, done_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
		 WHERE id=? AND status=?`, OutboxStatusDone, id, OutboxStatusPending)
	if err != nil {
		return fmt.Errorf("complete publish outbox %d: %w", id, err)
	}
	return nil
}

// CompletePublishOutboxKindTarget 在同步副作用成功执行后，把同 kind/target 的
// pending 条目一次性标记完成（副作用基于当前 DB 期望状态重建，天然幂等）。
func (s *Store) CompletePublishOutboxKindTarget(ctx context.Context, kind string, targetID int64) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET status=?, done_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
		 WHERE status=? AND kind=? AND target_id=?`,
		OutboxStatusDone, OutboxStatusPending, kind, targetID)
	if err != nil {
		return fmt.Errorf("complete publish outbox %s/%d: %w", kind, targetID, err)
	}
	return nil
}

// RetryPublishOutbox 记录一次失败并按退避时间安排下次重试；仅更新仍为 pending 的
// 条目（并发完成后不复活）。返回是否实际更新。
func (s *Store) RetryPublishOutbox(ctx context.Context, id int64, attempts int, errMsg string, availableAt time.Time) (bool, error) {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET attempts=attempts+1, last_error=?, available_at=?,
			updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=? AND attempts=?`,
		errMsg, availableAt.UTC().Format(sqliteTimestampLayout), id, OutboxStatusPending, attempts)
	if err != nil {
		return false, fmt.Errorf("retry publish outbox %d: %w", id, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeadPublishOutbox 将超过最大尝试次数的 pending 条目转入终态 dead：
// 终态条目不会被 Due/Pending 查询、Complete 或 Retry 复活（CAS attempts 防并发）。
func (s *Store) DeadPublishOutbox(ctx context.Context, id int64, attempts int, errMsg string) (bool, error) {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET status=?, attempts=attempts+1, last_error=?,
		 updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=? AND attempts=?`,
		OutboxStatusDead, errMsg, id, OutboxStatusPending, attempts)
	if err != nil {
		return false, fmt.Errorf("dead publish outbox %d: %w", id, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AbandonPublishOutbox 将 pending 条目转入终态 abandoned（目标已失效/被取代的隔离路径）。
func (s *Store) AbandonPublishOutbox(ctx context.Context, id int64, reason string) (bool, error) {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET status=?, last_error=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=? AND status=?`, OutboxStatusAbandoned, reason, id, OutboxStatusPending)
	if err != nil {
		return false, fmt.Errorf("abandon publish outbox %d: %w", id, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeferPublishOutbox 延后 pending 条目的下一次可消费时间但不递增 attempts（用于等待
// 在途端点命令终态/共享端点载荷匹配等可预期的延迟场景，避免消耗死信预算）。
func (s *Store) DeferPublishOutbox(ctx context.Context, id int64, attempts int, errMsg string, availableAt time.Time) (bool, error) {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE publish_outbox SET last_error=?, available_at=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=? AND status=? AND attempts=?`,
		errMsg, availableAt.UTC().Format(sqliteTimestampLayout), id, OutboxStatusPending, attempts)
	if err != nil {
		return false, fmt.Errorf("defer publish outbox %d: %w", id, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// PublishOutboxEntryByID 按主键读取（测试/诊断）。
func (s *Store) PublishOutboxEntryByID(ctx context.Context, id int64) (*PublishOutboxEntry, error) {
	entry, err := scanPublishOutbox(s.conn.QueryRowContext(ctx,
		`SELECT `+publishOutboxColumns+` FROM publish_outbox WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return entry, err
}
