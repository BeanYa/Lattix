package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"lattix/agent/internal/fileutil"
	"lattix/shared"
)

// commandState is the persisted queue entry state (queuedAgentCommand.State). The
// queue is stored as JSON, so the string values are part of the on-disk format and
// must not change. Transition table:
//
//	queued  → running (picked up by the executor loop)
//	running → (removed after execution; a crash resets it to queued on load)
type commandState string

const (
	commandStateQueued  commandState = "queued"
	commandStateRunning commandState = "running"
)

var commandTransitions = map[commandState]map[commandState]bool{
	commandStateQueued: {
		commandStateRunning: true,
	},
	commandStateRunning: {},
}

// Valid reports whether s is a known command state.
func (s commandState) Valid() bool {
	_, ok := commandTransitions[s]
	return ok
}

// validCommandTransition reports whether the from → to command transition is
// legal (same-state is idempotent).
func validCommandTransition(from, to commandState) bool {
	if from == to {
		return true
	}
	targets, ok := commandTransitions[from]
	return ok && targets[to]
}

type queuedAgentCommand struct {
	Envelope  shared.Envelope `json:"envelope"`
	Priority  int             `json:"priority"`
	State     commandState    `json:"state"` // queued|running
	CreatedAt time.Time       `json:"created_at"`
	// transient 命令（应用层分段 sync.chunk）只在内存队列保持顺序执行，不落盘：
	// Agent 重启/断线后由 Panel 重发整条逻辑命令的分片，避免巨型分片写放大。
	Transient bool `json:"-"`
}

type commandQueueJournal struct {
	Version  int                  `json:"version"`
	Commands []queuedAgentCommand `json:"commands"`
}

// commandQueuePersistDelay 是命令队列异步落盘的合并窗口：读循环连续收到多条
// 重放命令时，只在窗口结束时合并写一次完整日志，避免每条命令同步 MarshalIndent（RC6）。
var commandQueuePersistDelay = 5 * time.Millisecond

// commandQueueBatchDelay 是连续用户增删命令的短暂聚合窗口：让面板批量扇出的
// add_user/remove_user 合并为一次配置校验/落盘，而不是逐条改写整份 xray.json。
var commandQueueBatchDelay = 5 * time.Millisecond

// commandQueueWriteFile 便于测试观察/注入队列落盘行为。
var commandQueueWriteFile = fileutil.WriteFileAtomic

// commandQueuePanicBackoff prevents a persistent panic in the queue loop from
// tight-looping and spamming logs; variable for tests.
var commandQueuePanicBackoff = 100 * time.Millisecond

type persistentCommandQueue struct {
	mu       sync.Mutex
	path     string
	commands []queuedAgentCommand
	execute  func(shared.Envelope)
	// executeBatch 可选：把队列头部连续的纯用户增删命令合并为一批执行，
	// 由调用方在一次配置提交中完成多用户变更；返回 false 表示当前无法处理
	// （例如无活跃连接），命令保留队列等待下次 Attach 重试。nil 时退回逐条 execute。
	executeBatch func([]shared.Envelope) bool
	after        func(shared.Envelope)
	attachID     uint64
	wake         chan struct{}

	dirty        bool
	persistWake  chan struct{}
	persistReq   chan chan error
	persistDelay time.Duration
	batchDelay   time.Duration
	panicBackoff time.Duration
	writeFile    func(string, []byte, os.FileMode) error
}

func newPersistentCommandQueue(path string, after func(shared.Envelope)) (*persistentCommandQueue, error) {
	queue := &persistentCommandQueue{
		path: path, after: after, wake: make(chan struct{}, 1),
		persistWake: make(chan struct{}, 1), persistReq: make(chan chan error),
		persistDelay: commandQueuePersistDelay, batchDelay: commandQueueBatchDelay,
		panicBackoff: commandQueuePanicBackoff,
		writeFile:    commandQueueWriteFile,
	}
	if err := queue.load(); err != nil {
		log.Printf("load command queue: %v (starting with empty queue)", err)
	}
	go queue.loop()
	go queue.persistLoop()
	return queue, nil
}

