package xray

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"runtime/debug"
	"sync"
	"time"
)

// defaultGuardianBackoff is the crash-restart exponential backoff sequence
// (1s → 2s → 5s → 15s → 30s). It resets after the process stays healthy for
// guardianStableAfter.
var defaultGuardianBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

const (
	defaultGuardianCheckInterval = 2 * time.Second
	defaultGuardianStableAfter   = 30 * time.Second
)

func guardianBackoffDelay(steps []time.Duration, failures int) time.Duration {
	if len(steps) == 0 {
		steps = defaultGuardianBackoff
	}
	if failures < 0 {
		failures = 0
	}
	if failures >= len(steps) {
		failures = len(steps) - 1
	}
	return steps[failures]
}

func xrayRecoverPanic(component string) {
	if r := recover(); r != nil {
		log.Printf("panic recovered in %s: %v\n%s", component, r, debug.Stack())
	}
}

// RunGuardian watches the managed xray process while xray is expected to be
// running (after config has been applied, and covering user-mode / systemd-not-
// started scenarios). On an unexpected exit it invalidates HotClient, backs off
// exponentially and restarts xray; active stop/restart/upgrade/uninstall paths
// suspend or disable the guardian so they are never mistaken for crashes.
func (m *Manager) RunGuardian(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	defer xrayRecoverPanic("xray guardian")
	m.guardianMu.Lock()
	if m.guardianStarted {
		m.guardianMu.Unlock()
		return
	}
	m.guardianStarted = true
	m.guardianMu.Unlock()

	if m.configHasServiceInbound() {
		m.guardianMu.Lock()
		if !m.guardianDisabled {
			m.guardianDesired = true
		}
		m.guardianMu.Unlock()
	}
	m.guardianCheckSafe(ctx)

	for {
		delay := m.guardianNextDelay()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
			m.guardianCheckSafe(ctx)
		}
	}
}

// guardianNextDelay returns how long to wait before the next check: normally
// the configured check interval, shortened to hit a scheduled backoff retry on
// time.
func (m *Manager) guardianNextDelay() time.Duration {
	interval := m.guardianCheckInterval
	if interval <= 0 {
		interval = defaultGuardianCheckInterval
	}
	m.guardianMu.Lock()
	next := m.guardianNextAttempt
	down := m.guardianDown
	m.guardianMu.Unlock()
	if down && !next.IsZero() {
		if wait := time.Until(next); wait < interval {
			if wait < 10*time.Millisecond {
				wait = 10 * time.Millisecond
			}
			return wait
		}
	}
	return interval
}

func (m *Manager) guardianCheckSafe(ctx context.Context) {
	defer xrayRecoverPanic("xray guardian")
	if ctx.Err() != nil {
		return
	}
	m.guardianCheck(ctx)
}

// configHasServiceInbound reports whether the on-disk config contains at least
// one non-infrastructure inbound, meaning xray should be serving traffic after
// an Agent restart (user-mode startup recovery).
func (m *Manager) configHasServiceInbound() bool {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	b, err := os.ReadFile(m.configPath)
	if err != nil {
		return false
	}
	var fc fullConfig
	if err := json.Unmarshal(b, &fc); err != nil {
		return false
	}
	for _, raw := range fc.inbounds() {
		tag := inboundTag(raw)
		if tag != "" && tag != "api" {
			return true
		}
	}
	return false
}

