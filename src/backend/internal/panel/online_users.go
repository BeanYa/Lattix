package panel

import (
	"context"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// IdentityResolver 把 xray 用户身份（email）映射为用户 UUID；返回空串表示无法归属。
// 共享端点身份为 access:<assignment_id>（dispatch 生成），需经 user_chain_assignments
// 换算为用户 UUID（面板注入 store 实现）；用户 UUID 身份不需要解析。
type IdentityResolver func(identity string) string

// OnlineDeviceIdentity 是设备统计身份 device:<public_id> 的归属解析结果。
type OnlineDeviceIdentity struct {
	UserUUID string
	Revoked  bool
}

// onlineSourceState 是单个来源（设备公开 ID 或空串=旧订阅未识别来源）在一台服务器
// 快照内的状态。IPs 仅保存可见客户端 IP（中继源地址已剔除）；RelayOnly 表示确有
// 有效连接但原始来源地址全部是可信中继：此时保留在线证据（设备仍算在线）但不把
// 中继地址当作客户端 IP。
type onlineSourceState struct {
	IPs       map[string]int64 // 归一化可见客户端 IP → Xray LastSeen（Unix 秒，0=未上报）
	RelayOnly bool             // 有原始在线来源但全部被可信中继过滤
	LastSeen  int64            // 该来源原始在线条目的最大 LastSeen（含中继地址）
}

// OnlineUsersTracker 聚合各服务器上报的在线用户快照（telemetry 帧全量覆盖）。
//
// 数据按 服务器 → 用户 → 来源（设备公开 ID；空串=未识别来源）→ 来源状态
// （可见 IP 集 + 中继-only 证据 + LastSeen）分层存储。这样既能跨服务器按
// 用户+IP、用户+设备分别去重，又能保留单机内去重口径、设备/IP 对应关系与
// 仅中继可见时的独立设备在线证据。
type OnlineUsersTracker struct {
	mu             sync.Mutex
	servers        map[int64]map[string]map[string]*onlineSourceState // serverID → userUUID → source → state
	updatedAt      map[int64]time.Time                                // 最近一次快照时间（空快照也保留，用于区分“真实 0”与“无样本”）
	lastSnapshots  map[int64]time.Time                                // 最近一次快照时间（过期后保留供新鲜度说明）
	resolve        IdentityResolver                                   // 将 access:<assignment_id> 身份换算为用户 UUID（nil = 不换算）
	resolveBatch   func([]int64) map[int64]string                     // 批量解析 access 分配（nil = 退回逐个 resolve）
	resolveDevices func([]string) map[string]OnlineDeviceIdentity     // 批量解析设备公开 ID 归属；nil = 丢弃设备身份
	isRelay        func(ip string) bool                               // 兼容旧测试的全局中继过滤（nil = 不过滤）
	isRelayServer  func(serverID int64, ip string) bool               // 按可信拓扑的逐服务器中继过滤
}

// FreshnessWindow 是服务器快照的新鲜度窗口：窗口内无更新的服务器记录不计入。
const FreshnessWindow = 2 * time.Minute

// ApplySnapshot 用某服务器一帧全量快照替换该服务器记录（空快照 = 清除该服务器在线记录，
// 但保留新鲜样本标记，使真实 0 可与“无可信样本”区分）。
// 顺带清扫超出 FreshnessWindow 的陈旧服务器在线记录（O(servers) 每帧），
// 查询时的新鲜度检查仍保留（ConnectionsByUser 按 updatedAt 过滤）。
func (t *OnlineUsersTracker) ApplySnapshot(serverID int64, users []shared.OnlineUserStat, now time.Time) {
	byUser := t.buildSnapshotUsers(serverID, users)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.servers == nil {
		t.servers = make(map[int64]map[string]map[string]*onlineSourceState)
		t.updatedAt = make(map[int64]time.Time)
	}
	if t.lastSnapshots == nil {
		t.lastSnapshots = make(map[int64]time.Time)
	}
	for id, updatedAt := range t.updatedAt {
		if now.Sub(updatedAt) > FreshnessWindow {
			delete(t.servers, id)
			delete(t.updatedAt, id)
		}
	}
	// 锁内只做纯内存 map 替换；身份解析（含数据库批量查询）与 IP 归一化均在锁外完成。
	if len(byUser) == 0 {
		byUser = map[string]map[string]*onlineSourceState{}
	}
	t.servers[serverID] = byUser
	t.updatedAt[serverID] = now
	t.lastSnapshots[serverID] = now
}

// buildSnapshotUsers 在锁外完成身份解析、IP 归一化与中继过滤，避免持锁访问数据库。
func (t *OnlineUsersTracker) buildSnapshotUsers(serverID int64, users []shared.OnlineUserStat) map[string]map[string]*onlineSourceState {
	if len(users) == 0 {
		return nil
	}
	var batchMap map[int64]string
	if t.resolveBatch != nil {
		idSet := make(map[int64]struct{})
		ids := make([]int64, 0)
		for _, u := range users {
			if !strings.HasPrefix(u.User, "access:") {
				continue
			}
			id, err := strconv.ParseInt(strings.TrimPrefix(u.User, "access:"), 10, 64)
			if err != nil || id <= 0 {
				continue
			}
			if _, ok := idSet[id]; ok {
				continue
			}
			idSet[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) > 0 {
			batchMap = t.resolveBatch(ids)
		}
	}
	var deviceMap map[string]OnlineDeviceIdentity
	if t.resolveDevices != nil {
		seen := map[string]bool{}
		publicIDs := make([]string, 0)
		for _, u := range users {
			identity, ok := shared.ParseDeviceIdentity(u.User)
			if !ok || seen[identity.PublicID] {
				continue
			}
			seen[identity.PublicID] = true
			publicIDs = append(publicIDs, identity.PublicID)
		}
		if len(publicIDs) > 0 {
			deviceMap = t.resolveDevices(publicIDs)
		}
	}
	byUser := make(map[string]map[string]*onlineSourceState, len(users))
	for _, u := range users {
		key := u.User
		source := ""
		switch {
		case strings.HasPrefix(key, "tunnel:"):
			continue // 链内部转发身份，不是业务用户
		case shared.IsDeviceIdentity(key):
			identity, ok := shared.ParseDeviceIdentity(key)
			if !ok {
				continue
			}
			resolved, known := deviceMap[identity.PublicID]
			if !known || resolved.Revoked || resolved.UserUUID == "" {
				continue // 未知/已撤销设备身份不归属、不计数
			}
			key = resolved.UserUUID
			source = identity.PublicID
		case strings.HasPrefix(key, "access:"):
			if batchMap != nil {
				id, err := strconv.ParseInt(strings.TrimPrefix(key, "access:"), 10, 64)
				if err != nil || id <= 0 {
					continue
				}
				mapped := batchMap[id]
				if mapped == "" {
					continue // 分配已删除等无法归属的 access 身份
				}
				key = mapped
				break
			}
			if t.resolve == nil {
				continue
			}
			if mapped := t.resolve(key); mapped != "" {
				key = mapped
			} else {
				continue
			}
		case strings.HasPrefix(key, "group:"):
			if t.resolve == nil {
				continue
			}
			if mapped := t.resolve(key); mapped != "" {
				key = mapped
			} else {
				continue // 分配已删除等无法归属的 group 身份
			}
		}
		normalizedLastSeen := make(map[string]int64, len(u.LastSeen))
		for rawIP, lastSeen := range u.LastSeen {
			if lastSeen <= 0 {
				continue
			}
			if norm := shared.NormalizeIP(rawIP); norm != "" && lastSeen > normalizedLastSeen[norm] {
				normalizedLastSeen[norm] = lastSeen
			}
		}
		// 空 IP 列表不构成在线证据（避免仅拉订阅/空快照/心跳被误算在线）。
		rawIPs := make(map[string]struct{}, len(u.IPs))
		for _, rawIP := range u.IPs {
			if norm := shared.NormalizeIP(rawIP); norm != "" {
				rawIPs[norm] = struct{}{}
			}
		}
		if len(rawIPs) == 0 {
			continue
		}
		maxRawLastSeen := int64(0)
		for ip := range rawIPs {
			if seen := normalizedLastSeen[ip]; seen > maxRawLastSeen {
				maxRawLastSeen = seen
			}
		}
		ips := make(map[string]int64, len(rawIPs))
		for ip := range rawIPs {
			// 直连多跳链路：客户端握手经 dokodemo 透传直达出口业务 inbound，出口侧
			// xray 记录的源地址是上一跳服务器的公网地址（中继 IP）而非客户端地址。
			// 优先按可信拓扑逐服务器过滤，避免按所有面板地址过滤误伤同网用户。
			relayed := false
			if t.isRelayServer != nil {
				relayed = t.isRelayServer(serverID, ip)
			} else if t.isRelay != nil {
				relayed = t.isRelay(ip)
			}
			if relayed {
				continue
			}
			seen := normalizedLastSeen[ip]
			if prev, ok := ips[ip]; !ok || seen > prev {
				ips[ip] = seen
			}
		}
		// 设备身份独立于 IP：真实连接但唯一来源是可信中继时，保留在线设备证据
		// （RelayOnly），不把中继地址当客户端 IP；旧订阅来源没有独立设备身份，
		// 全部地址被过滤后不产生未识别在线来源。
		relayOnly := len(ips) == 0
		if relayOnly && source == "" {
			continue
		}
		// 同一用户在同一帧可能有多个身份（access:/group:/device: 或旧 UUID）：
		// 按来源合并 IP 集合并集，绝不互相覆盖（修复旧版少计并可能跳动的缺陷）。
		userSources := byUser[key]
		if userSources == nil {
			userSources = make(map[string]*onlineSourceState)
			byUser[key] = userSources
		}
		state := userSources[source]
		if state == nil {
			state = &onlineSourceState{IPs: make(map[string]int64)}
			userSources[source] = state
		}
		for ip, lastSeen := range ips {
			if prev, ok := state.IPs[ip]; !ok || lastSeen > prev {
				state.IPs[ip] = lastSeen
			}
		}
		if maxRawLastSeen > state.LastSeen {
			state.LastSeen = maxRawLastSeen
		}
		if len(ips) > 0 {
			state.RelayOnly = false
		} else if len(state.IPs) == 0 {
			state.RelayOnly = true
		}
	}
	return byUser
}

// onlineUserResolver 构造把 xray 身份映射为用户 UUID 的解析器（面板注入 store）：
// access:<assignment_id> 经 user_chain_assignments 换算为用户 UUID；group:<user_uuid>:<chain_id>
// （分组派生身份）直接取内嵌用户 UUID；其余身份返回空串（用户 UUID 原样使用；tunnel: 与
// 未知 access:/group: 由 tracker 丢弃）。
func onlineUserResolver(st *store.Store) IdentityResolver {
	return func(identity string) string {
		switch {
		case strings.HasPrefix(identity, "access:"):
			id, err := strconv.ParseInt(strings.TrimPrefix(identity, "access:"), 10, 64)
			if err != nil || id <= 0 {
				return ""
			}
			uuid, err := st.UserUUIDByAssignment(context.Background(), id)
			if err != nil {
				return ""
			}
			return uuid
		case strings.HasPrefix(identity, "group:"):
			rest := strings.TrimPrefix(identity, "group:")
			if idx := strings.LastIndex(rest, ":"); idx > 0 {
				return rest[:idx]
			}
		}
		return ""
	}
}

// onlineUserBatchResolver 构造批量 access 分配解析器：一次查询把帧内全部
// access:<assignment_id> 映射为用户 UUID，避免逐身份查库且不占用 tracker 锁。
func onlineUserBatchResolver(st *store.Store) func([]int64) map[int64]string {
	return func(ids []int64) map[int64]string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mapped, err := st.UserUUIDsByAssignmentIDs(ctx, ids)
		if err != nil {
			return map[int64]string{}
		}
		return mapped
	}
}

// onlineDeviceBatchResolver 构造设备公开 ID 批量归属解析器（帧内一次查询）。
func onlineDeviceBatchResolver(st *store.Store) func([]string) map[string]OnlineDeviceIdentity {
	return func(ids []string) map[string]OnlineDeviceIdentity {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resolved := st.DeviceIdentitiesByPublicIDs(ctx, ids)
		out := make(map[string]OnlineDeviceIdentity, len(resolved))
		for publicID, identity := range resolved {
			out[publicID] = OnlineDeviceIdentity{UserUUID: identity.UserUUID, Revoked: identity.Revoked}
		}
		return out
	}
}

// relayHostResolver 解析域名型服务器地址（可信拓扑中的已知地址）；测试可替换。
// 使用调用方 ctx 控制总体时间界限，避免刷新卡死遥测。
var relayHostResolver = func(ctx context.Context, host string) []string {
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		if addr.IP != nil {
			out = append(out, addr.IP.String())
		}
	}
	return out
}

