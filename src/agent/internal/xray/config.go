package xray

import (
	"encoding/json"
	"reflect"
	"strings"

	"lattix/shared"
)

// fullConfig 是 config.json 的浅层表示：顶层键保留原始 JSON，
// inbounds 数组元素同样保留原始 JSON（节点 inbound 逐字节保留，§7"原样写入"）。
type fullConfig map[string]json.RawMessage

func (fc fullConfig) clone() fullConfig {
	nc := make(fullConfig, len(fc)+1)
	for k, v := range fc {
		nc[k] = v
	}
	return nc
}

func (fc fullConfig) inbounds() []json.RawMessage {
	raw, ok := fc["inbounds"]
	if !ok {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	return list
}

func (fc fullConfig) setInbounds(list []json.RawMessage) {
	b, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	fc["inbounds"] = b
}

func inboundTag(raw json.RawMessage) string {
	var p struct {
		Tag string `json:"tag"`
	}
	json.Unmarshal(raw, &p)
	return p.Tag
}

// upsertInbound 返回"移除同 tag 后追加新 inbound"的候选配置（不修改原配置）。
func (fc fullConfig) upsertInbound(tag string, inbound json.RawMessage) fullConfig {
	out := make([]json.RawMessage, 0, len(fc.inbounds())+1)
	for _, raw := range fc.inbounds() {
		if inboundTag(raw) != tag {
			out = append(out, raw)
		}
	}
	out = append(out, inbound)
	nc := fc.clone()
	nc.setInbounds(out)
	return nc
}

// removeInbound 返回移除指定 tag 的候选配置；第二个返回值表示该 tag 是否存在。
func (fc fullConfig) removeInbound(tag string) (fullConfig, bool) {
	existed := false
	out := make([]json.RawMessage, 0, len(fc.inbounds()))
	for _, raw := range fc.inbounds() {
		if inboundTag(raw) == tag {
			existed = true
			continue
		}
		out = append(out, raw)
	}
	if !existed {
		return fc, false
	}
	nc := fc.clone()
	nc.setInbounds(out)
	return nc, true
}

// mutateClients 在节点 inbound（tag 前缀 node_）的用户列表中增删一个用户（§8/§16）：
// vless/vmess/trojan/ss 操作 settings.clients，socks/http 操作 settings.accounts，
// dokodemo 无用户概念跳过。params 按 tag 提供各协议条目构造参数，
// 仅处理其中列出的 tag（§16 增量扇出；agent 入口已拒绝缺省 Nodes 的载荷）。
func (fc fullConfig) mutateClients(uuid string, add bool, params map[string]shared.UserNodeParams) (fullConfig, []string) {
	var changed []string
	out := make([]json.RawMessage, 0, len(fc.inbounds()))
	for _, raw := range fc.inbounds() {
		tag := inboundTag(raw)
		if !strings.HasPrefix(tag, "node_") {
			out = append(out, raw)
			continue
		}
		p, ok := params[tag]
		if !ok {
			out = append(out, raw) // §16：未列出的节点不受影响
			continue
		}
		newRaw, changedOne := mutateInboundUsers(raw, uuid, add, p)
		if changedOne {
			changed = append(changed, tag)
			raw = newRaw
		}
		out = append(out, raw)
	}
	if len(changed) == 0 {
		return fc, nil
	}
	nc := fc.clone()
	nc.setInbounds(out)
	return nc, changed
}

// mutateInboundUsers 修改单个 inbound 的用户列表（clients 或 accounts）；返回是否发生变更。
func mutateInboundUsers(raw json.RawMessage, uuid string, add bool, p shared.UserNodeParams) (json.RawMessage, bool) {
	var ib map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ib); err != nil {
		return raw, false
	}
	var protocol string
	_ = json.Unmarshal(ib["protocol"], &protocol)
	if protocol == "" || protocol == shared.ProtocolDokodemo {
		return raw, false
	}
	if p.Protocol == "" {
		p.Protocol = protocol // payload 未携带时以 inbound 自身协议为准（兜底）
	}
	key := "clients"
	if protocol == shared.ProtocolSocks || protocol == shared.ProtocolHTTP {
		key = "accounts"
	}
	settingsRaw, ok := ib["settings"]
	if !ok {
		return raw, false
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		return raw, false
	}
	var list []json.RawMessage
	if c, ok := settings[key]; ok {
		if err := json.Unmarshal(c, &list); err != nil {
			return raw, false
		}
	}
	list, changed := mutateUserList(list, p, settings, uuid, add)
	list, denyChanged := ensureDenyAccounts(protocol, list)
	if !changed && !denyChanged {
		return raw, false
	}
	c, err := json.Marshal(list)
	if err != nil {
		return raw, false
	}
	settings[key] = c
	s, err := json.Marshal(settings)
	if err != nil {
		return raw, false
	}
	ib["settings"] = s
	out, err := json.Marshal(ib)
	if err != nil {
		return raw, false
	}
	return out, true
}

