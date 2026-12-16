package logging

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Severity string

const (
	SeverityDebug   Severity = "debug"
	SeverityInfo    Severity = "info"
	SeverityWarning Severity = "warning"
	SeverityError   Severity = "error"
)

type Category string

const (
	CategoryServer   Category = "server"
	CategoryChain    Category = "chain"
	CategoryUser     Category = "user"
	CategorySettings Category = "settings"
	CategoryPanel    Category = "panel"
	CategoryAgent    Category = "agent"
	CategoryCommand  Category = "command"
	CategoryAuth     Category = "auth"
	CategoryLog      Category = "log"
)

const operationSchema = `
CREATE TABLE IF NOT EXISTS operation_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id    TEXT NOT NULL UNIQUE,
    ts          TEXT NOT NULL,
    severity    TEXT NOT NULL,
    category    TEXT NOT NULL,
    action      TEXT NOT NULL,
    server_id   INTEGER,
    node_id     INTEGER,
    detail      TEXT NOT NULL DEFAULT '',
    operator    TEXT NOT NULL DEFAULT '',
    ip          TEXT NOT NULL DEFAULT '',
    request_id  TEXT NOT NULL DEFAULT '',
    trace_id    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_operation_log_ts ON operation_log(ts DESC);
CREATE INDEX IF NOT EXISTS idx_operation_log_severity ON operation_log(severity);
CREATE INDEX IF NOT EXISTS idx_operation_log_category ON operation_log(category);

CREATE TABLE IF NOT EXISTS runtime_state (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

const runMarkerKey = "active_run"

// operationTimestampLayout 使用定宽纳秒 RFC3339：ts 列按字符串排序/trim，变宽
// RFC3339Nano 会因尾部零省略导致字典序与时间序不一致（.48823Z > .488239Z）。
const operationTimestampLayout = "2006-01-02T15:04:05.000000000Z07:00"

// OperationStore 异步批量写盘参数：有界队列 + 批量事务 + 低频 trim。
const (
	operationQueueLimit    = 4096
	operationBatchSize     = 256
	operationCoalesceDelay = 2 * time.Millisecond
	operationTrimEvery     = 128
	operationTrimInterval  = 5 * time.Second
)

type OperationEntry struct {
	ID        int64
	EventID   string
	Timestamp time.Time
	Severity  Severity
	Category  Category
	Action    string
	ServerID  *int64
	NodeID    *int64
	Detail    string
	Operator  string
	IP        string
	RequestID string
	TraceID   string
}

type OperationEvent struct {
	Severity  Severity
	Category  Category
	Action    string
	ServerID  *int64
	NodeID    *int64
	Detail    any
	Operator  string
	IP        string
	RequestID string
	TraceID   string
}

type OperationFilter struct {
	Severity Severity
	Category Category
	ServerID *int64
	Operator string
	Query    string
	From     string
	To       string
}

type OperationStore struct {
	db *sql.DB

	mu         sync.Mutex
	cond       *sync.Cond
	maxEntries int
	queue      []OperationEntry
	enqueued   uint64
	applied    uint64
	closed     bool
	closeOnce  sync.Once
	closeErr   error
	done       chan struct{}

	// dbMu 串行化所有数据库写入（批量刷盘与 Clear/StartRun/StopRun 等直写路径）。
	dbMu             sync.Mutex
	recordsSinceTrim int
	lastTrim         time.Time
}

func OpenOperationStore(path string, maxEntries int) (*OperationStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create operation log directory: %w", err)
	}
	// WAL + synchronous=NORMAL：异步批量刷盘下避免每次事务 fsync 停顿。
	dsn := path + "?_pragma=busy_timeout(2000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open operation log: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(operationSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init operation log: %w", err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		log.Printf("logging: enable operation log WAL failed: %v", err)
	}
	s := &OperationStore{
		db: db, maxEntries: normalizeOperationLimit(maxEntries),
		done: make(chan struct{}), lastTrim: time.Now(),
	}
	s.cond = sync.NewCond(&s.mu)
	if err := trimOperation(context.Background(), db, s.maxEntries); err != nil {
		db.Close()
		return nil, err
	}
	go s.writerLoop()
	return s, nil
}

func (s *OperationStore) Close() error {
	s.closeOnce.Do(func() {
		s.flush(context.Background(), true)
		s.mu.Lock()
		s.closed = true
		s.cond.Broadcast()
		s.mu.Unlock()
		<-s.done
		s.dbMu.Lock()
		s.closeErr = s.db.Close()
		s.dbMu.Unlock()
	})
	return s.closeErr
}

func (s *OperationStore) Record(ctx context.Context, event OperationEvent) error {
	detail, err := marshalDetail(event.Detail)
	if err != nil {
		return err
	}
	entry := OperationEntry{
		EventID:   newID(),
		Timestamp: time.Now().UTC(),
		Severity:  event.Severity,
		Category:  event.Category,
		Action:    event.Action,
		ServerID:  event.ServerID,
		NodeID:    event.NodeID,
		Detail:    detail,
		Operator:  event.Operator,
		IP:        event.IP,
		RequestID: event.RequestID,
		TraceID:   event.TraceID,
	}
	if entry.Severity == "" {
		entry.Severity = SeverityInfo
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	for len(s.queue) >= operationQueueLimit && !s.closed {
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		// 有界队列满时短暂让出锁并等待队列空位/ctx 取消：不阻塞调用方 context
		// （sync.Cond.Wait 无法响应 ctx.Done，改为可取消轮询）。
		s.mu.Unlock()
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		s.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.closed {
		s.mu.Unlock()
		return errors.New("operation log is closed")
	}
	s.queue = append(s.queue, entry)
	s.enqueued++
	s.cond.Broadcast()
	s.mu.Unlock()
	return nil
}

// writerLoop 在单独协程消费队列：累积短时间突发请求后批量写入单个事务。
func (s *OperationStore) writerLoop() {
	defer close(s.done)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.cond.Wait()
		}
		if len(s.queue) == 0 && s.closed {
			s.mu.Unlock()
			return
		}
		batch := s.queue
		s.queue = nil
		closed := s.closed
		s.cond.Broadcast()
		s.mu.Unlock()

		if !closed && len(batch) < operationBatchSize {
			time.Sleep(operationCoalesceDelay)
			s.mu.Lock()
			if len(s.queue) > 0 {
				batch = append(batch, s.queue...)
				s.queue = nil
				s.cond.Broadcast()
			}
			s.mu.Unlock()
		}
		if err := s.writeBatch(&batch, false); err != nil {
			log.Printf("logging: flush operation log batch: %v", err)
		}
		s.mu.Lock()
		s.applied += uint64(len(batch))
		s.cond.Broadcast()
		s.mu.Unlock()
	}
}

func (s *OperationStore) writeBatch(entries *[]OperationEntry, forceTrim bool) error {
	if entries == nil || len(*entries) == 0 {
		if forceTrim {
			return s.trimNow(context.Background())
		}
		return nil
	}
	s.mu.Lock()
	maxEntries := s.maxEntries
	s.mu.Unlock()
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin operation log batch: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO operation_log (
			event_id, ts, severity, category, action, server_id, node_id,
			detail, operator, ip, request_id, trace_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare operation log insert: %w", err)
	}
	for _, entry := range *entries {
		if _, err := stmt.ExecContext(ctx, entry.EventID, entry.Timestamp.UTC().Format(operationTimestampLayout),
			entry.Severity, entry.Category, entry.Action, entry.ServerID, entry.NodeID,
			entry.Detail, entry.Operator, entry.IP, entry.RequestID, entry.TraceID); err != nil {
			stmt.Close()
			return fmt.Errorf("insert operation log: %w", err)
		}
	}
	stmt.Close()
	s.recordsSinceTrim += len(*entries)
	trim := forceTrim || s.recordsSinceTrim >= operationTrimEvery || time.Since(s.lastTrim) >= operationTrimInterval
	if trim {
		if err := trimOperation(ctx, tx, maxEntries); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation log batch: %w", err)
	}
	if trim {
		s.recordsSinceTrim = 0
		s.lastTrim = time.Now()
	}
	return nil
}

func (s *OperationStore) trimNow(ctx context.Context) error {
	maxEntries := s.MaxEntries()
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if err := trimOperation(ctx, s.db, maxEntries); err != nil {
		return err
	}
	return nil
}

// flush 等待调用时刻之前入队的全部记录落盘；forceTrim 额外执行一次保留条数裁剪
// （供 List/Close 等需要读一致的路径使用，避免高频 Record 逐条 trim）。
func (s *OperationStore) flush(ctx context.Context, forceTrim bool) error {
	s.mu.Lock()
	target := s.enqueued
	s.mu.Unlock()
	for {
		s.mu.Lock()
		applied := s.applied
		closed := s.closed
		s.mu.Unlock()
		if applied >= target || closed {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
	if forceTrim {
		return s.trimNow(ctx)
	}
	return nil
}

func (s *OperationStore) List(ctx context.Context, filter OperationFilter, limit, offset int) ([]OperationEntry, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 10
	}
	if offset < 0 {
		offset = 0
	}
	if err := s.flush(ctx, true); err != nil {
		return nil, 0, err
	}
	where, args := operationWhere(filter)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM operation_log WHERE 1=1`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count operation log: %w", err)
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, event_id, ts, severity, category, action, server_id, node_id,
		       detail, operator, ip, request_id, trace_id
		FROM operation_log WHERE 1=1`+where+`
		ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query operation log: %w", err)
	}
	defer rows.Close()
	items := make([]OperationEntry, 0, limit)
	for rows.Next() {
		var item OperationEntry
		var ts string
		var serverID, nodeID sql.NullInt64
		if err := rows.Scan(&item.ID, &item.EventID, &ts, &item.Severity, &item.Category,
			&item.Action, &serverID, &nodeID, &item.Detail, &item.Operator, &item.IP,
			&item.RequestID, &item.TraceID); err != nil {
			return nil, 0, fmt.Errorf("scan operation log: %w", err)
		}
		item.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if serverID.Valid {
			value := serverID.Int64
			item.ServerID = &value
		}
		if nodeID.Valid {
			value := nodeID.Int64
			item.NodeID = &value
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (s *OperationStore) Clear(ctx context.Context, actor OperationEvent) error {
	detail, err := marshalDetail(actor.Detail)
	if err != nil {
		return err
	}
	entry := OperationEntry{
		EventID:   newID(),
		Timestamp: time.Now().UTC(),
		Severity:  SeverityInfo,
		Category:  CategoryLog,
		Action:    "operation_log.cleared",
		Detail:    detail,
		Operator:  actor.Operator,
		IP:        actor.IP,
		RequestID: actor.RequestID,
		TraceID:   actor.TraceID,
	}
	if err := s.flush(ctx, false); err != nil {
		return err
	}
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin clearing operation log: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM operation_log`); err != nil {
		return fmt.Errorf("clear operation log: %w", err)
	}
	if err := insertOperation(ctx, tx, entry); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *OperationStore) SetMaxEntries(ctx context.Context, maxEntries int) error {
	s.mu.Lock()
	s.maxEntries = normalizeOperationLimit(maxEntries)
	s.mu.Unlock()
	if err := s.flush(ctx, false); err != nil {
		return err
	}
	return s.trimNow(ctx)
}

func (s *OperationStore) MaxEntries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxEntries
}

func (s *OperationStore) StartRun(ctx context.Context, version string) error {
	if err := s.flush(ctx, false); err != nil {
		return err
	}
	maxEntries := s.MaxEntries()
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin panel start log: %w", err)
	}
	defer tx.Rollback()
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT value FROM runtime_state WHERE key = ?`, runMarkerKey).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read panel run marker: %w", err)
	}
	if err == nil {
		if err := insertOperation(ctx, tx, OperationEntry{
			EventID:   newID(),
			Timestamp: time.Now().UTC(),
			Severity:  SeverityWarning,
			Category:  CategoryPanel,
			Action:    "panel.unclean_shutdown",
			Detail:    previous,
		}); err != nil {
			return err
		}
	}
	marker, _ := json.Marshal(map[string]any{
		"started_at": time.Now().UTC().Format(time.RFC3339Nano),
		"pid":        os.Getpid(),
		"version":    version,
	})
	if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, runMarkerKey, string(marker)); err != nil {
		return fmt.Errorf("write panel run marker: %w", err)
	}
	if err := insertOperation(ctx, tx, OperationEntry{
		EventID:   newID(),
		Timestamp: time.Now().UTC(),
		Severity:  SeverityInfo,
		Category:  CategoryPanel,
		Action:    "panel.started",
		Detail:    fmt.Sprintf(`{"version":%q,"pid":%d}`, version, os.Getpid()),
	}); err != nil {
		return err
	}
	if err := trimOperation(ctx, tx, maxEntries); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *OperationStore) StopRun(ctx context.Context, reason string) error {
	if err := s.flush(ctx, false); err != nil {
		return err
	}
	maxEntries := s.MaxEntries()
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin panel stop log: %w", err)
	}
	defer tx.Rollback()
	detail, _ := json.Marshal(map[string]string{"reason": reason})
	if err := insertOperation(ctx, tx, OperationEntry{
		EventID:   newID(),
		Timestamp: time.Now().UTC(),
		Severity:  SeverityInfo,
		Category:  CategoryPanel,
		Action:    "panel.stopped",
		Detail:    string(detail),
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_state WHERE key = ?`, runMarkerKey); err != nil {
		return fmt.Errorf("clear panel run marker: %w", err)
	}
	if err := trimOperation(ctx, tx, maxEntries); err != nil {
		return err
	}
	return tx.Commit()
}

func insertOperation(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, entry OperationEntry) error {
	_, err := exec.ExecContext(ctx, `
		INSERT INTO operation_log (
			event_id, ts, severity, category, action, server_id, node_id,
			detail, operator, ip, request_id, trace_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.EventID, entry.Timestamp.UTC().Format(operationTimestampLayout), entry.Severity,
		entry.Category, entry.Action, entry.ServerID, entry.NodeID, entry.Detail,
		entry.Operator, entry.IP, entry.RequestID, entry.TraceID)
	if err != nil {
		return fmt.Errorf("insert operation log: %w", err)
	}
	return nil
}

func trimOperation(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, maxEntries int) error {
	_, err := exec.ExecContext(ctx, `
		DELETE FROM operation_log
		WHERE id <= COALESCE((
			SELECT id FROM operation_log ORDER BY ts DESC, id DESC LIMIT 1 OFFSET ?
		), 0)`, maxEntries)
	if err != nil {
		return fmt.Errorf("trim operation log: %w", err)
	}
	return nil
}

func operationWhere(filter OperationFilter) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 10)
	if filter.Severity != "" {
		b.WriteString(" AND severity = ?")
		args = append(args, filter.Severity)
	}
	if filter.Category != "" {
		b.WriteString(" AND category = ?")
		args = append(args, filter.Category)
	}
	if filter.ServerID != nil {
		b.WriteString(" AND server_id = ?")
		args = append(args, *filter.ServerID)
	}
	if filter.Operator != "" {
		b.WriteString(" AND operator = ?")
		args = append(args, filter.Operator)
	}
	if filter.Query != "" {
		b.WriteString(" AND (action LIKE ? OR detail LIKE ? OR request_id LIKE ?)")
		like := "%" + filter.Query + "%"
		args = append(args, like, like, like)
	}
	if filter.From != "" {
		b.WriteString(" AND ts >= ?")
		args = append(args, filter.From)
	}
	if filter.To != "" {
		b.WriteString(" AND ts <= ?")
		args = append(args, filter.To)
	}
	return b.String(), args
}

func marshalDetail(detail any) (string, error) {
	switch value := detail.(type) {
	case nil:
		return "", nil
	case string:
		return value, nil
	case []byte:
		return string(value), nil
	case json.RawMessage:
		return string(value), nil
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return "", fmt.Errorf("marshal operation detail: %w", err)
		}
		return string(data), nil
	}
}

func normalizeOperationLimit(value int) int {
	if value < 100 {
		return 100
	}
	if value > 100000 {
		return 100000
	}
	return value
}

func newID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(value[:])
}
