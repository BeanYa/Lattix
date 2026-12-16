package dispatch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func setupRolledBackExclusiveEndpoint(t *testing.T) (*sharedEndpointRollbackFixture, *store.SharedEndpoint, *store.ChainRevision) {
	t.Helper()
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-orphan",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	newRev := f.failNewEndpoint(t, newEndpoint)
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	state, err := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback cleanup B not completed: %+v, %v", state, err)
	}
	ep, err := f.st.SharedEndpointByID(ctx, newEndpoint.ID)
	if err != nil || ep.Status == store.EndpointStatusActive || ep.Status == store.EndpointStatusApplying {
		t.Fatalf("cleaned endpoint B unexpected state: %+v, %v", ep, err)
	}
	return f, newEndpoint, newRev
}

// TestRollbackOrphanEndpointNotRevivedAfterRollbackRowDeleted 覆盖 Q1：回滚清理端点 B
// 的 rollback 行被 AbandonChainRevision/DeleteChain/Invalidate/MarkExchangeFailed 删除后，
// 由于 B 不再被任何有效链引用，60s 自愈与 Agent 重连不得再 apply 复活它。
func TestRollbackOrphanEndpointNotRevivedAfterRollbackRowDeleted(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *sharedEndpointRollbackFixture, newRev *store.ChainRevision)
	}{
		{
			name: "abandon_chain_revision",
			mutate: func(t *testing.T, f *sharedEndpointRollbackFixture, newRev *store.ChainRevision) {
				if err := f.st.AbandonChainRevision(context.Background(), newRev.ID, "superseded by new edit"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "delete_chain",
			mutate: func(t *testing.T, f *sharedEndpointRollbackFixture, _ *store.ChainRevision) {
				if err := f.d.DeleteChain(context.Background(), f.chainID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "invalidate_chain_for_server_deletion",
			mutate: func(t *testing.T, f *sharedEndpointRollbackFixture, _ *store.ChainRevision) {
				if err := f.st.InvalidateChainForServerDeletion(context.Background(), f.chainID, f.serverID, "server deleted"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "mark_chain_exchange_failed",
			mutate: func(t *testing.T, f *sharedEndpointRollbackFixture, _ *store.ChainRevision) {
				if err := f.st.MarkChainExchangeFailed(context.Background(), f.chainID, "exchange failed"); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, newEndpoint, newRev := setupRolledBackExclusiveEndpoint(t)
			if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); err == nil {
				// 前置 cleanup 已确认，随后 mutation 删除 rollback 状态行。
			}
			tc.mutate(t, f, newRev)
			if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); err == nil {
				t.Fatalf("%s did not delete rollback row", tc.name)
			}
			beforeApplies := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID)
			beforeRemoves, _ := f.st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
			f.d.ReconcileStaleEndpoints(ctx)
			f.d.OnAgentConnect(ctx, f.serverID)
			if after := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID); after != beforeApplies {
				t.Fatalf("%s revived orphan endpoint B: apply commands %d -> %d", tc.name, beforeApplies, after)
			}
			removes, err := f.st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
			if err != nil || len(removes) != len(beforeRemoves) {
				t.Fatalf("%s duplicated remove commands: %d -> %d (%v)", tc.name, len(beforeRemoves), len(removes), err)
			}
			ep, err := f.st.SharedEndpointByID(ctx, newEndpoint.ID)
			if err != nil || ep.Status == store.EndpointStatusActive || ep.Status == store.EndpointStatusApplying {
				t.Fatalf("%s endpoint B revived: %+v, %v", tc.name, ep, err)
			}
		})
	}
}

// TestStaleSentTimeoutCleanupRespectsServerLongCommand 覆盖 Q2：同服务器存在 sent 的
// 长耗时 xray.upgrade 时，3 分钟 cleanup sent 命令（remove_chain_hop/remove_node）不得
// 被误判超时重发；长命令结束后清理命令才按普通超时恢复回收。
func TestStaleSentTimeoutCleanupRespectsServerLongCommand(t *testing.T) {
	ctx := context.Background()
	origNormal, origLong := commandSentTimeout, longCommandSentTimeout
	commandSentTimeout = -time.Minute // 普通命令立即视为超时
	longCommandSentTimeout = time.Hour
	defer func() { commandSentTimeout, longCommandSentTimeout = origNormal, origLong }()
	f := newCleanupFixture(t, true, true)
	// 补一条 service 清理任务以同时覆盖 remove_node 与 remove_chain_hop。
	serviceKey := "cleanup/service/9"
	if _, err := f.st.AddRevisionTask(ctx, store.ChainRevisionTask{
		RevisionID: f.revision.ID, TaskKey: serviceKey, Phase: "cleanup", Action: "remove",
		Kind: store.RevisionPieceService, HopID: 9, ServerID: f.oldID,
	}); err != nil {
		t.Fatal(err)
	}
	f.d.enqueueCleanupTasks(ctx, f.revision)
	longReq := shared.NewMessageID()
	longID, err := f.st.EnqueueCommand(ctx, longReq, longReq, f.oldID, shared.TypeUpgradeXray, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.MarkCommandSent(ctx, longID); err != nil {
		t.Fatal(err)
	}
	beforeCommands, err := f.st.CommandsByType(ctx, shared.TypeRemoveChainHop)
	if err != nil || len(beforeCommands) != 1 {
		t.Fatalf("remove_chain_hop commands = %+v, %v", beforeCommands, err)
	}
	beforeNodeCommands, err := f.st.CommandsByType(ctx, shared.TypeRemoveNode)
	if err != nil || len(beforeNodeCommands) != 1 {
		t.Fatalf("remove_node commands = %+v, %v", beforeNodeCommands, err)
	}
	// 长命令在途：清理命令不得被 cleanup 自愈误重发。
	f.d.ReconcileChainCleanups(ctx)
	for _, typ := range []string{shared.TypeRemoveChainHop, shared.TypeRemoveNode} {
		cmd, err := f.st.CommandByID(ctx, firstCommandID(t, f.st, typ))
		if err != nil || cmd.Status != store.CommandStatusSent || cmd.Attempts != 1 {
			t.Fatalf("%s prematurely retried behind long command: %+v, %v", typ, cmd, err)
		}
	}
	// 长命令终态后，清理命令恢复普通超时回收（requeue→Flush→sent attempts=2）。
	if _, err := f.st.MarkCommandFailedWithError(ctx, longID, "long command done"); err != nil {
		t.Fatal(err)
	}
	f.d.ReconcileChainCleanups(ctx)
	for _, typ := range []string{shared.TypeRemoveChainHop, shared.TypeRemoveNode} {
		cmd, err := f.st.CommandByID(ctx, firstCommandID(t, f.st, typ))
		if err != nil || cmd.Status != store.CommandStatusSent || cmd.Attempts != 2 {
			t.Fatalf("%s not requeued after long command ended: %+v, %v", typ, cmd, err)
		}
	}
}

func firstCommandID(t *testing.T, st *store.Store, typ string) int64 {
	t.Helper()
	cmds, err := st.CommandsByType(context.Background(), typ)
	if err != nil || len(cmds) == 0 {
		t.Fatalf("%s commands = %+v, %v", typ, cmds, err)
	}
	return cmds[0].ID
}

// TestAgentUpgradeTimeoutRespectsEffectiveLongTimeout 覆盖 Q2：agent.upgrade 处于
// sent 时按 max(versionUpgradeRetryInterval, effectiveSentTimeout) 判定，不被 10 分钟
// 间隔误重发（长命令有效超时 20 分钟默认），达到长超时后才重发。
func TestAgentUpgradeTimeoutRespectsEffectiveLongTimeout(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "tok",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TouchServer(ctx, serverID, "", "v1.0.0", "agent.test", "agent.test", ""); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{PanelVersion: "v2.0.0"}, Events{})
	payload, _ := json.Marshal(shared.UpgradeAgentPayload{Version: "v2.0.0"})
	reqID := shared.NewMessageID()
	upgradeID, err := st.EnqueueCommand(ctx, reqID, reqID, serverID, shared.TypeUpgradeAgent, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, upgradeID); err != nil {
		t.Fatal(err)
	}
	// 同服务器也存在在途 xray.upgrade。
	xrayReq := shared.NewMessageID()
	xrayID, err := st.EnqueueCommand(ctx, xrayReq, xrayReq, serverID, shared.TypeUpgradeXray, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, xrayID); err != nil {
		t.Fatal(err)
	}
	origInterval, origLong := versionUpgradeRetryInterval, longCommandSentTimeout
	versionUpgradeRetryInterval = -time.Second // 若无 effectiveSentTimeout 保护会立即重发
	longCommandSentTimeout = time.Hour
	defer func() { versionUpgradeRetryInterval, longCommandSentTimeout = origInterval, origLong }()
	d.ReconcileAgentVersions(ctx)
	cmd, err := st.CommandByID(ctx, upgradeID)
	if err != nil || cmd.Status != store.CommandStatusSent || cmd.Attempts != 1 {
		t.Fatalf("agent.upgrade prematurely requeued: %+v, %v", cmd, err)
	}
	longCommandSentTimeout = -time.Second
	d.ReconcileAgentVersions(ctx)
	cmd, err = st.CommandByID(ctx, upgradeID)
	if err != nil || cmd.Status != store.CommandStatusSent || cmd.Attempts != 2 {
		t.Fatalf("agent.upgrade not requeued after effective long timeout: %+v, %v", cmd, err)
	}
}

// TestPublishOutboxDeferredPendingApplyNeverDeadLetters 覆盖 Q3：存在旧端点 pending
// apply 时反复推进 >15 次 outbox 消费，只延后 available_at 不递增 attempts、不转 dead；
// pending apply 完成后 cleanup_old 正常执行并收敛 done。
func TestPublishOutboxDeferredPendingApplyNeverDeadLetters(t *testing.T) {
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
	oldEndpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 40000, "profile-old",
		json.RawMessage(`{"protocol":"vless","port":40000,"template":{}}`))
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
	if err := st.EnqueuePublishOutbox(ctx, "test:defer-cleanup-old", store.OutboxKindEndpointReconcile,
		oldEndpoint.ID, map[string]any{"action": "cleanup_old"}); err != nil {
		t.Fatal(err)
	}
	entries, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("pending outbox = %+v, %v", entries, err)
	}
	entryID := entries[0].ID
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	for i := 0; i < 16; i++ {
		if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
			t.Fatal(err)
		}
		entry, err := st.PublishOutboxEntryByID(ctx, entryID)
		if err != nil {
			t.Fatal(err)
		}
		if entry.Status != store.OutboxStatusPending || entry.Attempts != 0 {
			t.Fatalf("iteration %d: deferred outbox consumed attempts/dead: %+v", i, entry)
		}
		if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.MarkCommandFailedWithError(ctx, pendingID, "pending apply finished"); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SharedEndpointByID(ctx, oldEndpoint.ID); err == nil {
		t.Fatal("cleanup_old did not delete old endpoint after pending apply finished")
	}
	entry, err := st.PublishOutboxEntryByID(ctx, entryID)
	if err != nil || entry.Status != store.OutboxStatusDone {
		t.Fatalf("outbox after cleanup_old completion = %+v, %v", entry, err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending after cleanup_old completion = %+v, %v", pending, err)
	}
}
