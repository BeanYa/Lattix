package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lattix/shared"
)

func makeSyncChunkEnvelopes(t *testing.T, transferID string, raw []byte, target shared.SyncTarget) []shared.Envelope {
	t.Helper()
	return makeSyncChunkEnvelopesWithType(t, transferID, raw, target, shared.TypeAddUser)
}

func makeSyncChunkEnvelopesWithType(t *testing.T, transferID string, raw []byte, target shared.SyncTarget, originalType string) []shared.Envelope {
	t.Helper()
	count := (len(raw) + shared.SyncChunkRawSize - 1) / shared.SyncChunkRawSize
	digest := shared.DigestPayload(raw)
	out := make([]shared.Envelope, 0, count)
	for i := 0; i < count; i++ {
		start := i * shared.SyncChunkRawSize
		end := start + shared.SyncChunkRawSize
		if end > len(raw) {
			end = len(raw)
		}
		payload := shared.SyncChunkPayload{
			TransferID: transferID, OriginalType: originalType,
			OriginalRequestID: transferID, OriginalTraceID: "trace-" + transferID,
			TargetKind: target.Kind, TargetID: target.ID, Generation: target.Generation,
			ChunkIndex: i, ChunkCount: count, TotalBytes: len(raw), Digest: digest,
			Data: base64.StdEncoding.EncodeToString(raw[start:end]),
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		env := shared.Envelope{
			Kind: shared.KindRequest, Type: shared.TypeSyncChunk,
			RequestID: fmt.Sprintf("%s-chunk-%d", transferID, i), TraceID: "trace-" + transferID, Data: data,
		}
		encoded, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > shared.MaxChunkedMessageBytes {
			t.Fatalf("chunk envelope %d is %d bytes > limit", i, len(encoded))
		}
		out = append(out, env)
	}
	return out
}

func largeSyncPayload(t *testing.T, generation int64) ([]byte, shared.AddUserPayload) {
	t.Helper()
	// 合成 >16MiB 权威同步载荷：约 14 万用户 + 14 万设备凭据条目。
	users := make([]string, 140000)
	for i := range users {
		users[i] = fmt.Sprintf("11111111-2222-3333-4444-%012d", i)
	}
	clients := make([]shared.ClientCredential, 140000)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("aaaaaaaa-bbbb-cccc-dddd-%012d", i),
			Email: fmt.Sprintf("device_%024x", i),
		}
	}
	payload := shared.AddUserPayload{
		Nodes:          map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolHTTP}},
		Users:          map[string][]string{"node_9": users},
		Clients:        map[string][]shared.ClientCredential{"node_9": clients},
		SyncClients:    true,
		SyncGeneration: generation,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic payload is only %d bytes, expected >16MiB", len(raw))
	}
	return raw, payload
}

func recordResponseEnvelope(target **shared.Envelope) *safeConn {
	return &safeConn{capture: func(env shared.Envelope) {
		copy := env
		*target = &copy
	}}
}