const (
	relayRefreshIntervalDefault = time.Minute
	relayRefreshTimeoutDefault  = 2 * time.Second
	relayFailureBackoffBase     = 5 * time.Second
	relayFailureBackoffMax      = time.Minute
)

// 可在测试中覆盖的时钟与构建函数（生产默认即真实实现）。
var (
	relayNow               = time.Now
	buildServerRelaySetsFn = buildServerRelaySets
)

// relayFilterState 持有逐服务器中继地址集合的不可变快照。状态互斥锁只保护读写
// 缓存指针，绝不跨越慢 DNS/数据库查询持有；refreshMu 串行化刷新（其他读取方在
// 刷新期间直接使用旧缓存，不阻塞遥测）。
type relayFilterState struct {
	st *store.Store

	mu          sync.RWMutex
	sets        map[int64]map[string]struct{}
	loaded      bool
	nextRefresh time.Time
	failures    int

	refreshMu sync.Mutex
}

func newRelayFilterState(st *store.Store) *relayFilterState {
	return &relayFilterState{st: st}
}

func (f *relayFilterState) needsRefresh(now time.Time) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return !f.loaded || !now.Before(f.nextRefresh)
}

func (f *relayFilterState) refresh(now time.Time) {
	// refreshMu 在调用方 TryLock 成功后才进入；不在状态锁内执行任何慢操作。
	ctx, cancel := context.WithTimeout(context.Background(), relayRefreshTimeoutDefault)
	defer cancel()
	next, ok := buildServerRelaySetsFn(ctx, f.st)
	f.mu.Lock()
	defer f.mu.Unlock()
	if ok {
		f.sets = next
		f.loaded = true
		f.failures = 0
		f.nextRefresh = now.Add(relayRefreshIntervalDefault)
		return
	}
	// 失败退避：保留上次可用集合（首次失败则仅回环），避免每个 IP 都重试慢查询。
	f.failures++
	backoff := relayFailureBackoffBase * time.Duration(1<<min(f.failures-1, 4))
	if backoff > relayFailureBackoffMax {
		backoff = relayFailureBackoffMax
	}
	f.nextRefresh = now.Add(backoff)
}

