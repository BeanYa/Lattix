package dispatch

import (
	"context"
	"encoding/json"
	"errors"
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
	// 关停：取消 Options.Context 后 worker 应能及时退出（WaitPublishOutbox）。
	cancel()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if err := d.WaitPublishOutbox(waitCtx); err != nil {
		t.Fatalf("outbox worker did not stop on shutdown: %v", err)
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

// TestNormalPublishCompletesOutboxSynchronously 覆盖 P2-2：第二次及以后正常发布在
// cleanup 任务入队成功后同步完成 cleanup_published outbox，正常路径 outbox 不残留。
func TestNormalPublishCompletesOutboxSynchronously(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "exit", Address: "exit.example.com", BootstrapToken: "tok",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","template":{}}`)
	deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
		Name: "single", ServiceServerID: serverID, ServiceProtocol: shared.ProtocolVLESS,
		ServiceConfig: config, ServiceUUID: "svc-single", TrafficMultiplierMilli: 1000,
		Hops: []store.InitialChainHop{{ServerID: serverID, Role: store.HopRoleExit, Transport: "direct", ForwardPort: 443}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{OnChainPublished: func(context.Context, int64) error { return nil }})
	if err := d.StartChain(ctx, deployment.ChainID); err != nil {
		t.Fatal(err)
	}
	respondPendingCommand(t, st, d, serverID, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: deployment.NodeID, RealizedConfig: &shared.RealizedConfig{Port: 443, PublicKey: "pk"},
	})
	if pending, err := st.PublishOutboxPending(ctx, 100); err != nil || len(pending) != 0 {
		t.Fatalf("first publish left pending outbox: %+v, %v", pending, err)
	}
	oldRev, err := st.PublishedChainRevision(ctx, deployment.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := oldRev.Snapshot
	snapshot.Name = "single-v2"
	rev2, err := st.CreateChainRevision(ctx, deployment.ChainID, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	hops, _ := st.ChainHops(ctx, deployment.ChainID)
	node, _ := st.NodeByID(ctx, deployment.NodeID)
	d.publishDesiredRevision(ctx, deployment.ChainID, hops, node)
	chain, _ := st.ChainByID(ctx, deployment.ChainID)
	if chain.Status != store.ChainStatusActive || chain.PublishedRevisionID != rev2.ID {
		t.Fatalf("second publish chain = %+v", chain)
	}
	if pending, err := st.PublishOutboxPending(ctx, 100); err != nil || len(pending) != 0 {
		t.Fatalf("normal second publish left pending outbox (cleanup not completed): %+v, %v", pending, err)
	}
}

// TestPublishOutboxEndpointActionsAndDedupe 覆盖 P2-3：endpoint_reconcile outbox 区分
// reconcile 与 cleanup_old；旧越界端点被删除并下发 remove_shared_endpoint，重复消费
// 借助 HasPendingApplySharedEndpoint 去重不再重复入队 apply。
func TestPublishOutboxEndpointActionsAndDedupe(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oldServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "nat-old", Address: "nat.example.com", BootstrapToken: "tok-old",
		MachineType:  store.MachineTypeNAT,
		AllowedPorts: `[{"pub_start":20000,"pub_end":20009,"listen_start":30000,"listen_end":30009}]`,
		CountryCode:  "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	newServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "entry-new", Address: "new.example.com", BootstrapToken: "tok-new",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldConfig := json.RawMessage(`{"protocol":"vless","port":40000,"template":{}}`)
	oldEndpoint, _, err := st.EnsureSharedEndpoint(ctx, oldServer, shared.ProtocolVLESS, 40000, "profile-old", oldConfig)
	if err != nil {
		t.Fatal(err)
	}
	newConfig := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	newEndpoint, _, err := st.EnsureSharedEndpoint(ctx, newServer, shared.ProtocolVLESS, 443, "profile-new", newConfig)
	if err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "chain")
	if err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, oldServer, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	rev1, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "chain", ServiceConfig: oldConfig, EndpointID: oldEndpoint.ID,
		TrafficMultiplierMilli: 1000,
		Hops:                   []store.ChainRevisionHop{{HopID: hopID, ServerID: oldServer, Role: store.HopRoleExit}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, rev1.ID, false); err != nil {
		t.Fatal(err)
	}
	// 清理 rev1 发布产生的 outbox，聚焦 rev2 的端点动作。
	pending, err := st.PublishOutboxPending(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range pending {
		if err := st.CompletePublishOutbox(ctx, entry.ID); err != nil {
			t.Fatal(err)
		}
	}
	rev2, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "chain-v2", ServiceConfig: newConfig, EndpointID: newEndpoint.ID,
		TrafficMultiplierMilli: 1000,
		Hops:                   []store.ChainRevisionHop{{HopID: hopID, ServerID: newServer, Role: store.HopRoleExit}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, rev2.ID, false); err != nil {
		t.Fatal(err)
	}
	pending, err = st.PublishOutboxPending(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[int64]string{}
	var outboxIDs []int64
	for _, entry := range pending {
		outboxIDs = append(outboxIDs, entry.ID)
		if entry.Kind != store.OutboxKindEndpointReconcile {
			continue
		}
		var payload struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		actions[entry.TargetID] = payload.Action
	}
	if actions[oldEndpoint.ID] != "cleanup_old" || actions[newEndpoint.ID] != "reconcile" {
		t.Fatalf("endpoint outbox actions = %+v, want old=cleanup_old new=reconcile", actions)
	}
	req := &fakeRequester{online: map[int64]bool{oldServer: true, newServer: true}}
	d := New(st, req, Options{}, Events{})
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SharedEndpointByID(ctx, oldEndpoint.ID); err == nil {
		t.Fatal("cleanup_old action did not delete replaced out-of-range endpoint")
	}
	removeCmds, err := st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removeCmds) != 1 {
		t.Fatalf("remove_shared_endpoint commands = %+v, %v", removeCmds, err)
	}
	var removePayload shared.RemoveSharedEndpointPayload
	if err := json.Unmarshal(removeCmds[0].Data, &removePayload); err != nil || removePayload.EndpointID != oldEndpoint.ID {
		t.Fatalf("remove_shared_endpoint payload = %+v (%v)", removePayload, err)
	}
	applyCmds, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil || len(applyCmds) != 1 {
		t.Fatalf("new endpoint apply commands = %+v, %v", applyCmds, err)
	}
	var applyPayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(applyCmds[0].Data, &applyPayload); err != nil || applyPayload.EndpointID != newEndpoint.ID {
		t.Fatalf("new endpoint apply payload = %+v (%v)", applyPayload, err)
	}
	_ = outboxIDs
	// 模拟 handler 成功但 Complete 前崩溃后重复消费：同 event_key 重置 pending，
	// HasPendingApplySharedEndpoint 单飞去重，不得重复入队 apply 命令。
	if err := st.EnqueuePublishOutbox(ctx, "test:endpoint:dedupe", store.OutboxKindEndpointReconcile,
		newEndpoint.ID, map[string]any{"action": "reconcile"}); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	applyAfter, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil || len(applyAfter) != len(applyCmds) {
		t.Fatalf("duplicate endpoint outbox consumption enqueued extra apply: %d -> %d (%v)",
			len(applyCmds), len(applyAfter), err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 100); err != nil || len(pending) != 0 {
		t.Fatalf("pending after dedupe = %+v, %v", pending, err)
	}
}

// TestPublishOutboxMaxAttemptsDeadLetter 覆盖 P2-4：超过最大尝试次数的 outbox 条目
// 转入 dead 终态隔离，不再热重试或复活。
func TestPublishOutboxMaxAttemptsDeadLetter(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	origMax, origBase := publishOutboxMaxAttempts, publishOutboxRetryBase
	publishOutboxMaxAttempts = 2
	publishOutboxRetryBase = time.Hour
	defer func() {
		publishOutboxMaxAttempts, publishOutboxRetryBase = origMax, origBase
	}()
	if err := st.EnqueuePublishOutbox(ctx, "dead:outbox", store.OutboxKindChainPublished, 77, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	entryID := pending[0].ID
	var mu sync.Mutex
	calls := 0
	d := New(st, &fakeRequester{online: map[int64]bool{}}, Options{}, Events{
		OnChainPublished: func(context.Context, int64) error {
			mu.Lock()
			calls++
			mu.Unlock()
			return context.DeadlineExceeded
		},
	})
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, _ := st.PublishOutboxPending(ctx, 10); len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("after first failure pending = %+v", pending)
	}
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	entry, err := st.PublishOutboxEntryByID(ctx, entryID)
	if err != nil || entry.Status != store.OutboxStatusDead || entry.Attempts != 2 || entry.LastError == "" {
		t.Fatalf("dead outbox entry = %+v, %v", entry, err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("dead outbox still pending: %+v, %v", pending, err)
	}
	// 再次处理不会调用 handler，也不会复活 dead 条目。
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("dead outbox handler called %d times, want 2", gotCalls)
	}
}

// TestPublishOutboxCleanupOldWaitsForPendingApply 覆盖 R4：cleanup_old 遇到旧端点在途
// apply 时不得提前标 done，而应退避重试；待旧命令终态后真正完成清理。
func TestPublishOutboxCleanupOldWaitsForPendingApply(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "nat-old", Address: "nat.example.com", BootstrapToken: "tok",
		MachineType:  store.MachineTypeNAT,
		AllowedPorts: `[{"pub_start":20000,"pub_end":20009,"listen_start":30000,"listen_end":30009}]`,
		CountryCode:  "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldConfig := json.RawMessage(`{"protocol":"vless","port":40000,"template":{}}`)
	oldEndpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 40000, "profile-old", oldConfig)
	if err != nil {
		t.Fatal(err)
	}
	pendingPayload, _ := json.Marshal(shared.ApplySharedEndpointPayload{EndpointID: oldEndpoint.ID})
	pendingReq := shared.NewMessageID()
	pendingID, err := st.EnqueueCommand(ctx, pendingReq, pendingReq, serverID, shared.TypeApplySharedEndpoint, pendingPayload)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, pendingID); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueuePublishOutbox(ctx, "test:cleanup-old", store.OutboxKindEndpointReconcile,
		oldEndpoint.ID, map[string]any{"action": "cleanup_old"}); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 0 || pending[0].LastError == "" {
		t.Fatalf("cleanup_old must defer/retry without consuming attempts while old apply pending: %+v, %v", pending, err)
	}
	if _, err := st.SharedEndpointByID(ctx, oldEndpoint.ID); err != nil {
		t.Fatalf("cleanup_old ran before pending apply finished: %v", err)
	}
	if removes, _ := st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint); len(removes) != 0 {
		t.Fatalf("cleanup_old enqueued remove despite pending apply: %+v", removes)
	}
	if _, err := st.MarkCommandFailedWithError(ctx, pendingID, "old apply finished"); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SharedEndpointByID(ctx, oldEndpoint.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cleanup_old did not delete replaced endpoint: %v", err)
	}
	removes, err := st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removes) != 1 {
		t.Fatalf("cleanup_old remove commands = %+v, %v", removes, err)
	}
	var removePayload shared.RemoveSharedEndpointPayload
	if err := json.Unmarshal(removes[0].Data, &removePayload); err != nil || removePayload.EndpointID != oldEndpoint.ID {
		t.Fatalf("cleanup_old remove payload = %+v (%v)", removePayload, err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("cleanup_old outbox still pending: %+v, %v", pending, err)
	}
}

// TestPublishOutboxReconcileRetriesWhenPendingPayloadStale 覆盖 R4：reconcile 仅在
// 在途 apply 载荷确实覆盖期望状态时跳过；载荷过期则退避重试直至下发最新期望。
func TestPublishOutboxReconcileRetriesWhenPendingPayloadStale(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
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
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	stalePayload, _ := json.Marshal(shared.ApplySharedEndpointPayload{
		EndpointID: endpoint.ID, Config: shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)},
	})
	reqID := shared.NewMessageID()
	staleID, err := st.EnqueueCommand(ctx, reqID, reqID, serverID, shared.TypeApplySharedEndpoint, stalePayload)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, staleID); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueuePublishOutbox(ctx, "test:reconcile-stale", store.OutboxKindEndpointReconcile,
		endpoint.ID, map[string]any{"action": "reconcile"}); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 0 || pending[0].LastError == "" {
		t.Fatalf("reconcile with stale pending payload must defer/retry without consuming attempts: %+v, %v", pending, err)
	}
	if got := len(mustCommandsByType(t, st, shared.TypeApplySharedEndpoint)); got != 1 {
		t.Fatalf("stale reconcile enqueued extra apply command: %d", got)
	}
	if _, err := st.MarkCommandFailedWithError(ctx, staleID, "stale apply terminal"); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	commands := mustCommandsByType(t, st, shared.TypeApplySharedEndpoint)
	if len(commands) != 2 || commands[1].ID <= commands[0].ID {
		t.Fatalf("reconcile did not enqueue fresh apply command: %+v", commands)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("reconcile outbox still pending: %+v, %v", pending, err)
	}
}

func mustCommandsByType(t *testing.T, st *store.Store, typ string) []store.Command {
	t.Helper()
	cmds, err := st.CommandsByType(context.Background(), typ)
	if err != nil {
		t.Fatal(err)
	}
	return cmds
}
