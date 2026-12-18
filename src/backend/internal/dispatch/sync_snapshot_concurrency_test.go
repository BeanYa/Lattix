package dispatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

type nodeSyncConcurrencyFixture struct {
	st           *store.Store
	d            *Dispatcher
	serverID     int64
	nodeID       int64
	keepUserID   int64
	revokeUserID int64
	keepUUID     string
	revokeUUID   string
	keepDevice   *store.UserDevice
	revokeDevice *store.UserDevice
}

func newNodeSyncConcurrencyFixture(t *testing.T) *nodeSyncConcurrencyFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "sync-concurrency", Address: "203.0.113.50", BootstrapToken: "tok-sync-concurrency",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "conc-node", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	keepUserID, err := st.InsertUser(ctx, "keep-user", "keep-uuid-concurrency", "keep-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	revokeUserID, err := st.InsertUser(ctx, "revoke-user", "revoke-uuid-concurrency", "revoke-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, keepUserID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, revokeUserID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	keepDevice, err := st.CreateUserDevice(ctx, keepUserID, "keep-device")
	if err != nil {
		t.Fatal(err)
	}
	revokeDevice, err := st.CreateUserDevice(ctx, revokeUserID, "revoke-device")
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{}}
	d := New(st, req, Options{}, Events{})
	return &nodeSyncConcurrencyFixture{
		st: st, d: d, serverID: serverID, nodeID: nodeID,
		keepUserID: keepUserID, revokeUserID: revokeUserID,
		keepUUID: "keep-uuid-concurrency", revokeUUID: "revoke-uuid-concurrency",
		keepDevice: keepDevice, revokeDevice: revokeDevice,
	}
}

func latestNodeSyncPayload(t *testing.T, st *store.Store, nodeID int64) (shared.AddUserPayload, int64) {
	t.Helper()
	commands, err := st.CommandsByType(context.Background(), shared.TypeAddUser)
	if err != nil {
		t.Fatal(err)
	}
	var best shared.AddUserPayload
	var bestGen int64
	var bestID int64
	found := false
	tag := shared.NodeTag(nodeID)
	for _, cmd := range commands {
		var payload shared.AddUserPayload
		if err := json.Unmarshal(cmd.Data, &payload); err != nil || !payload.SyncClients {
			continue
		}
		if _, ok := payload.Nodes[tag]; !ok {
			continue
		}
		if !found || payload.SyncGeneration > bestGen || (payload.SyncGeneration == bestGen && cmd.ID > bestID) {
			best = payload
			bestGen = payload.SyncGeneration
			bestID = cmd.ID
			found = true
		}
	}
	if !found {
		t.Fatalf("no sync_clients command for node %d", nodeID)
	}
	return best, bestGen
}

func payloadHasEmail(payload shared.AddUserPayload, tag, email string) bool {
	for _, cred := range payload.Clients[tag] {
		if cred.Email == email {
			return true
		}
	}
	return false
}

func payloadHasUser(payload shared.AddUserPayload, tag, uuid string) bool {
	for _, user := range payload.Users[tag] {
		if user == uuid {
			return true
		}
	}
	return false
}

// 复现 A（重连权威同步）读取旧设备集合后暂停，B 撤销设备并生成空/新集合，A 恢复后
// 拿到更高代际。最终最高有效代际的快照必须不含被撤销身份且仍含正常身份。
func TestSyncNodeCredentialsConcurrentRevokeHighestGenerationExcludesRevoked(t *testing.T) {
	ctx := context.Background()
	f := newNodeSyncConcurrencyFixture(t)
	aPaused := make(chan struct{})
	releaseA := make(chan struct{})
	var hookCalls int
	f.d.testNodeSnapshotAfterRead = func(nodeID int64) {
		if nodeID != f.nodeID {
			return
		}
		hookCalls++
		if hookCalls == 1 {
			close(aPaused)
			<-releaseA
		}
	}
	aDone := make(chan error, 1)
	go func() {
		// A：模拟 Agent 重连触发的权威同步（持 connectLock，不覆盖面板撤销）。
		f.d.OnAgentConnect(ctx, f.serverID)
		aDone <- nil
	}()
	<-aPaused
	if _, err := f.st.RevokeUserDevice(ctx, f.revokeDevice.ID); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	// B：撤销后的权威同步。事务快照修复后 B 无需等待 A 即可完成；旧实现 B 也先完成，
	// A 恢复后会拿更高代际覆盖 B。
	bDone := make(chan error, 1)
	go func() { bDone <- f.d.SyncNodeCredentials(ctx, []int64{f.nodeID}) }()
	if err := <-bDone; err != nil {
		t.Fatalf("B sync: %v", err)
	}
	close(releaseA)
	if err := <-aDone; err != nil {
		t.Fatalf("A reconnect sync: %v", err)
	}
	revokedEmail := store.NodeDeviceStatIdentity(*f.revokeDevice, shared.ProtocolVLESS)
	keepEmail := store.NodeDeviceStatIdentity(*f.keepDevice, shared.ProtocolVLESS)
	payload, gen := latestNodeSyncPayload(t, f.st, f.nodeID)
	tag := shared.NodeTag(f.nodeID)
	if gen <= 0 {
		t.Fatalf("invalid generation %d", gen)
	}
	if payloadHasEmail(payload, tag, revokedEmail) {
		t.Fatalf("highest generation %d snapshot still contains revoked device identity", gen)
	}
	if !payloadHasEmail(payload, tag, keepEmail) || !payloadHasUser(payload, tag, f.keepUUID) {
		t.Fatalf("highest generation %d snapshot lost normal identity/device", gen)
	}
}