func (f *relayFilterState) maybeRefresh() {
	now := relayNow()
	if !f.needsRefresh(now) {
		return
	}
	if !f.refreshMu.TryLock() {
		return // 已有刷新在途：直接用现有缓存，绝不阻塞遥测
	}
	defer f.refreshMu.Unlock()
	if !f.needsRefresh(now) {
		return
	}
	f.refresh(now)
}

func (f *relayFilterState) contains(serverID int64, ip string) bool {
	f.mu.RLock()
	set := f.sets[serverID]
	f.mu.RUnlock()
	if set == nil {
		return false
	}
	_, ok := set[ip]
	return ok
}

// serverRelayFilterForServer 构造按可信拓扑的逐服务器中继过滤器：
//   - 只有链路上游服务器的已知地址才会在该下游服务器上被过滤（避免把所有面板
//     服务器地址全局过滤而误伤与某服务器同网段的真实客户端）；
//   - 上游地址集合取服务器地址列表/默认地址/学习地址/上报 NIC 地址，并解析域名
//     型地址（已知出口，不做网段猜测）；域名解析并行且受总体 ctx 超时约束；
//   - 拓扑来自已发布链修订的 hop[i-1] → hop[i] 关系（一次查询读取全部已发布快照）；
//   - 刷新不持状态锁做慢查询、单飞串行，失败按指数退避并沿用上次可用缓存，
//     首次失败仅过滤回环（不缓存空集覆盖既有过滤结果）；并发读取方永不等待慢刷新。
func serverRelayFilterForServer(st *store.Store) func(int64, string) bool {
	state := newRelayFilterState(st)
	return func(serverID int64, ip string) bool {
		ip = shared.NormalizeIP(ip)
		if _, loopback := loopbackRelayIPs[ip]; loopback {
			return true
		}
		state.maybeRefresh()
		return state.contains(serverID, ip)
	}
}

