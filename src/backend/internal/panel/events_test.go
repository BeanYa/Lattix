package panel

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

type testSSEFrame struct {
	event   string
	data    string
	comment string
}

func readTestSSEFrame(reader *bufio.Reader) (testSSEFrame, error) {
	var frame testSSEFrame
	hasContent := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return frame, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if hasContent {
				return frame, nil
			}
			continue
		}
		hasContent = true
		switch {
		case strings.HasPrefix(line, ":"):
			frame.comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
		case strings.HasPrefix(line, "event:"):
			frame.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			frame.data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
}

func newEventTestPanel(t *testing.T) (*Server, *http.Cookie, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := &Server{
		st:              st,
		routePolicies:   make(map[string]logging.LogPolicy),
		debugRoutes:     make(map[string]bool),
		methodFallbacks: make(map[string]bool),
	}
	secret, err := srv.sessionSecret(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sessionValue := signSession("admin", time.Now().Add(time.Hour), secret)
	cookie := &http.Cookie{Name: sessionCookie, Value: sessionValue}
	csrf := csrfForSessionSecret(sessionValue, secret)
	return srv, cookie, csrf
}

func TestEventBrokerMergesBackpressureAndTracksVersions(t *testing.T) {
	broker := NewEventBroker(0)
	snapshot := broker.Snapshot()
	for _, topic := range coreEventTopics {
		if _, ok := snapshot[topic]; !ok {
			t.Fatalf("snapshot missing core topic %q: %v", topic, snapshot)
		}
		if snapshot[topic] != 0 {
			t.Fatalf("topic %q initial version = %d, want 0", topic, snapshot[topic])
		}
	}

	sub, subscribed := broker.Subscribe()
	if !subscribed {
		t.Fatal("Subscribe failed")
	}
	if got := broker.SubscriberCount(); got != 1 {
		t.Fatalf("SubscriberCount = %d, want 1", got)
	}
	// 连续广播 50 次不消费：notify 槽容量 1，旧版本被合并丢弃，只保留最新版本。
	for i := 0; i < 50; i++ {
		broker.Publish(EventTopicServers)
	}
	if got := broker.Version(EventTopicServers); got != 50 {
		t.Fatalf("servers version = %d, want 50", got)
	}
	events := broker.drainPending(sub)
	if len(events) != 1 || events[0].Topic != EventTopicServers || events[0].Version != 50 {
		t.Fatalf("drained merged events = %+v, want single servers@50", events)
	}
	select {
	case <-sub.notify:
	default:
		t.Fatal("drain without consuming notify signal should keep one pending wakeup")
	}
	// 重复 topic 单次 Publish 只递增一次；未知 topic 被忽略。
	broker.Publish(EventTopicUsers, EventTopicUsers)
	if got := broker.Version(EventTopicUsers); got != 1 {
		t.Fatalf("users version after duplicate publish = %d, want 1", got)
	}
	before := broker.Version("unknown")
	broker.Publish("unknown")
	if broker.Version("unknown") != before {
		t.Fatal("unknown topic should be ignored")
	}

	broker.Unsubscribe(sub)
	broker.Unsubscribe(sub)
	if got := broker.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after unsubscribe = %d, want 0", got)
	}
}

func TestEventBrokerConcurrentPublishAndUnsubscribe(t *testing.T) {
	broker := NewEventBroker(8)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				broker.Publish(EventTopicServers, EventTopicChains)
			}
		}()
	}
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				sub, ok := broker.Subscribe()
				if !ok {
					continue
				}
				broker.drainPending(sub)
				broker.Unsubscribe(sub)
			}
		}()
	}
	wg.Wait()
	if got := broker.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after concurrent churn = %d, want 0", got)
	}
	if got := broker.Version(EventTopicServers); got != 8*200 {
		t.Fatalf("servers version = %d, want %d", got, 8*200)
	}
	if got := broker.Version(EventTopicChains); got != 8*200 {
		t.Fatalf("chains version = %d, want %d", got, 8*200)
	}
}

func TestEventBrokerEnforcesSubscriberLimit(t *testing.T) {
	broker := NewEventBroker(1)
	first, ok := broker.Subscribe()
	if !ok {
		t.Fatal("first subscribe failed")
	}
	defer broker.Unsubscribe(first)
	if _, ok := broker.Subscribe(); ok {
		t.Fatal("second subscribe should exceed limit")
	}
	broker.Unsubscribe(first)
	second, ok := broker.Subscribe()
	if !ok {
		t.Fatal("subscribe after release should succeed")
	}
	broker.Unsubscribe(second)
}

