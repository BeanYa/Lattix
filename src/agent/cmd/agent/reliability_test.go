package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/agent/internal/state"
	"lattix/shared"
)

func TestNextReconnectDelayServiceRestartAlwaysFast(t *testing.T) {
	settings := shared.DefaultAgentSettings()
	settings.Reconnect.Mode = shared.ReconnectModeLimited
	settings.Reconnect.MaxRetries = 0
	observed := shared.PanelLifecycleSnapshot{
		State:       shared.PanelStateFaulted,
		RetryPolicy: shared.RetryPolicy{MinMS: 30000, MaxMS: 90000},
	}
	closeErr := &websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "service restart"}
	for i := 0; i < 200; i++ {
		got := nextReconnectDelay(fmt.Errorf("wrapped: %w", closeErr), settings, 10, observed)
		if got < 200*time.Millisecond || got > 500*time.Millisecond {
			t.Fatalf("1012 delay = %s, want 200–500ms without lifecycle override", got)
		}
	}
}

func TestNextReconnectDelayClassifiesPanel503(t *testing.T) {
	settings := shared.DefaultAgentSettings()
	observedUpdating := shared.PanelLifecycleSnapshot{
		State:       shared.PanelStateUpdating,
		RetryPolicy: shared.RetryPolicy{MinMS: 5000, MaxMS: 15000},
	}
	faulted := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header: http.Header{
			"X-Lattix-Protocol": []string{"1"},
			panelStateHeader:    []string{shared.PanelStateFaulted},
		},
	}
	if !panelTemporarilyUnavailable(faulted) || !panelFaultedResponse(faulted) {
		t.Fatal("explicit faulted 503 not recognized")
	}
	for i := 0; i < 50; i++ {
		got := nextReconnectDelay(errPanelFaulted, settings, 1, shared.PanelLifecycleSnapshot{})
		if got < 30*time.Second || got > 90*time.Second {
			t.Fatalf("faulted 503 delay = %s, want 30–90s", got)
		}
	}

	proxy503 := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("proxy unavailable")),
	}
	if !panelTemporarilyUnavailable(proxy503) || panelFaultedResponse(proxy503) {
		t.Fatal("plain proxy 503 must be treated as draining/short backoff, not faulted")
	}
	draining := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header: http.Header{
			"X-Lattix-Protocol": []string{"1"},
			panelStateHeader:    []string{"draining"},
		},
	}
	if panelFaultedResponse(draining) {
		t.Fatal("draining 503 must not be classified as faulted")
	}
	legacyFaulted := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"X-Lattix-Protocol": []string{"1"}},
		Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
			`{"kind":"response","type":"agent.session.open","request_id":%q,"trace_id":%q,"code":%q,"message":"panel is unavailable","data":{}}`,
			shared.NewMessageID(), shared.NewMessageID(), shared.CodeServiceUnavailable))),
	}
	if !panelFaultedResponse(legacyFaulted) {
		t.Fatal("legacy structured faulted 503 body not recognized")
	}
	for i := 0; i < 100; i++ {
		got := nextReconnectDelay(errPanelDraining, settings, 1, observedUpdating)
		if got < time.Second || got > 3*time.Second {
			t.Fatalf("draining 503 delay = %s, want 1–3s (no long lifecycle sleep)", got)
		}
	}
}

func TestFitTelemetryPayloadTrimsOversizedFrames(t *testing.T) {
	traffic := make([]shared.TrafficCounter, 5000)
	for i := range traffic {
		traffic[i] = shared.TrafficCounter{NodeID: int64(i + 1), User: fmt.Sprintf("user-%04d", i), Up: 1, Down: 2}
	}
	users := make([]shared.OnlineUserStat, 2000)
	for i := range users {
		users[i] = shared.OnlineUserStat{User: fmt.Sprintf("user-%04d", i), IPs: []string{"1.2.3.4", "5.6.7.8"}}
	}
	payload := shared.TelemetryPayload{
		XrayVersion: "26.10.1", XrayRunning: true, XrayInstanceID: "inst",
		Host:        &shared.HostMetrics{Load1: 1.0},
		Traffic:     traffic,
		OnlineUsers: users,
	}
	trimmed := fitTelemetryPayload(payload, 4096)
	raw, err := json.Marshal(trimmed)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4096 {
		t.Fatalf("trimmed payload = %d bytes, want <= 4096", len(raw))
	}
	if trimmed.OnlineUsers != nil {
		t.Fatalf("oversized online users should be omitted (nil) instead of partial snapshot")
	}
	if trimmed.Host == nil || trimmed.XrayVersion != payload.XrayVersion {
		t.Fatalf("small mandatory fields must be preserved: %+v", trimmed)
	}

	env := buildTelemetryEnvelope(payload)
	frame, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) > maxWSMessageBytes {
		t.Fatalf("telemetry frame = %d bytes, limit %d", len(frame), maxWSMessageBytes)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("trimmed telemetry envelope invalid: %v", err)
	}
}

