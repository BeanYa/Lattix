package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/shared"
)

func TestOpenAppliesPerformancePragmasAndWALReadPool(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pragmas.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	checks := []struct {
		pragma string
		want   string
	}{
		{"PRAGMA journal_mode", "wal"},
		{"PRAGMA synchronous", "1"},
		{"PRAGMA cache_size", "-65536"},
		{"PRAGMA temp_store", "2"},
		{"PRAGMA mmap_size", "268435456"},
		{"PRAGMA wal_autocheckpoint", "1000"},
	}
	for _, check := range checks {
		var got string
		if err := st.db.QueryRowContext(ctx, check.pragma).Scan(&got); err != nil {
			t.Fatalf("%s: %v", check.pragma, err)
		}
		if !strings.EqualFold(got, check.want) {
			t.Fatalf("%s = %q, want %q", check.pragma, got, check.want)
		}
	}
	if got := st.db.Stats().MaxOpenConnections; got != sqliteReadPoolSize {
		t.Fatalf("max open connections = %d, want %d", got, sqliteReadPoolSize)
	}

	// 写事务持有写锁时，普通只读查询（不抢写锁）仍应能经读池连接完成。
	tx, err := st.beginImmediate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE settings SET value = value WHERE 1=0`); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, readErr := st.GetSetting(ctx, "non_cached_probe_key")
		readDone <- readErr
	}()
	select {
	case readErr := <-readDone:
		if readErr != nil {
			t.Fatalf("read during write tx: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read query blocked behind write transaction (DSN still uses _txlock=immediate?)")
	}

	mem, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if got := mem.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("memory max open connections = %d, want 1", got)
	}
	if err := mem.SetSetting(ctx, "probe", "ok"); err != nil {
		t.Fatal(err)
	}
	if got, err := mem.GetSetting(ctx, "probe"); err != nil || got != "ok" {
		t.Fatalf("memory setting = %q, %v", got, err)
	}
}

func TestPerformanceIndexesMigration(t *testing.T) {
	expected := map[string][]string{
		"idx_chain_hops_chain_seq":                        {"chain_id", "seq"},
		"idx_chain_hops_server_chain_seq":                 {"server_id", "chain_id", "seq"},
		"idx_commands_server_status_id":                   {"server_id", "status", "id"},
		"idx_traffic_stats_daily_dim_type_date":           {"dim_type", "usage_date"},
		"idx_chain_traffic_daily_date_chain_hop":          {"usage_date", "chain_id", "hop_id"},
		"idx_server_metric_history_sampled":               {"sampled_at"},
		"idx_server_metric_history_active_server_sampled": {"latency_probe_active", "server_id", "sampled_at"},
		"idx_user_nodes_node_user":                        {"node_id", "user_id"},
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "indexes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 40 {
		t.Fatalf("schema version = %d (schemaVersion=%d), want 40", version, schemaVersion)
	}
	verifyIndexes := func(db *sql.DB) {
		t.Helper()
		for name, wantColumns := range expected {
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("index %s missing", name)
			}
			rows, err := db.Query(`PRAGMA index_info(` + name + `)`)
			if err != nil {
				t.Fatal(err)
			}
			var columns []string
			for rows.Next() {
				var seqno, cid int
				var column string
				if err := rows.Scan(&seqno, &cid, &column); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				columns = append(columns, column)
			}
			rows.Close()
			if strings.Join(columns, ",") != strings.Join(wantColumns, ",") {
				t.Fatalf("index %s columns = %v, want %v", name, columns, wantColumns)
			}
		}
	}
	verifyIndexes(st.db)

	// 关键热点查询的查询计划必须命中新索引。
	planChecks := []struct {
		query string
		index string
	}{
		{`EXPLAIN QUERY PLAN SELECT node_id FROM user_nodes WHERE node_id = 1`, "idx_user_nodes_node_user"},
		{`EXPLAIN QUERY PLAN SELECT id FROM commands WHERE server_id = 1 AND status = 'queued' ORDER BY id`, "idx_commands_server_status_id"},
		{`EXPLAIN QUERY PLAN SELECT usage_date FROM traffic_stats_daily WHERE dim_type = 'user' AND usage_date >= '2026-01-01' AND usage_date < '2026-02-01'`, "idx_traffic_stats_daily_dim_type_date"},
		{`EXPLAIN QUERY PLAN SELECT id FROM chain_hops WHERE chain_id = 1 ORDER BY seq`, "idx_chain_hops_chain_seq"},
		{`EXPLAIN QUERY PLAN SELECT id FROM server_metric_history WHERE latency_probe_active = 1 AND server_id = 1 ORDER BY sampled_at DESC`, "idx_server_metric_history_active_server_sampled"},
		{`EXPLAIN QUERY PLAN SELECT chain_id FROM chain_traffic_daily WHERE usage_date = '2026-01-01'`, "idx_chain_traffic_daily_date_chain_hop"},
	}
	for _, check := range planChecks {
		rows, err := st.db.Query(check.query)
		if err != nil {
			t.Fatalf("%s: %v", check.query, err)
		}
		var detail string
		for rows.Next() {
			var id, parent, notused int
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
		}
		rows.Close()
		if !strings.Contains(detail, check.index) {
			t.Fatalf("query plan %q = %q, want index %s", check.query, detail, check.index)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 模拟 v38 存量库：删除 v39 索引后重开，迁移必须补建索引并升级 user_version。
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for name := range expected {
		if _, err := raw.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 38`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 40 {
		t.Fatalf("migrated version = %d (schemaVersion=%d), want 40", version, schemaVersion)
	}
	verifyIndexes(st.db)
}

