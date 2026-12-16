package sub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

const scaleRemoteTemplateBody = `name: ScaleTemplate
groups:
  - name: Proxy
    type: select
    options: [DIRECT]
rules: []
remote_rules:
  - name: sample
    url: https://raw.githubusercontent.com/example/rules/main/sample.list
    behavior: classical
    outbound: Proxy
final: Proxy
`

const scaleRemoteRulesContent = "DOMAIN-SUFFIX,example.com\nDOMAIN-KEYWORD,example\n"

func installScaleTemplate(t *testing.T, st *store.Store) (store.SubscriptionTemplate, string) {
	t.Helper()
	ctx := context.Background()
	template := store.SubscriptionTemplate{
		ID: "scale-template", Name: "ScaleTemplate", Kind: "portable", Origin: "local",
		Content: scaleRemoteTemplateBody, ContentSHA256: contentSHA(scaleRemoteTemplateBody),
	}
	ruleSHA := contentSHA(scaleRemoteRulesContent)
	rule := store.SubscriptionTemplateRule{
		TemplateID: template.ID, TemplateSHA256: template.ContentSHA256, Name: "sample",
		SourceURL: "https://raw.githubusercontent.com/example/rules/main/sample.list",
		Content:   []byte(scaleRemoteRulesContent), ContentSHA256: ruleSHA,
	}
	if err := st.UpsertSubscriptionTemplateWithRules(ctx, template, []store.SubscriptionTemplateRule{rule}, true); err != nil {
		t.Fatal(err)
	}
	return template, ruleSHA
}

func setupScaleChainStore(t *testing.T) (*store.Store, []int64, int64) {
	t.Helper()
	ctx := context.Background()
	st, firstUser := setupChainFixture(t, true)
	assignments, err := st.UserChainAssignments(ctx, firstUser)
	if err != nil || len(assignments) == 0 {
		t.Fatalf("chain assignments = %+v, err %v", assignments, err)
	}
	chainID := assignments[0].ChainID
	servers, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var exitID int64
	for _, srv := range servers {
		if srv.Alias == "exit" {
			exitID = srv.ID
		}
	}
	if exitID == 0 {
		t.Fatal("exit server missing")
	}
	virtual, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Network: shared.NetworkTCP, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "scale-node", exitID, shared.ProtocolVLESS, nil, virtual)
	if err != nil {
		t.Fatal(err)
	}
	realized, _ := json.Marshal(shared.RealizedConfig{Port: 443, Network: shared.NetworkTCP, PublicKey: "public-key", ShortID: "abcd", ServerName: "exit.example.com"})
	if err := st.SetNodeActive(ctx, nodeID, realized); err != nil {
		t.Fatal(err)
	}
	userIDs := []int64{firstUser}
	for i := 0; i < 59; i++ {
		userID, err := st.InsertUser(ctx, fmt.Sprintf("scale-%02d", i),
			fmt.Sprintf("00000000-0000-0000-0000-1000000000%02d", i),
			fmt.Sprintf("scale-token-%02d", i), nil)
		if err != nil {
			t.Fatal(err)
		}
		userIDs = append(userIDs, userID)
	}
	for _, userID := range userIDs {
		if _, _, err := st.SetUserChains(ctx, userID, []int64{chainID}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
			t.Fatal(err)
		}
	}
	return st, userIDs, chainID
}