func (q *persistentCommandQueue) Attach(execute func(shared.Envelope)) uint64 {
	return q.AttachBatch(execute, nil)
}

// AttachBatch binds the single-command executor and an optional coalescing
// executor for contiguous pure user add/remove commands. Passing batch=nil
// keeps the original one-command-at-a-time behavior.
func (q *persistentCommandQueue) AttachBatch(execute func(shared.Envelope), batch func([]shared.Envelope) bool) uint64 {
	q.mu.Lock()
	q.attachID++
	id := q.attachID
	q.execute = execute
	q.executeBatch = batch
	q.mu.Unlock()
	q.signal()
	return id
}

func (q *persistentCommandQueue) Detach(id uint64) {
	q.mu.Lock()
	if q.attachID == id {
		q.execute = nil
		q.executeBatch = nil
	}
	q.mu.Unlock()
}

func (q *persistentCommandQueue) Submit(envelope shared.Envelope) error {
	q.mu.Lock()
	for _, command := range q.commands {
		if command.Envelope.RequestID == envelope.RequestID {
			execute := q.execute
			isTest := envelope.Type == shared.TypeServerTestRun
			q.mu.Unlock()
			// A resent running test command needs a fresh ACCEPTED response on the
			// new connection. Manager.Accept is idempotent for the same task.
			if isTest && execute != nil {
				go func() {
					defer recoverGoroutine("command queue test dispatch")
					execute(envelope)
				}()
			}
			return nil
		}
	}
	q.commands = append(q.commands, queuedAgentCommand{
		Envelope: envelope, Priority: commandPriority(envelope.Type), State: commandStateQueued,
		CreatedAt: time.Now().UTC(), Transient: envelope.Type == shared.TypeSyncChunk,
	})
	q.dirty = true
	q.mu.Unlock()
	q.signalPersist()
	q.signal()
	return nil
}

func (q *persistentCommandQueue) signalPersist() {
	select {
	case q.persistWake <- struct{}{}:
	default:
	}
}

// persistLoop 合并并异步落盘：Submit/执行进度只标记 dirty 并唤醒，磁盘 I/O 与
// JSON 序列化发生在独立 goroutine，不阻塞 WS 读循环（RC6）；批量执行/移除在
// 同一防抖窗口内合并为一次写盘，消除逐条全量落盘的 O(n²) 写放大。
func (q *persistentCommandQueue) persistLoop() {
	for {
		q.persistOnce()
	}
}

func (q *persistentCommandQueue) persistOnce() {
	defer recoverGoroutine("command queue persist loop")
	select {
	case <-q.persistWake:
		if q.waitPersistWindow() {
			if err := q.flushDirtySafe(); err != nil {
				log.Printf("persist command queue: %v", err)
			}
		}
	case req := <-q.persistReq:
		req <- q.flushDirtySafe()
	}
}

// waitPersistWindow 等待防抖窗口结束；期间若收到同步 Flush 请求则立即落盘并
// 返回 false（外层循环继续等待下一次唤醒）。
func (q *persistentCommandQueue) waitPersistWindow() bool {
	delay := q.persistDelay
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case req := <-q.persistReq:
		req <- q.flushDirtySafe()
		return false
	}
}

func (q *persistentCommandQueue) flushDirtySafe() (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered in command queue persist: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("command queue persist panic: %v", r)
		}
	}()
	return q.flushDirty()
}

func (q *persistentCommandQueue) flushDirty() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.dirty {
		return nil
	}
	return q.saveLocked()
}

// Flush 等待当前待落盘变更写入磁盘（测试/关停收尾/关键命令完成前用）。
func (q *persistentCommandQueue) Flush() error {
	done := make(chan error, 1)
	q.persistReq <- done
	return <-done
}