func TestApplyTrafficSnapshotAggregatesAndConstantQueryCount(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "perf", Address: "perf.example.com",
		BootstrapToken: "perf-token", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	// 同一帧重复 counter key：按顺序在内存折算增量并聚合，最终结果等于最后一帧绝对值。
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "inst-1", []TrafficCounterSnapshot{
		{User: "u1", Up: 100, Down: 10},
		{User: "u1", Up: 250, Down: 40},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "inst-1", []TrafficCounterSnapshot{
		{User: "u1", Up: 300, Down: 50},
	}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	total, err := st.UserTraffic(ctx, "u1")
	if err != nil || total.Up != 300 || total.Down != 50 {
		t.Fatalf("user traffic = %+v err=%v, want 300/50", total, err)
	}
	var statUp, statDown int64
	if err := st.db.QueryRow(`SELECT up, down FROM traffic_stats_daily
		WHERE server_id=? AND dim_type='user' AND dim_id='u1' AND usage_date=?`,
		serverID, now.Format("2006-01-02")).Scan(&statUp, &statDown); err != nil {
		t.Fatal(err)
	}
	if statUp != 300 || statDown != 50 {
		t.Fatalf("daily user stat = %d/%d, want 300/50", statUp, statDown)
	}
	var bucketSumUp int64
	if err := st.db.QueryRow(`SELECT COALESCE(SUM(up),0) FROM traffic_stats_bucket
		WHERE server_id=? AND dim_type='user' AND dim_id='u1'`, serverID).Scan(&bucketSumUp); err != nil {
		t.Fatal(err)
	}
	if bucketSumUp != 300 {
		t.Fatalf("bucket sum up = %d, want 300", bucketSumUp)
	}

	// 计数器数量从 1 增至 200，单帧 SQL 查询/事务次数必须保持常量级。
	one := []TrafficCounterSnapshot{{User: "single", Up: 1, Down: 1}}
	many := make([]TrafficCounterSnapshot, 200)
	for i := range many {
		many[i] = TrafficCounterSnapshot{User: "bulk-" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Up: int64(i + 1), Down: int64(i + 1)}
	}
	st.ResetQueryCount()
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "inst-2", one, now); err != nil {
		t.Fatal(err)
	}
	countOne := st.QueryCount()
	st.ResetQueryCount()
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "inst-3", many, now); err != nil {
		t.Fatal(err)
	}
	countMany := st.QueryCount()
	if countOne <= 0 || countOne != countMany || countMany > 10 {
		t.Fatalf("ApplyTrafficSnapshot query count: one=%d many=%d, want equal and <=10", countOne, countMany)
	}
	var rows int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM traffic WHERE user_uuid LIKE 'bulk-%'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 200 {
		t.Fatalf("bulk user traffic rows = %d, want 200", rows)
	}
}

