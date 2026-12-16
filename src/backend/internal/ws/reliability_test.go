package ws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/shared"
)

func testAgentConn(h *Hub, serverID int64) *agentConn {
	return &agentConn{
		hub: h, serverID: serverID, sessionID: "session", sessionKind: shared.SessionKindInitial,
		send: make(chan shared.Envelope, 2), done: make(chan struct{}),
		lifecycleAcks: make(map[string]chan struct{}),
	}
}

func TestSendBackpressureDoesNotCloseConnection(t *testing.T) {
	h := NewHub()
	h.sendBackpressureTimeout = 20 * time.Millisecond
	conn := testAgentConn(h, 7)
	h.register(conn)

	if err := h.Send(context.Background(), 7, shared.Envelope{Type: shared.TypeTelemetry}); err != nil {
		t.Fatalf("first Send = %v", err)
	}
	if err := h.Send(context.Background(), 7, shared.Envelope{Type: shared.TypeTelemetry}); err != nil {
		t.Fatalf("second Send = %v", err)
	}
	// 队列容量为 2，第三次必须返回可重试背压错误而非断开连接。
	err := h.Send(context.Background(), 7, shared.Envelope{Type: shared.TypeTelemetry})
	if !errors.Is(err, ErrBackpressure) {
		t.Fatalf("full queue Send error = %v, want ErrBackpressure", err)
	}
	if !h.IsOnline(7) {
		t.Fatal("backpressure must not close the connection")
	}
	select {
	case <-conn.done:
		t.Fatal("backpressure closed connection done channel")
	default:
	}
	<-conn.send
	if err := h.Send(context.Background(), 7, shared.Envelope{Type: shared.TypeTelemetry}); err != nil {
		t.Fatalf("Send after draining = %v", err)
	}
}

func TestSendRejectsOversizedFrameWithoutClosing(t *testing.T) {
	h := NewHub()
	conn := testAgentConn(h, 7)
	h.register(conn)
	err := h.Send(context.Background(), 7, shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry, RequestID: shared.NewMessageID(),
		Data: json.RawMessage(strconv.Quote(strings.Repeat("x", maxMessageBytes+1))),
	})
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized Send error = %v, want ErrFrameTooLarge", err)
	}
	if !h.IsOnline(7) {
		t.Fatal("oversized frame must not close connection")
	}
	if len(conn.send) != 0 {
		t.Fatalf("oversized envelope was enqueued: %d", len(conn.send))
	}
}

func TestBeginDrainParallelClosesAllAndRejectsSend(t *testing.T) {
	h := NewHub()
	conns := []*agentConn{testAgentConn(h, 1), testAgentConn(h, 2), testAgentConn(h, 3)}
	for _, c := range conns {
		h.register(c)
	}
	start := time.Now()
	h.BeginDrain()
	if elapsed := time.Since(start); elapsed > closeControlTimeout {
		t.Fatalf("BeginDrain took %s, want parallel close under %s", elapsed, closeControlTimeout)
	}
	for _, c := range conns {
		select {
		case <-c.done:
		default:
			t.Fatalf("connection %d not closed by BeginDrain", c.serverID)
		}
	}
	if err := h.Send(context.Background(), 1, shared.Envelope{}); !errors.Is(err, ErrDraining) {
		t.Fatalf("Send during drain = %v, want ErrDraining", err)
	}
}

func TestWritePumpDropsOversizedFrameWithoutClosing(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			accepted <- c
		}
	}))
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer := <-accepted
	defer peer.Close()

	h := NewHub()
	c := &agentConn{hub: h, serverID: 7, ws: peer, send: make(chan shared.Envelope, 4), done: make(chan struct{})}
	go c.writePump()
	defer c.close()

	oversized := shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: shared.NewMessageID(),
		Data:      json.RawMessage(strconv.Quote(strings.Repeat("a", maxMessageBytes+128))),
	}
	c.send <- oversized
	smallID := shared.NewMessageID()
	c.send <- shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry, RequestID: smallID, Data: json.RawMessage(`{}`)}

	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	var received shared.Envelope
	if err := client.ReadJSON(&received); err != nil {
		t.Fatalf("read after oversized frame: %v", err)
	}
	if received.RequestID != smallID {
		t.Fatalf("received request_id=%s, want small frame %s (oversized must be dropped)", received.RequestID, smallID)
	}
	// 连接仍存活：再发一帧仍可收到。
	nextID := shared.NewMessageID()
	c.send <- shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry, RequestID: nextID, Data: json.RawMessage(`{}`)}
	if err := client.ReadJSON(&received); err != nil {
		t.Fatalf("connection was closed after oversized frame: %v", err)
	}
	if received.RequestID != nextID {
		t.Fatalf("received request_id=%s, want %s", received.RequestID, nextID)
	}
}

func TestWriteTimeoutForSizeWidensAndCaps(t *testing.T) {
	small := writeTimeoutForSize(1024)
	large := writeTimeoutForSize(1 << 20)
	if small != writeTimeout {
		t.Fatalf("small timeout = %s, want %s", small, writeTimeout)
	}
	if large <= small || large > maxWriteTimeout {
		t.Fatalf("large timeout = %s, must be within (%s, %s]", large, small, maxWriteTimeout)
	}
}

