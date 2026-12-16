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

func telemetryFramesPayload(t *testing.T, envelopes []shared.Envelope) []shared.TelemetryPayload {
	t.Helper()
	out := make([]shared.TelemetryPayload, 0, len(envelopes))
	for _, env := range envelopes {
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > maxWSMessageBytes {
			t.Fatalf("telemetry frame = %d bytes, limit %d", len(raw), maxWSMessageBytes)
		}
		if err := env.Validate(); err != nil {
			t.Fatalf("telemetry envelope invalid: %v", err)
		}
		var payload shared.TelemetryPayload
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, payload)
	}
	return out
}

func TestBuildTelemetryEnvelopesBatchesTrafficWithoutLoss(t *testing.T) {
	origLimit := telemetryPayloadLimit
	telemetryPayloadLimit = 2048
	defer func() { telemetryPayloadLimit = origLimit }()

	traffic := make([]shared.TrafficCounter, 120)
	for i := range traffic {
		traffic[i] = shared.TrafficCounter{
			NodeID: int64(i + 1), User: fmt.Sprintf("user-%04d", i),
			Up: int64(100 + i), Down: int64(200 + i),
		}
	}
	users := []shared.OnlineUserStat{
		{User: "u1", IPs: []string{"1.2.3.4"}},
		{User: "u2", IPs: []string{"5.6.7.8", "9.9.9.9"}},
	}
	payload := shared.TelemetryPayload{
		XrayVersion: "26.10.1", XrayRunning: true, XrayInstanceID: "inst",
		Host:    &shared.HostMetrics{Load1: 1.5, MemTotal: 1024},
		Traffic: traffic, OnlineUsers: users,
	}
	envelopes := buildTelemetryEnvelopes(payload)
	if len(envelopes) < 3 {
		t.Fatalf("expected multiple telemetry frames, got %d", len(envelopes))
	}
	frames := telemetryFramesPayload(t, envelopes)
	type counterKey struct {
		node, endpoint, hop int64
		user                string
	}
	seen := map[counterKey]shared.TrafficCounter{}
	onlineFrames, hostFrames := 0, 0
	for _, frame := range frames {
		if len(frame.Traffic) > 0 && frame.Host != nil {
			// first traffic frame may also carry host; count separately below
		}
		if frame.Host != nil {
			hostFrames++
		}
		if frame.OnlineUsers != nil {
			onlineFrames++
			if len(frame.OnlineUsers) != len(users) ||
				frame.OnlineUsers[0].User != users[0].User || len(frame.OnlineUsers[1].IPs) != 2 {
				t.Fatalf("online_users snapshot corrupted: %+v", frame.OnlineUsers)
			}
		}
		for _, counter := range frame.Traffic {
			key := counterKey{counter.NodeID, counter.EndpointID, counter.HopID, counter.User}
			if _, duplicate := seen[key]; duplicate {
				t.Fatalf("traffic counter %+v sent in multiple frames", counter)
			}
			seen[key] = counter
		}
	}
	if len(seen) != len(traffic) {
		t.Fatalf("traffic counters preserved = %d, want %d (no drop allowed)", len(seen), len(traffic))
	}
	for _, want := range traffic {
		got, ok := seen[counterKey{want.NodeID, want.EndpointID, want.HopID, want.User}]
		if !ok || got.Up != want.Up || got.Down != want.Down {
			t.Fatalf("traffic counter mismatch for %+v: got %+v ok=%v", want, got, ok)
		}
	}
	if onlineFrames != 1 {
		t.Fatalf("online_users snapshot frames = %d, want exactly 1", onlineFrames)
	}
	if hostFrames != 1 {
		t.Fatalf("host metrics frames = %d, want exactly 1", hostFrames)
	}
}

