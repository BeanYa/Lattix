package sub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func setAllServersDeviceCapable(t *testing.T, st *store.Store, capable bool) {
	t.Helper()
	servers, err := st.ListServers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	caps := ""
	if capable {
		caps = shared.CapabilityDeviceCredentialsV1
	}
	for _, srv := range servers {
		if err := st.SetServerCapabilities(context.Background(), srv.ID, caps); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeviceSubscriptionUsesDeviceCredentialsAndIsIsolated(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	setAllServersDeviceCapable(t, st, true)
	chains, err := st.ListChains(ctx)
	if err != nil || len(chains) != 1 {
		t.Fatalf("chains = %+v, %v", chains, err)
	}
	chainID := chains[0].ID
	user, err := st.UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	phone, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	laptop, err := st.CreateUserDevice(ctx, userID, "笔记本")
	if err != nil {
		t.Fatal(err)
	}
	server := New(st, nil, nil)
	result, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	legacyClash := string(result.Files["clash"])
	if !strings.Contains(legacyClash, "JP直连Test") {
		t.Fatalf("legacy subscription missing chain:\n%s", legacyClash)
	}
	assignments, err := st.CatalogUserChainAssignments(ctx, userID)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("assignments = %+v, %v", assignments, err)
	}
	legacyCredential := assignments[0].AccessUUID
	phoneCredential := store.ChainDeviceCredential(*phone, chainID)
	laptopCredential := store.ChainDeviceCredential(*laptop, chainID)
	if phoneCredential == legacyCredential || phoneCredential == laptopCredential {
		t.Fatal("device credentials must be independent from legacy and each other")
	}
	phoneFile, err := st.PublishedDeviceSubscriptionFile(ctx, phone.ID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	phoneClash := string(phoneFile.Content)
	if !strings.Contains(phoneClash, "JP直连Test") || !strings.Contains(phoneClash, phoneCredential) {
		t.Fatalf("device clash missing chain/device credential:\n%s", phoneClash)
	}
	if strings.Contains(phoneClash, legacyCredential) || strings.Contains(phoneClash, user.UUID) || strings.Contains(phoneClash, user.SubToken) {
		t.Fatalf("device clash leaked legacy credential/token:\n%s", phoneClash)
	}
	if strings.Contains(phoneClash, laptopCredential) {
		t.Fatalf("device clash leaked another device credential:\n%s", phoneClash)
	}
	laptopFile, err := st.PublishedDeviceSubscriptionFile(ctx, laptop.ID, "clash")
	if err != nil || string(laptopFile.Content) == phoneClash || !strings.Contains(string(laptopFile.Content), laptopCredential) {
		t.Fatalf("laptop subscription not isolated: %v", err)
	}
	// HTTP 端点：设备令牌只服务该设备内容，ETag/304 与用户订阅隔离。
	fetch := func(token, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/d/"+token+"?format=clash", nil)
		req.SetPathValue("token", token)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		server.ServeDeviceHTTP(rec, req)
		return rec
	}
	rec := fetch(phone.SubToken, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), phoneCredential) {
		t.Fatalf("device serve status=%d body=%s", rec.Code, rec.Body.String())
	}
	deviceETag := rec.Header().Get("ETag")
	if deviceETag == "" {
		t.Fatal("device serve missing ETag")
	}
	preReq := httptest.NewRequest(http.MethodGet, "/d/"+phone.SubToken+"?format=clash-pre", nil)
	preReq.SetPathValue("token", phone.SubToken)
	preRec := httptest.NewRecorder()
	server.ServeDeviceHTTP(preRec, preReq)
	if preRec.Code != http.StatusBadRequest {
		t.Fatalf("device -pre preview status=%d body=%s, want explicit 400", preRec.Code, preRec.Body.String())
	}
	notModified := fetch(phone.SubToken, deviceETag)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("device 304 = %d bodyLen=%d", notModified.Code, notModified.Body.Len())
	}
	laptopRec := fetch(laptop.SubToken, deviceETag)
	if laptopRec.Code != http.StatusOK || laptopRec.Header().Get("ETag") == deviceETag {
		t.Fatalf("device ETags must be isolated: code=%d etag=%q", laptopRec.Code, laptopRec.Header().Get("ETag"))
	}
	// 设备令牌不可访问用户端点/接口。
	if _, err := st.UserBySubToken(ctx, phone.SubToken); err == nil {
		t.Fatal("device token resolved as user token")
	}
	infoReq := httptest.NewRequest(http.MethodGet, "/api/sub/"+phone.SubToken+"/info", nil)
	infoReq.SetPathValue("token", phone.SubToken)
	infoRec := httptest.NewRecorder()
	server.HandleSubInfo(infoRec, infoReq)
	if infoRec.Code != http.StatusNotFound {
		t.Fatalf("device token on user sub API = %d, want 404", infoRec.Code)
	}
	// 设备规则地址不泄露用户令牌（无远程规则时内容里也不能出现主链接）。
	linksFile, err := st.PublishedDeviceSubscriptionFile(ctx, phone.ID, "links")
	if err != nil || strings.Contains(string(linksFile.Content), user.SubToken) {
		t.Fatalf("device links file leaked user token: %v", err)
	}
	// 撤销后链接 404 且快照清理。
	if _, err := st.RevokeUserDevice(ctx, phone.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteDeviceSubscriptionSnapshots(ctx, phone.ID); err != nil {
		t.Fatal(err)
	}
	if revokedRec := fetch(phone.SubToken, ""); revokedRec.Code != http.StatusNotFound {
		t.Fatalf("revoked device link status = %d, want 404", revokedRec.Code)
	}
}

func TestDeviceSubscriptionSkipsUnsupportedOldAgentServers(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	setAllServersDeviceCapable(t, st, false)
	user, _ := st.UserByID(ctx, userID)
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	server := New(st, nil, nil)
	result, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(result.Files["clash"]), "JP直连Test") {
		t.Fatal("legacy subscription must keep working with old agents")
	}
	deviceFile, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(deviceFile.Content), "JP直连Test") {
		t.Fatalf("device subscription included unsupported node:\n%s", deviceFile.Content)
	}
	if len(deviceFile.Warnings) == 0 || !strings.Contains(strings.Join(deviceFile.Warnings, " "), "不支持设备凭据") {
		t.Fatalf("device warnings = %+v", deviceFile.Warnings)
	}
	// 用户/设备令牌仍隔离；设备订阅为合法 YAML 且不包含主凭据。
	if strings.Contains(string(deviceFile.Content), user.UUID) || strings.Contains(string(deviceFile.Content), user.SubToken) {
		t.Fatal("device subscription leaked user identity")
	}
}

