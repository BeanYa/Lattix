package xray

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"lattix/shared"
)

// destCheckTimeout 是 dest 预检的单次超时（§6）。
const destCheckTimeout = 4 * time.Second

// fillTemplate 填充模板占位符（§7）并做 dest 预检（§6 步骤 2）。
// port 为调用方已决定的监听端口（ApplyNode 走 pickPort 占用探测；
// 链 piece/共享端点走 pickChainPort 幂等复用，§21.1）。
// 返回填充后的 inbound JSON 与提取出的实际生效值（apply_result 上报用）。
func (m *Manager) fillTemplate(port int, tag string, vc shared.VirtualConfig, userUUIDs []string, destCandidates []string, portCandidates []int) (json.RawMessage, *shared.RealizedConfig, error) {
	return m.fillTemplateWithClients(port, tag, vc, userUUIDs, nil, destCandidates, portCandidates)
}

// fillTemplateWithClients 同 fillTemplate，并追加设备专属凭据条目（ID 认证与
// email 统计身份分离）。旧入口保持 nil 兼容旧调用方。
func (m *Manager) fillTemplateWithClients(port int, tag string, vc shared.VirtualConfig, userUUIDs []string, deviceClients []shared.ClientCredential, destCandidates []string, portCandidates []int) (json.RawMessage, *shared.RealizedConfig, error) {
	t := string(vc.Template)
	// 仅 reality 协议模板含私钥占位符（ss/socks/http/dokodemo 无 Reality 密钥对）。
	pub := ""
	if strings.Contains(t, shared.PlaceholderRealityPrivateKey) {
		priv, p, err := m.x25519()
		if err != nil {
			return nil, nil, err
		}
		pub = p
		t = strings.ReplaceAll(t, shared.PlaceholderRealityPrivateKey, priv)
	}
	// VLESS Encryption：仅当模板含 decryption 占位符时执行 `xray vlessenc` 生成（§15），
	// decryption 填入模板，encryption（客户端字符串）随 realized 上报。
	encClient := ""
	if strings.Contains(t, shared.PlaceholderVLessDecryption) {
		dec, enc, err := m.vlessEnc(vc.Encryption)
		if err != nil {
			return nil, nil, err
		}
		// vision 拼接 Encryption 时客户端须用 1-RTT 模式（§15）。
		if vc.Flow != "" {
			fixed := strings.Replace(enc, ".0rtt.", ".1rtt.", 1)
			if fixed == enc {
				// xray vlessenc 输出格式变化会让替换静默失效，须显式失败而非产出不可用配置。
				return nil, nil, fmt.Errorf("vision+Encryption 需 1-RTT，但 vlessenc 输出中未找到 .0rtt. 标记（xray 输出格式可能已变化）: %s", enc)
			}
			enc = fixed
		}
		encClient = enc
		t = strings.ReplaceAll(t, shared.PlaceholderVLessDecryption, dec)
	}
	// TLS 证书占位符（仅 security=tls 模板含有）：按 CertMode 落地证书后以绝对路径替换；
	// 自签 pin（hex）随 realized 上报（订阅与隧道段 pinnedPeerCertSha256 用）。
	certPin := ""
	if strings.Contains(t, shared.PlaceholderTLSCertFile) {
		certFile, keyFile, pin, err := m.ensureTLSCertificate(tag, vc)
		if err != nil {
			return nil, nil, err
		}
		certPin = pin
		t = strings.ReplaceAll(t, shared.PlaceholderTLSCertFile, certFile)
		t = strings.ReplaceAll(t, shared.PlaceholderTLSKeyFile, keyFile)
	}

	// PORT/CLIENTS 约定为带引号的字符串占位符，连引号一起替换为 JSON 值；
	// 同时兜底未加引号的写法。dokodemo 模板不含 CLIENTS 占位符。
	t = strings.ReplaceAll(t, `"`+shared.PlaceholderPort+`"`, strconv.Itoa(port))
	t = strings.ReplaceAll(t, shared.PlaceholderPort, strconv.Itoa(port))
	t = strings.ReplaceAll(t, shared.PlaceholderTag, tag)
	if strings.Contains(t, shared.PlaceholderClients) {
		clients := make([]map[string]any, 0, len(userUUIDs)+len(deviceClients)+len(vc.StaticClients))
		for _, credential := range vc.StaticClients {
			if credential.ID == "" {
				continue
			}
			clients = append(clients, clientCredentialEntry(vc.Protocol, vc.Flow, vc.Method, credential))
		}
		for _, credential := range deviceClients {
			if credential.ID == "" || credential.Email == "" {
				continue
			}
			clients = append(clients, clientCredentialEntry(vc.Protocol, vc.Flow, vc.Method, credential))
		}
		for _, u := range userUUIDs {
			clients = append(clients, clientEntry(vc.Protocol, vc.Flow, vc.Method, u))
		}
		rawClients := make([]json.RawMessage, 0, len(clients))
		for _, entry := range clients {
			raw, marshalErr := json.Marshal(entry)
			if marshalErr != nil {
				return nil, nil, marshalErr
			}
			rawClients = append(rawClients, raw)
		}
		rawClients, _ = ensureDenyAccounts(vc.Protocol, rawClients)
		clientsJSON, err := json.Marshal(rawClients)
		if err != nil {
			return nil, nil, err
		}
		t = strings.ReplaceAll(t, `"`+shared.PlaceholderClients+`"`, string(clientsJSON))
		t = strings.ReplaceAll(t, shared.PlaceholderClients, string(clientsJSON))
	}

	// 填充后必须是合法 JSON。
	var tmpl map[string]json.RawMessage
	if err := json.Unmarshal([]byte(t), &tmpl); err != nil {
		return nil, nil, fmt.Errorf("模板填充后不是合法 JSON: %w", err)
	}
	// 26.7.11+ xray 在 realitySettings 缺省时默认 minClientVer=26.3.27，会拒绝版本
	// 声明较旧的客户端（mihomo/clash 等）；旧面板生成的模板缺该字段，填充时兜底注入。
	pinRealityMinClientVer(tmpl)
	// dest 预检：模板 dest 不可达时按白名单逐个尝试（§6 步骤 2）；非 reality 模板自动跳过。
	if err := ensureDestReachable(tmpl, destCandidates); err != nil {
		return nil, nil, err
	}

	// 提取实际生效值（§7 realized_config）：须在 dest 最终确定之后。
	final, err := json.Marshal(tmpl)
	if err != nil {
		return nil, nil, err
	}
	var probe struct {
		Port     int `json:"port"`
		Settings struct {
			Password string `json:"password"` // ss 2022-blake3 节点级 PSK
		} `json:"settings"`
		StreamSettings struct {
			Network         string `json:"network"`
			RealitySettings struct {
				ServerNames []string `json:"serverNames"`
				ShortIDs    []string `json:"shortIds"`
			} `json:"realitySettings"`
			TLSSettings struct {
				ServerName string `json:"serverName"`
			} `json:"tlsSettings"`
			GrpcSettings struct {
				ServiceName string `json:"serviceName"`
			} `json:"grpcSettings"`
			XHTTPSettings struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Host string `json:"host"`
			} `json:"xhttpSettings"`
			WsSettings struct {
				Path    string `json:"path"`
				Headers struct {
					Host string `json:"Host"`
				} `json:"headers"`
			} `json:"wsSettings"`
			HTTPUpgradeSettings struct {
				Path string `json:"path"`
				Host string `json:"host"`
			} `json:"httpupgradeSettings"`
		} `json:"streamSettings"`
	}
	if err := json.Unmarshal(final, &probe); err != nil {
		return nil, nil, err
	}
	if probe.Port == 0 {
		return nil, nil, fmt.Errorf("模板缺少端口（既无 %s 占位符也无固定 port）", shared.PlaceholderPort)
	}
	fingerprint := vc.Fingerprint
	if fingerprint == "" {
		fingerprint = shared.FingerprintChrome
	}
	realized := &shared.RealizedConfig{
		Port:         probe.Port,
		PublicKey:    pub,
		ShortID:      firstOrEmpty(probe.StreamSettings.RealitySettings.ShortIDs),
		ServerName:   firstOrEmpty(probe.StreamSettings.RealitySettings.ServerNames),
		Flow:         vc.Flow,
		Fingerprint:  fingerprint,
		Network:      probe.StreamSettings.Network,
		ServiceName:  probe.StreamSettings.GrpcSettings.ServiceName,
		Path:         probe.StreamSettings.XHTTPSettings.Path,
		Mode:         probe.StreamSettings.XHTTPSettings.Mode,
		Host:         probe.StreamSettings.XHTTPSettings.Host,
		Method:       vc.Method,
		PSK:          probe.Settings.Password,
		Encryption:   encClient,
		Security:     templateSecurity(tmpl),
		SNI:          probe.StreamSettings.TLSSettings.ServerName,
		CertSHA256:   certPin,
		ObfsPassword: vc.ObfsPassword,
		UpMbps:       vc.UpMbps,
		DownMbps:     vc.DownMbps,
		PortHop:      vc.PortHop,
	}
	// ws/httpupgrade 的 path/host 在各自子段（ws 的 host 在 headers.Host），
	// 与 xhttp 平铺字段不同源，按 network 分派覆盖。
	switch realized.Network {
	case shared.NetworkWS:
		realized.Path = probe.StreamSettings.WsSettings.Path
		realized.Host = probe.StreamSettings.WsSettings.Headers.Host
		realized.Mode = ""
	case shared.NetworkHTTPUpgrade:
		realized.Path = probe.StreamSettings.HTTPUpgradeSettings.Path
		realized.Host = probe.StreamSettings.HTTPUpgradeSettings.Host
		realized.Mode = ""
	}
	return json.RawMessage(final), realized, nil
}

