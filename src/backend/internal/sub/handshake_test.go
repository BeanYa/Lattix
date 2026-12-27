package sub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"lattix/backend/internal/store"
)

func TestDetectFormatLattixClients(t *testing.T) {
	cases := []struct {
		name string
		ua   string
		want string
	}{
		{"lattixd v0.0.1 macos arm64", "lattixd/0.0.1 (macos; arm64)", "clash"},
		{"lattixd v0.0.1 android arm64", "lattixd/0.0.1 (android; arm64)", "clash"},
		{"lattixad v0.0.1 macos arm64", "lattixad/0.0.1 (macos; arm64)", "clash"},
		{"lattixad v0.0.1 android arm64", "lattixad/0.0.1 (android; arm64)", "clash"},
		{"lattixad uppercase", "LATTIXAD/0.0.1 (linux; x86_64)", "clash"},
		{"lattixad mixed case", "LattixAd/0.0.1 (macos; arm64)", "clash"},
		{"lattixad without slash version", "lattixad 0.0.1", "clash"},
		{"lattixd macos arm64", "lattixd/1.0.0 (macos; aarch64)", "clash"},
		{"lattixd android arm64", "lattixd/1.0.0 (android; arm64)", "clash"},
		{"lattixd uppercase", "LATTIXD/2.0.0 (linux; x86_64)", "clash"},
		{"lattixd-admin macos arm64", "lattixd-admin/1.0.0 (macos; aarch64)", "clash"},
		{"lattixd-admin android arm64", "lattixd-admin/1.0.0 (android; arm64)", "clash"},
		{"lattixd-admin uppercase", "LATTIXD-ADMIN/1.0.0 (windows; x86_64)", "clash"},
		{"lattixrelay macos arm64", "LattixRelay/1.0.0 (macos; aarch64)", "clash"},
		{"lattixrelay lowercase", "lattixrelay/0.9.0", "clash"},
		{"lattixrelay windows", "LattixRelay/1.2.3 (windows; x86_64)", "clash"},
		{"lattixrelay linux", "LATTIXRELAY/2.0.0 (linux; x86_64)", "clash"},
		{"lattixad with leading product token", "curl/8.0 lattixad/0.0.1 (android; arm64)", "clash"},
		{"bare lattix is not a known client", "Lattix/0.0.1 (macos; arm64)", "links"},
		{"unknown falls back to links", "CustomFetcher/1.0.0", "links"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/sub/test-token", nil)
			req.Header.Set("User-Agent", tc.ua)
			if got := detectFormat(req); got != tc.want {
				t.Fatalf("detectFormat(%q) = %q, want %q", tc.ua, got, tc.want)
			}
		})
	}
}

