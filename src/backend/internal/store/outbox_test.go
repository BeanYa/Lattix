package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"lattix/shared"
)

func TestPublishOutboxLifecycleAndRetryBackoff(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.EnqueuePublishOutbox(ctx, "chain:1:publish:2:subscriptions", OutboxKindChainPublished, 1, map[string]any{"revision_id": 2}); err != nil {
		t.Fatal(err)
	}
	// 同 event_key 再次入队幂等重置，不产生重复行。
	if err := st.EnqueuePublishOutbox(ctx, "chain:1:publish:2:subscriptions", OutboxKindChainPublished, 1, map[string]any{"revision_id": 2}); err != nil {
		t.Fatal(err)
	}
	entries, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(entries) != 1 || entries[0].Kind != OutboxKindChainPublished || entries[0].Attempts != 0 {
		t.Fatalf("pending = %+v, %v", entries, err)
	}
	due, err := st.PublishOutboxDue(ctx, time.Now(), 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due = %+v, %v", due, err)
	}
	// 失败按退避安排重试：未来时间不可被 Due 取出。
	updated, err := st.RetryPublishOutbox(ctx, entries[0].ID, 0, "boom", time.Now().Add(time.Hour))
	if err != nil || !updated {
		t.Fatalf("retry update = %v, %v", updated, err)
	}
	entry, err := st.PublishOutboxEntryByID(ctx, entries[0].ID)
	if err != nil || entry.Attempts != 1 || entry.LastError != "boom" || entry.Status != OutboxStatusPending {
		t.Fatalf("retried entry = %+v, %v", entry, err)
	}
	if due, err := st.PublishOutboxDue(ctx, time.Now(), 10); err != nil || len(due) != 0 {
		t.Fatalf("future backoff should not be due: %+v, %v", due, err)
	}
	// 启动自愈重置退避后立即可消费。
	if err := st.ResetPublishOutboxBackoff(ctx); err != nil {
		t.Fatal(err)
	}
	if due, err := st.PublishOutboxDue(ctx, time.Now(), 10); err != nil || len(due) != 1 {
		t.Fatalf("due after reset = %+v, %v", due, err)
	}
	if err := st.CompletePublishOutbox(ctx, entries[0].ID); err != nil {
		t.Fatal(err)
	}
	if due, err := st.PublishOutboxDue(ctx, time.Now(), 10); err != nil || len(due) != 0 {
		t.Fatalf("completed entry still due: %+v, %v", due, err)
	}
	entry, err = st.PublishOutboxEntryByID(ctx, entries[0].ID)
	if err != nil || entry.Status != OutboxStatusDone || entry.DoneAt == "" {
		t.Fatalf("completed entry = %+v, %v", entry, err)
	}
	if _, err := st.PublishOutboxEntryByID(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entry error = %v", err)
	}
	// 同 kind/target 同步完成后批量收敛。
	if err := st.EnqueuePublishOutbox(ctx, "endpoint:5:apply:1", OutboxKindEndpointPublished, 5, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueuePublishOutbox(ctx, "endpoint:5:apply:2", OutboxKindEndpointPublished, 5, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := st.CompletePublishOutboxKindTarget(ctx, OutboxKindEndpointPublished, 5); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("kind/target complete left pending: %+v, %v", pending, err)
	}
}

func TestPublishTransactionsWriteOutboxAtomically(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	serverID, err := st.CreateServer(ctx, ServerDraft{
		Alias: "entry", Address: "entry.example.com", BootstrapToken: "tok",
		MachineType: MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","template":{}}`)
	nodeID, err := st.InsertNode(ctx, "node", serverID, shared.ProtocolVLESS, nil, config)
	if err != nil {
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
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, HopRoleExit, nodeID, 443, "")
	if err != nil {
		t.Fatal(err)
	}
	rev1, err := st.CreateChainRevision(ctx, chainID, ChainRevisionSnapshot{
		Name: "chain", ServiceNodeID: nodeID, ServiceServerID: serverID, ServiceConfig: config,
		EndpointID: endpoint.ID, TrafficMultiplierMilli: 1000,
		Hops: []ChainRevisionHop{{HopID: hopID, ServerID: serverID, Role: HopRoleExit, ForwardPort: 443}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, rev1.ID, false); err != nil {
		t.Fatal(err)
	}
	entries, err := st.PublishOutboxPending(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, entry := range entries {
		kinds[entry.Kind]++
	}
	if kinds[OutboxKindNodePublished] != 1 || kinds[OutboxKindEndpointPublished] != 1 ||
		kinds[OutboxKindChainPublished] != 1 || kinds[OutboxKindEndpointReconcile] != 1 {
		t.Fatalf("unexpected outbox kinds after first publish: %+v (%+v)", kinds, entries)
	}
	// 第二次发布（新 revision）应额外写入旧 revision 清理副作用，并刷新端点路由。
	rev2, err := st.CreateChainRevision(ctx, chainID, ChainRevisionSnapshot{
		Name: "chain-v2", ServiceNodeID: nodeID, ServiceServerID: serverID, ServiceConfig: config,
		EndpointID: endpoint.ID, TrafficMultiplierMilli: 1000,
		Hops: []ChainRevisionHop{{HopID: hopID, ServerID: serverID, Role: HopRoleExit, ForwardPort: 443}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, rev2.ID, false); err != nil {
		t.Fatal(err)
	}
	entries, err = st.PublishOutboxPending(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	hasCleanup := false
	for _, entry := range entries {
		if entry.Kind == OutboxKindCleanupPublished && entry.TargetID == rev2.ID {
			hasCleanup = true
		}
	}
	if !hasCleanup {
		t.Fatalf("second publish missing cleanup outbox: %+v", entries)
	}
}

func TestPublishOutboxDeadAndAbandonedTerminalIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.EnqueuePublishOutbox(ctx, "dead:event", OutboxKindChainPublished, 1, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueuePublishOutbox(ctx, "abandoned:event", OutboxKindNodePublished, 2, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	entries, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("pending = %+v, %v", entries, err)
	}
	byKey := map[string]PublishOutboxEntry{}
	for _, e := range entries {
		byKey[e.EventKey] = e
	}
	deadID := byKey["dead:event"].ID
	abandonedID := byKey["abandoned:event"].ID
	if ok, err := st.DeadPublishOutbox(ctx, deadID, 0, "permanent failure"); err != nil || !ok {
		t.Fatalf("dead publish outbox = %v, %v", ok, err)
	}
	if ok, err := st.AbandonPublishOutbox(ctx, abandonedID, "target gone"); err != nil || !ok {
		t.Fatalf("abandon publish outbox = %v, %v", ok, err)
	}
	if pending, err := st.PublishOutboxPending(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("terminal entries still pending: %+v, %v", pending, err)
	}
	if due, err := st.PublishOutboxDue(ctx, time.Now().Add(time.Hour), 10); err != nil || len(due) != 0 {
		t.Fatalf("terminal entries still due: %+v, %v", due, err)
	}
	dead, err := st.PublishOutboxEntryByID(ctx, deadID)
	if err != nil || dead.Status != OutboxStatusDead || dead.Attempts != 1 || dead.LastError != "permanent failure" {
		t.Fatalf("dead entry = %+v, %v", dead, err)
	}
	abandoned, err := st.PublishOutboxEntryByID(ctx, abandonedID)
	if err != nil || abandoned.Status != OutboxStatusAbandoned || abandoned.LastError != "target gone" {
		t.Fatalf("abandoned entry = %+v, %v", abandoned, err)
	}
	// 终态不可被 Retry/Complete/Abandon/Dead 复活。
	if ok, err := st.RetryPublishOutbox(ctx, deadID, 1, "x", time.Now()); err != nil || ok {
		t.Fatalf("retry terminal entry = %v, %v", ok, err)
	}
	if err := st.CompletePublishOutbox(ctx, deadID); err != nil {
		t.Fatal(err)
	}
	if dead, _ := st.PublishOutboxEntryByID(ctx, deadID); dead.Status != OutboxStatusDead {
		t.Fatalf("terminal entry resurrected: %+v", dead)
	}
}