// clientEntry 按协议构造一个用户条目（settings.clients 或 settings.accounts 数组元素，§8）。
// email 与 vless 的 RemoveUserOperation 匹配键一致；socks/http 的 accounts 以 user 为匹配键。
// clients 带 level: 0 以启用用户级流量统计（§13，policy levels["0"]）。
func clientEntry(protocol, flow, method, uuid string) map[string]any {
	return clientCredentialEntry(protocol, flow, method, shared.ClientCredential{ID: uuid, Email: uuid})
}

func clientCredentialEntry(protocol, flow, method string, credential shared.ClientCredential) map[string]any {
	email := credential.Email
	if email == "" {
		email = credential.ID
	}
	switch protocol {
	case shared.ProtocolVMess:
		return map[string]any{"id": credential.ID, "email": email, "level": 0} // 新版 xray 已移除 alterId
	case shared.ProtocolTrojan:
		return map[string]any{"password": credential.ID, "email": email, "level": 0}
	case shared.ProtocolHysteria2:
		// hy2 用户条目（settings.clients 元素）：auth 为确定性派生口令（订阅/入口终结 outbound 同源）。
		return map[string]any{"auth": shared.Hy2UserPassword(credential.ID), "email": email, "level": 0}
	case shared.ProtocolShadowsocks:
		if shared.Is2022Method(method) {
			// 2022-blake3 多用户：clients 不带 method，password 为定长 base64 密钥。
			return map[string]any{"password": shared.SSUserPassword(credential.ID, method), "email": email, "level": 0}
		}
		return map[string]any{"method": method, "password": credential.ID, "email": email, "level": 0}
	case shared.ProtocolSocks, shared.ProtocolHTTP:
		// Xray 的 socks/http accounts 只支持 user/pass：user 即统计身份（Email），
		// pass 为协议凭据（ID）。旧用户 UUID 条目两者相同，保持原行为。
		user := credential.Email
		if user == "" {
			user = credential.ID
		}
		return map[string]any{"user": user, "pass": credential.ID, "level": 0}
	default: // vless
		e := map[string]any{"id": credential.ID, "email": email, "level": 0}
		if flow != "" {
			e["flow"] = flow
		}
		return e
	}
}