var loopbackRelayIPs = map[string]struct{}{"127.0.0.1": {}, "::1": {}}

// buildServerRelaySets 从服务器地址与已发布链修订构建逐服务器中继地址集合。
// 全过程受 ctx 总体超时约束；数据库只做两次查询（服务器列表 + 已发布链边），
// 域名解析并行执行，不做按链 N+1 查询。
func buildServerRelaySets(ctx context.Context, st *store.Store) (map[int64]map[string]struct{}, bool) {
	servers, err := st.ListServers(ctx)
	if err != nil {
		return nil, false
	}
	edges, err := st.PublishedChainServerEdges(ctx)
	if err != nil {
		return nil, false
	}
	serverAddrs := make(map[int64]map[string]struct{}, len(servers))
	pendingHosts := map[string]struct{}{}
	rawByServer := make(map[int64]map[string]struct{}, len(servers))
	for i := range servers {
		raw := map[string]struct{}{}
		for addr := range store.ServerAddressSet(&servers[i]) {
			if n := shared.NormalizeIP(addr); n != "" {
				raw[n] = struct{}{}
			}
		}
		for _, addr := range store.ParseServerAddresses(servers[i].NICAddresses) {
			if n := shared.NormalizeIP(addr); n != "" {
				raw[n] = struct{}{}
			}
		}
		rawByServer[servers[i].ID] = raw
		for addr := range raw {
			if net.ParseIP(addr) == nil {
				pendingHosts[addr] = struct{}{}
			}
		}
	}
	resolved := map[string][]string{}
	if len(pendingHosts) > 0 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for host := range pendingHosts {
			host := host
			wg.Add(1)
			go func() {
				defer wg.Done()
				ips := relayHostResolver(ctx, host)
				if len(ips) == 0 {
					return
				}
				mu.Lock()
				resolved[host] = ips
				mu.Unlock()
			}()
		}
		wg.Wait()
	}
	for id, raw := range rawByServer {
		addrs := map[string]struct{}{"127.0.0.1": {}, "::1": {}}
		for addr := range raw {
			addrs[addr] = struct{}{}
			for _, ip := range resolved[addr] {
				if n := shared.NormalizeIP(ip); n != "" {
					addrs[n] = struct{}{}
				}
			}
		}
		serverAddrs[id] = addrs
	}
	sets := make(map[int64]map[string]struct{}, len(servers))
	for id := range serverAddrs {
		sets[id] = map[string]struct{}{"127.0.0.1": {}, "::1": {}}
	}
	for _, edge := range edges {
		upstreamID, downstreamID := edge.UpstreamServerID, edge.DownstreamServerID
		if upstreamID <= 0 || downstreamID <= 0 || upstreamID == downstreamID {
			continue
		}
		set := sets[downstreamID]
		if set == nil {
			set = map[string]struct{}{"127.0.0.1": {}, "::1": {}}
			sets[downstreamID] = set
		}
		for addr := range serverAddrs[upstreamID] {
			set[addr] = struct{}{}
		}
	}
	return sets, true
}

