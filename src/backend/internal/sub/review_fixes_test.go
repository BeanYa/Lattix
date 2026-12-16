package sub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"lattix/backend/internal/store"
)

// B1：共享 catalog 落后于最新入队代数时不得基于旧目录走 allowSkip 并清除较新的
// pending 版本（并发配置变更丢失发布）。
func TestCatalogEpochPreventsStaleSkipClearingNewerPending(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(initial.Files["clash"]), "Lattix 分组") {
		t.Fatalf("initial clash missing default panel-short group:\n%s", initial.Files["clash"])
	}
	// 批次加载共享 catalog 后，管理员修改目录设置（panel_short）并以非 force 入队。
	stale, err := srv.loadSubscriptionCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingPanelShort, "Changed"); err != nil {
		t.Fatal(err)
	}
	srv.EnqueueUsers([]int64{userID}, "https://panel.example")
	if pending := srv.pendingPublication(userID); pending.version == 0 {
		t.Fatal("pending publication missing after EnqueueUsers")
	}
	if stale.loadedEpoch >= srv.catalogEpoch.Load() {
		t.Fatalf("stale catalog epoch=%d not older than current=%d", stale.loadedEpoch, srv.catalogEpoch.Load())
	}
	// 持旧 catalog 以 allowSkip=true 执行待发布任务：必须检测过期、重载最新目录并发布。
	if err := srv.publishPendingUserModeWithCatalog(ctx, userID, true, stale); err != nil {
		t.Fatal(err)
	}
	if pending := srv.pendingPublication(userID); pending.version != 0 {
		t.Fatalf("newer pending publication was not processed: %+v", pending)
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if file.Revision != initial.Revision+1 {
		t.Fatalf("revision = %d, want %d (stale catalog skipped new config)", file.Revision, initial.Revision+1)
	}
	if !strings.Contains(string(file.Content), "Changed 分组") || strings.Contains(string(file.Content), "Lattix 分组") {
		t.Fatalf("republished content did not apply new panel_short:\n%s", file.Content)
	}
}

// B1（queued publication job）：派发队列任务前同样刷新过期共享 catalog。
func TestCatalogEpochRefreshesStaleCatalogForQueuedPublicationJob(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := srv.loadSubscriptionCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingPanelShort, "QueuedChanged"); err != nil {
		t.Fatal(err)
	}
	user, err := st.UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://panel.example/api/sub/bean-token/visibility", nil)
	if _, err := srv.UpdateSubscriptionVisibility(req, user, []string{}); err != nil {
		t.Fatal(err)
	}
	if stale.loadedEpoch >= srv.catalogEpoch.Load() {
		t.Fatalf("stale catalog epoch=%d not older than current=%d for publication job", stale.loadedEpoch, srv.catalogEpoch.Load())
	}
	lock := srv.publishLock(userID)
	lock.Lock()
	err = srv.processNextSubscriptionJobLockedWithCatalog(ctx, userID, stale)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if file.Revision <= initial.Revision || !strings.Contains(string(file.Content), "QueuedChanged 分组") {
		t.Fatalf("queued job used stale catalog: revision=%d want >%d:\n%s", file.Revision, initial.Revision, file.Content)
	}
}

