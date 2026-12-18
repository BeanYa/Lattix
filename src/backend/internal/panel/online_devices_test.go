package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestOnlineUsersTrackerUnionsSameFrameIdentities(t *testing.T) {
	var tracker OnlineUsersTracker
	userUUID := "00000000-0000-0000-0000-0000000000aa"
	tracker.resolve = func(identity string) string {
		if identity == "group:"+userUUID+":5" {
			return userUUID
		}
		return ""
	}
	tracker.resolveBatch = func(ids []int64) map[int64]string {
		out := map[int64]string{}
		for _, id := range ids {
			if id == 18 || id == 19 {
				out[id] = userUUID
			}
		}
		return out
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "access:18", IPs: []string{"192.0.2.1", "192.0.2.2"}},
		{User: "access:19", IPs: []string{"192.0.2.3"}},
		{User: "group:" + userUUID + ":5", IPs: []string{"192.0.2.4"}},
	}, now)
	if got := tracker.ConnectionsByUser(userUUID, now); got != 4 {
		t.Fatalf("same-frame multi-identity union = %d, want 4 (old overwrite bug would yield 1)", got)
	}
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if !stats.HasSample || stats.IPs != 4 || stats.Devices != 0 || !stats.HasUnidentified {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestOnlineUsersTrackerDeviceDedupNATAndUnidentified(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-0000000000bb"
	devices := map[string]OnlineDeviceIdentity{
		"dev1": {UserUUID: userUUID},
		"dev2": {UserUUID: userUUID},
		"dev3": {UserUUID: userUUID},
		"dev4": {UserUUID: userUUID},
		"gone": {UserUUID: userUUID, Revoked: true},
	}
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if v, ok := devices[id]; ok {
				out[id] = v
			}
		}
		return out
	}
	now := testOnlineNow()
	// 四设备五 IP：dev1 双栈；dev2 与 dev3 共享同一 NAT IP；dev4 另一 IP；另含旧订阅未识别 IP。
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:dev1", IPs: []string{"192.0.2.1", "2001:db8::1"}, LastSeen: map[string]int64{"192.0.2.1": 100}},
		{User: "device:dev2", IPs: []string{"192.0.2.2"}},
		{User: "device:dev3", IPs: []string{"192.0.2.2"}},
		{User: "device:dev4:7", IPs: []string{"192.0.2.4"}},
		{User: "device:gone", IPs: []string{"192.0.2.99"}},
		{User: "device:unknown", IPs: []string{"192.0.2.98"}},
		{User: userUUID, IPs: []string{"192.0.2.9"}},
	}, now)
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if !stats.HasSample || stats.IPs != 5 || stats.Devices != 4 {
		t.Fatalf("four-device/five-IP/nat stats = %+v", stats)
	}
	if !stats.HasUnidentified || stats.UnidentifiedIPs != 1 {
		t.Fatalf("unidentified stats = %+v", stats)
	}
	// 同设备跨节点：按设备去重、IP 并集。
	tracker.ApplySnapshot(2, []shared.OnlineUserStat{
		{User: "device:dev1", IPs: []string{"192.0.2.77"}},
		{User: "device:dev2", IPs: []string{"198.51.100.1"}},
	}, now)
	stats = tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if stats.Devices != 4 || stats.IPs != 7 {
		t.Fatalf("cross-node dedup stats = %+v (want devices 4, ips 7)", stats)
	}
	// 空快照 = 清除在线记录但保留新鲜样本（真实 0 与无可信样本区分）。
	tracker.ApplySnapshot(1, nil, now)
	tracker.ApplySnapshot(2, nil, now)
	stats = tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if !stats.HasSample || stats.IPs != 0 || stats.Devices != 0 || stats.HasUnidentified {
		t.Fatalf("zero after empty snapshots = %+v", stats)
	}
	hasFresh, snapshots := tracker.Freshness(now)
	if !hasFresh || len(snapshots) != 2 {
		t.Fatalf("freshness = %v %+v", hasFresh, snapshots)
	}
}

func TestOnlineUsersTrackerNATOneIPDetailObservations(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-0000000000cc"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "a" || id == "b" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(5, []shared.OnlineUserStat{
		{User: "device:a", IPs: []string{"192.0.2.10"}, LastSeen: map[string]int64{"192.0.2.10": now.Add(-time.Minute).Unix()}},
		{User: "device:b", IPs: []string{"192.0.2.10"}},
	}, now.Add(-30*time.Second))
	obs := tracker.SnapshotForUser(userUUID, now)
	if len(obs.Devices["a"].IPs) != 1 || len(obs.Devices["b"].IPs) != 1 {
		t.Fatalf("device observations = %+v", obs)
	}
	if obs.Devices["a"].IPs[0].IP != obs.Devices["b"].IPs[0].IP {
		t.Fatal("NAT shared IP not preserved for shared index")
	}
	if obs.Devices["a"].LastSeen == 0 || obs.Devices["b"].LastSeen != 0 {
		t.Fatalf("last seen propagation = a:%d b:%d", obs.Devices["a"].LastSeen, obs.Devices["b"].LastSeen)
	}
	// 过期快照不计入在线，但新鲜度元数据标记过期。
	hasFresh, snapshots := tracker.Freshness(now.Add(2 * FreshnessWindow))
	if hasFresh || len(snapshots) != 1 || snapshots[0].Fresh {
		t.Fatalf("stale freshness = %v %+v", hasFresh, snapshots)
	}
	if got := tracker.ConnectionsByUser(userUUID, now.Add(2*FreshnessWindow)); got != 0 {
		t.Fatalf("stale connections = %d", got)
	}
}

