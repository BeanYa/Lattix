package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

type hubTestAuthenticator struct {
	serverID  int64
	reconnect bool
}

func (a hubTestAuthenticator) AuthenticateToken(context.Context, string) (ws.AuthResult, error) {
	return ws.AuthResult{ServerID: a.serverID, Reconnect: a.reconnect}, nil
}

func (a hubTestAuthenticator) OpenSession(context.Context, ws.AuthResult, shared.SessionOpenPayload, string) (ws.OpenSessionResult, error) {
	return ws.OpenSessionResult{}, nil
}

func (a hubTestAuthenticator) CommitCredential(context.Context, int64, string) error {
	return nil
}

func setupLargeApplyNodeCommand(t *testing.T) (st *store.Store, serverID, nodeID, commandID int64) {
	t.Helper()
	ctx := context.Background()
	var err error
	st, err = store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	serverID, err = st.CreateServer(ctx, store.ServerDraft{
		Alias: "large-b1", Address: "large-b1.test", BootstrapToken: "token-large-b1",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err = st.InsertNode(ctx, "large-b1-node", serverID, shared.ProtocolVLESS, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeApplying(ctx, nodeID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(shared.ApplyNodePayload{
		NodeID: nodeID,
		Config: shared.VirtualConfig{
			Protocol: shared.ProtocolVLESS,
			Template: json.RawMessage(`{"padding":"` + strings.Repeat("x", 2<<20+4096) + `"}`),
		},
		UserUUIDs: []string{"user-uuid-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < 2<<20 {
		t.Fatalf("test payload = %d bytes, want >= 2MiB", len(payload))
	}
	requestID, traceID := shared.NewMessageID(), shared.NewMessageID()
	commandID, err = st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeApplyNode, payload)
	if err != nil {
		t.Fatal(err)
	}
	return st, serverID, nodeID, commandID
}

func waitHubOnline(t *testing.T, hub *ws.Hub, serverID int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hub.IsOnline(serverID) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("hub connection did not become online")
}

func writeHubTestEnvelope(t *testing.T, client *websocket.Conn, env shared.Envelope) {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	_ = client.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := client.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("write envelope: %v", err)
	}
}

func readHubTestEnvelope(t *testing.T, client *websocket.Conn) shared.Envelope {
	t.Helper()
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("read envelope: %v", err)
	}
	var env shared.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return env
}

func openHubHandshake(t *testing.T, client *websocket.Conn) shared.SessionOpenResult {
	t.Helper()
	id := shared.NewMessageID()
	writeHubTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeSessionOpen,
		RequestID: id, TraceID: id,
		Data: marshalMessageData(shared.SessionOpenPayload{ProtocolVersion: 1}),
	})
	resp := readHubTestEnvelope(t, client)
	if resp.Kind != shared.KindResponse || resp.Type != shared.TypeSessionOpen || resp.Code != shared.CodeOK {
		t.Fatalf("session.open response = %+v", resp)
	}
	var result shared.SessionOpenResult
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		t.Fatalf("session.open result: %v", err)
	}
	return result
}

func readyHubHandshake(t *testing.T, client *websocket.Conn, sessionID string) {
	t.Helper()
	id := shared.NewMessageID()
	writeHubTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeSessionReady,
		RequestID: id, TraceID: id,
		Data: marshalMessageData(shared.SessionReadyPayload{SessionID: sessionID}),
	})
	resp := readHubTestEnvelope(t, client)
	if resp.Code != shared.CodeOK {
		t.Fatalf("session.ready response = %+v", resp)
	}
}

func dialHubTestClient(t *testing.T, server *httptest.Server, capability string) *websocket.Conn {
	t.Helper()
	header := http.Header{"Authorization": []string{"Bearer test-token"}}
	if capability != "" {
		header.Set(shared.CapabilitiesHeader, capability)
	}
	client, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if err != nil {
		t.Fatalf("dial hub test client: %v", err)
	}
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func readHubChunkedEnvelope(t *testing.T, client *websocket.Conn) shared.Envelope {
	t.Helper()
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = client.SetReadDeadline(deadline)
		messageType, raw, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read chunked envelope: %v", err)
		}
		if messageType != websocket.TextMessage {
			t.Fatalf("message type = %d, want text", messageType)
		}
		if len(raw) > ws.MaxMessageBytes {
			t.Fatalf("wire frame = %d bytes, want <= 1MiB", len(raw))
		}
		if shared.IsFrameChunk(raw) {
			chunk, data, err := shared.DecodeFrameChunkWithData(raw)
			if err != nil {
				t.Fatalf("decode chunk: %v", err)
			}
			assembled, complete, err := assembler.AcceptDecoded(chunk, data)
			if err != nil {
				t.Fatalf("accept chunk: %v", err)
			}
			if !complete {
				continue
			}
			var env shared.Envelope
			if err := json.Unmarshal(assembled, &env); err != nil {
				t.Fatalf("decode reassembled envelope: %v", err)
			}
			return env
		}
		var env shared.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		return env
	}
}