func TestHandleSubClientsIncludesLattixClients(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.InsertUser(ctx, "alice", "uuid-alice", "tok-alice", nil); err != nil {
		t.Fatal(err)
	}
	srv := New(st, func(*http.Request) string { return "https://panel.example" }, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/sub/tok-alice/clients", nil)
	req.SetPathValue("token", "tok-alice")
	rec := httptest.NewRecorder()
	srv.HandleSubClients(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var clients []ClientInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &clients); err != nil {
		t.Fatal(err)
	}
	if len(clients) == 0 || clients[0].Name != "lattixd" {
		t.Fatalf("expected lattixd listed first, got %+v", clients[:min(1, len(clients))])
	}
	wantClients := []struct {
		name      string
		scheme    string
		platforms []string
	}{
		{"lattixd", "lattixd://connect?url=", []string{"macos", "windows", "linux", "android"}},
		{"LattixRelay", "lattixrelay://connect?url=", []string{"macos", "windows", "linux"}},
	}
	for _, want := range wantClients {
		found := map[string]ClientInfo{}
		for _, c := range clients {
			if c.Name == want.name {
				found[c.Platform] = c
			}
		}
		for _, platform := range want.platforms {
			c, ok := found[platform]
			if !ok {
				t.Fatalf("missing %s entry for platform %s", want.name, platform)
			}
			if c.Format != "clash" {
				t.Fatalf("%s %s format = %q, want clash", want.name, platform, c.Format)
			}
			if !strings.HasPrefix(c.Deeplink, want.scheme) || !strings.Contains(c.Deeplink, "&name=") {
				t.Fatalf("%s %s unexpected deeplink = %q", want.name, platform, c.Deeplink)
			}
		}
	}
}

func TestClientHandshake(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.SetSetting(ctx, store.SettingPanelShort, "TestPanel"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingSubTitle, "My Sub"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingSubAnnouncement, "Hello relay"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingSubUpdateInterval, "12"); err != nil {
		t.Fatal(err)
	}
	wantInstanceID, err := st.PanelInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	if _, err := st.InsertUser(ctx, "active", "u-active", "tok-active", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.AddTraffic(ctx, 0, "u-active", 1234, 5678); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertUser(ctx, "expired", "u-expired", "tok-expired", &past); err != nil {
		t.Fatal(err)
	}
	disabledID, err := st.InsertUser(ctx, "disabled", "u-disabled", "tok-disabled", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDisabled(ctx, disabledID, true); err != nil {
		t.Fatal(err)
	}
	quotaID, err := st.InsertUser(ctx, "quota", "u-quota", "tok-quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserQuotaExhausted(ctx, quotaID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertUserFull(ctx, store.User{
		Name: "later", UUID: "u-later", SubToken: "tok-later", EffectiveAt: &future,
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, func(*http.Request) string { return "https://panel.example/" }, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/client/handshake", srv.HandleClientHandshake)
	mux.HandleFunc("POST /api/sub/{token}/handshake", srv.HandleSubHandshake)

	assertHandshakeContract := func(t *testing.T, raw []byte, token, wantStatus, wantReason string) ClientHandshakeResponse {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, raw)
		}
		var resp ClientHandshakeResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.ProtocolVersion != 1 {
			t.Fatalf("protocol_version = %d, want 1", resp.ProtocolVersion)
		}
		if resp.Panel.Name != "TestPanel" || resp.Panel.PublicURL != "https://panel.example" ||
			resp.Panel.InstanceID != wantInstanceID || resp.Panel.MinClientVersion != "0.0.1" {
			t.Fatalf("unexpected panel info: %+v", resp.Panel)
		}
		if resp.Auth.Mode != "sub_token" || !resp.Auth.TokenValid ||
			resp.Auth.Status != wantStatus || resp.Auth.BlockedReason != wantReason {
			t.Fatalf("unexpected auth info: %+v (want status=%q reason=%q)", resp.Auth, wantStatus, wantReason)
		}
		base := "https://panel.example"
		wantEndpoints := HandshakeEndpoints{
			SubscriptionURL:    base + "/sub/" + token,
			SubscriptionFormat: "clash",
			InfoURL:            base + "/api/sub/" + token + "/info",
			StatusURL:          base + "/api/sub/" + token + "/status",
			VisibilityURL:      base + "/api/sub/" + token + "/visibility",
			TemplateConfigURL:  base + "/api/sub/" + token + "/template-config",
			PublicationJobsURL: base + "/api/sub/" + token + "/publication-jobs",
			HistoryURL:         base + "/api/sub/" + token + "/history",
		}
		if resp.Endpoints != wantEndpoints {
			t.Fatalf("endpoints = %+v, want %+v", resp.Endpoints, wantEndpoints)
		}
		if !slices.Contains(resp.Capabilities, "custom_ua_lattixd") {
			t.Fatalf("capabilities missing custom_ua_lattixd: %v", resp.Capabilities)
		}
		if !slices.Contains(resp.Capabilities, "custom_ua_lattixad") {
			t.Fatalf("capabilities missing custom_ua_lattixad: %v", resp.Capabilities)
		}
		if !slices.Contains(resp.Capabilities, "custom_ua_lattixrelay") {
			t.Fatalf("capabilities missing custom_ua_lattixrelay: %v", resp.Capabilities)
		}
		return resp
	}

	statusCases := []struct {
		name       string
		token      string
		wantStatus string
		wantReason string
	}{
		{"active", "tok-active", "active", ""},
		{"expired", "tok-expired", "expired", "subscription expired"},
		{"disabled", "tok-disabled", "disabled", "subscription disabled"},
		{"quota_exhausted", "tok-quota", "quota_exhausted", "subscription quota exhausted"},
		{"not_effective", "tok-later", "not_effective", "subscription not yet effective"},
	}
	for _, tc := range statusCases {
		t.Run("bearer_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{"client_name":"LattixRelay","client_version":"1.0.0","platform":"macos","arch":"aarch64","device_name":"dev"}`))
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			resp := assertHandshakeContract(t, rec.Body.Bytes(), tc.token, tc.wantStatus, tc.wantReason)
			if resp.User.Title != "My Sub" || resp.User.Announcement != "Hello relay" || resp.User.UpdateInterval != "12" {
				t.Fatalf("unexpected user metadata: %+v", resp.User)
			}
			if tc.name == "active" {
				if resp.User.UsedUp != 1234 || resp.User.UsedDown != 5678 || resp.User.TrafficLimit != 0 {
					t.Fatalf("unexpected traffic totals: %+v", resp.User)
				}
			}
		})
	}

	t.Run("missing_token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
		}
	})

	t.Run("empty_body_missing_token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("invalid_token_no_leak", func(t *testing.T) {
		secret := "super-secret-bad-token-xyz"
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404, body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("error body leaked raw token: %s", rec.Body.String())
		}
	})

	t.Run("json_token_fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{"token":"tok-active","client_name":"LattixRelay"}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertHandshakeContract(t, rec.Body.Bytes(), "tok-active", "active", "")
	})

	t.Run("path_token_empty_body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sub/tok-active/handshake", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		resp := assertHandshakeContract(t, rec.Body.Bytes(), "tok-active", "active", "")
		if resp.User.Name != "active" {
			t.Fatalf("user.name = %q, want active", resp.User.Name)
		}
		// Ensure expires_at and effective_at serialize explicitly as null.
		var rawMap map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &rawMap)
		userMap := rawMap["user"].(map[string]any)
		if v, exists := userMap["expires_at"]; !exists || v != nil {
			t.Fatalf("expected expires_at: null, exists=%v val=%v", exists, v)
		}
		if v, exists := userMap["effective_at"]; !exists || v != nil {
			t.Fatalf("expected effective_at: null, exists=%v val=%v", exists, v)
		}
	})

	t.Run("path_token_invalid", func(t *testing.T) {
		secret := "bad-path-tok-999"
		req := httptest.NewRequest(http.MethodPost, "/api/sub/"+secret+"/handshake", bytes.NewBufferString(`{}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404, body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("error body leaked raw token: %s", rec.Body.String())
		}
	})

	t.Run("malformed_json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{bad`))
		req.Header.Set("Authorization", "Bearer tok-active")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("empty_body_with_authorization", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", nil)
		req.Header.Set("Authorization", "bearer tok-active")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertHandshakeContract(t, rec.Body.Bytes(), "tok-active", "active", "")
	})

	t.Run("authorization_precedence_over_body_token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{"token":"tok-expired"}`))
		req.Header.Set("Authorization", "Bearer tok-active")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertHandshakeContract(t, rec.Body.Bytes(), "tok-active", "active", "")
	})

	t.Run("path_token_precedence_over_body_token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sub/tok-active/handshake", bytes.NewBufferString(`{"token":"tok-expired"}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertHandshakeContract(t, rec.Body.Bytes(), "tok-active", "active", "")
	})

	t.Run("empty_path_token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sub/tok-active/handshake", nil)
		req.SetPathValue("token", "")
		rec := httptest.NewRecorder()
		srv.HandleSubHandshake(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("trailing_json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{"token":"tok-active"}{"token":"tok-expired"}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("wrong_field_type", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", bytes.NewBufferString(`{"token":123}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("oversized_body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/client/handshake", strings.NewReader(strings.Repeat("x", handshakeMaxBodyBytes+1)))
		req.Header.Set("Authorization", "Bearer tok-active")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("panel_name_fallback_to_subtitle_then_default", func(t *testing.T) {
		if err := st.DeleteSetting(ctx, store.SettingPanelShort); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/sub/tok-active/handshake", bytes.NewBufferString(`{}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var resp ClientHandshakeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Panel.Name != "My Sub" {
			t.Fatalf("panel.name = %q, want My Sub", resp.Panel.Name)
		}

		if err := st.DeleteSetting(ctx, store.SettingSubTitle); err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(http.MethodPost, "/api/sub/tok-active/handshake", bytes.NewBufferString(`{}`))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Panel.Name != "Lattix" {
			t.Fatalf("panel.name = %q, want Lattix", resp.Panel.Name)
		}
	})
}
