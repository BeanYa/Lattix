package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	relayHostResolver = func(context.Context, string) []string { return nil }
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

func TestConnectionSummaryUnionsPerUserIPWithinServer(t *testing.T) {
	user1 := "00000000-0000-0000-0000-000000000101"
	user2 := "00000000-0000-0000-0000-000000000102"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "d1" || id == "d2" {
				out[id] = OnlineDeviceIdentity{UserUUID: user1}
			}
		}
		return out
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:d1", IPs: []string{"192.0.2.1"}},
		{User: "device:d2", IPs: []string{"192.0.2.1"}},
		{User: user1, IPs: []string{"192.0.2.1"}}, // 旧订阅与两设备共享同一 NAT IP
		{User: user2, IPs: []string{"192.0.2.1"}}, // 另一用户复用同一 IP
	}, now)
	summary := tracker.ConnectionSummary(now)
	if summary.ByServer[1] != 2 || summary.Total != 2 {
		t.Fatalf("IP summary = %+v, want ByServer=2 Total=2 (user+IP union, multi-user same IP)", summary)
	}
	if summary.DevicesByServer[1] != 2 || summary.DevicesTotal != 2 {
		t.Fatalf("device summary = %+v, want ByServer=2 Total=2", summary)
	}
	if _, ok := summary.ByServer[9]; ok {
		t.Fatal("empty server must be omitted")
	}
	stats := tracker.StatsByUsers([]string{user1, user2}, now)
	if stats[user1].IPs != 1 || stats[user1].Devices != 2 || !stats[user1].HasUnidentified || stats[user1].UnidentifiedIPs != 1 {
		t.Fatalf("user1 stats = %+v", stats[user1])
	}
	if stats[user2].IPs != 1 || stats[user2].Devices != 0 || !stats[user2].HasUnidentified {
		t.Fatalf("user2 stats = %+v", stats[user2])
	}
}

func TestConnectionSummarySameFrameMultiIdentityUnion(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000103"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "d1" || id == "d2" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	tracker.resolveBatch = func(ids []int64) map[int64]string {
		out := map[int64]string{}
		for _, id := range ids {
			if id == 7 {
				out[id] = userUUID
			}
		}
		return out
	}
	tracker.resolve = func(identity string) string {
		if strings.HasPrefix(identity, "group:"+userUUID+":") {
			return userUUID
		}
		return ""
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:d1", IPs: []string{"198.51.100.1"}},
		{User: "device:d2", IPs: []string{"198.51.100.1"}},
		{User: "access:7", IPs: []string{"198.51.100.1"}},
		{User: "group:" + userUUID + ":5", IPs: []string{"198.51.100.2"}},
		{User: userUUID, IPs: []string{"198.51.100.3"}},
	}, now)
	summary := tracker.ConnectionSummary(now)
	if summary.ByServer[1] != 3 || summary.Total != 3 {
		t.Fatalf("multi-identity IP summary = %+v, want 3/3 union", summary)
	}
	if summary.DevicesByServer[1] != 2 || summary.DevicesTotal != 2 {
		t.Fatalf("multi-identity device summary = %+v, want 2/2", summary)
	}
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if stats.IPs != 3 || stats.Devices != 2 || stats.UnidentifiedIPs != 3 || !stats.HasUnidentified {
		t.Fatalf("multi-identity stats = %+v", stats)
	}
}

func TestConnectionSummaryCrossNodeDedup(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000104"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "d1" || id == "d2" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{{User: "device:d1", IPs: []string{"203.0.113.1"}}}, now)
	tracker.ApplySnapshot(2, []shared.OnlineUserStat{
		{User: "device:d1", IPs: []string{"203.0.113.1", "203.0.113.2"}},
		{User: "device:d2", IPs: []string{"203.0.113.2"}},
	}, now)
	summary := tracker.ConnectionSummary(now)
	if summary.ByServer[1] != 1 || summary.DevicesByServer[1] != 1 {
		t.Fatalf("server1 summary = %+v", summary)
	}
	if summary.ByServer[2] != 2 || summary.DevicesByServer[2] != 2 {
		t.Fatalf("server2 summary = %+v", summary)
	}
	if summary.Total != 2 || summary.DevicesTotal != 2 {
		t.Fatalf("global summary = %+v, want IP(same .1 dedup + .2)=2 devices=2", summary)
	}
}

