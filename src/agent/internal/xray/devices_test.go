package xray

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"lattix/shared"
)

func TestApplyNodeWithClientsRendersSeparateCredentialAndIdentity(t *testing.T) {
	dir := t.TempDir()
	configPath := dir + "/config.json"
	bin := dir + "/xray"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(bin, configPath, "127.0.0.1:19099", &telemetryTestRunner{})
	vc := vlessPlainTemplate()
	credential := shared.ClientCredential{ID: "credential-uuid-device", Email: "device:public123"}
	realized, err := m.ApplyNodeWithClients(7, vc, []string{"legacy-user"}, []shared.ClientCredential{credential}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if realized.Port == 0 {
		t.Fatal("realized port missing")
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Inbounds []struct {
			Tag      string `json:"tag"`
			Settings struct {
				Clients []struct {
					ID    string `json:"id"`
					Email string `json:"email"`
				} `json:"clients"`
			} `json:"settings"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Inbounds) != 1 || len(config.Inbounds[0].Settings.Clients) != 2 {
		t.Fatalf("inbound clients = %+v", config.Inbounds)
	}
	byEmail := map[string]string{}
	for _, client := range config.Inbounds[0].Settings.Clients {
		byEmail[client.Email] = client.ID
	}
	if byEmail["device:public123"] != "credential-uuid-device" {
		t.Fatalf("device credential/email not separated: %+v", byEmail)
	}
	if byEmail["legacy-user"] != "legacy-user" {
		t.Fatalf("legacy client lost: %+v", byEmail)
	}
}

func TestMutateCredentialClientsAddsAndRemovesByIdentity(t *testing.T) {
	vc := vlessPlainTemplate()
	initial := fullConfig{}
	inbound := map[string]any{
		"tag":      "node_9",
		"protocol": "vless",
		"settings": map[string]any{
			"clients": []map[string]any{{"id": "legacy", "email": "legacy", "level": 0}},
		},
	}
	raw, _ := json.Marshal(inbound)
	initial.setInbounds([]json.RawMessage{raw})
	params := map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS, Flow: vc.Flow}}
	creds := map[string][]shared.ClientCredential{
		"node_9": {{ID: "cred-a", Email: "device:a"}, {ID: "cred-b", Email: "device:b"}},
	}
	added, changed := initial.mutateCredentialClients(true, params, creds)
	if len(changed) != 1 || changed[0] != "node_9" {
		t.Fatalf("add changed = %+v", changed)
	}
	// 幂等：重复添加不再变更。
	if _, changedAgain := added.mutateCredentialClients(true, params, creds); len(changedAgain) != 0 {
		t.Fatalf("idempotent add changed = %+v", changedAgain)
	}
	check := func(cfg fullConfig, wantEmails ...string) map[string]string {
		t.Helper()
		var out map[string]string
		for _, rawInbound := range cfg.inbounds() {
			var parsed struct {
				Settings struct {
					Clients []struct {
						ID    string `json:"id"`
						Email string `json:"email"`
					} `json:"clients"`
				} `json:"settings"`
			}
			if err := json.Unmarshal(rawInbound, &parsed); err != nil {
				t.Fatal(err)
			}
			out = map[string]string{}
			for _, c := range parsed.Settings.Clients {
				out[c.Email] = c.ID
			}
		}
		if len(out) != len(wantEmails) {
			t.Fatalf("clients = %+v, want emails %v", out, wantEmails)
		}
		return out
	}
	clients := check(added, "legacy", "device:a", "device:b")
	if clients["device:a"] != "cred-a" || clients["device:b"] != "cred-b" || clients["legacy"] != "legacy" {
		t.Fatalf("clients after add = %+v", clients)
	}
	remove := map[string][]shared.ClientCredential{"node_9": {{Email: "device:a"}, {Email: "device:b"}}}
	removed, changed := added.mutateCredentialClients(false, params, remove)
	if len(changed) != 1 {
		t.Fatalf("remove changed = %+v", changed)
	}
	clients = check(removed, "legacy")
	if _, ok := clients["device:a"]; ok {
		t.Fatal("device:a not removed")
	}
	if clients["legacy"] != "legacy" {
		t.Fatal("legacy identity removed")
	}
}

func TestCredentialEntrySocksUsesIdentityAndSeparatePassword(t *testing.T) {
	entry := clientCredentialEntry(shared.ProtocolSocks, "", "", shared.ClientCredential{ID: "secret-pass", Email: "device:public"})
	if entry["user"] != "device:public" || entry["pass"] != "secret-pass" {
		t.Fatalf("socks entry = %+v", entry)
	}
	legacy := clientCredentialEntry(shared.ProtocolHTTP, "", "", shared.ClientCredential{ID: "uuid", Email: "uuid"})
	if legacy["user"] != "uuid" || legacy["pass"] != "uuid" {
		t.Fatalf("legacy http entry = %+v", legacy)
	}
	client := clientCredentialEntry(shared.ProtocolVLESS, "xtls-rprx-vision", "", shared.ClientCredential{ID: "secret-pass", Email: "device:public"})
	if client["id"] != "secret-pass" || client["email"] != "device:public" {
		t.Fatalf("vless entry = %+v", client)
	}
	if strings.Contains(client["email"].(string), "secret") {
		t.Fatal("identity leaked secret")
	}
}

func TestSyncNodeClientsReconcilesDesiredStateKeepsTunnelAndLegacy(t *testing.T) {
	params := map[string]shared.UserNodeParams{"node_9": {Protocol: shared.ProtocolVLESS}}
	makeConfig := func() fullConfig {
		fc := fullConfig{}
		inbound := map[string]any{
			"tag": "node_9", "protocol": "vless",
			"settings": map[string]any{"clients": []map[string]any{
				{"id": "legacy", "email": "legacy", "level": 0},
				{"id": "old-user", "email": "old-user", "level": 0},
				{"id": "cred-a", "email": "device:a", "level": 0},
				{"id": "cred-b", "email": "device:b", "level": 0},
				{"id": "tunnel-id", "email": "tunnel:tunnel-id", "level": 0},
			}},
		}
		raw, _ := json.Marshal(inbound)
		fc.setInbounds([]json.RawMessage{raw})
		return fc
	}
	clients := []shared.ClientCredential{
		{ID: "cred-b", Email: "device:b"},
		{ID: "cred-c", Email: "device:c"},
	}
	cfg := makeConfig()
	next, delta, changed := cfg.syncNodeClients(params,
		map[string][]string{"node_9": {"legacy"}},
		map[string][]shared.ClientCredential{"node_9": clients})
	if len(changed) != 1 || changed[0] != "node_9" {
		t.Fatalf("changed = %+v", changed)
	}
	if len(delta.RemoveUsers["node_9"]) != 1 || delta.RemoveUsers["node_9"][0] != "old-user" {
		t.Fatalf("remove users = %+v", delta.RemoveUsers)
	}
	if len(delta.Removals["node_9"]) != 1 || delta.Removals["node_9"][0].Email != "device:a" {
		t.Fatalf("removals = %+v", delta.Removals)
	}
	if len(delta.Additions["node_9"]) != 1 || delta.Additions["node_9"][0].Email != "device:c" {
		t.Fatalf("additions = %+v", delta.Additions)
	}
	var parsed struct {
		Settings struct {
			Clients []struct {
				ID    string `json:"id"`
				Email string `json:"email"`
			} `json:"clients"`
		} `json:"settings"`
	}
	raw := next.inbounds()[0]
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	byEmail := map[string]string{}
	for _, c := range parsed.Settings.Clients {
		byEmail[c.Email] = c.ID
	}
	if len(byEmail) != 4 || byEmail["legacy"] != "legacy" || byEmail["device:b"] != "cred-b" ||
		byEmail["device:c"] != "cred-c" || byEmail["tunnel:tunnel-id"] != "tunnel-id" {
		t.Fatalf("clients after sync = %+v", byEmail)
	}
	if _, exists := byEmail["device:a"]; exists {
		t.Fatal("stale device:a was not removed")
	}
	if _, exists := byEmail["old-user"]; exists {
		t.Fatal("stale legacy user was not removed")
	}
	// 幂等：再次同步相同期望集合不产生变更。
	if _, _, changedAgain := next.syncNodeClients(params,
		map[string][]string{"node_9": {"legacy"}},
		map[string][]shared.ClientCredential{"node_9": clients}); len(changedAgain) != 0 {
		t.Fatalf("idempotent sync changed = %+v", changedAgain)
	}
	// 空期望集合清除全部业务条目（含旧用户与设备）但保留 tunnel:* 技术身份。
	cleared, delta, changed := next.syncNodeClients(params, nil, nil)
	if len(changed) != 1 || len(delta.RemoveUsers["node_9"]) != 1 || len(delta.Removals["node_9"]) != 2 ||
		len(delta.Additions["node_9"]) != 0 || len(delta.AddUsers["node_9"]) != 0 {
		t.Fatalf("clear delta = %+v changed=%+v", delta, changed)
	}
	if err := json.Unmarshal(cleared.inbounds()[0], &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Settings.Clients) != 1 || parsed.Settings.Clients[0].Email != "tunnel:tunnel-id" {
		t.Fatalf("clients after clear = %+v", parsed.Settings.Clients)
	}
	// 重新加入旧用户 UUID 与设备凭据。
	restored, delta, changed := cleared.syncNodeClients(params,
		map[string][]string{"node_9": {"new-user"}},
		map[string][]shared.ClientCredential{"node_9": {{ID: "cred-new", Email: "device:new"}}})
	if len(changed) != 1 || len(delta.AddUsers["node_9"]) != 1 || delta.AddUsers["node_9"][0] != "new-user" ||
		len(delta.Additions["node_9"]) != 1 || delta.Additions["node_9"][0].Email != "device:new" {
		t.Fatalf("restore delta = %+v changed=%+v", delta, changed)
	}
	if err := json.Unmarshal(restored.inbounds()[0], &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Settings.Clients) != 3 {
		t.Fatalf("restored clients = %+v", parsed.Settings.Clients)
	}
}

func TestSyncNodeClientsSocksAccounts(t *testing.T) {
	params := map[string]shared.UserNodeParams{"node_3": {Protocol: shared.ProtocolSocks}}
	inbound := map[string]any{
		"tag": "node_3", "protocol": "socks",
		"settings": map[string]any{"accounts": []map[string]any{
			{"user": "device:a", "pass": "cred-a"},
			{"user": "legacy", "pass": "legacy"},
		}},
	}
	raw, _ := json.Marshal(inbound)
	cfg := fullConfig{}
	cfg.setInbounds([]json.RawMessage{raw})
	next, delta, changed := cfg.syncNodeClients(params,
		map[string][]string{"node_3": {"legacy"}},
		map[string][]shared.ClientCredential{"node_3": {{ID: "cred-new", Email: "device:new"}}})
	if len(changed) != 1 {
		t.Fatalf("changed = %+v", changed)
	}
	if len(delta.Removals["node_3"]) != 1 || delta.Removals["node_3"][0].Email != "device:a" {
		t.Fatalf("socks removals = %+v", delta.Removals)
	}
	if len(delta.Additions["node_3"]) != 1 || delta.Additions["node_3"][0].Email != "device:new" {
		t.Fatalf("socks additions = %+v", delta.Additions)
	}
	var parsed struct {
		Settings struct {
			Accounts []struct {
				User string `json:"user"`
				Pass string `json:"pass"`
			} `json:"accounts"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(next.inbounds()[0], &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Settings.Accounts) != 2 {
		t.Fatalf("socks accounts = %+v", parsed.Settings.Accounts)
	}
}

func TestApplyUserMutationsSyncClientsReplacesConfig(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeCountingXrayBinary(t, dir)
	apiAddr, handler := startRecordingHandler(t)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, dir+"/xray.json", apiAddr, runner)
	seedUserBatchConfig(t, mgr, []string{"legacy-1", "old-user", "device:a", "device:b"})
	params := map[string]shared.UserNodeParams{
		"node_1": {Protocol: shared.ProtocolVLESS},
		"node_2": {Protocol: shared.ProtocolVLESS},
	}
	mutations := []UserMutation{{
		SyncClients: true, Add: true, Params: params,
		Users: map[string][]string{"node_1": {"legacy-1"}, "node_2": {"legacy-1"}},
		Clients: map[string][]shared.ClientCredential{
			"node_1": {
				{ID: "cred-b", Email: "device:b"},
				{ID: "cred-c", Email: "device:c"},
			},
			"node_2": {{ID: "cred-b", Email: "device:b"}},
		},
	}}
	if errs := mgr.ApplyUserMutations(mutations); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("sync mutations errs = %v", errs)
	}
	raw, err := os.ReadFile(mgr.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var fc fullConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		t.Fatal(err)
	}
	for _, inbound := range fc.inbounds() {
		var parsed struct {
			Tag      string `json:"tag"`
			Settings struct {
				Clients []struct {
					ID    string `json:"id"`
					Email string `json:"email"`
				} `json:"clients"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(inbound, &parsed); err != nil {
			t.Fatal(err)
		}
		byEmail := map[string]string{}
		for _, c := range parsed.Settings.Clients {
			byEmail[c.Email] = c.ID
		}
		if byEmail["legacy-1"] != "legacy-1" {
			t.Fatalf("%s legacy user missing: %+v", parsed.Tag, byEmail)
		}
		if _, exists := byEmail["old-user"]; exists {
			t.Fatalf("%s stale legacy user present: %+v", parsed.Tag, byEmail)
		}
		if _, exists := byEmail["device:a"]; exists {
			t.Fatalf("%s stale device:a still present: %+v", parsed.Tag, byEmail)
		}
		if byEmail["device:b"] != "cred-b" {
			t.Fatalf("%s device:b credential not replaced: %+v", parsed.Tag, byEmail)
		}
		if parsed.Tag == "node_1" && byEmail["device:c"] != "cred-c" {
			t.Fatalf("node_1 device:c missing: %+v", byEmail)
		}
		if parsed.Tag == "node_2" {
			if _, exists := byEmail["device:c"]; exists {
				t.Fatalf("node_2 should not have device:c: %+v", byEmail)
			}
		}
	}
	if handler.alters.Load() == 0 {
		t.Fatal("expected hot alter operations for change summary")
	}
}
