package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lattix/shared"
)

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

func TestCorruptCommandQueueSelfHealsAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "command-queue.json")
	corrupt := `{"version":1,"commands":[{"envelope":{"kind":"request"`
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatalf("newPersistentCommandQueue failed on corrupt JSON: %v", err)
	}
	queue.mu.Lock()
	count := len(queue.commands)
	queue.mu.Unlock()
	if count != 0 {
		t.Fatalf("queue commands after corrupt recovery = %d, want 0", count)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt queue file still exists: %v", err)
	}
	matches, err := filepath.Glob(path + ".corrupt.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("corrupt backups = %v, want exactly one", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != corrupt {
		t.Fatalf("backup content = %q, want %q", raw, corrupt)
	}
	// The recovered queue remains fully usable and persists new commands.
	if err := queue.Submit(queuedEnvelope(shared.TypeApplyNode)); err != nil {
		t.Fatal(err)
	}
	if err := queue.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("recovered queue did not persist new command: %v", err)
	}
}

func TestCorruptCommandResultsSelfHealsAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "command-results.json")
	corrupt := `{"version":1,"results":[`
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := newCommandResultStore(path)
	if err != nil {
		t.Fatalf("newCommandResultStore failed on corrupt JSON: %v", err)
	}
	if _, ok := store.Lookup("any", ""); ok {
		t.Fatal("corrupt store returned a record")
	}
	matches, _ := filepath.Glob(path + ".corrupt.*")
	if len(matches) != 1 {
		t.Fatalf("corrupt backups = %v, want exactly one", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != corrupt {
		t.Fatalf("backup content = %q, want %q", raw, corrupt)
	}
	id := shared.NewMessageID()
	request := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeUpgradeXray, RequestID: id, TraceID: id, Data: json.RawMessage(`{}`)}
	if _, existed, err := store.Record(request, shared.CodeOK, "", resultOf(0, nil)); err != nil || existed {
		t.Fatalf("Record after recovery = existed=%v err=%v", existed, err)
	}
}

func TestParseDataIgnoresUnknownFutureFields(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	env := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(),
		Data: json.RawMessage(`{"node_id":42,"config":{"protocol":"vless"},"future_optional_field":{"nested":true}}`),
	}
	var payload shared.ApplyNodePayload
	if !parseData(sc, env, &payload) {
		t.Fatal("parseData rejected payload with unknown optional field")
	}
	if payload.NodeID != 42 || payload.Config.Protocol != shared.ProtocolVLESS {
		t.Fatalf("parsed payload = %+v", payload)
	}
	// Empty/invalid data keeps its existing reject + InvalidArgument reply path.
	bad := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(),
		Data: json.RawMessage(`{"node_id":`),
	}
	if parseData(sc, bad, &payload) {
		t.Fatal("parseData accepted invalid JSON")
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	var response shared.Envelope
	if err := client.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response.Kind != shared.KindResponse || response.Code != shared.CodeInvalidArgument {
		t.Fatalf("invalid data response = %+v", response)
	}
}

func TestHandshakeResponsesTolerateUnknownFields(t *testing.T) {
	id := shared.NewMessageID()
	authBody, err := json.Marshal(map[string]any{
		"kind": shared.KindResponse, "type": shared.TypeSessionOpen,
		"request_id": id, "trace_id": id, "code": shared.CodeAuthInvalidCredentials,
		"data": map[string]any{}, "future_optional": "ignored",
	})
	if err != nil {
		t.Fatal(err)
	}
	authResponse := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"X-Lattix-Protocol": []string{"1"}},
		Body:       io.NopCloser(bytes.NewReader(authBody)),
	}
	if !explicitAuthenticationRejection(authResponse) {
		t.Fatal("tolerant decode failed to detect auth rejection with unknown field")
	}

	faultBody, err := json.Marshal(map[string]any{
		"kind": shared.KindResponse, "type": shared.TypeSessionOpen,
		"request_id": id, "trace_id": id, "code": shared.CodeServiceUnavailable,
		"message": "panel is unavailable", "data": map[string]any{},
		"future_optional": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	faultResponse := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"X-Lattix-Protocol": []string{"1"}},
		Body:       io.NopCloser(bytes.NewReader(faultBody)),
	}
	if !panelFaultedResponse(faultResponse) {
		t.Fatal("tolerant decode failed to classify faulted 503 with unknown field")
	}
}

