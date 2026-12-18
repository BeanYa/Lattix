package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"lattix/agent/internal/state"
	"lattix/agent/internal/xray"
	"lattix/shared"
)

type syncQueueCountingRunner struct {
	restarts atomic.Int64
}

func (r *syncQueueCountingRunner) Restart(context.Context) error {
	r.restarts.Add(1)
	return nil
}
func (*syncQueueCountingRunner) IsRunning(context.Context) bool { return true }
func (*syncQueueCountingRunner) Stop(context.Context) error     { return nil }

func syncQueueTestNodeTemplate() shared.VirtualConfig {
	return shared.VirtualConfig{
		Protocol: shared.ProtocolVLESS,
		Template: json.RawMessage(`{"tag":"{{TAG}}","protocol":"vless","port":"{{PORT}}",
			"settings":{"clients":"{{CLIENTS}}","decryption":"none"}}`),
	}
}

// newRealSyncQueueTestContext 按生产同样的 ctx 字段/队列执行器初始化，使用真实
// xray.Manager（仅把 xray 可执行文件替换为恒成功脚本与计数 Runner，替代真实
// Xray 重启与网络监听；配置校验、同步计算、JSON 落盘与正常 handle 全部真实执行）。
func newRealSyncQueueTestContext(t *testing.T, dir string) (*agentContext, *xray.Manager, *syncQueueCountingRunner, *persistentCommandQueue, chan shared.Envelope) {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	bin := filepath.Join(dir, "xray")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &syncQueueCountingRunner{}
	mgr := xray.NewManager(bin, filepath.Join(dir, "xray.json"), "127.0.0.1:1", runner)
	t.Cleanup(func() { _ = mgr.Close() })
	statePath := filepath.Join(dir, "state.json")
	st, err := state.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := newPersistentCommandQueue(filepath.Join(dir, "command-queue.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	responses := make(chan shared.Envelope, 2048)
	ctx := &agentContext{
		statePath: statePath,
		mgr:       mgr,
		st:        st,
		queue:     queue,
		session:   &activeSessionState{},
	}
	// 生产 safeConn 动态路由到当前 WS；测试只把 writeJSON 末端替换为捕获通道，
	// 其余 handle/reply/capture 逻辑与生产一致。
	ctx.commandConn = &safeConn{
		// 非 nil ws 指针仅让 safeConn.active() 与生产“当前有活跃 WS”一致；所有
		// writeJSON 在 capture 处短路，不进行真实网络写入。
		conn: &websocket.Conn{},
		capture: func(env shared.Envelope) {
			select {
			case responses <- env:
			default:
			}
		},
	}
	// 与生产 main 相同的显式初始化（从 statePath 同目录恢复持久代际）。
	_ = ctx.syncState()
	return ctx, mgr, runner, queue, responses
}

func attachQueueToContext(ctx *agentContext, queue *persistentCommandQueue) uint64 {
	return queue.AttachBatch(
		func(envelope shared.Envelope) {
			ctx.executeQueuedCommand(envelope, nil, newLatencyTracker())
		},
		func(envelopes []shared.Envelope) bool {
			return ctx.executeQueuedCommandBatch(envelopes, nil, newLatencyTracker())
		},
	)
}

func expectSyncResponseAfterDrain(t *testing.T, queue *persistentCommandQueue, responses <-chan shared.Envelope, requestID, desc string) shared.Envelope {
	t.Helper()
	waitQueueDrained(t, queue, desc)
	for {
		select {
		case env := <-responses:
			if env.RequestID == requestID {
				return env
			}
		default:
			t.Fatalf("no response for request_id=%s after queue drained (%s)", requestID, desc)
		}
	}
}

func assertNoResponseFor(t *testing.T, responses <-chan shared.Envelope, requestID string) {
	t.Helper()
	for {
		select {
		case env := <-responses:
			if env.RequestID == requestID {
				t.Fatalf("unexpected response for incomplete/cached request_id=%s: %+v", requestID, env)
			}
		default:
			return
		}
	}
}

func waitQueueDrained(t *testing.T, queue *persistentCommandQueue, desc string) {
	t.Helper()
	waitForCondition(t, 5*30*time.Second, desc, func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return len(queue.commands) == 0
	})
}

func submitEnvelopes(t *testing.T, queue *persistentCommandQueue, envelopes []shared.Envelope) {
	t.Helper()
	for _, env := range envelopes {
		if err := queue.Submit(env); err != nil {
			t.Fatalf("submit %s/%s: %v", env.Type, env.RequestID, err)
		}
	}
}

func retryChunkEnvelopes(envelopes []shared.Envelope, prefix string) []shared.Envelope {
	out := make([]shared.Envelope, len(envelopes))
	for i, env := range envelopes {
		clone := env
		clone.RequestID = fmt.Sprintf("%s-%d", prefix, i)
		out[i] = clone
	}
	return out
}

// 22k 个长身份设备凭据（真实 UUID/device 身份语法，只是公开身份长度合成放大），
// 使序列化载荷稳定超过 16MiB，同时避免数十万条 map/配置条目拖慢隔离回归。
func makeLargeRealSyncNodePayload(t *testing.T, generation int64) ([]byte, shared.AddUserPayload, []shared.ClientCredential) {
	t.Helper()
	// 约 420 个长身份设备：真实 UUID/device 身份语法 + 合成长公开身份，使序列化
	// 载荷超过 16MiB；避免在隔离回归里触发正常配置同步的 O(N²) 凭据映射成本。
	longTail := strings.Repeat("ab", 22000)
	clients := make([]shared.ClientCredential, 420)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("aaaaaaaa-bbbb-cccc-dddd-%012d", i),
			Email: fmt.Sprintf("device:%024x%s", i, longTail),
		}
	}
	payload := shared.AddUserPayload{
		Nodes:          map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
		Clients:        map[string][]shared.ClientCredential{"node_9": clients},
		SyncClients:    true,
		SyncGeneration: generation,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic node sync payload %d bytes is not >16MiB", len(raw))
	}
	t.Logf("synthetic node sync payload bytes=%d clients=%d", len(raw), len(clients))
	return raw, payload, clients
}

