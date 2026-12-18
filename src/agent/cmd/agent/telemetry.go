package main

import (
	"bufio"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"lattix/agent/internal/xray"
	"lattix/shared"
)

// telemetryManager 是 telemetry 对 xray.Manager 的依赖视图（便于测试注入 fake）。
type telemetryManager interface {
	Version() (string, bool)
	StatsInstanceID() string
	QueryStats() (map[string]int64, error)
	QueryOnlineUsers() ([]shared.OnlineUserStat, error)
}

// telemetry 采集周期遥测（§13）：xray 版本/运行状态、主机指标（/proc）、
// xray 绝对流量计数器（出口 node、每跳 forward 与用户维度）与在线用户快照。
type telemetry struct {
	mgr telemetryManager

	lastCPUIdle, lastCPUTot uint64
	cpuPrimed               bool
	lastNetworkInterface    string
	lastNetworkTX           uint64
	lastNetworkRX           uint64
	lastNetworkAt           time.Time
	latency                 func() (*float64, bool)
}

func newTelemetry(mgr *xray.Manager, latency func() (*float64, bool)) *telemetry {
	return &telemetry{mgr: mgr, latency: latency}
}

// collect 组装一帧遥测载荷。
func (t *telemetry) collect() shared.TelemetryPayload {
	ver, running := t.mgr.Version()
	return shared.TelemetryPayload{
		XrayVersion:    ver,
		XrayRunning:    running,
		XrayInstanceID: t.mgr.StatsInstanceID(),
		Host:           t.hostMetrics(),
		Traffic:        t.trafficCounters(),
		OnlineUsers:    t.onlineUsers(),
	}
}

// onlineUsers 采集在线用户快照（§13 遥测）。xray 无 GetUsersStats 时 hot client 回退
// 旧 API；仅当核心连在线用户 API 都没有（Unimplemented 等）时才记录日志并静默降级（返回 nil）。
func (t *telemetry) onlineUsers() []shared.OnlineUserStat {
	users, err := t.mgr.QueryOnlineUsers()
	if err != nil {
		log.Printf("telemetry: query online users: %v", err)
		return nil
	}
	return users
}

func (t *telemetry) trafficCounters() []shared.TrafficCounter {
	cur, err := t.mgr.QueryStats()
	if err != nil {
		return nil
	}
	return aggregateTrafficCounters(cur)
}

// chainForwardTagPrefix 是 forward 跳 inbound 的 stats 名前缀，
// 由 shared.ChainForwardTag 的 chainfwd_%d 推导，避免与 tag 生成端漂移。
var chainForwardTagPrefix = strings.TrimSuffix(shared.ChainForwardTag(0), "0")

func aggregateTrafficCounters(cur map[string]int64) []shared.TrafficCounter {
	type key struct {
		nodeID     int64
		endpointID int64
		hopID      int64
		user       string
	}
	agg := map[key]*shared.TrafficCounter{}
	for name, v := range cur {
		parts := strings.Split(name, ">>>")
		if len(parts) != 4 || parts[2] != "traffic" {
			continue
		}
		k := key{}
		switch parts[0] {
		case "inbound":
			switch {
			case strings.HasPrefix(parts[1], "node_"):
				k.nodeID, _ = strconv.ParseInt(strings.TrimPrefix(parts[1], "node_"), 10, 64)
			case strings.HasPrefix(parts[1], chainForwardTagPrefix):
				k.hopID, _ = strconv.ParseInt(strings.TrimPrefix(parts[1], chainForwardTagPrefix), 10, 64)
			case strings.HasPrefix(parts[1], "shared_endpoint_"):
				k.endpointID, _ = strconv.ParseInt(strings.TrimPrefix(parts[1], "shared_endpoint_"), 10, 64)
			}
			if k.nodeID <= 0 && k.hopID <= 0 && k.endpointID <= 0 {
				continue
			}
		case "user":
			k.user = parts[1]
		default:
			continue
		}
		counter := agg[k]
		if counter == nil {
			counter = &shared.TrafficCounter{NodeID: k.nodeID, EndpointID: k.endpointID, HopID: k.hopID, User: k.user}
			agg[k] = counter
		}
		switch parts[3] {
		case "uplink":
			counter.Up += v
		case "downlink":
			counter.Down += v
		}
	}
	out := make([]shared.TrafficCounter, 0, len(agg))
	for _, counter := range agg {
		out = append(out, *counter)
	}
	return out
}

