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
	for {
		delay := p.delay
		if delay > 0 {
			time.Sleep(delay)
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
		if err := state.SaveWith(p.statePath, p.st, func(s *state.State) {
			s.PanelObservation = snapshot
		}); err != nil {
			log.Printf("save panel lifecycle: %v", err)
		}
	}
}
