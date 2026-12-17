package panel

import (
	"context"
	"testing"
	"time"

	"lattix/backend/internal/store"
)

func waitUntil(t *testing.T, timeout time.Duration, check func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestChainWorkerOnlyForGraphChains(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	o := srv.Orchestrator()
	o.workerTick = time.Hour
	o.workers.Start(ctx)
	// worker goroutine 退出前不得关闭库：WAL 下仍存活的连接会在库文件删除后重建 -shm。
	t.Cleanup(func() {
		cancel()
		if !o.workers.Wait(2 * time.Second) {
			t.Errorf("worker goroutine did not exit after cancel")
		}
	})

	// setupAutoTestChain 自带编排图：先清空，验证无图链不建 worker。
	for seq := 0; seq < 4; seq++ {
		if err := st.DeleteChainHopGraph(context.Background(), chainID, seq); err != nil {
			t.Fatal(err)
		}
	}
	if o.workers.Ensure(chainID) {
		t.Fatal("graph-less chain must not get a worker")
	}
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, false)
	if !o.workers.Ensure(chainID) {
		t.Fatal("chain with graph should get a worker")
	}
	if !o.workers.Has(chainID) {
		t.Fatal("worker missing")
	}
	// 已有 worker 的内存快路径：再次 Ensure 不得查库。
	st.ResetQueryCount()
	if !o.workers.Ensure(chainID) {
		t.Fatal("existing worker should hit fast path")
	}
	if got := st.QueryCount(); got != 0 {
		t.Fatalf("Ensure existing worker issued %d queries, want 0", got)
	}
	// 自行停机的 worker 不应被当成可唤醒的实例。
	previous := o.workers.worker(chainID)
	previous.setState(workerStopped)
	previous.wake()
	if !o.workers.Ensure(chainID) || o.workers.worker(chainID) == previous {
		t.Fatal("stopped worker was not replaced")
	}
	// 显式删图/删链路径会调用 Stop 回收 worker；无图链重新 Ensure 仍不建 worker。
	if _, err := st.ReplaceChainHopGraph(context.Background(), chainID, 0, nil, nil); err != nil {
		t.Fatal(err)
	}
	o.StopChain(chainID)
	if o.workers.Has(chainID) {
		t.Fatal("worker not reclaimed")
	}
	if o.workers.Ensure(chainID) {
		t.Fatal("graph-less chain must not get a worker")
	}
	if !o.workers.Wait(2 * time.Second) {
		t.Fatal("stopped workers should exit without waiting for the next tick")
	}
}

func TestChainWorkerStoppedDuringGraphDeletionCannotSwitch(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	o := srv.Orchestrator()
	o.workerTick = time.Hour // 只由显式 Wake 驱动，避免依赖定时器调度。
	o.workers.Start(ctx)
	t.Cleanup(func() {
		cancel()
		if !o.workers.Wait(2 * time.Second) {
			t.Error("workers did not exit after cancellation")
		}
	})
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !o.workers.Ensure(chainID) {
		t.Fatal("initial worker missing")
	}
	old := o.workers.worker(chainID)
	func() {
		// 模拟保存方持写锁删除出口图，入口图仍满足切换条件。
		srv.orchestrationMu.Lock()
		defer srv.orchestrationMu.Unlock()
		old.wake()
		if !waitUntil(t, 2*time.Second, func() bool { return old.stateOf() == workerEvaluating }) {
			t.Fatal("old worker did not reach evaluation")
		}
		if _, err := st.ReplaceChainHopGraph(ctx, chainID, 1, nil, nil); err != nil {
			t.Fatal(err)
		}
		o.StopChain(chainID)
		if !o.workers.Ensure(chainID) || o.workers.worker(chainID) == old {
			t.Fatal("remaining graph needs a new worker")
		}
		o.PauseChain(chainID)
		st.ResetQueryCount()
	}()

	// 不取消父 context，确保两个实例都能靠 Stop 自行退出。
	o.StopChain(chainID)
	if !o.workers.Wait(2 * time.Second) {
		t.Error("stopped worker leaked after graph deletion")
	}
	// 旧实例即使收到迟到的失败和恢复请求，也不能再写入链路错误或重启。
	old.fail(ctx, context.Canceled)
	old.resume(ctx)
	if state := old.stateOf(); state != workerStopped {
		t.Errorf("old worker state = %s, want stopped", state)
	}
	if queries := st.QueryCount(); queries != 0 {
		t.Errorf("stopped worker issued %d queries after lock release", queries)
	}
	if hops, err := st.ChainHops(ctx, chainID); err != nil || len(hops) != 2 || hops[0].ServerID != a1 {
		t.Fatalf("stopped worker switched the entry: %+v, %v", hops, err)
	}
	// 正向对照：同一入口图由有效的评估执行时确实会切换。
	if err := o.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, err := st.ChainHops(ctx, chainID); err != nil || len(hops) != 2 || hops[0].ServerID != a2 {
		t.Fatalf("live evaluation did not switch the entry: %+v, %v", hops, err)
	}
}

