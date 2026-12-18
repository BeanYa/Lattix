package sub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// buildShareLink 按协议构造分享链接；不支持的协议返回 false。
func buildShareLink(n store.Node, rc shared.RealizedConfig, uuid string) (string, bool) {
	return buildShareLinkWithIdentity(n, rc, uuid, uuid)
}

// buildShareLinkWithIdentity 支持 SOCKS/HTTP 的独立协议用户名（安全统计身份）
// 与密码（凭据 ID）；其他协议只使用 credentialID。
func buildShareLinkWithIdentity(n store.Node, rc shared.RealizedConfig, credentialID, identity string) (string, bool) {
	if rc.Port == 0 {
		return "", false
	}
	if rc.Network == "" {
		rc.Network = shared.NetworkTCP
	}
	if rc.Fingerprint == "" {
		rc.Fingerprint = shared.FingerprintChrome
	}
	name := shareName(n, rc)
	addr := shared.HostPort(n.ServerAddress, rc.Port) // IPv6 字面量自动加 []（§9）
	switch n.Protocol {
	case shared.ProtocolVLESS:
		q := url.Values{}
		q.Set("type", rc.Network)
		security := rc.EffectiveSecurity()
		q.Set("security", security)
		switch security {
		case shared.SecurityReality:
			q.Set("pbk", rc.PublicKey)
			q.Set("sid", rc.ShortID)
			q.Set("sni", rc.ServerName)
			q.Set("fp", rc.Fingerprint)
		case shared.SecurityTLS:
			q.Set("sni", rc.SNI)
			q.Set("fp", rc.Fingerprint)
			if rc.CertSHA256 != "" {
				// 自签：URI 无 pin 表达，回退 allowInsecure（§3.4 开箱即用）。
				q.Set("allowInsecure", "1")
			}
		}
		if rc.Flow != "" {
			q.Set("flow", rc.Flow)
		}
		if rc.Encryption != "" {
			q.Set("encryption", rc.Encryption)
		} else {
			q.Set("encryption", "none") // 新版客户端要求显式声明
		}
		setTransportQuery(q, rc)
		return fmt.Sprintf("vless://%s@%s?%s#%s", credentialID, addr, q.Encode(), name), true
	case shared.ProtocolTrojan:
		q := url.Values{}
		q.Set("type", rc.Network)
		security := rc.EffectiveSecurity()
		q.Set("security", security)
		if security == shared.SecurityReality {
			q.Set("pbk", rc.PublicKey)
			q.Set("sid", rc.ShortID)
			q.Set("sni", rc.ServerName)
			q.Set("fp", rc.Fingerprint)
		} else {
			// tls（矩阵不允许 trojan×none）：sni=SNI；自签回退 allowInsecure。
			q.Set("sni", rc.SNI)
			q.Set("fp", rc.Fingerprint)
			if rc.CertSHA256 != "" {
				q.Set("allowInsecure", "1")
			}
		}
		setTransportQuery(q, rc)
		return fmt.Sprintf("trojan://%s@%s?%s#%s", credentialID, addr, q.Encode(), name), true
	case shared.ProtocolVMess:
		// vmess 分享为 base64(JSON)；空值的 sni/fp/pbk/sid 键按 v2rayN 惯例省略（P2 遗留清理）。
		port := fmt.Sprintf("%d", rc.Port)
		fields := map[string]string{
			"v": "2", "ps": name, "add": n.ServerAddress, "port": port,
			"id": credentialID, "aid": "0", "scy": vmessCipher(n.ConfigTemplate),
			"net": rc.Network, "type": "none",
			"host": rc.Host, "path": rc.Path,
			"tls": vmessTLS(rc),
		}
		if rc.EffectiveSecurity() == shared.SecurityReality {
			fields["sni"] = rc.ServerName
			fields["fp"] = rc.Fingerprint
			fields["pbk"] = rc.PublicKey
			fields["sid"] = rc.ShortID
		}
		if rc.EffectiveSecurity() == shared.SecurityTLS {
			fields["sni"] = rc.SNI
			fields["fp"] = rc.Fingerprint
		}
		j, _ := json.Marshal(fields)
		return "vmess://" + base64.StdEncoding.EncodeToString(j), true
	case shared.ProtocolShadowsocks:
		password := shared.SSUserPassword(credentialID, rc.Method)
		if shared.Is2022Method(rc.Method) {
			password = rc.PSK + ":" + password // 2022-blake3 多用户："节点PSK:用户密钥"
		}
		// SIP002：ss://base64(method:password)@host:port#name
		userinfo := base64.RawURLEncoding.EncodeToString([]byte(rc.Method + ":" + password))
		return fmt.Sprintf("ss://%s@%s#%s", userinfo, addr, name), true
	case shared.ProtocolSocks:
		userinfo := url.UserPassword(identity, credentialID).String()
		return fmt.Sprintf("socks://%s@%s#%s", userinfo, addr, name), true
	case shared.ProtocolHTTP:
		userinfo := url.UserPassword(identity, credentialID).String()
		return fmt.Sprintf("http://%s@%s#%s", userinfo, addr, name), true
	case shared.ProtocolHysteria2:
		// hysteria2://password@host:port?params#name；口令 = Hy2UserPassword(credentialID)。
		// 端口跳跃段以 mport 表达（v2rayN/NekoBox 惯例；主端口 = 段起点由链订阅组装保证）。
		// 自签：URI 无 pin 表达，回退 insecure=1（§3.4 开箱即用）；ACME 按普通 TLS。
		q := url.Values{}
		q.Set("sni", rc.SNI)
		if rc.CertSHA256 != "" {
			q.Set("insecure", "1")
		}
		if rc.ObfsPassword != "" {
			q.Set("obfs", "salamander")
			q.Set("obfs-password", rc.ObfsPassword)
		}
		if rc.UpMbps > 0 {
			q.Set("upmbps", fmt.Sprintf("%d", rc.UpMbps))
		}
		if rc.DownMbps > 0 {
			q.Set("downmbps", fmt.Sprintf("%d", rc.DownMbps))
		}
		if rc.PortHop != "" {
			q.Set("mport", rc.PortHop)
		}
		return fmt.Sprintf("hysteria2://%s@%s?%s#%s",
			url.QueryEscape(shared.Hy2UserPassword(credentialID)), addr, q.Encode(), name), true
	}
	return "", false
}

// setTransportQuery 写入 grpc/xhttp/ws/httpupgrade 的传输参数。
func setTransportQuery(q url.Values, rc shared.RealizedConfig) {
	switch rc.Network {
	case shared.NetworkGRPC:
		q.Set("serviceName", rc.ServiceName)
	case shared.NetworkXHTTP:
		q.Set("path", rc.Path)
		q.Set("mode", rc.Mode)
		if rc.Host != "" {
			q.Set("host", rc.Host)
		}
	case shared.NetworkWS, shared.NetworkHTTPUpgrade:
		q.Set("path", rc.Path)
		if rc.Host != "" {
			q.Set("host", rc.Host)
		}
	}
}

// vmessTLS 是 vmess 分享 JSON 的 tls 字段：reality/tls 原样，无安全层 → 空串。
func vmessTLS(rc shared.RealizedConfig) string {
	switch rc.EffectiveSecurity() {
	case shared.SecurityReality:
		return "reality"
	case shared.SecurityTLS:
		return "tls"
	}
	return ""
}

// shareName 是分享链接的节点名（URL fragment 编码）。
func shareName(n store.Node, rc shared.RealizedConfig) string {
	return url.PathEscape(nodeName(n, rc))
}