// mutateUserList 增删用户列表中该 uuid 的条目（幂等）。
// 匹配键：clients 条目按 email（与 RemoveUserOperation 一致），accounts 条目按 user。
func mutateUserList(list []json.RawMessage, p shared.UserNodeParams, settings map[string]json.RawMessage, uuid string, add bool) ([]json.RawMessage, bool) {
	return mutateCredentialList(list, p, settings, shared.ClientCredential{ID: uuid, Email: uuid}, add)
}

// mutateCredentialList 增删一条带独立凭据/统计身份的条目（幂等）。匹配按统计身份
// （Email；socks/http accounts 以 user 字段承载身份）；add 使用 clientCredentialEntry
// 使 ID 与 email 分离，remove 只需要 Email 匹配。
func mutateCredentialList(list []json.RawMessage, p shared.UserNodeParams, settings map[string]json.RawMessage, credential shared.ClientCredential, add bool) ([]json.RawMessage, bool) {
	key := credential.Email
	if key == "" {
		key = credential.ID
	}
	if key == "" {
		return list, false
	}
	idx := -1
	for i, c := range list {
		var probe struct {
			Email string `json:"email"`
			User  string `json:"user"`
		}
		if json.Unmarshal(c, &probe) != nil {
			continue
		}
		if probe.Email == key || probe.User == key {
			idx = i
			break
		}
		// SOCKS/HTTP 安全身份与标准冒号身份指向同一设备/链路范围时视为同一
		// 逻辑身份（允许移除旧配置中另一种形式的残留条目）。
		identity := probe.Email
		if identity == "" {
			identity = probe.User
		}
		if shared.SameDeviceIdentity(identity, key) {
			idx = i
			break
		}
	}
	if add {
		if idx >= 0 {
			return list, false
		}
		method := p.Method
		if method == "" && p.Protocol == shared.ProtocolShadowsocks {
			_ = json.Unmarshal(settings["method"], &method) // 兜底取 inbound 顶层 method
		}
		entry, err := json.Marshal(clientCredentialEntry(p.Protocol, p.Flow, method, credential))
		if err != nil {
			return list, false
		}
		return append(list, entry), true
	}
	if idx < 0 {
		return list, false
	}
	return append(list[:idx], list[idx+1:]...), true
}

// mutateCredentialClients 为 params 各节点批量增删设备凭据（按 node tag 提供凭据
// 列表）。返回实际变更的 tag 列表。
func (fc fullConfig) mutateCredentialClients(add bool, params map[string]shared.UserNodeParams, clients map[string][]shared.ClientCredential) (fullConfig, []string) {
	if len(params) == 0 || len(clients) == 0 {
		return fc, nil
	}
	var changed []string
	out := make([]json.RawMessage, 0, len(fc.inbounds()))
	for _, raw := range fc.inbounds() {
		tag := inboundTag(raw)
		if !strings.HasPrefix(tag, "node_") {
			out = append(out, raw)
			continue
		}
		p, ok := params[tag]
		if !ok {
			out = append(out, raw)
			continue
		}
		creds := clients[tag]
		if len(creds) == 0 {
			out = append(out, raw)
			continue
		}
		newRaw, changedOne := mutateInboundCredentialList(raw, creds, add, p)
		if changedOne {
			changed = append(changed, tag)
			raw = newRaw
		}
		out = append(out, raw)
	}
	if len(changed) == 0 {
		return fc, nil
	}
	nc := fc.clone()
	nc.setInbounds(out)
	return nc, changed
}

