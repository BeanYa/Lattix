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

	"lattix/backend/internal/store"
	"lattix/backend/internal/sub"
	"lattix/shared"
)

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
	server := &Server{st: st, subscriptions: subSrv, onlineUsers: &OnlineUsersTracker{}}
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
	if again := post(server.handleRevokeUserDevice, "/api/user/device/revoke", fmt.Sprintf(`{"device_id":%d}`, device.ID)); again.Code != http.StatusOK {
		t.Fatalf("idempotent revoke status=%d", again.Code)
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
