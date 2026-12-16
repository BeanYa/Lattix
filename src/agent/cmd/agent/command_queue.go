package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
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
}

type commandQueueJournal struct {
	Version  int                  `json:"version"`
	Commands []queuedAgentCommand `json:"commands"`
}

// commandQueuePersistDelay 是命令队列异步落盘的合并窗口：读循环连续收到多条
// 重放命令时，只在窗口结束时合并写一次完整日志，避免每条命令同步 MarshalIndent（RC6）。
var commandQueuePersistDelay = 5 * time.Millisecond

// commandQueueWriteFile 便于测试观察/注入队列落盘行为。
var commandQueueWriteFile = fileutil.WriteFileAtomic

type persistentCommandQueue struct {
	mu       sync.Mutex
	path     string
	commands []queuedAgentCommand
	execute  func(shared.Envelope)
	after    func(shared.Envelope)
	attachID uint64
	wake     chan struct{}

	dirty        bool
	persistWake  chan struct{}
	persistReq   chan chan error
	persistDelay time.Duration
	writeFile    func(string, []byte, os.FileMode) error
}

func newPersistentCommandQueue(path string, after func(shared.Envelope)) (*persistentCommandQueue, error) {
	queue := &persistentCommandQueue{
		path: path, after: after, wake: make(chan struct{}, 1),
		persistWake: make(chan struct{}, 1), persistReq: make(chan chan error),
		persistDelay: commandQueuePersistDelay, writeFile: commandQueueWriteFile,
	}
	if err := queue.load(); err != nil {
		return nil, err
	}
	go queue.loop()
	go queue.persistLoop()
	return queue, nil
}

func (q *persistentCommandQueue) Attach(execute func(shared.Envelope)) uint64 {
	q.mu.Lock()
	q.attachID++
	id := q.attachID
	q.execute = execute
	q.mu.Unlock()
	q.signal()
	return id
}

func (q *persistentCommandQueue) Detach(id uint64) {
	q.mu.Lock()
	if q.attachID == id {
		q.execute = nil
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
				go execute(envelope)
			}
			return nil
		}
	}
	q.commands = append(q.commands, queuedAgentCommand{
		Envelope: envelope, Priority: commandPriority(envelope.Type), State: commandStateQueued, CreatedAt: time.Now().UTC(),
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

// persistLoop 合并并异步落盘：Submit 只标记 dirty 并唤醒，磁盘 I/O 与 JSON
// 序列化发生在独立 goroutine，不阻塞 WS 读循环（RC6）。
func (q *persistentCommandQueue) persistLoop() {
	for {
		select {
		case <-q.persistWake:
			timer := time.NewTimer(q.persistDelay)
			select {
			case <-timer.C:
			case req := <-q.persistReq:
				timer.Stop()
				req <- q.flushDirty()
				continue
			}
			if err := q.flushDirty(); err != nil {
				log.Printf("persist command queue: %v", err)
			}
		case req := <-q.persistReq:
			req <- q.flushDirty()
		}
	}
}

func (q *persistentCommandQueue) flushDirty() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.dirty {
		return nil
	}
	return q.saveLocked()
}

// Flush 等待当前待落盘变更写入磁盘（测试/关停收尾用）。
func (q *persistentCommandQueue) Flush() error {
	done := make(chan error, 1)
	q.persistReq <- done
	return <-done
}

func (q *persistentCommandQueue) saveAndClearDirtyLocked() {
	_ = q.saveLocked()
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

func (q *persistentCommandQueue) loop() {
	for {
		<-q.wake
		for {
			q.mu.Lock()
			index := q.nextLocked()
			if index < 0 || q.execute == nil {
				q.mu.Unlock()
				break
			}
			from := q.commands[index].State
			if !validCommandTransition(from, commandStateRunning) {
				q.mu.Unlock()
				panic(fmt.Sprintf("invalid command queue transition %q → %q", from, commandStateRunning))
			}
			q.commands[index].State = commandStateRunning
			q.saveAndClearDirtyLocked()
			command := q.commands[index]
			execute := q.execute
			q.mu.Unlock()

			execute(command.Envelope)
			if q.after != nil {
				q.after(command.Envelope)
			}

			q.mu.Lock()
			for current := range q.commands {
				if q.commands[current].Envelope.RequestID == command.Envelope.RequestID {
					q.commands = append(q.commands[:current], q.commands[current+1:]...)
					break
				}
			}
			q.saveAndClearDirtyLocked()
			q.mu.Unlock()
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

func (q *persistentCommandQueue) load() error {
	raw, err := os.ReadFile(q.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var journal commandQueueJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		return fmt.Errorf("decode command queue: %w", err)
	}
	if journal.Version != 1 {
		return fmt.Errorf("unsupported command queue version %d", journal.Version)
	}
	seen := make(map[string]struct{}, len(journal.Commands))
	for index := range journal.Commands {
		command := &journal.Commands[index]
		if err := command.Envelope.Validate(); err != nil || command.Envelope.Kind != shared.KindRequest {
			return fmt.Errorf("invalid queued command: %w", err)
		}
		if _, exists := seen[command.Envelope.RequestID]; exists {
			return errors.New("duplicate request in command queue")
		}
		seen[command.Envelope.RequestID] = struct{}{}
		if !command.State.Valid() {
			return fmt.Errorf("invalid queued command state %q", command.State)
		}
		command.State = commandStateQueued
		command.Priority = commandPriority(command.Envelope.Type)
	}
	q.commands = journal.Commands
	return q.saveLocked()
}

func (q *persistentCommandQueue) saveLocked() error {
	if len(q.commands) == 0 {
		if err := os.Remove(q.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		q.dirty = false
		return nil
	}
	commands := append([]queuedAgentCommand(nil), q.commands...)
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
