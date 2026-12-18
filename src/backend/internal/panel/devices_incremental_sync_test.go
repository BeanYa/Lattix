package panel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"lattix/backend/internal/dispatch"
	"lattix/backend/internal/store"
	"lattix/shared"
)

// 支持设备凭据的节点只能由权威 SyncClients（带单调代际）修改凭据集合；面板不得
// 再并排扇出不带代际的增量 add/remove_user（其重试可在新快照后重新加回失效凭据）。
func TestDeviceCapableFanoutUsesOnlyAuthoritativeSync(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "sync-only", Address: "203.0.113.60", BootstrapToken: "tok-sync-only", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1+","+shared.CapabilitySyncChunksV1); err != nil {
		t.Fatal(err)
	}
	vc, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "sync-only-node", serverID, shared.ProtocolVLESS, nil, vc)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "sync-only-user", "sync-only-uuid", "sync-only-token", nil)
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
	revoke, err := st.CreateUserDevice(ctx, userID, "revoke")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{st: st, disp: dispatch.New(st, deviceTestRequester{}, dispatch.Options{}, dispatch.Events{})}
	node, _ := st.NodeByID(ctx, nodeID)
	// 相邻增量扇出：设备新增/撤销、节点解除分配/恢复。
	if err := server.fanoutDeviceCredential(ctx, userID, *keep, true); err != nil {
		t.Fatalf("fanout device add: %v", err)
	}
	if _, err := st.RevokeUserDevice(ctx, revoke.ID); err != nil {
		t.Fatal(err)
	}
	if err := server.fanoutDeviceCredential(ctx, userID, *revoke, false); err != nil {
		t.Fatalf("fanout device remove: %v", err)
	}
	server.fanoutUserDiff(ctx, "sync-only-uuid", []store.Node{*node}, nil, []int64{nodeID})
	server.fanoutUserDiff(ctx, "sync-only-uuid", []store.Node{*node}, []int64{nodeID}, nil)

	adds, err := st.CommandsByType(ctx, shared.TypeAddUser)
	if err != nil {
		t.Fatal(err)
	}
	removes, err := st.CommandsByType(ctx, shared.TypeRemoveUser)
	if err != nil {
		t.Fatal(err)
	}
	authoritative := 0
	for _, cmd := range adds {
		var payload shared.AddUserPayload
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			t.Fatalf("decode add_user %d: %v", cmd.ID, err)
		}
		if len(payload.Clients) > 0 && (!payload.SyncClients || payload.SyncGeneration <= 0) {
			t.Fatalf("capable server enqueued non-authoritative incremental device add: %+v", payload)
		}
		if payload.SyncClients {
			if payload.SyncGeneration <= 0 {
				t.Fatalf("authoritative sync missing generation: %+v", payload)
			}
			authoritative++
		} else if payload.UUID != "" {
			t.Fatalf("capable server enqueued incremental legacy add_user: %+v", payload)
		}
	}
	if len(removes) > 0 {
		t.Fatalf("capable server enqueued incremental remove_user commands: %d", len(removes))
	}
	if authoritative == 0 {
		t.Fatal("capable server mutations did not enqueue authoritative sync_clients commands")
	}
	// 最高代际快照不得包含已撤销设备，但必须保留正常设备与用户。
	var best shared.AddUserPayload
	var bestGen int64
	for _, cmd := range adds {
		var payload shared.AddUserPayload
		if json.Unmarshal(cmd.Data, &payload) != nil || !payload.SyncClients {
			continue
		}
		if payload.SyncGeneration > bestGen {
			best, bestGen = payload, payload.SyncGeneration
		}
	}
	raw, _ := json.Marshal(best)
	revokedEmail := store.NodeDeviceStatIdentity(*revoke, shared.ProtocolVLESS)
	keepEmail := store.NodeDeviceStatIdentity(*keep, shared.ProtocolVLESS)
	if strings.Contains(string(raw), revokedEmail) {
		t.Fatalf("highest generation %d authoritative snapshot contains revoked device", bestGen)
	}
	if !strings.Contains(string(raw), keepEmail) {
		t.Fatalf("highest generation %d authoritative snapshot lost normal device", bestGen)
	}
}