func TestDeviceSubscriptionInheritsLifecycle(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	setAllServersDeviceCapable(t, st, true)
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	server := New(st, nil, nil)
	if _, err := server.PublishUser(ctx, userID, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	fetch := func() int {
		req := httptest.NewRequest(http.MethodGet, "/d/"+device.SubToken+"?format=clash", nil)
		req.SetPathValue("token", device.SubToken)
		rec := httptest.NewRecorder()
		server.ServeDeviceHTTP(rec, req)
		return rec.Code
	}
	if code := fetch(); code != http.StatusOK {
		t.Fatalf("active device status = %d", code)
	}
	// 到期：订阅端点 403；恢复后重新可用。
	if err := st.SetUserExpired(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	if code := fetch(); code != http.StatusForbidden {
		t.Fatalf("expired user device status = %d, want 403", code)
	}
	if err := st.SetUserExpired(ctx, userID, false); err != nil {
		t.Fatal(err)
	}
	if code := fetch(); code != http.StatusOK {
		t.Fatalf("restored user device status = %d, want 200", code)
	}
	// 停用：重发布后设备订阅节点为空（继承账号停权）。
	if err := st.SetUserDisabled(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := server.PublishUser(ctx, userID, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	file, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(file.Content), "JP直连Test") {
		t.Fatalf("disabled user device snapshot still has nodes:\n%s", file.Content)
	}
	// 恢复后重新包含节点（设备凭据）。
	if err := st.SetUserDisabled(ctx, userID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := server.PublishUser(ctx, userID, "https://panel.example"); err != nil {
		t.Fatal(err)
	}
	file, err = st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash")
	if err != nil || !strings.Contains(string(file.Content), "JP直连Test") {
		t.Fatalf("restored device snapshot = %v\n%s", err, file.Content)
	}
}

func TestDeviceSubscriptionRuleURLsUseDeviceToken(t *testing.T) {
	// 构造带远程规则的中立模板，验证设备配置中的规则地址使用 /d/{deviceToken}
	// 而不是用户主令牌；规则内容仍按设备快照隔离提供。
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	setAllServersDeviceCapable(t, st, true)
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	user, _ := st.UserByID(ctx, userID)
	templateID := "device-rule-template"
	content := "name: DeviceRule\ngroups:\n  - name: Proxy\n    type: select\n    options: [__LATTIX_ALL__, DIRECT]\nremote_rules:\n  - name: ads\n    url: https://raw.githubusercontent.com/example/repo/main/ads.yaml\n    behavior: classical\n    outbound: Proxy\nrules: []\nfinal: Proxy\n"
	ruleContent := "payload:\n  - 'DOMAIN-SUFFIX,doubleclick.net'\n"
	const templateSHA = "tmplsha-device"
	if err := st.UpsertSubscriptionTemplateWithRules(ctx, store.SubscriptionTemplate{
		ID: templateID, Name: "DeviceRule", Kind: "portable", Origin: "local", Content: content,
		ContentSHA256: templateSHA, License: "test",
	}, []store.SubscriptionTemplateRule{{
		TemplateID: templateID, TemplateSHA256: templateSHA, Name: "ads",
		SourceURL: "https://raw.githubusercontent.com/example/repo/main/ads.yaml",
		Content:   []byte(ruleContent), ContentSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}}, true); err != nil {
		t.Fatal(err)
	}
	profile, err := st.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	profile.Mode = store.SubscriptionModeTemplate
	profile.PortableTemplateID = templateID
	if err := st.SaveUserSubscriptionProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	server := New(st, nil, nil)
	// 发布时不需要真实拉取远程规则：模板规则缓存直接来自 DB。
	result, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	legacy := string(result.Files["clash"])
	file, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	deviceClash := string(file.Content)
	if !strings.Contains(legacy, "/sub/"+user.SubToken+"/rules/") {
		t.Fatalf("legacy rule URL missing user token:\n%s", legacy)
	}
	if !strings.Contains(deviceClash, "/d/"+device.SubToken+"/rules/") {
		t.Fatalf("device rule URL missing device token:\n%s", deviceClash)
	}
	if strings.Contains(deviceClash, "/sub/"+user.SubToken) || strings.Contains(deviceClash, user.SubToken) {
		t.Fatalf("device config leaked main subscription token:\n%s", deviceClash)
	}
	// 设备规则制品可经设备令牌读取，且内容正确。
	req := httptest.NewRequest(http.MethodGet, "/d/"+device.SubToken+"/rules/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/mihomo/ads", nil)
	req.SetPathValue("token", device.SubToken)
	req.SetPathValue("version", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	req.SetPathValue("format", "mihomo")
	req.SetPathValue("name", "ads")
	rec := httptest.NewRecorder()
	server.ServeDeviceRuleHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "doubleclick") {
		t.Fatalf("device rule artifact status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 用户规则端点不接受设备令牌。
	userReq := httptest.NewRequest(http.MethodGet, "/sub/"+device.SubToken+"/rules/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/mihomo/ads", nil)
	userReq.SetPathValue("token", device.SubToken)
	userReq.SetPathValue("version", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	userReq.SetPathValue("format", "mihomo")
	userReq.SetPathValue("name", "ads")
	userRec := httptest.NewRecorder()
	server.ServeRuleHTTP(userRec, userReq)
	if userRec.Code != http.StatusNotFound {
		t.Fatalf("device token on user rule endpoint = %d, want 404", userRec.Code)
	}
}