func commandPriority(commandType string) int {
	switch commandType {
	case shared.TypeUpgradeAgent:
		return 100
	case shared.TypeUninstall:
		return 90
	case shared.TypeUpgradeXray:
		return 70
	case shared.TypeServerTestRun:
		return 10
	default:
		return 50
	}
}

func isBatchableUserCommand(envelope shared.Envelope) bool {
	if envelope.Type == shared.TypeRemoveUser {
		return true
	}
	if envelope.Type != shared.TypeAddUser {
		return false
	}
	// 权威全量同步（SyncClients/SyncGeneration）必须走单命令执行路径，确保
	// 代际保护/摘要幂等逻辑生效；普通增量 add_user 才参与批量合并。
	var payload shared.AddUserPayload
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		return true
	}
	return !payload.SyncClients && payload.SyncGeneration == 0
}

// isCriticalQueuedCommand identifies process-exit / long-running commands whose
// queue removal must be durably flushed synchronously.
func isCriticalQueuedCommand(commandType string) bool {
	switch commandType {
	case shared.TypeUpgradeAgent, shared.TypeUninstall, shared.TypeUpgradeXray:
		return true
	default:
		return false
	}
}

func (q *persistentCommandQueue) loop() {
	for {
		q.runLoopCycle()
	}
}

type queueStepResult int

const (
	queueStepNone queueStepResult = iota
	queueStepDone
	queueStepDeferred
)

// runLoopCycle 执行一轮队列唤醒后的排空循环；panic 会被记录并退避后重新唤醒，
// 保证单个异常命令/边界 bug 不会击穿 Agent 进程、静默停掉命令队列或紧循环刷日志。
func (q *persistentCommandQueue) runLoopCycle() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered in command queue loop: %v\n%s", r, debug.Stack())
			if backoff := q.panicBackoff; backoff > 0 {
				time.Sleep(backoff)
			}
			q.signal()
		}
	}()
	<-q.wake
	for {
		q.mu.Lock()
		index := q.nextLocked()
		execute := q.execute
		batch := q.executeBatch
		if index < 0 || execute == nil {
			q.mu.Unlock()
			return
		}
		headEnvelope := q.commands[index].Envelope
		q.mu.Unlock()

		if batch != nil && isBatchableUserCommand(headEnvelope) {
			if q.batchDelay > 0 {
				time.Sleep(q.batchDelay)
			}
			switch q.stepBatch() {
			case queueStepDone:
				continue
			case queueStepDeferred:
				// Batch could not be handled (e.g. no active connection); commands
				// remain queued until the next Attach/Submit wake.
				return
			}
			// No batch progress: a higher-priority/non-user command may have
			// arrived during the aggregation window, or execute detached.
			if q.stepSingle() {
				continue
			}
			q.mu.Lock()
			idle := q.nextLocked() < 0 || q.execute == nil
			q.mu.Unlock()
			if idle {
				return
			}
			continue
		}
		if q.stepSingle() {
			continue
		}
		// Re-check whether the queue really has work left; if execute detached
		// or the queue emptied, go back to sleep until the next wake.
		q.mu.Lock()
		idle := q.nextLocked() < 0 || q.execute == nil
		q.mu.Unlock()
		if idle {
			return
		}
	}
}

func (q *persistentCommandQueue) runExecutor(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered in command queue executor: %v\n%s", r, debug.Stack())
		}
	}()
	fn()
}

