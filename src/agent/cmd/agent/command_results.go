package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lattix/agent/internal/fileutil"
	"lattix/shared"
)

// commandResultRetention 限制持久化的长命令结果条数，避免文件无限增长。
var commandResultRetention = 256

type commandResultRecord struct {
	RequestID   string          `json:"request_id"`
	Type        string          `json:"type"`
	TraceID     string          `json:"trace_id"`
	Code        string          `json:"code"`
	Message     string          `json:"message,omitempty"`
	Data        json.RawMessage `json:"data"`
	CompletedAt time.Time       `json:"completed_at"`
	Delivered   bool            `json:"delivered"`
}

func (r commandResultRecord) Envelope() shared.Envelope {
	data := r.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	return shared.Envelope{
		Kind: shared.KindResponse, Type: r.Type,
		RequestID: r.RequestID, TraceID: r.TraceID,
		Code: r.Code, Message: r.Message, Data: data,
	}
}

type commandResultJournal struct {
	Version int                   `json:"version"`
	Results []commandResultRecord `json:"results"`
}

// commandResultStore 持久化已执行长命令（xray.upgrade / agent.upgrade）的回执与
// 幂等记录：同一 request_id 重放时直接回执历史结果，不重复下载/替换（RC7）。
// 结果通过当前活跃会话路由；断线期间完成的结果在下次 Attach 时补发。
type commandResultStore struct {
	mu         sync.Mutex
	path       string
	records    map[string]commandResultRecord
	order      []string
	attachID   uint64
	activeSend func(shared.Envelope) error
}

func newCommandResultStore(path string) (*commandResultStore, error) {
	store := &commandResultStore{path: path, records: make(map[string]commandResultRecord)}
	if err := store.load(); err != nil {
		log.Printf("load command results: %v (starting with empty results)", err)
	}
	return store, nil
}

func (s *commandResultStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		s.quarantineCorrupt(fmt.Errorf("read command results: %w", err))
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	var journal commandResultJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		s.quarantineCorrupt(fmt.Errorf("decode command results: %w", err))
		return nil
	}
	if journal.Version != 1 {
		s.quarantineCorrupt(fmt.Errorf("unsupported command results version %d", journal.Version))
		return nil
	}
	records := make(map[string]commandResultRecord, len(journal.Results))
	order := make([]string, 0, len(journal.Results))
	for _, rec := range journal.Results {
		if !shared.ValidMessageID(rec.RequestID) {
			s.quarantineCorrupt(fmt.Errorf("invalid stored command result request_id %q", rec.RequestID))
			return nil
		}
		env := rec.Envelope()
		if err := env.Validate(); err != nil {
			s.quarantineCorrupt(fmt.Errorf("invalid stored command result: %w", err))
			return nil
		}
		if _, exists := records[rec.RequestID]; exists {
			s.quarantineCorrupt(errors.New("duplicate stored command result request_id"))
			return nil
		}
		records[rec.RequestID] = rec
		order = append(order, rec.RequestID)
	}
	s.records = records
	s.order = order
	return nil
}

// quarantineCorrupt atomically backs up a damaged results journal and resets
// the in-memory store to empty so the Agent never crash-loops on startup.
func (s *commandResultStore) quarantineCorrupt(cause error) {
	s.records = make(map[string]commandResultRecord)
	s.order = nil
	backup, err := fileutil.BackupCorruptFile(s.path)
	switch {
	case backup == "":
		log.Printf("command results: %s corrupted (%v); rename backup failed: %v (starting with empty results)", s.path, cause, err)
	case err != nil:
		log.Printf("command results: %s corrupted (%v); backed up to %s but securing/pruning backup failed: %v (starting with empty results)", s.path, cause, backup, err)
	default:
		log.Printf("command results: %s corrupted (%v); backed up to %s and starting with empty results", s.path, cause, backup)
	}
}

