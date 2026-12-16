package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/shared"
)

func writeAgentRawFrame(t *testing.T, client *websocket.Conn, raw []byte) error {
	t.Helper()
	_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return client.WriteMessage(websocket.TextMessage, raw)
}

func readAgentReassembledFrame(t *testing.T, client *websocket.Conn, assembler *shared.ChunkAssembler, timeout time.Duration) (raw []byte, chunkFrames int) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if err := client.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		messageType, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if messageType != websocket.TextMessage {
			t.Fatalf("frame type = %d, want text", messageType)
		}
		if len(data) > maxWSMessageBytes {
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
		out, complete, err := assembler.Accept(chunk)
		if err != nil {
			t.Fatalf("accept frame.chunk: %v", err)
		}
		if complete {
			return out, chunkFrames
		}
	}
}

func TestResponseCapabilitiesHeaderNegotiation(t *testing.T) {
	if caps := responseCapabilities(nil); caps.SupportsFrameChunk() {
		t.Fatal("nil response must mean no capabilities")
	}
	legacy := &http.Response{Header: http.Header{}}
	if caps := responseCapabilities(legacy); caps.SupportsFrameChunk() || len(caps) != 0 {
		t.Fatalf("legacy panel capabilities = %#v, want empty", caps)
	}
	modern := &http.Response{Header: http.Header{
		shared.CapabilitiesHeader: []string{"frame_chunk_v1, other"},
	}}
	caps := responseCapabilities(modern)
	if !caps.SupportsFrameChunk() || !caps.Has("other") {
		t.Fatalf("modern panel capabilities = %#v", caps)
	}
}

func TestSafeConnWriteJSONChunksToCapablePanel(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	sc.peerCapabilities = shared.NewCapabilities(shared.CapabilityFrameChunkV1)

	id := shared.NewMessageID()
	largeData := json.RawMessage(`"` + strings.Repeat("q", 2<<20+4096) + `"`)
	env := shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: id, TraceID: id, Data: largeData,
	}
	expected, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(expected) < 2<<20 {
		t.Fatalf("expected envelope = %d bytes", len(expected))
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- sc.writeJSON(env) }()
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	assembled, chunkFrames := readAgentReassembledFrame(t, client, assembler, 10*time.Second)
	if err := <-writeDone; err != nil {
		t.Fatalf("writeJSON large chunked frame: %v", err)
	}
	if chunkFrames < 2 {
		t.Fatalf("chunk frames = %d, want >= 2", chunkFrames)
	}
	if !bytes.Equal(assembled, expected) {
		t.Fatalf("reassembled envelope differs: got %d bytes, want %d", len(assembled), len(expected))
	}
	var got shared.Envelope
	if err := json.Unmarshal(assembled, &got); err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("reassembled envelope invalid: %v", err)
	}
	if got.Type != env.Type || got.RequestID != id || len(got.Data) != len(env.Data) {
		t.Fatalf("reassembled envelope mismatch: %+v", got)
	}

	// 低于 512KiB 阈值的小帧保持单帧发送。
	smallID := shared.NewMessageID()
	small := shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: smallID, TraceID: smallID, Data: json.RawMessage(`{}`)}
	if err := sc.writeJSON(small); err != nil {
		t.Fatalf("writeJSON small: %v", err)
	}
	rawSmall, smallChunks := readAgentReassembledFrame(t, client, assembler, 3*time.Second)
	if smallChunks != 0 {
		t.Fatalf("small frame chunked: %d", smallChunks)
	}
	var gotSmall shared.Envelope
	if err := json.Unmarshal(rawSmall, &gotSmall); err != nil || gotSmall.RequestID != smallID {
		t.Fatalf("small frame = %s err=%v", rawSmall, err)
	}
}

