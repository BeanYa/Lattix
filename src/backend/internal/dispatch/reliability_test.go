package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

func enqueueQueuedCommands(t *testing.T, st *store.Store, serverID int64, count int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < count; i++ {
		requestID := shared.NewMessageID()
		traceID := shared.NewMessageID()
		if _, err := st.EnqueueCommand(ctx, requestID, traceID, serverID,
			shared.TypeUpgradeXray, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFlushCommandWindowCapsAndAdvancesOnAck(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	enqueueQueuedCommands(t, st, serverID, commandSendWindow+8)
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})

	d.Flush(ctx, serverID)
	if got := len(req.sent); got != commandSendWindow {
		t.Fatalf("first flush sent %d commands, want window %d", got, commandSendWindow)
	}
	queued, err := st.QueuedCommands(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 8 {
		t.Fatalf("queued after windowed flush = %d, want 8", len(queued))
	}

	// 收到一条回执后释放窗口槽位并推进下一批。
	first := req.sent[0]
	d.handleCommandResponse(serverID, shared.Envelope{
		Kind: shared.KindResponse, Type: first.Type,
		RequestID: first.RequestID, TraceID: first.TraceID,
		Code: shared.CodeOK, Data: json.RawMessage(`{}`),
	})
	if got := len(req.sent); got != commandSendWindow+1 {
		t.Fatalf("after ack sent %d commands, want %d", got, commandSendWindow+1)
	}
	queued, err = st.QueuedCommands(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 7 {
		t.Fatalf("queued after ack advance = %d, want 7", len(queued))
	}
}

type backpressureRequester struct {
	*fakeRequester
	mu           sync.Mutex
	backpressure bool
}

func (r *backpressureRequester) setBackpressure(on bool) {
	r.mu.Lock()
	r.backpressure = on
	r.mu.Unlock()
}

func (r *backpressureRequester) Send(ctx context.Context, serverID int64, env shared.Envelope) error {
	r.mu.Lock()
	backpressure := r.backpressure
	r.mu.Unlock()
	if backpressure {
		return ws.ErrBackpressure
	}
	return r.fakeRequester.Send(ctx, serverID, env)
}

func TestFlushBackpressureStopsAndRetriesWithoutLosingCommands(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	enqueueQueuedCommands(t, st, serverID, 3)
	req := &backpressureRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})

	req.setBackpressure(true)
	d.Flush(ctx, serverID)
	if len(req.sent) != 0 {
		t.Fatalf("backpressure sent %d commands, want 0", len(req.sent))
	}
	queued, err := st.QueuedCommands(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 3 {
		t.Fatalf("commands lost on backpressure: queued=%d, want 3", len(queued))
	}
	req.setBackpressure(false)
	d.Flush(ctx, serverID)
	if len(req.sent) != 3 {
		t.Fatalf("retry after backpressure sent %d, want 3", len(req.sent))
	}
}

func TestOnAgentConnectResetsSentCommandsButRespectsWindow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	enqueueQueuedCommands(t, st, serverID, commandSendWindow+8)
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})

	d.Flush(ctx, serverID)
	if len(req.sent) != commandSendWindow {
		t.Fatalf("initial flush = %d, want %d", len(req.sent), commandSendWindow)
	}
	d.OnAgentConnect(ctx, serverID)
	if got := len(req.sent); got != 2*commandSendWindow {
		t.Fatalf("reconnect resend = %d, want at most one window %d", got, 2*commandSendWindow)
	}
	queued, err := st.QueuedCommands(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 8 {
		t.Fatalf("queued after reconnect window = %d, want 8", len(queued))
	}
}

func newTestWindowStore(t *testing.T) (*store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, serverID
}

