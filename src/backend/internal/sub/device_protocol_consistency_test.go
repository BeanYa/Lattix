package sub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestDeviceSubscriptionProtocolCredentialConsistency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "edge", Address: "edge.example.com", BootstrapToken: "tok", MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerCapabilities(ctx, serverID, shared.CapabilityDeviceCredentialsV1); err != nil {
		t.Fatal(err)
	}
	type protoSpec struct {
		protocol string
		method   string
		port     int
	}
	specs := []protoSpec{
		{shared.ProtocolVLESS, "", 11001},
		{shared.ProtocolVMess, "", 11002},
		{shared.ProtocolTrojan, "", 11003},
		{shared.ProtocolShadowsocks, "aes-256-gcm", 11004},
		{shared.ProtocolSocks, "", 11005},
		{shared.ProtocolHTTP, "", 11006},
		{shared.ProtocolHysteria2, "", 11007},
	}
	nodeIDs := make([]int64, 0, len(specs))
	nodeNames := map[string]string{}
	for _, spec := range specs {
		name := "node-" + spec.protocol
		vc := shared.VirtualConfig{Protocol: spec.protocol, Method: spec.method, Network: shared.NetworkTCP}
		vcJSON, _ := json.Marshal(vc)
		nodeID, err := st.InsertNode(ctx, name, serverID, spec.protocol, nil, vcJSON)
		if err != nil {
			t.Fatal(err)
		}
		rc := shared.RealizedConfig{Port: spec.port, Network: shared.NetworkTCP, Method: spec.method, SNI: "edge.example.com"}
		rcJSON, _ := json.Marshal(rc)
		if err := st.SetNodeActive(ctx, nodeID, rcJSON); err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, nodeID)
		nodeNames[spec.protocol] = name
	}
	userUUID := "11111111-1111-1111-1111-111111111111"
	userID, err := st.InsertUser(ctx, "alice", userUUID, "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, nodeIDs); err != nil {
		t.Fatal(err)
	}
	device, err := st.CreateUserDevice(ctx, userID, "手机")
	if err != nil {
		t.Fatal(err)
	}
	server := New(st, nil, nil)
	result, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("publish warnings: %v", result.Warnings)
	}
	// 服务器侧：每个节点 accounts/clients 的设备统计身份必须与协议可承载形式一致。
	expected := map[string]shared.ClientCredential{}
	for i, spec := range specs {
		creds, err := st.CatalogNodeDeviceClients(ctx, nodeIDs[i], time.Now())
		if err != nil || len(creds) != 1 {
			t.Fatalf("%s clients=%+v err=%v", spec.protocol, creds, err)
		}
		wantID := store.NodeDeviceCredential(*device, nodeIDs[i])
		wantEmail := shared.FormatDeviceIdentityForProtocol(spec.protocol, device.PublicID, 0)
		if creds[0].ID != wantID || creds[0].Email != wantEmail {
			t.Fatalf("%s catalog credential=%+v want id=%s email=%s", spec.protocol, creds[0], wantID, wantEmail)
		}
		if spec.protocol == shared.ProtocolSocks || spec.protocol == shared.ProtocolHTTP {
			if strings.Contains(creds[0].Email, ":") {
				t.Fatalf("%s device identity %q must not contain colon", spec.protocol, creds[0].Email)
			}
			if creds[0].Email == creds[0].ID {
				t.Fatalf("%s statistics identity must not reuse credential password", spec.protocol)
			}
		}
		expected[spec.protocol] = creds[0]
	}

	clashFile, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	var clashDoc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(clashFile.Content, &clashDoc); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, proxy := range clashDoc.Proxies {
		if name, _ := proxy["name"].(string); name != "" {
			byName[name] = proxy
		}
	}
	sbFile, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "singbox")
	if err != nil {
		t.Fatal(err)
	}
	var sbDoc struct {
		Outbounds []map[string]any `json:"outbounds"`
	}
	if err := json.Unmarshal(sbFile.Content, &sbDoc); err != nil {
		t.Fatal(err)
	}
	sbByName := map[string]map[string]any{}
	for _, ob := range sbDoc.Outbounds {
		if tag, _ := ob["tag"].(string); tag != "" {
			sbByName[tag] = ob
		}
	}
	linksFile, err := st.PublishedDeviceSubscriptionFile(ctx, device.ID, "links")
	if err != nil {
		t.Fatal(err)
	}
	decodedLinks, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(linksFile.Content)))
	if err != nil {
		t.Fatal(err)
	}
	linkByName := map[string]string{}
	for _, line := range strings.Split(string(decodedLinks), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "vmess://") {
			payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "vmess://"))
			if err == nil {
				var fields map[string]string
				if json.Unmarshal(payload, &fields) == nil && fields["ps"] != "" {
					linkByName[fields["ps"]] = line
				}
			}
			continue
		}
		if idx := strings.Index(line, "#"); idx >= 0 {
			if frag, err := url.PathUnescape(line[idx+1:]); err == nil {
				linkByName[frag] = line
			}
		}
	}
	for _, spec := range specs {
		name := nodeNames[spec.protocol]
		cred := expected[spec.protocol]
		clash, ok := byName[name]
		if !ok {
			t.Fatalf("clash missing %s", name)
		}
		sb, ok := sbByName[name]
		if !ok {
			t.Fatalf("singbox missing %s", name)
		}
		link, ok := linkByName[name]
		if !ok {
			t.Fatalf("links missing %s", name)
		}
		switch spec.protocol {
		case shared.ProtocolSocks, shared.ProtocolHTTP:
			if clash["username"] != cred.Email || clash["password"] != cred.ID {
				t.Fatalf("%s clash auth=%v/%v want %s/%s", spec.protocol, clash["username"], clash["password"], cred.Email, cred.ID)
			}
			if sb["username"] != cred.Email || sb["password"] != cred.ID {
				t.Fatalf("%s singbox auth=%v/%v want %s/%s", spec.protocol, sb["username"], sb["password"], cred.Email, cred.ID)
			}
			parsed, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			username := parsed.User.Username()
			password, _ := parsed.User.Password()
			if username != cred.Email || password != cred.ID {
				t.Fatalf("%s link auth=%q/%q want %q/%q", spec.protocol, username, password, cred.Email, cred.ID)
			}
			if strings.Contains(username, ":") {
				t.Fatalf("%s link username contains colon: %q", spec.protocol, username)
			}
		case shared.ProtocolVLESS, shared.ProtocolVMess:
			if clash["uuid"] != cred.ID || sb["uuid"] != cred.ID {
				t.Fatalf("%s credential mismatch clash=%v sb=%v want %s", spec.protocol, clash["uuid"], sb["uuid"], cred.ID)
			}
			if spec.protocol == shared.ProtocolVLESS {
				parsed, err := url.Parse(link)
				if err != nil || parsed.User.Username() != cred.ID {
					t.Fatalf("vless link credential mismatch: %v %v", link, err)
				}
			} else {
				payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]string
				if err := json.Unmarshal(payload, &fields); err != nil || fields["id"] != cred.ID {
					t.Fatalf("vmess link id mismatch: %v %s", err, fields["id"])
				}
			}
		case shared.ProtocolTrojan:
			if clash["password"] != cred.ID || sb["password"] != cred.ID {
				t.Fatalf("trojan credential mismatch clash=%v sb=%v want %s", clash["password"], sb["password"], cred.ID)
			}
			parsed, _ := url.Parse(link)
			if parsed.User.Username() != cred.ID {
				t.Fatalf("trojan link credential mismatch: %s", link)
			}
		case shared.ProtocolShadowsocks:
			wantPass := shared.SSUserPassword(cred.ID, spec.method)
			if clash["password"] != wantPass || sb["password"] != wantPass {
				t.Fatalf("ss credential mismatch clash=%v sb=%v want %s", clash["password"], sb["password"], wantPass)
			}
			parsed, _ := url.Parse(link)
			rawUserinfo, err := base64.RawURLEncoding.DecodeString(parsed.User.Username())
			if err != nil || string(rawUserinfo) != spec.method+":"+wantPass {
				t.Fatalf("ss link credential mismatch: %s raw=%q err=%v", link, rawUserinfo, err)
			}
		case shared.ProtocolHysteria2:
			wantPass := shared.Hy2UserPassword(cred.ID)
			if clash["password"] != wantPass || sb["password"] != wantPass {
				t.Fatalf("hy2 credential mismatch clash=%v sb=%v want %s", clash["password"], sb["password"], wantPass)
			}
			parsed, _ := url.Parse(link)
			if parsed.User.Username() != wantPass {
				t.Fatalf("hy2 link credential mismatch: %s", link)
			}
		default:
			t.Fatalf("unexpected protocol %s", spec.protocol)
		}
	}
	// 主订阅仍使用旧用户 UUID（socks/http username=password=uuid），且不泄漏设备凭据。
	legacyClash := string(result.Files["clash"])
	var legacyDoc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(legacyClash), &legacyDoc); err != nil {
		t.Fatal(err)
	}
	foundLegacySocks := false
	for _, proxy := range legacyDoc.Proxies {
		if proxy["name"] == nodeNames[shared.ProtocolSocks] {
			foundLegacySocks = true
			if proxy["username"] != userUUID || proxy["password"] != userUUID {
				t.Fatalf("legacy socks auth=%v/%v want uuid/uuid", proxy["username"], proxy["password"])
			}
		}
		if proxy["name"] == nodeNames[shared.ProtocolHTTP] {
			if proxy["username"] != userUUID || proxy["password"] != userUUID {
				t.Fatalf("legacy http auth=%v/%v want uuid/uuid", proxy["username"], proxy["password"])
			}
		}
	}
	if !foundLegacySocks {
		t.Fatal("legacy socks proxy missing")
	}
	legacyLinks, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(result.Files["links"])))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(legacyLinks), "socks://") || !strings.Contains(string(legacyLinks), "http://") {
		t.Fatalf("legacy links missing socks/http: %s", legacyLinks)
	}
	for _, spec := range specs {
		if strings.Contains(legacyClash, expected[spec.protocol].ID) {
			t.Fatalf("legacy subscription leaked device credential for %s", spec.protocol)
		}
	}
}