// mutateInboundCredentialList 修改单个 inbound 的用户列表（逐条凭据）。
func mutateInboundCredentialList(raw json.RawMessage, creds []shared.ClientCredential, add bool, p shared.UserNodeParams) (json.RawMessage, bool) {
	var ib map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ib); err != nil {
		return raw, false
	}
	var protocol string
	_ = json.Unmarshal(ib["protocol"], &protocol)
	if protocol == "" || protocol == shared.ProtocolDokodemo {
		return raw, false
	}
	if p.Protocol == "" {
		p.Protocol = protocol
	}
	key := "clients"
	if protocol == shared.ProtocolSocks || protocol == shared.ProtocolHTTP {
		key = "accounts"
	}
	settingsRaw, ok := ib["settings"]
	if !ok {
		return raw, false
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		return raw, false
	}
	var list []json.RawMessage
	if c, ok := settings[key]; ok {
		if err := json.Unmarshal(c, &list); err != nil {
			return raw, false
		}
	}
	changedAny := false
	for _, cred := range creds {
		var changed bool
		list, changed = mutateCredentialList(list, p, settings, cred, add)
		changedAny = changedAny || changed
	}
	var denyChanged bool
	list, denyChanged = ensureDenyAccounts(protocol, list)
	if !changedAny && !denyChanged {
		return raw, false
	}
	c, err := json.Marshal(list)
	if err != nil {
		return raw, false
	}
	settings[key] = c
	s, err := json.Marshal(settings)
	if err != nil {
		return raw, false
	}
	ib["settings"] = s
	out, err := json.Marshal(ib)
	if err != nil {
		return raw, false
	}
	return out, true
}

// nodeClientDelta 是一次节点业务客户端权威同步相对当前配置的增删集合（按 node tag）。
type nodeClientDelta struct {
	AddUsers    map[string][]string
	RemoveUsers map[string][]string
	Removals    map[string][]shared.ClientCredential
	Additions   map[string][]shared.ClientCredential
}

// syncNodeClients 以 usersByTag + clientsByTag 为各节点“业务客户端”的完整期望
// 状态：保留 tunnel:* 技术身份（链路隧道），删除未列出的旧用户 UUID 与 device:*
// 身份（覆盖撤销/停权/删除/解除分配后的漏删），并补齐缺失或凭据变化的条目。
func (fc fullConfig) syncNodeClients(params map[string]shared.UserNodeParams, usersByTag map[string][]string, clientsByTag map[string][]shared.ClientCredential) (fullConfig, nodeClientDelta, []string) {
	delta := nodeClientDelta{
		AddUsers: map[string][]string{}, RemoveUsers: map[string][]string{},
		Removals: map[string][]shared.ClientCredential{}, Additions: map[string][]shared.ClientCredential{},
	}
	if len(params) == 0 {
		return fc, delta, nil
	}
	var changed []string
	out := make([]json.RawMessage, 0, len(fc.inbounds()))
	for _, raw := range fc.inbounds() {
		tag := inboundTag(raw)
		if !strings.HasPrefix(tag, "node_") {
			out = append(out, raw)
			continue
		}
		p, ok := params[tag]
		if !ok {
			out = append(out, raw)
			continue
		}
		newRaw, d, changedOne := syncInboundNodeClients(raw, p, usersByTag[tag], clientsByTag[tag])
		if changedOne {
			changed = append(changed, tag)
			if len(d.RemoveUsers) > 0 {
				delta.RemoveUsers[tag] = d.RemoveUsers
			}
			if len(d.AddUsers) > 0 {
				delta.AddUsers[tag] = d.AddUsers
			}
			if len(d.Removals) > 0 {
				delta.Removals[tag] = d.Removals
			}
			if len(d.Additions) > 0 {
				delta.Additions[tag] = d.Additions
			}
			raw = newRaw
		}
		out = append(out, raw)
	}
	if len(changed) == 0 {
		return fc, delta, nil
	}
	nc := fc.clone()
	nc.setInbounds(out)
	return nc, delta, changed
}

type inboundClientDelta struct {
	AddUsers    []string
	RemoveUsers []string
	Removals    []shared.ClientCredential
	Additions   []shared.ClientCredential
}

