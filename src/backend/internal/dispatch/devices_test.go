package dispatch

import (
	"context"
	"encoding/json"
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
