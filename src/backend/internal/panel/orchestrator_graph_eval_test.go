package panel

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"lattix/backend/internal/store"
)

func replaceEntryGraph(t *testing.T, st *store.Store, chainID, a1, a2, b2 int64, withBanned, withRecovery bool) {
	t.Helper()
	nodes := []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectSelf, Action: store.TriggerActionBanSuspected, Priority: 0},
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}
	edges := []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}}
	if withBanned {
		nodes = append(nodes, store.ChainHopGraphNode{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectSelf, Action: store.TriggerActionBanBanned, Priority: 0})
		nodes = append(nodes, store.ChainHopGraphNode{Kind: store.HopGraphKindServer, ServerID: b2})
		edges = append(edges, store.ChainHopGraphEdge{FromNode: 0, ToNode: 3}, store.ChainHopGraphEdge{FromNode: 3, ToNode: 4})
	}
	if withRecovery {
		nodes = append(nodes, store.ChainHopGraphNode{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectRoot, Action: store.TriggerActionRecovered, Priority: 1})
		edges = append(edges, store.ChainHopGraphEdge{FromNode: int64(len(nodes) - 1), ToNode: 0})
	}
	if _, err := st.ReplaceChainHopGraph(context.Background(), chainID, 0, nodes, edges); err != nil {
		t.Fatal(err)
	}
}

