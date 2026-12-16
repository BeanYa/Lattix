package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"lattix/agent/internal/state"
	"lattix/agent/internal/xray"
	"lattix/shared"
)

func TestShutdownSequenceCancelsDisablesFlushesBeforeExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var events []string
	flushCompleted := false
	shutdownSequence(
		func() { cancel(); events = append(events, "cancel") },
		func() {
			if ctx.Err() == nil {
				t.Error("context not cancelled before flush")
			}
			flushCompleted = true
			events = append(events, "flush")
		},
		func() { events = append(events, "disable") },
		func(code int) {
			if !flushCompleted {
				t.Error("exit invoked before queue flush completed")
			}
			if code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			events = append(events, "exit")
		},
	)
	want := []string{"cancel", "flush", "disable", "exit"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
}

func TestExitAfterFlushesCommandQueueBeforeExit(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	origFlush, origExit := exitFlushFn, exitProcessFn
	commandQueuePersistDelay = time.Hour
	commandQueueBatchDelay = 0
	defer func() {
		commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch
		exitFlushFn, exitProcessFn = origFlush, origExit
	}()

	path := filepath.Join(t.TempDir(), "command-queue.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	command := queuedEnvelope(shared.TypeApplyNode)
	if err := queue.Submit(command); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue file unexpectedly written before exit flush: %v", err)
	}
	exitFlushFn = func() {
		if err := queue.Flush(); err != nil {
			t.Errorf("exit flush: %v", err)
		}
	}
	exitCode := -1
	exited := false
	exitProcessFn = func(code int) {
		exitCode = code
		exited = true
	}
	exitAfter(0)
	if !exited || exitCode != 0 {
		t.Fatalf("exitAfter did not invoke exit hook: exited=%v code=%d", exited, exitCode)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("exit flush did not persist pending queue: %v", err)
	}
	var journal commandQueueJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatalf("decode persisted queue: %v", err)
	}
	if len(journal.Commands) != 1 || journal.Commands[0].Envelope.RequestID != command.RequestID {
		t.Fatalf("persisted commands = %+v, want request %s", journal.Commands, command.RequestID)
	}
}

func TestUserBatchApplyPanicRepliesInternalErrorPerEnvelope(t *testing.T) {
	origApply := applyUserBatchFn
	applyUserBatchFn = func(*xray.Manager, []xray.UserMutation) []error {
		panic("apply batch panic")
	}
	defer func() { applyUserBatchFn = origApply }()

	sc, client := upgradeTestConnection(t)
	ctx := &agentContext{
		mgr:     xray.NewManager("xray", filepath.Join(t.TempDir(), "xray.json"), "127.0.0.1:1", nil),
		session: &activeSessionState{},
	}
	var envs []shared.Envelope
	for _, uuid := range []string{"u1", "u2"} {
		env := queuedEnvelope(shared.TypeAddUser)
		env.Data = json.RawMessage(`{"uuid":"` + uuid + `","nodes":{"node_1":{"protocol":"vless"}}}`)
		envs = append(envs, env)
	}
	if ok := ctx.executeQueuedCommandBatch(envs, sc, newLatencyTracker()); !ok {
		t.Fatal("batch with writer reported not handled")
	}
	got := map[string]shared.Envelope{}
	for i := 0; i < len(envs); i++ {
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
		var response shared.Envelope
		if err := client.ReadJSON(&response); err != nil {
			t.Fatalf("read batch response %d: %v", i, err)
		}
		got[response.RequestID] = response
	}
	for _, env := range envs {
		response, ok := got[env.RequestID]
		if !ok {
			t.Fatalf("missing internal_error response for request_id=%s", env.RequestID)
		}
		if response.Kind != shared.KindResponse || response.Type != shared.TypeAddUser ||
			response.RequestID != env.RequestID || response.Code != shared.CodeInternalError {
			t.Fatalf("response for %s = %+v, want internal_error", env.RequestID, response)
		}
	}
}