func (q *persistentCommandQueue) stepSingle() bool {
	q.mu.Lock()
	index := q.nextLocked()
	if index < 0 || q.execute == nil {
		q.mu.Unlock()
		return false
	}
	from := q.commands[index].State
	if !validCommandTransition(from, commandStateRunning) {
		command := q.commands[index]
		q.mu.Unlock()
		log.Printf("command queue: invalid transition %q → %q for request_id=%s (dropping entry)", from, commandStateRunning, command.Envelope.RequestID)
		q.mu.Lock()
		q.removeRequestLocked(command.Envelope.RequestID)
		q.dirty = true
		q.mu.Unlock()
		q.signalPersist()
		return true
	}
	q.commands[index].State = commandStateRunning
	command := q.commands[index]
	q.dirty = true
	execute := q.execute
	q.mu.Unlock()
	q.signalPersist()

	critical := isCriticalQueuedCommand(command.Envelope.Type)
	if critical {
		if err := q.Flush(); err != nil {
			log.Printf("persist command queue before %s: %v", command.Envelope.Type, err)
		}
	}
	q.runExecutor(func() { execute(command.Envelope) })
	if q.after != nil {
		q.runExecutor(func() { q.after(command.Envelope) })
	}

	q.mu.Lock()
	q.removeRequestLocked(command.Envelope.RequestID)
	q.dirty = true
	q.mu.Unlock()
	if critical {
		if err := q.Flush(); err != nil {
			log.Printf("persist command queue after %s: %v", command.Envelope.Type, err)
		}
	} else {
		q.signalPersist()
	}
	return true
}

func (q *persistentCommandQueue) stepBatch() queueStepResult {
	q.mu.Lock()
	index := q.nextLocked()
	if index < 0 || q.execute == nil || q.executeBatch == nil {
		q.mu.Unlock()
		return queueStepNone
	}
	if !isBatchableUserCommand(q.commands[index].Envelope) {
		q.mu.Unlock()
		return queueStepNone
	}
	order := q.executionOrderLocked()
	var selected []int
	for _, idx := range order {
		if q.commands[idx].State == commandStateRunning {
			// A running command must finish alone; let the single path handle it.
			selected = nil
			break
		}
		if !isBatchableUserCommand(q.commands[idx].Envelope) {
			break
		}
		selected = append(selected, idx)
	}
	if len(selected) == 0 {
		q.mu.Unlock()
		return queueStepNone
	}
	batchFn := q.executeBatch
	envelopes := make([]shared.Envelope, 0, len(selected))
	for _, idx := range selected {
		q.commands[idx].State = commandStateRunning
		envelopes = append(envelopes, q.commands[idx].Envelope)
	}
	q.dirty = true
	q.mu.Unlock()
	q.signalPersist()

	handled := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("panic recovered in command queue batch executor: %v\n%s", r, debug.Stack())
			}
		}()
		handled = batchFn(envelopes)
	}()
	if !handled {
		// Defer the batch: restore entries to queued so a later Attach/Submit
		// retries them instead of silently deleting them.
		q.mu.Lock()
		for _, env := range envelopes {
			for idx := range q.commands {
				if q.commands[idx].Envelope.RequestID == env.RequestID && q.commands[idx].State == commandStateRunning {
					q.commands[idx].State = commandStateQueued
					break
				}
			}
		}
		q.dirty = true
		q.mu.Unlock()
		q.signalPersist()
		return queueStepDeferred
	}
	if q.after != nil {
		for _, env := range envelopes {
			env := env
			q.runExecutor(func() { q.after(env) })
		}
	}

	q.mu.Lock()
	for _, env := range envelopes {
		q.removeRequestLocked(env.RequestID)
	}
	q.dirty = true
	q.mu.Unlock()
	q.signalPersist()
	return queueStepDone
}

// executionOrderLocked returns queue indexes ordered exactly like nextLocked:
// running entries first, then priority descending, then creation time ascending.
func (q *persistentCommandQueue) executionOrderLocked() []int {
	order := make([]int, len(q.commands))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ca, cb := q.commands[order[a]], q.commands[order[b]]
		if (ca.State == commandStateRunning) != (cb.State == commandStateRunning) {
			return ca.State == commandStateRunning
		}
		if ca.Priority != cb.Priority {
			return ca.Priority > cb.Priority
		}
		return ca.CreatedAt.Before(cb.CreatedAt)
	})
	return order
}

func (q *persistentCommandQueue) removeRequestLocked(requestID string) {
	for current := range q.commands {
		if q.commands[current].Envelope.RequestID == requestID {
			q.commands = append(q.commands[:current], q.commands[current+1:]...)
			return
		}
	}
}