func (m *Manager) guardianCheck(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.guardianMu.Lock()
	disabled, desired, suspended := m.guardianDisabled, m.guardianDesired, m.guardianSuspended
	m.guardianMu.Unlock()
	if disabled || !desired || suspended > 0 || m.runner == nil {
		return
	}

	checkCtx, cancel := context.WithTimeout(ctx, runnerShortTimeout+5*time.Second)
	running := m.runner.IsRunning(checkCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	now := time.Now()

	if running {
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		stableAfter := m.guardianStableAfter
		if stableAfter <= 0 {
			stableAfter = defaultGuardianStableAfter
		}
		if m.guardianDown {
			m.guardianDown = false
			m.guardianSkipLogged = false
			m.guardianRunningSince = now
			log.Printf("xray: guardian event=recovered failures=%d", m.guardianFailures)
		} else if m.guardianRunningSince.IsZero() {
			m.guardianRunningSince = now
		}
		if m.guardianFailures > 0 && !m.guardianRunningSince.IsZero() &&
			now.Sub(m.guardianRunningSince) >= stableAfter {
			failures := m.guardianFailures
			m.guardianFailures = 0
			m.guardianNextAttempt = time.Time{}
			m.guardianRunningSince = time.Time{}
			log.Printf("xray: guardian event=backoff_reset failures=%d stable_for=%s",
				failures, stableAfter.Round(time.Millisecond))
		}
		return
	}

	if !m.guardianConfigUsable() {
		m.guardianMu.Lock()
		if !m.guardianSkipLogged {
			m.guardianSkipLogged = true
			log.Printf("xray: guardian event=skip reason=config_unavailable")
		}
		m.guardianMu.Unlock()
		return
	}

	m.guardianMu.Lock()
	if m.guardianDisabled || !m.guardianDesired || m.guardianSuspended > 0 {
		m.guardianMu.Unlock()
		return
	}
	m.guardianSkipLogged = false
	backoff := m.guardianBackoff
	if len(backoff) == 0 {
		backoff = defaultGuardianBackoff
	}
	if !m.guardianDown {
		m.guardianDown = true
		m.guardianRunningSince = time.Time{}
		delay := guardianBackoffDelay(backoff, m.guardianFailures)
		m.guardianNextAttempt = now.Add(delay)
		failures := m.guardianFailures
		m.guardianMu.Unlock()
		if m.hot != nil {
			m.hot.Reset()
		}
		m.markStatusNotRunning()
		log.Printf("xray: guardian event=process_exited failures=%d next_restart_in=%s",
			failures, delay.Round(time.Millisecond))
		return
	}
	if now.Before(m.guardianNextAttempt) {
		m.guardianMu.Unlock()
		return
	}
	m.guardianFailures++
	attempt := m.guardianFailures
	m.guardianMu.Unlock()

	if m.hot != nil {
		m.hot.Reset()
	}
	log.Printf("xray: guardian event=restart_attempt attempt=%d", attempt)
	err := m.restartRunnerAndRefresh(ctx)
	if err != nil {
		m.guardianMu.Lock()
		delay := guardianBackoffDelay(backoff, m.guardianFailures)
		m.guardianNextAttempt = time.Now().Add(delay)
		disabledNow := m.guardianDisabled
		m.guardianMu.Unlock()
		if !disabledNow {
			log.Printf("xray: guardian event=restart_failed attempt=%d err=%q retry_in=%s",
				attempt, err.Error(), delay.Round(time.Millisecond))
		}
		return
	}
	m.guardianMu.Lock()
	if !m.guardianDisabled && m.guardianDesired {
		m.guardianDown = false
		m.guardianRunningSince = time.Now()
		m.guardianNextAttempt = time.Time{}
	}
	m.guardianMu.Unlock()
	log.Printf("xray: guardian event=restart_succeeded attempt=%d", attempt)
}

// DisableGuardian permanently suppresses crash recovery (uninstall/purge/close).
func (m *Manager) DisableGuardian() {
	m.guardianMu.Lock()
	m.guardianDisabled = true
	m.guardianDesired = false
	m.guardianMu.Unlock()
}

func (m *Manager) clearGuardianDesired() {
	m.guardianMu.Lock()
	if !m.guardianDisabled {
		m.guardianDesired = false
	}
	m.guardianMu.Unlock()
}

func (m *Manager) noteDesiredRunning() {
	m.guardianMu.Lock()
	if !m.guardianDisabled {
		m.guardianDesired = true
	}
	m.guardianMu.Unlock()
}

// suspendGuardian marks an intentional runner stop/restart/upgrade window; the
// returned function releases the suspension.
func (m *Manager) suspendGuardian() func() {
	m.guardianMu.Lock()
	m.guardianSuspended++
	m.guardianMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.guardianMu.Lock()
			if m.guardianSuspended > 0 {
				m.guardianSuspended--
			}
			m.guardianMu.Unlock()
		})
	}
}

func (m *Manager) markStatusNotRunning() {
	m.statusMu.Lock()
	if m.status.initialized {
		m.status.running = false
	}
	m.statusMu.Unlock()
}
