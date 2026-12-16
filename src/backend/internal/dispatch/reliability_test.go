package dispatch

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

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