func TestConnectionSummaryFourDevicesFiveIPsWithoutLegacy(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000105"
	devices := map[string]OnlineDeviceIdentity{}
	for _, id := range []string{"d1", "d2", "d3", "d4"} {
		devices[id] = OnlineDeviceIdentity{UserUUID: userUUID}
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
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:d1", IPs: []string{"192.0.2.11", "2001:db8::11"}},
		{User: "device:d2", IPs: []string{"192.0.2.12"}},
		{User: "device:d3", IPs: []string{"192.0.2.13"}},
		{User: "device:d4", IPs: []string{"192.0.2.14"}},
	}, now)
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if stats.IPs != 5 || stats.Devices != 4 || stats.HasUnidentified || !stats.HasSample {
		t.Fatalf("4 devices 5 IPs stats = %+v", stats)
	}
	summary := tracker.ConnectionSummary(now)
	if summary.Total != 5 || summary.DevicesTotal != 4 || summary.ByServer[1] != 5 || summary.DevicesByServer[1] != 4 {
		t.Fatalf("4 devices 5 IPs summary = %+v", summary)
	}
}

func TestOnlineUsersTrackerRelayOnlyDeviceEvidence(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000106"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "relay-device" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	tracker.isRelayServer = func(serverID int64, ip string) bool { return serverID == 1 && ip == "203.0.113.50" }
	now := testOnlineNow()
	lastSeen := now.Add(-45 * time.Second).Unix()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:relay-device", IPs: []string{"203.0.113.50"}, LastSeen: map[string]int64{"203.0.113.50": lastSeen}},
	}, now)
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if !stats.HasSample || stats.IPs != 0 || stats.Devices != 1 || stats.HasUnidentified {
		t.Fatalf("relay-only stats = %+v, want IPs=0 Devices=1 HasSample=true", stats)
	}
	summary := tracker.ConnectionSummary(now)
	if summary.Total != 0 || summary.DevicesTotal != 1 || summary.DevicesByServer[1] != 1 {
		t.Fatalf("relay-only summary = %+v", summary)
	}
	if _, ok := summary.ByServer[1]; ok {
		t.Fatalf("relay-only server must not report visible IP count: %+v", summary)
	}
	obs := tracker.SnapshotForUser(userUUID, now)
	deviceObs, ok := obs.Devices["relay-device"]
	if !ok || !deviceObs.RelayOnly || len(deviceObs.IPs) != 0 || len(deviceObs.Servers) != 1 || deviceObs.Servers[0] != 1 {
		t.Fatalf("relay-only observations = %+v", obs)
	}
	if deviceObs.LastSeen != lastSeen || deviceObs.LastReportedAt.IsZero() {
		t.Fatalf("relay-only evidence timestamps = %+v", deviceObs)
	}
	// 仅中继证据同样受新鲜度与空快照约束。
	if stale := tracker.StatsByUsers([]string{userUUID}, now.Add(2*FreshnessWindow))[userUUID]; stale.HasSample || stale.Devices != 0 {
		t.Fatalf("stale relay-only stats = %+v", stale)
	}
	tracker.ApplySnapshot(1, nil, now)
	if cleared := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]; !cleared.HasSample || cleared.Devices != 0 || cleared.IPs != 0 {
		t.Fatalf("empty snapshot relay-only stats = %+v", cleared)
	}
}

func TestOnlineUsersTrackerRelayOnlyNotFabricatedFromEmptyRevokedOrLegacy(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000107"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			switch id {
			case "live":
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			case "revoked":
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID, Revoked: true}
			}
		}
		return out
	}
	tracker.isRelayServer = func(int64, string) bool { return true }
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{
		{User: "device:live", IPs: []string{}},             // 空列表：无有效连接证据
		{User: "device:revoked", IPs: []string{"1.1.1.1"}}, // 已撤销身份
		{User: userUUID, IPs: []string{"1.1.1.1"}},         // 旧订阅仅中继：无独立设备证据
	}, now)
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if !stats.HasSample || stats.Devices != 0 || stats.IPs != 0 || stats.HasUnidentified {
		t.Fatalf("empty/revoked/legacy should not be online: %+v", stats)
	}
	summary := tracker.ConnectionSummary(now)
	if summary.Total != 0 || summary.DevicesTotal != 0 || len(summary.ByServer) != 0 || len(summary.DevicesByServer) != 0 {
		t.Fatalf("summary should be zero: %+v", summary)
	}
}