func TestChainWorkerFailsAndPreservesScene(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	o := srv.Orchestrator()
	o.workerTick = 20 * time.Millisecond
	o.workers.Start(ctx)
	// worker goroutine 退出前不得关闭库：WAL 下仍存活的连接会在库文件删除后重建 -shm。
	t.Cleanup(func() {
		cancel()
		if !o.workers.Wait(2 * time.Second) {
			t.Errorf("worker goroutine did not exit after cancel")
		}
	})
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, false)
	req.online[a2] = false
	if err := st.UpsertServerBanWatch(context.Background(), store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !o.workers.Ensure(chainID) {
		t.Fatal("worker not created")
	}
	o.workers.Wake(chainID)
	if !waitUntil(t, 2*time.Second, func() bool { return o.workers.State(chainID) == workerFailed }) {
		t.Fatalf("worker should enter failed, state=%s", o.workers.State(chainID))
	}
	message, err := st.ChainOrchestrationError(context.Background(), chainID)
	if err != nil || message == "" {
		t.Fatalf("orchestration error not persisted: %q %v", message, err)
	}
	hops, _ := st.ChainHops(context.Background(), chainID)
	if len(hops) == 0 || hops[0].ServerID != a1 {
		t.Fatalf("failed orchestration must preserve the scene, got %+v", hops)
	}

	// 修改并保存编排（这里用 Resume 模拟）后恢复。
	req.online[a2] = true
	o.ResumeChain(chainID)
	if message, _ := st.ChainOrchestrationError(context.Background(), chainID); message != "" {
		t.Fatalf("resume should clear error, got %q", message)
	}
	if !waitUntil(t, 2*time.Second, func() bool { return o.workers.State(chainID) != workerFailed }) {
		t.Fatal("worker should leave failed after resume")
	}
}

func TestChainWorkerPausedDoesNotSwitch(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	o := srv.Orchestrator()
	o.workerTick = 20 * time.Millisecond
	o.workers.Start(ctx)
	// worker goroutine 退出前不得关闭库：WAL 下仍存活的连接会在库文件删除后重建 -shm。
	t.Cleanup(func() {
		cancel()
		if !o.workers.Wait(2 * time.Second) {
			t.Errorf("worker goroutine did not exit after cancel")
		}
	})
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, false)
	if err := st.UpsertServerBanWatch(context.Background(), store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !o.workers.Ensure(chainID) {
		t.Fatal("worker not created")
	}
	o.workers.Pause(chainID)
	o.workers.Wake(chainID)
	time.Sleep(150 * time.Millisecond)
	hops, _ := st.ChainHops(context.Background(), chainID)
	if len(hops) == 0 || hops[0].ServerID != a1 {
		t.Fatalf("paused worker must not switch, got %+v", hops)
	}
}
