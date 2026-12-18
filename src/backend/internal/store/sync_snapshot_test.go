package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"lattix/shared"
)

func TestNodeCredentialSnapshotMatchesCatalogAndIncrementsGeneration(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "snapshot", Address: "203.0.113.80", BootstrapToken: "tok-snapshot", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolHTTP, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "http-node", serverID, shared.ProtocolHTTP, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "snap-user", "snap-uuid", "snap-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}
	keep, err := st.CreateUserDevice(ctx, userID, "keep")
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := st.CreateUserDevice(ctx, userID, "revoked")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeUserDevice(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	snap, err := st.NodeCredentialSnapshot(ctx, nodeID, now)
	if err != nil {
		t.Fatal(err)
	}
	users, err := st.CatalogNodeUserUUIDs(ctx, nodeID, now)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := st.CatalogNodeDeviceClients(ctx, nodeID, now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snap.Users, users) {
		t.Fatalf("snapshot users=%v catalog=%v", snap.Users, users)
	}
	if !reflect.DeepEqual(snap.Clients, clients) {
		t.Fatalf("snapshot clients=%+v catalog=%+v", snap.Clients, clients)
	}
	if len(snap.Clients) != 1 || snap.Clients[0].Email != "device_"+keep.PublicID {
		t.Fatalf("snapshot clients=%+v want only HTTP safe identity for keep device", snap.Clients)
	}
	if snap.Generation != 1 {
		t.Fatalf("snapshot generation=%d want 1", snap.Generation)
	}
	next, err := st.NodeCredentialSnapshot(ctx, nodeID, now)
	if err != nil || next.Generation != snap.Generation+1 {
		t.Fatalf("next snapshot generation=%d err=%v", next.Generation, err)
	}
	if _, err := st.NodeCredentialSnapshot(ctx, 99999, now); err == nil {
		t.Fatal("snapshot missing node should fail")
	}
}
