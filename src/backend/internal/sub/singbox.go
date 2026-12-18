package sub

import (
	"fmt"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// sing-box 远程配置结构（预留协议扩展分支，首版 VLESS+Reality）。

type sbTLSReality struct {
	Enabled   bool   `json:"enabled"`
	PublicKey string `json:"public_key"`
	ShortID   string `json:"short_id,omitempty"`
}

type sbUTLS struct {
	Enabled     bool   `json:"enabled"`
	Fingerprint string `json:"fingerprint"`
}

type sbTLS struct {
	Enabled    bool          `json:"enabled"`
	ServerName string        `json:"server_name,omitempty"`
	Insecure   bool          `json:"insecure,omitempty"` // 自签回退（sing-box 无 cert pin 表达，§3.4）
	Reality    *sbTLSReality `json:"reality,omitempty"`
	UTLS       *sbUTLS       `json:"utls,omitempty"`
}

type sbTransport struct {
	Type        string            `json:"type"`
	ServiceName string            `json:"service_name,omitempty"` // grpc
	Path        string            `json:"path,omitempty"`         // xhttp/ws/httpupgrade
	Mode        string            `json:"mode,omitempty"`         // xhttp
	Host        string            `json:"host,omitempty"`         // xhttp/httpupgrade
	Headers     map[string]string `json:"headers,omitempty"`      // ws
}

type sbOutbound struct {
	Type        string       `json:"type"`
	Tag         string       `json:"tag"`
	Server      string       `json:"server,omitempty"`
	ServerPort  int          `json:"server_port,omitempty"`
	UUID        string       `json:"uuid,omitempty"`
	Flow        string       `json:"flow,omitempty"`
	Encryption  string       `json:"encryption,omitempty"`
	Security    string       `json:"security,omitempty"` // vmess 客户端 cipher
	Username    string       `json:"username,omitempty"` // socks / http
	Password    string       `json:"password,omitempty"`
	Method      string       `json:"method,omitempty"`       // shadowsocks
	Obfs        *sbHy2Obfs   `json:"obfs,omitempty"`         // hysteria2 salamander
	ServerPorts []string     `json:"server_ports,omitempty"` // hysteria2 端口段
	UpMbps      int          `json:"up_mbps,omitempty"`      // hysteria2
	DownMbps    int          `json:"down_mbps,omitempty"`    // hysteria2
	TLS         *sbTLS       `json:"tls,omitempty"`
	Transport   *sbTransport `json:"transport,omitempty"`
	Outbounds   []string     `json:"outbounds,omitempty"` // selector
}

// sbHy2Obfs 是 sing-box hysteria2 的 salamander 混淆段。
type sbHy2Obfs struct {
	Type     string `json:"type"`
	Password string `json:"password"`
}

// buildSbOutbound 按协议构造 sing-box outbound；预留协议分支。
func buildSbOutbound(n store.Node, rc shared.RealizedConfig, uuid string) (sbOutbound, error) {
	return buildSbOutboundWithIdentity(n, rc, uuid, uuid)
}

// buildSbOutboundWithIdentity 支持 SOCKS/HTTP 独立 username（统计身份）与
// password（凭据 ID），其余协议仅使用 credentialID。
func buildSbOutboundWithIdentity(n store.Node, rc shared.RealizedConfig, credentialID, identity string) (sbOutbound, error) {
	if rc.Port == 0 {
		return sbOutbound{}, fmt.Errorf("节点 %d 缺少生效端口", n.ID)
	}
	if rc.Network == "" {
		rc.Network = shared.NetworkTCP
	}
	if rc.Fingerprint == "" {
		rc.Fingerprint = shared.FingerprintChrome
	}
	name := nodeName(n, rc)

	ob := sbOutbound{
		Tag:        name,
		Server:     n.ServerAddress,
		ServerPort: rc.Port,
	}

	switch n.Protocol {
	case shared.ProtocolVLESS:
		ob.Type = "vless"
		ob.UUID = credentialID
		ob.Flow = rc.Flow
		if rc.Encryption != "" {
			ob.Encryption = rc.Encryption
		} else {
			ob.Encryption = "none"
		}
		ob.TLS = buildSbTLS(rc)
		ob.Transport = buildSbTransport(rc)
	case shared.ProtocolTrojan:
		ob.Type = "trojan"
		ob.Password = credentialID
		ob.TLS = buildSbTLS(rc)
		ob.Transport = buildSbTransport(rc)
	case shared.ProtocolVMess:
		ob.Type = "vmess"
		ob.UUID = credentialID
		ob.Security = vmessCipher(n.ConfigTemplate)
		ob.TLS = buildSbTLS(rc)
		ob.Transport = buildSbTransport(rc)
	case shared.ProtocolShadowsocks:
		ob.Type = "shadowsocks"
		ob.Method = rc.Method
		if shared.Is2022Method(rc.Method) {
			ob.Password = rc.PSK + ":" + shared.SSUserPassword(credentialID, rc.Method)
		} else {
			ob.Password = shared.SSUserPassword(credentialID, rc.Method)
		}
	case shared.ProtocolSocks:
		// xray 侧 socks 入站 auth=password，账号即用户 UUID；sing-box socks 缺省 version=5。
		ob.Type = "socks"
		ob.Username = identity
		ob.Password = credentialID
	case shared.ProtocolHTTP:
		ob.Type = "http"
		ob.Username = identity
		ob.Password = credentialID
	case shared.ProtocolHysteria2:
		ob.Type = "hysteria2"
		ob.Password = shared.Hy2UserPassword(credentialID)
		ob.TLS = &sbTLS{
			Enabled:    true,
			ServerName: rc.SNI,
			Insecure:   rc.CertSHA256 != "", // 自签：sing-box 无 pin 表达，回退 insecure（§3.4）
		}
		if rc.ObfsPassword != "" {
			ob.Obfs = &sbHy2Obfs{Type: "salamander", Password: rc.ObfsPassword}
		}
		if rc.PortHop != "" {
			ob.ServerPorts = []string{rc.PortHop}
		}
		ob.UpMbps = rc.UpMbps
		ob.DownMbps = rc.DownMbps
	default:
		return sbOutbound{}, fmt.Errorf("sing-box 不支持协议: %s", n.Protocol)
	}
	return ob, nil
}

// buildSbTLS 构造 sing-box TLS 配置：reality / 普通 tls 两个变体；security=none 返回 nil。
// 普通 tls：server_name=SNI + uTLS；自签（CertSHA256 非空）回退 insecure（无 pin 表达），
// ACME 走系统根验证。
func buildSbTLS(rc shared.RealizedConfig) *sbTLS {
	switch rc.EffectiveSecurity() {
	case shared.SecurityReality:
		return &sbTLS{
			Enabled:    true,
			ServerName: rc.ServerName,
			Reality: &sbTLSReality{
				Enabled:   true,
				PublicKey: rc.PublicKey,
				ShortID:   rc.ShortID,
			},
			UTLS: &sbUTLS{
				Enabled:     true,
				Fingerprint: rc.Fingerprint,
			},
		}
	case shared.SecurityTLS:
		return &sbTLS{
			Enabled:    true,
			ServerName: rc.SNI,
			Insecure:   rc.CertSHA256 != "",
			UTLS: &sbUTLS{
				Enabled:     true,
				Fingerprint: rc.Fingerprint,
			},
		}
	}
	return nil
}

func buildSbTransport(rc shared.RealizedConfig) *sbTransport {
	switch rc.Network {
	case shared.NetworkGRPC:
		return &sbTransport{Type: "grpc", ServiceName: rc.ServiceName}
	case shared.NetworkXHTTP:
		return &sbTransport{Type: "xhttp", Path: rc.Path, Mode: rc.Mode, Host: rc.Host}
	case shared.NetworkWS:
		tr := &sbTransport{Type: "ws", Path: rc.Path}
		if rc.Host != "" {
			tr.Headers = map[string]string{"Host": rc.Host}
		}
		return tr
	case shared.NetworkHTTPUpgrade:
		return &sbTransport{Type: "httpupgrade", Path: rc.Path, Host: rc.Host}
	default:
		return nil // tcp/raw 不需要 transport
	}
}