func TestResponseEarlyReturnsReleaseInFlightSlot(t *testing.T) {
	ctx := context.Background()

	t.Run("bad response data", func(t *testing.T) {
		st, serverID := newTestWindowStore(t)
		enqueueQueuedCommands(t, st, serverID, 1)
		req := &fakeRequester{online: map[int64]bool{serverID: true}}
		d := New(st, req, Options{}, Events{})
		d.Flush(ctx, serverID)
		if len(req.sent) != 1 || d.inFlightCount(serverID) != 1 {
			t.Fatalf("sent=%d inflight=%d", len(req.sent), d.inFlightCount(serverID))
		}
		sent := req.sent[0]
		d.handleCommandResponse(serverID, shared.Envelope{
			Kind: shared.KindResponse, Type: sent.Type,
			RequestID: sent.RequestID, TraceID: sent.TraceID,
			Code: shared.CodeOK, Data: json.RawMessage(`{bad`),
		})
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("bad response data leaked in-flight slot: %d", got)
		}
	})

	t.Run("unknown request", func(t *testing.T) {
		st, serverID := newTestWindowStore(t)
		req := &fakeRequester{online: map[int64]bool{serverID: true}}
		d := New(st, req, Options{}, Events{})
		requestID := shared.NewMessageID()
		if !d.reserveInFlight(serverID, 999, requestID) {
			t.Fatal("reserve slot failed")
		}
		d.handleCommandResponse(serverID, shared.Envelope{
			Kind: shared.KindResponse, Type: shared.TypeUpgradeXray,
			RequestID: requestID, TraceID: requestID,
			Code: shared.CodeOK, Data: json.RawMessage(`{}`),
		})
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("unknown request leaked in-flight slot: %d", got)
		}
	})

	t.Run("cross server", func(t *testing.T) {
		st, serverID := newTestWindowStore(t)
		enqueueQueuedCommands(t, st, serverID, 1)
		req := &fakeRequester{online: map[int64]bool{serverID: true}}
		d := New(st, req, Options{}, Events{})
		d.Flush(ctx, serverID)
		sent := req.sent[0]
		d.handleCommandResponse(serverID+100, shared.Envelope{
			Kind: shared.KindResponse, Type: sent.Type,
			RequestID: sent.RequestID, TraceID: sent.TraceID,
			Code: shared.CodeOK, Data: json.RawMessage(`{}`),
		})
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("cross-server response leaked owner in-flight slot: %d", got)
		}
	})

	t.Run("type or trace mismatch", func(t *testing.T) {
		st, serverID := newTestWindowStore(t)
		enqueueQueuedCommands(t, st, serverID, 1)
		req := &fakeRequester{online: map[int64]bool{serverID: true}}
		d := New(st, req, Options{}, Events{})
		d.Flush(ctx, serverID)
		sent := req.sent[0]
		d.handleCommandResponse(serverID, shared.Envelope{
			Kind: shared.KindResponse, Type: sent.Type + ".wrong",
			RequestID: sent.RequestID, TraceID: sent.TraceID,
			Code: shared.CodeOK, Data: json.RawMessage(`{}`),
		})
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("mismatched response leaked in-flight slot: %d", got)
		}
	})

	t.Run("already terminal mark false", func(t *testing.T) {
		st, serverID := newTestWindowStore(t)
		enqueueQueuedCommands(t, st, serverID, 1)
		req := &fakeRequester{online: map[int64]bool{serverID: true}}
		d := New(st, req, Options{}, Events{})
		d.Flush(ctx, serverID)
		sent := req.sent[0]
		cmd, err := st.CommandByRequestID(ctx, sent.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := st.MarkCommandAcked(ctx, cmd.ID); err != nil || !ok {
			t.Fatalf("pre-mark acked: ok=%v err=%v", ok, err)
		}
		d.handleCommandResponse(serverID, shared.Envelope{
			Kind: shared.KindResponse, Type: sent.Type,
			RequestID: sent.RequestID, TraceID: sent.TraceID,
			Code: shared.CodeOK, Data: json.RawMessage(`{}`),
		})
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("already-terminal response leaked in-flight slot: %d", got)
		}
	})
}

