package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/shared"
)

func dialChunkTestAgent(t *testing.T, h *Hub, capabilities string) (*websocket.Conn, string) {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	header := http.Header{"Authorization": []string{"Bearer test-token"}}
	if capabilities != "" {
		header.Set(shared.CapabilitiesHeader, capabilities)
	}
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	client, response, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	capabilityHeader := ""
	if response != nil {
		capabilityHeader = response.Header.Get(shared.CapabilitiesHeader)
		if response.Body != nil {
			_ = response.Body.Close()
		}
	}
	t.Cleanup(func() { _ = client.Close() })

	openID := shared.NewMessageID()
	writeTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeSessionOpen,
		RequestID: openID, TraceID: openID,
		Data: mustJSON(shared.SessionOpenPayload{ProtocolVersion: 1}),
	})
	var openResponse shared.Envelope
	readTestEnvelope(t, client, &openResponse)
	if openResponse.Code != shared.CodeOK {
		t.Fatalf("session.open code = %s", openResponse.Code)
	}
	var result shared.SessionOpenResult
	if err := json.Unmarshal(openResponse.Data, &result); err != nil {
		t.Fatalf("session.open result: %v", err)
	}

	readyID := shared.NewMessageID()
	writeTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeSessionReady,
		RequestID: readyID, TraceID: readyID,
		Data: mustJSON(shared.SessionReadyPayload{SessionID: result.SessionID}),
	})
	var readyResponse shared.Envelope
	readTestEnvelope(t, client, &readyResponse)
	if readyResponse.Code != shared.CodeOK {
		t.Fatalf("session.ready code = %s", readyResponse.Code)
	}
	waitForCondition(t, func() bool { return h.IsOnline(7) })
	id := shared.NewMessageID()
	writeTestEnvelope(t, client, shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeAgentLifecycleChanged,
		RequestID: id, TraceID: id, Data: json.RawMessage(`{"state":"online"}`),
	})
	waitForCondition(t, func() bool { return h.ConnectionState(7, true).State == shared.ConnectionStateOnline })
	return client, capabilityHeader
}

func writeRawTextFrame(t *testing.T, client *websocket.Conn, raw []byte) error {
	t.Helper()
	_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return client.WriteMessage(websocket.TextMessage, raw)
}

// readReassembledEnvelope 用 ChunkAssembler 读取客户端收到的下一条完整消息，
// 返回原始线上 JSON 字节、是否经过分片以及分片帧数量。
func readReassembledEnvelope(t *testing.T, client *websocket.Conn, assembler *shared.ChunkAssembler) (raw []byte, chunkFrames int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := client.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		messageType, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		if messageType != websocket.TextMessage {
			t.Fatalf("message type = %d, want text", messageType)
		}
		if len(data) > maxMessageBytes {
			t.Fatalf("wire frame size = %d, want <= 1MiB", len(data))
		}
		if !shared.IsFrameChunk(data) {
			return data, chunkFrames
		}
		chunk, err := shared.DecodeFrameChunk(data)
		if err != nil {
			t.Fatalf("decode frame.chunk: %v", err)
		}
		chunkFrames++
		assembled, complete, err := assembler.Accept(chunk)
		if err != nil {
			t.Fatalf("accept frame.chunk: %v", err)
		}
		if complete {
			return assembled, chunkFrames
		}
	}
}

func panelAssembler(h *Hub, serverID int64) *shared.ChunkAssembler {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if c := h.conns[serverID]; c != nil {
		return c.chunks
	}
	return nil
}

func largeTemplateJSON(size int) json.RawMessage {
	return json.RawMessage(`{"padding":"` + strings.Repeat("x", size) + `"}`)
}

