package shared

import (
	"strconv"
	"strings"
)

const (
	// DeviceIdentityPrefix 是设备专属 Xray 统计身份前缀：device:<public_id>[:<chain_id>]。
	// 仅含稳定公开 ID 与可选链路 ID，绝不包含设备密钥或订阅令牌。
	DeviceIdentityPrefix = "device:"
	// DeviceIdentitySafePrefix 是 SOCKS/HTTP accounts 使用的协议安全身份前缀：
	// device_<public_id>[_<chain_id>]。HTTP Basic 用户名不能包含冒号（客户端/服务端
	// 均按第一个冒号分隔用户名与密码），因此这两种协议使用无冒号且与标准身份可
	// 无歧义互转的标识；仅含公开 ID/链路 ID，不使用由凭据密钥派生的密码作统计身份。
	DeviceIdentitySafePrefix = "device_"
)

// DeviceIdentity 是设备统计身份的解析结果。
type DeviceIdentity struct {
	PublicID string
	ChainID  int64 // >0 表示共享端点按链路区分的身份；0 表示节点身份
}

// FormatDeviceIdentity 生成设备统计身份（VLESS/VMess/Trojan/SS/Hysteria2 等
// 可携带冒号 email/user 的协议使用）。
func FormatDeviceIdentity(publicID string, chainID int64) string {
	if chainID > 0 {
		return DeviceIdentityPrefix + publicID + ":" + strconv.FormatInt(chainID, 10)
	}
	return DeviceIdentityPrefix + publicID
}

// FormatDeviceIdentityForProtocol 按协议选择可被真实 Xray 承载的设备统计身份：
//   - SOCKS/HTTP accounts 的 user 即统计身份；HTTP Basic 用户名含冒号会被截断，
//     故使用 device_<public_id>[_<chain_id>]（无冒号、无凭据密钥）；
//   - 其他协议保留 device:<public_id>[:<chain_id>]。
func FormatDeviceIdentityForProtocol(protocol, publicID string, chainID int64) string {
	switch protocol {
	case ProtocolSocks, ProtocolHTTP:
		if chainID > 0 {
			return DeviceIdentitySafePrefix + publicID + "_" + strconv.FormatInt(chainID, 10)
		}
		return DeviceIdentitySafePrefix + publicID
	default:
		return FormatDeviceIdentity(publicID, chainID)
	}
}

// IsDeviceIdentity 报告身份是否为任一受支持形式的设备统计身份。
func IsDeviceIdentity(identity string) bool {
	_, ok := ParseDeviceIdentity(identity)
	return ok
}

// ParseDeviceIdentity 解析设备统计身份；不是设备身份时 ok=false。
// 同时接受标准 device:<public_id>[:<chain_id>] 与 SOCKS/HTTP 安全形式
// device_<public_id>[_<chain_id>]；两种形式映射到同一 publicID/chainID。
func ParseDeviceIdentity(identity string) (DeviceIdentity, bool) {
	if strings.HasPrefix(identity, DeviceIdentityPrefix) {
		return parseDeviceIdentitySegments(strings.TrimPrefix(identity, DeviceIdentityPrefix), ":")
	}
	if strings.HasPrefix(identity, DeviceIdentitySafePrefix) {
		rest := strings.TrimPrefix(identity, DeviceIdentitySafePrefix)
		if rest == "" || strings.Contains(rest, ":") {
			return DeviceIdentity{}, false
		}
		return parseDeviceIdentitySegments(rest, "_")
	}
	return DeviceIdentity{}, false
}

func parseDeviceIdentitySegments(rest, sep string) (DeviceIdentity, bool) {
	if rest == "" {
		return DeviceIdentity{}, false
	}
	if sep == "_" && strings.Contains(rest, ":") {
		return DeviceIdentity{}, false
	}
	if idx := strings.LastIndex(rest, sep); idx > 0 {
		if chainID, err := strconv.ParseInt(rest[idx+1:], 10, 64); err == nil && chainID > 0 {
			prefix := rest[:idx]
			if prefix == "" {
				return DeviceIdentity{}, false
			}
			if sep == "_" && strings.Contains(prefix, "_") {
				return DeviceIdentity{}, false
			}
			return DeviceIdentity{PublicID: prefix, ChainID: chainID}, true
		}
	}
	if strings.Contains(rest, sep) {
		return DeviceIdentity{}, false
	}
	if sep == "_" && strings.Contains(rest, "_") {
		return DeviceIdentity{}, false
	}
	return DeviceIdentity{PublicID: rest}, true
}

// SameDeviceIdentity 报告两个身份是否为同一设备的同一链路范围（兼容标准冒号
// 身份与 SOCKS/HTTP 安全形式；用于旧配置中的等价身份匹配/清理）。
func SameDeviceIdentity(a, b string) bool {
	ia, oka := ParseDeviceIdentity(a)
	ib, okb := ParseDeviceIdentity(b)
	return oka && okb && ia.PublicID == ib.PublicID && ia.ChainID == ib.ChainID
}