func TestSafeConnWriteJSONLegacyPeerKeeps1MiBLimit(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	// 旧版 Panel 未返回能力头：peerCapabilities 为空。
	big := strings.Repeat("a", maxWSMessageBytes+1)
	err := sc.writeJSON(big)
	if !errors.Is(err, errFrameTooLarge) {
		t.Fatalf("legacy oversized write error = %v, want errFrameTooLarge", err)
	}
	if !strings.Contains(err.Error(), "1048576") {
		t.Fatalf("legacy error missing 1MiB limit: %v", err)
	}
	// 600KiB（>512KiB 阈值但 <1MiB）对旧版对端仍单帧发送，不生成 frame.chunk。
	midID := shared.NewMessageID()
	mid := shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: midID, TraceID: midID, Data: json.RawMessage(`"` + strings.Repeat("m", 600<<10) + `"`)}
	writeDone := make(chan error, 1)
	go func() { writeDone <- sc.writeJSON(mid) }()
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	raw, chunks := readAgentReassembledFrame(t, client, assembler, 5*time.Second)
	if err := <-writeDone; err != nil {
		t.Fatalf("legacy mid write: %v", err)
	}
	if chunks != 0 {
		t.Fatalf("legacy mid frame chunked: %d", chunks)
	}
	if len(raw) <= shared.FrameChunkThreshold || len(raw) > maxWSMessageBytes {
		t.Fatalf("legacy mid frame size = %d, want single frame in (512KiB, 1MiB]", len(raw))
	}
	var got shared.Envelope
	if err := json.Unmarshal(raw, &got); err != nil || got.RequestID != midID {
		t.Fatalf("legacy mid frame mismatch: err=%v request=%s", err, got.RequestID)
	}
}

func TestSafeConnWriteJSONChunkCapableRejectsOver16MiB(t *testing.T) {
	sc, _ := upgradeTestConnection(t)
	sc.peerCapabilities = shared.NewCapabilities(shared.CapabilityFrameChunkV1)
	huge := map[string]any{"data": strings.Repeat("h", shared.MaxChunkedMessageBytes+64)}
	err := sc.writeJSON(huge)
	if !errors.Is(err, errFrameTooLarge) {
		t.Fatalf("oversized chunk-capable write error = %v, want errFrameTooLarge", err)
	}
	if !strings.Contains(err.Error(), "16777216") {
		t.Fatalf("error missing 16MiB limit: %v", err)
	}
}

func TestAgentReadChunkedEnvelopeReassemblesAndRejectsUnnegotiated(t *testing.T) {
	sc, client := upgradeTestConnection(t)
	assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	id := shared.NewMessageID()
	env := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeRebuildXray,
		RequestID: id, TraceID: id,
		Data: json.RawMessage(`"` + strings.Repeat("r", 2<<20+123) + `"`),
	}
	orig, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := shared.EncodeFrameChunks(orig)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		env shared.Envelope
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		var got shared.Envelope
		err := readChunkedEnvelope(sc.conn, assembler, true, &got)
		resultCh <- result{env: got, err: err}
	}()
	for _, chunk := range chunks {
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeAgentRawFrame(t, client, raw); err != nil {
			t.Fatalf("write chunk frame: %v", err)
		}
	}
	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("readChunkedEnvelope: %v", got.err)
		}
		if err := got.env.Validate(); err != nil {
			t.Fatalf("reassembled envelope invalid: %v", err)
		}
		if got.env.Type != env.Type || got.env.RequestID != id || string(got.env.Data) != string(env.Data) {
			t.Fatalf("reassembled envelope mismatch: type=%s request=%s data=%d", got.env.Type, got.env.RequestID, len(got.env.Data))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reassembled envelope")
	}
	if messages, buffered := assembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("assembler pending after complete = %d/%d", messages, buffered)
	}

	// N5：反向代理剥离 Panel 响应能力头时，Agent 发送端仍按旧版对端不自作主张分片，
	// 但接收端具备 ChunkAssembler，仍应安全接收并重组 Panel 发来的合法分片。
	scLegacy, clientLegacy := upgradeTestConnection(t)
	legacyAssembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
	legacyChunks, err := shared.EncodeFrameChunks(orig)
	if err != nil {
		t.Fatal(err)
	}
	legacyResult := make(chan struct {
		env shared.Envelope
		err error
	}, 1)
	go func() {
		var got shared.Envelope
		err := readChunkedEnvelope(scLegacy.conn, legacyAssembler, false, &got)
		legacyResult <- struct {
			env shared.Envelope
			err error
		}{env: got, err: err}
	}()
	for _, chunk := range legacyChunks {
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeAgentRawFrame(t, clientLegacy, raw); err != nil {
			t.Fatalf("write legacy chunk frame: %v", err)
		}
	}
	select {
	case got := <-legacyResult:
		if got.err != nil {
			t.Fatalf("receiver rejected valid chunk without negotiated header: %v", got.err)
		}
		if got.env.RequestID != id || string(got.env.Data) != string(env.Data) {
			t.Fatalf("legacy receiver reassembled mismatch: request=%s data=%d", got.env.RequestID, len(got.env.Data))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chunk reassembly without negotiated header")
	}
	if messages, buffered := legacyAssembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("legacy assembler buffered data = %d/%d", messages, buffered)
	}
	// assembler 为 nil 时仍拒绝分片（防御性兜底）。
	scNil, clientNil := upgradeTestConnection(t)
	nilErr := make(chan error, 1)
	go func() {
		var got shared.Envelope
		nilErr <- readChunkedEnvelope(scNil.conn, nil, false, &got)
	}()
	rawNil, _ := json.Marshal(legacyChunks[0])
	if err := writeAgentRawFrame(t, clientNil, rawNil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-nilErr:
		if err == nil || !strings.Contains(err.Error(), "without chunk assembler") {
			t.Fatalf("nil assembler error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for nil assembler rejection")
	}
}

