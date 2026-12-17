package store

import (
	"context"
	"testing"
)

// TestPublishedLatencyEdgesReverseUsesBridgeReachablePortalAddress 复现 item 20：
// 反向段的测速方向是出口机（bridge）拨入口机（portal），目标地址必须与 bridge
// 实际拨入地址一致——出口机仅 IPv4 时取入口机的 IPv4 地址，而不是入口跳所选 IPv6。
// 否则测速目标指向出口机不可达的 IPv6 地址，链路永远显示「超时」。
func TestPublishedLatencyEdgesReverseUsesBridgeReachablePortalAddress(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		exitAddrs   []string
		wantAddress string
	}{
		{
			name:        "v4-only exit targets entry v4",
			exitAddrs:   []string{"198.51.100.20"},
			wantAddress: "203.0.113.10",
		},
		{
			name:        "dual-stack exit keeps entry selected v6",
			exitAddrs:   []string{"198.51.100.20", "2001:db8:2b::20"},
			wantAddress: "2001:db8:2a::10",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			entryID, err := st.CreateServer(ctx, ServerDraft{Alias: "entry", Address: "203.0.113.10",
				BootstrapToken: "tok-entry", MachineType: MachineTypeDirect, CountryCode: "US"})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateServerAddresses(ctx, entryID,
				[]string{"203.0.113.10", "2001:db8:2a::10"}, "203.0.113.10"); err != nil {
				t.Fatal(err)
			}
			exitID, err := st.CreateServer(ctx, ServerDraft{Alias: "exit", Address: tc.exitAddrs[0],
				BootstrapToken: "tok-exit", MachineType: MachineTypeNAT, CountryCode: "JP"})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateServerAddresses(ctx, exitID, tc.exitAddrs, tc.exitAddrs[0]); err != nil {
				t.Fatal(err)
			}

			chainID, err := st.InsertChain(ctx, "reverse-v6-entry")
			if err != nil {
				t.Fatal(err)
			}
			entryHop, err := st.InsertChainHop(ctx, chainID, 0, entryID, HopRoleEntry, 0, 18443, "t-uuid")
			if err != nil {
				t.Fatal(err)
			}
			exitHop, err := st.InsertChainHop(ctx, chainID, 1, exitID, HopRoleExit, 0, 0, "")
			if err != nil {
				t.Fatal(err)
			}
			revision, err := st.CreateChainRevision(ctx, chainID, ChainRevisionSnapshot{
				Name: "reverse-v6-entry", ServiceServerID: exitID,
				ServiceConfig: []byte(`{"protocol":"vless"}`), ServiceRealized: []byte(`{"port":39961}`),
				Hops: []ChainRevisionHop{
					{HopID: entryHop, ServerID: entryID, Role: HopRoleEntry, Transport: "reverse",
						ForwardPort: 18443, Address: "2001:db8:2a::10", PortalPort: 20000, TunnelUUID: "t-uuid"},
					{HopID: exitHop, ServerID: exitID, Role: HopRoleExit},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.PublishChainRevision(ctx, revision.ID, false, ChainStatusPending); err != nil {
				t.Fatal(err)
			}

			edges, err := st.PublishedLatencyEdges(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(edges) != 2 {
				t.Fatalf("edges = %+v, want tcp+icmp", edges)
			}
			for _, edge := range edges {
				if edge.FromServer != exitID || edge.ToServer != entryID {
					t.Fatalf("reverse edge direction mismatch: %+v", edge)
				}
				if edge.TargetAddress != tc.wantAddress {
					t.Fatalf("edge %s target_address = %q, want %q", edge.Kind, edge.TargetAddress, tc.wantAddress)
				}
			}

			targets, err := st.LatencyProbeTargets(ctx)
			if err != nil {
				t.Fatal(err)
			}
			list := targets[exitID]
			if len(list) != 2 {
				t.Fatalf("exit probe targets = %+v, want tcp+icmp", list)
			}
			for _, target := range list {
				if target.Address != tc.wantAddress {
					t.Fatalf("probe target %s address = %q, want %q", target.Kind, target.Address, tc.wantAddress)
				}
				if target.ToServer != entryID {
					t.Fatalf("probe target to_server = %d, want entry %d", target.ToServer, entryID)
				}
			}
		})
	}
}