func (s *commandResultStore) persistenceLocked() error {
	results := make([]commandResultRecord, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.records[id]; ok {
			results = append(results, rec)
		}
	}
	raw, err := json.MarshalIndent(commandResultJournal{Version: 1, Results: results}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	return fileutil.WriteFileAtomic(s.path, raw, 0o600)
}

// Record 幂等保存一条命令结果：同 request_id 已存在时直接返回既有记录。
// 返回 (record, existed, error)。
func (s *commandResultStore) Record(request shared.Envelope, code, message string, data any) (commandResultRecord, bool, error) {
	rawData, err := json.Marshal(data)
	if err != nil {
		return commandResultRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.records[request.RequestID]; ok {
		return existing, true, nil
	}
	rec := commandResultRecord{
		RequestID: request.RequestID, Type: request.Type, TraceID: request.TraceID,
		Code: code, Message: message, Data: rawData,
		CompletedAt: time.Now().UTC(),
	}
	s.records[rec.RequestID] = rec
	s.order = append(s.order, rec.RequestID)
	for len(s.order) > commandResultRetention {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.records, oldest)
	}
	if err := s.persistenceLocked(); err != nil {
		delete(s.records, rec.RequestID)
		s.order = s.order[:len(s.order)-1]
		return commandResultRecord{}, false, err
	}
	return rec, false, nil
}

// Lookup 查找已执行结果；typ 非空时要求命令类型一致。
func (s *commandResultStore) Lookup(requestID, typ string) (commandResultRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[requestID]
	if !ok || (typ != "" && rec.Type != typ) {
		return commandResultRecord{}, false
	}
	return rec, true
}

func (s *commandResultStore) hasActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeSend != nil
}

// Deliver 通过当前活跃会话发送回执，成功后标记 delivered；无活跃会话时返回错误。
func (s *commandResultStore) Deliver(env shared.Envelope) error {
	s.mu.Lock()
	send := s.activeSend
	s.mu.Unlock()
	if send == nil {
		return errors.New("no active agent session")
	}
	if err := send(env); err != nil {
		return err
	}
	return s.MarkDelivered(env.RequestID)
}

func (s *commandResultStore) MarkDelivered(requestID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[requestID]
	if !ok || rec.Delivered {
		return nil
	}
	rec.Delivered = true
	s.records[requestID] = rec
	return s.persistenceLocked()
}

// Attach 绑定当前活跃连接并补发所有尚未成功送达的持久化结果。
func (s *commandResultStore) Attach(send func(shared.Envelope) error) uint64 {
	s.mu.Lock()
	s.attachID++
	id := s.attachID
	s.activeSend = send
	pending := make([]commandResultRecord, 0, len(s.records))
	for _, requestID := range s.order {
		rec, ok := s.records[requestID]
		if ok && !rec.Delivered {
			pending = append(pending, rec)
		}
	}
	s.mu.Unlock()

	for _, rec := range pending {
		if send == nil {
			break
		}
		if err := send(rec.Envelope()); err != nil {
			break
		}
		s.mu.Lock()
		if s.attachID == id {
			if current, ok := s.records[rec.RequestID]; ok && !current.Delivered {
				current.Delivered = true
				s.records[rec.RequestID] = current
				if err := s.persistenceLocked(); err != nil {
					// 内存标记已更新；持久化失败不影响本次会话。
				}
			}
		}
		s.mu.Unlock()
	}
	return id
}

func (s *commandResultStore) Detach(id uint64) {
	s.mu.Lock()
	if s.attachID == id {
		s.activeSend = nil
	}
	s.mu.Unlock()
}

// deliverCommandResult 将回执路由到当前活跃连接（优先持久化 store 的活跃会话，
// 否则使用当前 sc 兜底），成功写帧后标记 delivered。
func deliverCommandResult(sc *safeConn, store *commandResultStore, response shared.Envelope) error {
	if store != nil && store.hasActive() {
		return store.Deliver(response)
	}
	if sc == nil {
		return errors.New("no active agent connection")
	}
	if err := sc.writeJSON(response); err != nil {
		return err
	}
	if store != nil {
		_ = store.MarkDelivered(response.RequestID)
	}
	return nil
}

// writeLongCommandResult 持久化长命令结果并通过当前会话路由回执。
func writeLongCommandResult(sc *safeConn, store *commandResultStore, request shared.Envelope, code, message string, data any) error {
	if store == nil {
		env := shared.Envelope{
			Kind: shared.KindResponse, Type: request.Type,
			RequestID: request.RequestID, TraceID: request.TraceID,
			Code: code, Message: message, Data: mustJSON(data),
		}
		if sc == nil {
			return errors.New("no active agent connection")
		}
		return sc.writeJSON(env)
	}
	rec, _, err := store.Record(request, code, message, data)
	if err != nil {
		return err
	}
	return deliverCommandResult(sc, store, rec.Envelope())
}

// replayStoredLongCommandResult 若该 request_id 已有持久化结果，则直接补发回执
// 并返回 true（不重复执行升级）；无记录返回 false。
func replayStoredLongCommandResult(sc *safeConn, store *commandResultStore, request shared.Envelope) bool {
	if store == nil {
		return false
	}
	rec, ok := store.Lookup(request.RequestID, request.Type)
	if !ok {
		return false
	}
	if err := deliverCommandResult(sc, store, rec.Envelope()); err != nil {
		log.Printf("replay %s result request_id=%s: %v", request.Type, request.RequestID, err)
	}
	return true
}