func TestAgentReadChunkedEnvelopeRejectsDuplicateAndTamperedChunks(t *testing.T) {
	env := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeRebuildXray,
		RequestID: shared.NewMessageID(), TraceID: shared.NewMessageID(),
		Data: json.RawMessage(`"` + strings.Repeat("s", 2<<20) + `"`),
	}
	orig, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := shared.EncodeFrameChunks(orig)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("duplicate", func(t *testing.T) {
		sc, client := upgradeTestConnection(t)
		assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
		errCh := make(chan error, 1)
		go func() {
			var got shared.Envelope
			errCh <- readChunkedEnvelope(sc.conn, assembler, true, &got)
		}()
		for i := 0; i < 2; i++ {
			raw, _ := json.Marshal(chunks[0])
			if err := writeAgentRawFrame(t, client, raw); err != nil {
				break
			}
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, shared.ErrChunkDuplicate) {
				t.Fatalf("duplicate error = %v, want ErrChunkDuplicate", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for duplicate rejection")
		}
	})
	t.Run("sha256 mismatch", func(t *testing.T) {
		sc, client := upgradeTestConnection(t)
		assembler := shared.NewChunkAssembler(shared.DefaultChunkAssemblerOptions())
		errCh := make(chan error, 1)
		go func() {
			var got shared.Envelope
			errCh <- readChunkedEnvelope(sc.conn, assembler, true, &got)
		}()
		bad := append([]shared.FrameChunk(nil), chunks...)
		// 篡改最后一片数据（保持 base64 长度与分片结构合法），收齐后 sha256 必须失败。
		rawLast, err := base64.StdEncoding.DecodeString(bad[len(bad)-1].Data)
		if err != nil {
			t.Fatal(err)
		}
		rawLast[0] ^= 0xff
		bad[len(bad)-1].Data = base64.StdEncoding.EncodeToString(rawLast)
		for _, chunk := range bad {
			raw, _ := json.Marshal(chunk)
			if err := writeAgentRawFrame(t, client, raw); err != nil {
				break
			}
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, shared.ErrChunkHashMismatch) {
				t.Fatalf("tampered chunk error = %v, want ErrChunkHashMismatch", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tampered rejection")
		}
	})
}