// pinRealityMinClientVer 确保 Reality 模板显式声明 minClientVer=0：xray 26.7.11+
// 在字段缺省时默认要求客户端版本 ≥ 26.3.27，会拒绝版本声明较旧的客户端；显式 0
// 恢复不限版本行为。模板已含该字段时原样保留（尊重面板的显式设置）。
// 非 reality 模板（无 realitySettings）自动跳过。
func pinRealityMinClientVer(tmpl map[string]json.RawMessage) {
	ssRaw, ok := tmpl["streamSettings"]
	if !ok {
		return
	}
	var ss map[string]json.RawMessage
	if err := json.Unmarshal(ssRaw, &ss); err != nil {
		return
	}
	rsRaw, ok := ss["realitySettings"]
	if !ok {
		return
	}
	var rs map[string]json.RawMessage
	if err := json.Unmarshal(rsRaw, &rs); err != nil {
		return
	}
	if _, ok := rs["minClientVer"]; ok {
		return
	}
	rs["minClientVer"] = json.RawMessage(`"0"`)
	rsRaw, err := json.Marshal(rs)
	if err != nil {
		return
	}
	ss["realitySettings"] = rsRaw
	ssRaw, err = json.Marshal(ss)
	if err != nil {
		return
	}
	tmpl["streamSettings"] = ssRaw
}