func TestSettingsSyncToleratesUnknownFields(t *testing.T) {
	sc, _ := upgradeTestConnection(t)
	var applied []byte
	appliedCh := make(chan struct{}, 1)
	sync := settingsSync{
		name: "settings", docName: "agent settings", syncType: shared.TypeSettingsSync,
		fail:     func(string) {},
		snapshot: func() (string, int64, string) { return "panel", 1, "" },
		apply: func(raw json.RawMessage) (int64, bool) {
			applied = append([]byte(nil), raw...)
			appliedCh <- struct{}{}
			return 2, true
		},
	}
	env := shared.Envelope{
		Kind: shared.KindResponse, Type: shared.TypeSettingsSync,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(), Code: shared.CodeOK,
		Data: json.RawMessage(`{"changed":true,"future_wrapper":123,"settings":{"schema_version":1,"unknown_setting":"ok","agent":{"revision":2}}}`),
	}
	sync.handleResponse(sc, env)
	select {
	case <-appliedCh:
	case <-time.After(time.Second):
		t.Fatal("settings apply not called")
	}
	if !strings.Contains(string(applied), `"unknown_setting"`) {
		t.Fatalf("raw settings not passed through: %s", applied)
	}
}

func TestCommandQueueBatchesContiguousUserCommands(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	commandQueuePersistDelay = 5 * time.Millisecond
	commandQueueBatchDelay = 5 * time.Millisecond
	defer func() { commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch }()

	path := filepath.Join(t.TempDir(), "commands.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var submitted []shared.Envelope
	for i := 0; i < 12; i++ {
		env := queuedEnvelope(shared.TypeAddUser)
		env.Data = json.RawMessage(fmt.Sprintf(`{"uuid":"u%02d","nodes":{"node_1":{"protocol":"vless"}}}`, i))
		submitted = append(submitted, env)
		if err := queue.Submit(env); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		env := queuedEnvelope(shared.TypeRemoveUser)
		env.Data = json.RawMessage(fmt.Sprintf(`{"uuid":"r%02d","nodes":{"node_1":{"protocol":"vless"}}}`, i))
		submitted = append(submitted, env)
		if err := queue.Submit(env); err != nil {
			t.Fatal(err)
		}
	}

	var singles atomic.Int32
	batches := make(chan []shared.Envelope, 8)
	queue.AttachBatch(
		func(shared.Envelope) { singles.Add(1) },
		func(envelopes []shared.Envelope) bool {
			copied := append([]shared.Envelope(nil), envelopes...)
			batches <- copied
			return true
		},
	)

	var got []shared.Envelope
	deadline := time.After(2 * time.Second)
	for len(got) < len(submitted) {
		select {
		case batch := <-batches:
			got = append(got, batch...)
		case <-deadline:
			t.Fatalf("timed out waiting for batch execution: got %d/%d", len(got), len(submitted))
		}
	}
	if singles.Load() != 0 {
		t.Fatalf("user commands fell back to single execution: %d", singles.Load())
	}
	if len(got) != len(submitted) {
		t.Fatalf("executed %d commands, want %d", len(got), len(submitted))
	}
	for i := range submitted {
		if got[i].RequestID != submitted[i].RequestID {
			t.Fatalf("batch order mismatch at %d: got %s want %s", i, got[i].RequestID, submitted[i].RequestID)
		}
	}
	if err := queue.Flush(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, time.Second, "queue drained", func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return len(queue.commands) == 0
	})
}

