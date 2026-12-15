package sub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// setupChainFixture 搭建一条共享 VLESS 端点链路及其发布修订，并分配给用户。
// activate 控制共享端点是否置为 active（模拟 agent 回执前后的两种状态）。
func setupChainFixture(t *testing.T, activate bool) (*store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	entryID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "entry.example.com", BootstrapToken: "token-entry", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	exitID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: "exit.example.com", BootstrapToken: "token-exit", MachineType: store.MachineTypeDirect, CountryCode: "JP"})

	config := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, entryID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	if activate {
		realized := json.RawMessage(`{"port":443,"network":"tcp","public_key":"key","short_id":"short","server_name":"example.com"}`)
		if err := st.SetSharedEndpointActive(ctx, endpoint.ID, realized); err != nil {
			t.Fatal(err)
		}
	}

	deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
		Name: "JP直连Test", ServiceServerID: exitID, ServiceProtocol: shared.ProtocolVLESS,
		ServiceConfig: config, EndpointID: endpoint.ID, ServiceUUID: "service",
		TrafficMultiplierMilli: 1000,
		Hops: []store.InitialChainHop{
			{ServerID: entryID, Role: store.HopRoleEntry},
			{ServerID: exitID, Role: store.HopRoleExit},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, deployment.RevisionID, false); err != nil {
		t.Fatal(err)
	}

	userID, _ := st.InsertUser(ctx, "Bean", "global-user-uuid", "bean-token", nil)
	if _, _, err := st.SetUserChains(ctx, userID, []int64{deployment.ChainID}); err != nil {
		t.Fatal(err)
	}
	return st, userID
}

