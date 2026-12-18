package shared

import (
	"strconv"
	"strings"
)

const (
	// DeviceIdentityPrefix 是设备专属 Xray 统计身份前缀：device:<public_id>[:<chain_id>]。
	// 仅含稳定公开 ID 与可选链路 ID，绝不包含设备密钥或订阅令牌。
	DeviceIdentityPrefix = "device:"
)

// DeviceIdentity 是设备统计身份的解析结果。
type DeviceIdentity struct {
	PublicID string
	ChainID  int64 // >0 表示共享端点按链路区分的身份；0 表示节点身份
}

// FormatDeviceIdentity 生成设备统计身份。
func FormatDeviceIdentity(publicID string, chainID int64) string {
	if chainID > 0 {
		return DeviceIdentityPrefix + publicID + ":" + strconv.FormatInt(chainID, 10)
	}
	return DeviceIdentityPrefix + publicID
}

// ParseDeviceIdentity 解析设备统计身份；不是设备身份时 ok=false。
func ParseDeviceIdentity(identity string) (DeviceIdentity, bool) {
	if !strings.HasPrefix(identity, DeviceIdentityPrefix) {
		return DeviceIdentity{}, false
	}
	rest := strings.TrimPrefix(identity, DeviceIdentityPrefix)
	if rest == "" {
		return DeviceIdentity{}, false
	}
	if idx := strings.LastIndex(rest, ":"); idx > 0 {
		if chainID, err := strconv.ParseInt(rest[idx+1:], 10, 64); err == nil && chainID > 0 {
			if rest[:idx] == "" {
				return DeviceIdentity{}, false
			}
			return DeviceIdentity{PublicID: rest[:idx], ChainID: chainID}, true
		}
	}
	if strings.Contains(rest, ":") {
		return DeviceIdentity{}, false
	}
	return DeviceIdentity{PublicID: rest}, true
}
