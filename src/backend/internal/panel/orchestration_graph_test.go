package panel

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"lattix/backend/internal/store"
)

type graphEnv struct {
	st    *store.Store
	chain *store.Chain
	hops  []store.ChainHop
	ids   map[string]int64
}

func newGraphEnv(t *testing.T) *graphEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "graph-val.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ids := map[string]int64{}
	for _, alias := range []string{"A1", "A2", "M1", "M2", "B1", "B2", "X1"} {
		id, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: alias, Address: "203.0.113." + alias[1:2],
			BootstrapToken: "tok-" + alias, MachineType: store.MachineTypeDirect, CountryCode: "JP",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[alias] = id
	}
	chainID, err := st.InsertChain(ctx, "GraphChain")
	if err != nil {
		t.Fatal(err)
	}
	for seq, spec := range []struct {
		alias string
		role  string
		port  int
	}{
		{"A1", store.HopRoleEntry, 443},
		{"M1", store.HopRoleMiddle, 0},
		{"B1", store.HopRoleExit, 8443},
	} {
		if _, err := st.InsertChainHop(ctx, chainID, seq, ids[spec.alias], spec.role, 0, spec.port, ""); err != nil {
			t.Fatal(err)
		}
	}
	chain, err := st.ChainByID(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	hops, err := st.ChainHops(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	return &graphEnv{st: st, chain: chain, hops: hops, ids: ids}
}

func gn(serverID int64, root bool) store.ChainHopGraphNode {
	return store.ChainHopGraphNode{Kind: store.HopGraphKindServer, ServerID: serverID, IsRoot: root}
}

func gt(subject, action string, priority int) store.ChainHopGraphNode {
	return store.ChainHopGraphNode{Kind: store.HopGraphKindTrigger, Subject: subject, Action: action, Priority: priority}
}

func gtc(subject, action string, priority int, config store.TriggerConfig) store.ChainHopGraphNode {
	return store.ChainHopGraphNode{Kind: store.HopGraphKindTrigger, Subject: subject, Action: action, Priority: priority, Config: config}
}

func intPtr(v int) *int { return &v }
func floatPtr(v float64) *float64 {
	return &v
}

func ge(from, to int) store.ChainHopGraphEdge {
	return store.ChainHopGraphEdge{FromNode: int64(from), ToNode: int64(to)}
}

func (e *graphEnv) validate(t *testing.T, seq int, nodes []store.ChainHopGraphNode, edges []store.ChainHopGraphEdge, hops ...[]store.ChainHop) error {
	t.Helper()
	useHops := e.hops
	if len(hops) > 0 {
		useHops = hops[0]
	}
	return validateHopOrchestration(context.Background(), e.st, e.chain, useHops, seq,
		store.ChainHopGraph{ChainID: e.chain.ID, Seq: seq, Nodes: nodes, Edges: edges})
}

func TestValidateHopOrchestrationAccepts(t *testing.T) {
	env := newGraphEnv(t)
	a1, a2 := env.ids["A1"], env.ids["A2"]

	t.Run("basic failover", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{gn(a1, true), gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0), gn(a2, false)}
		if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("suspected and banned share target", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanSuspected, 0),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(a2, false),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(0, 2), ge(1, 3), ge(2, 3)}
		if err := env.validate(t, 0, nodes, edges); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("recovery trigger before root", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(a2, false),
			gt(store.TriggerSubjectRoot, store.TriggerActionRecovered, 1),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2), ge(3, 0)}
		if err := env.validate(t, 0, nodes, edges); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("agent offline and traffic load default configs", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0),
			gt(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0),
			gn(a2, false),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(0, 2), ge(1, 3), ge(2, 3)}
		if err := env.validate(t, 0, nodes, edges); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("agent offline valid timeout configs", func(t *testing.T) {
		for _, cfg := range []store.TriggerConfig{
			{TimeoutValue: intPtr(10), TimeoutUnit: store.TriggerTimeoutUnitSecond},
			{TimeoutValue: intPtr(5), TimeoutUnit: store.TriggerTimeoutUnitMinute},
			{TimeoutValue: intPtr(24), TimeoutUnit: store.TriggerTimeoutUnitHour},
		} {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0, cfg),
				gn(a2, false),
			}
			if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err != nil {
				t.Fatalf("config %+v: %v", cfg, err)
			}
		}
	})

	t.Run("traffic load valid threshold configs", func(t *testing.T) {
		for _, cfg := range []store.TriggerConfig{
			{ThresholdValue: floatPtr(0.5), ThresholdUnit: store.TrafficThresholdUnitPercent},
			{ThresholdValue: floatPtr(100), ThresholdUnit: store.TrafficThresholdUnitPercent},
			{ThresholdValue: floatPtr(0.5), ThresholdUnit: store.TrafficThresholdUnitGB},
			{ThresholdValue: floatPtr(1.5), ThresholdUnit: store.TrafficThresholdUnitTB},
		} {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, cfg),
				gn(a2, false),
			}
			if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err != nil {
				t.Fatalf("config %+v: %v", cfg, err)
			}
		}
	})

	t.Run("non direct managed owner allowed for new triggers", func(t *testing.T) {
		ndEnv := newGraphEnv(t)
		if err := ndEnv.st.UpdateServerNonDirect(context.Background(), ndEnv.ids["A1"], true); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{store.TriggerActionAgentOffline, store.TriggerActionTrafficLoad} {
			nodes := []store.ChainHopGraphNode{
				gn(ndEnv.ids["A1"], true),
				gtc(store.TriggerSubjectSelf, action, 0, store.TriggerConfig{}),
				gn(ndEnv.ids["A2"], false),
			}
			if err := ndEnv.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err != nil {
				t.Fatalf("%s on non_direct: %v", action, err)
			}
		}
	})

	t.Run("empty deletes", func(t *testing.T) {
		if err := env.validate(t, 0, nil, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestValidateHopOrchestrationRejects(t *testing.T) {
	env := newGraphEnv(t)
	a1, a2, m1, b1, x1 := env.ids["A1"], env.ids["A2"], env.ids["M1"], env.ids["B1"], env.ids["X1"]

	base := func() ([]store.ChainHopGraphNode, []store.ChainHopGraphEdge) {
		return []store.ChainHopGraphNode{gn(a1, true), gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0), gn(a2, false)},
			[]store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}
	}

	t.Run("root mismatch", func(t *testing.T) {
		nodes, edges := base()
		nodes[0].ServerID = a2
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected root mismatch")
		}
	})

	t.Run("recovery with owner", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{gn(a1, true), gt(store.TriggerSubjectRoot, store.TriggerActionRecovered, 1), gn(a2, false)}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(1, 0), ge(0, 2)}
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected recovery owner rejection")
		}
	})

	t.Run("recovery target not root", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectRoot, store.TriggerActionRecovered, 1),
			gn(a2, false),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
		}
		edges := []store.ChainHopGraphEdge{ge(1, 2), ge(0, 3), ge(3, 2)}
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected recovery target rejection")
		}
	})

	t.Run("non-root cycle", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(a2, false),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanSuspected, 0),
			gn(x1, false),
			gt(store.TriggerSubjectRoot, store.TriggerActionRecovered, 1),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2), ge(2, 3), ge(3, 4), ge(4, 3)}
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected cycle rejection")
		}
	})

	t.Run("trigger with two targets", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(a2, false),
			gn(x1, false),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanSuspected, 0),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2), ge(1, 3), ge(0, 4), ge(4, 3)}
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected multi-target rejection")
		}
	})

	t.Run("duplicate condition", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(a2, false),
		}
		edges := []store.ChainHopGraphEdge{ge(0, 1), ge(0, 2), ge(1, 3), ge(2, 3)}
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected duplicate condition rejection")
		}
	})

	t.Run("priority out of range", func(t *testing.T) {
		nodes, edges := base()
		nodes[1].Priority = 10000
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected priority rejection")
		}
	})

	t.Run("cross hop reuse", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{gn(a1, true), gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0), gn(m1, false)}
		if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err == nil {
			t.Fatal("expected cross-hop rejection")
		}
	})

	t.Run("current server missing after failover", func(t *testing.T) {
		ctx := context.Background()
		if _, err := env.st.ReplaceChainHopGraph(ctx, env.chain.ID, 0, []store.ChainHopGraphNode{
			gn(a1, true), gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0), gn(a2, false),
		}, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err != nil {
			t.Fatal(err)
		}
		hops := append([]store.ChainHop(nil), env.hops...)
		hops[0].ServerID = a2
		nodes := []store.ChainHopGraphNode{gn(a1, true), gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0), gn(x1, false)}
		if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}, hops); err == nil {
			t.Fatal("expected current-server-missing rejection")
		}
	})

	t.Run("invalid address", func(t *testing.T) {
		nodes, edges := base()
		nodes[0].Address = "198.51.100.99"
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected invalid address rejection")
		}
	})

	t.Run("bad trigger combo", func(t *testing.T) {
		nodes, edges := base()
		nodes[1].Action = store.TriggerActionRecovered
		if err := env.validate(t, 0, nodes, edges); err == nil {
			t.Fatal("expected trigger combo rejection")
		}
	})

	t.Run("legacy timeout triggers rejected", func(t *testing.T) {
		for _, combo := range [][2]string{{"prev", "segment_timeout"}, {"next", "segment_timeout"}} {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gt(combo[0], combo[1], 0),
				gn(a2, false),
			}
			err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)})
			if err == nil || !strings.Contains(err.Error(), "触发器类型无效") {
				t.Fatalf("legacy %v should be rejected, got %v", combo, err)
			}
		}
	})

	t.Run("invalid agent offline configs", func(t *testing.T) {
		cases := []struct {
			name   string
			config store.TriggerConfig
		}{
			{"below 10s", store.TriggerConfig{TimeoutValue: intPtr(9), TimeoutUnit: store.TriggerTimeoutUnitSecond}},
			{"above 24h", store.TriggerConfig{TimeoutValue: intPtr(25), TimeoutUnit: store.TriggerTimeoutUnitHour}},
			{"zero", store.TriggerConfig{TimeoutValue: intPtr(0), TimeoutUnit: store.TriggerTimeoutUnitMinute}},
			{"bad unit", store.TriggerConfig{TimeoutValue: intPtr(5), TimeoutUnit: "day"}},
			{"threshold fields", store.TriggerConfig{TimeoutValue: intPtr(5), TimeoutUnit: store.TriggerTimeoutUnitMinute, ThresholdValue: floatPtr(80), ThresholdUnit: store.TrafficThresholdUnitPercent}},
		}
		for _, tc := range cases {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gtc(store.TriggerSubjectSelf, store.TriggerActionAgentOffline, 0, tc.config),
				gn(a2, false),
			}
			if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err == nil {
				t.Fatalf("%s: expected config rejection", tc.name)
			}
		}
	})

	t.Run("invalid traffic load configs", func(t *testing.T) {
		cases := []struct {
			name   string
			config store.TriggerConfig
		}{
			{"percent zero", store.TriggerConfig{ThresholdValue: floatPtr(0), ThresholdUnit: store.TrafficThresholdUnitPercent}},
			{"percent above 100", store.TriggerConfig{ThresholdValue: floatPtr(100.1), ThresholdUnit: store.TrafficThresholdUnitPercent}},
			{"GB zero", store.TriggerConfig{ThresholdValue: floatPtr(0), ThresholdUnit: store.TrafficThresholdUnitGB}},
			{"TB too large", store.TriggerConfig{ThresholdValue: floatPtr(1000000.1), ThresholdUnit: store.TrafficThresholdUnitTB}},
			{"bad unit", store.TriggerConfig{ThresholdValue: floatPtr(10), ThresholdUnit: "MB"}},
			{"timeout fields", store.TriggerConfig{ThresholdValue: floatPtr(80), ThresholdUnit: store.TrafficThresholdUnitPercent, TimeoutValue: intPtr(5), TimeoutUnit: store.TriggerTimeoutUnitMinute}},
		}
		for _, tc := range cases {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gtc(store.TriggerSubjectSelf, store.TriggerActionTrafficLoad, 0, tc.config),
				gn(a2, false),
			}
			if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err == nil {
				t.Fatalf("%s: expected config rejection", tc.name)
			}
		}
	})

	t.Run("config on ban trigger rejected", func(t *testing.T) {
		nodes := []store.ChainHopGraphNode{
			gn(a1, true),
			gtc(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0, store.TriggerConfig{TimeoutValue: intPtr(5), TimeoutUnit: store.TriggerTimeoutUnitMinute}),
			gn(a2, false),
		}
		if err := env.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err == nil {
			t.Fatal("expected unsupported config rejection")
		}
	})

	t.Run("duplicate new trigger condition", func(t *testing.T) {
		for _, action := range []string{store.TriggerActionAgentOffline, store.TriggerActionTrafficLoad} {
			nodes := []store.ChainHopGraphNode{
				gn(a1, true),
				gt(store.TriggerSubjectSelf, action, 0),
				gt(store.TriggerSubjectSelf, action, 0),
				gn(a2, false),
			}
			edges := []store.ChainHopGraphEdge{ge(0, 1), ge(0, 2), ge(1, 3), ge(2, 3)}
			if err := env.validate(t, 0, nodes, edges); err == nil {
				t.Fatalf("%s duplicate condition should be rejected", action)
			}
		}
	})

	t.Run("external owner rejected for new triggers", func(t *testing.T) {
		ctx := context.Background()
		extID, err := env.st.CreateServer(ctx, store.ServerDraft{
			Alias: "EXT", Address: "198.51.100.9", BootstrapToken: "tok-ext",
			MachineType: store.MachineTypeNAT, Kind: store.ServerKindExternal,
			ExternalLink: "socks5://u:p@socks.example.com:1080#exit",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{store.TriggerActionAgentOffline, store.TriggerActionTrafficLoad} {
			nodes := []store.ChainHopGraphNode{
				gn(b1, true),
				gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
				gn(extID, false),
				gtc(store.TriggerSubjectSelf, action, 0, store.TriggerConfig{}),
			}
			edges := []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2), ge(2, 3), ge(3, 0)}
			err := env.validate(t, 2, nodes, edges)
			if err == nil || !strings.Contains(err.Error(), "外部直链服务器没有 Agent") {
				t.Fatalf("%s external owner should be rejected, got %v", action, err)
			}
		}
	})

	t.Run("non direct owner still rejected for ban", func(t *testing.T) {
		ndEnv := newGraphEnv(t)
		if err := ndEnv.st.UpdateServerNonDirect(context.Background(), ndEnv.ids["A1"], true); err != nil {
			t.Fatal(err)
		}
		nodes := []store.ChainHopGraphNode{
			gn(ndEnv.ids["A1"], true),
			gt(store.TriggerSubjectSelf, store.TriggerActionBanBanned, 0),
			gn(ndEnv.ids["A2"], false),
		}
		if err := ndEnv.validate(t, 0, nodes, []store.ChainHopGraphEdge{ge(0, 1), ge(1, 2)}); err == nil {
			t.Fatal("expected non_direct ban rejection")
		}
	})
}