func TestEventsEndpointRequiresAuthAndStreamsWithoutGzip(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	srv.sseKeepalive = 25 * time.Millisecond
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	// 未登录：返回 JSON RPC 鉴权错误而非 event-stream。
	unauthResp, err := http.Get(server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	unauthBody, _ := io.ReadAll(unauthResp.Body)
	_ = unauthResp.Body.Close()
	if strings.Contains(unauthResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unauthenticated /api/events returned event-stream: %q", unauthResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(unauthBody), shared.CodeAuthRequired) {
		t.Fatalf("unauthenticated body = %s, want code %s", unauthBody, shared.CodeAuthRequired)
	}

	// 登录后即使客户端声明 Accept-Encoding: gzip 也必须保持未压缩 SSE 流（绕过 gzip）。
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, SSE must bypass gzip middleware", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "no-cache") {
		t.Fatalf("Cache-Control = %q, want no-cache", got)
	}

	frames := make(chan testSSEFrame, 16)
	readErr := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(resp.Body)
		for {
			frame, err := readTestSSEFrame(reader)
			if err != nil {
				readErr <- err
				return
			}
			frames <- frame
		}
	}()
	nextFrame := func() testSSEFrame {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		case err := <-readErr:
			t.Fatalf("read SSE stream: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for SSE frame")
		}
		return testSSEFrame{}
	}

	// 建连立即发送快照版本事件。
	snapshotFrame := nextFrame()
	if snapshotFrame.event != "snapshot" {
		t.Fatalf("first SSE event = %+v, want snapshot", snapshotFrame)
	}
	var versions map[string]uint64
	if err := json.Unmarshal([]byte(snapshotFrame.data), &versions); err != nil {
		t.Fatalf("decode snapshot %q: %v", snapshotFrame.data, err)
	}
	for _, topic := range coreEventTopics {
		if _, ok := versions[topic]; !ok {
			t.Fatalf("snapshot missing topic %q: %v", topic, versions)
		}
	}

	// 发布版本变更后必须实时到达（无需等待连接结束）。
	started := time.Now()
	srv.eventBroker().Publish(EventTopicServers)
	versionFrame := nextFrame()
	if versionFrame.event != "version" {
		t.Fatalf("version event = %+v, want version", versionFrame)
	}
	var event Event
	if err := json.Unmarshal([]byte(versionFrame.data), &event); err != nil {
		t.Fatalf("decode version event %q: %v", versionFrame.data, err)
	}
	if event.Topic != EventTopicServers || event.Version != 1 {
		t.Fatalf("version event = %+v, want servers@1", event)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("version event delayed %s, want realtime flush", elapsed)
	}

	// 心跳注释帧按配置间隔持续发送。
	keepaliveFrame := nextFrame()
	if keepaliveFrame.comment != "keepalive" {
		t.Fatalf("keepalive frame = %+v, want ': keepalive' comment", keepaliveFrame)
	}

	// 客户端断开后订阅立即清理。
	if got := srv.eventBroker().SubscriberCount(); got != 1 {
		t.Fatalf("SubscriberCount while connected = %d, want 1", got)
	}
	cancel()
	_ = resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.eventBroker().SubscriberCount() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.eventBroker().SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after client disconnect = %d, want 0", got)
	}
}

func TestEventsEndpointRejectsConnectionsOverLimit(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	srv.events = NewEventBroker(1)
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	client := &http.Client{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	first, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	reader := bufio.NewReader(first.Body)
	if _, err := readTestSSEFrame(reader); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}

	secondReq, _ := http.NewRequest(http.MethodGet, server.URL+"/api/events", nil)
	secondReq.AddCookie(cookie)
	secondResp, err := client.Do(secondReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(secondResp.Body)
	_ = secondResp.Body.Close()
	if secondResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second SSE status = %d, want %d; body=%s", secondResp.StatusCode, http.StatusServiceUnavailable, body)
	}
	if !strings.Contains(string(body), "HTTP_503") {
		t.Fatalf("second SSE body = %s, want HTTP_503 envelope", body)
	}
}

