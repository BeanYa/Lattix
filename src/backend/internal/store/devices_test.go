package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"lattix/shared"
)

func TestUserDeviceCRUDAndTokens(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "alice", "alice-uuid-dev", "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	phone, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	if phone.PublicID == "" || phone.Secret == "" || len(phone.SubToken) != 32 {
		t.Fatalf("device identity incomplete: %+v", phone)
	}
	laptop, err := st.CreateUserDevice(ctx, userID, "笔记本")
	if err != nil {
		t.Fatal(err)
	}
	if phone.PublicID == laptop.PublicID || phone.Secret == laptop.Secret || phone.SubToken == laptop.SubToken {
		t.Fatal("device identities must be independent")
	}
	if phone.UserUUID != "alice-uuid-dev" {
		t.Fatalf("device user uuid = %q", phone.UserUUID)
	}
	listed, err := st.ListUserDevices(ctx, userID, false)
	if err != nil || len(listed) != 2 || listed[0].ID != phone.ID || listed[1].ID != laptop.ID {
		t.Fatalf("list devices = %+v, %v", listed, err)
	}
	renamed, err := st.RenameUserDevice(ctx, phone.ID, "主力手机")
	if err != nil || renamed.Name != "主力手机" {
		t.Fatalf("rename = %+v, %v", renamed, err)
	}
	byToken, err := st.UserDeviceBySubToken(ctx, phone.SubToken)
	if err != nil || byToken.ID != phone.ID {
		t.Fatalf("by token = %+v, %v", byToken, err)
	}
	rotated, err := st.RotateUserDeviceTokens(ctx, userID)
	if err != nil || len(rotated) != 2 {
		t.Fatalf("rotate tokens = %+v, %v", rotated, err)
	}
	for _, device := range rotated {
		if device.SubToken == phone.SubToken || device.SubToken == laptop.SubToken {
			t.Fatal("device token not rotated")
		}
	}
	revoked, err := st.RevokeUserDevice(ctx, phone.ID)
	if err != nil || !revoked.Revoked() {
		t.Fatalf("revoked = %+v, %v", revoked, err)
	}
	// 撤销后：默认列表不含、含撤销列表仍保留（记账归属与防恢复）、重命名失败。
	active, err := st.ListUserDevices(ctx, userID, false)
	if err != nil || len(active) != 1 || active[0].ID != laptop.ID {
		t.Fatalf("active devices after revoke = %+v, %v", active, err)
	}
	all, err := st.ListUserDevices(ctx, userID, true)
	if err != nil || len(all) != 2 {
		t.Fatalf("all devices after revoke = %+v, %v", all, err)
	}
	if _, err := st.RenameUserDevice(ctx, phone.ID, "再来"); err == nil {
		t.Fatal("rename revoked device should fail")
	}
	// 身份解析包含撤销标记。
	identities := st.DeviceIdentitiesByPublicIDs(ctx, []string{phone.PublicID, laptop.PublicID})
	if !identities[phone.PublicID].Revoked || identities[laptop.PublicID].Revoked {
		t.Fatalf("identities = %+v", identities)
	}
	if identities[laptop.PublicID].UserUUID != "alice-uuid-dev" {
		t.Fatalf("identity user uuid = %q", identities[laptop.PublicID].UserUUID)
	}
}

func TestDeviceCredentialsAreScopedAndDeterministic(t *testing.T) {
	device := UserDevice{PublicID: "abc123", Secret: "secret-1"}
	a := NodeDeviceCredential(device, 7)
	b := NodeDeviceCredential(device, 7)
	c := NodeDeviceCredential(device, 8)
	d := ChainDeviceCredential(device, 7)
	if a == "" || a != b {
		t.Fatalf("node credential must be deterministic: %q %q", a, b)
	}
	if a == c || a == d || c == d {
		t.Fatal("credentials must be isolated per node and chain scope")
	}
	if NodeDeviceEmail(device) != "device:abc123" {
		t.Fatalf("node device email = %q", NodeDeviceEmail(device))
	}
	if ChainDeviceEmail(device, 9) != "device:abc123:9" {
		t.Fatalf("chain device email = %q", ChainDeviceEmail(device, 9))
	}
	if _, ok := shared.ParseDeviceIdentity("device:abc123:9"); !ok {
		t.Fatal("device chain identity failed to parse")
	}
}

