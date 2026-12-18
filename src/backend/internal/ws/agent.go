package ws

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"lattix/backend/internal/nettrust"
	"lattix/shared"
)

const (
	sessionOpenTimeout = 10 * time.Second
	protocolHeader     = "X-Lattix-Protocol"
	panelStateHeader   = "X-Lattix-Panel-State"
	protocolVersion    = "1"
	maxMessageBytes    = MaxMessageBytes
)

var upgrader = websocket.Upgrader{
	// MVP 运行于本地/受信网络（§12）。
	CheckOrigin: func(r *http.Request) bool { return true },
}

// ServeHTTP authenticates the HTTP Upgrade, initializes one application
// session, then registers it for business RPC delivery after session.ready.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.wg.Add(1)
	defer h.wg.Done()
	if h.IsDraining() {
		w.Header().Set(panelStateHeader, "draining")
		writeHandshakeError(w, http.StatusServiceUnavailable, shared.CodeServiceUnavailable, "panel is restarting")
		return
	}
	panelState := h.lifecycleSnapshot()
	if panelState.State == shared.PanelStateFaulted {
		w.Header().Set(panelStateHeader, shared.PanelStateFaulted)
		writeHandshakeError(w, http.StatusServiceUnavailable, shared.CodeServiceUnavailable, "panel is unavailable")
		return
	}
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeHandshakeError(w, http.StatusForbidden, shared.CodeAuthInvalidCredentials, "authentication failed")
		return
	}
	auth, err := h.Auth.AuthenticateToken(r.Context(), token)
	if err != nil {
		if errors.Is(err, ErrAuthentication) {
			writeHandshakeError(w, http.StatusForbidden, shared.CodeAuthInvalidCredentials, "authentication failed")
		} else {
			log.Printf("ws auth unavailable from %s: %v", r.RemoteAddr, err)
			writeHandshakeError(w, http.StatusServiceUnavailable, shared.CodeServiceUnavailable, "panel is unavailable")
		}
		return
	}
	sessionKind := shared.SessionKindInitial
	connectionState := shared.ConnectionStateConnecting
	if auth.Reconnect {
		sessionKind = shared.SessionKindReconnect
		connectionState = shared.ConnectionStateReconnecting
	}
	sessionID := shared.NewMessageID()
	h.beginHandshake(auth.ServerID, connectionState, sessionID, sessionKind)
	// 能力协商通过握手 HTTP 头完成：旧版对端忽略未知头（能力集为空），
	// 新 Agent 只在收到本面板响应头后才启用分片发送；旧 Agent 未声明能力时
	// 面板维持 1MiB 单帧发送与读上限，实现双向 100% 兼容。
	// 接收端始终具备 ChunkAssembler：即使反向代理单向剥离了对端能力头，已认证
	// 连接发来的合法 frame.chunk 仍会被安全重组（受 16MiB/并发/超时缓冲护栏保护），
	// 避免单向剥离造成断连重连死循环。
	agentCapabilities := shared.ParseCapabilities(r.Header.Get(shared.CapabilitiesHeader))
	auth.Capabilities = agentCapabilities
	responseHeaders := http.Header{}
	responseHeaders.Set(protocolHeader, protocolVersion)
	responseHeaders.Set(shared.CapabilitiesHeader, shared.FormatCapabilities(
		shared.CapabilityFrameChunkV1, shared.CapabilityDeviceCredentialsV1))
	conn, err := upgrader.Upgrade(w, r, responseHeaders)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		h.restoreAfterHandshakeFailure(auth.ServerID, auth.Reconnect)
		return
	}
	if agentCapabilities.SupportsFrameChunk() {
		conn.SetReadLimit(shared.MaxChunkedMessageBytes)
	} else {
		conn.SetReadLimit(maxMessageBytes)
	}
	// 读取实例配置到局部变量后再启动 janitor，避免 goroutine 与配置写入并发。
	h.mu.RLock()
	assemblerOptions := h.chunkAssemblerOptions
	gcInterval := h.chunkGCInterval
	h.mu.RUnlock()
	if gcInterval <= 0 {
		gcInterval = shared.ChunkGCInterval
	}
	assembler := shared.NewChunkAssembler(assemblerOptions)
	gcStop := make(chan struct{})
	gcDone := make(chan struct{})
	defer func() {
		close(gcStop)
		<-gcDone
		assembler.Reset()
	}()
	go func(interval time.Duration) {
		defer close(gcDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				assembler.GCExpired()
			case <-gcStop:
				return
			}
		}
	}(gcInterval)
	if h.OnUpgrade != nil {
		h.OnUpgrade(r)
	}

	registered := false
	defer func() {
		if !registered {
			// 握手失败按当前真实连接恢复展示状态（有活跃连接恢复 online，否则 offline），
			// 绝不把显示状态卡在 reconnecting。
			h.restoreAfterHandshakeFailure(auth.ServerID, auth.Reconnect)
		}
	}()

	// The first application frame opens the authenticated session.
	conn.SetReadDeadline(time.Now().Add(sessionOpenTimeout))
	var open shared.Envelope
	if err := readEnvelopeChunked(conn, assembler, true, &open); err != nil ||
		open.Kind != shared.KindRequest || open.Type != shared.TypeSessionOpen {
		log.Printf("ws: first frame is not session.open: %v", err)
		h.protocolError(auth.ServerID, open, "first frame must be agent.session.open")
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4002, "invalid protocol message"), time.Now().Add(writeTimeout))
		conn.Close()
		return
	}
	conn.SetReadDeadline(time.Time{})

	// Agent 主动发送 Ping；Panel 原样 Pong，并以收到的控制帧续期读超时。
	conn.SetReadDeadline(time.Now().Add(h.pongTimeout))
	conn.SetPingHandler(func(data string) error {
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeTimeout))
		if err != nil {
			return err
		}
		conn.SetReadDeadline(time.Now().Add(h.pongTimeout))
		return nil
	})

	var payload shared.SessionOpenPayload
	if err := strictUnmarshal(open.Data, &payload); err != nil || payload.ProtocolVersion != 1 {
		log.Printf("ws: bad session.open data: %v", err)
		h.protocolError(auth.ServerID, open, "invalid agent.session.open data")
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4002, "invalid session data"), time.Now().Add(writeTimeout))
		conn.Close()
		return
	}
	remoteHost := clientIP(r)
	openResult, err := h.Auth.OpenSession(r.Context(), auth, payload, remoteHost)
	if err != nil {
		log.Printf("ws: open session failed from %s: %v", r.RemoteAddr, err)
		conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1013, "session unavailable"))
		conn.Close()
		return
	}

	c := &agentConn{
		hub:           h,
		serverID:      auth.ServerID,
		sessionID:     sessionID,
		sessionKind:   sessionKind,
		ws:            conn,
		send:          make(chan shared.Envelope, sendBuffer),
		inbound:       make(chan shared.Envelope, inboundBuffer),
		done:          make(chan struct{}),
		lifecycleAcks: make(map[string]chan struct{}),
		capabilities:  agentCapabilities,
		chunks:        assembler,
	}
	go c.writePump()
	go c.handlerPump()

	result := shared.SessionOpenResult{
		ServerID: auth.ServerID, SessionID: sessionID, SessionKind: sessionKind,
		IssuedToken: openResult.IssuedToken, CredentialExchangeID: openResult.ExchangeID,
		PanelState: panelState,
	}
	c.send <- shared.Envelope{
		Kind:      shared.KindResponse,
		Type:      shared.TypeSessionOpen,
		RequestID: open.RequestID,
		TraceID:   open.TraceID,
		Code:      shared.CodeOK,
		Data:      mustJSON(result),
	}

	// Only credential.commit and session.ready are accepted before registration.
	for !registered {
		var env shared.Envelope
		if err := readEnvelopeChunked(conn, assembler, true, &env); err != nil {
			c.close()
			return
		}
		conn.SetReadDeadline(time.Now().Add(h.pongTimeout))
		if env.Kind != shared.KindRequest {
			replyDirect(c, env, shared.CodeUnsupportedAction, "session is not ready", nil)
			continue
		}
		switch env.Type {
		case shared.TypeCredentialCommit:
			var commit shared.CredentialCommitPayload
			if err := strictUnmarshal(env.Data, &commit); err != nil || commit.ExchangeID == "" {
				replyDirect(c, env, shared.CodeInvalidArgument, "invalid credential commit", nil)
				continue
			}
			if err := h.Auth.CommitCredential(r.Context(), auth.ServerID, commit.ExchangeID); err != nil {
				replyDirect(c, env, shared.CodeConflict, err.Error(), nil)
				continue
			}
			replyDirect(c, env, shared.CodeOK, "", struct{}{})
		case shared.TypeSessionReady:
			var ready shared.SessionReadyPayload
			if err := strictUnmarshal(env.Data, &ready); err != nil || ready.SessionID != sessionID {
				replyDirect(c, env, shared.CodeInvalidArgument, "invalid session ready", nil)
				continue
			}
			current := h.lifecycleSnapshot()
			if ready.Lifecycle != current.Version() {
				replyDirect(c, env, shared.CodeConflict, "lifecycle changed", current)
				continue
			}
			replyDirect(c, env, shared.CodeOK, "", struct{}{})
			registered = true
		default:
			replyDirect(c, env, shared.CodeUnsupportedAction, "session is not ready", nil)
		}
	}

	becameOnline, accepted := h.register(c)
	if !accepted {
		c.closeWithCode(websocket.CloseServiceRestart, "service restart")
		return
	}
	log.Printf("agent connected: server=%d session=%s kind=%s addr=%s xray=%s",
		auth.ServerID, sessionID, sessionKind, r.RemoteAddr, payload.XrayVersion)

	// 触发离线命令补发（§2）：OnConnect 可能包含落库/全量补发等重活，放到
	// 后台 goroutine 执行，避免阻塞握手登记后的读循环启动与读超时续期（A1/A4）。
	if h.OnConnect != nil {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.OnConnect(auth.ServerID)
		}()
	}
	h.notifyConnectionEstablished(auth.ServerID, becameOnline, auth.Reconnect)

	// 进入读循环前刷新读期限，确保注册/回调耗时不计入首个读超时窗口（A1/A4）。
	conn.SetReadDeadline(time.Now().Add(h.pongTimeout))

	// 读循环：读取、续期、投递业务信封直到断开；处理在 handlerPump。
	defer func() {
		h.unregister(c)
		c.close()
		if !h.IsDraining() {
			log.Printf("agent disconnected: server=%d", auth.ServerID)
		}
	}()
	for {
		var env shared.Envelope
		if err := readEnvelopeChunked(conn, assembler, true, &env); err != nil {
			if isCleanWebSocketClose(err) {
				log.Printf("ws: server %d closed connection cleanly: %v", auth.ServerID, err)
				return
			}
			log.Printf("ws: server %d invalid message: %v", auth.ServerID, err)
			h.protocolError(auth.ServerID, env, "invalid protocol message")
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(4002, "invalid protocol message"), time.Now().Add(writeTimeout))
			return
		}
		conn.SetReadDeadline(time.Now().Add(h.pongTimeout)) // 任何消息到达即续期
		if env.Kind == shared.KindResponse && env.Type == shared.TypeLifecycleChanged &&
			env.Code == shared.CodeOK && c.resolveLifecycleAck(env.RequestID) {
			continue
		}
		if env.Kind == shared.KindEvent && env.Type == shared.TypeAgentLifecycleChanged {
			h.acceptAgentLifecycle(c, env)
			continue
		}
		// 业务信封只投递到处理队列，由 handlerPump 顺序消费（回执落库等慢处理
		// 不阻塞读取与续期）；队列满按慢连接策略断开（同 Send，重连后补发）。
		select {
		case c.inbound <- env:
		case <-c.done:
			return
		default:
			log.Printf("ws: server %d inbound buffer full, closing connection", auth.ServerID)
			c.close()
			return
		}
	}
}