// templateSecurity 从填充后的模板推导安全层：streamSettings 含 realitySettings → reality；
// 否则按 streamSettings.security 字段（tls → tls）；其余有 streamSettings → none；
// 无 streamSettings（ss/socks/http/dokodemo）→ ""。
func templateSecurity(tmpl map[string]json.RawMessage) string {
	ssRaw, ok := tmpl["streamSettings"]
	if !ok {
		return ""
	}
	var ss map[string]json.RawMessage
	if err := json.Unmarshal(ssRaw, &ss); err != nil {
		return ""
	}
	if _, ok := ss["realitySettings"]; ok {
		return shared.SecurityReality
	}
	var sec string
	if err := json.Unmarshal(ss["security"], &sec); err == nil && sec == shared.SecurityTLS {
		return shared.SecurityTLS
	}
	return shared.SecurityNone
}

// ensureDestReachable 检查模板 realitySettings.dest 的 TCP+TLS1.3 可达性：
// 可达则保留；不可达（或留空）则按白名单逐个尝试并改写 dest/serverNames；
// 全部失败返回 error。非 reality 模板（无 realitySettings）跳过，交由 xray -test 校验。
func ensureDestReachable(tmpl map[string]json.RawMessage, candidates []string) error {
	ssRaw, ok := tmpl["streamSettings"]
	if !ok {
		return nil
	}
	var ss map[string]json.RawMessage
	if err := json.Unmarshal(ssRaw, &ss); err != nil {
		return nil
	}
	rsRaw, ok := ss["realitySettings"]
	if !ok {
		return nil
	}
	var rs map[string]json.RawMessage
	if err := json.Unmarshal(rsRaw, &rs); err != nil {
		return nil
	}

	var dest string
	_ = json.Unmarshal(rs["dest"], &dest)
	var names []string
	_ = json.Unmarshal(rs["serverNames"], &names)

	sni := hostOf(dest)
	if len(names) > 0 && names[0] != "" {
		sni = names[0]
	}
	if dest != "" && destReachable(dest, sni) {
		return nil
	}
	for _, c := range candidates {
		if c == dest {
			continue
		}
		host := hostOf(c)
		if !destReachable(c, host) {
			continue
		}
		d, _ := json.Marshal(c)
		n, _ := json.Marshal([]string{host})
		rs["dest"] = d
		rs["serverNames"] = n
		rsRaw, _ := json.Marshal(rs)
		ss["realitySettings"] = rsRaw
		ssRaw, _ := json.Marshal(ss)
		tmpl["streamSettings"] = ssRaw
		log.Printf("xray: dest %q 不可达，fallback 到白名单候选 %q", dest, c)
		return nil
	}
	return fmt.Errorf("dest %q 不可达且白名单 %d 个候选全部失败", dest, len(candidates))
}

// destReachable 以 TCP+TLS1.3 握手探测 dest 可达性（Reality 借用证书的前提）。
// 包级变量：单元测试可桩（避免依赖外网）。
var destReachable = destReachableImpl

func destReachableImpl(dest, serverName string) bool {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: destCheckTimeout}, "tcp", dest, &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true, // 仅探测可达性，不校验证书链
		MinVersion:         tls.VersionTLS13,
	})
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// hostOf 取 "host:port" 的 host 部分。
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// pickPort 确定监听端口（§7）：指定则检查占用——端口已被 agent 自身受管
// xray 持有（出现在受管 config 的 inbound 中）视为可复用，直接采用，避免与
// 运行中的自身 xray 误判冲突（§21 端口复用：受管端口可复用）；其他服务占用
// 才报冲突。留空时若带 port_candidates（受限直连 NAT 机的段内候选，§21）
// 按序挑空闲，跳过被其他受管配置持有/外部服务占用的端口；候选全占用报错。
// tag 为本次 apply 将写入的 inbound tag：候选端口被同一 tag 的受管 inbound
// 持有（幂等重发，upsert 原地替换旧 inbound）视为可复用直接采用——否则单端口
// NAT 机上同节点配置变更/重试/重建会因旧 inbound 未清理而误报"候选全部被占用"。
func (m *Manager) pickPort(preferred int, candidates []int, tag string, layers string) (int, error) {
	held := m.managedPorts()
	if preferred != 0 {
		// 受限直连 NAT 机（载荷带段内候选）：手动指定端口必须落在候选段内（§21），
		// 先于占用探测/复用判定。
		if len(candidates) > 0 && !slices.Contains(candidates, preferred) {
			return 0, fmt.Errorf("端口 %d 不在可用端口段内", preferred)
		}
		if _, ok := held[preferred]; ok {
			return preferred, nil
		}
		if err := probePortFree(layers, preferred); err != nil {
			return 0, fmt.Errorf("端口 %d 被占用: %w", preferred, err)
		}
		return preferred, nil
	}
	blocked := 0
	for _, c := range candidates {
		if holder, ok := held[c]; ok {
			if tag != "" && holder == tag {
				return c, nil // 同配置件幂等重发：upsert 替换旧 inbound，端口可复用（§21）
			}
			blocked++ // 其他受管配置持有，不可作为自动候选（避免重复监听）
			continue
		}
		if err := probePortFree(layers, c); err != nil {
			continue
		}
		return c, nil
	}
	if len(candidates) > 0 {
		if blocked == len(candidates) {
			return 0, fmt.Errorf("候选端口全部被其他受管配置占用（%d 个）", blocked)
		}
		return 0, fmt.Errorf("候选端口全部被占用（%d 个）", len(candidates))
	}
	return pickRandomFreePort(layers)
}

