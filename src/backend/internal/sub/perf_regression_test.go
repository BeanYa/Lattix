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
	"sync"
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
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("gzip-compressed response ETag = %q, want weak ETag W/...", etag)
	}
	notModified := get(etag)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 || notModified.Header().Get("Content-Encoding") != "" {
		t.Fatalf("304 status=%d body=%d enc=%q", notModified.Code, notModified.Body.Len(), notModified.Header().Get("Content-Encoding"))
	}
	if notModified.Header().Get("ETag") != etag {
		t.Fatalf("304 ETag = %q, want weak %q", notModified.Header().Get("ETag"), etag)
	}
	// 强/弱 ETag 兼容匹配：客户端回传被弱化的原始强 ETag 也应 304。
	strongETag := strings.TrimPrefix(etag, "W/")
	notModified = get(strongETag)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("strong ETag conditional request status=%d, want 304", notModified.Code)
	}
	// HEAD 请求显式跳过 gzip 压缩，且保持强 ETag。
	headReq := httptest.NewRequest(http.MethodHead, "https://panel.example/sub/bean-token?format=clash", nil)
	headReq.SetPathValue("token", "bean-token")
	headReq.Header.Set("Accept-Encoding", "gzip")
	headRec := httptest.NewRecorder()
	srv2.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD status=%d encoding=%q, want 200 without gzip", headRec.Code, headRec.Header().Get("Content-Encoding"))
	}
	if headRec.Header().Get("ETag") != strongETag {
		t.Fatalf("HEAD ETag = %q, want strong %q", headRec.Header().Get("ETag"), strongETag)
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
	if entry := srv.ruleArtifactsCache.get(ruleArtifactCacheKey(rule.ContentSHA256)); entry == nil {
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

func TestBackgroundRepublishUpdatesWhenServerAddressOrPortChanges(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	servers, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var entryID int64
	for _, server := range servers {
		if server.Alias == "entry" {
			entryID = server.ID
		}
	}
	if entryID == 0 {
		t.Fatal("entry server not found")
	}
	if err := st.UpdateServerAddress(ctx, entryID, "new-entry.example.com"); err != nil {
		t.Fatal(err)
	}
	srv.EnqueueUsers([]int64{userID}, "https://panel.example")
	if err := srv.publishPendingUserMode(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	afterAddress, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if afterAddress.Revision <= initial.Revision {
		t.Fatalf("server address change skipped republish: revision %d -> %d", initial.Revision, afterAddress.Revision)
	}
	if !strings.Contains(string(afterAddress.Content), "new-entry.example.com") {
		t.Fatalf("republished snapshot missing new server address:\n%s", afterAddress.Content)
	}

	// 修改共享入口端点端口后，后台重发布同样必须更新快照内容。
	endpoints, err := st.SharedEndpointsByServer(ctx, entryID)
	if err != nil || len(endpoints) == 0 {
		t.Fatalf("entry endpoints = %+v err=%v", endpoints, err)
	}
	endpoint := endpoints[0]
	var realized map[string]any
	if err := json.Unmarshal(endpoint.RealizedConfig, &realized); err != nil {
		t.Fatal(err)
	}
	realized["port"] = 8443
	updatedRealized, err := json.Marshal(realized)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSharedEndpointActive(ctx, endpoint.ID, updatedRealized); err != nil {
		t.Fatal(err)
	}
	srv.EnqueueUsers([]int64{userID}, "https://panel.example")
	if err := srv.publishPendingUserMode(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	afterPort, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if afterPort.Revision <= afterAddress.Revision {
		t.Fatalf("endpoint port change skipped republish: revision %d -> %d", afterAddress.Revision, afterPort.Revision)
	}
	if !strings.Contains(string(afterPort.Content), "port: 8443") {
		t.Fatalf("republished snapshot missing new endpoint port 8443:\n%s", afterPort.Content)
	}
}

func TestEnqueueUsersForceNotSkippedByBackgroundWorker(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	initial, err := srv.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	// 模拟手动全量刷新入队后，后台 worker（allowSkip=true）先抢到任务：force 标记必须阻止跳过。
	srv.EnqueueUsersForce([]int64{userID}, "https://panel.example")
	// 同用户稍后到达的非强制入队不得清除已存在的 force 标记。
	srv.EnqueueUsers([]int64{userID}, "https://panel.example")
	queued := srv.takeQueued()
	if len(queued) != 1 {
		t.Fatalf("queued users = %v, want 1", queued)
	}
	srv.publishPendingUsersPool(ctx, queued)
	forced, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if forced.Revision != initial.Revision+1 {
		t.Fatalf("background worker skipped forced publication: revision %d, want %d", forced.Revision, initial.Revision+1)
	}
	if pending := srv.pendingPublication(userID); pending.version != 0 || pending.force {
		t.Fatalf("pending publication not cleared after forced publish: %+v", pending)
	}
}

func TestPublishedFileCacheGenerationRejectsStaleWriteback(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	srv := New(st, nil, nil)
	if _, err := srv.PublishUser(ctx, userID, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	key := publishedFileKey{userID: userID, format: "clash"}
	oldFile, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	oldETag := `"old-etag"`
	gen := srv.publishedFiles.generationFor(userID)
	// 模拟旧请求读到旧快照后发布流程执行了 invalidate。
	srv.invalidatePublishedFiles(userID)
	if current, _ := srv.publishedFiles.putIfGeneration(key, oldFile, oldETag, gen); current {
		t.Fatal("stale read-through write-back was accepted after user invalidation")
	}
	if _, etag, ok := srv.publishedFiles.get(key); ok && etag == oldETag {
		t.Fatal("stale snapshot/ETag resurrected in published file cache")
	}
	// 新 generation 的正常读穿可以写入缓存并返回新内容。
	fresh, freshETag, err := srv.loadPublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if freshETag == oldETag {
		t.Fatalf("load after invalidation returned stale ETag %q", freshETag)
	}
	if _, cachedETag, ok := srv.publishedFiles.get(key); !ok || cachedETag != freshETag {
		t.Fatalf("fresh snapshot not cached: ok=%v etag=%q", ok, cachedETag)
	}
	if len(fresh.Content) == 0 {
		t.Fatal("fresh snapshot content empty")
	}
}

func TestSubCachesRespectByteBudgets(t *testing.T) {
	// 订阅文件 LRU 字节上限。
	cache := &publishedFileCache{capacity: 10, maxBytes: 10}
	small := func(content string) store.SubscriptionFile {
		return store.SubscriptionFile{Format: "clash", Content: []byte(content)}
	}
	cache.put(publishedFileKey{userID: 1, format: "clash"}, small("123456"), `"1"`) // 6 bytes
	cache.put(publishedFileKey{userID: 2, format: "clash"}, small("abcdef"), `"2"`) // +6 -> 超 10，淘汰最旧
	if cache.totalBytes > cache.maxBytes {
		t.Fatalf("published cache totalBytes=%d > maxBytes=%d", cache.totalBytes, cache.maxBytes)
	}
	if _, _, ok := cache.get(publishedFileKey{userID: 1, format: "clash"}); ok {
		t.Fatal("oldest published entry should be evicted by byte budget")
	}
	if _, _, ok := cache.get(publishedFileKey{userID: 2, format: "clash"}); !ok {
		t.Fatal("newest published entry missing")
	}
	cache.put(publishedFileKey{userID: 3, format: "clash"}, small(strings.Repeat("z", 11)), `"3"`) // 单项超上限不缓存
	if _, _, ok := cache.get(publishedFileKey{userID: 3, format: "clash"}); ok {
		t.Fatal("oversized published entry should not be cached")
	}
	if cache.totalBytes > cache.maxBytes {
		t.Fatalf("oversized entry broke published byte budget: %d > %d", cache.totalBytes, cache.maxBytes)
	}

	// 规则产物三格式缓存字节上限。
	rules := &ruleArtifactsCache{capacity: 10, maxBytes: 20}
	rules.put(&ruleArtifactsCacheEntry{key: "a", mihomo: []byte("1234"), singbox: []byte("5678"), quanx: []byte("90")}) // 10
	rules.put(&ruleArtifactsCacheEntry{key: "b", mihomo: []byte("1234"), singbox: []byte("5678"), quanx: []byte("90")}) // +10 = 20
	rules.put(&ruleArtifactsCacheEntry{key: "c", mihomo: []byte("1234"), singbox: []byte("5678"), quanx: []byte("90")}) // 淘汰 a
	if rules.totalBytes > rules.maxBytes {
		t.Fatalf("rule cache totalBytes=%d > maxBytes=%d", rules.totalBytes, rules.maxBytes)
	}
	if rules.get("a") != nil || rules.get("c") == nil {
		t.Fatalf("rule cache eviction wrong: a=%v c=%v", rules.get("a"), rules.get("c"))
	}
	rules.put(&ruleArtifactsCacheEntry{key: "huge", mihomo: []byte(strings.Repeat("x", 21))})
	if rules.get("huge") != nil || rules.totalBytes > rules.maxBytes {
		t.Fatalf("oversized rule artifact should not be cached: total=%d", rules.totalBytes)
	}
}

func TestPublishedFileCacheConcurrentInvalidateAndReadThrough(t *testing.T) {
	cache := &publishedFileCache{capacity: 4, maxBytes: 32}
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				userID := int64(1 + worker%3)
				key := publishedFileKey{userID: userID, format: "clash"}
				gen := cache.generationFor(userID)
				file := store.SubscriptionFile{Format: "clash", Content: []byte(strings.Repeat("x", 5))}
				if _, _, ok := cache.get(key); !ok {
					cache.putIfGeneration(key, file, `"`+strings.Repeat("e", 4)+`"`, gen)
				}
				if i%5 == 0 {
					cache.invalidateUser(userID)
				}
			}
		}(worker)
	}
	wg.Wait()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.totalBytes > cache.maxBytes {
		t.Fatalf("concurrent cache exceeded byte budget: %d > %d", cache.totalBytes, cache.maxBytes)
	}
	if cache.order != nil && cache.order.Len() > cache.capacity {
		t.Fatalf("concurrent cache exceeded entry capacity: %d > %d", cache.order.Len(), cache.capacity)
	}
}

func TestGzipMiddlewareSkipsHeadAndWeakensETag(t *testing.T) {
	handler := GzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("ETag", `"strong-etag"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"payload":"` + strings.Repeat("x", 4096) + `"}`))
	}))
	get := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://panel.example/api/large", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	getRec := get(http.MethodGet)
	if getRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET Content-Encoding = %q, want gzip", getRec.Header().Get("Content-Encoding"))
	}
	if got := getRec.Header().Get("ETag"); got != `W/"strong-etag"` {
		t.Fatalf("compressed GET ETag = %q, want weak W/\"strong-etag\"", got)
	}
	headRec := get(http.MethodHead)
	if headRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD Content-Encoding = %q, want empty (skip gzip)", headRec.Header().Get("Content-Encoding"))
	}
	if got := headRec.Header().Get("ETag"); got != `"strong-etag"` {
		t.Fatalf("HEAD ETag = %q, want unchanged strong ETag", got)
	}
}