// ConnectionsByUser 返回某用户跨服务器去重后的在线 IP 数；超过 FreshnessWindow 的服务器记录不计入。
func (t *OnlineUsersTracker) ConnectionsByUser(userUUID string, now time.Time) int {
	if t == nil {
		return 0
	}
	return t.ConnectionsByUsers([]string{userUUID}, now)[userUUID]
}

// OnlineConnectionSummary 是在线连接汇总（监控页「集群连接负载」只读数据源）：
// Total 为跨服务器按 用户+IP 去重后的 IP 数（与用户列表 online_connections 口径一致）；
// DevicesTotal 为跨服务器按 用户+设备 去重后的在线设备数；ByServer / DevicesByServer
// 为各服务器内去重计数（节点间不去重，用于观察单节点负载；不可相加当全局数）。
type OnlineConnectionSummary struct {
	Total           int
	ByServer        map[int64]int
	DevicesTotal    int
	DevicesByServer map[int64]int
}

// ConnectionSummary 单次加锁汇总当前新鲜快照：Total 跨服务器按 用户+IP 去重，
// DevicesTotal 跨服务器按 用户+设备 去重，ByServer/DevicesByServer 逐节点计数
// （仅包含计数 > 0 的服务器）。空 tracker 返回非 nil 空 map。
func (t *OnlineUsersTracker) ConnectionSummary(now time.Time) OnlineConnectionSummary {
	summary := OnlineConnectionSummary{ByServer: map[int64]int{}, DevicesByServer: map[int64]int{}}
	if t == nil {
		return summary
	}
	seenIPs := make(map[string]map[string]struct{})
	seenDevices := make(map[string]map[string]struct{})
	t.mu.Lock()
	for serverID, byUser := range t.servers {
		updatedAt, ok := t.updatedAt[serverID]
		if !ok || now.Sub(updatedAt) > FreshnessWindow {
			continue
		}
		serverIPs := 0
		serverDevices := 0
		for userUUID, sources := range byUser {
			// 节点内按 用户+IP 做并集，不把同一用户多个来源的 IP 直接相加。
			serverIPSet := make(map[string]struct{})
			serverDevSet := make(map[string]struct{})
			globalIPs := seenIPs[userUUID]
			if globalIPs == nil {
				globalIPs = make(map[string]struct{})
				seenIPs[userUUID] = globalIPs
			}
			globalDevices := seenDevices[userUUID]
			if globalDevices == nil {
				globalDevices = make(map[string]struct{})
				seenDevices[userUUID] = globalDevices
			}
			for source, state := range sources {
				if state == nil || (len(state.IPs) == 0 && !state.RelayOnly) {
					continue
				}
				for ip := range state.IPs {
					serverIPSet[ip] = struct{}{}
					globalIPs[ip] = struct{}{}
				}
				if source != "" {
					serverDevSet[source] = struct{}{}
					globalDevices[source] = struct{}{}
				}
			}
			serverIPs += len(serverIPSet)
			serverDevices += len(serverDevSet)
		}
		if serverIPs > 0 {
			summary.ByServer[serverID] = serverIPs
		}
		if serverDevices > 0 {
			summary.DevicesByServer[serverID] = serverDevices
		}
	}
	t.mu.Unlock()
	for _, ips := range seenIPs {
		summary.Total += len(ips)
	}
	for _, devices := range seenDevices {
		summary.DevicesTotal += len(devices)
	}
	return summary
}

