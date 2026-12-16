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

// probeRunnerState returns the confirmed runner state. A probe timeout or
// runner error yields runnerStateUnknown so the guardian never mistakes a
// temporarily unresponsive health check for a crashed xray.
func (m *Manager) probeRunnerState(ctx context.Context) runnerState {
	if m.runner == nil || ctx.Err() != nil {
		return runnerStateUnknown
	}
	timeout := m.guardianProbeTimeout
	if timeout <= 0 {
		timeout = runnerShortTimeout
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if prober, ok := m.runner.(runnerStateProber); ok {
		state := prober.probeState(checkCtx)
		if checkCtx.Err() != nil || ctx.Err() != nil {
			return runnerStateUnknown
		}
		return state
	}
	running := m.runner.IsRunning(checkCtx)
	if checkCtx.Err() != nil || ctx.Err() != nil {
		return runnerStateUnknown
	}
	if running {
		return runnerStateRunning
	}
	return runnerStateStopped
}

// RunGuardian watches the managed xray process while xray is expected to be
// running (after config has been applied, covering user-mode and systemd-not-
// started scenarios). On a confirmed unexpected exit it invalidates HotClient,
// backs off exponentially and restarts xray; systemd-managed activating/
// auto-restart states are observed without racing systemd's own Restart=, and
// active stop/restart/upgrade/uninstall paths suspend or disable the guardian.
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

func (m *Manager) guardianCheckIntervalOrDefault() time.Duration {
	interval := m.guardianCheckInterval
	if interval <= 0 {
		interval = defaultGuardianCheckInterval
	}
	return interval
}

// guardianNextDelay returns how long to wait before the next check: normally
// the configured check interval, shortened to hit a scheduled backoff retry on
// time. A stale past-due retry falls back to the full check interval so repeated
// probe uncertainty can never turn into a tight polling loop.
func (m *Manager) guardianNextDelay() time.Duration {
	interval := m.guardianCheckIntervalOrDefault()
	m.guardianMu.Lock()
	next := m.guardianNextAttempt
	down := m.guardianDown
	m.guardianMu.Unlock()
	if down && !next.IsZero() {
		wait := time.Until(next)
		if wait <= 0 {
			return interval
		}
		if wait < interval {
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

	if ctx.Err() != nil {
		return
	}
	m.guardianMu.Lock()
	disabled, desired, suspended := m.guardianDisabled, m.guardianDesired, m.guardianSuspended
	m.guardianMu.Unlock()
	if disabled || !desired || suspended > 0 || m.runner == nil {
		return
	}

	state := m.probeRunnerState(ctx)
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	switch state {
	case runnerStateUnknown:
		// Probe timed out or failed: leave guardian state untouched and retry
		// on the next tick instead of restarting a potentially healthy xray.
		return
	case runnerStateRunning:
		m.guardianObserveRunning(now)
		return
	case runnerStateStarting:
		m.guardianObserveStarting(now)
		return
	case runnerStateStopped:
		// Confirmed stopped: continue with backoff recovery below.
	default:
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
	// Final re-check immediately before launching the restart. DisableGuardian
	// also serializes on m.mu, so an uninstall/purge cannot complete while this
	// restart is in flight.
	if ctx.Err() != nil || m.guardianDisabled || !m.guardianDesired || m.guardianSuspended > 0 {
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

func (m *Manager) guardianObserveRunning(now time.Time) {
	m.guardianMu.Lock()
	stableAfter := m.guardianStableAfter
	if stableAfter <= 0 {
		stableAfter = defaultGuardianStableAfter
	}
	recovered := false
	var failures int
	var stableReset bool
	var resetFailures int
	if m.guardianDown {
		m.guardianDown = false
		m.guardianSkipLogged = false
		m.guardianRunningSince = now
		m.guardianNextAttempt = time.Time{}
		recovered = true
		failures = m.guardianFailures
	} else if m.guardianRunningSince.IsZero() {
		m.guardianRunningSince = now
	}
	if m.guardianFailures > 0 && !m.guardianRunningSince.IsZero() &&
		now.Sub(m.guardianRunningSince) >= stableAfter {
		stableReset = true
		resetFailures = m.guardianFailures
		m.guardianFailures = 0
		m.guardianNextAttempt = time.Time{}
		m.guardianRunningSince = time.Time{}
	}
	m.guardianMu.Unlock()
	if recovered {
		log.Printf("xray: guardian event=recovered failures=%d", failures)
		// The process recovered (possibly via systemd auto-restart): refresh the
		// cached version/running/instanceID asynchronously so telemetry and
		// session.open stop reporting stale down state for up to 30s.
		m.triggerAsyncStatusRefresh()
	}
	if stableReset {
		log.Printf("xray: guardian event=backoff_reset failures=%d stable_for=%s",
			resetFailures, stableAfter.Round(time.Millisecond))
	}
}

// guardianObserveStarting handles systemd activating/auto-restart states: it
// invalidates HotClient and updates status but leaves the restart to systemd so
// the guardian never races Restart=on-failure. Every observation refreshes the
// next check deadline to now+checkInterval so staying activating cannot fall
// into a past-due 10ms polling loop. If systemd later settles into a confirmed
// failed/inactive state the normal stopped-state recovery applies.
func (m *Manager) guardianObserveStarting(now time.Time) {
	interval := m.guardianCheckIntervalOrDefault()
	m.guardianMu.Lock()
	if m.guardianDisabled || !m.guardianDesired || m.guardianSuspended > 0 {
		m.guardianMu.Unlock()
		return
	}
	first := !m.guardianDown
	m.guardianNextAttempt = now.Add(interval)
	var failures int
	if first {
		m.guardianDown = true
		m.guardianRunningSince = time.Time{}
		m.guardianSkipLogged = false
		failures = m.guardianFailures
	}
	m.guardianMu.Unlock()
	if !first {
		return
	}
	if m.hot != nil {
		m.hot.Reset()
	}
	m.markStatusNotRunning()
	log.Printf("xray: guardian event=process_restarting owner=systemd failures=%d next_check_in=%s",
		failures, interval.Round(time.Millisecond))
}

// DisableGuardian permanently suppresses crash recovery (uninstall/purge/close).
// It serializes with any in-flight guardian check/restart via m.mu so an
// uninstall cleanup can never race a late guardian restart.
func (m *Manager) DisableGuardian() {
	m.mu.Lock()
	m.disableGuardianLocked()
	m.mu.Unlock()
}

// disableGuardianLocked is DisableGuardian for callers already holding m.mu.
func (m *Manager) disableGuardianLocked() {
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
		m.status.instanceID = ""
	}
	m.statusMu.Unlock()
}