func TestCommandQueueBatchingStopsAtNonUserCommand(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	commandQueuePersistDelay = 5 * time.Millisecond
	commandQueueBatchDelay = 2 * time.Millisecond
	defer func() { commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch }()

	path := filepath.Join(t.TempDir(), "commands.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	var mu sync.Mutex
	var userAdds, removeUsers []string
	record := func(kind, id string) {
		mu.Lock()
		order = append(order, kind+":"+id)
		mu.Unlock()
	}
	for i := 0; i < 3; i++ {
		env := queuedEnvelope(shared.TypeAddUser)
		userAdds = append(userAdds, env.RequestID)
		_ = queue.Submit(env)
	}
	node := queuedEnvelope(shared.TypeApplyNode)
	_ = queue.Submit(node)
	for i := 0; i < 2; i++ {
		env := queuedEnvelope(shared.TypeRemoveUser)
		removeUsers = append(removeUsers, env.RequestID)
		_ = queue.Submit(env)
	}
	done := make(chan struct{}, 10)
	queue.AttachBatch(
		func(env shared.Envelope) { record(env.Type, env.RequestID); done <- struct{}{} },
		func(envelopes []shared.Envelope) bool {
			for _, env := range envelopes {
				record(env.Type, env.RequestID)
				done <- struct{}{}
			}
			return true
		},
	)
	deadline := time.After(2 * time.Second)
	for i := 0; i < 6; i++ {
		select {
		case <-done:
		case <-deadline:
			t.Fatalf("timed out waiting for mixed queue drain (%d/6)", i)
		}
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 6 {
		t.Fatalf("executed = %v", gotOrder)
	}
	// All 3 adds execute before the node command, then the 2 removes.
	if gotOrder[3] != shared.TypeApplyNode+":"+node.RequestID {
		t.Fatalf("non-user command order = %v, want node.apply at index 3", gotOrder)
	}
	for i := 0; i < 3; i++ {
		if gotOrder[i] != "user.add:"+userAdds[i] {
			t.Fatalf("add order mismatch: %v", gotOrder)
		}
	}
	for i := 0; i < 2; i++ {
		if gotOrder[4+i] != "user.remove:"+removeUsers[i] {
			t.Fatalf("remove order mismatch: %v", gotOrder)
		}
	}
}

func TestCommandQueueDrainingBurstCoalescesWrites(t *testing.T) {
	origDelay, origBatch, origWrite := commandQueuePersistDelay, commandQueueBatchDelay, commandQueueWriteFile
	commandQueuePersistDelay = 25 * time.Millisecond
	commandQueueBatchDelay = 0
	var writes atomic.Int32
	commandQueueWriteFile = func(path string, data []byte, perm os.FileMode) error {
		writes.Add(1)
		return origWrite(path, data, perm)
	}
	defer func() {
		commandQueuePersistDelay, commandQueueBatchDelay, commandQueueWriteFile = origDelay, origBatch, origWrite
	}()

	path := filepath.Join(t.TempDir(), "commands.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if err := queue.Submit(queuedEnvelope(shared.TypeApplyNode)); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.Flush(); err != nil {
		t.Fatal(err)
	}
	writes.Store(0)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var executed atomic.Int32
	done := make(chan struct{}, 30)
	queue.Attach(func(env shared.Envelope) {
		if executed.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
		done <- struct{}{}
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("queue did not start executing")
	}
	close(release)
	deadline := time.After(2 * time.Second)
	for i := 0; i < 30; i++ {
		select {
		case <-done:
		case <-deadline:
			t.Fatalf("timed out draining queue (%d/30)", i)
		}
	}
	if err := queue.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := writes.Load(); got > 6 {
		t.Fatalf("queue drain performed %d full writes, want coalesced (old O(n^2)=60)", got)
	}
}

func TestCommandQueueCriticalCommandFlushesSynchronously(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	// A very long debounce window proves the write before the next command comes
	// from the synchronous critical flush, not from the background timer.
	commandQueuePersistDelay = time.Hour
	commandQueueBatchDelay = 0
	defer func() {
		commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch
	}()

	path := filepath.Join(t.TempDir(), "commands.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	upgrade := queuedEnvelope(shared.TypeUpgradeAgent)
	node := queuedEnvelope(shared.TypeApplyNode)
	if err := queue.Submit(upgrade); err != nil {
		t.Fatal(err)
	}
	if err := queue.Submit(node); err != nil {
		t.Fatal(err)
	}
	sawNodeOnDisk := make(chan bool, 1)
	done := make(chan struct{}, 2)
	queue.Attach(func(env shared.Envelope) {
		if env.Type == shared.TypeApplyNode {
			raw, err := os.ReadFile(path)
			sawNodeOnDisk <- err == nil && strings.Contains(string(raw), node.RequestID)
		}
		done <- struct{}{}
	})
	deadline := time.After(2 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-deadline:
			t.Fatalf("timed out waiting for critical command sequence (%d/2)", i)
		}
	}
	select {
	case ok := <-sawNodeOnDisk:
		if !ok {
			t.Fatal("critical command completion was not flushed before the next command started")
		}
	case <-time.After(time.Second):
		t.Fatal("apply-node callback did not observe flushed queue file")
	}
	// Synchronous Flush interrupts the long debounce window.
	flushed := make(chan error, 1)
	go func() { flushed <- queue.Flush() }()
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Flush blocked behind debounce window")
	}
}

func TestCommandQueueWorkerRecoversPanicAndContinues(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	commandQueuePersistDelay = 5 * time.Millisecond
	commandQueueBatchDelay = 0
	defer func() { commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch }()

	path := filepath.Join(t.TempDir(), "commands.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	executed := make(chan string, 2)
	queue.Attach(func(env shared.Envelope) {
		if env.Type == shared.TypeAddUser {
			panic("boom in command handler")
		}
		executed <- env.Type
	})
	if err := queue.Submit(queuedEnvelope(shared.TypeAddUser)); err != nil {
		t.Fatal(err)
	}
	if err := queue.Submit(queuedEnvelope(shared.TypeApplyNode)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-executed:
		if got != shared.TypeApplyNode {
			t.Fatalf("next command = %q, want apply_node", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queue worker stopped after executor panic")
	}
}

func TestHandleRecoversPanicAndRepliesInternalError(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	ctx := &agentContext{statePath: filepath.Join(t.TempDir(), "state.json"), session: &activeSessionState{}}
	id := shared.NewMessageID()
	request := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: id, TraceID: id,
		Data: json.RawMessage(`{"node_id":1,"config":{"protocol":"vless"},"unknown_future_field":true}`),
	}
	// ctx.mgr is nil: dispatching apply_node panics on nil dereference; the
	// handler must recover and reply an internal error instead of crashing.
	handle(sc, request, newLatencyTracker(), ctx)
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	var response shared.Envelope
	if err := client.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response.Kind != shared.KindResponse || response.RequestID != id || response.Code != shared.CodeInternalError {
		t.Fatalf("panic response = %+v", response)
	}
}