func TestSettingsCachesInvalidatePrecisely(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.ResetQueryCount()
	if _, err := st.GetSetting(ctx, SettingTrafficTimezone); err != nil {
		t.Fatal(err)
	}
	firstCount := st.QueryCount()
	if _, err := st.GetSetting(ctx, SettingTrafficTimezone); err != nil {
		t.Fatal(err)
	}
	if got := st.QueryCount(); got != firstCount {
		t.Fatalf("cached GetSetting issued extra queries: %d -> %d", firstCount, got)
	}
	if err := st.SetSetting(ctx, SettingTrafficTimezone, "UTC"); err != nil {
		t.Fatal(err)
	}
	name, loc := st.TrafficLocation(ctx)
	if name != "UTC" || loc == nil || loc.String() != "UTC" {
		t.Fatalf("traffic location after SetSetting = %q/%v, want UTC", name, loc)
	}
	if err := st.SetSetting(ctx, SettingTimezone, "UTC"); err != nil {
		t.Fatal(err)
	}
	if loc := st.TimezoneLocation(ctx); loc == nil || loc.String() != "UTC" {
		t.Fatalf("timezone location after SetSetting = %v, want UTC", loc)
	}

	// 默认 Agent/Server 设置同样缓存，并在更新方法后失效。
	st.ResetQueryCount()
	if _, err := st.AgentSettings(ctx); err != nil {
		t.Fatal(err)
	}
	agentQueries := st.QueryCount()
	if _, err := st.AgentSettings(ctx); err != nil {
		t.Fatal(err)
	}
	if st.QueryCount() != agentQueries {
		t.Fatal("AgentSettings cache not reused")
	}
	desired := shared.DefaultAgentSettings()
	desired.Reconnect.Mode = shared.ReconnectModeLimited
	updated, err := st.UpdateAgentSettings(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	after, err := st.AgentSettings(ctx)
	if err != nil || after.Revision != updated.Revision || after.Reconnect.Mode != shared.ReconnectModeLimited {
		t.Fatalf("AgentSettings after update = %+v, %v", after, err)
	}
	if _, rev, err := st.DefaultServerSettings(ctx); err != nil || rev <= 0 {
		t.Fatalf("default server settings: rev=%d err=%v", rev, err)
	}
	rev, err := st.UpdateDefaultServerSettings(ctx, shared.ServerSettings{XrayVersion: ptrString("v1.8.24")})
	if err != nil {
		t.Fatal(err)
	}
	settings, gotRev, err := st.DefaultServerSettings(ctx)
	if err != nil || gotRev != rev || settings.XrayVersion == nil || *settings.XrayVersion != "v1.8.24" {
		t.Fatalf("default server settings after update = %+v rev=%d err=%v", settings, gotRev, err)
	}

	// PanelInstanceID 初始化后为只读内存缓存：重复读取不走 SQL。
	st.ResetQueryCount()
	firstID, err := st.PanelInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st.ResetQueryCount()
	secondID, err := st.PanelInstanceID(ctx)
	if err != nil || secondID != firstID || st.QueryCount() != 0 {
		t.Fatalf("PanelInstanceID cache: first=%q second=%q queries=%d err=%v", firstID, secondID, st.QueryCount(), err)
	}
}

func TestSettingsCachesConcurrentReadsAndInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = st.AgentSettings(ctx)
				_, _, _ = st.DefaultServerSettings(ctx)
				_, _ = st.GetSetting(ctx, SettingTimezone)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = st.SetSetting(ctx, SettingTimezone, "UTC")
			_ = st.SetSetting(ctx, SettingTimezone, "Asia/Shanghai")
		}
	}()
	wg.Wait()
}

func ptrString(value string) *string { return &value }