// hostMetrics 从 /proc 采集负载、内存与 CPU 使用率（CPU 为两次采样区间值，首帧为 0）。
func (t *telemetry) hostMetrics() *shared.HostMetrics {
	m := &shared.HostMetrics{}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) >= 3 {
			m.Load1, _ = strconv.ParseFloat(f[0], 64)
			m.Load5, _ = strconv.ParseFloat(f[1], 64)
			m.Load15, _ = strconv.ParseFloat(f[2], 64)
		}
	}
	var memTotal, memAvail uint64
	if f, err := os.Open("/proc/meminfo"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 {
				continue
			}
			v, _ := strconv.ParseUint(fields[1], 10, 64)
			switch fields[0] {
			case "MemTotal:":
				memTotal = v * 1024
			case "MemAvailable:":
				memAvail = v * 1024
			}
		}
	}
	m.MemTotal = memTotal
	if memTotal > memAvail {
		m.MemUsed = memTotal - memAvail
	}
	if idle, total, ok := readCPUTicks(); ok {
		if t.cpuPrimed && total > t.lastCPUTot {
			dTotal := total - t.lastCPUTot
			dIdle := idle - t.lastCPUIdle
			value := float64(dTotal-dIdle) / float64(dTotal) * 100
			m.CPUPercent = &value
		}
		t.lastCPUIdle, t.lastCPUTot, t.cpuPrimed = idle, total, true
	}
	if total, used, ok := rootDiskUsage(); ok {
		m.DiskTotal, m.DiskUsed = total, used
	}
	if uptime, ok := systemUptime(); ok {
		m.UptimeSeconds = uptime
	}
	t.collectNetwork(m)
	if t.latency != nil {
		latency, active := t.latency()
		m.LatencyMS = latency
		m.LatencyProbeActive = &active
	}
	return m
}

func (t *telemetry) collectNetwork(m *shared.HostMetrics) {
	iface := defaultRouteInterface()
	if iface == "" {
		return
	}
	rx, tx, ok := networkCounters(iface)
	if !ok {
		return
	}
	now := time.Now()
	m.NetworkInterface = iface
	m.NetworkTXBytes = tx
	m.NetworkRXBytes = rx
	if iface == t.lastNetworkInterface && !t.lastNetworkAt.IsZero() &&
		tx >= t.lastNetworkTX && rx >= t.lastNetworkRX {
		elapsed := now.Sub(t.lastNetworkAt).Seconds()
		if elapsed > 0 {
			txRate := float64(tx-t.lastNetworkTX) / elapsed
			rxRate := float64(rx-t.lastNetworkRX) / elapsed
			m.NetworkTXBPS = &txRate
			m.NetworkRXBPS = &rxRate
		}
	}
	t.lastNetworkInterface = iface
	t.lastNetworkTX = tx
	t.lastNetworkRX = rx
	t.lastNetworkAt = now
}

func rootDiskUsage() (total, used uint64, ok bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/", &stat); err != nil {
		return 0, 0, false
	}
	total = stat.Blocks * uint64(stat.Bsize)
	free := stat.Bfree * uint64(stat.Bsize)
	if total >= free {
		used = total - free
	}
	return total, used, total > 0
}

func systemUptime() (uint64, bool) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, false
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || value < 0 {
		return 0, false
	}
	return uint64(value), true
}

func defaultRouteInterface() string {
	if iface := ipv4DefaultRouteInterface(); iface != "" {
		return iface
	}
	return ipv6DefaultRouteInterface()
}

func ipv4DefaultRouteInterface() string {
	file, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer file.Close()
	bestIface := ""
	bestMetric := uint64(^uint64(0))
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 8 || fields[1] != "00000000" || ignoredNetworkInterface(fields[0]) {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 64)
		if err != nil || flags&1 == 0 {
			continue
		}
		metric, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			continue
		}
		if metric < bestMetric {
			bestIface, bestMetric = fields[0], metric
		}
	}
	return bestIface
}

func ipv6DefaultRouteInterface() string {
	file, err := os.Open("/proc/net/ipv6_route")
	if err != nil {
		return ""
	}
	defer file.Close()
	zeroDestination := strings.Repeat("0", 32)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 || fields[0] != zeroDestination || fields[1] != "00" {
			continue
		}
		iface := fields[len(fields)-1]
		if !ignoredNetworkInterface(iface) {
			return iface
		}
	}
	return ""
}

