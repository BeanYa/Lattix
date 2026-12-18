package xray

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lattix/shared"
)

func seedClientsWithTunnel(t *testing.T, m *Manager, clients []map[string]any) {
	t.Helper()
	inbounds := make([]json.RawMessage, 0, 1)
	raw, err := json.Marshal(map[string]any{
		"tag": "node_1", "listen": "0.0.0.0", "port": 10001, "protocol": "vless",
		"settings": map[string]any{"clients": clients, "decryption": "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	inbounds = append(inbounds, raw)
	fc := m.skeleton()
	fc.setInbounds(inbounds)
	b, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.configPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	m.invalidateConfigCache()
}

func configClientIdentities(t *testing.T, m *Manager) []string {
	t.Helper()
	raw, err := os.ReadFile(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var fc fullConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		t.Fatal(err)
	}
	for _, inbound := range fc.inbounds() {
		if inboundTag(inbound) != "node_1" {
			continue
		}
		var parsed struct {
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
		out := make([]string, 0, len(parsed.Settings.Clients))
		for _, client := range parsed.Settings.Clients {
			out = append(out, client.ID+"/"+client.Email)
		}
		return out
	}
	t.Fatal("node_1 inbound missing")
	return nil
}

func hasIdentity(list []string, ident string) bool {
	for _, item := range list {
		if item == ident {
			return true
		}
	}
	return false
}

// 权威 SyncClients 只按真实差异热操作：已有 A/legacy/tunnel 时加 B 只能热加 B；
// 撤销 A 留 B 只能热移 A；重复同一快照不得产生验证/热操作/重启。VLESS 热操作
// 全程不得触发不必要的 Xray 重启。
func TestAuthoritativeSyncClientsDiffsOnlyChangedCredentials(t *testing.T) {
	dir := t.TempDir()
	bin, countPath := writeCountingXrayBinary(t, dir)
	apiAddr, handler := startRecordingHandler(t)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), apiAddr, runner)
	seedClientsWithTunnel(t, mgr, []map[string]any{
		{"id": "legacy-1", "email": "legacy-1", "level": 0},
		{"id": "cred-a", "email": "device:a", "level": 0},
		{"id": "tunnel-id", "email": "tunnel:t1", "level": 0},
	})
	params := map[string]shared.UserNodeParams{"node_1": {Protocol: shared.ProtocolVLESS}}
	credA := shared.ClientCredential{ID: "cred-a", Email: "device:a"}
	credB := shared.ClientCredential{ID: "cred-b", Email: "device:b"}

	// 1) 已有 A 再加 B：只允许一次 AddUserOperation(device:b)。
	errs := mgr.ApplyUserMutations([]UserMutation{{
		SyncClients: true, Add: true, Params: params,
		Users:   map[string][]string{"node_1": {"legacy-1"}},
		Clients: map[string][]shared.ClientCredential{"node_1": {credA, credB}},
	}})
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("add B sync errs=%v", errs)
	}
	events := handler.snapshot()
	if len(events) != 1 || events[0].Kind != "add" || events[0].Email != "device:b" || events[0].Tag != "node_1" {
		t.Fatalf("add B hot operations = %+v, want only add device:b on node_1", events)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("add B caused %d Xray restart(s), want 0", got)
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("add B validation invocations=%d want 1", got)
	}
	idents := configClientIdentities(t, mgr)
	for _, want := range []string{"cred-a/device:a", "cred-b/device:b", "legacy-1/legacy-1", "tunnel-id/tunnel:t1"} {
		if !hasIdentity(idents, want) {
			t.Fatalf("after add B config missing %s: %v", want, idents)
		}
	}

	// 2) 撤销 A 留 B：只允许一次 RemoveUserOperation(device:a)。
	errs = mgr.ApplyUserMutations([]UserMutation{{
		SyncClients: true, Add: true, Params: params,
		Users:   map[string][]string{"node_1": {"legacy-1"}},
		Clients: map[string][]shared.ClientCredential{"node_1": {credB}},
	}})
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("revoke A sync errs=%v", errs)
	}
	events = handler.snapshot()
	if len(events) != 2 {
		t.Fatalf("revoke A hot operations total=%d want 2 (add B + remove A): %+v", len(events), events)
	}
	if last := events[1]; last.Kind != "remove" || last.Email != "device:a" || last.Tag != "node_1" {
		t.Fatalf("revoke A hot operation = %+v, want only remove device:a", last)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("revoke A caused %d Xray restart(s), want 0", got)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("revoke A validation invocations=%d want 2", got)
	}
	idents = configClientIdentities(t, mgr)
	if hasIdentity(idents, "cred-a/device:a") {
		t.Fatalf("revoked A still present: %v", idents)
	}
	for _, want := range []string{"cred-b/device:b", "legacy-1/legacy-1", "tunnel-id/tunnel:t1"} {
		if !hasIdentity(idents, want) {
			t.Fatalf("after revoke A config missing %s: %v", want, idents)
		}
	}

	// 3) 重复同一快照：无配置改写、无验证、无热操作、无重启。
	errs = mgr.ApplyUserMutations([]UserMutation{{
		SyncClients: true, Add: true, Params: params,
		Users:   map[string][]string{"node_1": {"legacy-1"}},
		Clients: map[string][]shared.ClientCredential{"node_1": {credB}},
	}})
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("idempotent sync errs=%v", errs)
	}
	if got := len(handler.snapshot()); got != 2 {
		t.Fatalf("idempotent sync issued extra hot operations: total=%d want 2", got)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("idempotent sync rewrote/validated config: invocations=%d want 2", got)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("idempotent sync caused %d restart(s)", got)
	}
	idents = configClientIdentities(t, mgr)
	if len(idents) != 3 || !hasIdentity(idents, "cred-b/device:b") || !hasIdentity(idents, "legacy-1/legacy-1") || !hasIdentity(idents, "tunnel-id/tunnel:t1") {
		t.Fatalf("idempotent sync changed config unexpectedly: %v", idents)
	}
}

