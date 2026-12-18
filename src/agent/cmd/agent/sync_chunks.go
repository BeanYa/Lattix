package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"lattix/shared"
)

type syncCachedResponse struct {
	Code    string
	Message string
	Data    json.RawMessage
}

type syncDecision int

const (
	syncApply syncDecision = iota
	syncDuplicate
	syncStale
	syncConflict
)

type syncTargetState struct {
	Generation int64
	Digest     string
	Response   syncCachedResponse
}

type syncTransferState struct {
	ID                string
	Target            shared.SyncTarget
	TargetKey         string
	OriginalType      string
	OriginalRequestID string
	OriginalTraceID   string
	Digest            string
	ChunkCount        int
	TotalBytes        int
	ReceivedBytes     int
	Chunks            map[int]string // index → sha256 of raw chunk for duplicate verification
	Files             map[int]string
	CreatedAt         time.Time
	LastAccess        time.Time
}

type syncStageOutcome int

const (
	syncStageStaged syncStageOutcome = iota
	syncStageComplete
	syncStageDuplicate
	syncStageStale
	syncStageConflict
	syncStageLimit
	syncStageIgnored
)

type syncStageResult struct {
	Outcome           syncStageOutcome
	Message           string
	Cached            *syncCachedResponse
	Data              []byte
	TransferID        string
	OriginalType      string
	OriginalRequestID string
	OriginalTraceID   string
	Target            shared.SyncTarget
}

type syncCoordinatorLimits struct {
	MaxBytes      int
	MaxTotalBytes int
	MaxChunks     int
	MaxChunkBytes int
	MaxTransfers  int
	MaxAge        time.Duration
	MaxResults    int
}

func defaultSyncCoordinatorLimits() syncCoordinatorLimits {
	return syncCoordinatorLimits{
		MaxBytes:      shared.SyncChunkMaxBytes,
		MaxTotalBytes: shared.SyncChunkMaxBytes + (64 << 20),
		MaxChunks:     shared.SyncChunkMaxChunks,
		MaxChunkBytes: 4 << 20,
		MaxTransfers:  shared.SyncChunkMaxTransfers,
		MaxAge:        10 * time.Minute,
		MaxResults:    64,
	}
}

// syncCoordinator 负责 Agent 侧应用层分段同步：
//   - 分段暂存到磁盘（有界：单传输/总字节/分片数/活跃传输数/存活时间）；
//   - 收齐后校验总字节与 sha256 摘要，再把完整载荷交给正常命令处理并原子应用；
//   - 以 (targetKind,targetID) 的单调 generation + 载荷摘要防止旧版本覆盖新撤销；
//   - 已完成/失败的 transferID 结果缓存支持重试幂等；
//   - 结果缓存与暂存都有上界，超限显式失败而非截断或当成全量。
type syncCoordinator struct {
	mu             sync.Mutex
	dir            string
	statePath      string
	transfers      map[string]*syncTransferState
	targetTransfer map[string]string
	lastApplied    map[string]syncTargetState
	targetOrder    []string
	results        map[string]syncCachedResponse
	resultOrder    []string
	totalStaged    int64
	limits         syncCoordinatorLimits
	now            func() time.Time
}

const (
	syncPersistedStateVersion = 1
	syncMaxPersistedTargets   = 4096
)