func TestSyncChunksLargePayloadReassemblyOrderingAndIdempotence(t *testing.T) {
	raw, original := largeSyncPayload(t, 7)
	t.Logf("synthetic sync payload bytes=%d (>%d)", len(raw), shared.MaxChunkedMessageBytes)
	target := shared.SyncTarget{Kind: "node", ID: 9, Generation: 7}
	chunks := makeSyncChunkEnvelopes(t, "transfer-large-7", raw, target)
	maxEnvelope := 0
	for _, chunk := range chunks {
		encoded, _ := json.Marshal(chunk)
		if len(encoded) > maxEnvelope {
			maxEnvelope = len(encoded)
		}
	}
	t.Logf("chunk envelopes=%d max_envelope_bytes=%d", len(chunks), maxEnvelope)

	var applied []shared.Envelope
	coord := newSyncCoordinator(defaultSyncCoordinatorLimits())
	defer coord.Close()
	ctx := &agentContext{sync: coord, syncApply: func(inner shared.Envelope, _ *agentContext, _ *latencyTracker) *shared.Envelope {
		applied = append(applied, inner)
		return &shared.Envelope{
			Kind: shared.KindResponse, Type: inner.Type, RequestID: inner.RequestID, TraceID: inner.TraceID,
			Code: shared.CodeOK, Data: mustJSON(resultOf(0, nil)),
		}
	}}
	var response *shared.Envelope
	sc := recordResponseEnvelope(&response)
	// 乱序投递：倒序送入；未收齐前不得应用任何部分集合。
	for i := len(chunks) - 1; i >= 0; i-- {
		handleSyncChunk(sc, chunks[i], newLatencyTracker(), ctx)
		if i > 0 && len(applied) != 0 {
			t.Fatalf("partial chunks applied at index %d before completion", i)
		}
	}
	if len(applied) != 1 {
		t.Fatalf("applied count=%d want 1", len(applied))
	}
	if len(applied[0].Data) != len(raw) || shared.DigestPayload(applied[0].Data) != shared.DigestPayload(raw) {
		t.Fatalf("applied inner payload differs: len=%d want %d", len(applied[0].Data), len(raw))
	}
	var decoded shared.AddUserPayload
	if err := json.Unmarshal(applied[0].Data, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Users["node_9"]) != len(original.Users["node_9"]) ||
		len(decoded.Clients["node_9"]) != len(original.Clients["node_9"]) ||
		decoded.SyncGeneration != 7 {
		t.Fatalf("final set counts mismatch users=%d clients=%d gen=%d",
			len(decoded.Users["node_9"]), len(decoded.Clients["node_9"]), decoded.SyncGeneration)
	}
	if response == nil || response.Code != shared.CodeOK || response.RequestID != "transfer-large-7" || response.Type != shared.TypeAddUser {
		t.Fatalf("final response = %+v", response)
	}
	// 重放整组 chunk（模拟回执丢失重试）：返回缓存回执且不重复应用。
	for _, chunk := range chunks {
		handleSyncChunk(sc, chunk, newLatencyTracker(), ctx)
	}
	if len(applied) != 1 {
		t.Fatalf("replay re-applied sync: applied=%d", len(applied))
	}
	// 旧代际同步（包含撤销前设备集合）必须被拒绝，不能覆盖已应用的新状态。
	oldRaw, _ := largeSyncPayload(t, 6)
	oldTarget := shared.SyncTarget{Kind: "node", ID: 9, Generation: 6}
	oldChunks := makeSyncChunkEnvelopes(t, "transfer-old-6", oldRaw, oldTarget)
	var oldResponse *shared.Envelope
	oldSc := recordResponseEnvelope(&oldResponse)
	handleSyncChunk(oldSc, oldChunks[0], newLatencyTracker(), ctx)
	if len(applied) != 1 {
		t.Fatalf("stale generation applied: applied=%d", len(applied))
	}
	if oldResponse == nil || oldResponse.Code != shared.CodeConflict {
		t.Fatalf("stale generation response = %+v", oldResponse)
	}
	// 摘要损坏的分片不得应用；后续新代际仍可完整应用。
	newRaw, _ := largeSyncPayload(t, 8)
	newTarget := shared.SyncTarget{Kind: "node", ID: 9, Generation: 8}
	newChunks := makeSyncChunkEnvelopes(t, "transfer-new-8", newRaw, newTarget)
	corrupt := newChunks[0]
	var cp shared.SyncChunkPayload
	_ = json.Unmarshal(corrupt.Data, &cp)
	b, _ := base64.StdEncoding.DecodeString(cp.Data)
	b[0] ^= 0xff
	cp.Data = base64.StdEncoding.EncodeToString(b)
	corrupt.Data, _ = json.Marshal(cp)
	var badResponse *shared.Envelope
	badSc := recordResponseEnvelope(&badResponse)
	for _, chunk := range append([]shared.Envelope{corrupt}, newChunks[1:]...) {
		handleSyncChunk(badSc, chunk, newLatencyTracker(), ctx)
	}
	if len(applied) != 1 {
		t.Fatalf("corrupt transfer applied: applied=%d", len(applied))
	}
	if badResponse == nil || badResponse.Code != shared.CodeConflict {
		t.Fatalf("corrupt transfer response = %+v", badResponse)
	}
	// 新代际（9）在新传输中先于旧代际（8）部分到达/完成：只剩旧分片不得误删新集合。
	newerRaw, _ := largeSyncPayload(t, 9)
	newerTarget := shared.SyncTarget{Kind: "node", ID: 9, Generation: 9}
	newerChunks := makeSyncChunkEnvelopes(t, "transfer-newer-9", newerRaw, newerTarget)
	var newerResponse *shared.Envelope
	newerSc := recordResponseEnvelope(&newerResponse)
	for _, chunk := range newerChunks {
		handleSyncChunk(newerSc, chunk, newLatencyTracker(), ctx)
	}
	if len(applied) != 2 || applied[1].RequestID != "transfer-newer-9" {
		t.Fatalf("newer generation not applied: applied=%d", len(applied))
	}
	if newerResponse == nil || newerResponse.Code != shared.CodeOK {
		t.Fatalf("newer generation response = %+v", newerResponse)
	}
}