// syncInboundNodeClients 把单个 inbound 的业务条目调整为期望集合；tunnel:* 保留。
func syncInboundNodeClients(raw json.RawMessage, p shared.UserNodeParams, userUUIDs []string, clients []shared.ClientCredential) (json.RawMessage, inboundClientDelta, bool) {
	var d inboundClientDelta
	var ib map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ib); err != nil {
		return raw, d, false
	}
	var protocol string
	_ = json.Unmarshal(ib["protocol"], &protocol)
	if protocol == "" || protocol == shared.ProtocolDokodemo {
		return raw, d, false
	}
	if p.Protocol == "" {
		p.Protocol = protocol
	}
	key := "clients"
	if protocol == shared.ProtocolSocks || protocol == shared.ProtocolHTTP {
		key = "accounts"
	}
	settingsRaw, ok := ib["settings"]
	if !ok {
		return raw, d, false
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		return raw, d, false
	}
	var list []json.RawMessage
	if c, ok := settings[key]; ok {
		if err := json.Unmarshal(c, &list); err != nil {
			return raw, d, false
		}
	}
	method := p.Method
	if method == "" && p.Protocol == shared.ProtocolShadowsocks {
		_ = json.Unmarshal(settings["method"], &method) // 兜底取 inbound 顶层 method
	}
	type desiredEntry struct {
		entry []byte
	}
	desiredByIdentity := make(map[string]desiredEntry, len(userUUIDs)+len(clients))
	order := make([]string, 0, len(userUUIDs)+len(clients))
	for _, userUUID := range userUUIDs {
		if userUUID == "" || strings.HasPrefix(userUUID, "tunnel:") || shared.IsDeviceIdentity(userUUID) {
			continue
		}
		if _, seen := desiredByIdentity[userUUID]; seen {
			continue
		}
		entry, err := json.Marshal(clientEntry(p.Protocol, p.Flow, method, userUUID))
		if err != nil {
			continue
		}
		desiredByIdentity[userUUID] = desiredEntry{entry: entry}
		order = append(order, userUUID)
	}
	for _, cred := range clients {
		identity := cred.Email
		if identity == "" {
			identity = cred.ID
		}
		if identity == "" || cred.ID == "" || !shared.IsDeviceIdentity(identity) {
			continue
		}
		entry, err := json.Marshal(clientCredentialEntry(p.Protocol, p.Flow, method, shared.ClientCredential{ID: cred.ID, Email: identity}))
		if err != nil {
			continue
		}
		if _, seen := desiredByIdentity[identity]; !seen {
			order = append(order, identity)
		}
		desiredByIdentity[identity] = desiredEntry{entry: entry}
	}
	kept := make([]json.RawMessage, 0, len(list)+len(order))
	present := map[string]bool{}
	for _, current := range list {
		var probe struct {
			Email string `json:"email"`
			User  string `json:"user"`
		}
		_ = json.Unmarshal(current, &probe)
		identity := probe.Email
		if identity == "" {
			identity = probe.User
		}
		if strings.HasPrefix(identity, "tunnel:") || strings.HasPrefix(identity, denyAccountUserPrefix) {
			kept = append(kept, current)
			continue
		}
		want, ok := desiredByIdentity[identity]
		if !ok {
			if shared.IsDeviceIdentity(identity) {
				d.Removals = append(d.Removals, shared.ClientCredential{Email: identity})
			} else {
				d.RemoveUsers = append(d.RemoveUsers, identity)
			}
			continue
		}
		if jsonValuesEqual(current, want.entry) {
			kept = append(kept, current)
			present[identity] = true
		} else {
			if shared.IsDeviceIdentity(identity) {
				d.Removals = append(d.Removals, shared.ClientCredential{Email: identity})
			} else {
				d.RemoveUsers = append(d.RemoveUsers, identity)
			}
		}
	}
	for _, identity := range order {
		if present[identity] {
			continue
		}
		want := desiredByIdentity[identity]
		kept = append(kept, want.entry)
		if shared.IsDeviceIdentity(identity) {
			// 从 clients 期望集合中取原始凭据 ID（由 entry 无法还原，按顺序映射）。
			for _, cred := range clients {
				credIdentity := cred.Email
				if credIdentity == "" {
					credIdentity = cred.ID
				}
				if credIdentity == identity {
					d.Additions = append(d.Additions, shared.ClientCredential{ID: cred.ID, Email: identity})
					break
				}
			}
		} else {
			d.AddUsers = append(d.AddUsers, identity)
		}
	}
	var denyChanged bool
	kept, denyChanged = ensureDenyAccounts(protocol, kept)
	if len(d.AddUsers) == 0 && len(d.RemoveUsers) == 0 && len(d.Removals) == 0 && len(d.Additions) == 0 && !denyChanged {
		return raw, d, false
	}
	c, err := json.Marshal(kept)
	if err != nil {
		return raw, d, false
	}
	settings[key] = c
	s, err := json.Marshal(settings)
	if err != nil {
		return raw, d, false
	}
	ib["settings"] = s
	out, err := json.Marshal(ib)
	if err != nil {
		return raw, d, false
	}
	return out, d, true
}

// jsonValuesEqual 对比两段 JSON 的结构化值（忽略键顺序/空白）。
func jsonValuesEqual(left, right []byte) bool {
	var a, b any
	if json.Unmarshal(left, &a) != nil || json.Unmarshal(right, &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}