func TestBuildTelemetryEnvelopesDefaultLimitSplitsLargeFrame(t *testing.T) {
	origLimit := telemetryPayloadLimit
	telemetryPayloadLimit = maxWSMessageBytes - telemetryFrameReserve
	defer func() { telemetryPayloadLimit = origLimit }()

	traffic := make([]shared.TrafficCounter, 400)
	for i := range traffic {
		traffic[i] = shared.TrafficCounter{
			NodeID: int64(i + 1),
			User:   strings.Repeat("u", 3000) + strconv.Itoa(i),
			Up:     int64(i), Down: int64(i * 2),
		}
	}
	payload := shared.TelemetryPayload{
		XrayVersion: "26.10.1", XrayRunning: true, XrayInstanceID: "inst",
		Traffic: traffic, OnlineUsers: []shared.OnlineUserStat{},
	}
	envelopes := buildTelemetryEnvelopes(payload)
	if len(envelopes) < 2 {
		t.Fatalf("expected oversized telemetry to split into multiple frames, got %d", len(envelopes))
	}
	frames := telemetryFramesPayload(t, envelopes)
	total := 0
	for _, frame := range frames {
		total += len(frame.Traffic)
	}
	if total != len(traffic) {
		t.Fatalf("split frames traffic count = %d, want %d", total, len(traffic))
	}
}

func TestBuildTelemetryEnvelopesOmitsOnlyAnomalouslyOversizedOnlineUsers(t *testing.T) {
	origLimit := telemetryPayloadLimit
	telemetryPayloadLimit = 2048
	defer func() { telemetryPayloadLimit = origLimit }()

	traffic := make([]shared.TrafficCounter, 30)
	for i := range traffic {
		traffic[i] = shared.TrafficCounter{NodeID: int64(i + 1), Up: int64(i), Down: int64(i + 1)}
	}
	users := make([]shared.OnlineUserStat, 100)
	for i := range users {
		users[i] = shared.OnlineUserStat{User: strings.Repeat("u", 120) + strconv.Itoa(i), IPs: []string{"1.2.3.4"}}
	}
	payload := shared.TelemetryPayload{
		XrayVersion: "26.10.1", XrayRunning: true, XrayInstanceID: "inst",
		Traffic: traffic, OnlineUsers: users,
	}
	envelopes := buildTelemetryEnvelopes(payload)
	frames := telemetryFramesPayload(t, envelopes)
	if len(frames) == 0 {
		t.Fatal("expected telemetry frames")
	}
	seen := 0
	for _, frame := range frames {
		if frame.OnlineUsers != nil {
			t.Fatalf("oversized online_users must not be sent partially: %d users", len(frame.OnlineUsers))
		}
		seen += len(frame.Traffic)
	}
	if seen != len(traffic) {
		t.Fatalf("traffic counters preserved = %d, want %d", seen, len(traffic))
	}
}

func TestTrafficCounterJSONSizeMatchesEncodingJSON(t *testing.T) {
	counters := []shared.TrafficCounter{
		{NodeID: 1, EndpointID: 2, HopID: 3, User: "plain", Up: 0, Down: 0},
		{NodeID: -42, User: "quote\"slash\\newline\n\t", Up: -9223372036854775808, Down: 9223372036854775807},
		{EndpointID: 99, User: "用户-中文-😀", Up: 123456789012, Down: 7},
		{Up: 1, Down: 2},
	}
	for _, counter := range counters {
		raw, err := json.Marshal(counter)
		if err != nil {
			t.Fatal(err)
		}
		if got := trafficCounterJSONSize(counter); got != len(raw) {
			t.Fatalf("trafficCounterJSONSize(%+v) = %d, want %d (%s)", counter, got, len(raw), raw)
		}
	}
}

func TestBuildTelemetryEnvelopesBatchesThousandsInLinearTime(t *testing.T) {
	origLimit := telemetryPayloadLimit
	telemetryPayloadLimit = maxWSMessageBytes - telemetryFrameReserve
	defer func() { telemetryPayloadLimit = origLimit }()

	const counterCount = 6000
	traffic := make([]shared.TrafficCounter, counterCount)
	for i := range traffic {
		traffic[i] = shared.TrafficCounter{
			NodeID: int64(i%17 + 1),
			User:   fmt.Sprintf("user-%08d", i),
			Up:     int64(i) * 1024,
			Down:   int64(i) * 2048,
		}
	}
	payload := shared.TelemetryPayload{
		XrayVersion: "26.10.1", XrayRunning: true, XrayInstanceID: "inst",
		Host:    &shared.HostMetrics{Load1: 1.25, MemTotal: 4096, MemUsed: 2048},
		Traffic: traffic, OnlineUsers: []shared.OnlineUserStat{{User: "online-1", IPs: []string{"1.2.3.4"}}},
	}
	start := time.Now()
	envelopes := buildTelemetryEnvelopes(payload)
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("batching %d counters took %s, want linear millisecond-scale (<500ms)", counterCount, elapsed)
	}
	frames := telemetryFramesPayload(t, envelopes)
	seen := make(map[string]int, counterCount)
	for _, frame := range frames {
		for _, counter := range frame.Traffic {
			key := fmt.Sprintf("%d|%d|%d|%s|%d|%d",
				counter.NodeID, counter.EndpointID, counter.HopID, counter.User, counter.Up, counter.Down)
			seen[key]++
		}
	}
	if len(seen) != counterCount {
		t.Fatalf("unique counters across %d frames = %d, want %d", len(frames), len(seen), counterCount)
	}
	for _, counter := range traffic {
		key := fmt.Sprintf("%d|%d|%d|%s|%d|%d",
			counter.NodeID, counter.EndpointID, counter.HopID, counter.User, counter.Up, counter.Down)
		if seen[key] != 1 {
			t.Fatalf("counter %s appears %d times across frames, want exactly 1", key, seen[key])
		}
	}
}