func TestCatalogNodeDeviceClientsFollowsAuthorizationAndLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "srv", Address: "203.0.113.10", BootstrapToken: "tok-dev-node", MachineType: MachineTypeDirect, CountryCode: "US"})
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
	userID, err := st.InsertUser(ctx, "bob", "bob-uuid-dev", "bob-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "平板")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now); err != nil || len(clients) != 0 {
		t.Fatalf("unassigned node device clients = %+v, %v", clients, err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now)
	if err != nil || len(clients) != 1 {
		t.Fatalf("node device clients = %+v, %v", clients, err)
	}
	if clients[0].ID != NodeDeviceCredential(*device, nodeID) || clients[0].Email != NodeDeviceEmail(*device) {
		t.Fatalf("client credential mismatch: %+v", clients[0])
	}
	// 撤销设备后不再下发。
	if _, err := st.RevokeUserDevice(ctx, device.ID); err != nil {
		t.Fatal(err)
	}
	if clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now); err != nil || len(clients) != 0 {
		t.Fatalf("revoked device still provisioned: %+v, %v", clients, err)
	}
	// 停用用户后不再下发。
	device2, err := st.CreateUserDevice(ctx, userID, "备用")
	if err != nil {
		t.Fatal(err)
	}
	if clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now); err != nil || len(clients) != 1 {
		t.Fatalf("second device = %+v, %v", clients, err)
	}
	if err := st.SetUserDisabled(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	if clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now); err != nil || len(clients) != 0 {
		t.Fatalf("disabled user's device still provisioned: %+v, %v", clients, err)
	}
	_ = device2
}