// ConnectionsByUsers 一次加锁批量返回多用户跨服务器去重后的在线 IP 数
// （O(S×U×IPs) 替换用户列表逐用户重复扫锁/扫描全部服务器）。缺失用户计数为 0。
func (t *OnlineUsersTracker) ConnectionsByUsers(userUUIDs []string, now time.Time) map[string]int {
	stats := t.StatsByUsers(userUUIDs, now)
	counts := make(map[string]int, len(userUUIDs))
	for userUUID, value := range stats {
		counts[userUUID] = value.IPs
	}
	return counts
}

// OnlineUserStats 是用户列表用的双读数聚合结果。
type OnlineUserStats struct {
	IPs             int       // 跨节点去重后的在线 IP 数
	Devices         int       // 跨节点去重后的在线设备数（仅已识别设备）
	UnidentifiedIPs int       // 未识别来源（旧订阅/无独立凭据）的在线 IP 数
	HasUnidentified bool      // 是否混有未识别来源
	HasSample       bool      // 是否存在该用户相关服务器的可信新鲜样本（否则前端显示 —）
	UpdatedAt       time.Time // 该用户相关服务器中最新新鲜快照时间（零值=无）
}

// StatsByUsers 一次加锁批量计算用户在线 IP/设备/未识别读数（全局样本口径，
// 兼容旧调用方/单测；面板列表/详情使用 StatsByUsersForServers 按用户相关服务器过滤）。
func (t *OnlineUsersTracker) StatsByUsers(userUUIDs []string, now time.Time) map[string]OnlineUserStats {
	return t.StatsByUsersForServers(userUUIDs, nil, now)
}

// StatsByUsersForServers 按每个用户实际相关的服务器集合计算在线读数：
//   - relevant 为 nil 时退回全局样本口径；
//   - relevant[userUUID] 存在时只统计该集合内的新鲜服务器（用户自己的节点
//     全过期而无关服务器新鲜时 HasSample=false，显示 — 而不是伪造 0）；
//   - 空集合（用户未分配节点/链路）无相关遥测样本，HasSample=false；
//   - UpdatedAt 只取相关服务器的新鲜快照时间。
func (t *OnlineUsersTracker) StatsByUsersForServers(userUUIDs []string, relevant map[string]map[int64]bool, now time.Time) map[string]OnlineUserStats {
	result := make(map[string]OnlineUserStats, len(userUUIDs))
	if t == nil || len(userUUIDs) == 0 {
		return result
	}
	wanted := make(map[string]struct{}, len(userUUIDs))
	for _, userUUID := range userUUIDs {
		result[userUUID] = OnlineUserStats{}
		wanted[userUUID] = struct{}{}
	}
	hasFreshSample := false
	ipSets := make(map[string]map[string]struct{}, len(wanted))
	deviceSets := make(map[string]map[string]struct{}, len(wanted))
	unidentifiedSets := make(map[string]map[string]struct{}, len(wanted))
	type sampleState struct {
		seen bool
		at   time.Time
	}
	samples := make(map[string]*sampleState, len(wanted))
	t.mu.Lock()
	for serverID, byUser := range t.servers {
		updatedAt, ok := t.updatedAt[serverID]
		if !ok || now.Sub(updatedAt) > FreshnessWindow {
			continue
		}
		hasFreshSample = true
		for userUUID := range wanted {
			restricted := false
			if relevant != nil {
				if allowed, hasRule := relevant[userUUID]; hasRule && len(allowed) > 0 {
					restricted = true
					if !allowed[serverID] {
						continue
					}
				}
			}
			_ = restricted
			state := samples[userUUID]
			if state == nil {
				state = &sampleState{}
				samples[userUUID] = state
			}
			if !state.seen || updatedAt.After(state.at) {
				state.seen = true
				state.at = updatedAt
			}
			sources := byUser[userUUID]
			if len(sources) == 0 {
				continue
			}
			ips := ipSets[userUUID]
			if ips == nil {
				ips = map[string]struct{}{}
				ipSets[userUUID] = ips
			}
			devices := deviceSets[userUUID]
			if devices == nil {
				devices = map[string]struct{}{}
				deviceSets[userUUID] = devices
			}
			unidentified := unidentifiedSets[userUUID]
			if unidentified == nil {
				unidentified = map[string]struct{}{}
				unidentifiedSets[userUUID] = unidentified
			}
			for source, sourceState := range sources {
				if sourceState == nil || (len(sourceState.IPs) == 0 && !sourceState.RelayOnly) {
					continue
				}
				for ip := range sourceState.IPs {
					ips[ip] = struct{}{}
					if source == "" {
						unidentified[ip] = struct{}{}
					}
				}
				if source != "" {
					devices[source] = struct{}{}
				}
			}
		}
	}
	t.mu.Unlock()
	for userUUID, stats := range result {
		stats.IPs = len(ipSets[userUUID])
		stats.Devices = len(deviceSets[userUUID])
		stats.UnidentifiedIPs = len(unidentifiedSets[userUUID])
		stats.HasUnidentified = stats.UnidentifiedIPs > 0
		if state := samples[userUUID]; state != nil && state.seen {
			stats.HasSample = true
			stats.UpdatedAt = state.at
		} else if relevant == nil || len(relevant[userUUID]) == 0 {
			// 用户未分配任何受管节点/链路时沿用全局样本口径（旧行为兼容）；
			// 有实际相关服务器但全部过期/未上报时严格按相关服务器判断。
			stats.HasSample = hasFreshSample
		}
		result[userUUID] = stats
	}
	return result
}