// pickRandomFreePort 无候选时的 :0 兜底：TCP/UDP 是独立端口空间，
// OS 随机端口须指定层全部空闲（P2 修复：原只监听 tcp，ss/UDP 型协议可能撞上 UDP 占用）。
func pickRandomFreePort(layers string) (int, error) {
	for {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			return 0, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if err := probePortFree(layers, port); err == nil {
			return port, nil
		}
	}
}

// probePortFree 按传输层探测端口是否空闲（UDP/TCP 是独立端口空间，分层探测）。
func probePortFree(layers string, port int) error {
	if strings.Contains(layers, "tcp") {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return err
		}
		l.Close()
	}
	if strings.Contains(layers, "udp") {
		c, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
		if err != nil {
			return err
		}
		c.Close()
	}
	return nil
}

// managedPorts 返回当前受管 config 中全部 inbound 的 port→tag 映射
// （§21 端口复用判定的依据：被 agent 自身管理的 xray 实例持有的端口）。
func (m *Manager) managedPorts() map[int]string {
	out := map[int]string{}
	cur, err := m.loadConfig()
	if err != nil {
		return out
	}
	for _, raw := range cur.inbounds() {
		var p struct {
			Tag  string `json:"tag"`
			Port int    `json:"port"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Port != 0 {
			out[p.Port] = p.Tag
		}
	}
	return out
}

// vlessEnc 执行 `xray vlessenc` 生成 VLESS Encryption 的 decryption/encryption 对（§15）。
// auth 为 shared.VLessEncX25519 / VLessEncMLKEM768（默认），选择对应认证方式的一对；
// decryption 为服务端私钥侧（不出服务器），encryption 为客户端订阅字符串。
func (m *Manager) vlessEnc(auth string) (dec, enc string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, m.bin, "vlessenc").CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("xray vlessenc 执行失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	want := "Authentication: ML-KEM-768"
	if auth == shared.VLessEncX25519 {
		want = "Authentication: X25519"
	}
	section := ""
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Authentication:") {
			section = line
			continue
		}
		if !strings.HasPrefix(section, want) {
			continue
		}
		if strings.HasPrefix(line, `"decryption":`) {
			dec = jsonStringValue(line)
		}
		if strings.HasPrefix(line, `"encryption":`) {
			enc = jsonStringValue(line)
		}
	}
	if dec == "" || enc == "" {
		return "", "", fmt.Errorf("无法解析 xray vlessenc 输出（%s 认证）: %s", auth, strings.TrimSpace(string(out)))
	}
	return dec, enc, nil
}

// jsonStringValue 提取 `"key": "value"` 行中的 value。
func jsonStringValue(line string) string {
	parts := strings.Split(line, `"`)
	if len(parts) < 4 {
		return ""
	}
	return parts[3]
}

// x25519 执行 `xray x25519` 生成 Reality 密钥对（§7：私钥不出服务器）。// 兼容新旧输出格式（Private key/Public key 与 PrivateKey/Password）。
func (m *Manager) x25519() (priv, pub string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, m.bin, "x25519").CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("xray x25519 执行失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		// 归一化键名后按前缀匹配：兼容 "Private key:"、"PrivateKey:"、
		// "Public key:"、"PublicKey:"、"Password:"、"Password (PublicKey):"。
		nk := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(k), " ", ""))
		switch {
		case strings.HasPrefix(nk, "privatekey"):
			priv = strings.TrimSpace(v)
		case strings.HasPrefix(nk, "publickey"), strings.HasPrefix(nk, "password"):
			pub = strings.TrimSpace(v)
		}
	}
	if priv == "" || pub == "" {
		return "", "", fmt.Errorf("无法解析 xray x25519 输出: %s", strings.TrimSpace(string(out)))
	}
	return priv, pub, nil
}

func firstOrEmpty(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}