func publishDesired(t *testing.T, st *store.Store, chainID int64) {
	t.Helper()
	ctx := context.Background()
	chain, err := st.ChainByID(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	hops, err := st.ChainHops(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	for _, hop := range hops {
		_ = st.SetChainHopStatus(ctx, hop.ID, store.HopStatusActive, "")
	}
	if err := st.PublishChainRevision(ctx, chain.DesiredRevisionID, false); err != nil {
		t.Fatal(err)
	}
}

func TestGraphOrchestratorSuspectedPrecedesBanned(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	_ = req
	replaceEntryGraph(t, st, chainID, a1, a2, b2, true, false)
	if err := st.UpsertServerBanWatch(context.Background(), store.ServerBanWatch{
		ServerID: a1, LossStreak: 10, State: store.BanStateBanned, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(context.Background(), chainID); err != nil {
		t.Fatal(err)
	}
	hops, _ := st.ChainHops(context.Background(), chainID)
	if len(hops) == 0 || hops[0].ServerID != a2 {
		t.Fatalf("expected suspected trigger to win (a2), got %+v", hops)
	}
}

func TestGraphOrchestratorRecoveryFailback(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx := context.Background()
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, true)
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	hops, _ := st.ChainHops(ctx, chainID)
	if len(hops) == 0 || hops[0].ServerID != a2 {
		t.Fatalf("expected failover to a2, got %+v", hops)
	}
	publishDesired(t, st, chainID)
	if err := st.ResetChainHopGraphLastSwitch(ctx, chainID, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{
		ServerID: a1, LossStreak: 0, State: store.BanStateNormal, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	hops, _ = st.ChainHops(ctx, chainID)
	if len(hops) == 0 || hops[0].ServerID != a1 {
		t.Fatalf("expected recovery failback to a1, got %+v", hops)
	}
	events, _ := st.ChainFailoverEvents(ctx, chainID, 10)
	found := false
	for _, ev := range events {
		if ev.ReasonCode == store.FailoverReasonFailback {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected failback audit event, got %+v", events)
	}
}

func TestGraphOrchestratorNoViableTarget(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx := context.Background()
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, false)
	req.online[a2] = false
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err == nil {
		t.Fatal("expected exhausted error")
	}
	hops, _ := st.ChainHops(ctx, chainID)
	if len(hops) == 0 || hops[0].ServerID != a1 {
		t.Fatalf("hop should stay on a1, got %+v", hops)
	}
}

func TestGraphOrchestratorCooldownSkips(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, b2 := setupAutoTestChain(t)
	ctx := context.Background()
	replaceEntryGraph(t, st, chainID, a1, a2, b2, false, false)
	if err := st.TouchChainHopGraphSwitch(ctx, chainID, 0, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{
		ServerID: a1, LossStreak: 6, State: store.BanStateSuspected, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	hops, _ := st.ChainHops(ctx, chainID)
	if len(hops) == 0 || hops[0].ServerID != a1 {
		t.Fatalf("cooldown should skip, got %+v", hops)
	}
}

func TestGraphOrchestratorAgentOfflineTimeout(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0, store.TriggerConfig{
			TimeoutValue: intPtr(5), TimeoutUnit: store.TriggerTimeoutUnitMinute,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	req.online[a1] = false
	orch := srv.Orchestrator()
	// 首次评估未记录离线起点：从本次观测起算，不立即触发。
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("first observation should not switch immediately, got %+v", hops)
	}
	// 4 分钟未到阈值，不切换。
	orch.mu.Lock()
	orch.offlineSince[a1] = time.Now().Add(-4 * time.Minute)
	orch.mu.Unlock()
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("offline below threshold should not switch, got %+v", hops)
	}
	// 超过 5 分钟阈值，切换到 A2 并记录 agent_offline 原因。
	orch.mu.Lock()
	orch.offlineSince[a1] = time.Now().Add(-6 * time.Minute)
	orch.mu.Unlock()
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
		t.Fatalf("offline over threshold should switch to a2, got %+v", hops)
	}
	events, _ := st.ChainFailoverEvents(ctx, chainID, 10)
	if len(events) == 0 || events[0].ReasonCode != store.FailoverReasonAgentOffline {
		t.Fatalf("expected agent_offline event, got %+v", events)
	}
}

func TestGraphOrchestratorAgentOfflineRestartAndOnlineSafety(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0, store.TriggerConfig{
			TimeoutValue: intPtr(10), TimeoutUnit: store.TriggerTimeoutUnitSecond,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	// 断连写入后再重连必须清空 last_disconnected_at，避免历史时间污染离线时长。
	if err := st.RecordServerDisconnected(ctx, a1, "closed"); err != nil {
		t.Fatal(err)
	}
	disconnected, err := st.ServerByID(ctx, a1)
	if err != nil || disconnected.LastDisconnectedAt == nil {
		t.Fatalf("disconnect timestamp not recorded: %+v, %v", disconnected, err)
	}
	if err := st.RecordServerConnected(ctx, a1, true); err != nil {
		t.Fatal(err)
	}
	reconnected, err := st.ServerByID(ctx, a1)
	if err != nil || reconnected.LastDisconnectedAt != nil {
		t.Fatalf("last_disconnected_at should be cleared on reconnect: %+v, %v", reconnected, err)
	}

	// 面板重启初始化：当前离线托管服务器从重启时刻起算，不因历史时间瞬时误切。
	req.online[a1] = false
	orch := srv.Orchestrator()
	orch.mu.Lock()
	orch.offlineSince = make(map[int64]time.Time)
	orch.mu.Unlock()
	orch.initOfflineSince(ctx)
	orch.mu.Lock()
	since, ok := orch.offlineSince[a1]
	orch.mu.Unlock()
	if !ok || time.Since(since) > 2*time.Second {
		t.Fatalf("restart should initialize offline start near now, got %v ok=%v", since, ok)
	}
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("restart grace should prevent immediate switch, got %+v", hops)
	}

	// 在线服务器即使存在旧 offlineSince 计时也绝不触发。
	req.online[a1] = true
	orch.mu.Lock()
	orch.offlineSince[a1] = time.Now().Add(-time.Hour)
	orch.mu.Unlock()
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("online server must never trigger offline switch, got %+v", hops)
	}
}

func TestGraphOrchestratorAgentOfflineUpdateExemption(t *testing.T) {
	srv, st, req, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0, store.TriggerConfig{
			TimeoutValue: intPtr(10), TimeoutUnit: store.TriggerTimeoutUnitSecond,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	req.online[a1] = false
	orch := srv.Orchestrator()
	orch.mu.Lock()
	orch.offlineSince[a1] = time.Now().Add(-time.Hour)
	orch.mu.Unlock()
	srv.req = &templateUpgradeRequester{fakeAutoRequester: req, updating: a1}
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("planned update must exempt offline trigger, got %+v", hops)
	}
	srv.req = req
	if err := orch.EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
		t.Fatalf("after update timeout offline trigger should switch, got %+v", hops)
	}
}

func TestGraphOrchestratorTrafficLoadPercentThreshold(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	quota := int64(1000)
	seedTrafficPlan(t, st, a1, &quota, "outbound")
	seedServerNetworkUsage(t, st, a1, 900, 500) // outbound used=900, 90%
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
			ThresholdValue: floatPtr(95), ThresholdUnit: store.TrafficThresholdUnitPercent,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("90%% below 95%% threshold should not switch, got %+v", hops)
	}
	_, err = st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
			ThresholdValue: floatPtr(80), ThresholdUnit: store.TrafficThresholdUnitPercent,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
		t.Fatalf("90%% over 80%% threshold should switch to a2, got %+v", hops)
	}
	events, _ := st.ChainFailoverEvents(ctx, chainID, 10)
	if len(events) == 0 || events[0].ReasonCode != store.FailoverReasonTrafficLoad {
		t.Fatalf("expected traffic_load event, got %+v", events)
	}
}

func TestGraphOrchestratorTrafficLoadAbsoluteAndFallback(t *testing.T) {
	t.Run("GB without plan uses natural-month bidirectional", func(t *testing.T) {
		srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		ctx := context.Background()
		seedServerNetworkUsage(t, st, a1, 1<<30, 512<<20) // tx 1GiB + rx 0.5GiB = 1.5GiB
		setThreshold := func(value float64, unit string) {
			t.Helper()
			_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
				{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
				gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
					ThresholdValue: floatPtr(value), ThresholdUnit: unit,
				}),
				{Kind: store.HopGraphKindServer, ServerID: a2},
			}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
			if err != nil {
				t.Fatal(err)
			}
		}
		setThreshold(2, store.TrafficThresholdUnitGB)
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
			t.Fatalf("1.5GiB below 2GB should not switch, got %+v", hops)
		}
		setThreshold(1, store.TrafficThresholdUnitGB)
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
			t.Fatalf("1.5GiB over 1GB should switch, got %+v", hops)
		}
	})

	t.Run("TB threshold", func(t *testing.T) {
		srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		ctx := context.Background()
		seedServerNetworkUsage(t, st, a1, 512<<30, 0) // 0.5 TiB
		threshold := func(value float64) {
			t.Helper()
			_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
				{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
				gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
					ThresholdValue: floatPtr(value), ThresholdUnit: store.TrafficThresholdUnitTB,
				}),
				{Kind: store.HopGraphKindServer, ServerID: a2},
			}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
			if err != nil {
				t.Fatal(err)
			}
		}
		threshold(1)
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
			t.Fatalf("0.5TiB below 1TB should not switch, got %+v", hops)
		}
		threshold(0.5)
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
			t.Fatalf("0.5TiB at threshold should switch, got %+v", hops)
		}
	})

	t.Run("GB uses plan accounting mode and period", func(t *testing.T) {
		srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		ctx := context.Background()
		quota := int64(0) // 不需要配额，仅验证按计划口径
		seedTrafficPlan(t, st, a1, &quota, "outbound")
		seedServerNetworkUsage(t, st, a1, 512<<20, 2<<30) // tx 0.5GiB, rx 2GiB；outbound=0.5GiB
		_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
			{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
			gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
				ThresholdValue: floatPtr(1), ThresholdUnit: store.TrafficThresholdUnitGB,
			}),
			{Kind: store.HopGraphKindServer, ServerID: a2},
		}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
			t.Fatalf("outbound 0.5GiB below 1GB should not switch, got %+v", hops)
		}
	})
}

