package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lattix/backend/internal/dispatch"
	"lattix/backend/internal/store"
	"lattix/backend/internal/sub"
	"lattix/shared"
)

type deviceTestRequester struct{}

func (deviceTestRequester) Send(context.Context, int64, shared.Envelope) error { return nil }
func (deviceTestRequester) IsOnline(int64) bool                                { return false }

func TestUserDeviceAPICreateRenameRevokeAndIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "srv-device", Address: "203.0.113.10", BootstrapToken: "tok-panel-device", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "node", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "alice", "alice-uuid-panel", "alice-token-panel", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	subSrv := sub.New(st, nil, nil)
	server := &Server{
		st: st, subscriptions: subSrv, onlineUsers: &OnlineUsersTracker{},
		disp: dispatch.New(st, deviceTestRequester{}, dispatch.Options{}, dispatch.Events{}),
	}
	post := func(handler http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		handler(rec, req)
		return rec
	}
	rec := post(server.handleCreateUserDevice, "/api/user/device/create", fmt.Sprintf(`{"user_id":%d,"name":"手机"}`, userID))
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create device status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Code string    `json:"code"`
		Data deviceDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Code != shared.CodeOK || created.Data.ID == 0 || created.Data.Name != "手机" {
		t.Fatalf("create response = %+v", created)
	}
	if !strings.Contains(created.Data.SubURL, "/d/") || created.Data.GenerationStatus != store.SubscriptionGenerationReady {
		t.Fatalf("device DTO = %+v", created.Data)
	}
	device, err := st.UserDeviceByID(ctx, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(created.Data.SubURL, device.SubToken) {
		t.Fatal("device DTO URL missing token")
	}
	if _, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash"); err != nil {
		t.Fatalf("device snapshot not published: %v", err)
	}
	// 重命名。
	rename := post(server.handleRenameUserDevice, "/api/user/device/rename", fmt.Sprintf(`{"device_id":%d,"name":"主力手机"}`, device.ID))
	var renamed struct {
		Code string    `json:"code"`
		Data deviceDTO `json:"data"`
	}
	if err := json.Unmarshal(rename.Body.Bytes(), &renamed); err != nil || renamed.Data.Name != "主力手机" {
		t.Fatalf("rename = %s err=%v", rename.Body.String(), err)
	}
	// 在线明细返回该设备（离线、无 IP），且不含密钥/明文 IP。
	detailRec := httptest.NewRecorder()
	server.handleUserOnlineDetail(detailRec, httptest.NewRequest(http.MethodGet, "/api/user/online-detail?user_id="+itoa64(userID), nil))
	if detailRec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailRec.Code, detailRec.Body.String())
	}
	if strings.Contains(detailRec.Body.String(), device.Secret) {
		t.Fatal("online detail leaked device secret")
	}
	var detailResp struct {
		Data userOnlineDetailDTO `json:"data"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detailResp); err != nil {
		t.Fatal(err)
	}
	if len(detailResp.Data.Devices) != 1 || detailResp.Data.Devices[0].Name != "主力手机" {
		t.Fatalf("detail devices = %+v", detailResp.Data.Devices)
	}
	if detailResp.Data.OnlineDeviceCount != nil {
		t.Fatalf("without sample online device count must be nil: %+v", detailResp.Data)
	}
	// 撤销：快照删除、旧链接 404、再撤销幂等。
	revoke := post(server.handleRevokeUserDevice, "/api/user/device/revoke", fmt.Sprintf(`{"device_id":%d}`, device.ID))
	if revoke.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", revoke.Code, revoke.Body.String())
	}
	if _, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash"); err == nil {
		t.Fatal("revoked device snapshot still readable")
	}
	req := httptest.NewRequest(http.MethodGet, "/d/"+device.SubToken+"?format=clash", nil)
	req.SetPathValue("token", device.SubToken)
	drec := httptest.NewRecorder()
	subSrv.ServeDeviceHTTP(drec, req)
	if drec.Code != http.StatusNotFound {
		t.Fatalf("revoked link status=%d body=%s", drec.Code, drec.Body.String())
	}
	syncSnapshot := func() (int, int64) {
		commands, err := st.CommandsByType(ctx, shared.TypeAddUser)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		var maxGen int64
		for _, cmd := range commands {
			var payload shared.AddUserPayload
			if json.Unmarshal(cmd.Data, &payload) == nil && payload.SyncClients {
				count++
				if payload.SyncGeneration > maxGen {
					maxGen = payload.SyncGeneration
				}
			}
		}
		return count, maxGen
	}
	beforeCount, beforeGen := syncSnapshot()
	again := post(server.handleRevokeUserDevice, "/api/user/device/revoke", fmt.Sprintf(`{"device_id":%d}`, device.ID))
	var againResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(again.Body.Bytes(), &againResp); err != nil || againResp.Code != shared.CodeOK {
		t.Fatalf("idempotent revoke body=%s err=%v", again.Body.String(), err)
	}
	afterCount, afterGen := syncSnapshot()
	if afterCount <= beforeCount || afterGen <= beforeGen {
		t.Fatalf("repeated revoke must enqueue a higher-generation authoritative sync (count %d→%d gen %d→%d)",
			beforeCount, afterCount, beforeGen, afterGen)
	}
}

func TestRevokeUserDeviceFailureNotReportedSuccessAndRetries(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "srv", Address: "203.0.113.10", BootstrapToken: "tok-revoke-fail", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "node", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "alice", "alice-uuid-revoke", "alice-token-revoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	badStore, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := badStore.Close(); err != nil {
		t.Fatal(err)
	}
	server := &Server{
		st: st, onlineUsers: &OnlineUsersTracker{}, subscriptions: sub.New(st, nil, nil),
		disp: dispatch.New(badStore, deviceTestRequester{}, dispatch.Options{}, dispatch.Events{}),
	}
	rec := httptest.NewRecorder()
	server.handleRevokeUserDevice(rec, httptest.NewRequest(http.MethodPost, "/api/user/device/revoke",
		strings.NewReader(fmt.Sprintf(`{"device_id":%d}`, device.ID))))
	var failed struct {
		Code string `json:"code"`
		Data any    `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Code == shared.CodeOK || failed.Data != nil {
		t.Fatalf("failed revoke must not report success: %s", rec.Body.String())
	}
	revoked, err := st.UserDeviceByID(ctx, device.ID)
	if err != nil || !revoked.Revoked() {
		t.Fatalf("device should remain revoked for retry: %+v err=%v", revoked, err)
	}
	// 恢复可用 dispatcher 后重复撤销必须重试扇出并成功。
	server.disp = dispatch.New(st, deviceTestRequester{}, dispatch.Options{}, dispatch.Events{})
	retry := httptest.NewRecorder()
	server.handleRevokeUserDevice(retry, httptest.NewRequest(http.MethodPost, "/api/user/device/revoke",
		strings.NewReader(fmt.Sprintf(`{"device_id":%d}`, device.ID))))
	var okResp struct {
		Code string `json:"code"`
		Data struct {
			Revoked bool `json:"revoked"`
		} `json:"data"`
	}
	if err := json.Unmarshal(retry.Body.Bytes(), &okResp); err != nil {
		t.Fatal(err)
	}
	if okResp.Code != shared.CodeOK || !okResp.Data.Revoked {
		t.Fatalf("retry revoke failed: %s", retry.Body.String())
	}
	commands, err := st.CommandsByType(ctx, shared.TypeAddUser)
	if err != nil || len(commands) == 0 {
		t.Fatalf("retry did not enqueue authoritative sync_clients: commands=%d err=%v", len(commands), err)
	}
	revokedIdentity := store.NodeDeviceStatIdentity(*device, shared.ProtocolVLESS)
	foundSync := false
	for _, cmd := range commands {
		var payload shared.AddUserPayload
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if !payload.SyncClients || payload.SyncGeneration <= 0 {
			t.Fatalf("retry enqueued non-authoritative credential command: %+v", payload)
		}
		foundSync = true
		for _, creds := range payload.Clients {
			for _, cred := range creds {
				if cred.Email == revokedIdentity {
					t.Fatalf("retry authoritative sync still contains revoked device identity %s", revokedIdentity)
				}
			}
		}
	}
	if !foundSync {
		t.Fatal("retry did not enqueue authoritative sync_clients")
	}
}

