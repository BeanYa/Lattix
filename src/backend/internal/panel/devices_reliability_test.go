package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"lattix/backend/internal/dispatch"
	"lattix/backend/internal/store"
	"lattix/backend/internal/sub"
	"lattix/shared"
)

func openExternalTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

func TestResetSubscriptionTokenReadFailureDoesNotRotateOrPartiallyUpdate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "reset-read-failure.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "alice-reset", "alice-reset-uuid", "original-user-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUserDevice(ctx, userID, "手机"); err != nil {
		t.Fatal(err)
	}
	server := &Server{st: st, subscriptions: sub.New(st, nil, nil), onlineUsers: &OnlineUsersTracker{}}
	ext := openExternalTestDB(t, path)
	defer ext.Close()
	if _, err := ext.ExecContext(ctx, `DROP TABLE user_devices`); err != nil {
		t.Fatalf("drop user_devices: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/user/reset-subscription-token", strings.NewReader(fmt.Sprintf(`{"user_id":%d}`, userID)))
	server.handleResetUserSubscriptionToken(rec, req)
	var resetResp struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resetResp); err != nil {
		t.Fatal(err)
	}
	if resetResp.Code != shared.CodeInternalError || !strings.Contains(resetResp.Message, "读取设备订阅令牌失败") {
		t.Fatalf("reset token response=%+v body=%s, want INTERNAL_ERROR on device token read failure", resetResp, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "读取设备订阅令牌失败") {
		t.Fatalf("reset token error should explain device read failure: %s", rec.Body.String())
	}
	user, err := st.UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if user.SubToken != "original-user-token" {
		t.Fatalf("user token changed despite device read failure: %q", user.SubToken)
	}
}

func TestDeviceCreateDispatchFailureVisibleAndRetryable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "device-sync-failure.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "srv-retry", Address: "203.0.113.30", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "node-retry", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "alice-retry", "alice-retry-uuid", "alice-retry-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	manager := &Server{
		st: st, subscriptions: sub.New(st, nil, nil), onlineUsers: &OnlineUsersTracker{},
		disp: dispatch.New(st, deviceTestRequester{}, dispatch.Options{}, dispatch.Events{}),
	}
	ext := openExternalTestDB(t, path)
	defer ext.Close()
	// 注入命令入队失败，模拟凭据派发失败。
	if _, err := ext.ExecContext(ctx, `CREATE TRIGGER fail_command_insert BEFORE INSERT ON commands
		BEGIN SELECT RAISE(ABORT, 'injected dispatch failure'); END`); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/user/device/create", strings.NewReader(fmt.Sprintf(`{"user_id":%d,"name":"手机"}`, userID)))
	manager.handleCreateUserDevice(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Code string    `json:"code"`
		Data deviceDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Code != shared.CodeOK || created.Data.SyncError == "" {
		t.Fatalf("dispatch failure not visible in create DTO: %+v", created)
	}
	deviceID := created.Data.ID
	device, err := st.UserDeviceByID(ctx, deviceID)
	if err != nil || device.SyncError == "" {
		t.Fatalf("persisted device sync_error missing: %+v %v", device, err)
	}
	// 重试仍失败时必须保持可见错误并返回失败，不能静默清除。
	regenRec := httptest.NewRecorder()
	regenReq := httptest.NewRequest(http.MethodPost, "/api/user/device/regenerate", strings.NewReader(fmt.Sprintf(`{"device_id":%d}`, deviceID)))
	manager.handleRegenerateUserDevice(regenRec, regenReq)
	var failedRetry struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(regenRec.Body.Bytes(), &failedRetry); err != nil || failedRetry.Code != shared.CodeInternalError {
		t.Fatalf("retry while dispatch broken status=%d body=%s", regenRec.Code, regenRec.Body.String())
	}
	device, _ = st.UserDeviceByID(ctx, deviceID)
	if device.SyncError == "" {
		t.Fatal("sync_error was cleared while dispatch still failed")
	}
	// 修复派发后重试成功并清除 sync_error。
	if _, err := ext.ExecContext(ctx, `DROP TRIGGER fail_command_insert`); err != nil {
		t.Fatal(err)
	}
	regenRec = httptest.NewRecorder()
	regenReq = httptest.NewRequest(http.MethodPost, "/api/user/device/regenerate", strings.NewReader(fmt.Sprintf(`{"device_id":%d}`, deviceID)))
	manager.handleRegenerateUserDevice(regenRec, regenReq)
	if regenRec.Code != http.StatusOK && regenRec.Code != http.StatusCreated {
		t.Fatalf("retry after dispatch fixed status=%d body=%s", regenRec.Code, regenRec.Body.String())
	}
	var regenerated struct {
		Code string    `json:"code"`
		Data deviceDTO `json:"data"`
	}
	if err := json.Unmarshal(regenRec.Body.Bytes(), &regenerated); err != nil || regenerated.Data.SyncError != "" {
		t.Fatalf("sync_error not cleared after successful retry: %s err=%v", regenRec.Body.String(), err)
	}
}