func TestPanelChunkCapabilityNegotiationAndLargeCommandRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		env  func() shared.Envelope
	}{
		{
			name: "xray.rebuild",
			env: func() shared.Envelope {
				id := shared.NewMessageID()
				payload := shared.RebuildXrayPayload{
					Nodes: []shared.ApplyNodePayload{{
						NodeID: 7,
						Config: shared.VirtualConfig{
							Protocol: shared.ProtocolVLESS,
							Template: largeTemplateJSON(2<<20 + 4096),
						},
						UserUUIDs: []string{"user-uuid-1", "user-uuid-2"},
					}},
					ExpectedInboundTags: []string{"node_7"},
				}
				return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeRebuildXray,
					RequestID: id, TraceID: id, Data: mustJSON(payload)}
			},
		},
		{
			name: "node.apply",
			env: func() shared.Envelope {
				id := shared.NewMessageID()
				payload := shared.ApplyNodePayload{
					NodeID: 8,
					Config: shared.VirtualConfig{
						Protocol: shared.ProtocolVMess,
						Template: largeTemplateJSON(2<<20 + 8192),
					},
					UserUUIDs: []string{"user-uuid-3"},
				}
				return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplyNode,
					RequestID: id, TraceID: id, Data: mustJSON(payload)}
			},
		},
		{
			name: "shared-endpoint.apply",
			env: func() shared.Envelope {
				id := shared.NewMessageID()
				payload := shared.ApplySharedEndpointPayload{
					EndpointID: 9,
					Config: shared.VirtualConfig{
						Protocol: shared.ProtocolVLESS,
						Template: largeTemplateJSON(2<<20 + 1024),
					},
					Clients: []shared.ClientCredential{{ID: "c1", Email: "access:1"}},
					Routes:  []shared.SharedEndpointRoute{{ChainID: 3, Users: []string{"u1"}}},
				}
				return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplySharedEndpoint,
					RequestID: id, TraceID: id, Data: mustJSON(payload)}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub()
			h.Auth = stubAuthenticator{}
			client, capabilityHeader := dialChunkTestAgent(t, h, shared.FormatCapabilities(shared.CapabilityFrameChunkV1))
			if !shared.ParseCapabilities(capabilityHeader).SupportsFrameChunk() {
				t.Fatalf("panel handshake response capabilities = %q, want frame_chunk_v1", capabilityHeader)
			}
			if !h.SupportsFrameChunk(7) {
				t.Fatal("hub did not record negotiated frame_chunk_v1 capability")
			}
			env := tc.env()
			orig, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			if len(orig) < 2<<20 {
				t.Fatalf("test payload = %d bytes, want >= 2MiB", len(orig))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := h.Send(ctx, 7, env); err != nil {
				t.Fatalf("Send large %s command: %v", env.Type, err)
			}
			assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
			assembled, chunkFrames := readReassembledEnvelope(t, client, assembler)
			if chunkFrames < 2 {
				t.Fatalf("chunk frames = %d, want >= 2 for %d-byte message", chunkFrames, len(orig))
			}
			if !bytes.Equal(assembled, orig) {
				t.Fatalf("reassembled %s envelope differs: got %d bytes, want %d", env.Type, len(assembled), len(orig))
			}
			var got shared.Envelope
			if err := json.Unmarshal(assembled, &got); err != nil {
				t.Fatalf("unmarshal reassembled envelope: %v", err)
			}
			if err := got.Validate(); err != nil {
				t.Fatalf("reassembled envelope invalid: %v", err)
			}
			if got.Type != env.Type || got.RequestID != env.RequestID || len(got.Data) < 2<<20 {
				t.Fatalf("reassembled envelope mismatch: type=%s request=%s data=%d", got.Type, got.RequestID, len(got.Data))
			}
			assemblerOnServer := panelAssembler(h, 7)
			if assemblerOnServer == nil {
				t.Fatal("panel connection assembler missing")
			}
			if messages, buffered := assemblerOnServer.Pending(); messages != 0 || buffered != 0 {
				t.Fatalf("panel assembler pending after complete = %d/%d", messages, buffered)
			}
			// 小消息在协商分片后仍走单帧（低于 512KiB 阈值）。
			smallID := shared.NewMessageID()
			small := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplyNode,
				RequestID: smallID, TraceID: smallID, Data: json.RawMessage(`{}`)}
			if err := h.Send(ctx, 7, small); err != nil {
				t.Fatalf("Send small: %v", err)
			}
			rawSmall, smallChunks := readReassembledEnvelope(t, client, assembler)
			if smallChunks != 0 {
				t.Fatalf("small frame was chunked: chunks=%d", smallChunks)
			}
			var gotSmall shared.Envelope
			if err := json.Unmarshal(rawSmall, &gotSmall); err != nil || gotSmall.RequestID != smallID {
				t.Fatalf("small frame = %s err=%v", rawSmall, err)
			}
		})
	}
}