// OnlineIPObservation 是单个源 IP 的观测（含所在服务器与最后活跃来源）。
type OnlineIPObservation struct {
	IP             string
	Servers        []int64
	LastSeen       int64     // Xray 上报的最后活跃时间（Unix 秒）；0=旧 Agent 未上报
	LastReportedAt time.Time // 看到该 IP 的最新快照时间（用于“最近上报”）
}

// OnlineSourceObservations 是一个来源（设备或未识别）的观测聚合。
type OnlineSourceObservations struct {
	IPs            []OnlineIPObservation
	Servers        []int64   // 看到该来源的服务器（含仅中继可见的服务器）
	RelayOnly      bool      // 有在线证据但原始来源全部是可信中继（可见客户端 IP 为空）
	LastSeen       int64     // Xray LastSeen（含被过滤的中继地址上报值）
	LastReportedAt time.Time // 最新快照上报时间
}

// UserOnlineObservations 是单用户在线明细聚合：按设备公开 ID 分组 + 未识别来源。
type UserOnlineObservations struct {
	Devices      map[string]OnlineSourceObservations
	Unidentified OnlineSourceObservations
}

// DropDevice 立即移除某设备在所有服务器快照中的在线记录（撤销设备时调用，
// 无需等待下一个遥测周期；保留节点级其他用户/未识别来源）。返回是否有记录被移除。
func (t *OnlineUsersTracker) DropDevice(userUUID, publicID string) bool {
	if t == nil || userUUID == "" || publicID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	removed := false
	for _, byUser := range t.servers {
		sources := byUser[userUUID]
		if sources == nil {
			continue
		}
		if _, ok := sources[publicID]; ok {
			delete(sources, publicID)
			removed = true
		}
	}
	return removed
}

// SnapshotForUser 聚合某用户当前新鲜快照中的设备/未识别来源与 IP 对应关系。
// 仅中继可见的设备来源仍保留在线证据、所见服务器与上报时间（IPs 为空、RelayOnly=true）。
func (t *OnlineUsersTracker) SnapshotForUser(userUUID string, now time.Time) UserOnlineObservations {
	return t.SnapshotForUserForServers(userUUID, nil, now)
}