func TestSyncNodeCredentialsConcurrentUnassignKeepsHighestGenerationFresh(t *testing.T) {
	ctx := context.Background()
	f := newNodeSyncConcurrencyFixture(t)
	aPaused := make(chan struct{})
	releaseA := make(chan struct{})
	var hookCalls int
	f.d.testNodeSnapshotAfterRead = func(nodeID int64) {
		if nodeID != f.nodeID {
			return
		}
		hookCalls++
		if hookCalls == 1 {
			close(aPaused)
			<-releaseA
		}
	}
	aDone := make(chan error, 1)
	go func() { aDone <- f.d.SyncNodeCredentials(ctx, []int64{f.nodeID}) }()
	<-aPaused
	if _, _, err := f.st.SetUserNodes(ctx, f.revokeUserID, nil); err != nil {
		t.Fatalf("unassign revoke user: %v", err)
	}
	bDone := make(chan error, 1)
	go func() { bDone <- f.d.SyncNodeCredentials(ctx, []int64{f.nodeID}) }()
	if err := <-bDone; err != nil {
		t.Fatalf("B sync: %v", err)
	}
	close(releaseA)
	if err := <-aDone; err != nil {
		t.Fatalf("A sync: %v", err)
	}
	revokedEmail := store.NodeDeviceStatIdentity(*f.revokeDevice, shared.ProtocolVLESS)
	keepEmail := store.NodeDeviceStatIdentity(*f.keepDevice, shared.ProtocolVLESS)
	payload, gen := latestNodeSyncPayload(t, f.st, f.nodeID)
	tag := shared.NodeTag(f.nodeID)
	if payloadHasEmail(payload, tag, revokedEmail) || payloadHasUser(payload, tag, f.revokeUUID) {
		t.Fatalf("highest generation %d snapshot still contains unassigned user/device", gen)
	}
	if !payloadHasEmail(payload, tag, keepEmail) || !payloadHasUser(payload, tag, f.keepUUID) {
		t.Fatalf("highest generation %d snapshot lost assigned user/device", gen)
	}
}