func TestSyncCoordinatorLimitsAndDirectGenerationGuard(t *testing.T) {
	limits := defaultSyncCoordinatorLimits()
	limits.MaxBytes = 64 << 10
	coord := newSyncCoordinator(limits)
	defer coord.Close()
	target := shared.SyncTarget{Kind: "node", ID: 3, Generation: 1}
	raw := make([]byte, 70<<10)
	for i := range raw {
		raw[i] = 'a'
	}
	payload := shared.SyncChunkPayload{
		TransferID: "too-large", OriginalType: shared.TypeAddUser, OriginalRequestID: "too-large",
		TargetKind: target.Kind, TargetID: target.ID, Generation: target.Generation,
		ChunkIndex: 0, ChunkCount: 2, TotalBytes: len(raw), Digest: shared.DigestPayload(raw),
		Data: base64.StdEncoding.EncodeToString(raw[:40<<10]),
	}
	res := coord.Stage(payload)
	if res.Outcome != syncStageLimit {
		t.Fatalf("over-limit stage outcome=%v msg=%s", res.Outcome, res.Message)
	}
	digestA := shared.DigestPayload([]byte("state-a"))
	if decision, _ := coord.BeginDirect(target, digestA); decision != syncApply {
		t.Fatalf("first direct decision=%v", decision)
	}
	coord.RecordTargetSuccess(target, digestA, syncCachedResponse{Code: shared.CodeOK, Data: json.RawMessage(`{"node_id":0}`)})
	if decision, cached := coord.BeginDirect(target, digestA); decision != syncDuplicate || cached == nil {
		t.Fatalf("duplicate direct decision=%v cached=%+v", decision, cached)
	}
	if decision, _ := coord.BeginDirect(target, shared.DigestPayload([]byte("different"))); decision != syncConflict {
		t.Fatalf("same generation different digest decision=%v", decision)
	}
	if decision, _ := coord.BeginDirect(target, shared.DigestPayload([]byte("state-a"))); decision != syncDuplicate {
		t.Fatalf("same generation same digest decision=%v", decision)
	}
	old := shared.SyncTarget{Kind: "node", ID: 3, Generation: 0}
	if decision, _ := coord.BeginDirect(old, shared.DigestPayload([]byte("legacy"))); decision != syncStale {
		t.Fatalf("unversioned old sync after versioned apply decision=%v", decision)
	}
	newer := shared.SyncTarget{Kind: "node", ID: 3, Generation: 2}
	if decision, _ := coord.BeginDirect(newer, shared.DigestPayload([]byte("state-b"))); decision != syncApply {
		t.Fatalf("newer generation decision=%v", decision)
	}
}

func TestSyncChunkQueueEntriesAreTransient(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	q, err := newPersistentCommandQueue(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	chunkEnv := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeSyncChunk, RequestID: "chunk-1", TraceID: "t", Data: json.RawMessage(`{}`)}
	normalEnv := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeAddUser, RequestID: "normal-1", TraceID: "t", Data: json.RawMessage(`{"uuid":"u","nodes":{"node_1":{"protocol":"vless"}}}`)}
	if err := q.Submit(chunkEnv); err != nil {
		t.Fatal(err)
	}
	if err := q.Submit(normalEnv); err != nil {
		t.Fatal(err)
	}
	if err := q.Flush(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "chunk-1") {
		t.Fatalf("transient sync chunk persisted to queue: %s", raw)
	}
	if !strings.Contains(string(raw), "normal-1") {
		t.Fatalf("normal queued command missing: %s", raw)
	}
	// 验证摘要工具与分片上限常量一致。
	h := sha256.Sum256([]byte("x"))
	if shared.DigestPayload([]byte("x")) != hex.EncodeToString(h[:]) {
		t.Fatal("DigestPayload mismatch")
	}
	_ = time.Second
}