// SnapshotForUserForServers 同 SnapshotForUser，可按用户相关服务器集合过滤
// （allowed 为 nil 时不限制；空集合返回空观测）。
func (t *OnlineUsersTracker) SnapshotForUserForServers(userUUID string, allowed map[int64]bool, now time.Time) UserOnlineObservations {
	out := UserOnlineObservations{Devices: map[string]OnlineSourceObservations{}}
	if t == nil || userUUID == "" {
		return out
	}
	type ipAgg struct {
		servers        map[int64]struct{}
		lastSeen       int64
		lastReportedAt time.Time
	}
	type sourceAgg struct {
		ips            map[string]*ipAgg
		servers        map[int64]struct{}
		relayOnly      bool
		lastSeen       int64
		lastReportedAt time.Time
	}
	bySource := map[string]*sourceAgg{}
	t.mu.Lock()
	for serverID, byUser := range t.servers {
		updatedAt, ok := t.updatedAt[serverID]
		if !ok || now.Sub(updatedAt) > FreshnessWindow {
			continue
		}
		if allowed != nil && !allowed[serverID] {
			continue
		}
		sources := byUser[userUUID]
		for source, state := range sources {
			if state == nil || (len(state.IPs) == 0 && !state.RelayOnly) {
				continue
			}
			if state.RelayOnly && len(state.IPs) == 0 && source == "" {
				continue
			}
			agg := bySource[source]
			if agg == nil {
				agg = &sourceAgg{ips: map[string]*ipAgg{}, servers: map[int64]struct{}{}}
				bySource[source] = agg
			}
			agg.servers[serverID] = struct{}{}
			if state.RelayOnly && len(state.IPs) == 0 {
				agg.relayOnly = true
			}
			if state.LastSeen > agg.lastSeen {
				agg.lastSeen = state.LastSeen
			}
			if updatedAt.After(agg.lastReportedAt) {
				agg.lastReportedAt = updatedAt
			}
			for ip, lastSeen := range state.IPs {
				entry := agg.ips[ip]
				if entry == nil {
					entry = &ipAgg{servers: map[int64]struct{}{}, lastReportedAt: updatedAt}
					agg.ips[ip] = entry
				}
				entry.servers[serverID] = struct{}{}
				if lastSeen > entry.lastSeen {
					entry.lastSeen = lastSeen
				}
				if updatedAt.After(entry.lastReportedAt) {
					entry.lastReportedAt = updatedAt
				}
			}
		}
	}
	t.mu.Unlock()
	for source, agg := range bySource {
		obs := OnlineSourceObservations{}
		serverIDs := make([]int64, 0, len(agg.servers))
		for id := range agg.servers {
			serverIDs = append(serverIDs, id)
		}
		sort.Slice(serverIDs, func(i, j int) bool { return serverIDs[i] < serverIDs[j] })
		obs.Servers = serverIDs
		obs.LastReportedAt = agg.lastReportedAt
		for ip, entry := range agg.ips {
			servers := make([]int64, 0, len(entry.servers))
			for id := range entry.servers {
				servers = append(servers, id)
			}
			sort.Slice(servers, func(i, j int) bool { return servers[i] < servers[j] })
			obs.IPs = append(obs.IPs, OnlineIPObservation{
				IP: ip, Servers: servers, LastSeen: entry.lastSeen, LastReportedAt: entry.lastReportedAt,
			})
			if entry.lastSeen > obs.LastSeen {
				obs.LastSeen = entry.lastSeen
			}
			if entry.lastReportedAt.After(obs.LastReportedAt) {
				obs.LastReportedAt = entry.lastReportedAt
			}
		}
		if agg.lastSeen > obs.LastSeen {
			obs.LastSeen = agg.lastSeen
		}
		sort.Slice(obs.IPs, func(i, j int) bool { return obs.IPs[i].IP < obs.IPs[j].IP })
		obs.RelayOnly = len(obs.IPs) == 0 && agg.relayOnly
		if source == "" {
			out.Unidentified = obs
		} else {
			out.Devices[source] = obs
		}
	}
	return out
}

// ServerOnlineSnapshot 描述某服务器最近一次在线快照的新鲜度。
type ServerOnlineSnapshot struct {
	ServerID  int64
	UpdatedAt time.Time
	Fresh     bool
}

// Freshness 返回在线数据样本概况：是否存在新鲜样本、各服务器最近快照时间与是否过期。
func (t *OnlineUsersTracker) Freshness(now time.Time) (bool, []ServerOnlineSnapshot) {
	if t == nil {
		return false, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	hasFresh := false
	out := make([]ServerOnlineSnapshot, 0, len(t.lastSnapshots))
	for serverID, updatedAt := range t.lastSnapshots {
		fresh := now.Sub(updatedAt) <= FreshnessWindow
		if fresh {
			hasFresh = true
		}
		out = append(out, ServerOnlineSnapshot{ServerID: serverID, UpdatedAt: updatedAt, Fresh: fresh})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerID < out[j].ServerID })
	return hasFresh, out
}