func TestInFlightStaleSlotReclaimedAndFlushAdvances(t *testing.T) {
	origWindow, origStale := commandSendWindow, commandInFlightStaleAfter
	commandSendWindow = 1
	commandInFlightStaleAfter = 40 * time.Millisecond
	defer func() {
		commandSendWindow, commandInFlightStaleAfter = origWindow, origStale
	}()
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	enqueueQueuedCommands(t, st, serverID, 2)
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	sentCount := func() int {
		req.mu.Lock()
		defer req.mu.Unlock()
		return len(req.sent)
	}
	if got := sentCount(); got != 1 {
		t.Fatalf("first flush sent %d, want 1 (window=1)", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for sentCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("stale in-flight slot was not reclaimed to advance queued command")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := d.inFlightCount(serverID); got != 1 {
		t.Fatalf("after reclaim + send inflight = %d, want 1", got)
	}
}

func TestBackpressureRetryNotMaskedByWindowRecheckTimer(t *testing.T) {
	origWindow, origStale, origBackpressure := commandSendWindow, commandInFlightStaleAfter, backpressureRetryDelay
	commandSendWindow = 1
	commandInFlightStaleAfter = time.Hour
	backpressureRetryDelay = 20 * time.Millisecond
	defer func() {
		commandSendWindow, commandInFlightStaleAfter, backpressureRetryDelay = origWindow, origStale, origBackpressure
	}()
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	enqueueQueuedCommands(t, st, serverID, 2)
	cmds, err := st.QueuedCommands(ctx, serverID)
	if err != nil || len(cmds) != 2 {
		t.Fatalf("queued = %+v err=%v", cmds, err)
	}
	firstCommandID := cmds[0].ID
	req := &backpressureRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})

	d.Flush(ctx, serverID) // sends first; window full schedules long window-recheck timer
	sentCount := func() int {
		req.fakeRequester.mu.Lock()
		defer req.fakeRequester.mu.Unlock()
		return len(req.fakeRequester.sent)
	}
	if got := sentCount(); got != 1 {
		t.Fatalf("first flush sent %d, want 1", got)
	}
	d.releaseInFlight(serverID, firstCommandID)
	req.setBackpressure(true)
	d.Flush(ctx, serverID) // short backpressure retry must schedule despite window timer
	req.setBackpressure(false)
	deadline := time.Now().Add(2 * time.Second)
	for sentCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("short backpressure retry was masked by the long window recheck timer")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type frameTooLargeRequester struct {
	*fakeRequester
}

func (r *frameTooLargeRequester) Send(ctx context.Context, serverID int64, env shared.Envelope) error {
	if !r.IsOnline(serverID) {
		return ws.ErrOffline
	}
	return ws.ErrFrameTooLarge
}

func TestOversizedApplyNodeFailsNodeStateMachine(t *testing.T) {
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	nodeID, err := st.InsertNode(ctx, "node", serverID, shared.ProtocolVLESS, nil, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeApplying(ctx, nodeID); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(shared.ApplyNodePayload{
		NodeID: nodeID, Config: shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)},
	})
	requestID, traceID := shared.NewMessageID(), shared.NewMessageID()
	commandID, err := st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeApplyNode, payload)
	if err != nil {
		t.Fatal(err)
	}
	req := &frameTooLargeRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	command, err := st.CommandByID(ctx, commandID)
	if err != nil {
		t.Fatal(err)
	}
	if command.Status != store.CommandStatusFailed || !strings.Contains(command.Error, "frame too large") {
		t.Fatalf("oversized command = %+v, want failed with frame-too-large error", command)
	}
	node, err := st.NodeByID(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Status != store.NodeStatusFailed || !strings.Contains(node.Error, "frame too large") {
		t.Fatalf("node = %+v, want failed with frame-too-large error", node)
	}
	if got := d.inFlightCount(serverID); got != 0 {
		t.Fatalf("oversized failure leaked in-flight slot: %d", got)
	}
}

