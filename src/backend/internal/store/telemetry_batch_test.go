package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func createTelemetryTestServer(t *testing.T, st *Store, alias, token string) int64 {
	t.Helper()
	id, err := st.CreateServer(context.Background(), ServerDraft{
		Alias: alias, BootstrapToken: token, MachineType: MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApplyTelemetryBatchPersistsVersionsMetricsTrafficAtomically(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	a := createTelemetryTestServer(t, st, "a", "token-a")
	b := createTelemetryTestServer(t, st, "b", "token-b")
	// 基线指标：网卡累计 100/200，后续批量应只累加增量。
	base := ServerMetrics{
		Load1: 0.1, MemTotal: 4096, MemUsed: 1024,
		NetworkInterface: "eth0", NetworkTXBytes: 100, NetworkRXBytes: 200, UptimeSeconds: 1000,
	}
	if err := st.SaveServerMetrics(ctx, a, base, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveServerMetrics(ctx, b, base, true); err != nil {
		t.Fatal(err)
	}
	// 预热时区缓存后测量单次批量事务的查询/连接获取次数。
	if _, err := st.ServerMetricsMap(ctx); err != nil {
		t.Fatal(err)
	}
	sampledAt := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	next := ServerMetrics{
		Load1: 0.5, MemTotal: 4096, MemUsed: 2048,
		NetworkInterface: "eth0", NetworkTXBytes: 500, NetworkRXBytes: 700, UptimeSeconds: 1100,
	}
	batch := TelemetryBatch{
		ServerVersions: []TelemetryServerVersion{
			{ServerID: a, XrayVersion: "v26.10.1"},
			{ServerID: b, XrayVersion: "v26.10.2"},
		},
		Metrics: []TelemetryMetricsEntry{
			{ServerID: a, Metrics: next, LatencyProbeActive: true},
			{ServerID: b, Metrics: next, LatencyProbeActive: false},
		},
		Traffic: []TelemetryTrafficEntry{
			{ServerID: a, InstanceID: "inst-a", Counters: []TrafficCounterSnapshot{
				{User: "user-a", Up: 100, Down: 50},
				{NodeID: 11, Up: 60, Down: 30},
			}, SampledAt: sampledAt},
			{ServerID: b, InstanceID: "inst-b", Counters: []TrafficCounterSnapshot{
				{User: "user-b", Up: 200, Down: 80},
			}, SampledAt: sampledAt},
		},
	}
	// 预热服务器级时区/链目录读取路径，避免首次缓存读取影响计数断言。
	if _, err := st.TrafficByUser(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChainTrafficTotals(ctx, 0); err != nil {
		t.Fatal(err)
	}
	st.ResetQueryCount()
	if err := st.ApplyTelemetryBatch(ctx, batch); err != nil {
		t.Fatalf("ApplyTelemetryBatch: %v", err)
	}
	if got := st.QueryCount(); got > 2 {
		t.Fatalf("batch issued %d outer queries/conn acquisitions, want <= 2 (single transaction)", got)
	}

	for id, wantVersion := range map[int64]string{a: "v26.10.1", b: "v26.10.2"} {
		server, err := st.ServerByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if server.XrayVersion != wantVersion {
			t.Fatalf("server %d xray_version = %q, want %q", id, server.XrayVersion, wantVersion)
		}
	}
	metrics, err := st.ServerMetricsMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := metrics[a]; got.NetworkTXBytes != 500 || got.Load1 != 0.5 {
		t.Fatalf("server a metrics = %+v", got)
	}
	historyA, err := st.ServerMetricHistory(ctx, a, 24)
	if err != nil {
		t.Fatal(err)
	}
	historyB, err := st.ServerMetricHistory(ctx, b, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(historyA) != 2 || len(historyB) != 2 {
		t.Fatalf("metric history samples a=%d b=%d, want 2/2", len(historyA), len(historyB))
	}
	var txBytes, rxBytes int64
	if err := st.db.QueryRow(`SELECT tx_bytes, rx_bytes FROM server_network_usage_daily
		WHERE server_id=? AND usage_date=?`, a, time.Now().In(st.TimezoneLocation(ctx)).Format("2006-01-02")).
		Scan(&txBytes, &rxBytes); err != nil {
		t.Fatal(err)
	}
	if txBytes != 400 || rxBytes != 500 {
		t.Fatalf("network usage delta = %d/%d, want 400/500", txBytes, rxBytes)
	}
	userA, err := st.UserTraffic(ctx, "user-a")
	if err != nil {
		t.Fatal(err)
	}
	userB, err := st.UserTraffic(ctx, "user-b")
	if err != nil {
		t.Fatal(err)
	}
	if userA.Up != 100 || userA.Down != 50 || userB.Up != 200 || userB.Down != 80 {
		t.Fatalf("user traffic = a:%+v b:%+v", userA, userB)
	}
	byNode, err := st.TrafficByNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := byNode[11]; got.Up != 60 || got.Down != 30 {
		t.Fatalf("node traffic = %+v", got)
	}
}

func TestApplyTelemetryBatchRollsBackWholeTransactionAndRetries(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	a := createTelemetryTestServer(t, st, "a", "token-a")
	b := createTelemetryTestServer(t, st, "b", "token-b")
	// 在第二台服务器写指标历史时强制失败，验证同批次中第一台的版本/指标/流量全部回滚。
	if _, err := st.db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_b_metrics BEFORE INSERT ON server_metric_history
		WHEN NEW.server_id = %d BEGIN SELECT RAISE(ABORT, 'forced failure'); END`, b)); err != nil {
		t.Fatal(err)
	}
	sampledAt := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	batch := TelemetryBatch{
		ServerVersions: []TelemetryServerVersion{
			{ServerID: a, XrayVersion: "v1"},
			{ServerID: b, XrayVersion: "v2"},
		},
		Metrics: []TelemetryMetricsEntry{
			{ServerID: a, Metrics: ServerMetrics{Load1: 1}},
			{ServerID: b, Metrics: ServerMetrics{Load1: 2}},
		},
		Traffic: []TelemetryTrafficEntry{
			{ServerID: a, InstanceID: "inst-a", Counters: []TrafficCounterSnapshot{{User: "u", Up: 100, Down: 10}}, SampledAt: sampledAt},
		},
	}
	if err := st.ApplyTelemetryBatch(ctx, batch); err == nil {
		t.Fatal("ApplyTelemetryBatch succeeded despite forced trigger failure")
	}
	serverA, err := st.ServerByID(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if serverA.XrayVersion != "" {
		t.Fatalf("rolled back version leaked: %q", serverA.XrayVersion)
	}
	metrics, err := st.ServerMetricsMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 0 {
		t.Fatalf("rolled back metrics leaked: %+v", metrics)
	}
	total, err := st.UserTraffic(ctx, "u")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 0 || total.Down != 0 {
		t.Fatalf("rolled back traffic leaked: %+v", total)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_b_metrics`); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyTelemetryBatch(ctx, batch); err != nil {
		t.Fatalf("retry ApplyTelemetryBatch: %v", err)
	}
	total, err = st.UserTraffic(ctx, "u")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 100 || total.Down != 10 {
		t.Fatalf("retried traffic = %+v, want 100/10", total)
	}
	serverB, err := st.ServerByID(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if serverB.XrayVersion != "v2" {
		t.Fatalf("retried version = %q, want v2", serverB.XrayVersion)
	}
}

func TestApplyTelemetryBatchAppliesSequentialTrafficSegments(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	serverID := createTelemetryTestServer(t, st, "seg", "token-seg")
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	// 同事务内按顺序应用多段：同实例回退段 + 新实例段，语义与逐帧 ApplyTrafficSnapshot 一致。
	batch := TelemetryBatch{Traffic: []TelemetryTrafficEntry{
		{ServerID: serverID, InstanceID: "inst-1", Counters: []TrafficCounterSnapshot{{User: "u", Up: 100, Down: 10}}, SampledAt: now},
		{ServerID: serverID, InstanceID: "inst-1", Counters: []TrafficCounterSnapshot{{User: "u", Up: 40, Down: 5}}, SampledAt: now},
		{ServerID: serverID, InstanceID: "inst-2", Counters: []TrafficCounterSnapshot{{User: "u", Up: 30, Down: 2}}, SampledAt: now},
	}}
	if err := st.ApplyTelemetryBatch(ctx, batch); err != nil {
		t.Fatalf("ApplyTelemetryBatch: %v", err)
	}
	// 逐帧语义：inst-1 100/10 → 回退 40/5（取绝对值）→ inst-2 30/2（新实例全量）。
	total, err := st.UserTraffic(ctx, "u")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 170 || total.Down != 17 {
		t.Fatalf("sequential segment traffic = %+v, want 170/17", total)
	}
}

func TestApplyTelemetryBatchRejectsEmptyInstanceAndVersionOnlyBatch(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	serverID := createTelemetryTestServer(t, st, "v", "token-v")
	if err := st.ApplyTelemetryBatch(ctx, TelemetryBatch{
		Traffic: []TelemetryTrafficEntry{{ServerID: serverID, Counters: []TrafficCounterSnapshot{{User: "u", Up: 1}}}},
	}); err == nil {
		t.Fatal("batch with empty instance id must fail")
	}
	if err := st.ApplyTelemetryBatch(ctx, TelemetryBatch{
		ServerVersions: []TelemetryServerVersion{{ServerID: serverID, XrayVersion: "v9"}},
	}); err != nil {
		t.Fatalf("version-only batch: %v", err)
	}
	server, err := st.ServerByID(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if server.XrayVersion != "v9" {
		t.Fatalf("version-only xray_version = %q", server.XrayVersion)
	}
}