func TestServerRelayFilterForServerUsesTrustedTopology(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prevResolver := relayHostResolver
	relayHostResolver = func(host string) []string { return nil }
	defer func() { relayHostResolver = prevResolver }()
	entryID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "203.0.113.10", BootstrapToken: "relay-tok-e", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	exitID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: "203.0.113.20", BootstrapToken: "relay-tok-x", MachineType: store.MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "other", Address: "203.0.113.30", BootstrapToken: "relay-tok-o", MachineType: store.MachineTypeDirect, CountryCode: "SG"})
	if err != nil {
		t.Fatal(err)
	}
	_ = otherID
	config, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "exit-node", exitID, shared.ProtocolVLESS, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "relay-chain")
	if err != nil {
		t.Fatal(err)
	}
	entryHop, _ := st.InsertChainHop(ctx, chainID, 0, entryID, store.HopRoleEntry, 0, 10001, "")
	exitHop, _ := st.InsertChainHop(ctx, chainID, 1, exitID, store.HopRoleExit, nodeID, 0, "")
	_ = st.SetChainServiceNode(ctx, chainID, nodeID)
	realized, _ := json.Marshal(shared.RealizedConfig{Port: 20002, Network: shared.NetworkTCP})
	revision, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "relay-chain", ServiceNodeID: nodeID, ServiceServerID: exitID,
		ServiceConfig: config, ServiceRealized: realized, TrafficMultiplierMilli: 1000,
		ServiceUUID: "svc", Hops: []store.ChainRevisionHop{
			{HopID: entryHop, ServerID: entryID, Role: store.HopRoleEntry, Transport: "direct", ForwardPort: 10001},
			{HopID: exitHop, ServerID: exitID, Role: store.HopRoleExit, ForwardPort: 20002},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, revision.ID, false); err != nil {
		t.Fatal(err)
	}
	filter := serverRelayFilterForServer(st)
	// exit 服务器只过滤其上游 entry 服务器的地址（含回环）。
	for _, ip := range []string{"203.0.113.10", "127.0.0.1", "::1"} {
		if !filter(exitID, ip) {
			t.Errorf("filter(exit, %s) = false, want true", ip)
		}
	}
	// 与链路无关的同网/其他服务器地址不得被误过滤（避免误伤同网用户）。
	for _, ip := range []string{"203.0.113.30", "203.0.113.20", "198.51.100.7"} {
		if filter(exitID, ip) {
			t.Errorf("filter(exit, %s) = true, want false", ip)
		}
	}
	if filter(entryID, "203.0.113.20") {
		t.Error("entry server should not filter its downstream address")
	}
	// 无法识别的真实出口（无拓扑/地址记录）不按网段猜测。
	if filter(exitID, "203.0.113.99") {
		t.Error("unknown address must not be guessed as relay")
	}
}

