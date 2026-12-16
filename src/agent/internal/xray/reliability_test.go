package xray

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	statscommand "github.com/xtls/xray-core/app/stats/command"
)

type countingRunner struct {
	running        atomic.Bool
	stopCalled     atomic.Int32
	restarts       atomic.Int32
	isRunningCalls atomic.Int32
	instanceCalls  atomic.Int32
	instanceID     string
}

func newCountingRunner(running bool, instanceID string) *countingRunner {
	r := &countingRunner{instanceID: instanceID}
	r.running.Store(running)
	return r
}

func (r *countingRunner) Restart(context.Context) error {
	r.restarts.Add(1)
	return nil
}

func (r *countingRunner) IsRunning(context.Context) bool {
	r.isRunningCalls.Add(1)
	return r.running.Load()
}

func (r *countingRunner) Stop(context.Context) error {
	r.stopCalled.Add(1)
	return nil
}

func (r *countingRunner) InstanceID(context.Context) string {
	r.instanceCalls.Add(1)
	return r.instanceID
}

func writeExecutableScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func countFileLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

func TestVersionAndStatsInstanceIDUseCacheInsteadOfForking(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	countPath := filepath.Join(dir, "invocations")
	writeExecutableScript(t, bin, fmt.Sprintf(`echo call >> %q
case "$1" in
  version) echo "Xray 26.10.1 (Xray, Penetrates Everything.)";;
esac`, countPath))
	runner := newCountingRunner(true, "instance-1")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:19085", runner)

	ver, running := mgr.Version()
	if ver != "26.10.1" || !running {
		t.Fatalf("Version() = (%q, %v), want (26.10.1, true)", ver, running)
	}
	if got := countFileLines(t, countPath); got != 1 {
		t.Fatalf("version exec count = %d, want 1", got)
	}
	if got := runner.isRunningCalls.Load(); got != 1 {
		t.Fatalf("IsRunning calls = %d, want 1", got)
	}
	if got := runner.instanceCalls.Load(); got != 1 {
		t.Fatalf("InstanceID calls = %d, want 1", got)
	}
	for i := 0; i < 100; i++ {
		if ver, running := mgr.Version(); ver != "26.10.1" || !running {
			t.Fatalf("cached Version = (%q, %v)", ver, running)
		}
		if got := mgr.StatsInstanceID(); got != "instance-1" {
			t.Fatalf("cached StatsInstanceID = %q", got)
		}
	}
	if got := countFileLines(t, countPath); got != 1 {
		t.Fatalf("repeated Version calls forked %d times, want cached 1", got)
	}
	if runner.isRunningCalls.Load() != 1 || runner.instanceCalls.Load() != 1 {
		t.Fatalf("runner calls changed: isRunning=%d instance=%d", runner.isRunningCalls.Load(), runner.instanceCalls.Load())
	}

	// 缓存过期：Version 立即返回旧缓存，并在后台刷新（不阻塞调用方）。
	mgr.statusMu.Lock()
	mgr.status.refreshedAt = time.Now().Add(-2*statusRefreshTTL - time.Second)
	mgr.statusMu.Unlock()
	_, _ = mgr.Version()
	deadline := time.Now().Add(2 * time.Second)
	for countFileLines(t, countPath) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("stale cache did not trigger async status refresh")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRefreshStatusExecHasExplicitTimeout(t *testing.T) {
	orig := xrayStatusExecTimeout
	xrayStatusExecTimeout = 80 * time.Millisecond
	defer func() { xrayStatusExecTimeout = orig }()

	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	writeExecutableScript(t, bin, `while :; do :; done`)
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:19085", newCountingRunner(true, "inst"))
	start := time.Now()
	if err := mgr.RefreshStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("RefreshStatus with hanging binary took %s, want bounded timeout", elapsed)
	}
}

func TestEnsureTelemetryFeaturesAsyncDoesNotWaitForConfigLock(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	writeExecutableScript(t, bin, `exit 0`)
	configPath := filepath.Join(dir, "xray.json")
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, configPath, "127.0.0.1:19085", runner)

	// 模拟升级/其它配置操作长时间持有 m.mu。
	mgr.mu.Lock()
	start := time.Now()
	mgr.EnsureTelemetryFeaturesAsync()
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		mgr.mu.Unlock()
		t.Fatalf("EnsureTelemetryFeaturesAsync blocked for %s while m.mu held", elapsed)
	}
	if mgr.TelemetryFeaturesSatisfied() {
		mgr.mu.Unlock()
		t.Fatal("minimal config should not be reported as telemetry-ready")
	}
	mgr.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for !mgr.TelemetryFeaturesSatisfied() {
		if time.Now().After(deadline) {
			t.Fatal("async EnsureTelemetryFeatures did not migrate config")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("restarts = %d, want 1", got)
	}
}

