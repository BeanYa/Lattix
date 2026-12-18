package dispatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestReconcileSharedEndpointIncludesDeviceClientsOnlyWhenAgentSupports(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "entry.test", BootstrapToken: "token-dev", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	config := []byte(`{"protocol":"vless","port":443,"template":{}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	chain := createDirectSharedChain(t, st, serverID, endpoint.ID, "device-shared")
	userID, _ := st.InsertUser(ctx, "alice", "alice-uuid-dev", "alice-token-dev", nil)
	if _, _, err := st.SetUserChains(ctx, userID, []int64{chain.ChainID}); err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	d := New(st, &fakeRequester{online: map[int64]bool{}}, Options{}, Events{})

	// 旧 Agent（未声明能力）：不包含设备凭据，旧用户客户端照常下发。
	if err := d.ReconcileSharedEndpoint(ctx, endpoint.ID); err != nil {
		t.Fatal(err)
	}
	payload := latestEndpointPayload(t, st)
	if len(payload.Clients) != 1 || len(payload.Routes) != 1 {
		t.Fatalf("legacy payload clients/routes = %d/%d: %+v", len(payload.Clients), len(payload.Routes), payload)
	}
	if strings.HasPrefix(payload.Clients[0].Email, "device:") {
		t.Fatalf("old agent received device client: %+v", payload.Clients)
	}

	// 新 Agent（声明 device_credentials_v1）：加入设备凭据与路由身份。
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	if err := d.ReconcileSharedEndpoint(ctx, endpoint.ID); err != nil {
		t.Fatal(err)
	}
	payload = latestEndpointPayload(t, st)
	deviceIdentity := shared.FormatDeviceIdentity(device.PublicID, chain.ChainID)
	deviceCredential := store.ChainDeviceCredential(*device, chain.ChainID)
	foundClient := false
	for _, client := range payload.Clients {
		if client.Email == deviceIdentity && client.ID == deviceCredential {
			foundClient = true
		}
	}
	if !foundClient {
		t.Fatalf("device client missing from shared endpoint payload: %+v", payload.Clients)
	}
	if len(payload.Clients) != 2 {
		t.Fatalf("clients = %+v, want legacy + device", payload.Clients)
	}
	foundRoute := false
	for _, route := range payload.Routes {
		for _, identity := range route.Users {
			if identity == deviceIdentity {
				foundRoute = true
			}
		}
	}
	if !foundRoute {
		t.Fatalf("device identity missing from route users: %+v", payload.Routes)
	}
	// 设备撤销后重新 reconcile：设备客户端/路由身份移除。
	if _, err := st.RevokeUserDevice(ctx, device.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.ReconcileSharedEndpoint(ctx, endpoint.ID); err != nil {
		t.Fatal(err)
	}
	payload = latestEndpointPayload(t, st)
	if len(payload.Clients) != 1 || len(payload.Routes[0].Users) != 1 {
		t.Fatalf("revoked device still in payload: clients=%+v routes=%+v", payload.Clients, payload.Routes)
	}
}

func TestSyncServerCredentialsSendsAuthoritativeDesiredState(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "203.0.113.10", BootstrapToken: "tok-sync", MachineType: store.MachineTypeDirect, CountryCode: "US"})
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
	userID, err := st.InsertUser(ctx, "alice", "alice-sync-uuid", "alice-sync-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	active, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := st.CreateUserDevice(ctx, userID, "旧设备")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeUserDevice(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	d := New(st, &fakeRequester{online: map[int64]bool{}}, Options{}, Events{})
	if err := d.syncServerCredentials(ctx, serverID); err != nil {
		t.Fatal(err)
	}
	commands, err := st.CommandsByType(ctx, shared.TypeAddUser)
	if err != nil || len(commands) != 1 {
		t.Fatalf("sync commands = %d err=%v", len(commands), err)
	}
	var payload shared.AddUserPayload
	if err := json.Unmarshal(commands[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.SyncClients || payload.UUID != "" || len(payload.Nodes) != 1 {
		t.Fatalf("sync payload = %+v", payload)
	}
	if users := payload.Users[shared.NodeTag(nodeID)]; len(users) != 1 || users[0] != "alice-sync-uuid" {
		t.Fatalf("sync desired users = %+v", payload.Users)
	}
	creds := payload.Clients[shared.NodeTag(nodeID)]
	if len(creds) != 1 || creds[0].Email != store.NodeDeviceEmail(*active) {
		t.Fatalf("sync desired clients = %+v, want only active device", creds)
	}
	if creds[0].Email == store.NodeDeviceEmail(*revoked) {
		t.Fatal("revoked device leaked into sync desired state")
	}
	// 停用账号后再次同步：期望集合为空但仍下发 SyncDevices，以便 Agent 清除旧身份。
	if err := st.SetUserDisabled(ctx, userID, true); err != nil {
		t.Fatal(err)
	}
	if err := d.syncServerCredentials(ctx, serverID); err != nil {
		t.Fatal(err)
	}
	commands, _ = st.CommandsByType(ctx, shared.TypeAddUser)
	if len(commands) != 2 {
		t.Fatalf("sync commands after disable = %d", len(commands))
	}
	var emptyPayload shared.AddUserPayload
	if err := json.Unmarshal(commands[1].Data, &emptyPayload); err != nil {
		t.Fatal(err)
	}
	if !emptyPayload.SyncClients || len(emptyPayload.Clients) != 0 || len(emptyPayload.Users) != 0 || len(emptyPayload.Nodes) != 1 {
		t.Fatalf("disabled sync payload = %+v", emptyPayload)
	}
}

func TestOnAgentConnectReconcilesAllReferencedEndpointsForDeviceCapableServer(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "203.0.113.10", BootstrapToken: "tok-reconnect", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSharedEndpointActive(ctx, endpoint.ID, []byte(`{"port":20001}`)); err != nil {
		t.Fatal(err)
	}
	chain := createDirectSharedChain(t, st, serverID, endpoint.ID, "reconnect-device")
	userID, _ := st.InsertUser(ctx, "alice", "alice-reconnect-uuid", "alice-reconnect-token", nil)
	if _, _, err := st.SetUserChains(ctx, userID, []int64{chain.ChainID}); err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	d := New(st, &fakeRequester{online: map[int64]bool{serverID: true}}, Options{}, Events{})
	d.OnAgentConnect(ctx, serverID)
	payload := latestEndpointPayload(t, st)
	deviceIdentity := shared.FormatDeviceIdentity(device.PublicID, chain.ChainID)
	found := false
	for _, client := range payload.Clients {
		if client.Email == deviceIdentity {
			found = true
		}
	}
	if !found {
		t.Fatalf("active endpoint reconcile on connect missing device client: %+v", payload.Clients)
	}
	// 确认该 apply 命令，然后撤销设备；下一次重连必须再次重算 active 端点并移除设备身份。
	commands, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil || len(commands) == 0 {
		t.Fatalf("apply commands = %d err=%v", len(commands), err)
	}
	cmd := commands[len(commands)-1]
	resultPayload, _ := json.Marshal(shared.ApplyResultPayload{
		EndpointID: endpoint.ID, RealizedConfig: &shared.RealizedConfig{Port: 20001},
	})
	d.HandleMessage(serverID, shared.Envelope{
		Kind: shared.KindResponse, Type: cmd.Type, RequestID: cmd.RequestID,
		TraceID: cmd.TraceID, Code: shared.CodeOK, Data: resultPayload,
	})
	if _, err := st.RevokeUserDevice(ctx, device.ID); err != nil {
		t.Fatal(err)
	}
	d.OnAgentConnect(ctx, serverID)
	payload = latestEndpointPayload(t, st)
	for _, client := range payload.Clients {
		if client.Email == deviceIdentity {
			t.Fatalf("reconnect restored revoked device identity: %+v", payload.Clients)
		}
	}
	for _, route := range payload.Routes {
		for _, identity := range route.Users {
			if identity == deviceIdentity {
				t.Fatalf("reconnect restored revoked device route: %+v", route.Users)
			}
		}
	}
}

func makeLargeSyncPayload(t *testing.T, generation int64) ([]byte, shared.AddUserPayload) {
	t.Helper()
	clients := make([]shared.ClientCredential, 220000)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("aaaaaaaa-bbbb-cccc-dddd-%012d", i),
			Email: fmt.Sprintf("device_%024x", i),
		}
	}
	payload := shared.AddUserPayload{
		Nodes:          map[string]shared.UserNodeParams{"node_1": {Protocol: shared.ProtocolHTTP}},
		Clients:        map[string][]shared.ClientCredential{"node_1": clients},
		SyncClients:    true,
		SyncGeneration: generation,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic payload %d bytes is not >16MiB", len(raw))
	}
	return raw, payload
}

func TestChunkedSendSplitsOversizedSyncEnvelopeAndReassembles(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "203.0.113.10", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	_, payload := makeLargeSyncPayload(t, 3)
	raw, _ := json.Marshal(payload)
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if _, err := d.Enqueue(ctx, serverID, shared.TypeAddUser, payload); err != nil {
		t.Fatal(err)
	}
	req.mu.Lock()
	sent := append([]shared.Envelope(nil), req.sent...)
	req.mu.Unlock()
	if len(sent) == 0 {
		t.Fatal("no chunk envelopes sent")
	}
	if len(sent) == 1 && sent[0].Type == shared.TypeAddUser {
		t.Fatalf("oversized payload was sent as a single envelope without chunking")
	}
	chunksByIndex := map[int]shared.SyncChunkPayload{}
	maxEnvelope := 0
	for _, env := range sent {
		if env.Type != shared.TypeSyncChunk || env.Kind != shared.KindRequest {
			t.Fatalf("unexpected sent envelope type=%s kind=%s", env.Type, env.Kind)
		}
		encoded, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > shared.MaxChunkedMessageBytes {
			t.Fatalf("chunk envelope %d bytes exceeds 16MiB limit", len(encoded))
		}
		if len(encoded) > maxEnvelope {
			maxEnvelope = len(encoded)
		}
		var chunk shared.SyncChunkPayload
		if err := json.Unmarshal(env.Data, &chunk); err != nil {
			t.Fatal(err)
		}
		chunksByIndex[chunk.ChunkIndex] = chunk
		if chunk.TransferID == "" || chunk.OriginalType != shared.TypeAddUser ||
			chunk.TargetKind != "node" || chunk.TargetID != 1 || chunk.Generation != 3 {
			t.Fatalf("chunk metadata mismatch: %+v", chunk)
		}
		if chunk.TotalBytes != len(raw) || chunk.Digest != shared.DigestPayload(raw) {
			t.Fatalf("chunk digest/total mismatch: got %d/%s want %d/%s", chunk.TotalBytes, chunk.Digest, len(raw), shared.DigestPayload(raw))
		}
	}
	t.Logf("oversized sync payload bytes=%d chunks=%d max_envelope_bytes=%d", len(raw), len(chunksByIndex), maxEnvelope)
	var reassembled []byte
	count := -1
	for i := 0; i < len(sent); i++ {
		chunk, ok := chunksByIndex[i]
		if !ok {
			t.Fatalf("missing chunk index %d of %d", i, len(sent))
		}
		if count < 0 {
			count = chunk.ChunkCount
		}
		if chunk.ChunkCount != count || chunk.ChunkIndex != i {
			t.Fatalf("chunk sequence mismatch index=%d count=%d want count=%d", chunk.ChunkIndex, chunk.ChunkCount, count)
		}
		part, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil {
			t.Fatal(err)
		}
		reassembled = append(reassembled, part...)
	}
	if count != len(sent) {
		t.Fatalf("chunk count mismatch: payload says %d, sent %d", count, len(sent))
	}
	if len(reassembled) != len(raw) || shared.DigestPayload(reassembled) != shared.DigestPayload(raw) {
		t.Fatalf("reassembled payload differs: len=%d want %d", len(reassembled), len(raw))
	}
	var decoded shared.AddUserPayload
	if err := json.Unmarshal(reassembled, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Clients["node_1"]) != 220000 || decoded.SyncGeneration != 3 || !decoded.SyncClients {
		t.Fatalf("reassembled set mismatch clients=%d gen=%d", len(decoded.Clients["node_1"]), decoded.SyncGeneration)
	}
	// 逻辑命令仍在 commands 表单行保存，分片信封不落库为额外命令。
	commands, err := st.CommandsByType(ctx, shared.TypeAddUser)
	if err != nil || len(commands) != 1 {
		t.Fatalf("logical commands=%d err=%v", len(commands), err)
	}
	chunkCommands, err := st.CommandsByType(ctx, shared.TypeSyncChunk)
	if err != nil || len(chunkCommands) != 0 {
		t.Fatalf("chunk envelopes must not be persisted as commands: %d err=%v", len(chunkCommands), err)
	}
}

func TestChunkedSendRequiresSyncChunksCapability(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "old", Address: "203.0.113.11", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	_, payload := makeLargeSyncPayload(t, 1)
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	_, err = d.Enqueue(ctx, serverID, shared.TypeAddUser, payload)
	// 必须显式失败（命令失败/超限），绝不能截断或把超大消息直接发出。
	if err != nil {
		return
	}
	req.mu.Lock()
	defer req.mu.Unlock()
	for _, env := range req.sent {
		if env.Type == shared.TypeSyncChunk {
			t.Fatal("server without sync_chunks capability must not receive chunk envelopes")
		}
		encoded, _ := json.Marshal(env)
		if len(encoded) > shared.MaxChunkedMessageBytes {
			t.Fatal("oversized envelope sent to unsupported Agent")
		}
	}
	cmds, _ := st.CommandsByType(ctx, shared.TypeAddUser)
	if len(cmds) == 0 || cmds[0].Status != store.CommandStatusFailed {
		t.Fatalf("oversized command not failed explicitly: %+v", cmds)
	}
}

func TestSyncNodeCredentialsPerNodeGenerationAndCapabilityDowngradeQueue(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "203.0.113.12", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolHTTP, Template: json.RawMessage(`{}`)})
	nodeA, _ := st.InsertNode(ctx, "http-a", serverID, shared.ProtocolHTTP, nil, vc)
	nodeB, _ := st.InsertNode(ctx, "http-b", serverID, shared.ProtocolHTTP, nil, vc)
	userID, _ := st.InsertUser(ctx, "alice", "alice-uuid-downgrade", "alice-token", nil)
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeA, nodeB}); err != nil {
		t.Fatal(err)
	}
	device, _ := st.CreateUserDevice(ctx, userID, "手机")
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if err := d.SyncNodeCredentials(ctx, []int64{nodeA, nodeB}); err != nil {
		t.Fatal(err)
	}
	commands, _ := st.CommandsByType(ctx, shared.TypeAddUser)
	if len(commands) != 2 {
		t.Fatalf("per-node sync commands=%d want 2", len(commands))
	}
	gens := map[string]int64{}
	for _, cmd := range commands {
		var p shared.AddUserPayload
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			t.Fatal(err)
		}
		if !p.SyncClients || len(p.Nodes) != 1 || p.SyncGeneration <= 0 {
			t.Fatalf("sync payload not per-node/versioned: %+v", p)
		}
		for tag, creds := range p.Clients {
			if len(creds) != 1 || creds[0].Email != "device_"+device.PublicID {
				t.Fatalf("HTTP node device identity = %+v, want protocol-safe device_<public>", creds)
			}
			gens[tag] = p.SyncGeneration
		}
	}
	if len(gens) != 2 {
		t.Fatalf("generations=%+v", gens)
	}
	// 再次同步：每节点 generation 单调递增。
	if err := d.SyncNodeCredentials(ctx, []int64{nodeA}); err != nil {
		t.Fatal(err)
	}
	commands, _ = st.CommandsByType(ctx, shared.TypeAddUser)
	var latest shared.AddUserPayload
	if err := json.Unmarshal(commands[len(commands)-1].Data, &latest); err != nil {
		t.Fatal(err)
	}
	if latest.SyncGeneration <= gens[shared.NodeTag(nodeA)] {
		t.Fatalf("generation did not increase: old=%d new=%d", gens[shared.NodeTag(nodeA)], latest.SyncGeneration)
	}

	// 能力降级：旧 Agent 重连前必须剥离/取消队列中的设备与权威同步载荷。
	req.mu.Lock()
	req.online[serverID] = false
	req.sent = nil
	req.mu.Unlock()
	if _, err := d.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
		UUID: "legacy-uuid", Nodes: map[string]shared.UserNodeParams{"node_1": {Protocol: shared.ProtocolVLESS}},
		Clients: map[string][]shared.ClientCredential{"node_1": {{ID: "cred", Email: "device:abcdef"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
		SyncClients: true, SyncGeneration: 9,
		Nodes:   map[string]shared.UserNodeParams{"node_1": {Protocol: shared.ProtocolHTTP}},
		Clients: map[string][]shared.ClientCredential{"node_1": {{ID: "cred", Email: "device_abcdef"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, ""); err != nil {
		t.Fatal(err)
	}
	req.mu.Lock()
	req.online[serverID] = true
	req.sent = nil
	req.mu.Unlock()
	d.OnAgentConnect(ctx, serverID)
	req.mu.Lock()
	sentAfter := append([]shared.Envelope(nil), req.sent...)
	req.mu.Unlock()
	for _, env := range sentAfter {
		if env.Type == shared.TypeSyncChunk {
			t.Fatalf("downgraded Agent received sync.chunk: %+v", env)
		}
		raw := string(env.Data)
		if strings.Contains(raw, "sync_clients") || strings.Contains(raw, "device:") || strings.Contains(raw, "device_") ||
			strings.Contains(raw, "sync_generation") || strings.Contains(raw, `"clients"`) {
			t.Fatalf("downgraded Agent received device/sync payload field: %s", raw)
		}
	}
	// 被取消的权威同步命令显式失败并说明原因，不静默丢弃。
	all, _ := st.CommandsByType(ctx, shared.TypeAddUser)
	cancelled := false
	for _, cmd := range all {
		if cmd.Status != store.CommandStatusFailed {
			continue
		}
		full, err := st.CommandByID(ctx, cmd.ID)
		if err == nil && strings.Contains(full.Error, "not supported by current Agent capabilities") {
			cancelled = true
		}
	}
	if !cancelled {
		t.Fatal("incompatible queued sync command was not explicitly cancelled with a visible error")
	}
}

func TestChunkedSendOversizedSharedEndpointAndGenerationProgression(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "entry-ep", Address: "203.0.113.40", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	clients := make([]shared.ClientCredential, 230000)
	for i := range clients {
		clients[i] = shared.ClientCredential{
			ID:    fmt.Sprintf("aaaaaaaa-bbbb-cccc-dddd-%012d", i),
			Email: fmt.Sprintf("device_%024x_7", i),
		}
	}
	payload := shared.ApplySharedEndpointPayload{
		EndpointID: 4, Config: shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)},
		Clients: clients, Routes: []shared.SharedEndpointRoute{{ChainID: 7, Users: []string{"device_abcdef_7"}}},
		SyncGeneration: 11,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= shared.MaxChunkedMessageBytes {
		t.Fatalf("synthetic endpoint payload %d bytes is not >16MiB", len(raw))
	}
	// 显式代际自增：每次 reconcile 前 NextSyncGeneration 单调递增并由 payload 携带。
	genA, err := st.NextSyncGeneration(ctx, serverID, "endpoint:4")
	if err != nil || genA <= 0 {
		t.Fatalf("endpoint generation: %d %v", genA, err)
	}
	genB, err := st.NextSyncGeneration(ctx, serverID, "endpoint:4")
	if err != nil || genB != genA+1 {
		t.Fatalf("endpoint generation not monotonic: %d -> %d (%v)", genA, genB, err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if _, err := d.Enqueue(ctx, serverID, shared.TypeApplySharedEndpoint, payload); err != nil {
		t.Fatal(err)
	}
	req.mu.Lock()
	sent := append([]shared.Envelope(nil), req.sent...)
	req.mu.Unlock()
	if len(sent) < 2 {
		t.Fatalf("oversized shared endpoint was not chunked: sent=%d", len(sent))
	}
	var reassembled []byte
	maxEnvelope := 0
	for i, env := range sent {
		encoded, _ := json.Marshal(env)
		if len(encoded) > shared.MaxChunkedMessageBytes {
			t.Fatalf("endpoint chunk envelope too large: %d", len(encoded))
		}
		if len(encoded) > maxEnvelope {
			maxEnvelope = len(encoded)
		}
		if env.Type != shared.TypeSyncChunk {
			t.Fatalf("unexpected envelope type %s", env.Type)
		}
		var chunk shared.SyncChunkPayload
		if err := json.Unmarshal(env.Data, &chunk); err != nil {
			t.Fatal(err)
		}
		if chunk.ChunkIndex != i || chunk.OriginalType != shared.TypeApplySharedEndpoint ||
			chunk.TargetKind != "endpoint" || chunk.TargetID != 4 || chunk.Generation != 11 ||
			chunk.TotalBytes != len(raw) || chunk.Digest != shared.DigestPayload(raw) {
			t.Fatalf("endpoint chunk metadata mismatch: %+v", chunk)
		}
		part, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil {
			t.Fatal(err)
		}
		reassembled = append(reassembled, part...)
	}
	if len(reassembled) != len(raw) || shared.DigestPayload(reassembled) != shared.DigestPayload(raw) {
		t.Fatalf("endpoint reassembly mismatch: %d/%d", len(reassembled), len(raw))
	}
	var decoded shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(reassembled, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Clients) != 230000 || decoded.SyncGeneration != 11 || len(decoded.Routes) != 1 {
		t.Fatalf("endpoint decoded set mismatch: clients=%d gen=%d", len(decoded.Clients), decoded.SyncGeneration)
	}
	t.Logf("oversized shared endpoint bytes=%d chunks=%d max_envelope_bytes=%d", len(raw), len(sent), maxEnvelope)
}
