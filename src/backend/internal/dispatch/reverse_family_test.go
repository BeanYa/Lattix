package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

const (
	reverseEntryIPv4 = "203.0.113.10"
	reverseEntryIPv6 = "2001:db8:2a::10"
	reverseExitIPv4  = "198.51.100.20"
	reverseExitIPv6  = "2001:db8:2b::20"
)

// TestReverseChainSelectsBridgeReachablePortalFamily 复现 item 20：IPv6 入口跳经
// 反向中转连接仅 IPv4 的出口机（NAT 仅出口档，桥在出口机侧拨入口 portal）。
// portal 的监听族与 bridge 的拨入地址必须按「桥所在服务器可达的地址族」选择：
//   - 入口跳选 IPv6、出口机仅 IPv4：bridge 拨入口机的 IPv4，portal 监听 0.0.0.0；
//     否则 bridge 拨 IPv6 地址永久不可达（链路超时、流量有上无下）。
//   - 出口机双栈：保持入口跳所选 IPv6，portal 监听 ::（既有行为不变）。
//   - 入口跳选 IPv4、出口机仅 IPv6：对称选入口机 IPv6，portal 监听 ::。
func TestReverseChainSelectsBridgeReachablePortalFamily(t *testing.T) {
	cases := []struct {
		name                   string
		entryAddresses         []string
		entryHopAddress        string
		exitAddresses          []string
		wantPortalListenFamily string
		wantBridgeAddress      string
	}{
		{
			name:                   "v6 entry hop with v4-only exit dials entry v4",
			entryAddresses:         []string{reverseEntryIPv4, reverseEntryIPv6},
			entryHopAddress:        reverseEntryIPv6,
			exitAddresses:          []string{reverseExitIPv4},
			wantPortalListenFamily: "",
			wantBridgeAddress:      reverseEntryIPv4,
		},
		{
			name:                   "v6 entry hop with dual-stack exit keeps selected v6",
			entryAddresses:         []string{reverseEntryIPv4, reverseEntryIPv6},
			entryHopAddress:        reverseEntryIPv6,
			exitAddresses:          []string{reverseExitIPv4, reverseExitIPv6},
			wantPortalListenFamily: shared.AddressFamilyIPv6,
			wantBridgeAddress:      reverseEntryIPv6,
		},
		{
			name:                   "v4 entry hop with v6-only exit dials entry v6",
			entryAddresses:         []string{reverseEntryIPv4, reverseEntryIPv6},
			entryHopAddress:        reverseEntryIPv4,
			exitAddresses:          []string{reverseExitIPv6},
			wantPortalListenFamily: shared.AddressFamilyIPv6,
			wantBridgeAddress:      reverseEntryIPv6,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(t.TempDir() + "/t.db")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			createServer := func(alias string, addresses []string, machineType, allowedPorts string) int64 {
				t.Helper()
				id, err := st.CreateServer(ctx, store.ServerDraft{
					Alias: alias, Address: addresses[0], BootstrapToken: "tok-" + alias,
					MachineType: machineType, AllowedPorts: allowedPorts, CountryCode: "US", Location: "Test",
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := st.UpdateServerAddresses(ctx, id, addresses, addresses[0]); err != nil {
					t.Fatal(err)
				}
				return id
			}
			entryID := createServer("entry", tc.entryAddresses, store.MachineTypeDirect, "")
			exitID := createServer("exit", tc.exitAddresses, store.MachineTypeNAT, "")

			config := json.RawMessage(`{"protocol":"vless","template":{}}`)
			dep, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
				Name: "v6-entry-reverse", ServiceServerID: exitID, ServiceProtocol: shared.ProtocolVLESS,
				ServiceConfig: config, ServiceUUID: "svc-reverse", TrafficMultiplierMilli: 1000,
				Hops: []store.InitialChainHop{
					{ServerID: entryID, Role: store.HopRoleEntry, Transport: "reverse",
						ForwardPort: 18443, Address: tc.entryHopAddress, TunnelUUID: "t-uuid"},
					{ServerID: exitID, Role: store.HopRoleExit},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			req := &fakeRequester{online: map[int64]bool{entryID: true, exitID: true}}
			d := New(st, req, Options{DestCandidates: []string{"dl.google.com:443"}}, Events{})
			if err := d.StartChain(ctx, dep.ChainID); err != nil {
				t.Fatal(err)
			}
			realized, _ := json.Marshal(&shared.RealizedConfig{Port: 39961})
			if err := st.SetNodeActive(ctx, dep.NodeID, realized); err != nil {
				t.Fatal(err)
			}
			d.advanceChainByNode(ctx, dep.NodeID)

			// 阶段 2：portal 在入口机，监听族必须匹配 bridge 的拨入地址族。
			pc := lastHopCommand(t, st, shared.TypeApplyChainHop, entryID)
			var portal shared.ApplyChainHopPayload
			if err := json.Unmarshal(pc.Data, &portal); err != nil {
				t.Fatal(err)
			}
			if portal.Kind != shared.HopKindPortal || portal.Portal == nil {
				t.Fatalf("期望 portal piece: %+v", portal)
			}
			if portal.Portal.ListenFamily != tc.wantPortalListenFamily {
				t.Fatalf("portal listen_family = %q, want %q", portal.Portal.ListenFamily, tc.wantPortalListenFamily)
			}
			ackHop(t, st, d, entryID, dep.Hops[0].HopID, shared.HopKindPortal,
				&shared.RealizedConfig{Port: 20000, PublicKey: "portal-pub", ServerName: "dl.google.com"})

			// 阶段 3：bridge 在出口机，拨入地址必须是出口机可达的入口机地址。
			bc := lastHopCommand(t, st, shared.TypeApplyChainHop, exitID)
			var bridge shared.ApplyChainHopPayload
			if err := json.Unmarshal(bc.Data, &bridge); err != nil {
				t.Fatal(err)
			}
			if bridge.Kind != shared.HopKindBridge || bridge.Bridge == nil {
				t.Fatalf("期望 bridge piece: %+v", bridge)
			}
			if bridge.Bridge.PortalAddress != tc.wantBridgeAddress {
				t.Fatalf("bridge portal_address = %q, want %q", bridge.Bridge.PortalAddress, tc.wantBridgeAddress)
			}
		})
	}
}

// TestRestorePublishedReversePieceUsesBridgeReachablePortalFamily 验证 LKG 回滚恢复
// 路径与首次部署同源：恢复的 portal listen_family 与 bridge portal_address 同样按
// bridge 所在出口机可达地址族选择，不能回退到入口跳所选 IPv6。
func TestRestorePublishedReversePieceUsesBridgeReachablePortalFamily(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	entryID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: reverseEntryIPv4,
		BootstrapToken: "tok-entry", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateServerAddresses(ctx, entryID,
		[]string{reverseEntryIPv4, reverseEntryIPv6}, reverseEntryIPv4); err != nil {
		t.Fatal(err)
	}
	exitID, err := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: reverseExitIPv4,
		BootstrapToken: "tok-exit", MachineType: store.MachineTypeNAT, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "reverse-restore")
	if err != nil {
		t.Fatal(err)
	}
	entryHop, err := st.InsertChainHop(ctx, chainID, 0, entryID, store.HopRoleEntry, 0, 18443, "t-uuid")
	if err != nil {
		t.Fatal(err)
	}
	exitHop, err := st.InsertChainHop(ctx, chainID, 1, exitID, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "reverse-restore", ServiceServerID: exitID,
		ServiceConfig: json.RawMessage(`{"protocol":"vless"}`), ServiceRealized: json.RawMessage(`{"port":39961}`),
		Hops: []store.ChainRevisionHop{
			{HopID: entryHop, ServerID: entryID, Role: store.HopRoleEntry, Transport: "reverse",
				ForwardPort: 18443, Address: reverseEntryIPv6, PortalPort: 20000,
				PortalPublicKey: "portal-pub", PortalServerName: "dl.google.com", TunnelUUID: "t-uuid"},
			{HopID: exitHop, ServerID: exitID, Role: store.HopRoleExit},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, revision.ID, false); err != nil {
		t.Fatal(err)
	}

	d := New(st, &fakeRequester{online: map[int64]bool{}},
		Options{DestCandidates: []string{"dl.google.com:443"}}, Events{})
	portalSpec, err := d.restoreSpecForPublishedPiece(ctx, revision.ID, pieceRef{
		Key: fmt.Sprintf("portal/%d", entryHop), Kind: RevisionPiecePortal,
		PieceID: entryHop, ServerID: entryID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var portal shared.ApplyChainHopPayload
	if err := json.Unmarshal(portalSpec.Data, &portal); err != nil {
		t.Fatal(err)
	}
	if portal.Kind != shared.HopKindPortal || portal.Portal == nil || portal.Portal.ListenFamily != "" {
		t.Fatalf("恢复 portal 载荷不符: %+v", portal.Portal)
	}
	bridgeSpec, err := d.restoreSpecForPublishedPiece(ctx, revision.ID, pieceRef{
		Key: fmt.Sprintf("bridge/%d", exitHop), Kind: RevisionPieceBridge,
		PieceID: exitHop, ServerID: exitID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var bridge shared.ApplyChainHopPayload
	if err := json.Unmarshal(bridgeSpec.Data, &bridge); err != nil {
		t.Fatal(err)
	}
	if bridge.Kind != shared.HopKindBridge || bridge.Bridge == nil || bridge.Bridge.PortalAddress != reverseEntryIPv4 {
		t.Fatalf("恢复 bridge 载荷不符: %+v", bridge.Bridge)
	}
}