func TestEventsEndpointNoSubscriberLeakAfterRepeatedDisconnects(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	baselineGoroutines := runtime.NumGoroutine()
	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if _, err := readTestSSEFrame(bufio.NewReader(resp.Body)); err != nil {
			cancel()
			_ = resp.Body.Close()
			t.Fatalf("read snapshot %d: %v", i, err)
		}
		cancel()
		_ = resp.Body.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && srv.eventBroker().SubscriberCount() != 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if got := srv.eventBroker().SubscriberCount(); got != 0 {
			t.Fatalf("iteration %d: SubscriberCount = %d, want 0", i, got)
		}
	}
	// 断开后 SSE handler goroutine 应全部退出（允许 HTTP 客户端传输层少量残留）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && runtime.NumGoroutine() > baselineGoroutines+4 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baselineGoroutines+4 {
		t.Fatalf("goroutines after repeated SSE disconnects = %d, baseline = %d (leak)", got, baselineGoroutines)
	}
}

var etagServerSequence int

func createETagTestServers(t *testing.T, st *store.Store, count int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < count; i++ {
		etagServerSequence++
		seq := etagServerSequence
		_, err := st.CreateServer(ctx, store.ServerDraft{
			Alias:          fmt.Sprintf("%s-%d", strings.Repeat("edge-server-alias-", 12), seq),
			Address:        fmt.Sprintf("198.51.100.%d", (seq%250)+1),
			BootstrapToken: fmt.Sprintf("bootstrap-token-%d", seq),
			MachineType:    store.MachineTypeDirect,
			CountryCode:    "US",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func decodeRPCData(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	var envelope struct {
		Code string          `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode RPC envelope: %v; body=%s", err, body)
	}
	if envelope.Code != shared.CodeOK {
		t.Fatalf("RPC code = %q, want OK; body=%s", envelope.Code, body)
	}
	return envelope.Data
}

func TestListEndpointsETagAnd304CompatibleWithGzip(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	createETagTestServers(t, srv.st, 6)
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	doList := func(ifNoneMatch string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/server/list", nil)
		req.AddCookie(cookie)
		req.Header.Set("Accept-Encoding", "gzip")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	first := doList("")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.Code)
	}
	etag := first.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("ETag = %q, want weak ETag", etag)
	}
	if got := first.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("first Content-Encoding = %q, want gzip (large list)", got)
	}
	if !strings.Contains(strings.Join(first.Header().Values("Vary"), ","), "Accept-Encoding") {
		t.Fatalf("Vary = %v, want Accept-Encoding", first.Header().Values("Vary"))
	}
	// 解压并验证 payload 仍可解析。
	gz, err := gzip.NewReader(first.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	_ = gz.Close()
	data := decodeRPCData(t, decoded)
	var servers []map[string]any
	if err := json.Unmarshal(data, &servers); err != nil {
		t.Fatalf("decode server list data: %v", err)
	}
	if len(servers) != 6 {
		t.Fatalf("server list length = %d, want 6", len(servers))
	}

	// 同一数据重新请求（随机 request_id/trace_id 不同）ETag 稳定。
	secondGet := doList("")
	if secondGet.Header().Get("ETag") != etag {
		t.Fatalf("ETag changed across equivalent responses: %q vs %q", secondGet.Header().Get("ETag"), etag)
	}

	// 命中 If-None-Match：304 空响应体且无 gzip/Content-Type 残留。
	notModified := doList(etag)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("cached status = %d, want 304; body=%s", notModified.Code, notModified.Body.String())
	}
	if notModified.Body.Len() != 0 {
		t.Fatalf("304 body length = %d, want 0", notModified.Body.Len())
	}
	if got := notModified.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("304 Content-Encoding = %q, want empty", got)
	}
	if got := notModified.Header().Get("ETag"); got != etag {
		t.Fatalf("304 ETag = %q, want %q", got, etag)
	}

	// 弱比较：客户端回传强形式（去掉 W/）或列表形式也应命中。
	strongForm := strings.TrimPrefix(etag, "W/")
	if got := doList(strongForm); got.Code != http.StatusNotModified {
		t.Fatalf("strong-form If-None-Match status = %d, want 304", got.Code)
	}
	if got := doList(`"other", ` + etag); got.Code != http.StatusNotModified {
		t.Fatalf("list-form If-None-Match status = %d, want 304", got.Code)
	}

	// 数据变更后旧 ETag 不再命中：返回 200 与新 ETag。
	createETagTestServers(t, srv.st, 1)
	changed := doList(etag)
	if changed.Code != http.StatusOK {
		t.Fatalf("changed list status = %d, want 200", changed.Code)
	}
	if changed.Header().Get("ETag") == etag {
		t.Fatalf("ETag did not change after server create: %q", etag)
	}
	if got := changed.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("changed Content-Encoding = %q, want gzip", got)
	}
}

func TestListEndpointsETagCoverAllCoreLists(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	createETagTestServers(t, srv.st, 1)
	ctx := context.Background()
	if _, err := srv.st.InsertUser(ctx, "alice", "00000000-0000-0000-0000-0000000000aa", "tok-a", nil); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	for _, path := range []string{
		"/api/server/list",
		"/api/chain/list",
		"/api/user/list",
		"/api/link-group/list",
		"/api/node/list",
		"/api/provider/list",
		"/api/external-subscription/list",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
		}
		etag := rec.Header().Get("ETag")
		if !strings.HasPrefix(etag, `W/"`) {
			t.Fatalf("GET %s ETag = %q, want weak ETag", path, etag)
		}
		cachedReq := httptest.NewRequest(http.MethodGet, path, nil)
		cachedReq.AddCookie(cookie)
		cachedReq.Header.Set("If-None-Match", etag)
		cachedRec := httptest.NewRecorder()
		mux.ServeHTTP(cachedRec, cachedReq)
		if cachedRec.Code != http.StatusNotModified || cachedRec.Body.Len() != 0 {
			t.Fatalf("GET %s conditional = status %d body %q, want 304 empty", path, cachedRec.Code, cachedRec.Body.String())
		}
	}
}

func TestRegisterRPCWriteHookPublishesTopicsOnSuccessOnly(t *testing.T) {
	srv := &Server{
		routePolicies:   make(map[string]logging.LogPolicy),
		debugRoutes:     make(map[string]bool),
		methodFallbacks: make(map[string]bool),
	}
	mux := http.NewServeMux()
	srv.registerRPC(mux, http.MethodPost, "/api/server/create", rpcRouteOptions{},
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"id": 1})
		})
	srv.registerRPC(mux, http.MethodPost, "/api/user/update", rpcRouteOptions{},
		func(w http.ResponseWriter, _ *http.Request) {
			writeRPC(w, shared.CodeInvalidArgument, "bad input", nil)
		})
	srv.registerRPC(mux, http.MethodPost, "/api/chain/retry", rpcRouteOptions{},
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusAccepted, map[string]any{"queued": true})
		})

	broker := srv.eventBroker()
	sub, snapshot, ok := broker.SubscribeWithSnapshot()
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer broker.Unsubscribe(sub)
	if snapshot[EventTopicServers] != 0 || snapshot[EventTopicUsers] != 0 {
		t.Fatalf("unexpected initial snapshot: %v", snapshot)
	}

	post := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("/api/server/create"); rec.Code != http.StatusOK {
		t.Fatalf("server create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := broker.Version(EventTopicServers); got != 1 {
		t.Fatalf("servers version = %d, want 1", got)
	}
	events := broker.drainPending(sub)
	if len(events) != 1 || events[0] != (Event{Topic: EventTopicServers, Version: 1}) {
		t.Fatalf("pending events after write = %+v", events)
	}

	if rec := post("/api/user/update"); rec.Code != http.StatusOK {
		t.Fatalf("user update status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := broker.Version(EventTopicUsers); got != 0 {
		t.Fatalf("users version after business error = %d, want 0", got)
	}

	if rec := post("/api/chain/retry"); rec.Code != http.StatusOK {
		t.Fatalf("chain retry status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := broker.Version(EventTopicChains); got != 1 {
		t.Fatalf("chains version after ACCEPTED = %d, want 1", got)
	}
	if got := broker.Version(EventTopicUsers); got != 1 {
		t.Fatalf("users version after chain write = %d, want 1", got)
	}
}

func TestEventTopicsForWritePathMapping(t *testing.T) {
	cases := []struct {
		path string
		want []string
	}{
		{"/api/server/create", []string{EventTopicServers}},
		{"/api/server/parse-link", nil},
		{"/api/chain/edit", []string{EventTopicChains, EventTopicUsers}},
		{"/api/chain/reset-traffic", []string{EventTopicChains, EventTopicStats}},
		{"/api/user/create", []string{EventTopicUsers}},
		{"/api/user/reset-traffic", []string{EventTopicUsers, EventTopicStats}},
		{"/api/link-group/update", []string{EventTopicGroups, EventTopicUsers}},
		{"/api/subscription/template/save", []string{EventTopicUsers}},
		{"/api/external-subscription/sync", []string{EventTopicUsers, EventTopicGroups}},
		{"/api/node/create", []string{EventTopicChains, EventTopicServers}},
		{"/api/provider/create", []string{EventTopicServers}},
		{"/api/exchange-rate/refresh", []string{EventTopicServers}},
		{"/api/setting/update", []string{EventTopicPanel, EventTopicServers}},
		{"/api/panel/restart", []string{EventTopicPanel}},
		{"/api/log/clear-operations", []string{EventTopicStats, EventTopicPanel}},
		{"/api/auth/login", nil},
	}
	for _, tc := range cases {
		got := eventTopicsForWritePath(tc.path)
		if len(got) != len(tc.want) {
			t.Fatalf("eventTopicsForWritePath(%q) = %v, want %v", tc.path, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("eventTopicsForWritePath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		}
	}
}

type presenceTestRequester struct {
	mu    sync.Mutex
	state string
}

func (r *presenceTestRequester) Send(context.Context, int64, shared.Envelope) error { return nil }
func (r *presenceTestRequester) IsOnline(int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state == shared.ConnectionStateOnline
}
func (r *presenceTestRequester) ConnectionState(int64, bool) ws.ConnectionSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ws.ConnectionSnapshot{State: r.state}
}
func (r *presenceTestRequester) setState(state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = state
}

func TestWatchAgentPresenceBroadcastsOnTransitionOnlyWithSubscribers(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "presence", Address: "198.51.100.9", BootstrapToken: "bootstrap-presence",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	requester := &presenceTestRequester{state: shared.ConnectionStateOffline}
	srv := &Server{st: st, req: requester}
	broker := srv.eventBroker()

	// 无订阅者时不查询/不广播（零开销路径）。
	requester.setState(shared.ConnectionStateOnline)
	if err := srv.watchAgentPresence(ctx); err != nil {
		t.Fatal(err)
	}
	if got := broker.Version(EventTopicServers); got != 0 {
		t.Fatalf("servers version without subscribers = %d, want 0", got)
	}

	sub, _, ok := broker.SubscribeWithSnapshot()
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer broker.Unsubscribe(sub)
	// 首次观察建立基线，不触发广播。
	if err := srv.watchAgentPresence(ctx); err != nil {
		t.Fatal(err)
	}
	if got := broker.Version(EventTopicServers); got != 0 {
		t.Fatalf("first baseline observation should not publish, got version %d", got)
	}
	// 状态变化（online -> offline）触发 servers/chains 版本递增。
	requester.setState(shared.ConnectionStateOffline)
	if err := srv.watchAgentPresence(ctx); err != nil {
		t.Fatal(err)
	}
	if got := broker.Version(EventTopicServers); got != 1 {
		t.Fatalf("servers version after transition = %d, want 1", got)
	}
	if got := broker.Version(EventTopicChains); got != 1 {
		t.Fatalf("chains version after transition = %d, want 1", got)
	}
	events := broker.drainPending(sub)
	if len(events) != 2 {
		t.Fatalf("presence events = %+v, want servers+chains", events)
	}
	// 无变化不重复广播。
	if err := srv.watchAgentPresence(ctx); err != nil {
		t.Fatal(err)
	}
	if got := broker.Version(EventTopicServers); got != 1 {
		t.Fatalf("stable presence published again: version=%d", got)
	}
	_ = serverID
}

func TestRegisterRPCWriteHookWithIdempotencyAndReplayDoesNotDoublePublish(t *testing.T) {
	srv, cookie, csrf := newEventTestPanel(t)
	mux := http.NewServeMux()
	topic := EventTopicUsers
	srv.registerRPC(mux, http.MethodPost, "/api/user/create",
		rpcRouteOptions{Auth: true, CSRF: true, Idempotent: true},
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"id": 99})
		})
	if got := eventTopicsForWritePath("/api/user/create"); len(got) != 1 || got[0] != topic {
		t.Fatalf("user create mapping = %v, want %v", got, []string{topic})
	}
	srv.registerRPC(mux, http.MethodPost, "/api/user/update",
		rpcRouteOptions{Auth: true, CSRF: true, Idempotent: true},
		func(w http.ResponseWriter, _ *http.Request) {
			writeRPC(w, shared.CodeInvalidArgument, "invalid user payload", nil)
		})

	post := func(path, idempotencyKey string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", idempotencyKey)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	first := post("/api/user/create", "user-create-key-0001")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"id":99`) {
		t.Fatalf("first write failed: status=%d body=%s", first.Code, first.Body.String())
	}
	if got := srv.eventBroker().Version(topic); got != 1 {
		t.Fatalf("users version after write = %d, want 1", got)
	}
	replay := post("/api/user/create", "user-create-key-0001")
	if replay.Code != http.StatusOK || !strings.Contains(replay.Body.String(), `"id":99`) {
		t.Fatalf("replay failed: status=%d body=%s", replay.Code, replay.Body.String())
	}
	if got := srv.eventBroker().Version(topic); got != 1 {
		t.Fatalf("users version after idempotent replay = %d, want 1 (no duplicate publish)", got)
	}

	failed := post("/api/user/update", "user-update-key-0001")
	if failed.Code != http.StatusOK || !strings.Contains(failed.Body.String(), shared.CodeInvalidArgument) {
		t.Fatalf("failed write body=%s", failed.Body.String())
	}
	if got := srv.eventBroker().Version(topic); got != 1 {
		t.Fatalf("users version after business failure = %d, want 1", got)
	}
}

func TestEventsEndpointSurvivesServerWriteTimeout(t *testing.T) {
	srv, cookie, _ := newEventTestPanel(t)
	// 心跳间隔（80ms）大于滚动写期限（30ms）：若写完未清除写期限，下一次心跳前就会超时断流；
	// 同时 http.Server.WriteTimeout=150ms 若未在建连后清除也会在 2 倍超时前断流。
	srv.sseKeepalive = 80 * time.Millisecond
	srv.sseWriteTimeout = 30 * time.Millisecond
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	const writeTimeout = 150 * time.Millisecond
	server := httptest.NewUnstartedServer(mux)
	server.Config.WriteTimeout = writeTimeout
	server.Start()
	defer server.Close()

	client := &http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	type stampedFrame struct {
		frame testSSEFrame
		at    time.Time
	}
	frames := make(chan stampedFrame, 256)
	readErr := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(resp.Body)
		for {
			frame, err := readTestSSEFrame(reader)
			if err != nil {
				readErr <- err
				return
			}
			frames <- stampedFrame{frame: frame, at: time.Now()}
		}
	}()
	nextFrame := func() stampedFrame {
		t.Helper()
		select {
		case stamped := <-frames:
			return stamped
		case err := <-readErr:
			t.Fatalf("SSE stream ended early (WriteTimeout not cleared?): %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSE frame")
		}
		return stampedFrame{}
	}

	snapshot := nextFrame()
	if snapshot.frame.event != "snapshot" {
		t.Fatalf("first SSE frame = %+v, want snapshot", snapshot.frame)
	}
	// 连接必须存活超过 2 倍 http.Server.WriteTimeout 并持续收到心跳。
	surviveUntil := time.Now().Add(2 * writeTimeout)
	for {
		stamped := nextFrame()
		if stamped.at.After(surviveUntil) && stamped.frame.comment == "keepalive" {
			break
		}
	}
	if time.Since(snapshot.at) <= 2*writeTimeout {
		t.Fatalf("connection did not survive 2x WriteTimeout: elapsed=%s", time.Since(snapshot.at))
	}

	// 存活期之后仍能实时收到版本事件（滚动写期限生效且未永久截断连接）。
	started := time.Now()
	srv.eventBroker().Publish(EventTopicServers)
	for {
		stamped := nextFrame()
		if stamped.frame.event != "version" {
			continue
		}
		var event Event
		if err := json.Unmarshal([]byte(stamped.frame.data), &event); err != nil {
			t.Fatalf("decode version event: %v", err)
		}
		if event.Topic != EventTopicServers || event.Version != 1 {
			t.Fatalf("version event = %+v, want servers@1", event)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("version event delayed %s", elapsed)
		}
		break
	}
}

func TestWriteHookDoesNotPublishWhenRPCEncodingFails(t *testing.T) {
	srv := &Server{
		routePolicies:   make(map[string]logging.LogPolicy),
		debugRoutes:     make(map[string]bool),
		methodFallbacks: make(map[string]bool),
	}
	mux := http.NewServeMux()
	srv.registerRPC(mux, http.MethodPost, "/api/server/create", rpcRouteOptions{},
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"bad": math.NaN()})
		})
	req := httptest.NewRequest(http.MethodPost, "/api/server/create", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "HTTP_500") {
		t.Fatalf("body = %s, want HTTP_500 protocol envelope", rec.Body.String())
	}
	if got := srv.eventBroker().Version(EventTopicServers); got != 0 {
		t.Fatalf("servers version after encoding failure = %d, want 0 (no SSE broadcast)", got)
	}
}