func TestUpgradeXrayDownloadsOutsideConfigLock(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	writeExecutableScript(t, bin, `case "$1" in version) echo "Xray 25.0.0 (Xray)";; esac`)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:19085", runner)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		http.Error(w, "forced download failure", http.StatusInternalServerError)
	}))
	defer server.Close()
	mgr.SetReleaseBase(server.URL)

	upgradeDone := make(chan error, 1)
	go func() { upgradeDone <- mgr.UpgradeXray("v26.10.1") }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade did not start download")
	}

	// 下载被阻塞期间，配置操作仍能获取 m.mu 并完成（旧实现持锁下载会死锁）。
	configDone := make(chan struct{}, 1)
	go func() {
		_, _ = mgr.ConfigDrift()
		configDone <- struct{}{}
	}()
	select {
	case <-configDone:
	case <-time.After(300 * time.Millisecond):
		unblock()
		t.Fatal("UpgradeXray held m.mu during download (ConfigDrift blocked)")
	}
	unblock()
	select {
	case err := <-upgradeDone:
		if err == nil {
			t.Fatal("expected download failure")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upgrade did not finish after download failure")
	}
}

func testUpgradeAssetName() string {
	switch runtime.GOARCH {
	case "amd64":
		return "Xray-linux-64.zip"
	case "arm64":
		return "Xray-linux-arm64-v8a.zip"
	default:
		return ""
	}
}