// TestPublishUserIncludesAssignedChainProxies 验证已分配且部署完成的链路会出现在
// 订阅快照中（proxies 非空），且 clash 输出携带可生效的 DNS 与 geodata 配置。
func TestPublishUserIncludesAssignedChainProxies(t *testing.T) {
	st, userID := setupChainFixture(t, true)

	result, err := New(st, nil, nil).PublishUser(context.Background(), userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	clash := string(result.Files["clash"])
	if !strings.Contains(clash, "JP直连Test") {
		t.Fatalf("published clash snapshot missing chain proxy:\n%s", clash)
	}
	if strings.Contains(clash, "proxies: []") {
		t.Fatalf("published clash snapshot has empty proxies:\n%s", clash)
	}
	// GEOSITE/GEOIP 规则需配合 geodata-mode 与 geox-url 才能在客户端生效。
	for _, want := range []string{
		"geodata-mode: true", "geox-url:", "geo-auto-update: true", "enhanced-mode: fake-ip",
		"GEOSITE,", "GEOIP,cn", "MATCH,",
	} {
		if !strings.Contains(clash, want) {
			t.Errorf("published clash snapshot missing %q:\n%s", want, clash)
		}
	}
	if len(result.Warnings) != 0 {
		t.Errorf("unexpected warnings for healthy chain: %v", result.Warnings)
	}
}

// TestPublishUserSurfacesSkippedChainWarnings 验证当已分配链路因共享端点未生效而被
// 跳过时，proxies 为空且发布结果携带可读的跳过原因（而非静默丢弃）。
func TestPublishUserSurfacesSkippedChainWarnings(t *testing.T) {
	st, userID := setupChainFixture(t, false)

	result, err := New(st, nil, nil).PublishUser(context.Background(), userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	clash := string(result.Files["clash"])
	if !strings.Contains(clash, "proxies: []") {
		t.Fatalf("expected empty proxies for inactive endpoint, got:\n%s", clash)
	}
	if len(result.Warnings) == 0 {
		t.Fatalf("expected skip warnings for inactive endpoint, got none; clash:\n%s", clash)
	}
	joined := strings.Join(result.Warnings, "\n")
	if !strings.Contains(joined, "JP直连Test") {
		t.Errorf("warnings should name the skipped chain, got: %v", result.Warnings)
	}
	t.Logf("warnings: %v", result.Warnings)
}

// TestPublishUserIncludesJoinedChainsOnSharedEndpoint 验证跨 profile 加入同一
// 共享端点的两条链都出现在订阅中（条目参数取自端点 realized_config，与链自身
// 的 service config 无关）。
func TestPublishUserIncludesJoinedChainsOnSharedEndpoint(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	entryID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "entry.example.com", BootstrapToken: "token-entry", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	exitID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: "exit.example.com", BootstrapToken: "token-exit", MachineType: store.MachineTypeDirect, CountryCode: "JP"})

	configA := json.RawMessage(`{"protocol":"vless","port":443,"template":{"dest":"a.example.com"}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, entryID, shared.ProtocolVLESS, 443, "profile-a", configA)
	if err != nil {
		t.Fatal(err)
	}
	configB := json.RawMessage(`{"protocol":"vless","port":443,"template":{"dest":"b.example.com"}}`)
	joined, _, err := st.EnsureSharedEndpoint(ctx, entryID, shared.ProtocolVLESS, 443, "profile-b", configB)
	if err != nil || joined.ID != endpoint.ID {
		t.Fatalf("join: id=%d err=%v, want endpoint %d", joined.ID, err, endpoint.ID)
	}
	realized := json.RawMessage(`{"port":443,"network":"tcp","public_key":"key","short_id":"short","server_name":"example.com"}`)
	if err := st.SetSharedEndpointActive(ctx, endpoint.ID, realized); err != nil {
		t.Fatal(err)
	}

	deploy := func(name string, config json.RawMessage) int64 {
		t.Helper()
		deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
			Name: name, ServiceServerID: exitID, ServiceProtocol: shared.ProtocolVLESS,
			ServiceConfig: config, EndpointID: endpoint.ID, ServiceUUID: "svc-" + name,
			TrafficMultiplierMilli: 1000,
			Hops: []store.InitialChainHop{
				{ServerID: entryID, Role: store.HopRoleEntry},
				{ServerID: exitID, Role: store.HopRoleExit},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PublishChainRevision(ctx, deployment.RevisionID, false); err != nil {
			t.Fatal(err)
		}
		return deployment.ChainID
	}
	chainA := deploy("JP共享A", configA)
	chainB := deploy("JP共享B", configB)

	userID, _ := st.InsertUser(ctx, "Bean", "global-user-uuid", "bean-token", nil)
	if _, _, err := st.SetUserChains(ctx, userID, []int64{chainA, chainB}); err != nil {
		t.Fatal(err)
	}

	result, err := New(st, nil, nil).PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	clash := string(result.Files["clash"])
	for _, want := range []string{"JP共享A", "JP共享B"} {
		if !strings.Contains(clash, want) {
			t.Fatalf("published clash snapshot missing %q:\n%s", want, clash)
		}
	}
	// 共享端点条目只渲染端点 realized 参数：链 B 自身的 dest（b.example.com）不得泄漏进订阅。
	if strings.Contains(clash, "b.example.com") {
		t.Fatalf("shared-endpoint entry must render endpoint params only, chain B config leaked:\n%s", clash)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", result.Warnings)
	}
}

// TestPublishUserRetainsDegradedChainWithRealizedEndpoint verifies that a
// published shared-entry chain marked degraded keeps emitting its realized
// subscription item across all formats and status/visibility/share-link views
// even while its shared endpoint transitions to applying or failed (provided it
// already has valid realized_config), and still respects server updates, chain
// deletion, and never-realized endpoint warnings.
func TestPublishUserRetainsDegradedChainWithRealizedEndpoint(t *testing.T) {
	ctx := context.Background()
	st, userID := setupChainFixture(t, true)
	assignments, err := st.UserChainAssignments(ctx, userID)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("assignments=%+v err=%v", assignments, err)
	}
	chainID := assignments[0].ChainID
	accessUUID := assignments[0].AccessUUID
	chain, err := st.ChainByID(ctx, chainID)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := st.PublishedChainRevision(ctx, chainID)
	if err != nil || len(rev.Snapshot.Hops) == 0 {
		t.Fatalf("published revision=%+v err=%v", rev, err)
	}
	entryServerID := rev.Snapshot.Hops[0].ServerID
	endpointID := chain.EndpointID
	user, err := st.UserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainStatus(ctx, chainID, store.ChainStatusDegraded, "跳 1（entry，server 1）离线"); err != nil {
		t.Fatal(err)
	}

	assertRetained := func(t *testing.T, srv *Server, wantAddr string) {
		t.Helper()
		result, err := srv.PublishUser(ctx, userID, "https://panel.example")
		if err != nil {
			t.Fatalf("PublishUser: %v", err)
		}
		if len(result.Warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", result.Warnings)
		}

		// 1. clash
		var clashDoc struct {
			Proxies []struct {
				Name        string `yaml:"name"`
				Server      string `yaml:"server"`
				Port        int    `yaml:"port"`
				UUID        string `yaml:"uuid"`
				RealityOpts *struct {
					PublicKey string `yaml:"public-key"`
				} `yaml:"reality-opts"`
			} `yaml:"proxies"`
		}
		if err := yaml.Unmarshal(result.Files["clash"], &clashDoc); err != nil {
			t.Fatalf("unmarshal clash: %v", err)
		}
		if len(clashDoc.Proxies) != 1 {
			t.Fatalf("clash proxies = %+v, want 1 proxy", clashDoc.Proxies)
		}
		p := clashDoc.Proxies[0]
		if p.Name != "JP直连Test" || p.Server != wantAddr || p.Port != 443 || p.UUID != accessUUID || p.RealityOpts == nil || p.RealityOpts.PublicKey != "key" {
			t.Fatalf("clash proxy = %+v, want JP直连Test @ %s:443 uuid=%s pbk=key", p, wantAddr, accessUUID)
		}

		// 2. singbox
		var sbDoc struct {
			Outbounds []sbOutbound `json:"outbounds"`
		}
		if err := json.Unmarshal(result.Files["singbox"], &sbDoc); err != nil {
			t.Fatalf("unmarshal singbox: %v", err)
		}
		foundSB := false
		for _, ob := range sbDoc.Outbounds {
			if ob.Tag == "JP直连Test" {
				foundSB = true
				if ob.Server != wantAddr || ob.ServerPort != 443 || ob.UUID != accessUUID {
					t.Fatalf("singbox outbound = %+v, want %s:443 uuid=%s", ob, wantAddr, accessUUID)
				}
			}
		}
		if !foundSB {
			t.Fatalf("singbox missing JP直连Test:\n%s", result.Files["singbox"])
		}

		// 3. quanx & quanx-config
		for _, format := range []string{"quanx", "quanx-config"} {
			body := string(result.Files[format])
			for _, want := range []string{"vless=" + wantAddr + ":443", "password=" + accessUUID, "reality-pubkey=key", "tag=JP直连Test"} {
				if !strings.Contains(body, want) {
					t.Fatalf("%s missing %q:\n%s", format, want, body)
				}
			}
		}

		// 4. links
		decodedBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(result.Files["links"])))
		if err != nil {
			t.Fatalf("decode links: %v", err)
		}
		decoded := string(decodedBytes)
		for _, want := range []string{"vless://" + accessUUID + "@" + wantAddr + ":443", "pbk=key", "#" + url.PathEscape("JP直连Test")} {
			if !strings.Contains(decoded, want) {
				t.Fatalf("links missing %q:\n%s", want, decoded)
			}
		}

		// 5. HandleSubInfo
		infoRec := httptest.NewRecorder()
		infoReq := httptest.NewRequest(http.MethodGet, "/api/sub/bean-token/info", nil)
		infoReq.SetPathValue("token", "bean-token")
		srv.HandleSubInfo(infoRec, infoReq)
		if infoRec.Code != http.StatusOK {
			t.Fatalf("HandleSubInfo status=%d body=%s", infoRec.Code, infoRec.Body.String())
		}
		var infoResp SubInfoResponse
		if err := json.Unmarshal(infoRec.Body.Bytes(), &infoResp); err != nil {
			t.Fatal(err)
		}
		if infoResp.NodesCount != 1 {
			t.Fatalf("info nodes_count = %d, want 1", infoResp.NodesCount)
		}

		// 6. HandleSubStatus
		statusRec := httptest.NewRecorder()
		statusReq := httptest.NewRequest(http.MethodGet, "/api/sub/bean-token/status", nil)
		statusReq.SetPathValue("token", "bean-token")
		srv.HandleSubStatus(statusRec, statusReq)
		if statusRec.Code != http.StatusOK {
			t.Fatalf("HandleSubStatus status=%d body=%s", statusRec.Code, statusRec.Body.String())
		}
		var statusResp SubLinkStatusResponse
		if err := json.Unmarshal(statusRec.Body.Bytes(), &statusResp); err != nil {
			t.Fatal(err)
		}
		if len(statusResp.Links) != 1 || statusResp.Links[0].Label != "JP直连Test" {
			t.Fatalf("status links = %+v, want [JP直连Test]", statusResp.Links)
		}

		// 7. SubscriptionVisibility
		visResp, err := srv.SubscriptionVisibility(httptest.NewRequest(http.MethodGet, "/api/sub/bean-token/visibility", nil), user)
		if err != nil {
			t.Fatalf("SubscriptionVisibility: %v", err)
		}
		if len(visResp.Links) != 1 || visResp.Links[0].Label != "JP直连Test" {
			t.Fatalf("visibility links = %+v, want [JP直连Test]", visResp.Links)
		}

		// 8. UserChainShareLink
		share, err := srv.UserChainShareLink(ctx, userID, chainID)
		if err != nil {
			t.Fatalf("UserChainShareLink: %v", err)
		}
		if share.Address != wantAddr || share.Port != 443 || !strings.Contains(share.Link, accessUUID) {
			t.Fatalf("share link = %+v, want %s:443 with %s", share, wantAddr, accessUUID)
		}
	}

	srv := New(st, nil, nil)

	t.Run("applying_already_realized", func(t *testing.T) {
		if err := st.SetSharedEndpointApplying(ctx, endpointID); err != nil {
			t.Fatal(err)
		}
		assertRetained(t, srv, "entry.example.com")
	})

	t.Run("failed_already_realized", func(t *testing.T) {
		if err := st.SetSharedEndpointFailed(ctx, endpointID, "re-apply failed"); err != nil {
			t.Fatal(err)
		}
		assertRetained(t, srv, "entry.example.com")
	})

	t.Run("never_realized_still_skipped", func(t *testing.T) {
		stUnrealized, uID := setupChainFixture(t, false)
		uAssignments, err := stUnrealized.UserChainAssignments(ctx, uID)
		if err != nil || len(uAssignments) != 1 {
			t.Fatalf("assignments=%+v err=%v", uAssignments, err)
		}
		uChain, err := stUnrealized.ChainByID(ctx, uAssignments[0].ChainID)
		if err != nil {
			t.Fatal(err)
		}
		srvUnrealized := New(stUnrealized, nil, nil)

		if err := stUnrealized.SetSharedEndpointApplying(ctx, uChain.EndpointID); err != nil {
			t.Fatal(err)
		}
		resApplying, err := srvUnrealized.PublishUser(ctx, uID, "https://panel.example")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(resApplying.Files["clash"]), "proxies: []") {
			t.Fatalf("expected empty proxies for unrealized applying endpoint:\n%s", resApplying.Files["clash"])
		}
		if joined := strings.Join(resApplying.Warnings, "\n"); !strings.Contains(joined, "JP直连Test") || !strings.Contains(joined, "共享入口部署中，尚未生效") {
			t.Fatalf("unexpected warnings for unrealized applying endpoint: %v", resApplying.Warnings)
		}

		if err := stUnrealized.SetSharedEndpointFailed(ctx, uChain.EndpointID, "bind error"); err != nil {
			t.Fatal(err)
		}
		resFailed, err := srvUnrealized.PublishUser(ctx, uID, "https://panel.example")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(resFailed.Files["clash"]), "proxies: []") {
			t.Fatalf("expected empty proxies for unrealized failed endpoint:\n%s", resFailed.Files["clash"])
		}
		if joined := strings.Join(resFailed.Warnings, "\n"); !strings.Contains(joined, "JP直连Test") || !strings.Contains(joined, "共享入口部署失败: bind error") {
			t.Fatalf("unexpected warnings for unrealized failed endpoint: %v", resFailed.Warnings)
		}
	})

	t.Run("server_setting_updated_and_chain_deleted", func(t *testing.T) {
		if err := st.SetSharedEndpointApplying(ctx, endpointID); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateServerAddresses(ctx, entryServerID, []string{"new-entry.example.com"}, "new-entry.example.com"); err != nil {
			t.Fatal(err)
		}
		assertRetained(t, srv, "new-entry.example.com")

		if err := st.DeleteChain(ctx, chainID); err != nil {
			t.Fatal(err)
		}
		result, err := srv.PublishUser(ctx, userID, "https://panel.example")
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Warnings) != 0 {
			t.Fatalf("unexpected warnings after chain delete: %v", result.Warnings)
		}
		if !strings.Contains(string(result.Files["clash"]), "proxies: []") {
			t.Fatalf("deleted chain remained in clash:\n%s", result.Files["clash"])
		}
		for _, format := range []string{"clash", "singbox", "quanx", "quanx-config"} {
			if strings.Contains(string(result.Files[format]), "JP直连Test") {
				t.Fatalf("deleted chain remained in %s:\n%s", format, result.Files[format])
			}
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(result.Files["links"])))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(decoded), "JP直连Test") || strings.Contains(string(decoded), url.PathEscape("JP直连Test")) {
			t.Fatalf("deleted chain remained in links:\n%s", decoded)
		}
	})
}

func TestPublishUserRetainsDegradedNonSharedChain(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	entryID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "entry", Address: "entry.example.com", BootstrapToken: "tok-entry", MachineType: store.MachineTypeDirect, CountryCode: "US"})
	exitID, _ := st.CreateServer(ctx, store.ServerDraft{Alias: "exit", Address: "exit.example.com", BootstrapToken: "tok-exit", MachineType: store.MachineTypeDirect, CountryCode: "JP"})
	config, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Network: shared.NetworkTCP, Template: json.RawMessage(`{}`)})
	nodeID, err := st.InsertNode(ctx, "NonShared-Degraded", exitID, shared.ProtocolVLESS, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	realized, _ := json.Marshal(shared.RealizedConfig{
		Port: 20001, Network: shared.NetworkTCP,
		PublicKey: "pub-nonshared", ShortID: "01", ServerName: "example.com",
	})
	if err := st.SetNodeActive(ctx, nodeID, realized); err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "NonShared-Degraded")
	if err != nil {
		t.Fatal(err)
	}
	entryHopID, err := st.InsertChainHop(ctx, chainID, 0, entryID, store.HopRoleEntry, 0, 10001, "")
	if err != nil {
		t.Fatal(err)
	}
	exitHopID, err := st.InsertChainHop(ctx, chainID, 1, exitID, store.HopRoleExit, nodeID, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainServiceNode(ctx, chainID, nodeID); err != nil {
		t.Fatal(err)
	}
	published, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "NonShared-Degraded", ServiceNodeID: nodeID, ServiceServerID: exitID,
		ServiceConfig: config, ServiceRealized: realized, TrafficMultiplierMilli: 1000,
		Hops: []store.ChainRevisionHop{
			{HopID: entryHopID, ServerID: entryID, Role: store.HopRoleEntry, Transport: "direct", ForwardPort: 10001},
			{HopID: exitHopID, ServerID: exitID, Role: store.HopRoleExit, ForwardPort: 20001},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, published.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainStatus(ctx, chainID, store.ChainStatusDegraded, "跳 1 离线"); err != nil {
		t.Fatal(err)
	}

	userUUID := "11111111-1111-1111-1111-111111111111"
	userID, err := st.InsertUser(ctx, "Alice", userUUID, "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeID}); err != nil {
		t.Fatal(err)
	}

	result, err := New(st, nil, nil).PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", result.Warnings)
	}
	for _, format := range []string{"clash", "singbox", "quanx", "quanx-config"} {
		body := string(result.Files[format])
		if !strings.Contains(body, "NonShared-Degraded") || !strings.Contains(body, "entry.example.com") {
			t.Fatalf("%s missing degraded non-shared chain:\n%s", format, body)
		}
	}
	if !strings.Contains(string(result.Files["clash"]), "port: 10001") {
		t.Fatalf("clash missing entry forward port 10001:\n%s", result.Files["clash"])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(result.Files["links"])))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(decoded), "vless://"+userUUID+"@entry.example.com:10001") {
		t.Fatalf("links missing degraded non-shared chain:\n%s", decoded)
	}
}
