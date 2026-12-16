package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/shared"
)

func TestSystemdActiveStateMapping(t *testing.T) {
	cases := map[string]runnerState{
		"active":       runnerStateRunning,
		"reloading":    runnerStateRunning,
		"refreshing":   runnerStateRunning,
		"activating":   runnerStateStarting,
		"auto-restart": runnerStateStarting,
		"deactivating": runnerStateStarting,
		"inactive":     runnerStateStopped,
		"failed":       runnerStateStopped,
		"dead":         runnerStateStopped,
		"":             runnerStateUnknown,
		"bogus":        runnerStateUnknown,
	}
	for state, want := range cases {
		if got := systemdActiveStateState(state); got != want {
			t.Errorf("systemdActiveStateState(%q) = %v, want %v", state, got, want)
		}
	}
}

type blockingProbeRunner struct {
	mu       sync.Mutex
	restarts int
}

func (r *blockingProbeRunner) Restart(context.Context) error {
	r.mu.Lock()
	r.restarts++
	r.mu.Unlock()
	return nil
}

func (r *blockingProbeRunner) IsRunning(ctx context.Context) bool {
	<-ctx.Done()
	return false
}

func (r *blockingProbeRunner) Stop(context.Context) error { return nil }

func (r *blockingProbeRunner) restartCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restarts
}

func TestGuardianIgnoresProbeTimeoutAndUncertainty(t *testing.T) {
	runner := &blockingProbeRunner{}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.guardianProbeTimeout = 40 * time.Millisecond
	m.noteDesiredRunning()
	start := time.Now()
	m.guardianCheck(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("guardian probe timeout took %s, want bounded ~40ms", elapsed)
	}
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted xray on probe timeout: restarts=%d", got)
	}
	m.guardianMu.Lock()
	down, failures := m.guardianDown, m.guardianFailures
	m.guardianMu.Unlock()
	if down || failures != 0 {
		t.Fatalf("probe timeout mutated guardian state: down=%v failures=%d", down, failures)
	}
}

type stateProbeRunner struct {
	mu         sync.Mutex
	state      runnerState
	restarts   int
	probes     int
	instanceID string
}

func (r *stateProbeRunner) Restart(context.Context) error {
	r.mu.Lock()
	r.restarts++
	r.state = runnerStateRunning
	r.mu.Unlock()
	return nil
}

func (r *stateProbeRunner) IsRunning(context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state == runnerStateRunning
}

func (r *stateProbeRunner) Stop(context.Context) error {
	r.mu.Lock()
	r.state = runnerStateStopped
	r.mu.Unlock()
	return nil
}

func (r *stateProbeRunner) probeState(context.Context) runnerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probes++
	return r.state
}

func (r *stateProbeRunner) setState(state runnerState) {
	r.mu.Lock()
	r.state = state
	r.mu.Unlock()
}

func (r *stateProbeRunner) InstanceID(context.Context) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.instanceID
}

func (r *stateProbeRunner) setInstanceID(id string) {
	r.mu.Lock()
	r.instanceID = id
	r.mu.Unlock()
}

func (r *stateProbeRunner) restartCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restarts
}

func (r *stateProbeRunner) probeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.probes
}

func TestGuardianObservesSystemdAutoRestartWithoutCompeting(t *testing.T) {
	runner := &stateProbeRunner{state: runnerStateRunning}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.noteDesiredRunning()
	if _, err := m.hot.getConn(); err != nil {
		t.Fatal(err)
	}
	m.guardianCheck(context.Background())
	if m.hotConnIsNilForTest() {
		t.Fatal("hot connection was not seeded before starting observation")
	}
	runner.setState(runnerStateStarting)
	m.guardianCheck(context.Background())
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian competed with systemd auto-restart: restarts=%d", got)
	}
	m.guardianMu.Lock()
	down := m.guardianDown
	m.guardianMu.Unlock()
	if !down {
		t.Fatal("guardian did not observe systemd activating state as down")
	}
	if m.hotConnIsNilForTest() != true {
		t.Fatal("systemd auto-restart observation did not invalidate HotClient")
	}
	m.guardianCheck(context.Background())
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted while systemd still activating: restarts=%d", got)
	}

	// Once systemd settles into confirmed failed/stopped, guardian recovery
	// takes over with its backoff.
	runner.setState(runnerStateStopped)
	waitForCondition(t, 2*time.Second, "guardian recovery after systemd gives up", func() bool {
		m.guardianCheck(context.Background())
		return runner.restartCount() >= 1
	})
}