// isCleanWebSocketClose 报告错误是否为 Agent 优雅关闭（Normal/GoingAway/ServiceRestart）。
// 这些关闭属于可预期的计划内断开，不应记作 invalid protocol message。
func isCleanWebSocketClose(err error) bool {
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) {
		return false
	}
	switch closeErr.Code {
	case websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseServiceRestart:
		return true
	default:
		return false
	}
}

func disconnectedState(reconnect bool) string {
	if reconnect {
		return shared.ConnectionStateOffline
	}
	return shared.ConnectionStateNeverConnected
}

func (h *Hub) lifecycleSnapshot() shared.PanelLifecycleSnapshot {
	if h.Lifecycle == nil {
		return shared.PanelLifecycleSnapshot{State: shared.PanelStateActive}
	}
	return h.Lifecycle.Snapshot()
}

func bearerToken(value string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(value, prefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(value, prefix))
	return token, token != ""
}

func writeHandshakeError(w http.ResponseWriter, status int, code, message string) {
	id := shared.NewMessageID()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(protocolHeader, protocolVersion)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(shared.Envelope{
		Kind: shared.KindResponse, Type: shared.TypeSessionOpen,
		RequestID: id, TraceID: id, Code: code, Message: message,
		Data: json.RawMessage(`{}`),
	})
}