func makeLargeRealSyncEndpointPayload(t *testing.T, generation int64) ([]byte, shared.ApplySharedEndpointPayload, []shared.ClientCredential) {
	t.Helper()
	longTail := strings.Repeat("cd", 22000)
	clients := make([]shared.ClientCredential, 420)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("eeeeeeee-ffff-0000-1111-%012d", i),
			Email: fmt.Sprintf("device:%024x%s", i, longTail),
		}
	}
	payload := shared.ApplySharedEndpointPayload{
		EndpointID:     4,
		Config:         syncQueueTestNodeTemplate(),
		Clients:        clients,
		SyncGeneration: generation,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic endpoint sync payload %d bytes is not >16MiB", len(raw))
	}
	t.Logf("synthetic endpoint sync payload bytes=%d clients=%d", len(raw), len(clients))
	return raw, payload, clients
}

func readConfigText(t *testing.T, mgr *xray.Manager) string {
	t.Helper()
	// Manager 未导出 configPath；按测试目录约定从已知目录读取不便，改由调用方传入路径。
	// 此 helper 不直接使用。
	_ = mgr
	return ""
}

func readTestConfigFile(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "xray.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func inboundClientEmails(t *testing.T, dir, tag string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "xray.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Inbounds []struct {
			Tag      string `json:"tag"`
			Protocol string `json:"protocol"`
			Settings struct {
				Clients []struct {
					Email string `json:"email"`
					User  string `json:"user"`
				} `json:"clients"`
				Accounts []struct {
					Email string `json:"email"`
					User  string `json:"user"`
				} `json:"accounts"`
			} `json:"settings"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	for _, inbound := range config.Inbounds {
		if inbound.Tag != tag {
			continue
		}
		emails := make([]string, 0, len(inbound.Settings.Clients)+len(inbound.Settings.Accounts))
		for _, client := range inbound.Settings.Clients {
			email := client.Email
			if email == "" {
				email = client.User
			}
			emails = append(emails, email)
		}
		for _, account := range inbound.Settings.Accounts {
			email := account.User
			if email == "" {
				email = account.Email
			}
			emails = append(emails, email)
		}
		return emails
	}
	t.Fatalf("inbound %s not found in config", tag)
	return nil
}

func countDeviceEmailsInConfig(t *testing.T, dir, inboundTag string) int {
	t.Helper()
	emails := inboundClientEmails(t, dir, inboundTag)
	count := 0
	for _, email := range emails {
		if strings.HasPrefix(email, "device:") {
			count++
		}
	}
	return count
}

func TestQueuedLargeNodeSyncChunksApplyOnceViaRealHandle(t *testing.T) {
	dir := t.TempDir()
	ctx, mgr, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	t.Cleanup(func() { queue.Detach(0) })
	vc := syncQueueTestNodeTemplate()
	if _, err := mgr.ApplyNodeWithClients(9, vc, []string{"seed-legacy"}, nil, nil, nil); err != nil {
		t.Fatalf("seed node: %v", err)
	}
	runner.restarts.Store(0)
	raw, payload, clients := makeLargeRealSyncNodePayload(t, 7)
	target := shared.ExtractSyncTarget(shared.TypeAddUser, raw)
	chunks := makeSyncChunkEnvelopesWithType(t, "real-node-7", raw, target, shared.TypeAddUser)
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk payload, got %d chunks", len(chunks))
	}
	attachID := attachQueueToContext(ctx, queue)
	defer queue.Detach(attachID)
	// 乱序送入队列，经真实 Submit/AttachBatch/executeQueuedCommand/Stage/正常 handle。
	outOfOrder := make([]shared.Envelope, len(chunks))
	for i, chunk := range chunks {
		outOfOrder[len(chunks)-1-i] = chunk
	}
	submitEnvelopes(t, queue, outOfOrder)
	resp := expectSyncResponseAfterDrain(t, queue, responses, "real-node-7", "large node chunks drained")
	if resp.Kind != shared.KindResponse || resp.Type != shared.TypeAddUser || resp.Code != shared.CodeOK {
		t.Fatalf("node sync response = %+v, want OK user.add", resp)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("node sync applied %d times, want exactly 1", got)
	}
	config := readTestConfigFile(t, dir)
	emails := inboundClientEmails(t, dir, "node_9")
	if got := countDeviceEmailsInConfig(t, dir, "node_9"); got != len(clients) {
		t.Fatalf("node config device clients = %d, want %d", got, len(clients))
	}
	if strings.Contains(config, "seed-legacy") {
		t.Fatal("node sync did not remove stale seed client")
	}
	foundFirst, foundLast := false, false
	for _, email := range emails {
		if email == clients[0].Email {
			foundFirst = true
		}
		if email == clients[len(clients)-1].Email {
			foundLast = true
		}
	}
	if !foundFirst || !foundLast {
		t.Fatal("node config missing first/last desired device identity")
	}
	// 回执丢失后的整组重试（同一 transfer_id、新 chunk request_id）不得重复应用。
	retryChunks := retryChunkEnvelopes(chunks, "real-node-7-retry")
	submitEnvelopes(t, queue, retryChunks)
	resp = expectSyncResponseAfterDrain(t, queue, responses, "real-node-7", "node chunk retry drained")
	if resp.Code != shared.CodeOK {
		t.Fatalf("node retry response = %+v", resp)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("node retry re-applied config: restarts=%d, want 1", got)
	}
	if got := countDeviceEmailsInConfig(t, dir, "node_9"); got != len(clients) {
		t.Fatalf("node config after retry device clients = %d, want %d", got, len(clients))
	}
	_ = payload
}

func TestQueuedLargeSharedEndpointSyncChunksApplyOnceViaRealHandle(t *testing.T) {
	dir := t.TempDir()
	ctx, mgr, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	_ = mgr
	raw, _, clients := makeLargeRealSyncEndpointPayload(t, 11)
	target := shared.ExtractSyncTarget(shared.TypeApplySharedEndpoint, raw)
	if target.Kind != "endpoint" || target.ID != 4 || target.Generation != 11 {
		t.Fatalf("endpoint target extraction = %+v", target)
	}
	chunks := makeSyncChunkEnvelopesWithType(t, "real-endpoint-11", raw, target, shared.TypeApplySharedEndpoint)
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk endpoint payload, got %d chunks", len(chunks))
	}
	attachID := attachQueueToContext(ctx, queue)
	defer queue.Detach(attachID)
	runner.restarts.Store(0)
	submitEnvelopes(t, queue, chunks)
	resp := expectSyncResponseAfterDrain(t, queue, responses, "real-endpoint-11", "large endpoint chunks drained")
	if resp.Kind != shared.KindResponse || resp.Type != shared.TypeApplySharedEndpoint || resp.Code != shared.CodeOK {
		t.Fatalf("endpoint sync response = %+v, want OK shared-endpoint.apply", resp)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("endpoint sync applied %d times, want exactly 1", got)
	}
	emails := inboundClientEmails(t, dir, shared.SharedEndpointTag(4))
	if got := countDeviceEmailsInConfig(t, dir, shared.SharedEndpointTag(4)); got != len(clients) {
		t.Fatalf("endpoint config clients = %d, want %d", got, len(clients))
	}
	foundFirst, foundLast := false, false
	for _, email := range emails {
		if email == clients[0].Email {
			foundFirst = true
		}
		if email == clients[len(clients)-1].Email {
			foundLast = true
		}
	}
	if !foundFirst || !foundLast {
		t.Fatal("endpoint config missing first/last desired client identity")
	}
	// 重复分片不得再次应用或返回错误。
	retryChunks := retryChunkEnvelopes(chunks, "real-endpoint-11-retry")
	submitEnvelopes(t, queue, retryChunks)
	resp = expectSyncResponseAfterDrain(t, queue, responses, "real-endpoint-11", "endpoint chunk retry drained")
	if resp.Code != shared.CodeOK {
		t.Fatalf("endpoint retry response = %+v", resp)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("endpoint retry re-applied config: restarts=%d, want 1", got)
	}
}

func TestQueuedChunkedSyncMissingChunkDoesNotApplyUntilComplete(t *testing.T) {
	dir := t.TempDir()
	ctx, mgr, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	vc := syncQueueTestNodeTemplate()
	if _, err := mgr.ApplyNodeWithClients(9, vc, []string{"seed-legacy"}, nil, nil, nil); err != nil {
		t.Fatalf("seed node: %v", err)
	}
	runner.restarts.Store(0)
	longTail := strings.Repeat("ef", 360)
	clients := make([]shared.ClientCredential, 700)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("12121212-3434-5656-7878-%012d", i),
			Email: fmt.Sprintf("device:%024x%s", i, longTail),
		}
	}
	payload := shared.AddUserPayload{
		Nodes:       map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
		Clients:     map[string][]shared.ClientCredential{"node_9": clients},
		SyncClients: true, SyncGeneration: 3,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < shared.SyncChunkRawSize*2 {
		t.Fatalf("test payload too small for 3 chunks: %d", len(raw))
	}
	target := shared.ExtractSyncTarget(shared.TypeAddUser, raw)
	chunks := makeSyncChunkEnvelopesWithType(t, "missing-chunk-3", raw, target, shared.TypeAddUser)
	if len(chunks) < 3 {
		t.Fatalf("chunks=%d want >=3", len(chunks))
	}
	attachID := attachQueueToContext(ctx, queue)
	defer queue.Detach(attachID)
	// 缺最后一片：不得完成、不得应用、不得回执成功。
	submitEnvelopes(t, queue, chunks[:len(chunks)-1])
	waitQueueDrained(t, queue, "partial chunks drained")
	assertNoResponseFor(t, responses, "missing-chunk-3")
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("partial transfer applied config: restarts=%d", got)
	}
	if strings.Contains(readTestConfigFile(t, dir), clients[0].Email) {
		t.Fatal("partial transfer modified config")
	}
	// 只补最后一片（乱序补齐）后准确应用一次并回执原 logical request_id。
	submitEnvelopes(t, queue, []shared.Envelope{chunks[len(chunks)-1]})
	resp := expectSyncResponseAfterDrain(t, queue, responses, "missing-chunk-3", "completed missing chunk")
	if resp.Code != shared.CodeOK || resp.Type != shared.TypeAddUser {
		t.Fatalf("completed transfer response=%+v", resp)
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("completed transfer restarts=%d want 1", got)
	}
	if got := countDeviceEmailsInConfig(t, dir, "node_9"); got != len(clients) {
		t.Fatalf("completed transfer clients=%d want %d", got, len(clients))
	}
}

func TestQueuedSyncOldVersionCannotRestoreRevokedAcrossInterleaving(t *testing.T) {
	dir := t.TempDir()
	ctx, mgr, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	vc := syncQueueTestNodeTemplate()
	if _, err := mgr.ApplyNodeWithClients(9, vc, []string{"seed-legacy"}, nil, nil, nil); err != nil {
		t.Fatalf("seed node: %v", err)
	}
	runner.restarts.Store(0)
	attachID := attachQueueToContext(ctx, queue)
	defer queue.Detach(attachID)
	keep := shared.ClientCredential{ID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", Email: "device:keep000000000000000000"}
	revoked := shared.ClientCredential{ID: "cccccccc-cccc-cccc-cccc-cccccccccccc", Email: "device:revoked000000000000000"}
	makeSync := func(gen int64, requestID string, clients []shared.ClientCredential) shared.Envelope {
		data, err := json.Marshal(shared.AddUserPayload{
			Nodes:       map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
			Clients:     map[string][]shared.ClientCredential{"node_9": clients},
			SyncClients: true, SyncGeneration: gen,
		})
		if err != nil {
			t.Fatal(err)
		}
		return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeAddUser, RequestID: requestID, TraceID: requestID, Data: data}
	}
	// 新版本 10 撤销 revoked 设备，仅保留 keep。
	submitEnvelopes(t, queue, []shared.Envelope{makeSync(10, "sync-new-10", []shared.ClientCredential{keep})})
	if resp := expectSyncResponseAfterDrain(t, queue, responses, "sync-new-10", "new sync applied"); resp.Code != shared.CodeOK {
		t.Fatalf("new sync response=%+v", resp)
	}
	// 旧版本 9 以多片 sync.chunk 迟到（含 revoked 身份）：必须被代际保护拒绝，不能恢复。
	oldRaw, oldPayload, _ := makeLargeRealSyncNodePayload(t, 9)
	_ = oldPayload
	// 注入 revoked 标记到旧快照的客户端集合中（保留 >16MiB 规模）。
	var oldDecoded shared.AddUserPayload
	if err := json.Unmarshal(oldRaw, &oldDecoded); err != nil {
		t.Fatal(err)
	}
	oldClients := append(oldDecoded.Clients["node_9"], revoked)
	oldDecoded.Clients["node_9"] = oldClients
	oldRaw, err := json.Marshal(oldDecoded)
	if err != nil {
		t.Fatal(err)
	}
	oldTarget := shared.ExtractSyncTarget(shared.TypeAddUser, oldRaw)
	oldChunks := makeSyncChunkEnvelopesWithType(t, "stale-chunks-9", oldRaw, oldTarget, shared.TypeAddUser)
	submitEnvelopes(t, queue, oldChunks)
	// 至少收到原 logical request_id 的 CONFLICT 回执（旧分片全部被拒，不应用）。
	conflict := expectSyncResponseAfterDrain(t, queue, responses, "stale-chunks-9", "stale chunked sync drained")
	if conflict.Code != shared.CodeConflict {
		t.Fatalf("stale chunked sync response=%+v, want CONFLICT", conflict)
	}
	config := readTestConfigFile(t, dir)
	if strings.Contains(config, revoked.Email) {
		t.Fatal("stale chunked sync restored revoked device identity")
	}
	if !strings.Contains(config, keep.Email) || strings.Contains(config, "seed-legacy") {
		t.Fatal("config lost keep identity or stale seed after stale sync rejection")
	}
	if got := runner.restarts.Load(); got != 1 {
		t.Fatalf("stale chunked sync changed config: restarts=%d want 1", got)
	}
	// 旧普通命令（gen 8，含 revoked）同样不能覆盖 gen 10 撤销结果。
	submitEnvelopes(t, queue, []shared.Envelope{makeSync(8, "stale-plain-8", []shared.ClientCredential{keep, revoked})})
	conflict = expectSyncResponseAfterDrain(t, queue, responses, "stale-plain-8", "stale plain sync drained")
	if conflict.Code != shared.CodeConflict {
		t.Fatalf("stale plain sync response=%+v, want CONFLICT", conflict)
	}
	if strings.Contains(readTestConfigFile(t, dir), revoked.Email) {
		t.Fatal("stale plain sync restored revoked device identity")
	}
	// 权威快照之后到达的旧式无代际增量 add_user（设备）也必须被拒绝，不能重新
	// 加回已撤销身份；旧式增量 remove_user 也不能删除当前权威集合中的正常身份。
	legacyAddData, err := json.Marshal(shared.AddUserPayload{
		Nodes:   map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
		Clients: map[string][]shared.ClientCredential{"node_9": {revoked}},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyAdd := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeAddUser, RequestID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", TraceID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Data: legacyAddData}
	submitEnvelopes(t, queue, []shared.Envelope{legacyAdd})
	staleIncremental := expectSyncResponseAfterDrain(t, queue, responses, legacyAdd.RequestID, "legacy incremental add after snapshot")
	if staleIncremental.Code != shared.CodeConflict {
		t.Fatalf("legacy incremental add response=%+v, want CONFLICT", staleIncremental)
	}
	if strings.Contains(readTestConfigFile(t, dir), revoked.Email) {
		t.Fatal("legacy incremental add restored revoked device identity after authoritative snapshot")
	}
	legacyRemoveData, err := json.Marshal(shared.RemoveUserPayload{
		Nodes:   map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
		Clients: map[string][]shared.ClientCredential{"node_9": {keep}},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyRemove := shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeRemoveUser, RequestID: "ffffffffffffffffffffffffffffffff", TraceID: "ffffffffffffffffffffffffffffffff", Data: legacyRemoveData}
	submitEnvelopes(t, queue, []shared.Envelope{legacyRemove})
	staleRemove := expectSyncResponseAfterDrain(t, queue, responses, legacyRemove.RequestID, "legacy incremental remove after snapshot")
	if staleRemove.Code != shared.CodeConflict {
		t.Fatalf("legacy incremental remove response=%+v, want CONFLICT", staleRemove)
	}
	if !strings.Contains(readTestConfigFile(t, dir), keep.Email) {
		t.Fatal("legacy incremental remove deleted keep identity after authoritative snapshot")
	}
}

func TestQueuedSyncRevisionPersistsAcrossReconnectAndAgentRestart(t *testing.T) {
	dir := t.TempDir()
	ctx, mgr, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	vc := syncQueueTestNodeTemplate()
	if _, err := mgr.ApplyNodeWithClients(9, vc, []string{"seed-legacy"}, nil, nil, nil); err != nil {
		t.Fatalf("seed node: %v", err)
	}
	runner.restarts.Store(0)
	attachID := attachQueueToContext(ctx, queue)
	keep := shared.ClientCredential{ID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", Email: "device:keep000000000000000000"}
	revoked := shared.ClientCredential{ID: "cccccccc-cccc-cccc-cccc-cccccccccccc", Email: "device:revoked000000000000000"}
	makeSync := func(gen int64, requestID string, clients []shared.ClientCredential) shared.Envelope {
		data, err := json.Marshal(shared.AddUserPayload{
			Nodes:       map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}},
			Clients:     map[string][]shared.ClientCredential{"node_9": clients},
			SyncClients: true, SyncGeneration: gen,
		})
		if err != nil {
			t.Fatal(err)
		}
		return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeAddUser, RequestID: requestID, TraceID: requestID, Data: data}
	}
	initialReq := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	staleReconnectReq := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	submitEnvelopes(t, queue, []shared.Envelope{makeSync(10, initialReq, []shared.ClientCredential{keep})})
	if resp := expectSyncResponseAfterDrain(t, queue, responses, initialReq, "initial restart sync applied"); resp.Code != shared.CodeOK {
		t.Fatalf("initial sync response=%+v", resp)
	}
	if strings.Contains(readTestConfigFile(t, dir), revoked.Email) {
		t.Fatal("revoked identity present after initial revoke sync")
	}
	// 模拟 WS 断线重连：同一 ctx 生命周期内 Detach 后重新 Attach，旧命令仍被代际拒绝。
	queue.Detach(attachID)
	attachID = attachQueueToContext(ctx, queue)
	submitEnvelopes(t, queue, []shared.Envelope{makeSync(9, staleReconnectReq, []shared.ClientCredential{keep, revoked})})
	if resp := expectSyncResponseAfterDrain(t, queue, responses, staleReconnectReq, "stale sync after reconnect"); resp.Code != shared.CodeConflict {
		t.Fatalf("stale sync after reconnect response=%+v, want CONFLICT", resp)
	}
	if strings.Contains(readTestConfigFile(t, dir), revoked.Email) {
		t.Fatal("stale sync restored revoked identity across reconnect")
	}
	queue.Detach(attachID)

	// 模拟 Agent 进程重启：旧版本命令留在持久化队列中，新进程重新加载队列/状态并
	// 重新构造 ctx；持久化的最高有效代际必须继续拒绝旧快照。
	staleRestartReq := "cccccccccccccccccccccccccccccccc"
	newerRestartReq := "dddddddddddddddddddddddddddddddd"
	stalePending := makeSync(9, staleRestartReq, []shared.ClientCredential{keep, revoked})
	submitEnvelopes(t, queue, []shared.Envelope{stalePending})
	if err := queue.Flush(); err != nil {
		t.Fatalf("persist pending stale queue: %v", err)
	}
	// 新进程：重新加载同一 statePath/queue 与控制面错误日志。
	restarted, restartedMgr, restartedRunner, restartedQueue, restartedResponses := newRealSyncQueueTestContext(t, dir)
	_ = restartedMgr
	restartedRunner.restarts.Store(0)
	attachRestarted := attachQueueToContext(restarted, restartedQueue)
	defer restartedQueue.Detach(attachRestarted)
	resp := expectSyncResponseAfterDrain(t, restartedQueue, restartedResponses, staleRestartReq, "stale persisted sync after restart")
	if resp.Code != shared.CodeConflict {
		t.Fatalf("stale persisted sync after restart response=%+v, want CONFLICT", resp)
	}
	if restartedRunner.restarts.Load() != 0 {
		t.Fatal("stale persisted sync after restart modified config")
	}
	if strings.Contains(readTestConfigFile(t, dir), revoked.Email) {
		t.Fatal("stale persisted sync after restart restored revoked identity")
	}
	if !strings.Contains(readTestConfigFile(t, dir), keep.Email) {
		t.Fatal("normal keep identity lost after restart stale sync rejection")
	}
	// 新进程仍可正常接受更高代际同步。
	submitEnvelopes(t, restartedQueue, []shared.Envelope{makeSync(11, newerRestartReq, []shared.ClientCredential{keep})})
	if resp := expectSyncResponseAfterDrain(t, restartedQueue, restartedResponses, newerRestartReq, "newer sync after restart"); resp.Code != shared.CodeOK {
		t.Fatalf("newer sync after restart response=%+v", resp)
	}
}

func TestQueuedSharedEndpointRevisionPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	ctx, _, runner, queue, responses := newRealSyncQueueTestContext(t, dir)
	attachID := attachQueueToContext(ctx, queue)
	keep := shared.ClientCredential{ID: "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee", Email: "device:keependpoint00000000000"}
	revoked := shared.ClientCredential{ID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Email: "device:revokedendpoint00000000"}
	makeEndpoint := func(gen int64, requestID string, clients []shared.ClientCredential) shared.Envelope {
		payload := shared.ApplySharedEndpointPayload{
			EndpointID: 4, Config: syncQueueTestNodeTemplate(), Clients: clients, SyncGeneration: gen,
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return shared.Envelope{Kind: shared.KindRequest, Type: shared.TypeApplySharedEndpoint, RequestID: requestID, TraceID: requestID, Data: data}
	}
	newReq := "12121212121212121212121212121212"
	submitEnvelopes(t, queue, []shared.Envelope{makeEndpoint(11, newReq, []shared.ClientCredential{keep})})
	if resp := expectSyncResponseAfterDrain(t, queue, responses, newReq, "endpoint revoke sync applied"); resp.Code != shared.CodeOK {
		t.Fatalf("endpoint initial sync response=%+v", resp)
	}
	config := readTestConfigFile(t, dir)
	if strings.Contains(config, revoked.Email) || !strings.Contains(config, keep.Email) {
		t.Fatal("endpoint config initial authoritative state mismatch")
	}
	queue.Detach(attachID)
	runner.restarts.Store(0)
	staleReq := "34343434343434343434343434343434"
	submitEnvelopes(t, queue, []shared.Envelope{makeEndpoint(10, staleReq, []shared.ClientCredential{keep, revoked})})
	if err := queue.Flush(); err != nil {
		t.Fatalf("persist pending endpoint stale queue: %v", err)
	}
	restarted, _, restartedRunner, restartedQueue, restartedResponses := newRealSyncQueueTestContext(t, dir)
	restartedRunner.restarts.Store(0)
	attachRestarted := attachQueueToContext(restarted, restartedQueue)
	defer restartedQueue.Detach(attachRestarted)
	resp := expectSyncResponseAfterDrain(t, restartedQueue, restartedResponses, staleReq, "stale endpoint sync after restart")
	if resp.Code != shared.CodeConflict {
		t.Fatalf("stale endpoint sync after restart response=%+v, want CONFLICT", resp)
	}
	if restartedRunner.restarts.Load() != 0 {
		t.Fatal("stale endpoint sync after restart modified config")
	}
	config = readTestConfigFile(t, dir)
	if strings.Contains(config, revoked.Email) {
		t.Fatal("stale endpoint sync after restart restored revoked identity")
	}
	if !strings.Contains(config, keep.Email) {
		t.Fatal("keep endpoint identity lost after restart stale sync rejection")
	}
	// 新代际仍可正常应用。
	newerReq := "56565656565656565656565656565656"
	submitEnvelopes(t, restartedQueue, []shared.Envelope{makeEndpoint(12, newerReq, []shared.ClientCredential{keep})})
	if resp := expectSyncResponseAfterDrain(t, restartedQueue, restartedResponses, newerReq, "newer endpoint sync after restart"); resp.Code != shared.CodeOK {
		t.Fatalf("newer endpoint sync after restart response=%+v", resp)
	}
}