func TestPanelLegacyPeerKeepsSingleFrameAnd1MiBLimit(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	client, _ := dialChunkTestAgent(t, h, "")
	if h.SupportsFrameChunk(7) {
		t.Fatal("legacy peer must not negotiate frame_chunk_v1")
	}
	// 超过 1MiB：旧版对端仍安全拒绝且不断开连接。
	bigID := shared.NewMessageID()
	big := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeRebuildXray,
		RequestID: bigID, TraceID: bigID,
		Data: json.RawMessage(`"` + strings.Repeat("a", maxMessageBytes+64) + `"`)}
	if err := h.Send(context.Background(), 7, big); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("legacy oversized Send error = %v, want ErrFrameTooLarge", err)
	}
	if !h.IsOnline(7) {
		t.Fatal("legacy oversized Send closed connection")
	}
	// 512KiB–1MiB 的消息对旧版对端也保持单帧发送，不生成 frame.chunk。
	midID := shared.NewMessageID()
	mid := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: midID, TraceID: midID,
		Data: json.RawMessage(`"` + strings.Repeat("b", 600<<10) + `"`)}
	if err := h.Send(context.Background(), 7, mid); err != nil {
		t.Fatalf("legacy mid-size Send: %v", err)
	}
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	raw, chunks := readReassembledEnvelope(t, client, assembler)
	if chunks != 0 {
		t.Fatalf("legacy peer received chunk frames: %d", chunks)
	}
	if len(raw) <= shared.FrameChunkThreshold || len(raw) > maxMessageBytes {
		t.Fatalf("legacy mid-size frame = %d bytes", len(raw))
	}
	var got shared.Envelope
	if err := json.Unmarshal(raw, &got); err != nil || got.RequestID != midID {
		t.Fatalf("legacy mid-size frame = %s err=%v", raw, err)
	}
	// 小帧保持正常收发。
	smallID := shared.NewMessageID()
	small := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: smallID, TraceID: smallID, Data: json.RawMessage(`{}`)}
	if err := h.Send(context.Background(), 7, small); err != nil {
		t.Fatalf("legacy small Send: %v", err)
	}
	raw, chunks = readReassembledEnvelope(t, client, assembler)
	if chunks != 0 {
		t.Fatalf("legacy small frame chunked: %d", chunks)
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.RequestID != smallID {
		t.Fatalf("legacy small frame = %s err=%v", raw, err)
	}
}