func TestUserBatchWithoutWriterKeepsCommandsQueued(t *testing.T) {
	origDelay, origBatch := commandQueuePersistDelay, commandQueueBatchDelay
	commandQueuePersistDelay = 5 * time.Millisecond
	commandQueueBatchDelay = time.Millisecond
	defer func() {
		commandQueuePersistDelay, commandQueueBatchDelay = origDelay, origBatch
	}()

	path := filepath.Join(t.TempDir(), "command-queue.json")
	queue, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		env := queuedEnvelope(shared.TypeAddUser)
		env.Data = json.RawMessage(`{"uuid":"u1","nodes":{"node_1":{"protocol":"vless"}}}`)
		if err := queue.Submit(env); err != nil {
			t.Fatal(err)
		}
	}
	noWriterCtx := &agentContext{}
	attempted := make(chan struct{}, 1)
	queue.AttachBatch(
		func(shared.Envelope) {},
		func(envelopes []shared.Envelope) bool {
			select {
			case attempted <- struct{}{}:
			default:
			}
			return noWriterCtx.executeQueuedCommandBatch(envelopes, nil, newLatencyTracker())
		},
	)
	select {
	case <-attempted:
	case <-time.After(2 * time.Second):
		t.Fatal("batch callback was never invoked")
	}
	waitForCondition(t, 2*time.Second, "deferred batch restored to queued", func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		if len(queue.commands) != 2 {
			return false
		}
		for _, command := range queue.commands {
			if command.State != commandStateQueued {
				return false
			}
		}
		return true
	})

	// Re-attaching a writer-capable executor retries and drains the preserved batch.
	drained := make(chan struct{}, 1)
	queue.AttachBatch(
		func(shared.Envelope) {},
		func(envelopes []shared.Envelope) bool {
			if len(envelopes) != 2 {
				t.Errorf("retried batch len = %d, want 2", len(envelopes))
			}
			drained <- struct{}{}
			return true
		},
	)
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("preserved batch was not retried after new attach")
	}
	waitForCondition(t, 2*time.Second, "queue drained after retry", func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return len(queue.commands) == 0
	})
}

func TestUserBatchRouteReturnsNilKeepsBatchQueued(t *testing.T) {
	sc, _ := upgradeTestConnection(t)
	ctx := &agentContext{
		mgr: xray.NewManager("xray", filepath.Join(t.TempDir(), "xray.json"), "127.0.0.1:1", nil),
		commandConn: &safeConn{route: func() *safeConn {
			return nil
		}},
	}
	var envs []shared.Envelope
	for _, uuid := range []string{"u1", "u2"} {
		env := queuedEnvelope(shared.TypeAddUser)
		env.Data = json.RawMessage(`{"uuid":"` + uuid + `","nodes":{"node_1":{"protocol":"vless"}}}`)
		envs = append(envs, env)
	}
	// Even with a non-nil fallback handle, the dynamic route resolves to no
	// active WS session: the batch must be deferred, not silently executed/deleted.
	if ok := ctx.executeQueuedCommandBatch(envs, sc, newLatencyTracker()); ok {
		t.Fatal("batch with route returning nil was treated as handled")
	}
}

func TestPanelObservationPersisterBoundsConsecutivePanics(t *testing.T) {
	origSave := savePanelObservation
	origMax := panelObservationMaxPanicAttempts
	origBackoff := panelObservationPanicBaseBackoff
	panelObservationMaxPanicAttempts = 3
	panelObservationPanicBaseBackoff = 2 * time.Millisecond
	defer func() {
		savePanelObservation = origSave
		panelObservationMaxPanicAttempts = origMax
		panelObservationPanicBaseBackoff = origBackoff
	}()
	var calls atomic.Int32
	savePanelObservation = func(string, *state.State, *shared.PanelLifecycleSnapshot) error {
		calls.Add(1)
		panic("persistent save panic")
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	persister := newPanelObservationPersister(statePath, st)
	persister.delay = time.Millisecond
	persister.Schedule(shared.PanelLifecycleSnapshot{
		PanelInstanceID: "panel", State: shared.PanelStateActive, Epoch: "epoch", Revision: 11,
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		persister.mu.Lock()
		running := persister.running
		persister.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("persister did not stop after max consecutive panics (calls=%d)", calls.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("panic save attempts = %d, want bounded at 3", got)
	}
	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("persister kept retrying after degrade exit: calls=%d", got)
	}
}

func TestPanelObservationPersisterRetainsSnapshotAfterPanic(t *testing.T) {
	origSave := savePanelObservation
	defer func() { savePanelObservation = origSave }()
	var calls atomic.Int32
	savePanelObservation = func(path string, st *state.State, snapshot *shared.PanelLifecycleSnapshot) error {
		if calls.Add(1) == 1 {
			panic("save snapshot panic")
		}
		return origSave(path, st, snapshot)
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	persister := newPanelObservationPersister(statePath, st)
	persister.delay = 5 * time.Millisecond
	persister.Schedule(shared.PanelLifecycleSnapshot{
		PanelInstanceID: "panel", State: shared.PanelStateActive, Epoch: "epoch", Revision: 7,
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		loaded, err := state.Load(statePath)
		persister.mu.Lock()
		running := persister.running
		persister.mu.Unlock()
		if err == nil && loaded.PanelObservation != nil && loaded.PanelObservation.Revision == 7 && !running {
			if calls.Load() < 2 {
				t.Fatalf("save calls = %d, want retry after panic", calls.Load())
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot lost after panic: obs=%+v calls=%d running=%v err=%v",
				loaded.PanelObservation, calls.Load(), running, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