func TestCatalogEndpointDeviceRoutes(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, endpointID := newTestEndpointChain(t, st, "device-endpoint")
	userID, err := st.InsertUser(ctx, "carol", "carol-uuid-dev", "carol-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "电脑")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := st.CatalogEndpointDeviceRoutes(ctx, endpointID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	items := routes[chainID]
	if len(items) != 1 || items[0].DeviceID != device.ID || items[0].PublicID != device.PublicID {
		t.Fatalf("endpoint device routes = %+v", routes)
	}
	// 撤销后从端点路由移除。
	if _, err := st.RevokeUserDevice(ctx, device.ID); err != nil {
		t.Fatal(err)
	}
	routes, err = st.CatalogEndpointDeviceRoutes(ctx, endpointID, time.Now())
	if err != nil || len(routes[chainID]) != 0 {
		t.Fatalf("revoked device still routed: %+v, %v", routes, err)
	}
}

func TestDeviceSubscriptionSnapshotsAreIsolatedAndAtomic(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "dave", "dave-uuid-dev", "dave-token", nil)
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
	files := func(tag string) map[string]SubscriptionFile {
		return map[string]SubscriptionFile{
			"clash":   {Format: "clash", ContentType: "text/yaml", Content: []byte("clash-" + tag)},
			"links":   {Format: "links", ContentType: "text/plain", Content: []byte("links-" + tag)},
			"singbox": {Format: "singbox", ContentType: "application/json", Content: []byte("singbox-" + tag)},
		}
	}
	rules := []SubscriptionRuleFile{{Name: "ads", Format: "mihomo", SourceSHA256: "sha-1", ContentType: "text/yaml", Content: []byte("payload: []")}}
	if _, err := st.PublishDeviceSubscriptionSnapshot(ctx, phone.ID, "rules", "src-phone", "https://panel.example", files("phone"), rules, []string{"warn"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishDeviceSubscriptionSnapshot(ctx, laptop.ID, "rules", "src-laptop", "https://panel.example", files("laptop"), nil, nil); err != nil {
		t.Fatal(err)
	}
	phoneFile, err := st.PublishedDeviceSubscriptionFile(ctx, phone.ID, "clash")
	if err != nil || string(phoneFile.Content) != "clash-phone" || phoneFile.Revision != 1 || len(phoneFile.Warnings) != 1 {
		t.Fatalf("phone file = %+v, %v", phoneFile, err)
	}
	laptopFile, err := st.PublishedDeviceSubscriptionFile(ctx, laptop.ID, "clash")
	if err != nil || string(laptopFile.Content) != "clash-laptop" {
		t.Fatalf("laptop file = %+v, %v", laptopFile, err)
	}
	if _, err := st.PublishedDeviceSubscriptionFile(ctx, laptop.ID, "quanx"); err == nil {
		t.Fatal("missing format should be not found")
	}
	ruleFile, err := st.PublishedDeviceSubscriptionRuleFile(ctx, phone.ID, "sha-1", "mihomo", "ads")
	if err != nil || string(ruleFile.Content) != "payload: []" {
		t.Fatalf("device rule file = %+v, %v", ruleFile, err)
	}
	if _, err := st.PublishedDeviceSubscriptionRuleFile(ctx, laptop.ID, "sha-1", "mihomo", "ads"); err == nil {
		t.Fatal("device rule snapshot leaked across devices")
	}
	// 再发布 phone：修订递增，旧修订保留最近两条，读指针切到新内容。
	if _, err := st.PublishDeviceSubscriptionSnapshot(ctx, phone.ID, "rules", "src-phone-2", "https://panel.example", files("phone2"), rules, nil); err != nil {
		t.Fatal(err)
	}
	phoneFile, err = st.PublishedDeviceSubscriptionFile(ctx, phone.ID, "clash")
	if err != nil || string(phoneFile.Content) != "clash-phone2" || phoneFile.Revision != 2 {
		t.Fatalf("phone updated file = %+v, %v", phoneFile, err)
	}
	meta, ok, err := st.DeviceSubscriptionMeta(ctx, phone.ID)
	if err != nil || !ok || meta.SourceSHA != "src-phone-2" || meta.Revision != 2 {
		t.Fatalf("meta = %+v ok=%v err=%v", meta, ok, err)
	}
	// 设备快照不可被用户订阅读取，用户快照不可被设备读取。
	if _, err := st.PublishedSubscriptionFile(ctx, phone.ID, "clash"); err == nil {
		t.Fatal("device snapshot leaked into user snapshot lookup")
	}
	if err := st.DeleteDeviceSubscriptionSnapshots(ctx, phone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishedDeviceSubscriptionFile(ctx, phone.ID, "clash"); err == nil {
		t.Fatal("deleted device snapshot still readable")
	}
	if _, err := st.PublishedDeviceSubscriptionFile(ctx, laptop.ID, "clash"); err != nil {
		t.Fatal("deleting one device snapshot removed another")
	}
	// 撤销设备后发布被拒绝。
	if _, err := st.RevokeUserDevice(ctx, laptop.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishDeviceSubscriptionSnapshot(ctx, laptop.ID, "rules", "x", "", files("x"), nil, nil); err == nil {
		t.Fatal("publishing revoked device snapshot should fail")
	}
}

func TestDeviceTrafficAttributionToOriginalUserAndChain(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChain(t, st, "device-traffic")
	if err := st.SetChainTrafficMultiplier(ctx, chainID, 2000); err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "erin", "erin-uuid-dev", "erin-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	servers, err := st.ListServers(ctx)
	if err != nil || len(servers) == 0 {
		t.Fatalf("servers = %+v, %v", servers, err)
	}
	serverID := servers[0].ID
	sampled := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	counters := []TrafficCounterSnapshot{
		{User: shared.FormatDeviceIdentity(device.PublicID, chainID), Up: 1000, Down: 2000},
		{User: "device:unknown-device", Up: 999, Down: 999},
	}
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "instance-dev", counters, sampled); err != nil {
		t.Fatal(err)
	}
	traffic, err := st.UserTraffic(ctx, "erin-uuid-dev")
	if err != nil || traffic.Up != 1000 || traffic.Down != 2000 {
		t.Fatalf("user traffic = %+v, %v", traffic, err)
	}
	byUser, err := st.TrafficByUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := byUser[shared.FormatDeviceIdentity(device.PublicID, chainID)]; exists {
		t.Fatal("device identity created a synthetic user traffic row")
	}
	users, _ := st.ListUsers(ctx)
	if len(users) != 1 {
		t.Fatalf("device traffic created fake user rows: %d", len(users))
	}
	chainRows, err := st.ChainTrafficTotals(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range chainRows {
		if row.HopID == 0 {
			found = true
			if row.RawUp != 1000 || row.RawDown != 2000 || row.EffectiveUp != 2000 || row.EffectiveDown != 4000 {
				t.Fatalf("chain traffic with multiplier = %+v", row)
			}
		}
	}
	if !found {
		t.Fatalf("chain traffic row missing: %+v", chainRows)
	}
	// 撤销后的设备连接残留流量仍准确归账到原账户一次。
	if _, err := st.RevokeUserDevice(ctx, device.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyTrafficSnapshot(ctx, serverID, "instance-dev", []TrafficCounterSnapshot{
		{User: shared.FormatDeviceIdentity(device.PublicID, chainID), Up: 1500, Down: 3000},
	}, sampled.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	traffic, err = st.UserTraffic(ctx, "erin-uuid-dev")
	if err != nil || traffic.Up != 1500 || traffic.Down != 3000 {
		t.Fatalf("user traffic after revoke = %+v, %v", traffic, err)
	}
}

func TestDeleteUserRemovesDevicesAndSnapshots(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "frank", "frank-uuid-dev", "frank-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishDeviceSubscriptionSnapshot(ctx, device.ID, "rules", "src", "",
		map[string]SubscriptionFile{"clash": {Format: "clash", ContentType: "text/yaml", Content: []byte("clash")}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUser(ctx, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserDeviceByID(ctx, device.ID); err == nil {
		t.Fatal("device row survived user deletion")
	}
	if _, err := st.UserDeviceBySubToken(ctx, device.SubToken); err == nil {
		t.Fatal("device token survived user deletion")
	}
}

func TestPublishedChainServerEdges(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChain(t, st, "edges")
	edges, err := st.PublishedChainServerEdges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, edge := range edges {
		if edge.ChainID == chainID && edge.UpstreamServerID > 0 && edge.DownstreamServerID > 0 &&
			edge.UpstreamServerID != edge.DownstreamServerID {
			found = true
		}
	}
	if !found {
		t.Fatalf("published chain edge missing: %+v", edges)
	}
}

func TestNextSyncGenerationMonotonicAndScoped(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sync-gen.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	serverA, err := st.CreateServer(ctx, ServerDraft{Alias: "a", Address: "203.0.113.1", BootstrapToken: "ta", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	serverB, err := st.CreateServer(ctx, ServerDraft{Alias: "b", Address: "203.0.113.2", BootstrapToken: "tb", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	for want := int64(1); want <= 3; want++ {
		got, err := st.NextSyncGeneration(ctx, serverA, "node:10")
		if err != nil || got != want {
			t.Fatalf("generation step %d: got=%d err=%v", want, got, err)
		}
	}
	if got, _ := st.NextSyncGeneration(ctx, serverA, "endpoint:1"); got != 1 {
		t.Fatalf("independent scope generation = %d want 1", got)
	}
	if got, _ := st.NextSyncGeneration(ctx, serverB, "node:10"); got != 1 {
		t.Fatalf("independent server generation = %d want 1", got)
	}
	if _, err := st.NextSyncGeneration(ctx, 0, "node:10"); err == nil {
		t.Fatal("invalid server id should fail")
	}
	if _, err := st.NextSyncGeneration(ctx, serverA, ""); err == nil {
		t.Fatal("empty scope should fail")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.NextSyncGeneration(ctx, serverA, "node:10"); err != nil || got != 4 {
		t.Fatalf("generation not persisted across reopen: got=%d err=%v", got, err)
	}
}

func TestRotateUserDeviceTokensAtomicOnFailure(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "alice", "alice-token-rotate", "sub-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	d1, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := st.CreateUserDevice(ctx, userID, "笔记本")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.conn.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER fail_second_rotate BEFORE UPDATE OF sub_token ON user_devices
		WHEN NEW.id = %d BEGIN SELECT RAISE(ABORT, 'injected rotate failure'); END`, d2.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateUserDeviceTokens(ctx, userID); err == nil {
		t.Fatal("rotate should fail when second device update aborts")
	}
	devices, err := st.ListUserDevices(ctx, userID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 {
		t.Fatalf("devices=%d want 2", len(devices))
	}
	for _, device := range devices {
		want := d1.SubToken
		if device.ID == d2.ID {
			want = d2.SubToken
		}
		if device.SubToken != want {
			t.Fatalf("partial token rotation leaked for device %d: got=%q want=%q", device.ID, device.SubToken, want)
		}
	}
	if _, err := st.conn.ExecContext(ctx, `DROP TRIGGER fail_second_rotate`); err != nil {
		t.Fatal(err)
	}
	rotated, err := st.RotateUserDeviceTokens(ctx, userID)
	if err != nil || len(rotated) != 2 {
		t.Fatalf("rotate after fixing trigger: devices=%d err=%v", len(rotated), err)
	}
	if rotated[0].SubToken == d1.SubToken || rotated[1].SubToken == d2.SubToken {
		t.Fatal("rotate did not change tokens")
	}
}