type syncPersistedResponse struct {
	Code    string          `json:"code"`
	Message string          `json:"message,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type syncPersistedTarget struct {
	Generation int64                 `json:"generation"`
	Digest     string                `json:"digest"`
	Response   syncPersistedResponse `json:"response"`
}

type syncPersistedState struct {
	Version int                            `json:"version"`
	Targets map[string]syncPersistedTarget `json:"targets"`
}

func newSyncCoordinator(limits syncCoordinatorLimits) *syncCoordinator {
	return newSyncCoordinatorWithPersistence(limits, "")
}

// newSyncCoordinatorWithPersistence 创建协调器并从 statePath 恢复已应用目标代际/
// 摘要/回执缓存；进程重启后持久化队列中的旧快照仍会被拒绝，避免恢复已撤销身份。
func newSyncCoordinatorWithPersistence(limits syncCoordinatorLimits, statePath string) *syncCoordinator {
	if limits.MaxBytes <= 0 {
		limits = defaultSyncCoordinatorLimits()
	}
	c := &syncCoordinator{
		statePath:      statePath,
		transfers:      map[string]*syncTransferState{},
		targetTransfer: map[string]string{},
		lastApplied:    map[string]syncTargetState{},
		results:        map[string]syncCachedResponse{},
		limits:         limits,
		now:            time.Now,
	}
	c.loadPersistedStateLocked()
	return c
}

func (c *syncCoordinator) loadPersistedStateLocked() {
	if c.statePath == "" {
		return
	}
	raw, err := os.ReadFile(c.statePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("sync coordinator: read state %s: %v", c.statePath, err)
		}
		return
	}
	var persisted syncPersistedState
	if err := json.Unmarshal(raw, &persisted); err != nil || persisted.Version != syncPersistedStateVersion {
		log.Printf("sync coordinator: ignore invalid state %s (version=%d err=%v)", c.statePath, persisted.Version, err)
		return
	}
	keys := make([]string, 0, len(persisted.Targets))
	for key, target := range persisted.Targets {
		if key == "" || target.Generation <= 0 || len(target.Digest) != 64 {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > syncMaxPersistedTargets {
		keys = keys[len(keys)-syncMaxPersistedTargets:]
	}
	for _, key := range keys {
		target := persisted.Targets[key]
		c.lastApplied[key] = syncTargetState{
			Generation: target.Generation,
			Digest:     target.Digest,
			Response: syncCachedResponse{
				Code: target.Response.Code, Message: target.Response.Message, Data: target.Response.Data,
			},
		}
		c.targetOrder = append(c.targetOrder, key)
	}
}

func (c *syncCoordinator) savePersistedStateLocked() {
	if c.statePath == "" {
		return
	}
	persisted := syncPersistedState{
		Version: syncPersistedStateVersion,
		Targets: make(map[string]syncPersistedTarget, len(c.targetOrder)),
	}
	for _, key := range c.targetOrder {
		state, ok := c.lastApplied[key]
		if !ok {
			continue
		}
		persisted.Targets[key] = syncPersistedTarget{
			Generation: state.Generation, Digest: state.Digest,
			Response: syncPersistedResponse{Code: state.Response.Code, Message: state.Response.Message, Data: state.Response.Data},
		}
	}
	raw, err := json.Marshal(persisted)
	if err != nil {
		log.Printf("sync coordinator: encode state: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.statePath), 0o700); err != nil {
		log.Printf("sync coordinator: create state dir: %v", err)
		return
	}
	tmp := c.statePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("sync coordinator: write state: %v", err)
		return
	}
	if err := os.Rename(tmp, c.statePath); err != nil {
		_ = os.Remove(tmp)
		log.Printf("sync coordinator: commit state: %v", err)
	}
}

// recordTargetStateLocked 更新目标代际状态并落盘；持久目标数量有界（淘汰最旧键）。
func (c *syncCoordinator) recordTargetStateLocked(key string, state syncTargetState) {
	if _, exists := c.lastApplied[key]; !exists {
		c.targetOrder = append(c.targetOrder, key)
	}
	c.lastApplied[key] = state
	for len(c.targetOrder) > syncMaxPersistedTargets {
		oldest := c.targetOrder[0]
		c.targetOrder = c.targetOrder[1:]
		delete(c.lastApplied, oldest)
	}
	c.savePersistedStateLocked()
}

func (c *syncCoordinator) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.transfers {
		c.removeTransferFilesLocked(t)
	}
	c.transfers = map[string]*syncTransferState{}
	c.targetTransfer = map[string]string{}
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
		c.dir = ""
	}
}

func (c *syncCoordinator) ensureDirLocked() (string, error) {
	if c.dir != "" {
		return c.dir, nil
	}
	dir, err := os.MkdirTemp("", "lattix-agent-sync-*")
	if err != nil {
		return "", err
	}
	c.dir = dir
	return dir, nil
}

func (c *syncCoordinator) removeTransferFilesLocked(t *syncTransferState) {
	for _, path := range t.Files {
		_ = os.Remove(path)
	}
	delete(c.transfers, t.ID)
	if id, ok := c.targetTransfer[t.TargetKey]; ok && id == t.ID {
		delete(c.targetTransfer, t.TargetKey)
	}
	c.totalStaged -= int64(t.ReceivedBytes)
	if c.totalStaged < 0 {
		c.totalStaged = 0
	}
}

func (c *syncCoordinator) cleanupExpiredLocked(now time.Time) {
	for _, t := range c.transfers {
		if now.Sub(t.LastAccess) > c.limits.MaxAge {
			c.removeTransferFilesLocked(t)
		}
	}
}

func (c *syncCoordinator) cacheResultLocked(transferID string, response syncCachedResponse) {
	if transferID == "" {
		return
	}
	if c.limits.MaxResults <= 0 {
		return
	}
	if _, exists := c.results[transferID]; !exists {
		c.resultOrder = append(c.resultOrder, transferID)
	}
	c.results[transferID] = response
	for len(c.resultOrder) > c.limits.MaxResults {
		oldest := c.resultOrder[0]
		c.resultOrder = c.resultOrder[1:]
		delete(c.results, oldest)
	}
}

// BeginDirect 检查一条完整（未分段或已重组）权威命令的代际：
//   - 旧 generation（含无代际旧命令遇到已应用代际）→ syncStale；
//   - 同 generation 且摘要一致 → syncDuplicate（返回缓存回执，不重复应用）；
//   - 同 generation 但摘要不同 → syncConflict；
//   - 新 generation 或无代际且尚无已应用代际 → syncApply。
func (c *syncCoordinator) BeginDirect(target shared.SyncTarget, digest string) (syncDecision, *syncCachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupExpiredLocked(c.now())
	key := targetKindKey(target)
	if key == "" {
		return syncApply, nil
	}
	state, ok := c.lastApplied[key]
	if !ok {
		return syncApply, nil
	}
	if target.Generation <= 0 || target.Generation < state.Generation {
		return syncStale, nil
	}
	if target.Generation == state.Generation {
		if digest == state.Digest {
			resp := state.Response
			return syncDuplicate, &resp
		}
		return syncConflict, nil
	}
	return syncApply, nil
}

// HasAppliedTarget 报告目标是否已应用过权威代际（>0）；用于拒绝已过时的非权威
// 增量客户端变更在权威快照之后重新加回撤销/停用身份。
func (c *syncCoordinator) HasAppliedTarget(target shared.SyncTarget) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := targetKindKey(target)
	if key == "" {
		return false
	}
	state, ok := c.lastApplied[key]
	return ok && state.Generation > 0
}

// RecordTargetSuccess 记录成功应用的权威状态与回执（供同代重试幂等返回）。
func (c *syncCoordinator) RecordTargetSuccess(target shared.SyncTarget, digest string, response syncCachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := targetKindKey(target)
	if key == "" || target.Generation <= 0 {
		return
	}
	state, ok := c.lastApplied[key]
	if ok && target.Generation < state.Generation {
		return
	}
	if ok && target.Generation == state.Generation && digest != state.Digest {
		return
	}
	c.recordTargetStateLocked(key, syncTargetState{Generation: target.Generation, Digest: digest, Response: response})
}

func targetKindKey(target shared.SyncTarget) string {
	if target.Kind == "" || target.ID <= 0 {
		return ""
	}
	return target.Kind + ":" + fmt.Sprintf("%d", target.ID)
}

func (c *syncCoordinator) CacheFailure(transferID string, response syncCachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cacheResultLocked(transferID, response)
}

func (c *syncCoordinator) CacheSuccess(transferID string, response syncCachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cacheResultLocked(transferID, response)
}

// Stage 接收一个分段：校验元数据/重复/代际/资源边界，写入临时文件；收齐并校验
// 摘要后返回完整内层载荷字节供调用方原子应用。
func (c *syncCoordinator) Stage(p shared.SyncChunkPayload) syncStageResult {
	result := syncStageResult{
		TransferID: p.TransferID, OriginalType: p.OriginalType,
		OriginalRequestID: p.OriginalRequestID, OriginalTraceID: p.OriginalTraceID,
		Target: shared.SyncTarget{Kind: p.TargetKind, ID: p.TargetID, Generation: p.Generation},
	}
	fail := func(outcome syncStageOutcome, message string) syncStageResult {
		result.Outcome = outcome
		result.Message = message
		return result
	}
	if p.TransferID == "" || p.OriginalType == "" || p.OriginalRequestID == "" {
		return fail(syncStageConflict, "invalid sync chunk identity")
	}
	if p.ChunkCount > c.limits.MaxChunks {
		return fail(syncStageLimit, fmt.Sprintf("sync chunk count %d exceeds limit %d", p.ChunkCount, c.limits.MaxChunks))
	}
	if p.ChunkCount <= 0 || p.ChunkIndex < 0 || p.ChunkIndex >= p.ChunkCount {
		return fail(syncStageConflict, "invalid sync chunk index/count")
	}
	if p.TotalBytes <= 0 || p.TotalBytes > c.limits.MaxBytes {
		return fail(syncStageLimit, fmt.Sprintf("sync payload %d bytes exceeds staging limit %d", p.TotalBytes, c.limits.MaxBytes))
	}
	if len(p.Digest) != 64 {
		return fail(syncStageConflict, "invalid sync payload digest")
	}
	if _, err := hex.DecodeString(p.Digest); err != nil {
		return fail(syncStageConflict, "invalid sync payload digest")
	}
	raw, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil || len(raw) == 0 || len(raw) > c.limits.MaxChunkBytes {
		return fail(syncStageLimit, "invalid sync chunk data/size")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.cleanupExpiredLocked(now)
	key := targetKindKey(result.Target)
	if p.Generation > 0 && key == "" {
		return fail(syncStageConflict, "missing authoritative sync target")
	}
	// 重试幂等：同一 transfer 已成功/失败完成时直接返回缓存回执。
	if cached, ok := c.results[p.TransferID]; ok {
		cp := cached
		result.Outcome = syncStageDuplicate
		result.Cached = &cp
		return result
	}
	if key != "" {
		if state, ok := c.lastApplied[key]; ok {
			if p.Generation <= 0 || p.Generation < state.Generation {
				return fail(syncStageStale, "stale sync generation ignored")
			}
			if p.Generation == state.Generation {
				if p.Digest == state.Digest {
					cp := state.Response
					result.Outcome = syncStageDuplicate
					result.Cached = &cp
					return result
				}
				return fail(syncStageConflict, "sync generation reused with different payload")
			}
		}
		if activeID, ok := c.targetTransfer[key]; ok && activeID != p.TransferID {
			if active := c.transfers[activeID]; active != nil {
				if active.Target.Generation > p.Generation {
					return fail(syncStageStale, "newer staged sync generation exists")
				}
				if active.Target.Generation == p.Generation {
					return fail(syncStageConflict, "another sync transfer active for same generation")
				}
				c.removeTransferFilesLocked(active)
			} else {
				delete(c.targetTransfer, key)
			}
		}
	}
	transfer := c.transfers[p.TransferID]
	if transfer == nil {
		if len(c.transfers) >= c.limits.MaxTransfers {
			return fail(syncStageLimit, fmt.Sprintf("too many active sync transfers (limit %d)", c.limits.MaxTransfers))
		}
		if c.totalStaged+int64(len(raw)) > int64(c.limits.MaxTotalBytes) {
			return fail(syncStageLimit, "sync staging total byte limit exceeded")
		}
		transfer = &syncTransferState{
			ID: p.TransferID, Target: result.Target, TargetKey: key,
			OriginalType: p.OriginalType, OriginalRequestID: p.OriginalRequestID,
			OriginalTraceID: p.OriginalTraceID, Digest: p.Digest,
			ChunkCount: p.ChunkCount, TotalBytes: p.TotalBytes,
			Chunks: map[int]string{}, Files: map[int]string{},
			CreatedAt: now, LastAccess: now,
		}
		c.transfers[p.TransferID] = transfer
		if key != "" {
			c.targetTransfer[key] = p.TransferID
		}
	} else {
		if transfer.OriginalType != p.OriginalType || transfer.OriginalRequestID != p.OriginalRequestID ||
			transfer.Digest != p.Digest || transfer.ChunkCount != p.ChunkCount ||
			transfer.TotalBytes != p.TotalBytes || transfer.Target != result.Target {
			return fail(syncStageConflict, "sync chunk metadata mismatch")
		}
	}
	chunkHash := shared.DigestPayload(raw)
	if priorHash, exists := transfer.Chunks[p.ChunkIndex]; exists {
		if priorHash == chunkHash {
			transfer.LastAccess = now
			result.Outcome = syncStageStaged
			return result
		}
		return fail(syncStageConflict, "sync chunk duplicate index with different data")
	}
	dir, err := c.ensureDirLocked()
	if err != nil {
		return fail(syncStageLimit, fmt.Sprintf("create sync staging dir: %v", err))
	}
	fileID := shared.DigestPayload([]byte(p.TransferID))
	path := filepath.Join(dir, fmt.Sprintf("%s-%06d.part", fileID[:24], p.ChunkIndex))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fail(syncStageLimit, fmt.Sprintf("stage sync chunk: %v", err))
	}
	transfer.Chunks[p.ChunkIndex] = chunkHash
	transfer.Files[p.ChunkIndex] = path
	transfer.ReceivedBytes += len(raw)
	transfer.LastAccess = now
	c.totalStaged += int64(len(raw))
	if transfer.ReceivedBytes > c.limits.MaxBytes || c.totalStaged > int64(c.limits.MaxTotalBytes) {
		c.removeTransferFilesLocked(transfer)
		return fail(syncStageLimit, "sync staging byte limit exceeded")
	}
	if len(transfer.Chunks) < transfer.ChunkCount {
		result.Outcome = syncStageStaged
		return result
	}
	// 收齐：按 index 顺序重组并校验总长度与摘要。
	if transfer.ReceivedBytes != transfer.TotalBytes {
		c.removeTransferFilesLocked(transfer)
		return fail(syncStageConflict, fmt.Sprintf("sync payload size mismatch: got %d want %d", transfer.ReceivedBytes, transfer.TotalBytes))
	}
	full := make([]byte, 0, transfer.TotalBytes)
	for idx := 0; idx < transfer.ChunkCount; idx++ {
		path, ok := transfer.Files[idx]
		if !ok {
			c.removeTransferFilesLocked(transfer)
			return fail(syncStageConflict, "sync chunk missing")
		}
		chunk, readErr := os.ReadFile(path)
		if readErr != nil {
			c.removeTransferFilesLocked(transfer)
			return fail(syncStageLimit, fmt.Sprintf("read staged sync chunk: %v", readErr))
		}
		full = append(full, chunk...)
	}
	if len(full) != transfer.TotalBytes || shared.DigestPayload(full) != transfer.Digest {
		c.removeTransferFilesLocked(transfer)
		return fail(syncStageConflict, "sync payload digest/size mismatch")
	}
	// 暂存完成：在应用前清理暂存文件（字节交给调用方；若应用失败由结果缓存防重放）。
	c.removeTransferFilesLocked(transfer)
	result.Outcome = syncStageComplete
	result.Data = full
	return result
}

// discardTransfer 清理某传输（应用失败后调用）；已有结果缓存仍生效。
func (c *syncCoordinator) discardTransfer(transferID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if transfer := c.transfers[transferID]; transfer != nil {
		c.removeTransferFilesLocked(transfer)
	}
}

// checkInnerTarget 在应用重组载荷前再次确认目标代际（防止等待期间已有更新代际应用）。
func (c *syncCoordinator) checkInnerTarget(target shared.SyncTarget, digest string) (syncDecision, *syncCachedResponse) {
	return c.BeginDirect(target, digest)
}

// registerCompletedTransfer 记录一条分段传输的完成回执（成功/失败都可缓存），
// 并保证旧代际不会写入覆盖新代际。
func (c *syncCoordinator) registerCompletedTransfer(transferID string, target shared.SyncTarget, digest string, response syncCachedResponse, success bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cacheResultLocked(transferID, response)
	if !success {
		return
	}
	key := targetKindKey(target)
	if key == "" || target.Generation <= 0 {
		return
	}
	state, ok := c.lastApplied[key]
	if ok && (target.Generation < state.Generation || (target.Generation == state.Generation && digest != state.Digest)) {
		return
	}
	c.recordTargetStateLocked(key, syncTargetState{Generation: target.Generation, Digest: digest, Response: response})
}
