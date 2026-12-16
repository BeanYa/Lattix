package main

import (
	"log"
	"runtime/debug"
	"sync"
	"time"

	"lattix/agent/internal/state"
	"lattix/shared"
)

// panelObservationPersistDelay 是 panel.lifecycle.changed 落盘防抖窗口：面板
// 连续推送/重放生命周期快照时只合并写最后一次，避免同步 SaveWith 堵死读循环。
var panelObservationPersistDelay = 20 * time.Millisecond

// Consecutive panic retry policy: exponential backoff, bounded attempts, then
// degrade with a single log line instead of a 20ms log storm.
var (
	panelObservationMaxPanicAttempts = 3
	panelObservationPanicBaseBackoff = 20 * time.Millisecond
)

func panelObservationPanicDelay(attempt int) time.Duration {
	base := panelObservationPanicBaseBackoff
	if base <= 0 {
		base = 20 * time.Millisecond
	}
	delay := base
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= time.Second {
			return time.Second
		}
	}
	if delay > time.Second {
		delay = time.Second
	}
	return delay
}

// savePanelObservation is a test seam for exercising panic recovery while
// persisting an observation snapshot.
var savePanelObservation = func(path string, st *state.State, snapshot *shared.PanelLifecycleSnapshot) error {
	return state.SaveWith(path, st, func(s *state.State) {
		s.PanelObservation = snapshot
	})
}

// panelObservationPersister 在独立 goroutine 中串行、合并落盘 PanelObservation。
type panelObservationPersister struct {
	mu        sync.Mutex
	statePath string
	st        *state.State
	delay     time.Duration

	pending *shared.PanelLifecycleSnapshot
	running bool
}

func newPanelObservationPersister(statePath string, st *state.State) *panelObservationPersister {
	return &panelObservationPersister{
		statePath: statePath, st: st, delay: panelObservationPersistDelay,
	}
}

// Schedule 记录最新快照并确保后台写盘协程运行；同一时刻最多一个写盘循环，
// 循环内总是取最新快照，自然合并突发消息。
func (p *panelObservationPersister) Schedule(snapshot shared.PanelLifecycleSnapshot) {
	copy := snapshot
	p.mu.Lock()
	p.pending = &copy
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()
	go p.run()
}

func (p *panelObservationPersister) run() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered in panel observation persister: %v\n%s", r, debug.Stack())
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
		}
	}()
	panicAttempts := 0
	for {
		wait := p.delay
		if panicAttempts > 0 {
			wait = panelObservationPanicDelay(panicAttempts)
		}
		if wait > 0 {
			time.Sleep(wait)
		}
		p.mu.Lock()
		snapshot := p.pending
		p.pending = nil
		if snapshot == nil {
			p.running = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		if p.persistSnapshot(*snapshot) {
			panicAttempts = 0
			continue
		}
		// A panic interrupted SaveWith after the snapshot was taken: restore it
		// (unless a newer snapshot already arrived) and retry with exponential
		// backoff, bounded so a deterministic panic cannot storm logs forever.
		panicAttempts++
		p.mu.Lock()
		if p.pending == nil {
			copy := *snapshot
			p.pending = &copy
		}
		if maxAttempts := panelObservationMaxPanicAttempts; maxAttempts > 0 && panicAttempts >= maxAttempts {
			p.running = false
			p.mu.Unlock()
			log.Printf("panel observation persistence degraded after %d consecutive panics; exiting worker", panicAttempts)
			return
		}
		p.mu.Unlock()
	}
}

// persistSnapshot writes one snapshot with panic isolation; returns false only
// when a panic occurred so the caller can restore/retry the snapshot.
func (p *panelObservationPersister) persistSnapshot(snapshot shared.PanelLifecycleSnapshot) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered saving panel observation: %v\n%s", r, debug.Stack())
			ok = false
		}
	}()
	if err := savePanelObservation(p.statePath, p.st, &snapshot); err != nil {
		log.Printf("save panel lifecycle: %v", err)
	}
	return true
}
