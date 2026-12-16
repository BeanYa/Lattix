package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func countApplyCommandsForEndpoint(t *testing.T, st *store.Store, endpointID int64) int {
	t.Helper()
	cmds, err := st.CommandsByType(context.Background(), shared.TypeApplySharedEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, cmd := range cmds {
		var payload shared.ApplySharedEndpointPayload
		if json.Unmarshal(cmd.Data, &payload) == nil && payload.EndpointID == endpointID {
			count++
		}
	}
	return count
}

func runWithDeadlockTimeout(t *testing.T, name string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s deadlocked (>5s)", name)
		return nil
	}
}

// TestRollbackEndpointCleanupNotRevivedBySelfHeal 覆盖 R1：失败 revision 新增端点回滚
// 清理后（remove 回执确认）60s 自愈与 Agent 重连不得再次 apply 复活该端点。
func TestRollbackEndpointCleanupNotRevivedBySelfHeal(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-new",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	newRev := f.failNewEndpoint(t, newEndpoint)
	removeCmd := latestPendingCommand(t, f.st, f.serverID, shared.TypeRemoveSharedEndpoint)
	task, err := f.st.RevisionTaskByCommandID(ctx, removeCmd.ID)
	if err != nil || task.Phase != "rollback" || task.Action != "cleanup_endpoint" || task.Status != store.RevisionTaskQueued {
		t.Fatalf("cleanup task should wait for remove receipt: %+v, %v", task, err)
	}
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	state, err := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback state after remove ack = %+v, %v", state, err)
	}
	beforeApply := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID)
	f.d.ReconcileStaleEndpoints(ctx)
	f.d.OnAgentConnect(ctx, f.serverID)
	if after := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID); after != beforeApply {
		t.Fatalf("self-heal/connect revived cleanly rolled-back endpoint: apply commands %d -> %d", beforeApply, after)
	}
	ep, err := f.st.SharedEndpointByID(ctx, newEndpoint.ID)
	if err != nil || ep.Status == store.EndpointStatusActive || ep.Status == store.EndpointStatusApplying {
		t.Fatalf("rolled-back new endpoint revived: %+v, %v", ep, err)
	}
	removes, err := f.st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removes) != 1 {
		t.Fatalf("remove_shared_endpoint commands duplicated: %+v, %v", removes, err)
	}
}

