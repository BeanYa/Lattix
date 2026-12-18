package dispatch

import (
	"context"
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