func TestDeviceChainIdentityProtocolFormatConsistency(t *testing.T) {
	device := store.UserDevice{PublicID: "0123456789abcdef01234567", Secret: "chain-device-secret"}
	credentialID := store.ChainDeviceCredential(device, 42)
	if credentialID == "" {
		t.Fatal("missing chain credential")
	}
	protocols := []string{
		shared.ProtocolVLESS, shared.ProtocolVMess, shared.ProtocolTrojan, shared.ProtocolShadowsocks,
		shared.ProtocolSocks, shared.ProtocolHTTP, shared.ProtocolHysteria2,
	}
	for _, protocol := range protocols {
		identity := shared.FormatDeviceIdentityForProtocol(protocol, device.PublicID, 42)
		parsed, ok := shared.ParseDeviceIdentity(identity)
		if !ok || parsed.PublicID != device.PublicID || parsed.ChainID != 42 {
			t.Fatalf("%s chain identity %q parse=%+v ok=%v", protocol, identity, parsed, ok)
		}
		if credentialID == identity {
			t.Fatalf("%s chain identity must not reuse credential password", protocol)
		}
		if protocol == shared.ProtocolSocks || protocol == shared.ProtocolHTTP {
			if strings.Contains(identity, ":") || !strings.HasPrefix(identity, "device_") {
				t.Fatalf("%s chain identity must be colon-free safe form: %q", protocol, identity)
			}
		}
		n := store.Node{ID: 3, Name: "chain-" + protocol, Protocol: protocol, ServerAddress: "entry.example.com"}
		rc := shared.RealizedConfig{Port: 443, Network: shared.NetworkTCP, Method: "aes-256-gcm"}
		proxy, err := buildProxyWithIdentity(n, rc, credentialID, identity)
		if err != nil {
			t.Fatalf("%s clash proxy: %v", protocol, err)
		}
		outbound, err := buildSbOutboundWithIdentity(n, rc, credentialID, identity)
		if err != nil {
			t.Fatalf("%s singbox: %v", protocol, err)
		}
		link, ok := buildShareLinkWithIdentity(n, rc, credentialID, identity)
		if !ok {
			t.Fatalf("%s missing share link", protocol)
		}
		switch protocol {
		case shared.ProtocolSocks, shared.ProtocolHTTP:
			if proxy.Username != identity || proxy.Password != credentialID {
				t.Fatalf("%s clash chain auth=%q/%q want %q/%q", protocol, proxy.Username, proxy.Password, identity, credentialID)
			}
			if outbound.Username != identity || outbound.Password != credentialID {
				t.Fatalf("%s singbox chain auth=%q/%q want %q/%q", protocol, outbound.Username, outbound.Password, identity, credentialID)
			}
			u, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			pw, _ := u.User.Password()
			if u.User.Username() != identity || pw != credentialID {
				t.Fatalf("%s chain link auth=%q/%q want %q/%q", protocol, u.User.Username(), pw, identity, credentialID)
			}
		case shared.ProtocolVLESS:
			if proxy.UUID != credentialID || outbound.UUID != credentialID {
				t.Fatalf("vless chain credential mismatch")
			}
			u, _ := url.Parse(link)
			if u.User.Username() != credentialID {
				t.Fatalf("vless chain link credential mismatch")
			}
		case shared.ProtocolVMess:
			if proxy.UUID != credentialID || outbound.UUID != credentialID {
				t.Fatalf("vmess chain credential mismatch")
			}
		case shared.ProtocolTrojan:
			if proxy.Password != credentialID || outbound.Password != credentialID {
				t.Fatalf("trojan chain credential mismatch")
			}
		case shared.ProtocolShadowsocks:
			want := shared.SSUserPassword(credentialID, "aes-256-gcm")
			if proxy.Password != want || outbound.Password != want {
				t.Fatalf("ss chain credential mismatch")
			}
		case shared.ProtocolHysteria2:
			want := shared.Hy2UserPassword(credentialID)
			if proxy.Password != want || outbound.Password != want {
				t.Fatalf("hy2 chain credential mismatch")
			}
		}
	}
}