func TestGuardianStartingStateProbeRateBounded(t *testing.T) {
	runner := &stateProbeRunner{state: runnerStateStarting}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.guardianCheckInterval = 80 * time.Millisecond
	m.guardianBackoff = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond}
	m.noteDesiredRunning()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunGuardian(ctx)
	time.Sleep(600 * time.Millisecond)
	cancel()

	probes := runner.probeCount()
	if probes < 2 {
		t.Fatalf("guardian stopped probing starting state: probes=%d", probes)
	}
	if probes > 20 {
		t.Fatalf("guardian probed starting state %d times in 600ms; expected bounded by checkInterval=80ms", probes)
	}
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted while systemd was starting: restarts=%d", got)
	}
}

func TestGuardianRecoveryRefreshesStatusCache(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeCountingXrayBinary(t, dir)
	configPath := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(configPath, []byte(`{"inbounds":[],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &stateProbeRunner{state: runnerStateRunning, instanceID: "inst-A"}
	m := NewManager(bin, configPath, "127.0.0.1:10085", runner)
	m.noteDesiredRunning()
	if err := m.RefreshStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ver, running := m.Version(); ver != "26.10.1" || !running {
		t.Fatalf("initial cache = (%q, %v), want (26.10.1, true)", ver, running)
	}
	if got := m.StatsInstanceID(); got != "inst-A" {
		t.Fatalf("initial instanceID = %q, want inst-A", got)
	}

	// systemd enters activating/auto-restart: cache must clear running+instanceID.
	runner.setState(runnerStateStarting)
	m.guardianCheck(context.Background())
	if _, running := m.Version(); running {
		t.Fatal("starting observation left running=true in status cache")
	}
	if got := m.StatsInstanceID(); got != "" {
		t.Fatalf("starting observation left stale instanceID %q", got)
	}

	// systemd recovery to active must asynchronously refresh the cache instead of
	// waiting up to 30s for the periodic status refresh TTL.
	runner.setState(runnerStateRunning)
	runner.setInstanceID("inst-B")
	m.guardianCheck(context.Background())
	waitForCondition(t, 2*time.Second, "guardian recovery status refresh", func() bool {
		_, running := m.Version()
		return running && m.StatsInstanceID() == "inst-B"
	})
}

type inFlightGuardianRunner struct {
	mu        sync.Mutex
	running   bool
	restarts  int
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func (r *inFlightGuardianRunner) Restart(context.Context) error {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	r.mu.Lock()
	r.running = true
	r.restarts++
	r.mu.Unlock()
	return nil
}

func (r *inFlightGuardianRunner) IsRunning(context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *inFlightGuardianRunner) Stop(context.Context) error {
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
	return nil
}

func (r *inFlightGuardianRunner) restartCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restarts
}

func TestDisableGuardianWaitsForInFlightRestart(t *testing.T) {
	runner := &inFlightGuardianRunner{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.guardianBackoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	m.noteDesiredRunning()
	// First check observes stopped and schedules the backoff attempt.
	m.guardianCheck(context.Background())
	time.Sleep(5 * time.Millisecond)

	checkDone := make(chan struct{})
	go func() {
		defer close(checkDone)
		m.guardianCheck(context.Background())
	}()
	select {
	case <-runner.entered:
	case <-time.After(time.Second):
		t.Fatal("guardian restart did not start")
	}
	disableDone := make(chan struct{})
	go func() {
		m.DisableGuardian()
		close(disableDone)
	}()
	select {
	case <-disableDone:
		t.Fatal("DisableGuardian returned while restart was still in flight")
	case <-time.After(40 * time.Millisecond):
	}
	close(runner.release)
	select {
	case <-checkDone:
	case <-time.After(time.Second):
		t.Fatal("in-flight guardian check did not finish")
	}
	select {
	case <-disableDone:
	case <-time.After(time.Second):
		t.Fatal("DisableGuardian did not return after in-flight restart finished")
	}
	if got := runner.restartCount(); got != 1 {
		t.Fatalf("restarts during in-flight completion = %d, want 1", got)
	}

	// After DisableGuardian returns, no further restarts may occur even while
	// xray is stopped (uninstall cleanup scenario).
	runner.mu.Lock()
	runner.running = false
	runner.mu.Unlock()
	for i := 0; i < 5; i++ {
		m.guardianCheck(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	if got := runner.restartCount(); got != 1 {
		t.Fatalf("guardian restarted after DisableGuardian: restarts=%d", got)
	}
}

type panicStopRunner struct {
	running  bool
	restarts int
}

func (r *panicStopRunner) Restart(context.Context) error {
	r.restarts++
	r.running = true
	return nil
}

func (r *panicStopRunner) IsRunning(context.Context) bool { return r.running }

func (r *panicStopRunner) Stop(context.Context) error {
	panic("stop panic")
}

func TestRebuildXrayReleasesGuardianSuppressionOnPanic(t *testing.T) {
	runner := &panicStopRunner{running: true}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.noteDesiredRunning()
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected RebuildXray panic from Stop")
			}
		}()
		_, _ = m.RebuildXray(shared.RebuildXrayPayload{})
	}()
	m.guardianMu.Lock()
	suspended := m.guardianSuspended
	m.guardianMu.Unlock()
	if suspended != 0 {
		t.Fatalf("guardianSuspended = %d after RebuildXray panic, want 0", suspended)
	}
	// m.mu must also have been released by defers.
	m.mu.Lock()
	m.mu.Unlock()
}

func (m *Manager) hotConnIsNilForTest() bool {
	m.hot.mu.Lock()
	defer m.hot.mu.Unlock()
	return m.hot.conn == nil
}

func TestLoadConfigDetectsSameMtimeSizeTamper(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeCountingXrayBinary(t, dir)
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))
	initial := `{"log":{"loglevel":"warning"},"stats":{},"inbounds":[{"tag":"node_1","protocol":"vless","port":10001}],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.loadConfig(); err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(initial, "node_1", "node_9", 1)
	if len(tampered) != len(initial) {
		t.Fatalf("tamper fixture must keep same size: %d vs %d", len(tampered), len(initial))
	}
	if err := os.WriteFile(configPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(configPath, infoBefore.ModTime(), infoBefore.ModTime()); err != nil {
		t.Fatal(err)
	}
	infoAfter, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if infoAfter.Size() != infoBefore.Size() || !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("tamper fixture metadata mismatch: before=%+v after=%+v", infoBefore, infoAfter)
	}
	fc, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	inbounds := fc.inbounds()
	if len(inbounds) != 1 || inboundTag(inbounds[0]) != "node_9" {
		t.Fatalf("cache served stale config despite ctime/inode change: inbounds=%+v", inbounds)
	}
}

func TestCommitConfigNoOpRequiresValidationAndRefreshesPrev(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	countPath := filepath.Join(dir, "test-calls")
	allowPath := filepath.Join(dir, "allow")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  version) echo "Xray 26.10.1 (Xray, Penetrates Everything.)"; exit 0;;
  run) echo run >> %q; if [ -f %q ]; then exit 0; fi; exit 1;;
esac
`, countPath, allowPath)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))
	candidate := fullConfig{"log": json.RawMessage(`{"loglevel":"warning"}`)}
	raw, err := json.MarshalIndent(candidate, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// Seed an externally written (unvalidated) config identical to the candidate.
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.loadConfig(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.commitConfig(candidate); err == nil {
		t.Fatal("no-op commit skipped xray run -test for unvalidated external config")
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("validation invocations = %d, want 1", got)
	}
	if err := os.WriteFile(allowPath, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.commitConfig(candidate); err != nil {
		t.Fatalf("no-op commit after validation allowed: %v", err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("validation invocations after passing = %d, want 2", got)
	}
	// Now the hash is cached, so the next no-op commit skips the subprocess.
	if err := mgr.commitConfig(candidate); err != nil {
		t.Fatalf("cached no-op commit: %v", err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("cached no-op commit re-ran validation: %d", got)
	}
	// .prev must hold the current disk snapshot after a no-op commit.
	prev, err := os.ReadFile(configPath + ".prev")
	if err != nil {
		t.Fatalf("no-op commit did not refresh .prev: %v", err)
	}
	if string(prev) != string(raw) {
		t.Fatalf("no-op commit left stale .prev: %q != %q", prev, raw)
	}
}

type toggleRestartRunner struct {
	mu          sync.Mutex
	running     bool
	failRestart bool
	restarts    int
}

func (r *toggleRestartRunner) Restart(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restarts++
	if r.failRestart {
		return errors.New("restart boom")
	}
	r.running = true
	return nil
}

func (r *toggleRestartRunner) IsRunning(context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *toggleRestartRunner) Stop(context.Context) error {
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
	return nil
}

func (r *toggleRestartRunner) setFail(fail bool) {
	r.mu.Lock()
	r.failRestart = fail
	r.mu.Unlock()
}

func TestIdempotentCommitHotAndRestartFailureRollsBackToCurrentConfig(t *testing.T) {
	origList, origRun := listIPTablesRules, runIPTables
	listIPTablesRules = func(string, string) string { return "" }
	runIPTables = func(string, ...string) error { return nil }
	t.Cleanup(func() { listIPTablesRules, runIPTables = origList, origRun })

	dir := t.TempDir()
	bin, countPath := writeCountingXrayBinary(t, dir)
	runner := &toggleRestartRunner{running: true}
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:1", runner)
	nodeTemplate := func(port int) shared.VirtualConfig {
		return shared.VirtualConfig{
			Protocol: shared.ProtocolVLESS,
			Template: json.RawMessage(fmt.Sprintf(
				`{"tag":"{{TAG}}","listen":"0.0.0.0","port":%d,"protocol":"vless","settings":{"clients":"{{CLIENTS}}","decryption":"none"}}`,
				port)),
		}
	}
	if _, err := mgr.ApplyNode(1, nodeTemplate(10001), []string{"u1"}, nil, nil); err != nil {
		t.Fatalf("apply node1: %v", err)
	}
	if _, err := mgr.ApplyNode(2, nodeTemplate(10002), []string{"u2"}, nil, nil); err != nil {
		t.Fatalf("apply node2: %v", err)
	}
	validationsBefore := countInvocations(t, countPath)
	if validationsBefore != 2 {
		t.Fatalf("validation calls after two nodes = %d, want 2", validationsBefore)
	}
	// Re-apply node2: identical candidate must take the no-op commit path, yet
	// refresh .prev to the current two-node snapshot.
	if _, err := mgr.ApplyNode(2, nodeTemplate(10002), []string{"u2"}, nil, nil); err != nil {
		t.Fatalf("idempotent apply node2: %v", err)
	}
	if got := countInvocations(t, countPath); got != validationsBefore {
		t.Fatalf("idempotent commit spawned validation: %d vs %d", got, validationsBefore)
	}
	readTags := func(data []byte) map[string]bool {
		var fc fullConfig
		if err := json.Unmarshal(data, &fc); err != nil {
			t.Fatalf("parse config: %v", err)
		}
		tags := map[string]bool{}
		for _, inbound := range fc.inbounds() {
			tags[inboundTag(inbound)] = true
		}
		return tags
	}
	prev, err := os.ReadFile(configPath + ".prev")
	if err != nil {
		t.Fatalf("read .prev after idempotent commit: %v", err)
	}
	if tags := readTags(prev); !tags["node_1"] || !tags["node_2"] {
		t.Fatalf(".prev not refreshed to current two-node config: tags=%v", tags)
	}

	// Hot RPC fails (unreachable API) and restart also fails: restorePrev must
	// roll back to the current two-node snapshot, not an older one-node config.
	runner.setFail(true)
	if _, err := mgr.ApplyNode(2, nodeTemplate(10002), []string{"u2"}, nil, nil); err == nil {
		t.Fatal("expected hot+restart failure error")
	}
	cfgRaw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if tags := readTags(cfgRaw); !tags["node_1"] || !tags["node_2"] {
		t.Fatalf("rollback reverted unrelated node: tags=%v", tags)
	}
}
