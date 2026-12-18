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