func TestOnlineUsersTrackerRelayOnlyAndVisibleCrossNode(t *testing.T) {
	userUUID := "00000000-0000-0000-0000-000000000108"
	var tracker OnlineUsersTracker
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == "d1" {
				out[id] = OnlineDeviceIdentity{UserUUID: userUUID}
			}
		}
		return out
	}
	tracker.isRelayServer = func(serverID int64, ip string) bool { return serverID == 1 && ip == "203.0.113.60" }
	now := testOnlineNow()
	tracker.ApplySnapshot(1, []shared.OnlineUserStat{{User: "device:d1", IPs: []string{"203.0.113.60"}}}, now)
	tracker.ApplySnapshot(2, []shared.OnlineUserStat{{User: "device:d1", IPs: []string{"198.51.100.10"}}}, now)
	stats := tracker.StatsByUsers([]string{userUUID}, now)[userUUID]
	if stats.IPs != 1 || stats.Devices != 1 {
		t.Fatalf("cross-node visible+relay stats = %+v", stats)
	}
	obs := tracker.SnapshotForUser(userUUID, now).Devices["d1"]
	if obs.RelayOnly || len(obs.IPs) != 1 || obs.IPs[0].IP != "198.51.100.10" {
		t.Fatalf("visible IP should win over relay-only: %+v", obs)
	}
	if len(obs.Servers) != 2 || obs.Servers[0] != 1 || obs.Servers[1] != 2 {
		t.Fatalf("seen servers should retain relay-only server: %+v", obs.Servers)
	}
}