func TestSyncChunksOversizedSharedEndpointAtomicApply(t *testing.T) {
	clients := make([]shared.ClientCredential, 200000)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("aaaaaaaa-bbbb-cccc-dddd-%012d", i),
			Email: fmt.Sprintf("device_%024x_7", i),
		}
	}
	original := shared.ApplySharedEndpointPayload{
		EndpointID:     4,
		Config:         shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)},
		Clients:        clients,
		Routes:         []shared.SharedEndpointRoute{{ChainID: 7, Users: []string{"device_abcdef_7"}}},
		SyncGeneration: 11,
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic endpoint payload %d bytes not >16MiB", len(raw))
	}
	target := shared.SyncTarget{Kind: "endpoint", ID: 4, Generation: 11}
	chunks := makeSyncChunkEnvelopesWithType(t, "transfer-endpoint-11", raw, target, shared.TypeApplySharedEndpoint)
	var applied []shared.Envelope
	coord := newSyncCoordinator(defaultSyncCoordinatorLimits())
	defer coord.Close()
	ctx := &agentContext{sync: coord, syncApply: func(inner shared.Envelope, _ *agentContext, _ *latencyTracker) *shared.Envelope {
		applied = append(applied, inner)
		return &shared.Envelope{
			Kind: shared.KindResponse, Type: inner.Type, RequestID: inner.RequestID, TraceID: inner.TraceID,
			Code: shared.CodeOK, Data: mustJSON(resultOfEndpoint(4, &shared.RealizedConfig{Port: 443})),
		}
	}}
	var resp *shared.Envelope
	sc := recordResponseEnvelope(&resp)
	for i := len(chunks) - 1; i >= 0; i-- {
		handleSyncChunk(sc, chunks[i], newLatencyTracker(), ctx)
	}
	if len(applied) != 1 {
		t.Fatalf("endpoint inner apply count=%d want 1", len(applied))
	}
	if applied[0].Type != shared.TypeApplySharedEndpoint || shared.DigestPayload(applied[0].Data) != shared.DigestPayload(raw) {
		t.Fatalf("endpoint inner payload mismatch")
	}
	var decoded shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(applied[0].Data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.EndpointID != 4 || len(decoded.Clients) != 200000 || decoded.SyncGeneration != 11 {
		t.Fatalf("endpoint final set mismatch: id=%d clients=%d gen=%d", decoded.EndpointID, len(decoded.Clients), decoded.SyncGeneration)
	}
	if resp == nil || resp.Code != shared.CodeOK || resp.Type != shared.TypeApplySharedEndpoint {
		t.Fatalf("endpoint response=%+v", resp)
	}
	// 旧共享端点代际（10）即使完整到达也不得覆盖已应用的新撤销代际（11）。
	oldRaw := []byte(`{"endpoint_id":4,"clients":[{"id":"old","email":"device:old_7"}],"routes":[],"sync_generation":10}`)
	oldChunks := makeSyncChunkEnvelopesWithType(t, "transfer-endpoint-old", oldRaw, shared.SyncTarget{Kind: "endpoint", ID: 4, Generation: 10}, shared.TypeApplySharedEndpoint)
	var oldResp *shared.Envelope
	oldSc := recordResponseEnvelope(&oldResp)
	for _, chunk := range oldChunks {
		handleSyncChunk(oldSc, chunk, newLatencyTracker(), ctx)
	}
	if len(applied) != 1 {
		t.Fatalf("stale endpoint generation applied: %d", len(applied))
	}
	if oldResp == nil || oldResp.Code != shared.CodeConflict {
		t.Fatalf("stale endpoint response=%+v", oldResp)
	}
	t.Logf("oversized shared endpoint staged bytes=%d chunks=%d", len(raw), len(chunks))
}

func TestSyncCoordinatorTTLAndActiveTransferLimit(t *testing.T) {
	limits := defaultSyncCoordinatorLimits()
	limits.MaxTransfers = 1
	limits.MaxAge = 30 * time.Millisecond
	coord := newSyncCoordinator(limits)
	defer coord.Close()
	raw := []byte("abcdefghij")
	makeChunk := func(transfer string, targetID int64, total int) shared.SyncChunkPayload {
		return shared.SyncChunkPayload{
			TransferID: transfer, OriginalType: shared.TypeAddUser, OriginalRequestID: transfer,
			TargetKind: "node", TargetID: targetID, Generation: 1,
			ChunkIndex: 0, ChunkCount: 2, TotalBytes: total, Digest: shared.DigestPayload(make([]byte, total)),
			Data: base64.StdEncoding.EncodeToString(raw),
		}
	}
	if res := coord.Stage(makeChunk("t1", 1, 20)); res.Outcome != syncStageStaged {
		t.Fatalf("first stage outcome=%v %s", res.Outcome, res.Message)
	}
	if res := coord.Stage(makeChunk("t2", 2, 20)); res.Outcome != syncStageLimit {
		t.Fatalf("active transfer limit outcome=%v %s (want limit)", res.Outcome, res.Message)
	}
	// MaxTransfers=1：尚未过期前新传输仍被限制；TTL 过期后清理并可开始新传输。
	if res := coord.Stage(makeChunk("t3", 3, 20)); res.Outcome != syncStageLimit {
		t.Fatalf("pre-expiry transfer limit outcome=%v %s", res.Outcome, res.Message)
	}
	time.Sleep(40 * time.Millisecond)
	if res := coord.Stage(makeChunk("t3", 3, 20)); res.Outcome != syncStageStaged {
		t.Fatalf("after TTL expiry outcome=%v %s", res.Outcome, res.Message)
	}
	overChunks := makeChunk("t4", 4, 20)
	overChunks.ChunkCount = limits.MaxChunks + 1
	if res := coord.Stage(overChunks); res.Outcome != syncStageLimit {
		t.Fatalf("chunk count limit outcome=%v %s", res.Outcome, res.Message)
	}
}