func TestCommandQueueSubmitPersistsAsynchronouslyAndCoalesces(t *testing.T) {
	origDelay, origWrite := commandQueuePersistDelay, commandQueueWriteFile
	commandQueuePersistDelay = 250 * time.Millisecond
	var writes atomic.Int32
	commandQueueWriteFile = func(path string, data []byte, perm os.FileMode) error {
		writes.Add(1)
		return origWrite(path, data, perm)
	}
	defer func() {
		commandQueuePersistDelay, commandQueueWriteFile = origDelay, origWrite
	}()

	path := filepath.Join(t.TempDir(), "command-queue.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 20; i++ {
		if err := queue.Submit(queuedEnvelope(shared.TypeApplyNode)); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("Submit blocked read path for %s", elapsed)
	}
	if err := queue.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("coalesced persistence writes = %d, want 1", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var journal commandQueueJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatal(err)
	}
	if len(journal.Commands) != 20 {
		t.Fatalf("persisted commands = %d, want 20", len(journal.Commands))
	}
}

func TestPanelObservationPersisterCoalescesAndPersistsLatest(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	persister := newPanelObservationPersister(statePath, st)
	persister.delay = 25 * time.Millisecond
	start := time.Now()
	for i := uint64(1); i <= 50; i++ {
		persister.Schedule(shared.PanelLifecycleSnapshot{
			PanelInstanceID: "panel", State: shared.PanelStateActive, Epoch: "epoch", Revision: i,
		})
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("Schedule blocked read path for %s", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		loaded, err := state.Load(statePath)
		if err == nil && loaded.PanelObservation != nil && loaded.PanelObservation.Revision == 50 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("latest panel observation not persisted: %+v err=%v", loaded.PanelObservation, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCommandResultStorePersistsIdempotentlyAndReplays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "command-results.json")
	store, err := newCommandResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	id := shared.NewMessageID()
	request := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeUpgradeXray,
		RequestID: id, TraceID: id, Data: json.RawMessage(`{"version":"v26.10.1"}`),
	}
	rec, existed, err := store.Record(request, shared.CodeOK, "", resultOf(0, nil))
	if err != nil || existed || rec.RequestID != id {
		t.Fatalf("record = %+v existed=%v err=%v", rec, existed, err)
	}
	// 同 request_id 即使 force/settings 不同也返回已执行结果，不覆盖。
	again, existed, err := store.Record(request, shared.CodeInternalError, "should not overwrite", resultOf(0, nil))
	if err != nil || !existed || again.Code != shared.CodeOK {
		t.Fatalf("idempotent record = %+v existed=%v err=%v", again, existed, err)
	}
	reloaded, err := newCommandResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Lookup(id, shared.TypeUpgradeXray); !ok || got.Code != shared.CodeOK {
		t.Fatalf("reloaded lookup = %+v ok=%v", got, ok)
	}
	if _, ok := reloaded.Lookup(id, shared.TypeUpgradeAgent); ok {
		t.Fatal("lookup must verify command type")
	}

	var replayed []shared.Envelope
	attachment := reloaded.Attach(func(env shared.Envelope) error {
		replayed = append(replayed, env)
		return nil
	})
	if len(replayed) != 1 || replayed[0].RequestID != id || replayed[0].Code != shared.CodeOK {
		t.Fatalf("attach replay = %+v", replayed)
	}
	if got, _ := reloaded.Lookup(id, ""); !got.Delivered {
		t.Fatal("replayed result must be marked delivered")
	}
	reloaded.Detach(attachment)
	after, err := newCommandResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := after.Lookup(id, ""); !got.Delivered {
		t.Fatal("delivered flag must persist")
	}
}

func TestHandleReplaysStoredXrayUpgradeWithoutRunningManager(t *testing.T) {
	store, err := newCommandResultStore(filepath.Join(t.TempDir(), "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	id := shared.NewMessageID()
	request := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeUpgradeXray,
		RequestID: id, TraceID: id, Data: json.RawMessage(`{"version":"v26.10.1"}`),
	}
	if _, _, err := store.Record(request, shared.CodeOK, "cached result", resultOf(0, nil)); err != nil {
		t.Fatal(err)
	}
	sc, client := upgradeTestConnection(t)
	// ctx.mgr 为 nil：若重放逻辑误入 UpgradeXray 会 panic，证明幂等命中持久化结果。
	handle(sc, request, newLatencyTracker(), &agentContext{results: store})
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	var response shared.Envelope
	if err := client.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response.Kind != shared.KindResponse || response.RequestID != id ||
		response.Code != shared.CodeOK || response.Message != "cached result" {
		t.Fatalf("replayed response = %+v", response)
	}
}

func TestAgentUpgradeSameRequestIDForceIsIdempotent(t *testing.T) {
	store, err := newCommandResultStore(filepath.Join(t.TempDir(), "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := newAgentUpgradeTracker()
	tracker.results = store
	sc, client := upgradeTestConnection(t)
	if _, err := tracker.attach(sc, nil); err != nil {
		t.Fatal(err)
	}
	var initial shared.Envelope
	if err := client.ReadJSON(&initial); err != nil {
		t.Fatal(err)
	}
	id := shared.NewMessageID()
	env := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeUpgradeAgent,
		RequestID: id, TraceID: id,
		Data: json.RawMessage(`{"version":"v9.9.9","release_base":"","force":true}`),
	}
	applyCalls, restartCalls := 0, 0
	performAgentUpgrade(tracker, env,
		func() (bool, error) { applyCalls++; return false, nil },
		func() { restartCalls++ })
	readEnvelope := func() shared.Envelope {
		t.Helper()
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
		var e shared.Envelope
		if err := client.ReadJSON(&e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	if updating := readEnvelope(); updating.Type != shared.TypeAgentLifecycleChanged || string(updating.Data) != `{"state":"updating"}` {
		t.Fatalf("expected lifecycle updating event, got %+v", updating)
	}
	first := readEnvelope()
	if first.Kind != shared.KindResponse || first.RequestID != id || first.Code != shared.CodeOK {
		t.Fatalf("first response = %+v", first)
	}
	if online := readEnvelope(); online.Type != shared.TypeAgentLifecycleChanged {
		t.Fatalf("expected lifecycle online event, got %+v", online)
	}
	// 同 request_id 再次下发（即使 force=true）：不得再次执行 apply/restart，只补发持久化结果。
	performAgentUpgrade(tracker, env,
		func() (bool, error) { t.Fatal("duplicate request_id must not re-run agent upgrade"); return false, nil },
		func() { t.Fatal("duplicate request_id must not restart") })
	second := readEnvelope()
	if second.Kind != shared.KindResponse || second.RequestID != id || second.Code != shared.CodeOK {
		t.Fatalf("replayed response = %+v", second)
	}
	if applyCalls != 1 || restartCalls != 0 {
		t.Fatalf("apply=%d restart=%d, want 1/0", applyCalls, restartCalls)
	}
	rec, ok := store.Lookup(id, shared.TypeUpgradeAgent)
	if !ok || rec.Code != shared.CodeOK {
		t.Fatalf("persisted result missing: %+v ok=%v", rec, ok)
	}
}

func TestSafeConnRejectsOversizedFrameWithoutClosing(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	huge := shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: shared.NewMessageID(),
		Data:      json.RawMessage(strconv.Quote(strings.Repeat("x", maxWSMessageBytes+16))),
	}
	err := sc.writeJSON(huge)
	if !errors.Is(err, errFrameTooLarge) {
		t.Fatalf("oversized write error = %v, want errFrameTooLarge", err)
	}
	smallID := shared.NewMessageID()
	if err := sc.writeJSON(shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: smallID, Data: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("connection closed after oversized frame: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	var env shared.Envelope
	if err := client.ReadJSON(&env); err != nil {
		t.Fatal(err)
	}
	if env.RequestID != smallID {
		t.Fatalf("request_id = %s, want %s", env.RequestID, smallID)
	}
}

func TestSafeConnConcurrentWritesAndControl(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	const count = 30
	readErr := make(chan error, 1)
	go func() {
		for i := 0; i < count; i++ {
			var env shared.Envelope
			if err := client.ReadJSON(&env); err != nil {
				readErr <- err
				return
			}
		}
		readErr <- nil
	}()
	var wg sync.WaitGroup
	var writeErrMu sync.Mutex
	var writeErr error
	setErr := func(err error) {
		if err == nil {
			return
		}
		writeErrMu.Lock()
		if writeErr == nil {
			writeErr = err
		}
		writeErrMu.Unlock()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < count; i++ {
			id := shared.NewMessageID()
			setErr(sc.writeJSON(shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry, RequestID: id, Data: json.RawMessage(`{}`)}))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < count; i++ {
			setErr(sc.writeControl(websocket.PingMessage, []byte("ping")))
		}
	}()
	wg.Wait()
	if writeErr != nil {
		t.Fatalf("concurrent write error: %v", writeErr)
	}
	select {
	case err := <-readErr:
		if err != nil {
			t.Fatalf("client read: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for concurrent writes")
	}
}

// newUnreadPipeWebSocket 创建一条握手完成后服务端不再读取的 WebSocket：客户端
// 写帧会在 net.Pipe 上阻塞直到写期限触发，用于确定性验证超时关闭。
func newUnreadPipeWebSocket(t *testing.T) *websocket.Conn {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = serverSide.Close()
	})
	go func() {
		br := bufio.NewReader(serverSide)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		key := req.Header.Get("Sec-WebSocket-Key")
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = fmt.Fprintf(serverSide,
			"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		// 不再读取 serverSide：保持连接存活，使客户端后续写入阻塞。
	}()
	conn, _, err := websocket.NewClient(clientSide, &url.URL{Scheme: "ws", Host: "example.test"}, nil, 4096, 4096)
	if err != nil {
		t.Fatalf("new pipe websocket: %v", err)
	}
	return conn
}

func TestSafeConnWriteTimeoutClosesConnection(t *testing.T) {
	orig := wsBusinessWriteTimeout
	wsBusinessWriteTimeout = 50 * time.Millisecond
	defer func() { wsBusinessWriteTimeout = orig }()

	conn := newUnreadPipeWebSocket(t)
	sc := &safeConn{conn: conn}
	start := time.Now()
	err := sc.writeJSON(shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: shared.NewMessageID(), Data: json.RawMessage(`{}`),
	})
	if err == nil {
		t.Fatal("expected write timeout error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("write timeout took %s, want bounded ~50ms", elapsed)
	}
	if err := sc.conn.WriteControl(websocket.PingMessage, []byte("x"), time.Now().Add(100*time.Millisecond)); err == nil {
		t.Fatal("connection should be closed after write timeout")
	}
}

func TestSafeConnRejectsOversizedFrameSizeDiagnostic(t *testing.T) {
	orig := wsBusinessWriteTimeout
	wsBusinessWriteTimeout = time.Second
	defer func() { wsBusinessWriteTimeout = orig }()
	sc, _ := upgradeTestConnection(t)
	err := sc.writeJSON(strings.Repeat("a", maxWSMessageBytes+1))
	if !errors.Is(err, errFrameTooLarge) {
		t.Fatalf("error = %v, want errFrameTooLarge", err)
	}
	if !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("diagnostic error missing size: %v", err)
	}
}

type fakeReconcileManager struct {
	mu       sync.Mutex
	version  string
	running  bool
	delay    time.Duration
	upgrades []string
}

func (f *fakeReconcileManager) Version() (string, bool) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return f.version, f.running
}

func (f *fakeReconcileManager) UpgradeXray(version string) error {
	f.mu.Lock()
	f.upgrades = append(f.upgrades, version)
	f.mu.Unlock()
	return nil
}

func (f *fakeReconcileManager) upgradeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.upgrades)
}

func serverSettingsWithXrayVersion(version string) *serverRuntimeSettings {
	v := version
	return newServerRuntimeSettings(shared.ServerSettingsDocument{
		SchemaVersion: shared.ServerSettingsSchemaVersion,
		Revision:      1,
		Server:        shared.ServerSettings{XrayVersion: &v},
	})
}

func TestReconcileXrayDistinguishesStoppedProcessFromVersionMismatch(t *testing.T) {
	// 进程短暂未运行但二进制版本已匹配：不得误触发升级。
	matching := &fakeReconcileManager{version: "v26.10.1", running: false}
	reconcileXrayVersion(matching, serverSettingsWithXrayVersion("v26.10.1"))
	if matching.upgradeCount() != 0 {
		t.Fatalf("matching stopped process triggered upgrade: %v", matching.upgrades)
	}
	// 进程未运行且版本未知：跳过，不把空版本当不匹配。
	unknown := &fakeReconcileManager{version: "", running: false}
	reconcileXrayVersion(unknown, serverSettingsWithXrayVersion("v26.10.1"))
	if unknown.upgradeCount() != 0 {
		t.Fatalf("unknown version triggered upgrade: %v", unknown.upgrades)
	}
	// 版本确实不匹配（即使进程未运行）：执行对齐升级。
	mismatch := &fakeReconcileManager{version: "v25.0.0", running: false}
	reconcileXrayVersion(mismatch, serverSettingsWithXrayVersion("v26.10.1"))
	if mismatch.upgradeCount() != 1 || mismatch.upgrades[0] != "v26.10.1" {
		t.Fatalf("mismatch upgrades = %v, want [v26.10.1]", mismatch.upgrades)
	}
}

func TestMaybeReconcileXrayIsAsync(t *testing.T) {
	manager := &fakeReconcileManager{version: "v25.0.0", running: true, delay: 120 * time.Millisecond}
	runtime := serverSettingsWithXrayVersion("v26.10.1")
	start := time.Now()
	maybeReconcileXrayWith(manager, runtime)
	if elapsed := time.Since(start); elapsed > 80*time.Millisecond {
		t.Fatalf("maybeReconcileXray blocked caller for %s", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for manager.upgradeCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("async reconcile did not upgrade version mismatch")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