func buildUpgradeZip(t *testing.T, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("xray")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpgradeXrayReplacesBinaryAndRefreshesCache(t *testing.T) {
	asset := testUpgradeAssetName()
	if asset == "" {
		t.Skip("unsupported arch")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	writeExecutableScript(t, bin, `case "$1" in version) echo "Xray 25.0.0 (Xray)";; esac`)
	runner := newCountingRunner(true, "inst-1")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:19085", runner)

	newScript := "#!/bin/sh\ncase \"$1\" in version) echo \"Xray 26.10.1 (Xray, Penetrates Everything.)\";; esac\n"
	archive := buildUpgradeZip(t, newScript)
	sum := sha256.Sum256(archive)
	hexSum := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v26.10.1/" + asset:
			_, _ = w.Write(archive)
		case "/v26.10.1/" + asset + ".dgst":
			_, _ = w.Write([]byte("SHA2-256=" + hexSum + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	mgr.SetReleaseBase(server.URL)

	origGRPC := newGRPCClient
	defer func() { newGRPCClient = origGRPC }()
	var hotConnections atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		hotConnections.Add(1)
		return origGRPC(target, opts...)
	}
	if _, err := mgr.hot.getConn(); err != nil {
		t.Fatal(err)
	}

	if err := mgr.UpgradeXray("v26.10.1"); err != nil {
		t.Fatalf("UpgradeXray: %v", err)
	}
	if mgr.hot.conn != nil {
		t.Fatal("UpgradeXray did not invalidate stale HotClient connection")
	}
	if _, err := mgr.hot.getConn(); err != nil {
		t.Fatal(err)
	}
	if got := hotConnections.Load(); got != 2 {
		t.Fatalf("HotClient connections after upgrade = %d, want 2 (pre-upgrade + rebuilt)", got)
	}
	_ = mgr.hot.Close()
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("restarts = %d, want 1", got)
	}
	ver, running := mgr.Version()
	if ver != "26.10.1" || !running {
		t.Fatalf("Version after upgrade = (%q, %v), want (26.10.1, true)", ver, running)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "26.10.1") {
		t.Fatalf("binary not replaced: %s", data)
	}
	if _, err := os.Stat(bin + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("backup should be removed after successful upgrade: %v", err)
	}
}

func TestHotClientReusesSingletonConnectionAndResets(t *testing.T) {
	orig := newGRPCClient
	defer func() { newGRPCClient = orig }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return orig(target, opts...)
	}
	client := NewHotClient("127.0.0.1:1")
	first, err := client.getConn()
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.getConn()
	if err != nil {
		t.Fatal(err)
	}
	if first != second || created.Load() != 1 {
		t.Fatalf("getConn did not reuse connection: first=%p second=%p created=%d", first, second, created.Load())
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := client.getConn()
			if err != nil || conn != first {
				t.Errorf("concurrent getConn = (%p, %v), want reused %p", conn, err, first)
			}
		}()
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Fatalf("concurrent lazy init created %d connections, want 1", created.Load())
	}

	client.resetConn(first)
	third, err := client.getConn()
	if err != nil {
		t.Fatal(err)
	}
	if third == first || created.Load() != 2 {
		t.Fatalf("reset did not recreate connection: created=%d", created.Load())
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	fourth, err := client.getConn()
	if err != nil {
		t.Fatal(err)
	}
	if fourth == third || created.Load() != 3 {
		t.Fatalf("Close did not clear connection: created=%d", created.Load())
	}
	_ = client.Close()
}

func TestShouldResetHotConn(t *testing.T) {
	if !shouldResetHotConn(status.Error(codes.Unavailable, "restarting")) {
		t.Fatal("Unavailable should rebuild connection")
	}
	if shouldResetHotConn(status.Error(codes.Unimplemented, "old xray")) {
		t.Fatal("Unimplemented must keep connection")
	}
	if shouldResetHotConn(status.Error(codes.InvalidArgument, "bad request")) {
		t.Fatal("InvalidArgument must keep connection")
	}
	if shouldResetHotConn(nil) {
		t.Fatal("nil error must not reset connection")
	}
}

type statsTestServer struct {
	statscommand.UnimplementedStatsServiceServer
	attempts  atomic.Int32
	failFirst bool
	value     int64
}

func (s *statsTestServer) QueryStats(context.Context, *statscommand.QueryStatsRequest) (*statscommand.QueryStatsResponse, error) {
	n := s.attempts.Add(1)
	if s.failFirst && n == 1 {
		return nil, status.Error(codes.Unavailable, "xray restarting")
	}
	return &statscommand.QueryStatsResponse{Stat: []*statscommand.Stat{{
		Name: "inbound>>>node_1>>>traffic>>>uplink", Value: s.value,
	}}}, nil
}

func startStatsTestServer(t *testing.T, handler *statsTestServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	statscommand.RegisterStatsServiceServer(server, handler)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(func() {
		server.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestHotClientRetriesOnceWithFreshConnectionOnTransientFailure(t *testing.T) {
	orig := newGRPCClient
	defer func() { newGRPCClient = orig }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return orig(target, opts...)
	}
	handler := &statsTestServer{failFirst: true, value: 7}
	addr := startStatsTestServer(t, handler)
	client := NewHotClient(addr)
	defer client.Close()

	stats, err := client.QueryStats()
	if err != nil {
		t.Fatalf("QueryStats should recover after one reconnect retry: %v", err)
	}
	if stats["inbound>>>node_1>>>traffic>>>uplink"] != 7 {
		t.Fatalf("stats = %+v, want value 7", stats)
	}
	if got := handler.attempts.Load(); got != 2 {
		t.Fatalf("RPC attempts = %d, want 2 (one retry)", got)
	}
	if got := created.Load(); got != 2 {
		t.Fatalf("gRPC connections created = %d, want 2 (reset + recreate)", got)
	}
}

func TestHotClientResetAndInvalidateRebuildConnection(t *testing.T) {
	orig := newGRPCClient
	defer func() { newGRPCClient = orig }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return orig(target, opts...)
	}
	handler := &statsTestServer{value: 3}
	addr := startStatsTestServer(t, handler)
	client := NewHotClient(addr)
	defer client.Close()

	for i := 0; i < 2; i++ {
		if _, err := client.QueryStats(); err != nil {
			t.Fatal(err)
		}
	}
	if got := created.Load(); got != 1 {
		t.Fatalf("repeated calls created %d connections, want reused 1", got)
	}
	client.Reset()
	if _, err := client.QueryStats(); err != nil {
		t.Fatal(err)
	}
	if got := created.Load(); got != 2 {
		t.Fatalf("after Reset connections = %d, want 2", got)
	}
	client.Invalidate()
	if _, err := client.QueryStats(); err != nil {
		t.Fatal(err)
	}
	if got := created.Load(); got != 3 {
		t.Fatalf("after Invalidate connections = %d, want 3", got)
	}
}

func TestRestartInvalidatesHotClientConnection(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	writeExecutableScript(t, bin, `case "$1" in version) echo "Xray 26.10.1 (Xray)";; esac`)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:19085", runner)
	orig := newGRPCClient
	defer func() { newGRPCClient = orig }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return orig(target, opts...)
	}
	first, err := mgr.hot.getConn()
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || created.Load() != 1 {
		t.Fatalf("initial hot connection created=%d", created.Load())
	}
	if err := mgr.restartRunnerAndRefresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("restarts = %d, want 1", got)
	}
	if mgr.hot.conn != nil {
		t.Fatal("restartRunnerAndRefresh did not invalidate cached hot connection")
	}
	second, err := mgr.hot.getConn()
	if err != nil {
		t.Fatal(err)
	}
	if second == first || created.Load() != 2 {
		t.Fatalf("post-restart getConn did not rebuild connection: created=%d", created.Load())
	}
	_ = mgr.hot.Close()
}