func TestPanelReceivesChunkedFramesFromAgentAndReassembles(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	gotCh := make(chan shared.Envelope, 1)
	h.OnMessage = func(_ int64, env shared.Envelope) { gotCh <- env }
	client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
	if !h.SupportsFrameChunk(7) {
		t.Fatal("capability not recorded from request header")
	}
	id := shared.NewMessageID()
	env := shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: id, TraceID: id,
		Data: json.RawMessage(`"` + strings.Repeat("t", 2<<20+777) + `"`),
	}
	orig, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := shared.EncodeFrameChunks(orig)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want >= 2", len(chunks))
	}
	for _, chunk := range chunks {
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatalf("write chunk frame: %v", err)
		}
	}
	select {
	case got := <-gotCh:
		if got.Type != env.Type || got.RequestID != env.RequestID {
			t.Fatalf("reassembled envelope = %+v", got)
		}
		if len(got.Data) != len(env.Data) || string(got.Data) != string(env.Data) {
			t.Fatalf("reassembled data mismatch: got %d bytes, want %d", len(got.Data), len(env.Data))
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("reassembled envelope invalid: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("panel did not deliver reassembled envelope")
	}
	if assemblerOnServer := panelAssembler(h, 7); assemblerOnServer != nil {
		if messages, buffered := assemblerOnServer.Pending(); messages != 0 || buffered != 0 {
			t.Fatalf("assembler pending after delivery = %d/%d", messages, buffered)
		}
	}
}

func TestPanelOutboundRejectsOver16MiBAndKeepsConnection(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
	tooBig := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(),
		Data: json.RawMessage(`"` + strings.Repeat("z", shared.MaxChunkedMessageBytes+64) + `"`),
	}
	err := h.Send(context.Background(), 7, tooBig)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("Send >16MiB error = %v, want ErrFrameTooLarge", err)
	}
	if !strings.Contains(err.Error(), "16777216") {
		t.Fatalf("error missing negotiated 16MiB limit: %v", err)
	}
	if !h.IsOnline(7) {
		t.Fatal("rejecting >16MiB frame must not close connection")
	}
	// 连接仍可正常发送小帧，且没有残留半截分片。
	smallID := shared.NewMessageID()
	small := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplyNode,
		RequestID: smallID, TraceID: smallID, Data: json.RawMessage(`{}`)}
	if err := h.Send(context.Background(), 7, small); err != nil {
		t.Fatalf("Send small after oversized rejection: %v", err)
	}
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	raw, chunks := readReassembledEnvelope(t, client, assembler)
	if chunks != 0 {
		t.Fatalf("oversized rejection leaked %d chunk frames", chunks)
	}
	var got shared.Envelope
	if err := json.Unmarshal(raw, &got); err != nil || got.RequestID != smallID {
		t.Fatalf("small frame after rejection = %s err=%v", raw, err)
	}
}

func TestPanelChunkAssemblerFreesMemoryOnDisconnectAndTimeout(t *testing.T) {
	t.Run("disconnect releases pending buffers", func(t *testing.T) {
		h := NewHub()
		h.Auth = stubAuthenticator{}
		client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
		h.mu.RLock()
		conn := h.conns[7]
		h.mu.RUnlock()
		if conn == nil || conn.chunks == nil {
			t.Fatal("connection assembler missing")
		}
		chunks, err := shared.EncodeFrameChunks([]byte(strings.Repeat("m", 2*shared.FrameChunkSize)))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(chunks[0])
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, func() bool {
			messages, _ := conn.chunks.Pending()
			return messages == 1
		})
		_ = client.Close()
		waitForCondition(t, func() bool { return !h.IsOnline(7) })
		waitForCondition(t, func() bool {
			messages, buffered := conn.chunks.Pending()
			return messages == 0 && buffered == 0
		})
		waitHubConnectionExit(t, h)
	})

	t.Run("timeout janitor clears pending assembly without closing connection", func(t *testing.T) {
		opts := shared.DefaultChunkAssemblerOptions()
		opts.Timeout = 80 * time.Millisecond
		h := NewHub()
		h.Auth = stubAuthenticator{}
		h.chunkAssemblerOptions = opts
		h.chunkGCInterval = 10 * time.Millisecond
		client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
		h.mu.RLock()
		conn := h.conns[7]
		h.mu.RUnlock()
		chunks, err := shared.EncodeFrameChunks([]byte(strings.Repeat("n", 2*shared.FrameChunkSize)))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(chunks[0])
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, func() bool {
			messages, _ := conn.chunks.Pending()
			return messages == 1
		})
		waitForCondition(t, func() bool {
			messages, buffered := conn.chunks.Pending()
			return messages == 0 && buffered == 0
		})
		if !h.IsOnline(7) {
			t.Fatal("timeout GC must not close an idle healthy connection")
		}
		_ = client.Close()
		waitForCondition(t, func() bool { return !h.IsOnline(7) })
		waitHubConnectionExit(t, h)
	})
}

// waitHubConnectionExit 等待连接 ServeHTTP 彻底返回（含 janitor goroutine 退出），
// 避免子测试结束/清理阶段与连接 goroutine 发生竞态。
func waitHubConnectionExit(t *testing.T, h *Hub) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := h.Wait(ctx); err != nil {
		t.Fatalf("wait hub connections exit: %v", err)
	}
}