func ignoredNetworkInterface(name string) bool {
	if name == "" || name == "lo" {
		return true
	}
	for _, prefix := range []string{"docker", "veth", "br-", "virbr", "tun", "tap"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func networkCounters(iface string) (rx, tx uint64, ok bool) {
	read := func(name string) (uint64, bool) {
		data, err := os.ReadFile(filepath.Join("/sys/class/net", iface, "statistics", name))
		if err != nil {
			return 0, false
		}
		value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		return value, err == nil
	}
	rx, rxOK := read("rx_bytes")
	tx, txOK := read("tx_bytes")
	return rx, tx, rxOK && txOK
}

// readCPUTicks 读取 /proc/stat 首行的 idle 与总 tick 数。
func readCPUTicks() (idle, total uint64, ok bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	fields := strings.Fields(line) // cpu user nice system idle iowait irq softirq steal ...
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i, f := range fields[1:] {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		if i == 3 || i == 4 { // idle + iowait
			idle += v
		}
	}
	return idle, total, true
}

// telemetryFrameReserve 为信封字段（kind/type/request_id/trace_id 等）预留的空间。
const telemetryFrameReserve = 1024

// telemetryPayloadLimit 是单帧 data 载荷上限（var 便于测试压缩）。
var telemetryPayloadLimit = maxWSMessageBytes - telemetryFrameReserve

func telemetryEnvelopeFor(payload shared.TelemetryPayload) shared.Envelope {
	messageID := shared.NewMessageID()
	return shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		RequestID: messageID, TraceID: messageID,
		Data: mustJSON(payload),
	}
}

// buildTelemetryEnvelope 返回首批遥测帧（兼容单帧调用方）。
func buildTelemetryEnvelope(payload shared.TelemetryPayload) shared.Envelope {
	frames := buildTelemetryEnvelopes(payload)
	if len(frames) == 0 {
		return telemetryEnvelopeFor(shared.TelemetryPayload{
			XrayVersion: payload.XrayVersion, XrayRunning: payload.XrayRunning,
			XrayInstanceID: payload.XrayInstanceID,
		})
	}
	return frames[0]
}

// telemetryTrafficFieldOverhead 是空 traffic 数组字段在 JSON 中的固定开销（`,"traffic":[]`）。
const telemetryTrafficFieldOverhead = len(`,"traffic":[]`)

// jsonInt64Len 返回有符号 64 位整数的十进制 JSON 字节数（含负号）。
func jsonInt64Len(v int64) int {
	if v == 0 {
		return 1
	}
	n := 0
	u := uint64(v)
	if v < 0 {
		n = 1
		u = uint64(-(v + 1)) + 1 // 避免 math.MinInt64 取反溢出
	}
	for u > 0 {
		n++
		u /= 10
	}
	return n
}

// trafficCounterJSONSize 以 O(1) 计算单条 TrafficCounter 的 JSON 字节数，
// 与 encoding/json 实际输出一致（含字段顺序/omitempty/字符串转义）。
func trafficCounterJSONSize(c shared.TrafficCounter) int {
	size := 2 // "{}"
	first := true
	add := func(field string, valueLen int) {
		if !first {
			size++ // 逗号
		}
		first = false
		size += len(field) + 1 + valueLen // "field":value
	}
	if c.NodeID != 0 {
		add(`"node_id"`, jsonInt64Len(c.NodeID))
	}
	if c.EndpointID != 0 {
		add(`"endpoint_id"`, jsonInt64Len(c.EndpointID))
	}
	if c.HopID != 0 {
		add(`"hop_id"`, jsonInt64Len(c.HopID))
	}
	if c.User != "" {
		raw, _ := json.Marshal(c.User)
		add(`"user"`, len(raw))
	}
	add(`"up"`, jsonInt64Len(c.Up))
	add(`"down"`, jsonInt64Len(c.Down))
	return size
}

type telemetryFrameSpec struct {
	start, end int
	host       bool
	online     bool
}

// buildTelemetryEnvelopes 将遥测载荷分批组装为多个不超过对端安全上限的帧：
//   - 使用 O(n) 字节预算累加：基础空帧/可选 Host/OnlineUsers 开销一次性测量，
//     每条 traffic 计数器按精确 JSON 字节数累计，超预算即落批；
//   - 每个批次仅在落批时做一次最终 json.Marshal 校验，极少数估算边界超限时
//     递归二分切分并保留全部计数器，绝不丢弃尾部 traffic；
//   - Host 放入首帧，OnlineUsers 全量快照只放入某一帧（保持面板替换语义）；
//   - 仅当单条 traffic 计数器或 online_users 快照本身异常超大无法装入单帧时告警。
func buildTelemetryEnvelopes(payload shared.TelemetryPayload) []shared.Envelope {
	limit := telemetryPayloadLimit
	if limit <= 0 || limit > maxWSMessageBytes-telemetryFrameReserve {
		limit = maxWSMessageBytes - telemetryFrameReserve
	}
	base := shared.TelemetryPayload{
		XrayVersion: payload.XrayVersion, XrayRunning: payload.XrayRunning,
		XrayInstanceID: payload.XrayInstanceID,
	}
	baseBytes := telemetryPayloadBytes(base)

	hostKept := false
	hostExtra := 0
	if payload.Host != nil {
		withHost := base
		withHost.Host = payload.Host
		hostExtra = telemetryPayloadBytes(withHost) - baseBytes
		if hostExtra > 0 && baseBytes+hostExtra <= limit {
			hostKept = true
		} else {
			hostExtra = 0
		}
	}

	onlineUsers := payload.OnlineUsers
	includeOnline := false
	onlineExtra := 0
	if onlineUsers != nil {
		withOnline := base
		withOnline.OnlineUsers = onlineUsers
		onlineExtra = telemetryPayloadBytes(withOnline) - baseBytes
		if baseBytes+onlineExtra <= limit {
			includeOnline = true
		} else {
			log.Printf("telemetry: online_users snapshot too large (%d bytes > per-frame limit %d), omitted from this cycle",
				baseBytes+onlineExtra, limit)
			onlineUsers = nil
		}
	}

	traffic := append([]shared.TrafficCounter(nil), payload.Traffic...)
	sort.SliceStable(traffic, func(i, j int) bool {
		a, b := traffic[i], traffic[j]
		if a.NodeID != b.NodeID {
			return a.NodeID < b.NodeID
		}
		if a.EndpointID != b.EndpointID {
			return a.EndpointID < b.EndpointID
		}
		if a.HopID != b.HopID {
			return a.HopID < b.HopID
		}
		return a.User < b.User
	})

	specs := make([]telemetryFrameSpec, 0, 1)
	i := 0
	currentStart := 0
	currentTrafficBytes := 0
	currentHasHost := hostKept
	for i < len(traffic) {
		itemBytes := trafficCounterJSONSize(traffic[i])
		fieldBytes := telemetryTrafficFieldOverhead + itemBytes
		if currentTrafficBytes > 0 {
			fieldBytes = currentTrafficBytes + 1 + itemBytes // 逗号分隔
		}
		hostBudget := 0
		if currentHasHost {
			hostBudget = hostExtra
		}
		if baseBytes+hostBudget+fieldBytes <= limit {
			currentTrafficBytes = fieldBytes
			i++
			continue
		}
		if i > currentStart {
			specs = append(specs, telemetryFrameSpec{start: currentStart, end: i, host: currentHasHost})
			currentStart = i
			currentTrafficBytes = 0
			currentHasHost = false
			continue
		}
		if currentHasHost {
			specs = append(specs, telemetryFrameSpec{start: currentStart, end: currentStart, host: true})
			currentHasHost = false
			continue
		}
		// 单条 counter 自身体积超过帧限（异常超大字段）：告警并跳过。
		log.Printf("telemetry: drop anomalously oversized traffic counter node=%d endpoint=%d hop=%d user_present=%t (limit=%d)",
			traffic[i].NodeID, traffic[i].EndpointID, traffic[i].HopID, traffic[i].User != "", limit)
		i++
		currentStart = i
		currentTrafficBytes = 0
	}

	hasCurrentTraffic := i > currentStart
	if includeOnline {
		currentBytes := baseBytes + currentTrafficBytes
		if currentHasHost {
			currentBytes += hostExtra
		}
		if (hasCurrentTraffic || currentHasHost) && currentBytes+onlineExtra <= limit {
			specs = append(specs, telemetryFrameSpec{start: currentStart, end: i, host: currentHasHost, online: true})
		} else {
			if hasCurrentTraffic || currentHasHost {
				specs = append(specs, telemetryFrameSpec{start: currentStart, end: i, host: currentHasHost})
			}
			specs = append(specs, telemetryFrameSpec{start: i, end: i, online: true})
		}
	} else if hasCurrentTraffic || currentHasHost {
		specs = append(specs, telemetryFrameSpec{start: currentStart, end: i, host: currentHasHost})
	} else if len(specs) == 0 {
		specs = append(specs, telemetryFrameSpec{start: i, end: i})
	}

	frameFor := func(spec telemetryFrameSpec) shared.TelemetryPayload {
		frame := base
		if spec.host && hostKept {
			frame.Host = payload.Host
		}
		if spec.end > spec.start {
			frame.Traffic = traffic[spec.start:spec.end]
		}
		if spec.online && includeOnline {
			frame.OnlineUsers = onlineUsers
		}
		return frame
	}

	payloads := make([]shared.TelemetryPayload, 0, len(specs))
	var materialize func(spec telemetryFrameSpec)
	materialize = func(spec telemetryFrameSpec) {
		frame := frameFor(spec)
		if telemetryPayloadBytes(frame) <= limit {
			payloads = append(payloads, frame)
			return
		}
		// 估算边界兜底（极少数字段转义/边界情况）：二分切分并保留全部计数器。
		if spec.end > spec.start {
			if spec.host {
				best := spec.start
				lo, hi := spec.start+1, spec.end
				for lo <= hi {
					mid := (lo + hi) / 2
					candidate := frameFor(telemetryFrameSpec{start: spec.start, end: mid, host: true})
					if telemetryPayloadBytes(candidate) <= limit {
						best = mid
						lo = mid + 1
					} else {
						hi = mid - 1
					}
				}
				if best > spec.start {
					materialize(telemetryFrameSpec{start: spec.start, end: best, host: true})
					materialize(telemetryFrameSpec{start: best, end: spec.end, online: spec.online})
					return
				}
				materialize(telemetryFrameSpec{start: spec.start, end: spec.start, host: true})
				materialize(telemetryFrameSpec{start: spec.start, end: spec.end, online: spec.online})
				return
			}
			best := spec.start
			lo, hi := spec.start+1, spec.end
			for lo <= hi {
				mid := (lo + hi) / 2
				candidate := frameFor(telemetryFrameSpec{start: spec.start, end: mid})
				if telemetryPayloadBytes(candidate) <= limit {
					best = mid
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			if best > spec.start {
				materialize(telemetryFrameSpec{start: spec.start, end: best})
				materialize(telemetryFrameSpec{start: best, end: spec.end, online: spec.online})
				return
			}
			// 单条 counter 无法装入空帧：告警并跳过该条，余下继续保留。
			log.Printf("telemetry: drop anomalously oversized traffic counter node=%d endpoint=%d hop=%d user_present=%t (limit=%d)",
				traffic[spec.start].NodeID, traffic[spec.start].EndpointID, traffic[spec.start].HopID, traffic[spec.start].User != "", limit)
			if spec.end-spec.start > 1 {
				materialize(telemetryFrameSpec{start: spec.start + 1, end: spec.end, online: spec.online})
			} else if spec.online {
				materialize(telemetryFrameSpec{start: spec.end, end: spec.end, online: true})
			}
			return
		}
		if spec.online {
			if spec.host {
				materialize(telemetryFrameSpec{start: spec.start, end: spec.end, host: true})
				materialize(telemetryFrameSpec{start: spec.start, end: spec.end, online: true})
				return
			}
			log.Printf("telemetry: online_users snapshot too large (%d bytes > per-frame limit %d), omitted", telemetryPayloadBytes(frame), limit)
			return
		}
		payloads = append(payloads, base)
	}

	for _, spec := range specs {
		materialize(spec)
	}

	envelopes := make([]shared.Envelope, 0, len(payloads))
	for _, frame := range payloads {
		env := telemetryEnvelopeFor(frame)
		raw, err := json.Marshal(env)
		if err != nil {
			log.Printf("telemetry: drop unencodable frame: %v", err)
			continue
		}
		if len(raw) > maxWSMessageBytes {
			log.Printf("telemetry: drop frame exceeding wire limit (%d > %d bytes)", len(raw), maxWSMessageBytes)
			continue
		}
		envelopes = append(envelopes, env)
	}
	return envelopes
}

func telemetryPayloadBytes(payload shared.TelemetryPayload) int {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0
	}
	return len(raw)
}

// logTelemetryError 记录遥测发送失败（连接断开时外层重连会重建遥测循环）。
func logTelemetryError(err error) {
	log.Printf("telemetry: %v", err)
}