func TestApplyTrafficSnapshotReloadsPublishedChainMultiplierEachFrame(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChain(t, st, "reload-chain")
	hops, err := st.ChainHops(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	var exitServerID, exitHopID, nodeID int64
	for _, hop := range hops {
		if hop.NodeID != 0 {
			exitServerID, exitHopID, nodeID = hop.ServerID, hop.ID, hop.NodeID
		}
	}
	if nodeID == 0 {
		t.Fatal("fixture chain has no service node hop")
	}
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	if err := st.ApplyTrafficSnapshot(ctx, exitServerID, "reload-inst",
		[]TrafficCounterSnapshot{{NodeID: nodeID, Up: 100, Down: 0}}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainTrafficMultiplier(ctx, chainID, 2000); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyTrafficSnapshot(ctx, exitServerID, "reload-inst",
		[]TrafficCounterSnapshot{{NodeID: nodeID, Up: 200, Down: 0}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	totals, err := st.ChainTrafficTotals(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	byHop := map[int64]ChainTraffic{}
	for _, total := range totals {
		byHop[total.HopID] = total
	}
	// 入口共享端点链：服务节点计数记到出口跳。第一帧倍率 1.0：raw 100 effective 100；
	// 第二帧重新加载链表倍率 2.0：增量 raw 100 effective 200，累计 raw 200 effective 300。
	if got := byHop[exitHopID]; got.RawUp != 200 || got.EffectiveUp != 300 {
		t.Fatalf("exit hop traffic after multiplier change = %+v, want raw 200 effective 300", got)
	}
}

func TestOpenUpgradesLegacyMetricHistoryMissingLatencyProbeColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-metric-history.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO server_metric_history (server_id, sampled_at) VALUES (1, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`ALTER TABLE server_metric_history DROP COLUMN latency_probe_active`); err != nil {
		t.Fatalf("prepare legacy metric history schema: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 38`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// 旧库缺 latency_probe_active 列：Open 必须在建 v39 索引前先迁移列，不得启动崩溃。
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open legacy db without latency_probe_active: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	var version int
	if err := st.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 40 {
		t.Fatalf("schema version = %d (schemaVersion=%d), want 40", version, schemaVersion)
	}
	assertColumns(t, st.db, "server_metric_history", "latency_probe_active")
	var rows, active int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(latency_probe_active), -1) FROM server_metric_history`).Scan(&rows, &active); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || active != 1 {
		t.Fatalf("legacy metric history rows=%d latency_probe_active=%d, want 1/1", rows, active)
	}
	for _, index := range []string{"idx_server_metric_history_sampled", "idx_server_metric_history_active_server_sampled"} {
		var count int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("index %s missing after legacy migration", index)
		}
	}
}

func TestDefaultServerSettingsReturnsDeepCopy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first, _, err := st.DefaultServerSettings(ctx)
	if err != nil || first.XrayVersion == nil {
		t.Fatalf("initial defaults = %+v err=%v", first, err)
	}
	*first.XrayVersion = "mutated-by-caller"
	second, _, err := st.DefaultServerSettings(ctx)
	if err != nil || second.XrayVersion == nil {
		t.Fatalf("cached defaults = %+v err=%v", second, err)
	}
	if *second.XrayVersion == "mutated-by-caller" {
		t.Fatal("caller mutation leaked into cached DefaultServerSettings pointer")
	}
	if *second.XrayVersion != "latest" {
		t.Fatalf("cached default xray version = %q, want latest", *second.XrayVersion)
	}
	// 更新后返回的新值也必须与缓存隔离。
	rev, err := st.UpdateDefaultServerSettings(ctx, shared.ServerSettings{XrayVersion: ptrString("v1.8.24")})
	if err != nil {
		t.Fatal(err)
	}
	third, gotRev, err := st.DefaultServerSettings(ctx)
	if err != nil || gotRev != rev || third.XrayVersion == nil || *third.XrayVersion != "v1.8.24" {
		t.Fatalf("updated defaults = %+v rev=%d err=%v", third, gotRev, err)
	}
	*third.XrayVersion = "another-mutation"
	fourth, _, _ := st.DefaultServerSettings(ctx)
	if fourth.XrayVersion == nil || *fourth.XrayVersion != "v1.8.24" {
		t.Fatalf("mutation after update leaked into cache: %+v", fourth)
	}
}

func TestSettingCacheGenerationRejectsStaleWriteBack(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting(ctx, SettingTimezone, "Asia/Shanghai"); err != nil {
		t.Fatal(err)
	}
	_ = st.GetSetting // ensure method exists for compile
	gen := st.settingsGeneration()
	// 模拟慢读穿：旧读取在写操作之后尝试回填旧值必须被 generation 校验拒绝。
	if err := st.SetSetting(ctx, SettingTimezone, "UTC"); err != nil {
		t.Fatal(err)
	}
	if st.cacheSettingIfGeneration(SettingTimezone, "Asia/Shanghai", gen) {
		t.Fatal("stale setting write-back was accepted after invalidation")
	}
	got, err := st.GetSetting(ctx, SettingTimezone)
	if err != nil || got != "UTC" {
		t.Fatalf("setting after rejected stale write-back = %q err=%v, want UTC", got, err)
	}
	loc := st.TimezoneLocation(ctx)
	if loc == nil || loc.String() != "UTC" {
		t.Fatalf("TimezoneLocation = %v, want UTC", loc)
	}
}

func TestAgentAndServerDefaultInitializationRaceWithUpdates(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	desiredAgent := shared.DefaultAgentSettings()
	desiredAgent.Reconnect.Mode = shared.ReconnectModeLimited
	desiredServer := shared.ServerSettings{XrayVersion: ptrString("v1.8.24")}
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.AgentSettings(ctx); err != nil {
				errCh <- err
			}
			if _, _, err := st.DefaultServerSettings(ctx); err != nil {
				errCh <- err
			}
			_, _ = st.ExchangeRates(ctx)
			_, _ = st.ListCustomExchangeRates(ctx)
		}()
	}
	var updatedRev int64
	var updateErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		updated, err := st.UpdateAgentSettings(ctx, desiredAgent)
		if err != nil {
			updateErr = err
			return
		}
		if updated.Revision != 2 {
			t.Errorf("updated agent revision = %d, want 2", updated.Revision)
		}
		rev, err := st.UpdateDefaultServerSettings(ctx, desiredServer)
		if err != nil {
			updateErr = err
			return
		}
		updatedRev = rev
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent defaults read: %v", err)
	}
	if updateErr != nil {
		t.Fatalf("concurrent update: %v", updateErr)
	}
	agent, err := st.AgentSettings(ctx)
	if err != nil || agent.Revision != 2 || agent.Reconnect.Mode != shared.ReconnectModeLimited {
		t.Fatalf("agent settings after race = %+v err=%v, want revision 2 limited", agent, err)
	}
	serverSettings, rev, err := st.DefaultServerSettings(ctx)
	if err != nil || rev != updatedRev || serverSettings.XrayVersion == nil || *serverSettings.XrayVersion != "v1.8.24" {
		t.Fatalf("server default settings after race = %+v rev=%d want rev=%d err=%v", serverSettings, rev, updatedRev, err)
	}
}

func TestCachesConcurrentReadWriteConsistency(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.ReplaceExchangeRates(ctx, []ExchangeRate{{BaseCurrency: "EUR", QuoteCurrency: "USD", Rate: "1.10", RateDate: "2026-08-04", Source: "test", FetchedAt: "2026-08-04T00:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 80; j++ {
				_, _ = st.GetSetting(ctx, SettingTimezone)
				_ = st.TimezoneLocation(ctx)
				_, _, _ = st.DefaultServerSettings(ctx)
				_, _ = st.AgentSettings(ctx)
				_, _ = st.ExchangeRates(ctx)
				_, _ = st.ListCustomExchangeRates(ctx)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 40; j++ {
			_ = st.SetSetting(ctx, SettingTimezone, "UTC")
			_ = st.SetSetting(ctx, SettingTimezone, "Asia/Shanghai")
			_, _ = st.UpdateDefaultServerSettings(ctx, shared.ServerSettings{XrayVersion: ptrString("v1.8.24")})
			_ = st.ReplaceExchangeRates(ctx, []ExchangeRate{{BaseCurrency: "EUR", QuoteCurrency: "USD",
				Rate: "1.20", RateDate: "2026-08-04", Source: "test", FetchedAt: "2026-08-04T00:00:00Z"}})
			_ = st.ReplaceExchangeRates(ctx, []ExchangeRate{{BaseCurrency: "EUR", QuoteCurrency: "USD",
				Rate: "1.30", RateDate: "2026-08-04", Source: "test", FetchedAt: "2026-08-04T00:00:00Z"}})
		}
	}()
	wg.Wait()
	// 写入完成后缓存必须与最终数据库状态一致（不得被旧读穿写回污染）。
	var dbRate string
	if err := st.db.QueryRowContext(ctx, `SELECT rate FROM exchange_rates WHERE base_currency='EUR' AND quote_currency='USD'`).Scan(&dbRate); err != nil {
		t.Fatal(err)
	}
	rates, err := st.ExchangeRates(ctx)
	if err != nil || len(rates) != 1 || rates[0].Rate != dbRate {
		t.Fatalf("ExchangeRates after concurrent writes = %+v db=%q err=%v", rates, dbRate, err)
	}
	if err := st.SetSetting(ctx, SettingTimezone, "UTC"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetSetting(ctx, SettingTimezone); err != nil || got != "UTC" {
		t.Fatalf("GetSetting after concurrent writes = %q err=%v", got, err)
	}
	if loc := st.TimezoneLocation(ctx); loc == nil || loc.String() != "UTC" {
		t.Fatalf("TimezoneLocation after concurrent writes = %v", loc)
	}
}

func TestBatchChainLoadersSkipMalformedJSONRows(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainA, _ := newTestEndpointChain(t, st, "batch-bad-a")
	chainB, _ := newTestEndpointChain(t, st, "batch-bad-b")
	revisionID := func(chainID int64) int64 {
		var id int64
		if err := st.db.QueryRowContext(ctx, `SELECT published_revision_id FROM chains WHERE id=?`, chainID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	revA, revB := revisionID(chainA), revisionID(chainB)
	if _, err := st.db.ExecContext(ctx, `UPDATE chain_revisions SET snapshot = '{bad-json' WHERE id=?`, revA); err != nil {
		t.Fatal(err)
	}
	revisions, err := st.ChainRevisionsByIDs(ctx, []int64{revA, revB})
	if err != nil {
		t.Fatalf("ChainRevisionsByIDs should skip malformed row, got error: %v", err)
	}
	if _, ok := revisions[revA]; ok {
		t.Fatal("malformed revision should be skipped")
	}
	if rev, ok := revisions[revB]; !ok || rev.ID != revB {
		t.Fatalf("healthy revision %d lost from batch result: %+v", revB, revisions)
	}

	// 编排图批量加载：单条绑定坏 JSON 不应清空整批其他链的图。
	for _, id := range []int64{chainA, chainB} {
		if _, err := st.ReplaceChainHopGraph(ctx, id, 0, []ChainHopGraphNode{{Kind: HopGraphKindServer, ServerID: 1, IsRoot: true}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO orchestration_templates (id, name, revision, graph_json) VALUES (1, 'tpl', 1, '{"nodes":[],"edges":[]}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO orchestration_bindings (chain_id, seq, template_id, template_revision, overrides) VALUES (?, 0, 1, 1, '[]'), (?, 0, 1, 1, '{bad-json')`, chainA, chainB); err != nil {
		t.Fatal(err)
	}
	graphs, err := st.AllChainHopGraphs(ctx)
	if err != nil {
		t.Fatalf("AllChainHopGraphs should skip malformed binding: %v", err)
	}
	graphA, okA := graphs[chainA][0]
	graphB, okB := graphs[chainB][0]
	if !okA || !okB {
		t.Fatalf("graphs batch lost healthy chain data: A=%v B=%v", okA, okB)
	}
	if graphB.Binding != nil {
		t.Fatalf("malformed binding for chain B should be skipped, got %+v", graphB.Binding)
	}
	if graphA.Binding == nil || graphA.Binding.TemplateID != 1 {
		t.Fatalf("healthy binding for chain A lost: %+v", graphA.Binding)
	}
}

func TestApplyTrafficSnapshotPreloadInsideTransactionConcurrentEdit(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChain(t, st, "concurrent-snapshot")
	hops, err := st.ChainHops(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	var exitServerID, nodeID int64
	for _, hop := range hops {
		if hop.NodeID != 0 {
			exitServerID, nodeID = hop.ServerID, hop.NodeID
		}
	}
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 40; i++ {
			if err := st.ApplyTrafficSnapshot(ctx, exitServerID, "concurrent-inst",
				[]TrafficCounterSnapshot{{NodeID: nodeID, Up: int64(i * 10), Down: int64(i * 5)}}, now.Add(time.Duration(i)*time.Second)); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			multiplier := 1000
			if i%2 == 1 {
				multiplier = 1500
			}
			if err := st.SetChainTrafficMultiplier(ctx, chainID, multiplier); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent snapshot/edit error: %v", err)
	}
	totals, err := st.ChainTrafficTotals(ctx, chainID)
	if err != nil || len(totals) == 0 {
		t.Fatalf("chain traffic totals = %+v err=%v", totals, err)
	}
	var rawUp int64
	for _, total := range totals {
		if total.HopID != 0 {
			rawUp += total.RawUp
		}
	}
	if rawUp != 40*10 { // 每帧增量 10，服务器端节点计数写入出口跳
		t.Fatalf("accumulated raw up = %d, want 400", rawUp)
	}
}