func (q *persistentCommandQueue) nextLocked() int {
	best := -1
	for index := range q.commands {
		if q.commands[index].State == commandStateRunning {
			return index
		}
		if best < 0 || q.commands[index].Priority > q.commands[best].Priority ||
			(q.commands[index].Priority == q.commands[best].Priority && q.commands[index].CreatedAt.Before(q.commands[best].CreatedAt)) {
			best = index
		}
	}
	return best
}

// load 读取持久化队列。截断/损坏/非法 JSON 会被原子备份为
// <file>.corrupt.<timestamp> 并以干净空队列继续，绝不因半写文件让 Agent
// 启动即 fatal 砖化（控制面重连后会重新下发/reconcile）。
func (q *persistentCommandQueue) load() error {
	raw, err := os.ReadFile(q.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		q.recoverCorrupt(fmt.Errorf("read command queue: %w", err))
		return nil
	}
	var journal commandQueueJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		q.recoverCorrupt(fmt.Errorf("decode command queue: %w", err))
		return nil
	}
	if journal.Version != 1 {
		q.recoverCorrupt(fmt.Errorf("unsupported command queue version %d", journal.Version))
		return nil
	}
	seen := make(map[string]struct{}, len(journal.Commands))
	for index := range journal.Commands {
		command := &journal.Commands[index]
		if err := command.Envelope.Validate(); err != nil || command.Envelope.Kind != shared.KindRequest {
			q.recoverCorrupt(fmt.Errorf("invalid queued command request_id=%q: %v", command.Envelope.RequestID, err))
			return nil
		}
		if _, exists := seen[command.Envelope.RequestID]; exists {
			q.recoverCorrupt(fmt.Errorf("duplicate request in command queue: %s", command.Envelope.RequestID))
			return nil
		}
		seen[command.Envelope.RequestID] = struct{}{}
		if !command.State.Valid() {
			q.recoverCorrupt(fmt.Errorf("invalid queued command state %q", command.State))
			return nil
		}
		command.State = commandStateQueued
		command.Priority = commandPriority(command.Envelope.Type)
	}
	q.commands = journal.Commands
	if err := q.saveLocked(); err != nil {
		log.Printf("persist normalized command queue: %v", err)
	}
	return nil
}

func (q *persistentCommandQueue) recoverCorrupt(cause error) {
	q.commands = nil
	q.dirty = false
	backup, err := fileutil.BackupCorruptFile(q.path)
	switch {
	case backup == "":
		log.Printf("command queue: %s corrupted (%v); rename backup failed: %v (starting with empty queue)", q.path, cause, err)
	case err != nil:
		log.Printf("command queue: %s corrupted (%v); backed up to %s but securing/pruning backup failed: %v (starting with empty queue)", q.path, cause, backup, err)
	default:
		log.Printf("command queue: %s corrupted (%v); backed up to %s and starting with empty queue", q.path, cause, backup)
	}
}

func (q *persistentCommandQueue) saveLocked() error {
	if len(q.commands) == 0 {
		if err := os.Remove(q.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		q.dirty = false
		return nil
	}
	commands := make([]queuedAgentCommand, 0, len(q.commands))
	for _, command := range q.commands {
		if !command.Transient {
			commands = append(commands, command)
		}
	}
	if len(commands) == 0 {
		if err := os.Remove(q.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		q.dirty = false
		return nil
	}
	sort.SliceStable(commands, func(i, j int) bool { return commands[i].CreatedAt.Before(commands[j].CreatedAt) })
	raw, err := json.MarshalIndent(commandQueueJournal{Version: 1, Commands: commands}, "", "  ")
	if err != nil {
		return err
	}
	writeFile := q.writeFile
	if writeFile == nil {
		writeFile = fileutil.WriteFileAtomic
	}
	if err := writeFile(q.path, raw, 0o600); err != nil {
		return err
	}
	q.dirty = false
	return nil
}

func (q *persistentCommandQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