func TestGraphOrchestratorTrafficLoadPercentRequiresQuota(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	seedServerNetworkUsage(t, st, a1, 5<<30, 0)
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
		gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
			ThresholdValue: floatPtr(1), ThresholdUnit: store.TrafficThresholdUnitPercent,
		}),
		{Kind: store.HopGraphKindServer, ServerID: a2},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
		t.Fatalf("percent without quota_bytes must not trigger, got %+v", hops)
	}
}

func TestGraphOrchestratorTrafficLoadPreventsPingPong(t *testing.T) {
	t.Run("candidate over own threshold rejected", func(t *testing.T) {
		srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		ctx := context.Background()
		quota := int64(1000)
		seedTrafficPlan(t, st, a1, &quota, "outbound")
		seedTrafficPlan(t, st, a2, &quota, "outbound")
		seedServerNetworkUsage(t, st, a1, 900, 0) // 90%
		seedServerNetworkUsage(t, st, a2, 600, 0) // 60%
		_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
			{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
			gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
				ThresholdValue: floatPtr(80), ThresholdUnit: store.TrafficThresholdUnitPercent,
			}),
			{Kind: store.HopGraphKindServer, ServerID: a2},
			gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
				ThresholdValue: floatPtr(50), ThresholdUnit: store.TrafficThresholdUnitPercent,
			}),
		}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}, {FromNode: 2, ToNode: 3}, {FromNode: 3, ToNode: 0}})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err == nil {
			t.Fatal("expected exhausted error when candidate A2 is over its own threshold")
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a1 {
			t.Fatalf("should stay on A1, got %+v", hops)
		}
	})

	t.Run("recovery rejected while root over threshold", func(t *testing.T) {
		srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		ctx := context.Background()
		quota := int64(1000)
		seedTrafficPlan(t, st, a1, &quota, "outbound")
		seedTrafficPlan(t, st, a2, &quota, "outbound")
		seedServerNetworkUsage(t, st, a1, 900, 0) // 90%
		seedServerNetworkUsage(t, st, a2, 100, 0) // 10%
		_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
			{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
			gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
				ThresholdValue: floatPtr(80), ThresholdUnit: store.TrafficThresholdUnitPercent,
			}),
			{Kind: store.HopGraphKindServer, ServerID: a2},
			gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, store.TriggerConfig{
				ThresholdValue: floatPtr(50), ThresholdUnit: store.TrafficThresholdUnitPercent,
			}),
			{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectRoot, Action: store.TriggerActionRecovered, Priority: 1},
		}, []store.ChainHopGraphEdge{
			{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2},
			{FromNode: 2, ToNode: 3}, {FromNode: 3, ToNode: 0},
			{FromNode: 4, ToNode: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
			t.Fatalf("expected initial switch A1 -> A2, got %+v", hops)
		}
		publishDesired(t, st, chainID)
		if err := st.ResetChainHopGraphLastSwitch(ctx, chainID, 0); err != nil {
			t.Fatal(err)
		}
		if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		if hops, _ := st.ChainHops(ctx, chainID); hops[0].ServerID != a2 {
			t.Fatalf("root over threshold must prevent recovery, got %+v", hops)
		}
	})
}