func TestOversizedServerTestFailsTaskAndClearsProgress(t *testing.T) {
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	task, commandID, err := st.EnqueueServerTest(ctx, serverID, "", []shared.ServerTestCategory{shared.ServerTestConnectivity},
		shared.ServerTestCatalogSnapshot{Version: "v1", Hashes: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	req := &frameTooLargeRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	command, err := st.CommandByID(ctx, commandID)
	if err != nil {
		t.Fatal(err)
	}
	if command.Status != store.CommandStatusFailed {
		t.Fatalf("server test command = %+v, want failed", command)
	}
	updated, err := st.ServerTestByServerID(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TaskID != task.TaskID || updated.Status != shared.ServerTestFailed ||
		updated.ErrorCode != shared.CodeInternalError || !strings.Contains(updated.ErrorMessage, "frame too large") {
		t.Fatalf("server test task = %+v, want failed with clear error", updated)
	}
	if got := d.inFlightCount(serverID); got != 0 {
		t.Fatalf("oversized server-test failure leaked in-flight slot: %d", got)
	}
}

func TestOversizedApplyChainHopFailsHopAndChain(t *testing.T) {
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	chainID, err := st.InsertChain(ctx, "chain")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainStatus(ctx, chainID, store.ChainStatusApplying, "", store.ChainStatusPending); err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainHopStatus(ctx, hopID, store.HopStatusApplying, ""); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(shared.ApplyChainHopPayload{
		ChainID: chainID, HopID: hopID, Kind: shared.HopKindForward,
		Forward: &shared.ForwardSpec{Tag: "chainfwd_1"},
	})
	requestID, traceID := shared.NewMessageID(), shared.NewMessageID()
	if _, err := st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeApplyChainHop, payload); err != nil {
		t.Fatal(err)
	}
	req := &frameTooLargeRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	hop, err := st.ChainHopByID(ctx, hopID)
	if err != nil {
		t.Fatal(err)
	}
	if hop.Status != store.HopStatusFailed || !strings.Contains(hop.Error, "frame too large") {
		t.Fatalf("hop = %+v, want failed", hop)
	}
	chain, err := st.ChainByID(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	if chain.Status != store.ChainStatusFailed || !strings.Contains(chain.Error, "frame too large") {
		t.Fatalf("chain = %+v, want failed", chain)
	}
}

func TestOversizedApplySharedEndpointFailsEndpoint(t *testing.T) {
	ctx := context.Background()
	st, serverID := newTestWindowStore(t)
	ep, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile-hash", json.RawMessage(`{"port":443}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSharedEndpointApplying(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(shared.ApplySharedEndpointPayload{
		EndpointID: ep.ID,
		Config:     shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)},
	})
	requestID, traceID := shared.NewMessageID(), shared.NewMessageID()
	if _, err := st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeApplySharedEndpoint, payload); err != nil {
		t.Fatal(err)
	}
	req := &frameTooLargeRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	updated, err := st.SharedEndpointByID(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != store.EndpointStatusFailed || !strings.Contains(updated.Error, "frame too large") {
		t.Fatalf("endpoint = %+v, want failed with frame-too-large error", updated)
	}
	if got := d.inFlightCount(serverID); got != 0 {
		t.Fatalf("oversized endpoint failure leaked in-flight slot: %d", got)
	}
}

func TestOversizedFailurePayloadExtractsRoutingIDs(t *testing.T) {
	nodePayload, _ := json.Marshal(shared.ApplyNodePayload{NodeID: 11})
	if p := oversizedFailurePayload(store.Command{Type: shared.TypeApplyNode, Data: nodePayload}); p.NodeID != 11 {
		t.Fatalf("node payload = %+v, want node 11", p)
	}
	hopPayload, _ := json.Marshal(shared.ApplyChainHopPayload{HopID: 22, Kind: shared.HopKindPortal})
	if p := oversizedFailurePayload(store.Command{Type: shared.TypeApplyChainHop, Data: hopPayload}); p.HopID != 22 || p.Kind != shared.HopKindPortal {
		t.Fatalf("hop payload = %+v", p)
	}
	epPayload, _ := json.Marshal(shared.ApplySharedEndpointPayload{EndpointID: 33})
	if p := oversizedFailurePayload(store.Command{Type: shared.TypeApplySharedEndpoint, Data: epPayload}); p.EndpointID != 33 {
		t.Fatalf("endpoint payload = %+v", p)
	}
	removeEP, _ := json.Marshal(shared.RemoveSharedEndpointPayload{EndpointID: 44})
	if p := oversizedFailurePayload(store.Command{Type: shared.TypeRemoveSharedEndpoint, Data: removeEP}); p.EndpointID != 44 {
		t.Fatalf("remove endpoint payload = %+v", p)
	}
}