func TestResetUserSubscriptionTokenRotatesDeviceTokens(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "bob", "bob-uuid-panel", "old-user-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	subSrv := sub.New(st, nil, nil)
	serve := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/d/"+token+"?format=clash", nil)
		req.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		subSrv.ServeDeviceHTTP(rec, req)
		return rec
	}
	if rec := serve(device.SubToken); rec.Code != http.StatusOK {
		t.Fatalf("device link before reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	server := &Server{st: st, subscriptions: subSrv, onlineUsers: &OnlineUsersTracker{}}
	rec := httptest.NewRecorder()
	server.handleResetUserSubscriptionToken(rec, httptest.NewRequest(http.MethodPost,
		"/api/user/reset-subscription-token", strings.NewReader(fmt.Sprintf(`{"user_id": %d}`, userID))))
	if rec.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if oldRec := serve(device.SubToken); oldRec.Code != http.StatusNotFound {
		t.Fatalf("old device link status=%d, want 404", oldRec.Code)
	}
	updated, err := st.UserDeviceByID(ctx, device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SubToken == device.SubToken {
		t.Fatal("device token not rotated")
	}
	if newRec := serve(updated.SubToken); newRec.Code != http.StatusOK {
		t.Fatalf("new device link status=%d body=%s", newRec.Code, newRec.Body.String())
	}
	_ = time.Now
}