// TestRollbackEndpointCleanupConvergesActiveEndpointState 覆盖 R1：Active 端点执行清理
// 后同步收敛 DB 状态（pending + 清空 realized），命令关联 rollback task 等待真实回执。
func TestRollbackEndpointCleanupConvergesActiveEndpointState(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	activeConfig := json.RawMessage(`{"protocol":"vless","port":9443,"template":{}}`)
	activeEp, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 9443, "profile-active", activeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetSharedEndpointActive(ctx, activeEp.ID, json.RawMessage(`{"port":9443}`)); err != nil {
		t.Fatal(err)
	}
	rev, err := f.st.CreateChainRevision(ctx, f.chainID, store.ChainRevisionSnapshot{
		Name: "rollback-active-check", Hops: f.oldRev.Snapshot.Hops,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskKey := fmt.Sprintf("rollback/cleanup_endpoint/%d", activeEp.ID)
	taskID, err := f.st.AddRevisionTask(ctx, store.ChainRevisionTask{
		RevisionID: rev.ID, TaskKey: taskKey, Phase: "rollback", Action: "cleanup_endpoint",
		Kind: "shared_endpoint", HopID: activeEp.ID, ServerID: f.serverID,
	})
	if err != nil {
		t.Fatal(err)
	}
	task := store.ChainRevisionTask{
		ID: taskID, RevisionID: rev.ID, TaskKey: taskKey, Phase: "rollback",
		Action: "cleanup_endpoint", Kind: "shared_endpoint", HopID: activeEp.ID,
		ServerID: f.serverID, Status: store.RevisionTaskPending,
	}
	effects := newRollbackEffects()
	f.d.rollbackMu.Lock()
	err = f.d.enqueueEndpointCleanupTask(ctx, rev.ID, task, effects)
	f.d.rollbackMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	f.d.applyRollbackEffects(ctx, effects)
	ep, err := f.st.SharedEndpointByID(ctx, activeEp.ID)
	if err != nil || ep.Status != store.EndpointStatusPending || len(ep.RealizedConfig) != 0 {
		t.Fatalf("active endpoint not converged to pending after cleanup: %+v, %v", ep, err)
	}
	tasks, _ := f.st.RevisionTasks(ctx, rev.ID)
	for _, item := range tasks {
		if item.ID == taskID {
			if item.Status != store.RevisionTaskQueued || item.CommandID == 0 {
				t.Fatalf("cleanup task acked before remove receipt: %+v", item)
			}
		}
	}
	removeCmd := latestPendingCommand(t, f.st, f.serverID, shared.TypeRemoveSharedEndpoint)
	if removeCmd.Status != store.CommandStatusSent && removeCmd.Status != store.CommandStatusQueued {
		t.Fatalf("remove command not in flight: %+v", removeCmd)
	}
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	tasks, _ = f.st.RevisionTasks(ctx, rev.ID)
	for _, item := range tasks {
		if item.ID == taskID && item.Status != store.RevisionTaskAcked {
			t.Fatalf("cleanup task not acked after remove receipt: %+v", item)
		}
	}
}

// TestRollbackEndpointCleanupRemoveFailureRetries 覆盖 R1：cleanup remove 失败后状态告警
// 并可被 ReconcileChainRollbacks 自愈重试收敛。
func TestRollbackEndpointCleanupRemoveFailureRetries(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-new",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	// Q7：预置超过重试上限的历史端点命令（复用端口/端点的正常 apply 历史），
	// 新的按当前 rollback task attempts 计数不得被这些历史命令误耗尽。
	for i := 0; i < rollbackEndpointCleanupMaxAttempts+2; i++ {
		historyReq := shared.NewMessageID()
		historyPayload, _ := json.Marshal(shared.ApplySharedEndpointPayload{EndpointID: newEndpoint.ID})
		historyID, err := f.st.EnqueueCommand(ctx, historyReq, historyReq, f.serverID, shared.TypeApplySharedEndpoint, historyPayload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.MarkCommandFailedWithError(ctx, historyID, "historical apply"); err != nil {
			t.Fatal(err)
		}
	}
	applyBaseline := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID)
	newRev := f.failNewEndpoint(t, newEndpoint)
	oldRemove := latestPendingCommand(t, f.st, f.serverID, shared.TypeRemoveSharedEndpoint)
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeRemoveSharedEndpoint, shared.CodeInternalError, "remove failed", shared.ApplyResultPayload{})
	state, err := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusFailed || state.Error == "" {
		t.Fatalf("rollback state after remove failure = %+v, %v", state, err)
	}
	tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
	foundFailed := false
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Action == "cleanup_endpoint" && task.Status == store.RevisionTaskFailed {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatalf("cleanup endpoint task not failed after remove failure: %+v", tasks)
	}
	if err := runWithDeadlockTimeout(t, "ReconcileChainRollbacks retry cleanup", func() error {
		f.d.ReconcileChainRollbacks(ctx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	retryRemove := latestPendingCommand(t, f.st, f.serverID, shared.TypeRemoveSharedEndpoint)
	if retryRemove.ID <= oldRemove.ID {
		t.Fatalf("cleanup remove not retried with new command: old=%d new=%d", oldRemove.ID, retryRemove.ID)
	}
	state, err = f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusInProgress {
		t.Fatalf("rollback state after retry enqueue = %+v, %v", state, err)
	}
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	state, err = f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback state after retry success = %+v, %v", state, err)
	}
	if applyCount := countApplyCommandsForEndpoint(t, f.st, newEndpoint.ID); applyCount != applyBaseline+1 {
		// 仅失败 revision 新端点最初失败的那条 apply（无新增 revive）。
		t.Fatalf("cleanup retry revived endpoint apply commands: %d -> %d (baseline %d)", applyBaseline, applyCount, applyBaseline)
	}
}

// TestStaleSentCommandServerWideLongCommandBumpAndNoStarvation 覆盖 R2：
//   - 同服务器存在 sent 长耗时命令时，排队其后的普通命令有效超时提升为长超时，不误判重发；
//   - 无长命令服务器上普通命令仍按普通超时 stale 回收；
//   - 大量未超时长命令不得占满 LIMIT 使后续服务器 stale 命令饥饿。
func TestStaleSentCommandServerWideLongCommandBumpAndNoStarvation(t *testing.T) {
	origNormal, origLong := commandSentTimeout, longCommandSentTimeout
	commandSentTimeout = -time.Minute // 普通命令立即视为超时
	longCommandSentTimeout = time.Hour
	defer func() { commandSentTimeout, longCommandSentTimeout = origNormal, origLong }()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	longServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "long-server", Address: "long.test", BootstrapToken: "tok-long",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	shortServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "short-server", Address: "short.test", BootstrapToken: "tok-short",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{longServer: true, shortServer: true}}
	d := New(st, req, Options{}, Events{})
	enqueueSent := func(serverID int64, typ string, data json.RawMessage) (int64, string) {
		reqID := shared.NewMessageID()
		cmdID, err := st.EnqueueCommand(ctx, reqID, reqID, serverID, typ, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkCommandSent(ctx, cmdID); err != nil {
			t.Fatal(err)
		}
		return cmdID, reqID
	}
	// 120 条长命令占满旧 LIMIT 100 候选窗口，验证新策略 SQL 过滤不饥饿后续命令。
	longIDs := make([]int64, 0, 120)
	longRequestIDs := map[string]bool{}
	for i := 0; i < 120; i++ {
		id, reqID := enqueueSent(longServer, shared.TypeUpgradeXray, json.RawMessage(`{}`))
		longIDs = append(longIDs, id)
		longRequestIDs[reqID] = true
	}
	// 同一服务器排在长命令后的普通命令（apply_node / apply_shared_endpoint）不得被误杀。
	normalLongIDs := []int64{}
	for _, cmd := range []struct {
		typ  string
		data json.RawMessage
	}{
		{shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`)},
		{shared.TypeApplySharedEndpoint, json.RawMessage(`{"endpoint_id":999,"config":{}}`)},
	} {
		id, _ := enqueueSent(longServer, cmd.typ, cmd.data)
		normalLongIDs = append(normalLongIDs, id)
	}
	shortID, shortRequestID := enqueueSent(shortServer, shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`))
	d.ReconcileStaleSentCommands(ctx)
	for _, id := range longIDs {
		cmd, err := st.CommandByID(ctx, id)
		if err != nil || cmd.Attempts != 1 || cmd.Status != store.CommandStatusSent {
			t.Fatalf("long command %d prematurely retried: %+v, %v", id, cmd, err)
		}
	}
	for _, id := range normalLongIDs {
		cmd, err := st.CommandByID(ctx, id)
		if err != nil || cmd.Attempts != 1 || cmd.Status != store.CommandStatusSent {
			t.Fatalf("normal command queued behind long command on same server prematurely retried: %+v, %v", cmd, err)
		}
	}
	shortCmd, err := st.CommandByID(ctx, shortID)
	if err != nil || shortCmd.Attempts != 2 || shortCmd.Status != store.CommandStatusSent {
		t.Fatalf("server without long commands stale recovery failed: %+v, %v", shortCmd, err)
	}
	req.mu.Lock()
	sent := append([]shared.Envelope(nil), req.sent...)
	req.mu.Unlock()
	if len(sent) != 1 || sent[0].RequestID != shortRequestID {
		t.Fatalf("expected only short-server normal command resent, got %+v", sent)
	}
	for _, env := range sent {
		if longRequestIDs[env.RequestID] {
			t.Fatalf("long command resent: %s", env.RequestID)
		}
	}
}

// TestRollbackMutexNoDeadlockOnFlushDeadLetterAndOversized 覆盖 R3：rollbackMu 持锁
// 期间不再同步 Flush；队列存在死信或 oversized 帧的 apply_chain_hop/apply_node 时，
// RetryChain/ForcePublishRevision/ReconcileChainRollbacks 均不得自死锁。
func TestRollbackMutexNoDeadlockOnFlushDeadLetterAndOversized(t *testing.T) {
	for _, op := range []string{"retry", "force", "reconcile"} {
		for _, poison := range []string{"deadletter_chainhop", "oversized_chainhop", "oversized_node"} {
			if op == "reconcile" && poison == "oversized_node" {
				// active_failed 链上节点失败会提前返回，不触发 failChain 路径；用 chainhop 覆盖锁回归更直接。
				continue
			}
			t.Run(op+"/"+poison, func(t *testing.T) {
				ctx := context.Background()
				f := newThreeHopFixture(t)
				newRev := driveThreeHopBridgeFailure(t, f)
				_ = newRev
				reqID := shared.NewMessageID()
				var poisonID int64
				var err error
				var payload json.RawMessage
				switch poison {
				case "deadletter_chainhop":
					payload, _ = json.Marshal(shared.ApplyChainHopPayload{
						ChainID: f.chainID, RevisionID: newRev.ID, HopID: f.hopC, Kind: shared.HopKindBridge,
					})
					poisonID, err = f.st.EnqueueCommand(ctx, reqID, reqID, f.serverC, shared.TypeApplyChainHop, payload)
					if err != nil {
						t.Fatal(err)
					}
					for i := 0; i < maxCommandAttempts; i++ {
						if err := f.st.MarkCommandSent(ctx, poisonID); err != nil {
							t.Fatal(err)
						}
					}
					if ok, err := f.st.RequeueSentCommand(ctx, poisonID, maxCommandAttempts); err != nil || !ok {
						t.Fatalf("prepare deadletter poison: ok=%v err=%v", ok, err)
					}
				case "oversized_chainhop":
					payload, _ = json.Marshal(shared.ApplyChainHopPayload{
						ChainID: f.chainID, RevisionID: newRev.ID, HopID: f.hopC, Kind: shared.HopKindBridge,
					})
					poisonID, err = f.st.EnqueueCommand(ctx, reqID, reqID, f.serverC, shared.TypeApplyChainHop, payload)
					if err != nil {
						t.Fatal(err)
					}
					f.d.req = &frameTooLargeRequester{fakeRequester: f.req}
				case "oversized_node":
					payload, _ = json.Marshal(shared.ApplyNodePayload{NodeID: f.nodeID})
					poisonID, err = f.st.EnqueueCommand(ctx, reqID, reqID, f.serverC, shared.TypeApplyNode, payload)
					if err != nil {
						t.Fatal(err)
					}
					f.d.req = &frameTooLargeRequester{fakeRequester: f.req}
				}
				switch op {
				case "reconcile":
					// 让 ReconcileChainRollbacks 存在 pending rollback 任务从而在本轮入队并 Flush serverC。
					tasks, _ := rollbackTaskCommands(t, f.st, newRev.ID)
					resetOne := false
					for _, task := range tasks {
						if task.ServerID == f.serverC && task.CommandID > 0 {
							reset, resetErr := f.st.ResetQueuedRevisionTask(ctx, task.ID, task.CommandID)
							if resetErr != nil {
								t.Fatal(resetErr)
							}
							if reset {
								resetOne = true
								break
							}
						}
					}
					if !resetOne {
						t.Fatalf("failed to prepare pending rollback task for reconcile test: %+v", tasks)
					}
				}
				var opErr error
				opErr = runWithDeadlockTimeout(t, op+"/"+poison, func() error {
					switch op {
					case "retry":
						return f.d.RetryChain(ctx, f.chainID)
					case "force":
						return f.d.ForcePublishRevision(ctx, f.chainID)
					case "reconcile":
						f.d.ReconcileChainRollbacks(ctx)
						return nil
					}
					return nil
				})
				if opErr != nil {
					t.Fatalf("%s/%s returned error: %v", op, poison, opErr)
				}
				poisonCmd, err := f.st.CommandByID(ctx, poisonID)
				if err != nil || poisonCmd.Status != store.CommandStatusFailed {
					t.Fatalf("%s/%s poison command not flushed/terminal: %+v, %v", op, poison, poisonCmd, err)
				}
			})
		}
	}
}

// TestFailChainAndRetryConcurrentNoDeadlock 覆盖 R6：failChain 状态迁移与回滚纳入
// rollbackMu，与并发 RetryChain 串行化且不死锁，最终状态自洽。
func TestFailChainAndRetryConcurrentNoDeadlock(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	newPort := 5443
	newVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Port: newPort, Template: json.RawMessage(`{"network":"ws"}`)}
	newConfig, _ := json.Marshal(newVC)
	newRev := beginChainUpgrade(t, f, func(desired *store.ChainRevisionSnapshot) {
		desired.Name = "concurrent-fail-retry"
		desired.ServiceConfig = newConfig
		desired.ServiceRealized = nil
	}, &newPort, true)
	hopC, err := f.st.ChainHopByID(ctx, f.hopC)
	if err != nil {
		t.Fatal(err)
	}
	failDone := make(chan struct{})
	retryDone := make(chan error, 1)
	go func() {
		f.d.failChain(ctx, f.chainID, hopC, "concurrent failure")
		close(failDone)
	}()
	go func() {
		retryDone <- f.d.RetryChain(ctx, f.chainID)
	}()
	deadline := time.After(5 * time.Second)
	var retryErr error
	var retryFinished bool
	for !retryFinished {
		select {
		case <-failDone:
			// failChain 可能先于 retry 完成；继续等 retry（若它正在等待锁后执行）。
			select {
			case retryErr = <-retryDone:
				retryFinished = true
			case <-deadline:
				t.Fatal("RetryChain deadlocked against failChain")
			}
		case retryErr = <-retryDone:
			retryFinished = true
			select {
			case <-failDone:
			case <-deadline:
				t.Fatal("failChain deadlocked against RetryChain")
			}
		case <-deadline:
			t.Fatal("failChain/RetryChain deadlocked")
		}
	}
	_ = retryErr
	chain, err := f.st.ChainByID(ctx, f.chainID)
	if err != nil {
		t.Fatal(err)
	}
	state, stateErr := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	switch chain.Status {
	case store.ChainStatusApplying:
		if !errors.Is(stateErr, store.ErrNotFound) {
			t.Fatalf("applying chain should have rollback state cleared: %+v, %v", state, stateErr)
		}
		tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
		for _, task := range tasks {
			if task.Phase == "rollback" && task.Status != store.RevisionTaskAbandoned {
				t.Fatalf("applying chain left active rollback task: %+v", task)
			}
		}
	case store.ChainStatusActiveFailed, store.ChainStatusFailed:
		if stateErr != nil && !errors.Is(stateErr, store.ErrNotFound) {
			t.Fatalf("rollback state load: %v", stateErr)
		}
	default:
		t.Fatalf("unexpected final chain status %s", chain.Status)
	}
}

// TestRollbackSharedEndpointCleanupTracksApplyReceipt 覆盖 R1：共享端点 cleanup_endpoint
// 任务的 apply_shared_endpoint 命令等待真实回执；失败可告警重试，成功后端点 active 且收敛。
func TestRollbackSharedEndpointCleanupTracksApplyReceipt(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-new",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	otherChainID, err := f.st.InsertChain(ctx, "other-shared")
	if err != nil {
		t.Fatal(err)
	}
	otherRev, err := f.st.CreateChainRevision(ctx, otherChainID, store.ChainRevisionSnapshot{
		Name: "other", EndpointID: newEndpoint.ID, TrafficMultiplierMilli: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.PublishChainRevision(ctx, otherRev.ID, false); err != nil {
		t.Fatal(err)
	}
	newRev := f.failNewEndpoint(t, newEndpoint)
	// 定位 cleanup_endpoint 任务及其关联命令（应为 apply_shared_endpoint 而非 remove）。
	var cleanupTask store.ChainRevisionTask
	tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Action == "cleanup_endpoint" {
			cleanupTask = task
			break
		}
	}
	if cleanupTask.ID == 0 || cleanupTask.CommandID == 0 || cleanupTask.Status != store.RevisionTaskQueued {
		t.Fatalf("shared cleanup task not tracking command: %+v", cleanupTask)
	}
	cleanupCmd, err := f.st.CommandByID(ctx, cleanupTask.CommandID)
	if err != nil || cleanupCmd.Type != shared.TypeApplySharedEndpoint {
		t.Fatalf("shared cleanup command = %+v, %v", cleanupCmd, err)
	}
	var cleanupPayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(cleanupCmd.Data, &cleanupPayload); err != nil || cleanupPayload.EndpointID != newEndpoint.ID {
		t.Fatalf("shared cleanup apply payload = %+v (%v)", cleanupPayload, err)
	}
	respondCommandByID(t, f.st, f.d, f.serverID, *cleanupCmd, shared.CodeInternalError, "shared cleanup apply failed", shared.ApplyResultPayload{
		EndpointID: newEndpoint.ID,
	})
	tasks, _ = f.st.RevisionTasks(ctx, newRev.ID)
	for _, task := range tasks {
		if task.ID == cleanupTask.ID && task.Status != store.RevisionTaskFailed {
			t.Fatalf("shared cleanup task not failed after apply failure: %+v", task)
		}
	}
	state, err := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusFailed {
		t.Fatalf("rollback state after shared cleanup failure = %+v, %v", state, err)
	}
	// 失败态端点也不得被 60s 自愈重新 apply 复活（仍有 rollback cleanup 记录且共享给其他链，
	// 但 active rollback cleanup 只抑制无其他引用的独占端点；共享端点由 cleanup 任务自身重试）。
	if err := runWithDeadlockTimeout(t, "ReconcileChainRollbacks retry shared cleanup", func() error {
		f.d.ReconcileChainRollbacks(ctx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 找到重试生成的新 apply 命令（EndpointID=newEndpoint 且 ID > 旧 cleanupCmd）。
	applyCmds, err := f.st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	var retryCmd *store.Command
	for i := len(applyCmds) - 1; i >= 0; i-- {
		cmd := applyCmds[i]
		if cmd.ID <= cleanupCmd.ID {
			break
		}
		var payload shared.ApplySharedEndpointPayload
		if json.Unmarshal(cmd.Data, &payload) == nil && payload.EndpointID == newEndpoint.ID {
			retryCmd = &cmd
			break
		}
	}
	if retryCmd == nil {
		t.Fatalf("shared cleanup not retried with fresh apply command: %+v", applyCmds)
	}
	respondCommandByID(t, f.st, f.d, f.serverID, *retryCmd, shared.CodeOK, "", shared.ApplyResultPayload{
		EndpointID: newEndpoint.ID, RealizedConfig: &shared.RealizedConfig{Port: 8443},
	})
	state, err = f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback state after shared cleanup success = %+v, %v", state, err)
	}
	ep, err := f.st.SharedEndpointByID(ctx, newEndpoint.ID)
	if err != nil || ep.Status != store.EndpointStatusActive {
		t.Fatalf("shared endpoint not active after cleanup reconcile success: %+v, %v", ep, err)
	}
}

func respondCommandByID(t *testing.T, st *store.Store, d *Dispatcher, serverID int64, cmd store.Command, code, message string, payload shared.ApplyResultPayload) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	d.HandleMessage(serverID, shared.Envelope{
		Kind: shared.KindResponse, Type: cmd.Type, RequestID: cmd.RequestID,
		TraceID: cmd.TraceID, Code: code, Message: message, Data: data,
	})
}