func TestRegenerateAllUsesSharedCatalogSnapshotConstantQueries(t *testing.T) {
	ctx := context.Background()
	st, userIDs, _ := setupScaleChainStore(t)
	template, ruleSHA := installScaleTemplate(t, st)
	if err := st.SaveSubscriptionDefaultConfig(ctx, store.SubscriptionDefaultConfig{PortableTemplateID: template.ID}); err != nil {
		t.Fatal(err)
	}
	// 预热低频设置缓存，保证两次测量的目录 SQL 基数一致（设置缓存不随用户数变化）。
	if _, err := st.SubscriptionDefaultConfig(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSetting(ctx, store.SettingPanelShort); err != nil {
		t.Fatal(err)
	}
	srv := New(st, nil, nil)
	ruleArtifactCompileCount.Store(0)

	// 先发布 10 个用户作为小批次基线，再强制全量发布 60 个用户。
	store.ResetSubscriptionCatalogStats()
	st.ResetQueryCount()
	srv.EnqueueUsersForce(userIDs[:10], "https://panel.example")
	queued := srv.takeQueued()
	if len(queued) != 10 {
		t.Fatalf("queued = %d, want 10", len(queued))
	}
	srv.publishPendingUsersPool(ctx, queued)
	loads10, catalogQueries10 := store.SubscriptionCatalogStats()
	if loads10 != 1 {
		t.Fatalf("catalog loads for 10 users = %d, want 1", loads10)
	}
	if catalogQueries10 <= 0 || catalogQueries10 > 12 {
		t.Fatalf("catalog queries for 10 users = %d, want constant <= 12", catalogQueries10)
	}
	if got := ruleArtifactCompileCount.Load(); got != 1 {
		t.Fatalf("rule compilations after first batch = %d, want 1", got)
	}

	store.ResetSubscriptionCatalogStats()
	st.ResetQueryCount()
	srv.EnqueueUsersForce(userIDs, "https://panel.example")
	queued = srv.takeQueued()
	if len(queued) != 60 {
		t.Fatalf("queued = %d, want 60", len(queued))
	}
	srv.publishPendingUsersPool(ctx, queued)
	loads60, catalogQueries60 := store.SubscriptionCatalogStats()
	if loads60 != 1 {
		t.Fatalf("catalog loads for 60 users = %d, want 1", loads60)
	}
	if catalogQueries60 != catalogQueries10 {
		t.Fatalf("catalog queries 60 users = %d, want constant %d (10 users)", catalogQueries60, catalogQueries10)
	}
	if got := ruleArtifactCompileCount.Load(); got != 1 {
		t.Fatalf("rule compilations after 60-user batch = %d, want still 1 (memory+DB cache)", got)
	}
	// 规则产物已写入 DB 内容寻址缓存（三格式各一条）。
	cached, err := st.SubscriptionRuleArtifacts(ctx, ruleSHA, subscriptionRenderVersion)
	if err != nil || len(cached) != 3 {
		t.Fatalf("rule artifact DB cache entries = %d, err %v, want 3", len(cached), err)
	}
	for _, userID := range userIDs {
		status, err := st.SubscriptionSnapshotStatus(ctx, userID)
		if err != nil || status.Status != store.SubscriptionGenerationReady {
			t.Fatalf("user %d snapshot status = %+v, err %v", userID, status, err)
		}
		file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
		if err != nil || !strings.Contains(string(file.Content), "JP直连Test") || !strings.Contains(string(file.Content), "scale-node") {
			t.Fatalf("user %d clash content invalid: err=%v", userID, err)
		}
	}
	// 单用户发布同样走一次目录快照构建路径（不退回逐用户目录查询）。
	store.ResetSubscriptionCatalogStats()
	st.ResetQueryCount()
	if _, err := srv.PublishUser(ctx, userIDs[0], "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	singleLoads, singleQueries := store.SubscriptionCatalogStats()
	if singleLoads != 1 || singleQueries != catalogQueries10 {
		t.Fatalf("single publish catalog loads/queries = %d/%d, want 1/%d", singleLoads, singleQueries, catalogQueries10)
	}
}

func TestRuleArtifactCacheSurvivesNewServerAndDeduplicatesContent(t *testing.T) {
	ctx := context.Background()
	st, userIDs, chainID := setupScaleChainStore(t)
	template, ruleSHA := installScaleTemplate(t, st)
	if err := st.SaveSubscriptionDefaultConfig(ctx, store.SubscriptionDefaultConfig{PortableTemplateID: template.ID}); err != nil {
		t.Fatal(err)
	}
	// 只用两个用户，避免无关用户干扰缓存断言。
	userA, userB := userIDs[0], userIDs[1]
	if _, _, err := st.SetUserChains(ctx, userB, []int64{chainID}); err != nil {
		t.Fatal(err)
	}
	ruleArtifactCompileCount.Store(0)
	first := New(st, nil, nil)
	if _, err := first.PublishUser(ctx, userA, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	if got := ruleArtifactCompileCount.Load(); got != 1 {
		t.Fatalf("first publish compiles = %d, want 1", got)
	}
	cached, err := st.SubscriptionRuleArtifacts(ctx, ruleSHA, subscriptionRenderVersion)
	if err != nil || len(cached) != 3 {
		t.Fatalf("DB rule artifact cache = %d entries, err %v", len(cached), err)
	}
	// 新 Server 内存缓存为空：从 DB 内容寻址缓存恢复，不重复编译规则集。
	second := New(st, nil, nil)
	if _, err := second.PublishUser(ctx, userB, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	if got := ruleArtifactCompileCount.Load(); got != 1 {
		t.Fatalf("second server publish compiled rules again: total %d, want 1 (DB cache hit)", got)
	}
	for _, userID := range []int64{userA, userB} {
		for _, format := range []string{"mihomo", "singbox", "quanx"} {
			file, err := st.SubscriptionRuleFile(ctx, userID, ruleSHA, format, "sample")
			if err != nil || len(file.Content) == 0 {
				t.Fatalf("user %d rule %s = len %d, err %v", userID, format, len(file.Content), err)
			}
		}
	}
}

// legacyPreArtifactForTest 用改造前的逐项查询渲染流程显式计算 -pre 内容，
// 用于断言按需渲染结果与旧发布产出的 -pre 100% 等价。
func legacyPreArtifactForTest(t *testing.T, srv *Server, userID int64, baseURL, format string) ([]byte, string) {
	t.Helper()
	ctx := context.Background()
	st := srv.st
	user, err := st.UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := st.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	defaultCfg, err := st.SubscriptionDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profile = store.EffectiveProfile(profile, defaultCfg)
	policy, _, template, err := srv.resolvePolicy(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	policy.disableRegionGroups = profile.DisableRegionGroups
	items, _, err := srv.itemsForUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if user.Expired || user.Disabled || user.QuotaExhausted || user.NotYetEffective(time.Now()) {
		items = nil
	}
	nodes, _, err := srv.compileNodes(ctx, items, user.UUID)
	if err != nil {
		t.Fatal(err)
	}
	panelShort := srv.panelShort(ctx)
	if _, err := expandPolicy(&policy, nodes, panelShort); err != nil {
		t.Fatal(err)
	}
	cachedRules, err := srv.cachedTemplateRules(ctx, template, policy)
	if err != nil {
		t.Fatal(err)
	}
	mihomoPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "mihomo", baseURL, user.SubToken)
	if err != nil {
		t.Fatal(err)
	}
	singboxPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "singbox", baseURL, user.SubToken)
	if err != nil {
		t.Fatal(err)
	}
	quanxPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "quanx", baseURL, user.SubToken)
	if err != nil {
		t.Fatal(err)
	}
	override := func(format string) (store.SubscriptionTemplate, bool) {
		id := ""
		switch format {
		case "clash":
			id = profile.MihomoTemplateID
		case "singbox":
			id = profile.SingboxTemplateID
		case "quanx-config":
			id = profile.QuanXTemplateID
		}
		if id == "" {
			return store.SubscriptionTemplate{}, false
		}
		template, err := st.SubscriptionTemplateByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return template, true
	}
	switch format {
	case "clash":
		if native, ok := override("clash"); ok {
			pre, _, err := applyNativeTemplateFull("clash", native.Content, mihomoPolicy, nodes, panelShort)
			if err != nil {
				t.Fatal(err)
			}
			return pre, "text/yaml; charset=utf-8"
		}
		pre, err := renderMihomoPre(mihomoPolicy).artifact()
		if err != nil {
			t.Fatal(err)
		}
		return pre, "text/yaml; charset=utf-8"
	case "singbox":
		if native, ok := override("singbox"); ok {
			pre, _, err := applyNativeTemplateFull("singbox", native.Content, singboxPolicy, nodes, panelShort)
			if err != nil {
				t.Fatal(err)
			}
			return pre, "application/json; charset=utf-8"
		}
		pre, err := renderSingboxPre(singboxPolicy).artifact()
		if err != nil {
			t.Fatal(err)
		}
		return pre, "application/json; charset=utf-8"
	case "quanx":
		return []byte(renderQuanXNodesPre()), "text/plain; charset=utf-8"
	case "quanx-config":
		if native, ok := override("quanx-config"); ok {
			pre, _, err := applyNativeTemplateFull("quanx-config", native.Content, quanxPolicy, nodes, panelShort)
			if err != nil {
				t.Fatal(err)
			}
			return pre, "text/plain; charset=utf-8"
		}
		return renderQuanXConfigPre(quanxPolicy).artifact(), "text/plain; charset=utf-8"
	case "links":
		return renderLinksPre(items, user.UUID).artifact(), "text/plain; charset=utf-8"
	default:
		t.Fatalf("unsupported format %s", format)
		return nil, ""
	}
}

func TestOnDemandPreEquivalentToLegacyOutputAndHTTPConditional(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	template, _ := installScaleTemplate(t, st)
	nativeMihomo := `proxies:
  - __LATTIX-NODES__
  - __OUTTER-SUBS-NODES__
proxy-groups:
  - {name: Main, type: select, proxies: [__LATTIX_ALL__]}
rules:
  - MATCH,Main
`
	nativeSingbox := `{"outbounds":[{"type":"selector","tag":"Main","outbounds":["__LATTIX_ALL__"]}],"route":{"final":"Main"}}`
	nativeQuanx := "# Native QuanX\n__LATTIX_SERVERS__\n[policy]\n__LATTIX-GROUP__\nstatic=Main, DIRECT\n[filter_local]\nFINAL,Main\n"
	for _, item := range []struct{ id, kind, content string }{
		{"native-mihomo", "mihomo", nativeMihomo},
		{"native-singbox", "singbox", nativeSingbox},
		{"native-quanx", "quanx", nativeQuanx},
	} {
		if err := st.UpsertSubscriptionTemplate(ctx, store.SubscriptionTemplate{
			ID: item.id, Name: item.id, Kind: item.kind, Origin: "local", Content: item.content, ContentSHA256: contentSHA(item.content),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveUserSubscriptionProfile(ctx, store.SubscriptionProfile{
		UserID: userID, Mode: store.SubscriptionModeTemplate, Preset: "balanced",
		CategoriesJSON: `["ai"]`, PortableTemplateID: template.ID,
		MihomoTemplateID: "native-mihomo", SingboxTemplateID: "native-singbox", QuanXTemplateID: "native-quanx",
		GenerationStatus: store.SubscriptionGenerationMissing,
	}); err != nil {
		t.Fatal(err)
	}
	srv := New(st, nil, nil)
	result, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != len(subscriptionFormats) {
		t.Fatalf("published visible files = %d, want %d (no -pre persisted)", len(result.Files), len(subscriptionFormats))
	}
	for _, format := range subscriptionFormats {
		if _, ok := result.Files[format+"-pre"]; ok {
			t.Fatalf("publish result unexpectedly includes %s-pre", format)
		}
		expected, expectedType := legacyPreArtifactForTest(t, srv, userID, "https://panel.example", format)
		preFile, err := st.PublishedSubscriptionFile(ctx, userID, format+"-pre")
		if err != nil {
			t.Fatalf("on-demand pre %s: %v", format, err)
		}
		if !bytes.Equal(preFile.Content, expected) {
			t.Fatalf("on-demand pre %s differs from legacy output\nwant:\n%s\ngot:\n%s", format, expected, preFile.Content)
		}
		if preFile.ContentType != expectedType {
			t.Fatalf("pre %s content type = %q, want %q", format, preFile.ContentType, expectedType)
		}
		if preFile.Revision != result.Revision || preFile.GeneratedAt.IsZero() {
			t.Fatalf("pre %s metadata revision=%d generated=%v, want %d", format, preFile.Revision, preFile.GeneratedAt, result.Revision)
		}
		// HTTP ?format=<format>-pre：内容、Content-Type、ETag/304 与旧落盘语义一致。
		serve := func(ifNoneMatch, acceptEncoding string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/bean-token?format="+format+"-pre", nil)
			req.SetPathValue("token", "bean-token")
			if ifNoneMatch != "" {
				req.Header.Set("If-None-Match", ifNoneMatch)
			}
			if acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", acceptEncoding)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			return rec
		}
		response := serve("", "")
		if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), expected) {
			t.Fatalf("HTTP %s-pre status=%d body mismatch (len got %d want %d)", format, response.Code, response.Body.Len(), len(expected))
		}
		if gotType := response.Header().Get("Content-Type"); gotType != expectedType {
			t.Fatalf("HTTP %s-pre Content-Type = %q, want %q", format, gotType, expectedType)
		}
		sum := sha256.Sum256(expected)
		wantETag := `"` + hex.EncodeToString(sum[:]) + `"`
		if gotETag := response.Header().Get("ETag"); gotETag != wantETag {
			t.Fatalf("HTTP %s-pre ETag = %q, want %q", format, gotETag, wantETag)
		}
		if gotRev := response.Header().Get("X-Lattix-Subscription-Revision"); gotRev != fmt.Sprintf("%d", result.Revision) {
			t.Fatalf("HTTP %s-pre revision = %q, want %d", format, gotRev, result.Revision)
		}
		notModified := serve(wantETag, "")
		if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
			t.Fatalf("HTTP %s-pre If-None-Match status=%d body=%d, want 304 empty", format, notModified.Code, notModified.Body.Len())
		}
		if notModified.Header().Get("ETag") != wantETag {
			t.Fatalf("HTTP %s-pre 304 ETag = %q, want %q", format, notModified.Header().Get("ETag"), wantETag)
		}
		// gzip 协商下 ETag 弱化且 304 兼容强弱比较（与正式文件一致）。
		gzipResponse := serve("", "gzip")
		if gzipResponse.Code != http.StatusOK {
			t.Fatalf("HTTP %s-pre gzip status=%d", format, gzipResponse.Code)
		}
		if len(expected) > gzipMinSize && compressibleContentType(expectedType) {
			if got := gzipResponse.Header().Get("ETag"); !strings.HasPrefix(got, "W/") {
				t.Fatalf("HTTP %s-pre gzip ETag = %q, want weak", format, got)
			}
		}
	}
	// 错误码兼容：未知 token 404、未发布用户 503、过期用户 403。
	unknown := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/unknown-token?format=clash-pre", nil)
	unknown.SetPathValue("token", "unknown-token")
	unknownRec := httptest.NewRecorder()
	srv.ServeHTTP(unknownRec, unknown)
	if unknownRec.Code != http.StatusNotFound {
		t.Fatalf("unknown token -pre status = %d, want 404", unknownRec.Code)
	}
	unpublishedID, err := st.InsertUser(ctx, "unpublished", "unpublished-uuid", "unpublished-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = unpublishedID
	unpublished := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/unpublished-token?format=clash-pre", nil)
	unpublished.SetPathValue("token", "unpublished-token")
	unpublishedRec := httptest.NewRecorder()
	srv.ServeHTTP(unpublishedRec, unpublished)
	if unpublishedRec.Code != http.StatusServiceUnavailable || unpublishedRec.Header().Get("Retry-After") != "30" {
		t.Fatalf("unpublished -pre status=%d Retry-After=%q, want 503/30", unpublishedRec.Code, unpublishedRec.Header().Get("Retry-After"))
	}
	expiredID, err := st.InsertUser(ctx, "expired", "expired-uuid", "expired-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserExpired(ctx, expiredID, true); err != nil {
		t.Fatal(err)
	}
	expired := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/expired-token?format=clash-pre", nil)
	expired.SetPathValue("token", "expired-token")
	expiredRec := httptest.NewRecorder()
	srv.ServeHTTP(expiredRec, expired)
	if expiredRec.Code != http.StatusForbidden {
		t.Fatalf("expired -pre status = %d, want 403", expiredRec.Code)
	}
}

func setupConcurrentFileStore(t *testing.T, path string) (*store.Store, []int64, string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	entryID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "entry.example.com", BootstrapToken: "token-entry", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	exitID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: "exit.example.com", BootstrapToken: "token-exit", MachineType: store.MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, entryID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	realized := json.RawMessage(`{"port":443,"network":"tcp","public_key":"key","short_id":"short","server_name":"example.com"}`)
	if err := st.SetSharedEndpointActive(ctx, endpoint.ID, realized); err != nil {
		t.Fatal(err)
	}
	deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
		Name: "JP并发链路", ServiceServerID: exitID, ServiceProtocol: shared.ProtocolVLESS,
		ServiceConfig: config, EndpointID: endpoint.ID, ServiceUUID: "service",
		TrafficMultiplierMilli: 1000,
		Hops: []store.InitialChainHop{
			{ServerID: entryID, Role: store.HopRoleEntry},
			{ServerID: exitID, Role: store.HopRoleExit},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, deployment.RevisionID, false); err != nil {
		t.Fatal(err)
	}
	template, _ := installScaleTemplate(t, st)
	if err := st.SaveSubscriptionDefaultConfig(ctx, store.SubscriptionDefaultConfig{PortableTemplateID: template.ID}); err != nil {
		t.Fatal(err)
	}
	var userIDs []int64
	for i := 0; i < 4; i++ {
		userID, err := st.InsertUser(ctx, fmt.Sprintf("concurrent-%d", i),
			fmt.Sprintf("00000000-0000-0000-0000-2000000000%02d", i),
			fmt.Sprintf("concurrent-token-%d", i), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetUserChains(ctx, userID, []int64{deployment.ChainID}); err != nil {
			t.Fatal(err)
		}
		userIDs = append(userIDs, userID)
	}
	return st, userIDs, "JP并发链路"
}

func TestConcurrentPublishReadAndGCRaceFree(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent-sub.db")
	st, userIDs, chainName := setupConcurrentFileStore(t, path)
	srv := New(st, nil, nil)
	for _, userID := range userIDs {
		if _, err := srv.PublishUser(ctx, userID, "https://panel.example"); err != nil {
			t.Fatalf("initial publish user %d: %v", userID, err)
		}
	}
	catalog, err := srv.loadSubscriptionCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	// 多个发布 worker 并发共享同一只读目录快照（-race 验证快照不可变）。
	for worker := 0; worker < len(userIDs); worker++ {
		userID := userIDs[worker]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 2; round++ {
				lock := srv.publishLock(userID)
				lock.Lock()
				_, err := srv.publishUserLockedModeWithCatalog(ctx, userID, "https://panel.example", false, catalog)
				lock.Unlock()
				if err != nil {
					errCh <- fmt.Errorf("publish user %d: %w", userID, err)
					return
				}
			}
		}()
	}
	// 并发读取正式文件（blob join）与按需 -pre 渲染。
	for reader := 0; reader < 2; reader++ {
		readerIndex := reader
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				userID := userIDs[(readerIndex+i)%len(userIDs)]
				file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
				if err != nil {
					errCh <- fmt.Errorf("read clash user %d: %w", userID, err)
					return
				}
				if !strings.Contains(string(file.Content), chainName) {
					errCh <- fmt.Errorf("read clash user %d missing chain %q", userID, chainName)
					return
				}
				preFile, err := st.PublishedSubscriptionFile(ctx, userID, "clash-pre")
				if err != nil {
					errCh <- fmt.Errorf("read pre user %d: %w", userID, err)
					return
				}
				if !strings.Contains(string(preFile.Content), placeholderLattixNodes) {
					errCh <- fmt.Errorf("on-demand pre user %d missing placeholder", userID)
					return
				}
			}
		}()
	}
	// 并发 GC 与发布/读取交错，验证不会误删仍在引用的内容。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			if _, err := st.PruneOrphanSubscriptionBlobs(ctx, 0); err != nil {
				errCh <- fmt.Errorf("prune blobs: %w", err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	for _, userID := range userIDs {
		file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
		if err != nil || !strings.Contains(string(file.Content), chainName) {
			t.Fatalf("final read user %d failed: err=%v", userID, err)
		}
	}
}