func TestGraphOrchestratorPriorityArbitration(t *testing.T) {
	makeGraph := func(t *testing.T, st *store.Store, chainID, a1, a2 int64, banPriority, offlinePriority int) {
		t.Helper()
		_, err := st.ReplaceChainHopGraph(context.Background(), chainID, 0, []store.ChainHopGraphNode{
			{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true},
			{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectSelf, Action: store.TriggerActionBanBanned, Priority: banPriority},
			gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, offlinePriority, store.TriggerConfig{
				TimeoutValue: intPtr(10), TimeoutUnit: store.TriggerTimeoutUnitSecond,
			}),
			{Kind: store.HopGraphKindServer, ServerID: a2},
		}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 0, ToNode: 2}, {FromNode: 1, ToNode: 3}, {FromNode: 2, ToNode: 3}})
		if err != nil {
			t.Fatal(err)
		}
	}
	prepareFiring := func(t *testing.T, srv *Server, st *store.Store, req *fakeAutoRequester, chainID, a1 int64) {
		t.Helper()
		if err := st.UpsertServerBanWatch(context.Background(), store.ServerBanWatch{
			ServerID: a1, LossStreak: 12, State: store.BanStateBanned, UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		req.online[a1] = false
		srv.Orchestrator().mu.Lock()
		srv.Orchestrator().offlineSince[a1] = time.Now().Add(-time.Hour)
		srv.Orchestrator().mu.Unlock()
		_ = chainID
	}
	t.Run("auto type order ban before offline", func(t *testing.T) {
		srv, st, req, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		makeGraph(t, st, chainID, a1, a2, 0, 0)
		prepareFiring(t, srv, st, req, chainID, a1)
		if err := srv.Orchestrator().EvaluateChain(context.Background(), chainID); err != nil {
			t.Fatal(err)
		}
		events, _ := st.ChainFailoverEvents(context.Background(), chainID, 10)
		if len(events) == 0 || events[0].ReasonCode != store.FailoverReasonBanned {
			t.Fatalf("auto order should pick ban_banned first, got %+v", events)
		}
	})
	t.Run("explicit priority offline before ban", func(t *testing.T) {
		srv, st, req, chainID, a1, a2, _, _ := setupAutoTestChain(t)
		makeGraph(t, st, chainID, a1, a2, 0, 1)
		prepareFiring(t, srv, st, req, chainID, a1)
		if err := srv.Orchestrator().EvaluateChain(context.Background(), chainID); err != nil {
			t.Fatal(err)
		}
		events, _ := st.ChainFailoverEvents(context.Background(), chainID, 10)
		if len(events) == 0 || events[0].ReasonCode != store.FailoverReasonAgentOffline {
			t.Fatalf("explicit priority should pick agent_offline, got %+v", events)
		}
	})
}

func TestOnTelemetryMetricsEmitsForNoPlanServer(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "no-plan", Address: "no-plan.example.com", BootstrapToken: "no-plan-token",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	orch := newAutoOrchestrator(&Server{st: st})
	orch.quotaCheckInterval = 0
	orch.OnTelemetryMetrics(ctx, serverID)
	select {
	case ev := <-orch.events:
		if ev.Kind != HealthEventQuotaCheck || ev.ServerID != serverID {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("no-plan telemetry should still emit wake event for GB/TB triggers")
	}
}

func TestGraphOrchestratorBannedSwitchDTO(t *testing.T) {
	srv, st, _, chainID, a1, a2, _, _ := setupAutoTestChain(t)
	ctx := context.Background()
	_, err := st.ReplaceChainHopGraph(ctx, chainID, 0, []store.ChainHopGraphNode{
		{Kind: store.HopGraphKindServer, ServerID: a1, IsRoot: true, ListenPort: 10443},
		{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectSelf, Action: store.TriggerActionBanBanned},
		{Kind: store.HopGraphKindServer, ServerID: a2, ListenPort: 443},
		{Kind: store.HopGraphKindTrigger, Subject: store.TriggerSubjectRoot, Action: store.TriggerActionRecovered, Priority: 1},
	}, []store.ChainHopGraphEdge{{FromNode: 0, ToNode: 1}, {FromNode: 1, ToNode: 2}, {FromNode: 3, ToNode: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertServerBanWatch(ctx, store.ServerBanWatch{ServerID: a1, LossStreak: 12, State: store.BanStateBanned, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Orchestrator().EvaluateChain(ctx, chainID); err != nil {
		t.Fatal(err)
	}
	check := func() {
		chain, err := st.ChainByID(ctx, chainID)
		if err != nil {
			t.Fatal(err)
		}
		dto, err := srv.toChainDTO(httptest.NewRequest("GET", "/api/chain/list", nil), *chain)
		if err != nil {
			t.Fatal(err)
		}
		orch := dto.Hops[0].Orchestration
		if dto.Hops[0].ServerID != a2 || orch.ActiveServerID != a2 || !orch.Triggered {
			t.Fatalf("hop=%+v orchestration=%+v", dto.Hops[0], orch)
		}
		for _, n := range orch.Nodes {
			if n.Kind == store.HopGraphKindServer && n.Active != (n.ServerID == a2) {
				t.Fatalf("wrong active node: %+v", n)
			}
		}
		if len(dto.FailoverEvents) != 1 || dto.FailoverEvents[0].ToServerID != a2 {
			t.Fatalf("events: %+v", dto.FailoverEvents)
		}
	}
	check()
	publishDesired(t, st, chainID)
	check()
}