func replyDirect(c *agentConn, request shared.Envelope, code, message string, data any) {
	if data == nil {
		data = struct{}{}
	}
	c.send <- shared.Envelope{
		Kind: shared.KindResponse, Type: request.Type,
		RequestID: request.RequestID, TraceID: request.TraceID,
		Code: code, Message: message, Data: mustJSON(data),
	}
}

func (h *Hub) protocolError(serverID int64, env shared.Envelope, message string) {
	if h.OnProtocolError == nil {
		return
	}
	requestID := env.RequestID
	if !shared.ValidMessageID(requestID) {
		requestID = shared.NewMessageID()
	}
	traceID := env.TraceID
	if !shared.ValidMessageID(traceID) {
		traceID = requestID
	}
	h.OnProtocolError(serverID, requestID, traceID, env.Type, message)
}

func readEnvelope(conn *websocket.Conn, target *shared.Envelope) error {
	return readEnvelopeChunked(conn, nil, false, target)
}

// readEnvelopeChunked 读取并重组下一条完整业务信封：普通文本帧走原有严格解码；
// 分片帧交给连接自带的 ChunkAssembler 重组（接收端不依赖对端能力头，兼容反向
// 代理单向剥离头；allowChunk 仅保留签名兼容，assembler 非空即安全接收），
// 收齐且校验通过后把原始 JSON 字节送入同一信封校验流程，上层业务完全无感。
func readEnvelopeChunked(conn *websocket.Conn, assembler *shared.ChunkAssembler, allowChunk bool, target *shared.Envelope) error {
	_ = allowChunk
	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if messageType != websocket.TextMessage {
			return errors.New("message must be a JSON text frame")
		}
		if shared.IsFrameChunk(data) {
			if assembler == nil {
				return errors.New("frame.chunk received without chunk assembler")
			}
			chunk, chunkData, err := shared.DecodeFrameChunkWithData(data)
			if err != nil {
				return err
			}
			assembled, complete, err := assembler.AcceptDecoded(chunk, chunkData)
			if err != nil {
				return err
			}
			if !complete {
				continue
			}
			data = assembled
		}
		if err := strictUnmarshal(data, target); err != nil {
			return err
		}
		return target.Validate()
	}
}

func strictUnmarshal(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

// 确保 Hub 满足 http.Handler。
var _ http.Handler = (*Hub)(nil)

// clientIP 取 WS 对端 IP（自动学习公网地址的依据，§9）。对端为可信反代
// （回环、内建内网/容器网段，或 trusted_proxies 追加网段）时解析
// X-Forwarded-For 的真实客户端；公网对端直连不信任该头，防止伪造。判定统一在 nettrust。
func clientIP(r *http.Request) string {
	return nettrust.Default.ClientIP(r)
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
