package xray

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"

	"lattix/shared"
)

// denyAccountUserPrefix 标记“无业务用户时注入的拒绝全部凭据”哨兵账号。
// Xray HTTP inbound 在 settings.accounts 为空时完全跳过 Basic 鉴权（成为开放代理），
// SOCKS 也以非空账号表作为鉴权前提；因此当期望业务用户/设备集合为空时必须注入
// 一个不可猜测的随机哨兵账号：配置仍监听但任何已知/旧凭据都无法通过鉴权。
const denyAccountUserPrefix = "__lattix_deny_"

func newDenyAccountEntry() json.RawMessage {
	nonce := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		// crypto/rand 失败属致命环境问题；回退到固定不可用高位标记仍保持拒绝语义，
		// 但正常环境不会走到这里。
		copy(nonce, []byte("insecure-fallback-deny!!"))
	}
	hexNonce := hex.EncodeToString(nonce)
	raw, _ := json.Marshal(map[string]any{
		"user": denyAccountUserPrefix + hexNonce[:16],
		"pass": hexNonce,
	})
	return raw
}

// ensureDenyAccounts 规范化 SOCKS/HTTP accounts 列表：
//   - 存在真实账号：移除所有哨兵账号；
//   - 没有任何真实账号：保留恰好一个哨兵账号；没有则生成新的随机哨兵。
//
// 返回是否发生列表变更（用于同步/增量操作的正确落盘判定）。
func ensureDenyAccounts(protocol string, list []json.RawMessage) ([]json.RawMessage, bool) {
	if protocol != shared.ProtocolSocks && protocol != shared.ProtocolHTTP {
		return list, false
	}
	real := make([]json.RawMessage, 0, len(list))
	deny := make([]json.RawMessage, 0, 1)
	denyCount := 0
	for _, item := range list {
		var probe struct {
			User string `json:"user"`
		}
		if json.Unmarshal(item, &probe) == nil && strings.HasPrefix(probe.User, denyAccountUserPrefix) {
			denyCount++
			if len(deny) == 0 {
				deny = append(deny, item)
			}
			continue
		}
		real = append(real, item)
	}
	if len(real) > 0 {
		out := make([]json.RawMessage, 0, len(real))
		out = append(out, real...)
		// 保持原顺序需要再按原列表过滤；业务条目顺序并不承载语义，直接真实条目即可。
		changed := denyCount > 0
		return out, changed
	}
	if denyCount == 1 {
		return deny, false
	}
	if denyCount > 1 {
		return deny, true
	}
	return append(real, newDenyAccountEntry()), true
}