func TestHandleUserOnlineDetailMasksIPsAndSharesNATIndex(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "节点 A", Address: "203.0.113.10", BootstrapToken: "online-tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "alice", "alice-uuid-online", "alice-token-online", nil)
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
	now := time.Now().UTC()
	tracker := &OnlineUsersTracker{}
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			switch id {
			case phone.PublicID:
				out[id] = OnlineDeviceIdentity{UserUUID: "alice-uuid-online"}
			case laptop.PublicID:
				out[id] = OnlineDeviceIdentity{UserUUID: "alice-uuid-online"}
			}
		}
		return out
	}
	tracker.ApplySnapshot(serverID, []shared.OnlineUserStat{
		{User: "device:" + phone.PublicID, IPs: []string{"192.0.2.10", "2001:db8::1"}, LastSeen: map[string]int64{"192.0.2.10": now.Add(-time.Minute).Unix()}},
		{User: "device:" + laptop.PublicID, IPs: []string{"192.0.2.10"}},
		{User: "alice-uuid-online", IPs: []string{"198.51.100.20"}},
	}, now)
	server := &Server{st: st, onlineUsers: tracker}
	rec := httptest.NewRecorder()
	server.handleUserOnlineDetail(rec, httptest.NewRequest(http.MethodGet, "/api/user/online-detail?user_id="+itoa64(userID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, raw := range []string{"192.0.2.10", "2001:db8::1", "198.51.100.20", phone.Secret, laptop.Secret} {
		if strings.Contains(body, raw) {
			t.Fatalf("online detail leaked raw source/secret %q: %s", raw, body)
		}
	}
	var resp struct {
		Code string              `json:"code"`
		Data userOnlineDetailDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Code != shared.CodeOK {
		t.Fatalf("code = %q", resp.Code)
	}
	detail := resp.Data
	if !detail.OnlineHasSample || detail.OnlineIPCount == nil || *detail.OnlineIPCount != 3 {
		t.Fatalf("online ip count = %+v", detail)
	}
	if detail.OnlineDeviceCount == nil || *detail.OnlineDeviceCount != 2 {
		t.Fatalf("online device count = %+v", detail)
	}
	if !detail.OnlineUnidentified || detail.OnlineUnidentifiedIPs != 1 || len(detail.UnidentifiedIPs) != 1 {
		t.Fatalf("unidentified = %+v", detail)
	}
	if len(detail.Devices) != 2 || len(detail.Devices[0].IPs) != 2 || len(detail.Devices[1].IPs) != 1 {
		t.Fatalf("devices = %+v", detail.Devices)
	}
	// 同一 NAT IP 在两台设备与未识别列表中沿用同一序号与脱敏文本。
	sharedIndex := -1
	for _, device := range detail.Devices {
		for _, ip := range device.IPs {
			if ip.Address == "192.0.2.*" {
				if sharedIndex == -1 {
					sharedIndex = ip.Index
				} else if ip.Index != sharedIndex {
					t.Fatalf("NAT IP index differs across devices: %d vs %d", sharedIndex, ip.Index)
				}
			}
		}
	}
	if sharedIndex <= 0 {
		t.Fatalf("masked IPv4 address not found: %+v", detail.Devices)
	}
	if detail.Devices[0].LastActiveKind == "" || detail.Devices[0].LastActiveAt == nil {
		t.Fatalf("last active missing: %+v", detail.Devices[0])
	}
	// 无明文 IP 字段。
	if strings.Contains(body, `"ip"`) && !strings.Contains(body, `"ips"`) {
		t.Fatal("unexpected raw ip field")
	}
}

func TestOnlineUsersTrackerDropDeviceRemovesOnlyThatDevice(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-0000000000dd"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "phone" || id == "laptop" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:phone", IPs: []string{"192.0.2.1"}},
		{User: "device:laptop", IPs: []string{"192.0.2.2"}},
	}, now)
	if !tracker.DropDevice(userUUID, "phone") {
		t.Fatal("DropDevice should report removal")
	}
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if stats.Devices != 1 || stats.IPs != 1 {
		t.Fatalf("stats after drop = %+v", stats)
	}
	if tracker.DropDevice(userUUID, "phone") {
		t.Fatal("second DropDevice should be no-op")
	}
	if obs := tracker.SnapshotForUser(userUUID, now); len(obs.Devices) != 1 || obs.Devices["laptop"].IPs[0].IP != "192.0.2.2" {
		t.Fatalf("observations after drop = %+v", obs)
	}
}

func TestHandleListUsersReturnsDualCountsWithoutSourceDetail(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "alice", "alice-uuid-list", "alice-token-list", nil)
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
	now := time.Now().UTC()
	tracker := &OnlineUsersTracker{}
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == phone.PublicID || id == laptop.PublicID {
				out[id] = OnlineDeviceIdentity{UserUUID: "alice-uuid-list"}
			}
		}
		return out
	}
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:" + phone.PublicID, IPs: []string{"192.0.2.1", "192.0.2.2"}},
		{User: "device:" + laptop.PublicID, IPs: []string{"192.0.2.1"}},
		{User: "alice-uuid-list", IPs: []string{"198.51.100.9"}},
	}, now)
	server := &Server{st: st, onlineUsers: tracker}
	rec := httptest.NewRecorder()
	server.handleListUsers(rec, httptest.NewRequest(http.MethodGet, "/api/user/list", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, raw := range []string{"192.0.2.1", "198.51.100.9", "device:", phone.PublicID, phone.Secret} {
		if strings.Contains(body, raw) {
			t.Fatalf("list response leaked source/device detail %q: %s", raw, body)
		}
	}
	var resp struct {
		Data []struct {
			OnlineConnections     int        `json:"online_connections"`
			OnlineIPCount         *int       `json:"online_ip_count"`
			OnlineDeviceCount     *int       `json:"online_device_count"`
			OnlineUnidentified    bool       `json:"online_unidentified"`
			OnlineUnidentifiedIPs int        `json:"online_unidentified_ip_count"`
			OnlineHasSample       bool       `json:"online_has_sample"`
			OnlineUpdatedAt       *time.Time `json:"online_updated_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("data = %+v", resp.Data)
	}
	row := resp.Data[0]
	if row.OnlineConnections != 3 || row.OnlineIPCount == nil || *row.OnlineIPCount != 3 ||
		row.OnlineDeviceCount == nil || *row.OnlineDeviceCount != 2 ||
		!row.OnlineUnidentified || row.OnlineUnidentifiedIPs != 1 || !row.OnlineHasSample ||
		row.OnlineUpdatedAt == nil {
		t.Fatalf("online list fields = %+v", row)
	}
}
