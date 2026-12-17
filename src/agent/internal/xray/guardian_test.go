package xray

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
)

type guardianRunner struct {
	mu           sync.Mutex
	running      bool
	restarts     int
	stops        int
	failRestarts int
	restartErr   error
	started      chan struct{}
	release      chan struct{}
}

func (r *guardianRunner) Restart(context.Context) error {
	if r.started != nil {
		select {
		case r.started <- struct{}{}:
		default:
		}
		<-r.release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restarts++
	if r.failRestarts > 0 {
		r.failRestarts--
		return fmt.Errorf("restart failed")
	}
	if r.restartErr != nil {
		return r.restartErr
	}
	r.running = true
	return nil
}

func (r *guardianRunner) IsRunning(context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *guardianRunner) Stop(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops++
	r.running = false
	return nil
}

func (r *guardianRunner) setRunning(running bool) {
	r.mu.Lock()
	r.running = running
	r.mu.Unlock()
}

func (r *guardianRunner) restartCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restarts
}

func (r *guardianRunner) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

func newGuardianTestManager(t *testing.T, runner Runner, configInbounds string) *Manager {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "xray.json")
	cfg := `{"log":{"loglevel":"warning"},"api":{"tag":"api","listen":"127.0.0.1:10085","services":["HandlerService","StatsService"]},"stats":{},"policy":{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true,"statsUserOnline":true}},"system":{"statsInboundUplink":true,"statsInboundDownlink":true}},"inbounds":[` + configInbounds + `],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(bin, configPath, "127.0.0.1:10085", runner)
	m.guardianCheckInterval = 5 * time.Millisecond
	m.guardianBackoff = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	m.guardianStableAfter = 120 * time.Millisecond
	return m
}

func waitForCondition(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestGuardianBackoffSequence(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, expected := range want {
		if got := guardianBackoffDelay(nil, i); got != expected {
			t.Fatalf("guardianBackoffDelay(%d) = %s, want %s", i, got, expected)
		}
	}
	if got := guardianBackoffDelay(nil, -1); got != time.Second {
		t.Fatalf("guardianBackoffDelay(-1) = %s, want 1s", got)
	}
}

func TestGuardianAutoRestartsCrashedXrayAndInvalidatesHotClient(t *testing.T) {
	runner := &guardianRunner{running: true}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	origGRPC := newGRPCClient
	defer func() { newGRPCClient = origGRPC }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return origGRPC(target, opts...)
	}
	// Seed a live HotClient connection; crash detection must invalidate it.
	if _, err := m.hot.getConn(); err != nil {
		t.Fatal(err)
	}
	if m.hot.conn == nil {
		t.Fatal("hot connection not seeded")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunGuardian(ctx)
	waitForCondition(t, time.Second, "guardian initial desired/healthy observation", func() bool {
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return m.guardianDesired && !m.guardianRunningSince.IsZero()
	})

	runner.setRunning(false)
	waitForCondition(t, 2*time.Second, "guardian auto restart", func() bool {
		if runner.restartCount() < 1 || !runner.IsRunning(context.Background()) {
			return false
		}
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return !m.guardianDown && m.guardianFailures == 1
	})
	if got := runner.restartCount(); got != 1 {
		t.Fatalf("restarts after single crash = %d, want exactly 1", got)
	}
	if m.hot.conn != nil {
		t.Fatal("crashed xray did not invalidate HotClient connection")
	}
	waitForCondition(t, time.Second, "guardian backoff reset after stable run", func() bool {
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return m.guardianFailures == 0
	})
	// A later crash after the stable period starts again from the first backoff step.
	runner.setRunning(false)
	waitForCondition(t, 2*time.Second, "guardian second restart", func() bool {
		return runner.restartCount() >= 2 && runner.IsRunning(context.Background())
	})
	if created.Load() < 1 {
		t.Fatal("expected hot gRPC client creation to be observable")
	}
}

func TestGuardianSuppressedDuringExplicitStopAndUninstall(t *testing.T) {
	runner := &guardianRunner{running: true}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunGuardian(ctx)
	waitForCondition(t, time.Second, "guardian initial healthy observation", func() bool {
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return m.guardianDesired && !m.guardianRunningSince.IsZero()
	})

	// Explicit Stop (PurgeXray) disables the guardian: no false restart.
	m.PurgeXray()
	if runner.stopCount() != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.stopCount())
	}
	time.Sleep(120 * time.Millisecond)
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted xray after explicit purge stop: restarts=%d", got)
	}

	// Uninstall-style disable also suppresses recovery even while desired.
	runner2 := &guardianRunner{running: true}
	m2 := newGuardianTestManager(t, runner2, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m2.noteDesiredRunning()
	m2.DisableGuardian()
	runner2.setRunning(false)
	for i := 0; i < 8; i++ {
		m2.guardianCheck(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	if got := runner2.restartCount(); got != 0 {
		t.Fatalf("disabled guardian restarted xray: restarts=%d", got)
	}
}

func TestGuardianSuppressedDuringMaintenanceWindow(t *testing.T) {
	runner := &guardianRunner{running: true}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	m.guardianStableAfter = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunGuardian(ctx)
	waitForCondition(t, time.Second, "guardian healthy observation", func() bool {
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return m.guardianDesired && !m.guardianRunningSince.IsZero()
	})

	// Simulate an active Stop/Restart/Upgrade window: runner is briefly down.
	resume := m.suspendGuardian()
	runner.setRunning(false)
	time.Sleep(60 * time.Millisecond)
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted during suspended maintenance window: restarts=%d", got)
	}
	m.guardianMu.Lock()
	down := m.guardianDown
	m.guardianMu.Unlock()
	if down {
		t.Fatal("suspended window marked xray as crashed")
	}

	// Failed restart attempts follow exponential backoff without tight looping.
	runner.mu.Lock()
	runner.failRestarts = 2
	runner.mu.Unlock()
	resume()
	waitForCondition(t, 2*time.Second, "guardian restart attempts after resume", func() bool {
		return runner.restartCount() >= 3 && runner.IsRunning(context.Background())
	})
	m.guardianMu.Lock()
	failures := m.guardianFailures
	m.guardianMu.Unlock()
	if failures < 3 {
		t.Fatalf("guardian failures = %d, want >= 3", failures)
	}
}

func newExecGuardianFixture(t *testing.T) (*Manager, *ExecRunner, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	startsFile := filepath.Join(dir, "starts")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "version" ]; then
  echo "Xray 26.10.1 (Xray, Penetrates Everything.)"
  exit 0
fi
echo start >> %q
while :; do sleep 1; done
`, startsFile)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "xray [test]+.json")
	cfg := `{"api":{"tag":"api","listen":"127.0.0.1:10085","services":["HandlerService","StatsService"]},"inbounds":[{"tag":"node_1","protocol":"vless","port":10001}],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewRunner("exec", bin, configPath).(*ExecRunner)
	runner.startupObservation = 10 * time.Millisecond
	t.Cleanup(func() { _ = runner.Stop(context.Background()) })
	m := NewManager(bin, configPath, "127.0.0.1:10085", runner)
	m.guardianCheckInterval = 10 * time.Millisecond
	m.guardianBackoff = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 100 * time.Millisecond}
	m.guardianStableAfter = 200 * time.Millisecond
	return m, runner, startsFile
}

func TestGuardianRestartsRealExecRunnerAfterChildCrash(t *testing.T) {
	m, runner, startsFile := newExecGuardianFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunGuardian(ctx)
	currentPID := func() int {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		if runner.cmd != nil && runner.cmd.Process != nil {
			return runner.cmd.Process.Pid
		}
		return 0
	}
	waitForCondition(t, 3*time.Second, "initial xray child start", func() bool {
		raw, _ := os.ReadFile(startsFile)
		if strings.Count(string(raw), "start") < 1 || !runner.IsRunning(context.Background()) {
			return false
		}
		// Wait until the guardian's initial restart cycle (exec + RefreshStatus)
		// has fully finished so the crash is injected at a deterministic point.
		m.guardianMu.Lock()
		defer m.guardianMu.Unlock()
		return m.guardianDesired && m.guardianFailures == 1 && !m.guardianDown
	})
	pid := currentPID()
	if pid <= 0 {
		t.Fatal("xray child pid unavailable")
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find xray child: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill xray child: %v", err)
	}
	waitForCondition(t, 5*time.Second, "xray child auto restart", func() bool {
		raw, _ := os.ReadFile(startsFile)
		newPID := currentPID()
		return strings.Count(string(raw), "start") >= 2 && newPID > 0 && newPID != pid &&
			runner.IsRunning(context.Background())
	})
	// Active stop must not be restarted by the guardian.
	cancel()
	_ = runner.Stop(context.Background())
	countBefore, _ := os.ReadFile(startsFile)
	time.Sleep(120 * time.Millisecond)
	countAfter, _ := os.ReadFile(startsFile)
	if strings.Count(string(countAfter), "start") != strings.Count(string(countBefore), "start") {
		t.Fatalf("guardian restarted xray after explicit Stop: before=%q after=%q", countBefore, countAfter)
	}
}

func TestGuardianKeepsPreviousAgentXrayUntilItExits(t *testing.T) {
	ctx := context.Background()
	m, runner, _ := newExecGuardianFixture(t)
	previous := NewRunner("exec", m.bin, m.configPath).(*ExecRunner)
	previous.startupObservation = 10 * time.Millisecond
	t.Cleanup(func() { _ = previous.Stop(ctx) })
	if err := previous.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	id := previous.InstanceID(ctx)
	if id == "" {
		t.Fatal("previous xray has no instance ID")
	}

	// 模拟 bounce_agent 后的首次检查。零退避让误判在第二次检查时立即触发重启。
	m.guardianBackoff = []time.Duration{0}
	m.noteDesiredRunning()
	m.guardianCheck(ctx)
	m.guardianCheck(ctx)
	if m.guardianDown || m.guardianFailures != 0 || m.guardianRunningSince.IsZero() {
		t.Fatalf("healthy xray marked down or restarted: down=%v failures=%d", m.guardianDown, m.guardianFailures)
	}
	if !runner.IsRunning(ctx) || runner.InstanceID(ctx) != id {
		t.Fatal("new runner did not report the same live xray instance")
	}

	// 上一代进程真正退出后，仍应由当前 Agent 拉起新实例。
	if err := previous.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	m.guardianCheck(ctx)
	if !m.guardianDown {
		t.Fatal("guardian missed previous xray exit")
	}
	m.guardianCheck(ctx)
	if got := runner.InstanceID(ctx); m.guardianDown || got == "" || got == id {
		t.Fatalf("guardian did not replace exited xray: old=%q new=%q", id, got)
	}
}

func TestExecRunnerMissingPgrepIsUnknown(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	runner := NewRunner("exec", "xray", "xray.json").(*ExecRunner)
	if state := runner.probeState(context.Background()); state != runnerStateUnknown {
		t.Fatalf("probe without pgrep = %v, want unknown", state)
	}
}

func TestGuardianSkipsRestartWhenConfigUnavailable(t *testing.T) {
	runner := &guardianRunner{}
	m := newGuardianTestManager(t, runner, `{"tag":"node_1","protocol":"vless","port":10001}`)
	if err := os.Remove(m.configPath); err != nil {
		t.Fatal(err)
	}
	m.noteDesiredRunning()
	for i := 0; i < 4; i++ {
		m.guardianCheck(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	if got := runner.restartCount(); got != 0 {
		t.Fatalf("guardian restarted xray without a usable config: restarts=%d", got)
	}
	m.guardianMu.Lock()
	skipLogged := m.guardianSkipLogged
	m.guardianMu.Unlock()
	if !skipLogged {
		t.Fatal("guardian did not log config-unavailable skip")
	}
}