func TestDispatcherLargeCommandStaysQueuedWhileOfflineReconnectingOrDraining(t *testing.T) {
	ctx := context.Background()

	t.Run("offline then chunk-capable reconnect sends command", func(t *testing.T) {
		st, serverID, nodeID, commandID := setupLargeApplyNodeCommand(t)
		hub := ws.NewHub()
		hub.Auth = hubTestAuthenticator{serverID: serverID}
		d := New(st, hub, Options{}, Events{})
		server := httptest.NewServer(hub)
		t.Cleanup(server.Close)

		// 服务器离线：大命令不能被误判为旧版 1MiB 超限，必须保持 queued 待重连。
		d.Flush(ctx, serverID)
		command, err := st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusQueued {
			t.Fatalf("offline command status = %s error=%q, want queued", command.Status, command.Error)
		}
		node, err := st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusApplying {
			t.Fatalf("offline node status = %s, want applying", node.Status)
		}
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("offline in-flight slots = %d, want 0", got)
		}

		client := dialHubTestClient(t, server, shared.FormatCapabilities(shared.CapabilityFrameChunkV1))
		opened := openHubHandshake(t, client)
		readyHubHandshake(t, client, opened.SessionID)
		waitHubOnline(t, hub, serverID)
		if !hub.SupportsFrameChunk(serverID) {
			t.Fatal("reconnected chunk-capable agent was not detected")
		}

		d.Flush(ctx, serverID)
		command, err = st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusSent {
			t.Fatalf("command after reconnect status = %s error=%q, want sent", command.Status, command.Error)
		}
		node, err = st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusApplying {
			t.Fatalf("node after reconnect = %s, want applying", node.Status)
		}
		got := readHubChunkedEnvelope(t, client)
		if got.Type != shared.TypeApplyNode || got.RequestID != command.RequestID {
			t.Fatalf("delivered envelope = type:%s request:%s, want apply_node/%s", got.Type, got.RequestID, command.RequestID)
		}
		if len(got.Data) < 2<<20 {
			t.Fatalf("delivered apply_node data = %d bytes, want >= 2MiB", len(got.Data))
		}
	})

	t.Run("reconnecting handshake incomplete then ready sends command", func(t *testing.T) {
		st, serverID, nodeID, commandID := setupLargeApplyNodeCommand(t)
		hub := ws.NewHub()
		hub.Auth = hubTestAuthenticator{serverID: serverID, reconnect: true}
		d := New(st, hub, Options{}, Events{})
		server := httptest.NewServer(hub)
		t.Cleanup(server.Close)

		client := dialHubTestClient(t, server, shared.FormatCapabilities(shared.CapabilityFrameChunkV1))
		opened := openHubHandshake(t, client)
		// 重连握手尚未 session.ready：连接未登记在线，大命令必须保持 queued。
		if hub.IsOnline(serverID) {
			t.Fatal("hub registered connection before session.ready")
		}
		d.Flush(ctx, serverID)
		command, err := st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusQueued {
			t.Fatalf("handshake-incomplete command status = %s error=%q, want queued", command.Status, command.Error)
		}
		node, err := st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusApplying {
			t.Fatalf("handshake-incomplete node status = %s, want applying", node.Status)
		}

		readyHubHandshake(t, client, opened.SessionID)
		waitHubOnline(t, hub, serverID)
		if !hub.SupportsFrameChunk(serverID) {
			t.Fatal("chunk-capable reconnect not detected after session.ready")
		}
		d.Flush(ctx, serverID)
		command, err = st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusSent {
			t.Fatalf("command after ready status = %s error=%q, want sent", command.Status, command.Error)
		}
		node, err = st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusApplying {
			t.Fatalf("node after ready = %s, want applying", node.Status)
		}
		got := readHubChunkedEnvelope(t, client)
		if got.Type != shared.TypeApplyNode || got.RequestID != command.RequestID {
			t.Fatalf("delivered envelope = type:%s request:%s", got.Type, got.RequestID)
		}
	})

	t.Run("draining keeps command queued", func(t *testing.T) {
		st, serverID, nodeID, commandID := setupLargeApplyNodeCommand(t)
		hub := ws.NewHub()
		hub.Auth = hubTestAuthenticator{serverID: serverID}
		hub.BeginDrain()
		d := New(st, hub, Options{}, Events{})
		d.Flush(ctx, serverID)
		command, err := st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusQueued {
			t.Fatalf("draining command status = %s error=%q, want queued", command.Status, command.Error)
		}
		node, err := st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusApplying {
			t.Fatalf("draining node status = %s, want applying", node.Status)
		}
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("draining in-flight slots = %d, want 0", got)
		}
	})

	t.Run("legacy connected agent still fails oversized command", func(t *testing.T) {
		st, serverID, nodeID, commandID := setupLargeApplyNodeCommand(t)
		hub := ws.NewHub()
		hub.Auth = hubTestAuthenticator{serverID: serverID}
		d := New(st, hub, Options{}, Events{})
		server := httptest.NewServer(hub)
		t.Cleanup(server.Close)

		client := dialHubTestClient(t, server, "")
		opened := openHubHandshake(t, client)
		readyHubHandshake(t, client, opened.SessionID)
		waitHubOnline(t, hub, serverID)
		if hub.SupportsFrameChunk(serverID) {
			t.Fatal("legacy agent must not negotiate frame_chunk_v1")
		}
		d.Flush(ctx, serverID)
		command, err := st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
		if command.Status != store.CommandStatusFailed || !strings.Contains(command.Error, "frame too large") {
			t.Fatalf("legacy oversized command = status:%s error:%q, want failed frame too large", command.Status, command.Error)
		}
		node, err := st.NodeByID(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.Status != store.NodeStatusFailed || !strings.Contains(node.Error, "frame too large") {
			t.Fatalf("legacy oversized node = %+v, want failed frame too large", node)
		}
		if got := d.inFlightCount(serverID); got != 0 {
			t.Fatalf("legacy oversized leaked in-flight slot: %d", got)
		}
	})
}
