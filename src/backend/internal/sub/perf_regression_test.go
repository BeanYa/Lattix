package sub

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"lattix/backend/internal/store"
)

func TestPublishedSubscriptionFileLRUAndETag304(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	serve := func(ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/bean-token?format=clash", nil)
		req.SetPathValue("token", "bean-token")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	first := serve("")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "JP直连Test") {
		t.Fatalf("first serve status=%d body=%s", first.Code, first.Body.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	if _, _, ok := srv.publishedFiles.get(publishedFileKey{userID: userID, format: "clash"}); !ok {
		t.Fatal("served file was not stored in bounded LRU cache")
	}
	// 命中缓存时不读取 SQLite BLOB。
	st.ResetQueryCount()
	if file, cachedETag, err := srv.loadPublishedSubscriptionFile(ctx, userID, "clash"); err != nil || cachedETag != etag || len(file.Content) == 0 {
		t.Fatalf("cached file load = err %v etag %q", err, cachedETag)
	}
	if got := st.QueryCount(); got != 0 {
		t.Fatalf("cached subscription file load issued %d SQL queries, want 0", got)
	}

	notModified := serve(etag)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("If-None-Match status=%d bodyLen=%d, want 304 empty", notModified.Code, notModified.Body.Len())
	}
	if notModified.Header().Get("ETag") != etag {
		t.Fatalf("304 ETag = %q, want %q", notModified.Header().Get("ETag"), etag)
	}
	if weak := serve(`W/` + etag + `, "other"`); weak.Code != http.StatusNotModified {
		t.Fatalf("weak/list If-None-Match status = %d, want 304", weak.Code)
	}
	if stale := serve(`"not-matching"`); stale.Code != http.StatusOK || stale.Body.String() != first.Body.String() {
		t.Fatalf("non-matching If-None-Match status=%d", stale.Code)
	}

	// 内容更新发布后缓存失效并返回新内容与新 ETag。
	revision, err := st.PublishedChainRevision(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := revision.Snapshot
	snapshot.Name = "更新后的订阅名"
	nextRevision, err := st.CreateChainRevision(ctx, 1, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, nextRevision.ID, false); err != nil {
		t.Fatal(err)
	}
	srv.EnqueueUsers([]int64{userID}, "https://panel.example")
	updated := serve("")
	if updated.Code != http.StatusOK || !strings.Contains(updated.Body.String(), "更新后的订阅名") {
		t.Fatalf("updated serve status=%d body=%s", updated.Code, updated.Body.String())
	}
	if updated.Header().Get("ETag") == etag {
		t.Fatal("ETag did not change after content update")
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil || file.Revision <= initial.Revision {
		t.Fatalf("published revision after update = %d, want > %d (err %v)", file.Revision, initial.Revision, err)
	}
}

func TestPublishedFileCacheBoundedLRUAndInvalidation(t *testing.T) {
	var cache publishedFileCache
	cache.capacity = 2
	keyA := publishedFileKey{userID: 1, format: "clash"}
	keyB := publishedFileKey{userID: 1, format: "links"}
	keyC := publishedFileKey{userID: 2, format: "clash"}
	cache.put(keyA, store.SubscriptionFile{Format: "clash", Content: []byte("a")}, `"a"`)
	cache.put(keyB, store.SubscriptionFile{Format: "links", Content: []byte("b")}, `"b"`)
	if _, _, ok := cache.get(keyA); !ok { // A 变最近使用，B 成为最旧
		t.Fatal("key A missing")
	}
	cache.put(keyC, store.SubscriptionFile{Format: "clash", Content: []byte("c")}, `"c"`)
	if _, _, ok := cache.get(keyB); ok {
		t.Fatal("oldest key B should be evicted")
	}
	if _, _, ok := cache.get(keyA); !ok {
		t.Fatal("recently used key A was evicted")
	}
	if _, _, ok := cache.get(keyC); !ok {
		t.Fatal("newest key C missing")
	}
	cache.invalidateUser(1)
	if _, _, ok := cache.get(keyA); ok {
		t.Fatal("invalidateUser left user 1 entry A")
	}
	if _, _, ok := cache.get(keyC); !ok {
		t.Fatal("invalidateUser removed another user's entry")
	}
}

func TestGzipMiddlewareCompressesSelectedResponses(t *testing.T) {
	handler := GzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large-json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"payload":"` + strings.Repeat("x", 4096) + `"}`))
		case "/small-json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte{0x01, 0x02}, 4096))
		case "/precompressed":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte(strings.Repeat("y", 4096)))
		}
	}))
	request := func(path, acceptEncoding, upgrade string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://panel.example"+path, nil)
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}
		if upgrade != "" {
			req.Header.Set("Upgrade", upgrade)
			req.Header.Set("Connection", "Upgrade")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	large := request("/large-json", "gzip, deflate", "")
	if large.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("large JSON Content-Encoding = %q, want gzip", large.Header().Get("Content-Encoding"))
	}
	reader, err := gzip.NewReader(bytes.NewReader(large.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !strings.Contains(string(decoded), strings.Repeat("x", 4096)) {
		t.Fatalf("decompressed JSON = %q err=%v", decoded, err)
	}
	if !strings.Contains(large.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q", large.Header().Get("Vary"))
	}
	if small := request("/small-json", "gzip", ""); small.Header().Get("Content-Encoding") != "" || small.Body.String() != `{"ok":true}` {
		t.Fatalf("small response must not compress: enc=%q body=%q", small.Header().Get("Content-Encoding"), small.Body.String())
	}
	if binary := request("/binary", "gzip", ""); binary.Header().Get("Content-Encoding") != "" || binary.Body.Len() != 8192 {
		t.Fatalf("binary response compressed/truncated: enc=%q len=%d", binary.Header().Get("Content-Encoding"), binary.Body.Len())
	}
	if pre := request("/precompressed", "gzip", ""); pre.Header().Get("Content-Encoding") != "br" || pre.Body.Len() != 4096 {
		t.Fatalf("precompressed response re-encoded: enc=%q len=%d", pre.Header().Get("Content-Encoding"), pre.Body.Len())
	}
	if upgrade := request("/large-json", "gzip", "websocket"); upgrade.Header().Get("Content-Encoding") != "" {
		t.Fatalf("upgrade response compressed: %q", upgrade.Header().Get("Content-Encoding"))
	}
	if qzero := request("/large-json", "gzip;q=0", ""); qzero.Header().Get("Content-Encoding") != "" {
		t.Fatalf("gzip;q=0 response compressed: %q", qzero.Header().Get("Content-Encoding"))
	}
	if plain := request("/large-json", "", ""); plain.Header().Get("Content-Encoding") != "" || !strings.Contains(plain.Body.String(), strings.Repeat("x", 4096)) {
		t.Fatalf("plain response status=%d enc=%q", plain.Code, plain.Header().Get("Content-Encoding"))
	}
}

func TestSubAPIHandlerGzipAndETagInteraction(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.InsertUser(ctx, "alice", "00000000-0000-0000-0000-0000000000aa", "clients-token", nil); err != nil {
		t.Fatal(err)
	}
	srv := New(st, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "https://panel.example/api/sub/clients-token/clients", nil)
	req.SetPathValue("token", "clients-token")
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	srv.HandleSubClients(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("clients status=%d encoding=%q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	reader, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	var clients []ClientInfo
	if err := json.NewDecoder(reader).Decode(&clients); err != nil {
		t.Fatal(err)
	}
	reader.Close()
	if len(clients) == 0 {
		t.Fatal("gzip clients payload decoded empty")
	}

	// 订阅端点：304 不应带 gzip 压缩体。
	srv2Store, uid := setupChainFixture(t, true)
	srv2 := New(srv2Store, nil, nil)
	if _, err := srv2.PublishUser(ctx, uid, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	get := func(ifNoneMatch string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "https://panel.example/sub/bean-token?format=clash", nil)
		request.SetPathValue("token", "bean-token")
		request.Header.Set("Accept-Encoding", "gzip")
		if ifNoneMatch != "" {
			request.Header.Set("If-None-Match", ifNoneMatch)
		}
		response := httptest.NewRecorder()
		srv2.ServeHTTP(response, request)
		return response
	}
	first := get("")
	if first.Code != http.StatusOK || first.Header().Get("ETag") == "" {
		t.Fatalf("subscription first status=%d etag=%q", first.Code, first.Header().Get("ETag"))
	}
	etag := first.Header().Get("ETag")
	notModified := get(etag)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 || notModified.Header().Get("Content-Encoding") != "" {
		t.Fatalf("304 status=%d body=%d enc=%q", notModified.Code, notModified.Body.Len(), notModified.Header().Get("Content-Encoding"))
	}
}

func TestRuleArtifactsCacheByContentSHA(t *testing.T) {
	srv := &Server{}
	content := "DOMAIN-SUFFIX,example.com\n"
	rule := store.SubscriptionTemplateRule{
		TemplateID: "tpl", TemplateSHA256: "tpl-sha", Name: "sample",
		SourceURL: "https://rules.example/sample.list", Content: []byte(content), ContentSHA256: contentSHA(content),
	}
	files, err := srv.buildRuleArtifactsCached([]store.SubscriptionTemplateRule{rule})
	if err != nil {
		t.Fatal(err)
	}
	want, err := buildRuleArtifacts([]store.SubscriptionTemplateRule{rule})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(want) {
		t.Fatalf("cached rule files = %d, want %d", len(files), len(want))
	}
	for i := range files {
		if files[i].Name != want[i].Name || files[i].Format != want[i].Format || !bytes.Equal(files[i].Content, want[i].Content) {
			t.Fatalf("cached rule file[%d] = %+v, want %+v", i, files[i], want[i])
		}
	}
	if entry := srv.ruleArtifactsCache.get(rule.ContentSHA256); entry == nil {
		t.Fatal("rule artifacts not cached by content_sha256")
	}
	// 不同规则名复用同一 content_sha256 缓存（不重复解析/渲染）。
	renamed := rule
	renamed.Name = "renamed-copy"
	reused, err := srv.buildRuleArtifactsCached([]store.SubscriptionTemplateRule{renamed})
	if err != nil {
		t.Fatal(err)
	}
	if len(reused) != len(files) || reused[0].Name != "renamed-copy" ||
		!bytes.Equal(reused[0].Content, files[0].Content) {
		t.Fatalf("renamed cached rule files = %+v", reused)
	}
	if reflect.ValueOf(reused[0].Content).Pointer() != reflect.ValueOf(files[0].Content).Pointer() {
		t.Fatal("rule artifact content was re-rendered instead of reusing cache")
	}
}

func TestPublishSkipUnchangedOnlyForBackgroundRegeneration(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	// 后台重发布允许按 source_sha256 跳过：不写新 revision、不重复渲染。
	lock := srv.publishLock(userID)
	lock.Lock()
	skipped, err := srv.publishUserLockedMode(ctx, userID, "https://panel.example", true)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if skipped.Revision != initial.Revision {
		t.Fatalf("skipped publish revision = %d, want %d", skipped.Revision, initial.Revision)
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil || file.Revision != initial.Revision {
		t.Fatalf("snapshot revision after skip = %d, want %d (err %v)", file.Revision, initial.Revision, err)
	}
	// 显式发布（allowSkip=false）即使 source 未变也必须生成新修订。
	lock.Lock()
	forced, err := srv.publishUserLockedMode(ctx, userID, "https://panel.example", false)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if forced.Revision != initial.Revision+1 || len(forced.Files) != len(subscriptionFormats) {
		t.Fatalf("forced publish revision=%d files=%d, want %d/%d", forced.Revision, len(forced.Files), initial.Revision+1, len(subscriptionFormats))
	}
	// 发布任务上下文存在时不得跳过（否则任务状态与 visibility/profile 不会落库）。
	job, err := st.EnqueueSubscriptionVisibility(ctx, userID, nil, map[string]bool{}, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimSubscriptionPublicationJob(ctx, userID)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("claim job = %+v, err %v", claimed, err)
	}
	publishCtx, err := store.WithSubscriptionPublicationJob(ctx, claimed)
	if err != nil {
		t.Fatal(err)
	}
	lock.Lock()
	withJob, err := srv.publishUserLockedMode(publishCtx, userID, "https://panel.example", true)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if withJob.Revision != forced.Revision+1 {
		t.Fatalf("publication job publish revision = %d, want %d (must not skip)", withJob.Revision, forced.Revision+1)
	}
	result, err := st.SubscriptionPublicationJob(ctx, userID, job.ID)
	if err != nil || result.Status != store.PublicationCompleted {
		t.Fatalf("publication job = %+v, err %v", result, err)
	}
}

func TestBackgroundRegeneratorProcessesUsersWithWorkerPoolAndSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	st, firstUser := setupChainFixture(t, true)
	userIDs := []int64{firstUser}
	assignments, err := st.UserChainAssignments(ctx, firstUser)
	if err != nil || len(assignments) == 0 {
		t.Fatalf("assignments = %+v err=%v", assignments, err)
	}
	chainID := assignments[0].ChainID
	for i := 0; i < 5; i++ {
		userID, err := st.InsertUser(ctx, "worker-"+string(rune('a'+i)),
			"00000000-0000-0000-0000-00000000010"+string(rune('0'+i)), "tok-"+string(rune('a'+i)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetUserChains(ctx, userID, []int64{chainID}); err != nil {
			t.Fatal(err)
		}
		userIDs = append(userIDs, userID)
	}
	srv := New(st, nil, nil)
	runCtx, cancel := context.WithCancel(ctx)
	srv.StartRegenerator(runCtx)
	defer func() {
		cancel()
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
		if err := srv.WaitRegenerator(waitCtx); err != nil {
			t.Errorf("WaitRegenerator: %v", err)
		}
	}()
	srv.EnqueueUsers(userIDs, "https://panel.example")
	deadline := time.Now().Add(8 * time.Second)
	revisions := make(map[int64]int64, len(userIDs))
	for {
		ready := true
		for _, userID := range userIDs {
			status, err := st.SubscriptionSnapshotStatus(ctx, userID)
			if err != nil || status.Status != store.SubscriptionGenerationReady {
				ready = false
				break
			}
			file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
			if err != nil {
				ready = false
				break
			}
			revisions[userID] = file.Revision
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker pool did not publish all users: revisions=%v", revisions)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 再次入队相同配置：后台重发布应全部按 source_sha256 跳过，修订号保持不变。
	srv.EnqueueUsers(userIDs, "https://panel.example")
	deadline = time.Now().Add(5 * time.Second)
	for {
		allCleared := true
		for _, userID := range userIDs {
			if srv.pendingPublication(userID).version != 0 {
				allCleared = false
				break
			}
		}
		if allCleared {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background regeneration queue did not drain")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, userID := range userIDs {
		file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
		if err != nil || file.Revision != revisions[userID] {
			t.Fatalf("user %d revision after unchanged regeneration = %d, want %d (err %v)", userID, file.Revision, revisions[userID], err)
		}
	}
}