// B2：规则产物 DB 缓存按 render_version 隔离，旧版本伪造缓存不得被当前版本命中，
// 且 GC 可按当前 render_version 淘汰旧缓存与其孤儿 blob。
func TestRuleArtifactCacheIsRenderVersionScoped(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	template, ruleSHA := installScaleTemplate(t, st)
	if err := st.SaveSubscriptionDefaultConfig(ctx, store.SubscriptionDefaultConfig{PortableTemplateID: template.ID}); err != nil {
		t.Fatal(err)
	}
	staleArtifacts := []store.SubscriptionRuleArtifact{
		{SourceSHA256: ruleSHA, RenderVersion: "v-old", Format: "mihomo", ContentType: "text/yaml; charset=utf-8", Content: []byte("STALE-MIHOMO")},
		{SourceSHA256: ruleSHA, RenderVersion: "v-old", Format: "singbox", ContentType: "application/json; charset=utf-8", Content: []byte("STALE-SINGBOX")},
		{SourceSHA256: ruleSHA, RenderVersion: "v-old", Format: "quanx", ContentType: "text/plain; charset=utf-8", Content: []byte("STALE-QUANX")},
	}
	if err := st.SaveSubscriptionRuleArtifacts(ctx, ruleSHA, "v-old", staleArtifacts); err != nil {
		t.Fatal(err)
	}
	if cached, err := st.SubscriptionRuleArtifacts(ctx, ruleSHA, "v-old"); err != nil || len(cached) != 3 {
		t.Fatalf("preloaded old-version cache = %d entries, err %v", len(cached), err)
	}
	ruleArtifactCompileCount.Store(0)
	srv := New(st, nil, nil)
	if _, err := srv.PublishUser(ctx, userID, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	if got := ruleArtifactCompileCount.Load(); got != 1 {
		t.Fatalf("render-version scoped cache missed: compilations = %d, want 1 (must not hit v-old)", got)
	}
	if srv.ruleArtifactsCache.get(ruleArtifactCacheKey(ruleSHA)) == nil {
		t.Fatal("current render-version artifact not cached in memory LRU")
	}
	if srv.ruleArtifactsCache.get(ruleSHA) != nil {
		t.Fatal("memory LRU used unversioned key")
	}
	ruleFile, err := st.SubscriptionRuleFile(ctx, userID, ruleSHA, "mihomo", "sample")
	if err != nil || strings.Contains(string(ruleFile.Content), "STALE") || !strings.Contains(string(ruleFile.Content), "payload") {
		t.Fatalf("published rule artifact = %q, err %v; stale cache leaked", ruleFile.Content, err)
	}
	current, err := st.SubscriptionRuleArtifacts(ctx, ruleSHA, subscriptionRenderVersion)
	if err != nil || len(current) != 3 {
		t.Fatalf("current render-version cache = %d entries, err %v", len(current), err)
	}
	// GC 传入当前 render_version：旧版本缓存与仅被旧缓存引用的 blob 被淘汰，当前缓存保留。
	if _, err := st.PruneOrphanSubscriptionBlobs(ctx, 0, subscriptionRenderVersion); err != nil {
		t.Fatal(err)
	}
	if old, err := st.SubscriptionRuleArtifacts(ctx, ruleSHA, "v-old"); err != nil || len(old) != 0 {
		t.Fatalf("stale render-version cache after GC = %d entries, err %v", len(old), err)
	}
	if current, err = st.SubscriptionRuleArtifacts(ctx, ruleSHA, subscriptionRenderVersion); err != nil || len(current) != 3 {
		t.Fatalf("current render-version cache after GC = %d entries, err %v", len(current), err)
	}
	if ruleFile, err = st.SubscriptionRuleFile(ctx, userID, ruleSHA, "mihomo", "sample"); err != nil || len(ruleFile.Content) == 0 {
		t.Fatalf("published rule artifact unreadable after GC: err %v", err)
	}
}

// N5：singleflight leader panic 必须转为 error 传播给所有等待者，不能让等待者拿到
// (nil, nil) 触发二次 nil 解引用 panic。
func TestRuleArtifactSingleflightPanicPropagatesError(t *testing.T) {
	rule := store.SubscriptionTemplateRule{
		Name: "panic-rule", Content: []byte("DOMAIN,a.example\n"),
		ContentSHA256: contentSHA("DOMAIN,a.example\n"),
	}
	ruleArtifactPanicHook = func(store.SubscriptionTemplateRule) { panic("injected compile panic") }
	defer func() { ruleArtifactPanicHook = nil }()
	srv := &Server{}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, errs[index] = srv.buildRuleArtifactsCachedContext(context.Background(),
				[]store.SubscriptionTemplateRule{rule})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "panic") {
			t.Fatalf("waiter %d got err=%v, want panic converted to error", i, err)
		}
	}
	// flight 已清理且未缓存坏结果，恢复后可正常编译。
	ruleArtifactPanicHook = nil
	files, err := srv.buildRuleArtifactsCachedContext(context.Background(), []store.SubscriptionTemplateRule{rule})
	if err != nil || len(files) != 3 {
		t.Fatalf("compile after panic recovery = %d files, err %v", len(files), err)
	}
}