type stubLifecycle struct{ snapshot shared.PanelLifecycleSnapshot }

func (s stubLifecycle) Snapshot() shared.PanelLifecycleSnapshot { return s.snapshot }

func TestHandshake503HeadersDistinguishFaultedAndDraining(t *testing.T) {
	h := NewHub()
	h.Lifecycle = stubLifecycle{snapshot: shared.PanelLifecycleSnapshot{State: shared.PanelStateFaulted}}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/ws", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("faulted status = %d", rec.Code)
	}
	if got := rec.Header().Get(panelStateHeader); got != shared.PanelStateFaulted {
		t.Fatalf("faulted state header = %q", got)
	}

	draining := NewHub()
	draining.mu.Lock()
	draining.draining = true
	draining.mu.Unlock()
	rec = httptest.NewRecorder()
	draining.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/ws", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining status = %d", rec.Code)
	}
	if got := rec.Header().Get(panelStateHeader); got != "draining" {
		t.Fatalf("draining state header = %q", got)
	}
}

func TestHandshakeWithActiveConnectionKeepsOnlineDisplayState(t *testing.T) {
	h := NewHub()
	live := testAgentConn(h, 7)
	live.sessionID = "old"
	h.register(live)

	// 新握手开始：已有活跃连接时不得把展示状态覆盖为 reconnecting。
	h.beginHandshake(7, shared.ConnectionStateReconnecting, "new", shared.SessionKindReconnect)
	if got := h.ConnectionState(7, true); got.State != shared.ConnectionStateOnline || got.SessionID != "old" {
		t.Fatalf("active connection state overwritten: %+v", got)
	}
	// 握手失败：按真实活跃连接恢复 online。
	h.restoreAfterHandshakeFailure(7, true)
	if got := h.ConnectionState(7, true); got.State != shared.ConnectionStateOnline {
		t.Fatalf("failed handshake state = %+v, want online", got)
	}

	// 模拟旧 bug 留下的“在线连接 + reconnecting 展示态”，恢复路径必须纠正回 online。
	h.mu.Lock()
	h.states[7] = ConnectionSnapshot{State: shared.ConnectionStateReconnecting, SessionID: "new", ChangedAt: time.Now().UTC()}
	h.mu.Unlock()
	h.restoreAfterHandshakeFailure(7, true)
	if got := h.ConnectionState(7, true); got.State != shared.ConnectionStateOnline {
		t.Fatalf("restored state = %+v, want online", got)
	}

	// 无活跃连接时握手失败回写 offline，不卡在 reconnecting。
	h.unregister(live)
	h.setConnectionState(7, shared.ConnectionStateReconnecting, "new", shared.SessionKindReconnect)
	h.restoreAfterHandshakeFailure(7, true)
	if got := h.ConnectionState(7, true).State; got != shared.ConnectionStateOffline {
		t.Fatalf("idle failed handshake state = %s, want offline", got)
	}
}

func TestSlowOnConnectDoesNotBlockReadLoopOrDeadline(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	h.pongTimeout = 150 * time.Millisecond
	onConnectEntered := make(chan struct{})
	releaseOnConnect := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOnConnect) }) }
	t.Cleanup(release)
	h.OnConnect = func(int64) {
		close(onConnectEntered)
		<-releaseOnConnect
	}
	handled := make(chan string, 2)
	h.OnMessage = func(_ int64, env shared.Envelope) { handled <- env.RequestID }

	client := dialTestAgent(t, h)
	select {
	case <-onConnectEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("OnConnect was not invoked")
	}
	// OnConnect 重活阻塞期间，读循环仍在运行：Ping 能得到处理并续期读期限。
	time.Sleep(90 * time.Millisecond)
	_ = client.SetWriteDeadline(time.Now().Add(time.Second))
	if err := client.WriteControl(websocket.PingMessage, []byte("keepalive"), time.Now().Add(time.Second)); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	time.Sleep(90 * time.Millisecond)
	release()
	id := shared.NewMessageID()
	writeTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: id, TraceID: id, Data: json.RawMessage(`{}`),
	})
	select {
	case got := <-handled:
		if got != id {
			t.Fatalf("handled id = %s, want %s", got, id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read loop blocked by OnConnect (message not handled)")
	}
}

func TestCleanWebSocketCloseIsNotProtocolError(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	var protocolErrors atomic.Int32
	h.OnProtocolError = func(int64, string, string, string, string) { protocolErrors.Add(1) }
	client := dialTestAgent(t, h)
	if err := client.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseServiceRestart, "agent upgrade"),
		time.Now().Add(time.Second)); err != nil {
		t.Fatalf("send close: %v", err)
	}
	waitForCondition(t, func() bool { return !h.IsOnline(7) })
	time.Sleep(50 * time.Millisecond)
	if got := protocolErrors.Load(); got != 0 {
		t.Fatalf("clean close recorded %d protocol errors", got)
	}
}
