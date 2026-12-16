package dispatch

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// TestPublishOutboxCrashRecoveryOnRestart 模拟「发布事务已提交但进程立即崩溃」：
// 直接经 store 写入发布状态（不同步执行任何回调/端点 reconcile），随后新建
// Dispatcher 走启动入口 ResumeChains → ResumePublishOutbox 自愈扫描，验证订阅回调、
// 端点 reconcile 命令与 outbox 完成状态全部补齐，且重复消费幂等。
func TestPublishOutboxCrashRecoveryOnRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/outbox.db"
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "entry", Address: "entry.example.com", BootstrapToken: "tok",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	nodeID, err := st.InsertNode(ctx, "service", serverID, shared.ProtocolVLESS, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeApplying(ctx, nodeID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeActive(ctx, nodeID, json.RawMessage(`{"port":443}`)); err != nil {
		t.Fatal(err)
	}
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSharedEndpointActive(ctx, endpoint.ID, json.RawMessage(`{"port":443}`)); err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "chain")
	if err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, store.HopRoleExit, nodeID, 443, "")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "chain", ServiceNodeID: nodeID, ServiceServerID: serverID, ServiceConfig: config,
		EndpointID: endpoint.ID, TrafficMultiplierMilli: 1000,
		Hops: []store.ChainRevisionHop{{HopID: hopID, ServerID: serverID, Role: store.HopRoleExit, ForwardPort: 443}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, revision.ID, false); err != nil {
		t.Fatal(err)
	}
	pendingBefore, err := st.PublishOutboxPending(ctx, 100)
	if err != nil || len(pendingBefore) < 4 {
		t.Fatalf("pending outbox after direct commits = %d, %v", len(pendingBefore), err)
	}

	var mu sync.Mutex
	var chainCalls, nodeCalls, endpointCalls int
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{Context: ctx}, Events{
		OnChainPublished: func(context.Context, int64) error {
			mu.Lock()
			chainCalls++
			mu.Unlock()
			return nil
		},
		OnNodePublished: func(context.Context, int64) error {
			mu.Lock()
			nodeCalls++
			mu.Unlock()
			return nil
		},
		OnEndpointPublished: func(context.Context, int64) error {
			mu.Lock()
			endpointCalls++
			mu.Unlock()
			return nil
		},
	})
	if err := d.ResumeChains(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pending, err := st.PublishOutboxPending(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox not drained after restart: %+v", pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotChain, gotNode, gotEndpoint := chainCalls, nodeCalls, endpointCalls
	mu.Unlock()
	if gotChain < 1 || gotNode < 1 || gotEndpoint < 1 {
		t.Fatalf("outbox callbacks after restart: chain=%d node=%d endpoint=%d", gotChain, gotNode, gotEndpoint)
	}
	// chain_published 的端点路由副作用由 worker reconcile 补齐：生成 apply_shared_endpoint 命令。
	cmds, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil || len(cmds) == 0 {
		t.Fatalf("outbox recovery did not reconcile endpoint: cmds=%d err=%v", len(cmds), err)
	}
	// 重复扫描幂等：不再追加命令。
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	cmdsAfter, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil || len(cmdsAfter) != len(cmds) {
		t.Fatalf("second outbox pass duplicated endpoint command: %d -> %d (%v)", len(cmds), len(cmdsAfter), err)
	}
}

func TestPublishOutboxFailureBackoffAndRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	origBase := publishOutboxRetryBase
	publishOutboxRetryBase = time.Hour
	defer func() { publishOutboxRetryBase = origBase }()

	if err := st.EnqueuePublishOutbox(ctx, "chain:42:publish:1:subscriptions", store.OutboxKindChainPublished, 42, map[string]any{"revision_id": 1}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := 0
	fail := true
	d := New(st, &fakeRequester{online: map[int64]bool{}}, Options{}, Events{
		OnChainPublished: func(context.Context, int64) error {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if fail {
				return context.DeadlineExceeded
			}
			return nil
		},
	})
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 1 || pending[0].LastError == "" {
		t.Fatalf("failed outbox entry = %+v, %v", pending, err)
	}
	// 退避窗口内不会重复消费。
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	firstCalls := calls
	mu.Unlock()
	if firstCalls != 1 {
		t.Fatalf("outbox retried inside backoff window: calls=%d", firstCalls)
	}
	// 退避到期（这里用启动重置模拟时间推进）后重试成功并完成。
	fail = false
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	finalCalls := calls
	mu.Unlock()
	if finalCalls != 2 {
		t.Fatalf("outbox retry calls = %d, want 2", finalCalls)
	}
	pending, err = st.PublishOutboxPending(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("outbox pending after success = %+v, %v", pending, err)
	}
}