// 正常长度万级合成凭据（UUID 36 字符 / HTTP-SOCKS 安全或标准设备统计身份长度量级）
// 实测权威同步的幂等、增、删耗时与范围；只记录耗时，不做脆弱的硬耗时断言。
func TestAuthoritativeSyncClientsTenThousandNormalLengthTiming(t *testing.T) {
	dir := t.TempDir()
	bin, countPath := writeCountingXrayBinary(t, dir)
	apiAddr, handler := startRecordingHandler(t)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), apiAddr, runner)

	const total = 10000
	seedClients := make([]map[string]any, 0, total+2)
	seedClients = append(seedClients,
		map[string]any{"id": "legacy-1", "email": "legacy-1", "level": 0},
		map[string]any{"id": "tunnel-id", "email": "tunnel:t1", "level": 0},
	)
	desiredClients := make([]shared.ClientCredential, 0, total+1)
	for i := 0; i < total; i++ {
		cred := shared.ClientCredential{
			ID:    formatSyntheticUUID(i),
			Email: formatSyntheticDeviceIdentity(i),
		}
		desiredClients = append(desiredClients, cred)
		seedClients = append(seedClients, map[string]any{"id": cred.ID, "email": cred.Email, "level": 0})
	}
	seedClientsWithTunnel(t, mgr, seedClients)
	params := map[string]shared.UserNodeParams{"node_1": {Protocol: shared.ProtocolVLESS}}
	syncMutation := func(clients []shared.ClientCredential) []UserMutation {
		return []UserMutation{{
			SyncClients: true, Add: true, Params: params,
			Users:   map[string][]string{"node_1": {"legacy-1"}},
			Clients: map[string][]shared.ClientCredential{"node_1": clients},
		}}
	}

	// 1) 10k 同集合幂等：无热操作、无验证/重写、无重启。
	start := time.Now()
	if errs := mgr.ApplyUserMutations(syncMutation(desiredClients)); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("10k idempotent sync errs=%v", errs)
	}
	idempotentElapsed := time.Since(start)
	if got := len(handler.snapshot()); got != 0 {
		t.Fatalf("10k idempotent sync hot operations=%d want 0", got)
	}
	if got := countInvocations(t, countPath); got != 0 {
		t.Fatalf("10k idempotent sync rewrote/validated config: invocations=%d", got)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("10k idempotent sync restart count=%d", got)
	}

	// 2) 10k 基础上加一个新凭据：只热加新条目。
	added := shared.ClientCredential{
		ID:    formatSyntheticUUID(total),
		Email: formatSyntheticDeviceIdentity(total),
	}
	withNew := append(append([]shared.ClientCredential(nil), desiredClients...), added)
	start = time.Now()
	if errs := mgr.ApplyUserMutations(syncMutation(withNew)); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("10k add sync errs=%v", errs)
	}
	addElapsed := time.Since(start)
	events := handler.snapshot()
	if len(events) != 1 || events[0].Kind != "add" || events[0].Email != added.Email {
		t.Fatalf("10k add hot operations=%+v want only add %s", events, added.Email)
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("10k add validation invocations=%d want 1", got)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("10k add restart count=%d", got)
	}

	// 3) 10k 集合中移除一个既有凭据：只热移该条目。
	removed := desiredClients[1234]
	withoutRemoved := make([]shared.ClientCredential, 0, len(withNew)-1)
	for _, cred := range withNew {
		if cred.Email == removed.Email {
			continue
		}
		withoutRemoved = append(withoutRemoved, cred)
	}
	start = time.Now()
	if errs := mgr.ApplyUserMutations(syncMutation(withoutRemoved)); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("10k remove sync errs=%v", errs)
	}
	removeElapsed := time.Since(start)
	events = handler.snapshot()
	if len(events) != 2 || events[1].Kind != "remove" || events[1].Email != removed.Email {
		t.Fatalf("10k remove hot operations=%+v want only remove %s", events, removed.Email)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("10k remove validation invocations=%d want 2", got)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("10k remove restart count=%d", got)
	}
	idents := configClientIdentities(t, mgr)
	if len(idents) != total+2 { // 9999 device + legacy + tunnel
		t.Fatalf("10k remove config identities=%d want %d", len(idents), total+2)
	}
	if hasIdentity(idents, removed.ID+"/"+removed.Email) || !hasIdentity(idents, added.ID+"/"+added.Email) {
		t.Fatalf("10k remove config set mismatch: removed present=%v added present=%v",
			hasIdentity(idents, removed.ID+"/"+removed.Email), hasIdentity(idents, added.ID+"/"+added.Email))
	}

	// 4) 最终集合重复同步：无热操作、无验证、无重启。
	start = time.Now()
	if errs := mgr.ApplyUserMutations(syncMutation(withoutRemoved)); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("10k repeat sync errs=%v", errs)
	}
	repeatElapsed := time.Since(start)
	if got := len(handler.snapshot()); got != 2 {
		t.Fatalf("10k repeat hot operations=%d want 2", got)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("10k repeat validation invocations=%d want 2", got)
	}
	if got := runner.restarts.Load(); got != 0 {
		t.Fatalf("10k repeat restart count=%d", got)
	}
	t.Logf("sync_clients 10k normal-length timing: idempotent=%s add=%s remove=%s repeat=%s alters=2 validations=2 restarts=0",
		idempotentElapsed, addElapsed, removeElapsed, repeatElapsed)
}

func formatSyntheticUUID(i int) string {
	const hexDigits = "0123456789abcdef"
	raw := make([]byte, 32)
	for pos := 31; pos >= 0 && i > 0; pos-- {
		raw[pos] = hexDigits[i%16]
		i /= 16
	}
	for j := range raw {
		if raw[j] == 0 {
			raw[j] = '0'
		}
	}
	s := string(raw)
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

func formatSyntheticDeviceIdentity(i int) string {
	const hexDigits = "0123456789abcdef"
	raw := make([]byte, 24)
	for pos := 23; pos >= 0 && i > 0; pos-- {
		raw[pos] = hexDigits[i%16]
		i /= 16
	}
	for j := range raw {
		if raw[j] == 0 {
			raw[j] = '0'
		}
	}
	return "device:" + string(raw)
}