func TestPanelRejectsInvalidChunkFramesAndClosesConnection(t *testing.T) {
	t.Run("duplicate chunk", func(t *testing.T) {
		h := NewHub()
		h.Auth = stubAuthenticator{}
		var protocolErrors atomic.Int32
		h.OnProtocolError = func(int64, string, string, string, string) { protocolErrors.Add(1) }
		client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
		chunks, err := shared.EncodeFrameChunks([]byte(strings.Repeat("d", 2*shared.FrameChunkSize)))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			raw, _ := json.Marshal(chunks[0])
			if err := writeRawTextFrame(t, client, raw); err != nil {
				break
			}
		}
		waitForCondition(t, func() bool { return !h.IsOnline(7) })
		if protocolErrors.Load() == 0 {
			t.Fatal("duplicate chunk did not record protocol error")
		}
	})

	t.Run("out of range index", func(t *testing.T) {
		h := NewHub()
		h.Auth = stubAuthenticator{}
		client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
		chunk := shared.FrameChunk{
			Type: shared.TypeFrameChunk, ChunkID: shared.NewMessageID(),
			Index: 2, Total: 2, TotalBytes: 1000,
			SHA256: strings.Repeat("a", 64), Data: "eA==",
		}
		raw, _ := json.Marshal(chunk)
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, func() bool { return !h.IsOnline(7) })
	})

	t.Run("oversized total_bytes", func(t *testing.T) {
		h := NewHub()
		h.Auth = stubAuthenticator{}
		client, _ := dialChunkTestAgent(t, h, shared.CapabilityFrameChunkV1)
		chunk := shared.FrameChunk{
			Type: shared.TypeFrameChunk, ChunkID: shared.NewMessageID(),
			Index: 0, Total: 1, TotalBytes: shared.MaxChunkedMessageBytes + 1,
			SHA256: strings.Repeat("a", 64), Data: "eA==",
		}
		raw, _ := json.Marshal(chunk)
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, func() bool { return !h.IsOnline(7) })
	})

}

// N5：反向代理单向剥离 Agent 握手能力头时，Panel 仍安全接收并重组合法分片，
// 避免已认证连接被断连重连反复打回；发送端仍严格要求对端能力头才分片。
func TestPanelAcceptsChunkFromPeerWithoutCapabilityHeader(t *testing.T) {
	h := NewHub()
	h.Auth = stubAuthenticator{}
	delivered := make(chan shared.Envelope, 1)
	h.OnMessage = func(_ int64, env shared.Envelope) { delivered <- env }
	client, _ := dialChunkTestAgent(t, h, "")
	if h.SupportsFrameChunk(7) {
		t.Fatal("peer without capability header must remain legacy for outbound chunking")
	}
	id := shared.NewMessageID()
	env := shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: id, TraceID: id,
		Data: json.RawMessage(`"` + strings.Repeat("u", 2<<20+321) + `"`),
	}
	orig, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := shared.EncodeFrameChunks(orig)
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range chunks {
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeRawTextFrame(t, client, raw); err != nil {
			t.Fatalf("write chunk: %v", err)
		}
	}
	select {
	case got := <-delivered:
		if got.RequestID != id || len(got.Data) != len(env.Data) {
			t.Fatalf("reassembled envelope mismatch: request=%s data=%d", got.RequestID, len(got.Data))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("panel did not accept chunked frame from peer without capability header")
	}
	if !h.IsOnline(7) {
		t.Fatal("panel closed connection after accepting valid chunked frame")
	}
	// 发送端仍按旧版对端语义拒绝 >1MiB 单帧（不因接收端宽松而破坏旧对端兼容）。
	big := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeRebuildXray,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(),
		Data: json.RawMessage(`"` + strings.Repeat("v", maxMessageBytes+1) + `"`),
	}
	if err := h.Send(context.Background(), 7, big); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("legacy outbound Send error = %v, want ErrFrameTooLarge", err)
	}
}