func latestEndpointApplyPayload(t *testing.T, st *store.Store, endpointID int64) shared.ApplySharedEndpointPayload {
	t.Helper()
	commands, err := st.CommandsByType(context.Background(), shared.TypeApplySharedEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	var best shared.ApplySharedEndpointPayload
	var bestGen int64
	var bestID int64
	found := false
	for _, cmd := range commands {
		var payload shared.ApplySharedEndpointPayload
		if err := json.Unmarshal(cmd.Data, &payload); err != nil || payload.EndpointID != endpointID {
			continue
		}
		if !found || payload.SyncGeneration > bestGen || (payload.SyncGeneration == bestGen && cmd.ID > bestID) {
			best, bestGen, bestID, found = payload, payload.SyncGeneration, cmd.ID, true
		}
	}
	if !found {
		t.Fatalf("no apply command for endpoint %d", endpointID)
	}
	return best
}

func endpointPayloadHasEmail(payload shared.ApplySharedEndpointPayload, email string) bool {
	for _, client := range payload.Clients {
		if client.Email == email {
			return true
		}
	}
	return false
}

// 复现 rollback.go 独立准备端点快照/取代际与正常 reconcile 并发：最终最高代际的
// 共享端点快照必须不含已撤销设备、保留正常设备，且不因锁顺序死锁。
func TestRollbackEndpointCleanupConcurrentReconcileRevokeOrdering(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	if err := f.st.SetServerCapabilities(ctx, f.serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-cleanup-race",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	// 另一条已发布链共享该端点，使 rollback cleanup 走 apply_shared_endpoint 路由
	// （而不是独占端点 remove），并与正常 reconcile 交错。
	otherChainID, err := f.st.InsertChain(ctx, "cleanup-race-other")
	if err != nil {
		t.Fatal(err)
	}
	otherSnap := f.oldRev.Snapshot
	otherSnap.Name = "cleanup-race-other"
	otherSnap.EndpointID = newEndpoint.ID
	otherSnap.TrafficMultiplierMilli = 1000
	otherRev, err := f.st.CreateChainRevision(ctx, otherChainID, otherSnap)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.PublishChainRevision(ctx, otherRev.ID, false); err != nil {
		t.Fatal(err)
	}
	userID, err := f.st.InsertUser(ctx, "endpoint-race-user", "endpoint-race-uuid", "endpoint-race-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	keepDevice, err := f.st.CreateUserDevice(ctx, userID, "keep")
	if err != nil {
		t.Fatal(err)
	}
	revokeDevice, err := f.st.CreateUserDevice(ctx, userID, "revoke")
	if err != nil {
		t.Fatal(err)
	}
	failedRev, err := f.st.CreateChainRevision(ctx, f.chainID, store.ChainRevisionSnapshot{
		Name: "cleanup-race-failed", EndpointID: newEndpoint.ID, TrafficMultiplierMilli: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskKey := fmt.Sprintf("rollback/cleanup_endpoint/%d/race", newEndpoint.ID)
	taskID, err := f.st.AddRevisionTask(ctx, store.ChainRevisionTask{
		RevisionID: failedRev.ID, TaskKey: taskKey, Phase: "rollback", Action: "cleanup_endpoint",
		Kind: "shared_endpoint", HopID: newEndpoint.ID, ServerID: f.serverID,
	})
	if err != nil {
		t.Fatal(err)
	}
	task := store.ChainRevisionTask{
		ID: taskID, RevisionID: failedRev.ID, TaskKey: taskKey, Phase: "rollback",
		Action: "cleanup_endpoint", Kind: "shared_endpoint", HopID: newEndpoint.ID,
		ServerID: f.serverID, Status: store.RevisionTaskPending,
	}
	aPaused := make(chan struct{})
	releaseA := make(chan struct{})
	heldEndpointLock := make(chan bool, 1)
	var hookCalls int
	f.d.testEndpointSnapshotAfterRead = func(path string, endpointID int64) {
		if endpointID != newEndpoint.ID || path != "rollback" {
			return
		}
		hookCalls++
		if hookCalls == 1 {
			// 确定性探测 A 是否持有 endpointApplyMu（旧 rollback 路径不持有，正常路径持有）。
			acquired := f.d.endpointApplyMu.TryLock()
			if acquired {
				f.d.endpointApplyMu.Unlock()
			}
			heldEndpointLock <- !acquired
			close(aPaused)
			<-releaseA
		}
	}
	aDone := make(chan error, 1)
	go func() {
		f.d.rollbackMu.Lock()
		err := f.d.enqueueEndpointCleanupTask(ctx, failedRev.ID, task, newRollbackEffects())
		f.d.rollbackMu.Unlock()
		aDone <- err
	}()
	<-aPaused
	held := <-heldEndpointLock
	if _, err := f.st.RevokeUserDevice(ctx, revokeDevice.ID); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	bDone := make(chan error, 1)
	go func() { bDone <- f.d.ReconcileSharedEndpoint(ctx, newEndpoint.ID) }()
	if !held {
		// 旧实现：A 不持端点锁，B 可先完成（拿 N），随后 A 恢复拿 N+1 旧快照。
		if err := <-bDone; err != nil {
			t.Fatalf("B reconcile: %v", err)
		}
		close(releaseA)
		if err := <-aDone; err != nil {
			t.Fatalf("A cleanup: %v", err)
		}
	} else {
		// 新实现：A 持端点锁，先释放 A 后 B 才能串行完成（拿更高 N+1 新快照）。
		close(releaseA)
		if err := <-aDone; err != nil {
			t.Fatalf("A cleanup: %v", err)
		}
		if err := <-bDone; err != nil {
			t.Fatalf("B reconcile: %v", err)
		}
	}
	payload := latestEndpointApplyPayload(t, f.st, newEndpoint.ID)
	revokedEmail := shared.FormatDeviceIdentityForProtocol(shared.ProtocolVLESS, revokeDevice.PublicID, otherChainID)
	keepEmail := shared.FormatDeviceIdentityForProtocol(shared.ProtocolVLESS, keepDevice.PublicID, otherChainID)
	if endpointPayloadHasEmail(payload, revokedEmail) {
		t.Fatalf("highest generation %d endpoint snapshot still contains revoked device", payload.SyncGeneration)
	}
	if !endpointPayloadHasEmail(payload, keepEmail) {
		t.Fatalf("highest generation %d endpoint snapshot lost normal device", payload.SyncGeneration)
	}
}

// Agent 重连时支持设备凭据：面板 FLUSH 前必须作废旧的非权威增量用户/设备命令，
// 让唯一有效状态来自重连后的权威 SyncClients，避免重试在快照后重新加回撤销身份。
func TestOnAgentConnectCapableSupersedesQueuedIncrementalCredentialCommands(t *testing.T) {
	ctx := context.Background()
	f := newNodeSyncConcurrencyFixture(t)
	if _, err := f.st.RevokeUserDevice(ctx, f.revokeDevice.ID); err != nil {
		t.Fatal(err)
	}
	// 模拟旧版本面板已排队的非权威增量设备命令（无 SyncClients/代际）。
	legacyPayload := shared.AddUserPayload{
		Nodes: map[string]shared.UserNodeParams{shared.NodeTag(f.nodeID): {Protocol: shared.ProtocolVLESS}},
		Clients: map[string][]shared.ClientCredential{
			shared.NodeTag(f.nodeID): {{ID: store.NodeDeviceCredential(*f.revokeDevice, f.nodeID), Email: store.NodeDeviceStatIdentity(*f.revokeDevice, shared.ProtocolVLESS)}},
		},
	}
	legacyID, err := f.d.Enqueue(ctx, f.serverID, shared.TypeAddUser, legacyPayload)
	if err != nil {
		t.Fatal(err)
	}
	// 另插入一个非权威 remove_user 旧命令，同样必须被权威重连取代。
	removeID, err := f.d.Enqueue(ctx, f.serverID, shared.TypeRemoveUser, shared.RemoveUserPayload{
		Nodes:   legacyPayload.Nodes,
		Clients: legacyPayload.Clients,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.d.OnAgentConnect(ctx, f.serverID)
	for _, id := range []int64{legacyID, removeID} {
		cmd, err := f.st.CommandByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Status != store.CommandStatusFailed || !strings.Contains(cmd.Error, "superseded by Agent reconnect authoritative sync") {
			t.Fatalf("queued legacy credential command %d not explicitly superseded: %+v", id, cmd)
		}
	}
	payload, gen := latestNodeSyncPayload(t, f.st, f.nodeID)
	tag := shared.NodeTag(f.nodeID)
	if payloadHasEmail(payload, tag, store.NodeDeviceStatIdentity(*f.revokeDevice, shared.ProtocolVLESS)) {
		t.Fatalf("reconnect authoritative generation %d contains revoked device identity", gen)
	}
	if !payloadHasEmail(payload, tag, store.NodeDeviceStatIdentity(*f.keepDevice, shared.ProtocolVLESS)) || !payloadHasUser(payload, tag, f.keepUUID) {
		t.Fatalf("reconnect authoritative generation %d lost normal identity", gen)
	}
}

// 节点快照读取失败必须回滚并返回错误，不得把空集合当作权威快照下发（否则会误删）。
func TestSyncNodeCredentialsSnapshotReadFailureDoesNotSendEmptySnapshot(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sync-read-failure.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "sync-read-fail", Address: "203.0.113.70", BootstrapToken: "tok-sync-read-fail", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "read-fail-node", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "keep-user", "keep-uuid-read-fail", "keep-token-read-fail", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUserDevice(ctx, userID, "keep-device"); err != nil {
		t.Fatal(err)
	}
	ext, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ext.Close()
	if _, err := ext.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		t.Fatal(err)
	}
	if _, err := ext.ExecContext(ctx, `DROP TABLE user_devices`); err != nil {
		t.Fatalf("drop user_devices: %v", err)
	}
	req := &fakeRequester{online: map[int64]bool{}}
	d := New(st, req, Options{}, Events{})
	err = d.SyncNodeCredentials(ctx, []int64{nodeID})
	if err == nil {
		t.Fatal("sync with unreadable device snapshot should return error")
	}
	commands, listErr := st.CommandsByType(ctx, shared.TypeAddUser)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(commands) != 0 {
		t.Fatalf("read failure must not enqueue an empty/wrong sync snapshot: %+v", commands)
	}
}