func TestQueuedCommandReceiptRoutesToCurrentActiveSession(t *testing.T) {
	oldSC, oldClient := upgradeTestConnection(t)
	newSC, newClient := upgradeTestConnection(t)
	ctx := &agentContext{
		statePath: filepath.Join(t.TempDir(), "state.json"),
		session:   &activeSessionState{},
	}
	ctx.commandConn = &safeConn{route: func() *safeConn {
		conn, _ := ctx.currentSession()
		return conn
	}}
	oldLatency := newLatencyTracker()
	newLatency := newLatencyTracker()
	ctx.setActiveSession(oldSC, oldLatency)
	capturedWriter := ctx.commandConn

	idOld := shared.NewMessageID()
	if err := capturedWriter.writeJSON(shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: idOld, TraceID: idOld, Data: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("write via current active session: %v", err)
	}
	_ = oldClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	var gotOld shared.Envelope
	if err := oldClient.ReadJSON(&gotOld); err != nil || gotOld.RequestID != idOld {
		t.Fatalf("old session read = %+v err=%v", gotOld, err)
	}

	// 命令执行期间切到新连接并关闭旧连接：已捕获的 writer 必须写到新活跃连接。
	ctx.setActiveSession(newSC, newLatency)
	_ = oldSC.conn.Close()
	idNew := shared.NewMessageID()
	if err := capturedWriter.writeJSON(shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: idNew, TraceID: idNew, Data: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("write after reconnect: %v", err)
	}
	_ = newClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	var gotNew shared.Envelope
	if err := newClient.ReadJSON(&gotNew); err != nil || gotNew.RequestID != idNew {
		t.Fatalf("new session read = %+v err=%v", gotNew, err)
	}

	// 队列执行闭包传入旧 fallback 连接，但回执必须路由到当前活跃的新连接。
	requestID := shared.NewMessageID()
	request := shared.Envelope{
		Kind: shared.KindRequest, Type: "test.unknown.command",
		RequestID: requestID, TraceID: requestID, Data: json.RawMessage(`{}`),
	}
	ctx.executeQueuedCommand(request, oldSC, oldLatency)
	responseID := shared.NewMessageID()
	if err := capturedWriter.writeJSON(shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: responseID, TraceID: responseID, Data: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	var response shared.Envelope
	for {
		_ = newClient.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := newClient.ReadJSON(&response); err != nil {
			t.Fatalf("read queued command response: %v", err)
		}
		if response.Kind == shared.KindResponse {
			break
		}
	}
	if response.RequestID != requestID || response.Type != request.Type || response.Code != shared.CodeUnsupportedAction {
		t.Fatalf("queued command response = %+v", response)
	}

	// 清除旧 active 不影响新 active；清除新 active 后路由写入返回明确错误。
	ctx.clearActiveSession(oldSC)
	if conn, _ := ctx.currentSession(); conn != newSC {
		t.Fatal("stale clear removed new active session")
	}
	ctx.clearActiveSession(newSC)
	if err := capturedWriter.writeJSON(shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry, Data: json.RawMessage(`{}`)}); !errors.Is(err, errNoActiveSession) {
		t.Fatalf("write without active session error = %v, want errNoActiveSession", err)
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
