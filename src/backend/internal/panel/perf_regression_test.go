package panel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/progress"
	"lattix/backend/internal/store"
	"lattix/backend/internal/sub"
	"lattix/shared"
)

func TestListServersBatchQueryCountAndCorrectness(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	requester := &settingsRequester{online: map[int64]bool{}}
	srv := &Server{st: st, req: requester}
	createServer := func(alias string) int64 {
		t.Helper()
		id, cerr := st.CreateServer(ctx, store.ServerDraft{
			Alias: alias, Address: alias + ".example.com", BootstrapToken: "tok-" + alias,
			MachineType: store.MachineTypeDirect, CountryCode: "US",
		})
		if cerr != nil {
			t.Fatal(cerr)
		}
		return id
	}
	aID := createServer("perf-a")
	bID := createServer("perf-b")
	if _, err := st.UpdateDefaultServerSettings(ctx, shared.ServerSettings{XrayVersion: strPtr("v1.8.24")}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateServerCustomSettings(ctx, bID, &shared.ServerSettings{XrayVersion: strPtr("v1.8.10")}); err != nil {
		t.Fatal(err)
	}
	provider, err := st.CreateProvider(ctx, "provider-a", "https://provider.example")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertServerBilling(ctx, store.ServerBilling{
		ServerID: aID, Enabled: true, ProviderID: provider.ID, AmountMinor: 1234, Currency: "CNY",
		ServiceStartedOn: "2026-01-01", IntervalCount: 1, IntervalUnit: "month",
		NextRenewalOn: "2026-12-01", Status: store.BillingActive,
	}); err != nil {
		t.Fatal(err)
	}
	quota := int64(10 << 30)
	today := time.Now().In(time.Local).Format("2006-01-02")
	for _, id := range []int64{aID, bID} {
		if err := st.UpsertServerTrafficPlan(ctx, store.ServerTrafficPlan{
			ServerID: id, QuotaBytes: &quota, AccountingMode: "outbound",
			ResetAnchorOn: today, ResetCount: 1, ResetUnit: "month", TrackingStartedOn: today,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedServerNetworkUsage(t, st, aID, 2000, 5000)
	seedServerNetworkUsage(t, st, bID, 1000, 3000)

	list := func() []serverDTO {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListServers(rec, httptest.NewRequest(http.MethodGet, "/api/server/list", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list status = %d body = %s", rec.Code, rec.Body.String())
		}
		env := decodeRPC(t, rec)
		if env.Code != shared.CodeOK {
			t.Fatalf("list code = %s (%s)", env.Code, env.Message)
		}
		var out []serverDTO
		if err := json.Unmarshal(env.Data, &out); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		return out
	}
	// 预热设置缓存后测量常量查询数。
	_ = list()
	st.ResetQueryCount()
	first := list()
	countOne := st.QueryCount()
	if countOne <= 0 {
		t.Fatal("query counter not active")
	}
	for i := 0; i < 24; i++ {
		createServer(fmt.Sprintf("extra-%02d", i))
	}
	st.ResetQueryCount()
	many := list()
	countMany := st.QueryCount()
	if countMany != countOne || countMany > 25 {
		t.Fatalf("server list query count: 2 servers=%d, 26 servers=%d, want constant <=25", countOne, countMany)
	}
	if len(first) != 2 || len(many) != 26 {
		t.Fatalf("list lengths = %d/%d, want 2/26", len(first), len(many))
	}
	byID := map[int64]serverDTO{}
	for _, dto := range many {
		byID[dto.ID] = dto
	}
	a, b := byID[aID], byID[bID]
	if a.EffectiveXrayVersion != "v1.8.24" || a.CustomSettings != nil {
		t.Fatalf("server A settings = effective %q custom %+v", a.EffectiveXrayVersion, a.CustomSettings)
	}
	if b.CustomSettings == nil || b.CustomSettings.XrayVersion == nil || *b.CustomSettings.XrayVersion != "v1.8.10" ||
		b.EffectiveXrayVersion != "v1.8.10" {
		t.Fatalf("server B settings = effective %q custom %+v", b.EffectiveXrayVersion, b.CustomSettings)
	}
	if a.Billing == nil || !a.Billing.Enabled || a.Billing.Provider == nil || a.Billing.Provider.ID != provider.ID ||
		a.Billing.PublicConverted == nil || a.Billing.PublicConverted.AmountMinor != 1234 {
		t.Fatalf("server A billing = %+v", a.Billing)
	}
	if a.TrafficPlan.UsedBytes != 2000 || b.TrafficPlan.UsedBytes != 1000 ||
		a.TrafficPlan.QuotaBytes == nil || *a.TrafficPlan.QuotaBytes != quota {
		t.Fatalf("traffic plans = A:%+v B:%+v", a.TrafficPlan, b.TrafficPlan)
	}
}

func TestListChainsBatchQueryCountAndCorrectness(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := &Server{st: st, req: &settingsRequester{online: map[int64]bool{}}}
	chainID, endpointID := newTestEndpointChainStore(t, st, "perf-chain")
	list := func() []chainDTO {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListChains(rec, httptest.NewRequest(http.MethodGet, "/api/chain/list", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("chain list status = %d body = %s", rec.Code, rec.Body.String())
		}
		env := decodeRPC(t, rec)
		if env.Code != shared.CodeOK {
			t.Fatalf("chain list code = %s (%s)", env.Code, env.Message)
		}
		var out []chainDTO
		if err := json.Unmarshal(env.Data, &out); err != nil {
			t.Fatalf("decode chain list: %v", err)
		}
		return out
	}
	_ = list()
	st.ResetQueryCount()
	first := list()
	countOne := st.QueryCount()
	for i := 0; i < 12; i++ {
		newTestEndpointChainStore(t, st, fmt.Sprintf("perf-chain-%02d", i))
	}
	st.ResetQueryCount()
	many := list()
	countMany := st.QueryCount()
	if countOne <= 0 || countMany != countOne || countMany > 25 {
		t.Fatalf("chain list query count: 1 chain=%d, 13 chains=%d, want constant <=25", countOne, countMany)
	}
	if len(first) != 1 || len(many) != 13 {
		t.Fatalf("chain list lengths = %d/%d, want 1/13", len(first), len(many))
	}
	var found *chainDTO
	for i := range first {
		if first[i].ID == chainID {
			found = &first[i]
		}
	}
	if found == nil {
		t.Fatal("created chain missing from list")
	}
	if len(found.Hops) != 2 || found.EndpointID != endpointID || found.EntryPort != 20001 || found.Hops[0].ForwardPort != 10001 {
		t.Fatalf("chain DTO = %+v", *found)
	}
	if found.TrafficMultiplier != "1.000" || found.RevisionStatus == "" || found.Hops[0].ServerAlias == "" {
		t.Fatalf("chain DTO details = %+v", *found)
	}
}

func TestListUsersBatchQueryCountAndCorrectness(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChainStore(t, st, "perf-user-chain")
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "perf-node-server", Address: "node.example.com", BootstrapToken: "perf-node-token",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "perf-node", serverID, shared.ProtocolVLESS, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	aliceUUID := "11111111-2222-3333-4444-555555555555"
	aliceID, err := st.InsertUser(ctx, "alice", aliceUUID, "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, aliceID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserChains(ctx, aliceID, []int64{chainID}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddTraffic(ctx, 0, aliceUUID, 100, 200); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	srv := &Server{st: st, onlineUsers: &OnlineUsersTracker{}}
	srv.onlineUsers.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: aliceUUID, IPs: []string{"1.1.1.1", "2.2.2.2"}},
	}, now)
	// 注意快照时间使用真实当前时间，避免 FreshnessWindow 过期。
	srv.onlineUsers.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: aliceUUID, IPs: []string{"1.1.1.1", "2.2.2.2"}},
	}, time.Now().UTC())
	list := func() []userDTO {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListUsers(rec, httptest.NewRequest(http.MethodGet, "/api/user/list", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("user list status = %d body = %s", rec.Code, rec.Body.String())
		}
		env := decodeRPC(t, rec)
		if env.Code != shared.CodeOK {
			t.Fatalf("user list code = %s (%s)", env.Code, env.Message)
		}
		var out []userDTO
		if err := json.Unmarshal(env.Data, &out); err != nil {
			t.Fatalf("decode user list: %v", err)
		}
		return out
	}
	_ = list()
	st.ResetQueryCount()
	first := list()
	countOne := st.QueryCount()
	for i := 0; i < 20; i++ {
		if _, err := st.InsertUser(ctx, fmt.Sprintf("bulk-%02d", i),
			fmt.Sprintf("22222222-2222-3333-4444-%012d", i),
			fmt.Sprintf("bulk-token-%02d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	st.ResetQueryCount()
	many := list()
	countMany := st.QueryCount()
	if countOne <= 0 || countMany != countOne || countMany > 25 {
		t.Fatalf("user list query count: 1 user=%d, 21 users=%d, want constant <=25", countOne, countMany)
	}
	if len(first) != 1 || len(many) != 21 {
		t.Fatalf("user list lengths = %d/%d, want 1/21", len(first), len(many))
	}
	alice := first[0]
	if len(alice.NodeIDs) != 1 || alice.NodeIDs[0] != nodeID {
		t.Fatalf("alice node_ids = %v", alice.NodeIDs)
	}
	if len(alice.ChainIDs) != 1 || alice.ChainIDs[0] != chainID ||
		len(alice.EffectiveChainIDs) != 1 || alice.EffectiveChainIDs[0] != chainID {
		t.Fatalf("alice chains = %v effective=%v", alice.ChainIDs, alice.EffectiveChainIDs)
	}
	if alice.Traffic == nil || alice.Traffic.Up != 100 || alice.Traffic.Down != 200 {
		t.Fatalf("alice traffic = %+v", alice.Traffic)
	}
	if alice.OnlineConnections != 2 {
		t.Fatalf("alice online connections = %d, want 2", alice.OnlineConnections)
	}
	if alice.Routing.Mode != store.SubscriptionModeSuggested || alice.ExternalSubscriptions == nil {
		t.Fatalf("alice routing=%+v external=%v", alice.Routing, alice.ExternalSubscriptions)
	}
	if alice.SubscriptionSnapshot.Status != store.SubscriptionGenerationMissing {
		t.Fatalf("alice snapshot = %+v", alice.SubscriptionSnapshot)
	}
}

func TestStatsTrafficOverviewQuotaUsesOneGroupedQuery(t *testing.T) {
	ctx := context.Background()
	st, serverAPI, aID, bID, userUUID := statsFixture(t)
	seedStatsTraffic(t, st, aID, bID, userUUID)
	quota := int64(10 << 30)
	seedTrafficPlan(t, st, aID, &quota, "outbound")
	seedTrafficPlan(t, st, bID, &quota, "bidirectional")
	seedServerNetworkUsage(t, st, aID, 2000, 5000)
	seedServerNetworkUsage(t, st, bID, 1000, 3000)
	call := func() rpcEnvelope {
		t.Helper()
		return callStatsHandler(t, serverAPI, serverAPI.handleStatsTrafficOverview, "")
	}
	warm := call()
	if warm.Code != "OK" {
		t.Fatalf("warm overview code = %s (%s)", warm.Code, warm.Message)
	}
	st.ResetQueryCount()
	env := call()
	countTwo := st.QueryCount()
	if countTwo <= 0 {
		t.Fatal("query counter not active")
	}
	var data struct {
		TrafficQuota trafficQuotaSummaryDTO `json:"traffic_quota"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.TrafficQuota.UsedBytes != 6000 || data.TrafficQuota.TotalAvailableBytes != 2*quota ||
		data.TrafficQuota.LimitedServers != 2 {
		t.Fatalf("quota summary = %+v", data.TrafficQuota)
	}
	// 再增加 12 台带计划/用量的服务器：额度汇总仍走一次聚合查询，整体查询数不变。
	newIDs := make([]int64, 0, 12)
	for i := 0; i < 12; i++ {
		id, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: fmt.Sprintf("quota-%02d", i), Address: fmt.Sprintf("quota-%02d.example.com", i),
			BootstrapToken: fmt.Sprintf("quota-token-%02d", i), MachineType: store.MachineTypeDirect, CountryCode: "US",
		})
		if err != nil {
			t.Fatal(err)
		}
		seedTrafficPlan(t, st, id, &quota, "outbound")
		seedServerNetworkUsage(t, st, id, 100, 100)
		newIDs = append(newIDs, id)
	}
	_ = newIDs
	st.ResetQueryCount()
	env = call()
	countMany := st.QueryCount()
	if countMany != countTwo || countMany > 25 {
		t.Fatalf("overview query count: 2 servers=%d, 14 servers=%d, want constant <=25", countTwo, countMany)
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.TrafficQuota.UsedBytes != 6000+12*100 || data.TrafficQuota.TotalAvailableBytes != 14*quota ||
		data.TrafficQuota.LimitedServers != 14 {
		t.Fatalf("quota summary with 14 servers = %+v", data.TrafficQuota)
	}
}

func TestPanelGzipHandlerCompressesLargeJSONOnly(t *testing.T) {
	srv := &Server{}
	srv.routePolicies = map[string]logging.LogPolicy{}
	srv.debugRoutes = map[string]bool{}
	srv.methodFallbacks = map[string]bool{}
	mux := http.NewServeMux()
	srv.registerRPC(mux, http.MethodGet, "/api/perf/gzip-large", rpcRouteOptions{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("x", 4096) + `"}`))
	})
	srv.registerRPC(mux, http.MethodGet, "/api/perf/gzip-small", rpcRouteOptions{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	request := func(path, acceptEncoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	compressed := request("/api/perf/gzip-large", "gzip, deflate")
	if compressed.Code != http.StatusOK || compressed.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("large response status=%d encoding=%q", compressed.Code, compressed.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(compressed.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", compressed.Header().Get("Vary"))
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decoded, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !strings.Contains(string(decoded), strings.Repeat("x", 4096)) {
		t.Fatalf("gzip payload decode err=%v len=%d", err, len(decoded))
	}
	plain := request("/api/perf/gzip-large", "")
	if plain.Header().Get("Content-Encoding") != "" || !strings.Contains(plain.Body.String(), strings.Repeat("x", 4096)) {
		t.Fatalf("no Accept-Encoding must stay uncompressed: encoding=%q", plain.Header().Get("Content-Encoding"))
	}
	small := request("/api/perf/gzip-small", "gzip")
	if small.Header().Get("Content-Encoding") != "" || small.Body.String() != `{"ok":true}` {
		t.Fatalf("small response encoding=%q body=%q", small.Header().Get("Content-Encoding"), small.Body.String())
	}
}

func strPtr(v string) *string { return &v }

func TestChainListBatchDTOMatchesPerChainDTO(t *testing.T) {
	ctx := context.Background()
	srv, st, _, chainID, _, _, _, _ := setupAutoTestChain(t)
	if _, err := st.RecordChainFailoverEvent(ctx, store.ChainFailoverEvent{
		ChainID: chainID, Seq: 0, FromServerID: 1, ToServerID: 2,
		ReasonCode: store.FailoverReasonManualSwitch, ReasonDetail: "perf-check",
	}); err != nil {
		t.Fatal(err)
	}
	hops, err := st.ChainHops(ctx, chainID)
	if err != nil || len(hops) == 0 {
		t.Fatalf("hops = %+v err=%v", hops, err)
	}
	if err := st.ApplyTrafficSnapshot(ctx, hops[0].ServerID, "perf-inst", []store.TrafficCounterSnapshot{
		{HopID: hops[0].ID, Up: 120, Down: 240},
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	chains, err := st.ListChains(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/chain/list", nil)
	cc := srv.chainDTOContext(ctx)
	batch, err := srv.loadChainListBatch(ctx, chains)
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range chains {
		oldDTO, err := srv.toChainDTOWith(req, chain, cc)
		if err != nil {
			t.Fatal(err)
		}
		newDTO := srv.toChainDTOBatch(chain, cc, batch)
		oldJSON, err := json.Marshal(oldDTO)
		if err != nil {
			t.Fatal(err)
		}
		newJSON, err := json.Marshal(newDTO)
		if err != nil {
			t.Fatal(err)
		}
		if string(oldJSON) != string(newJSON) {
			t.Fatalf("chain %d batch DTO differs:\nold=%s\nnew=%s", chain.ID, oldJSON, newJSON)
		}
	}
}

func TestOnTelemetryMetricsThrottlesAndChecksOnlyCurrentServer(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "quota-node", Address: "quota-node.example.com", BootstrapToken: "quota-node-token",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	quota := int64(100)
	seedTrafficPlan(t, st, serverID, &quota, "outbound")
	seedServerNetworkUsage(t, st, serverID, 500, 100) // outbound 500 >= 100 → 耗尽
	orch := newAutoOrchestrator(&Server{st: st})
	orch.quotaCheckInterval = 10 * time.Second
	orch.OnTelemetryMetrics(ctx, serverID)
	select {
	case ev := <-orch.events:
		if ev.Kind != HealthEventQuotaCheck || ev.ServerID != serverID {
			t.Fatalf("event = %+v, want quota_check for server %d", ev, serverID)
		}
	default:
		t.Fatal("exhausted quota did not emit quota_check event")
	}
	st.ResetQueryCount()
	orch.OnTelemetryMetrics(ctx, serverID)
	if got := st.QueryCount(); got != 0 {
		t.Fatalf("throttled OnTelemetryMetrics issued %d queries, want 0", got)
	}
	// 关闭节流重新检查：只查当前 server 的 plan（新增多台服务器不应增加本机查询数）。
	for i := 0; i < 20; i++ {
		id, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: fmt.Sprintf("other-%02d", i), Address: fmt.Sprintf("other-%02d.example.com", i),
			BootstrapToken: fmt.Sprintf("other-token-%02d", i), MachineType: store.MachineTypeDirect, CountryCode: "US",
		})
		if err != nil {
			t.Fatal(err)
		}
		seedTrafficPlan(t, st, id, &quota, "outbound")
	}
	orch.quotaCheckInterval = 0
	st.ResetQueryCount()
	orch.OnTelemetryMetrics(ctx, serverID)
	if got := st.QueryCount(); got == 0 || got > 6 {
		t.Fatalf("OnTelemetryMetrics queries = %d, want <=6 (single server plan/usage only)", got)
	}
}

func TestRegenerateAllSubscriptionsForcesUnchangedUsers(t *testing.T) {
	ctx := context.Background()
	st, chainID, _, _, user1, user2 := groupsFixture(t)
	for _, userID := range []int64{user1, user2} {
		if _, _, err := st.SetUserChains(ctx, userID, []int64{chainID}); err != nil {
			t.Fatal(err)
		}
	}
	subs := sub.New(st, nil, nil)
	initial1, err := subs.PublishUser(ctx, user1, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	initial2, err := subs.PublishUser(ctx, user2, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	startTestRegenerator(t, subs)
	srv := &Server{st: st, subscriptions: subs, observes: progress.NewRegistry()}
	rec := httptest.NewRecorder()
	srv.handleRegenerateAllUserSubscriptions(rec, httptest.NewRequest(http.MethodPost,
		"https://panel.example/api/user/regenerate-all-subscriptions", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("regenerate-all status = %d body = %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		file1, err1 := st.PublishedSubscriptionFile(ctx, user1, "clash")
		file2, err2 := st.PublishedSubscriptionFile(ctx, user2, "clash")
		if err1 == nil && err2 == nil && file1.Revision > initial1.Revision && file2.Revision > initial2.Revision {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual regenerate-all was skipped for unchanged users: rev1=%d (init %d) rev2=%d (init %d), errs %v/%v",
				file1.Revision, initial1.Revision, file2.Revision, initial2.Revision, err1, err2)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