func TestHandleUserOnlineDetailRelayOnlyDevice(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "中继节点", Address: "203.0.113.10", BootstrapToken: "relay-only-tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "alice", "alice-relay-only-uuid", "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tracker := &OnlineUsersTracker{}
	tracker.resolveDevices = func(ids []string) map[string]OnlineDeviceIdentity {
		out := map[string]OnlineDeviceIdentity{}
		for _, id := range ids {
			if id == device.PublicID {
				out[id] = OnlineDeviceIdentity{UserUUID: "alice-relay-only-uuid"}
			}
		}
		return out
	}
	tracker.isRelayServer = func(_ int64, ip string) bool { return ip == "203.0.113.10" }
	lastSeen := now.Add(-time.Minute).Unix()
	tracker.ApplySnapshot(serverID, []shared.OnlineUserStat{
		{User: "device:" + device.PublicID, IPs: []string{"203.0.113.10"}, LastSeen: map[string]int64{"203.0.113.10": lastSeen}},
	}, now)
	server := &Server{st: st, onlineUsers: tracker}
	rec := httptest.NewRecorder()
	server.handleUserOnlineDetail(rec, httptest.NewRequest(http.MethodGet, "/api/user/online-detail?user_id="+itoa64(userID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "203.0.113.10") {
		t.Fatalf("detail leaked relay IP: %s", body)
	}
	var resp struct {
		Code string              `json:"code"`
		Data userOnlineDetailDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	d := resp.Data
	if !d.OnlineHasSample || d.OnlineIPCount == nil || *d.OnlineIPCount != 0 || d.OnlineDeviceCount == nil || *d.OnlineDeviceCount != 1 {
		t.Fatalf("relay-only detail counts = %+v", d)
	}
	if len(d.Devices) != 1 || d.Devices[0].Online == nil || !*d.Devices[0].Online ||
		!d.Devices[0].AddressHidden || d.Devices[0].IPCount != 0 || len(d.Devices[0].IPs) != 0 {
		t.Fatalf("relay-only device detail = %+v", d.Devices)
	}
	if len(d.Devices[0].Servers) != 1 || d.Devices[0].Servers[0] != "中继节点" {
		t.Fatalf("relay-only seen servers = %+v", d.Devices[0].Servers)
	}
	if d.Devices[0].LastActiveKind != "active" || d.Devices[0].LastActiveAt == nil {
		t.Fatalf("relay-only last active = %+v", d.Devices[0])
	}
}

func TestServerRelayFilterFailureBackoffAndCacheReuse(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prevNow, prevBuild := relayNow, buildServerRelaySetsFn
	defer func() { relayNow, buildServerRelaySetsFn = prevNow, prevBuild }()
	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	relayNow = func() time.Time { return current }
	calls := 0
	fail := false
	buildServerRelaySetsFn = func(context.Context, *store.Store) (map[int64]map[string]struct{}, bool) {
		calls++
		if fail {
			return nil, false
		}
		return map[int64]map[string]struct{}{
			2: {"203.0.113.10": {}, "127.0.0.1": {}},
		}, true
	}
	filter := serverRelayFilterForServer(st)
	if !filter(2, "203.0.113.10") || filter(2, "198.51.100.1") {
		t.Fatal("initial topology filter mismatch")
	}
	if calls != 1 {
		t.Fatalf("initial refresh calls = %d, want 1", calls)
	}
	// 未到刷新周期：不重新构建。
	current = current.Add(30 * time.Second)
	_ = filter(2, "203.0.113.10")
	if calls != 1 {
		t.Fatalf("refresh before interval: calls=%d", calls)
	}
	// 到期刷新失败：沿用上次可用缓存，并按退避不重复重试。
	current = current.Add(45 * time.Second)
	fail = true
	if !filter(2, "203.0.113.10") {
		t.Fatal("failed refresh must keep previous usable cache")
	}
	if calls != 2 {
		t.Fatalf("failed refresh calls = %d, want 2", calls)
	}
	current = current.Add(2 * time.Second) // 仍在 5s 失败退避内
	_ = filter(2, "203.0.113.10")
	if calls != 2 {
		t.Fatalf("backoff should suppress refresh: calls=%d", calls)
	}
	// 退避结束恢复成功：更新缓存。
	current = current.Add(10 * time.Second)
	fail = false
	buildServerRelaySetsFn = func(context.Context, *store.Store) (map[int64]map[string]struct{}, bool) {
		calls++
		return map[int64]map[string]struct{}{2: {"198.51.100.20": {}, "127.0.0.1": {}}}, true
	}
	if filter(2, "203.0.113.10") {
		t.Fatal("old upstream address should be replaced after successful refresh")
	}
	if !filter(2, "198.51.100.20") {
		t.Fatal("new upstream address missing after refresh")
	}
}

func TestServerRelayFilterSlowRefreshDoesNotBlockConcurrentReads(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prevNow, prevBuild := relayNow, buildServerRelaySetsFn
	defer func() { relayNow, buildServerRelaySetsFn = prevNow, prevBuild }()
	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	relayNow = func() time.Time { return current }
	started := make(chan struct{})
	release := make(chan struct{})
	calls := int32(0)
	buildServerRelaySetsFn = func(context.Context, *store.Store) (map[int64]map[string]struct{}, bool) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			close(started)
			<-release
		}
		return map[int64]map[string]struct{}{2: {"203.0.113.10": {}, "127.0.0.1": {}}}, true
	}
	filter := serverRelayFilterForServer(st)
	done := make(chan bool, 1)
	go func() {
		done <- filter(2, "203.0.113.10")
	}()
	<-started
	// 刷新在途时其他读取方不得等待：立即返回（首次无缓存，故仅回环过滤、不误伤）。
	readDone := make(chan bool, 1)
	go func() { readDone <- filter(2, "198.51.100.1") }()
	select {
	case got := <-readDone:
		if got {
			t.Fatal("unrelated IP must not be filtered before topology cache ready")
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent filter read blocked on slow refresh")
	}
	close(release)
	if got := <-done; !got {
		t.Fatal("initiating refresh should return new topology result")
	}
	if !filter(2, "203.0.113.10") {
		t.Fatal("refreshed topology not visible")
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("concurrent refresh should be singleflight, calls=%d", calls)
	}
}

func TestPerUserRelevantServerFreshnessAndStaleRange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ownSrv, err := st.CreateServer(ctx, store.ServerDraft{Alias: "用户节点服务器", Address: "203.0.113.10", BootstrapToken: "own-tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	otherSrv, err := st.CreateServer(ctx, store.ServerDraft{Alias: "无关新鲜服务器", Address: "203.0.113.20", BootstrapToken: "other-tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	ownNode, err := st.InsertNode(ctx, "own-node", ownSrv, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	otherNode, err := st.InsertNode(ctx, "other-node", otherSrv, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	aliceID, err := st.InsertUser(ctx, "alice", "alice-relevant-uuid", "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := st.InsertUser(ctx, "bob", "bob-relevant-uuid", "bob-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, aliceID, []int64{ownNode}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, bobID, []int64{otherNode}); err != nil {
		t.Fatal(err)
	}
	tracker := &OnlineUsersTracker{}
	now := time.Now().UTC()
	// Bob 的无关服务器有新鲜样本；Alice 自己的服务器快照已过期。
	tracker.ApplySnapshot(ownSrv, []shared.OnlineUserStat{{User: "alice-relevant-uuid", IPs: []string{"192.0.2.10"}}}, now.Add(-3*FreshnessWindow))
	tracker.ApplySnapshot(otherSrv, []shared.OnlineUserStat{{User: "bob-relevant-uuid", IPs: []string{"198.51.100.20"}}}, now)
	server := &Server{st: st, onlineUsers: tracker}
	rec := httptest.NewRecorder()
	server.handleListUsers(rec, httptest.NewRequest(http.MethodGet, "/api/user/list", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Data []struct {
			ID                int64      `json:"id"`
			OnlineIPCount     *int       `json:"online_ip_count"`
			OnlineDeviceCount *int       `json:"online_device_count"`
			OnlineHasSample   bool       `json:"online_has_sample"`
			OnlineUpdatedAt   *time.Time `json:"online_updated_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	byID := map[int64]int{}
	for i, row := range listResp.Data {
		byID[row.ID] = i
	}
	aliceRow := listResp.Data[byID[aliceID]]
	if aliceRow.OnlineHasSample || aliceRow.OnlineIPCount != nil || aliceRow.OnlineDeviceCount != nil || aliceRow.OnlineUpdatedAt != nil {
		t.Fatalf("alice should have no fresh relevant sample: %+v", aliceRow)
	}
	bobRow := listResp.Data[byID[bobID]]
	if !bobRow.OnlineHasSample || bobRow.OnlineIPCount == nil || *bobRow.OnlineIPCount != 1 || bobRow.OnlineUpdatedAt == nil {
		t.Fatalf("bob fresh relevant sample missing: %+v", bobRow)
	}
	// 明细只返回相关服务器的过期范围，不列出无关新鲜/过期服务器。
	detailRec := httptest.NewRecorder()
	server.handleUserOnlineDetail(detailRec, httptest.NewRequest(http.MethodGet, "/api/user/online-detail?user_id="+itoa64(aliceID), nil))
	if detailRec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailRec.Code, detailRec.Body.String())
	}
	var detailResp struct {
		Data userOnlineDetailDTO `json:"data"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detailResp); err != nil {
		t.Fatal(err)
	}
	d := detailResp.Data
	if d.OnlineHasSample || d.OnlineIPCount != nil || d.UpdatedAt != nil {
		t.Fatalf("alice detail sample should be unavailable: %+v", d)
	}
	if len(d.Servers) != 1 || d.Servers[0].Alias != "用户节点服务器" || d.Servers[0].Fresh {
		t.Fatalf("detail stale servers must be relevant only: %+v", d.Servers)
	}
	if len(d.Coverage.Notes) == 0 || !strings.Contains(strings.Join(d.Coverage.Notes, " "), "相关受管节点") {
		t.Fatalf("detail coverage note missing relevant freshness explanation: %+v", d.Coverage.Notes)
	}
	// Alice 自己的服务器恢复新鲜样本后，真实 0/1 正常恢复且更新时间为相关服务器时间。
	freshAt := now.Add(time.Second)
	tracker.ApplySnapshot(ownSrv, []shared.OnlineUserStat{{User: "alice-relevant-uuid", IPs: []string{"192.0.2.10"}}}, freshAt)
	rec2 := httptest.NewRecorder()
	server.handleListUsers(rec2, httptest.NewRequest(http.MethodGet, "/api/user/list", nil))
	var listResp2 struct {
		Data []struct {
			ID              int64      `json:"id"`
			OnlineIPCount   *int       `json:"online_ip_count"`
			OnlineHasSample bool       `json:"online_has_sample"`
			OnlineUpdatedAt *time.Time `json:"online_updated_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &listResp2); err != nil {
		t.Fatal(err)
	}
	for _, row := range listResp2.Data {
		if row.ID == aliceID {
			if !row.OnlineHasSample || row.OnlineIPCount == nil || *row.OnlineIPCount != 1 || row.OnlineUpdatedAt == nil || !row.OnlineUpdatedAt.Equal(freshAt) {
				t.Fatalf("alice fresh sample after recovery = %+v", row)
			}
		}
	}
}
