package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"lattix/backend/internal/store"
)

// 遥测 CQRS 写缓冲默认参数（var 便于测试压缩周期/阈值）。
var (
	telemetryFlushIntervalDefault     = 200 * time.Millisecond
	telemetryHighWaterServersDefault  = 64
	telemetryMaxFrozenSegmentsDefault = 64
)

// ErrTelemetryAggregatorStopped 表示聚合器已进入关停阶段，不再接受新遥测。
var ErrTelemetryAggregatorStopped = errors.New("dispatch: telemetry aggregator stopped")

// TelemetrySnapshot 是一次 Agent 遥测上报中需要异步/批量落库的部分。
type TelemetrySnapshot struct {
	ServerID           int64
	XrayVersion        string
	InstanceID         string
	Counters           []store.TrafficCounterSnapshot
	Metrics            *store.ServerMetrics
	LatencyProbeActive bool
	SampledAt          time.Time
}

// TelemetryAggregatorOptions 配置 TelemetryAggregator；零值回退默认参数。
type TelemetryAggregatorOptions struct {
	FlushInterval      time.Duration
	HighWaterServers   int
	MaxFrozenSegments  int
	Persist            func(ctx context.Context, batch store.TelemetryBatch) error
	OnMetricsCommitted func(ctx context.Context, serverID int64)
}

// TelemetryAggregatorStats 是聚合器运行统计（测试/排障用）。
type TelemetryAggregatorStats struct {
	FlushAttempts    int64
	FlushSuccesses   int64
	FlushFailures    int64
	PersistedServers int64
	PendingServers   int
	PendingSegments  int
}

// telemetryTrafficSnapshot 是某个计数器的一次绝对快照快照。
//
// 同一 (server, instance, counter) 的多个快照按时间顺序组成序列：
//   - 首帧快照作为起点段永久保留（DB 历史游标未知，可能高于首帧）；
//   - 每次计数器回退（Up 或 Down 变小）都会冻结旧尾段并追加一个不可变的重置段；
//   - 仅在非回退的递增帧上覆盖可变的尾段（mutable=true）。
//
// 该序列对任意未知的 DB 历史游标与 Store 逐帧结算 100% 数学等价：
// 例如 200→50→250 保留为 [200, 50, 250]，逐段增量合计 200+50+200=450；
// DB 游标为 200 且本批为 50→250 时保留 [50, 250]，增量 50+200=250
// （累计 450），不会把回退低谷 50 合并掉而丢失重置边界。
type telemetryTrafficSnapshot struct {
	counter    store.TrafficCounterSnapshot
	instanceID string
	sampledAt  time.Time
	mutable    bool
}

// telemetryKeyBuffer 是单个计数器键的快照序列。
type telemetryKeyBuffer struct {
	snapshots []telemetryTrafficSnapshot
}

func (k *telemetryKeyBuffer) ingest(counter store.TrafficCounterSnapshot, instanceID string, sampledAt time.Time, maxSnapshots int) {
	if len(k.snapshots) == 0 {
		k.snapshots = append(k.snapshots, telemetryTrafficSnapshot{
			counter: counter, instanceID: instanceID, sampledAt: sampledAt,
		})
		return
	}
	last := &k.snapshots[len(k.snapshots)-1]
	if last.instanceID != instanceID {
		// 实例切换：旧实例尾段冻结，新实例首帧作为不可变起点段保留。
		last.mutable = false
		k.snapshots = append(k.snapshots, telemetryTrafficSnapshot{
			counter: counter, instanceID: instanceID, sampledAt: sampledAt,
		})
		k.trim(maxSnapshots)
		return
	}
	if counter.Up == last.counter.Up && counter.Down == last.counter.Down {
		// 数值未变化：仅刷新可覆盖尾段的时间戳；起点/重置边界保持原采样时间。
		if last.mutable {
			last.sampledAt = sampledAt
		}
		return
	}
	if counter.Up < last.counter.Up || counter.Down < last.counter.Down {
		// 任一维度回退：冻结旧尾段（保留其原始 sampledAt，见 N2），
		// 并把回退点作为不可变重置段固定下来，后续递增只能写入新的 active 尾段。
		last.mutable = false
		k.snapshots = append(k.snapshots, telemetryTrafficSnapshot{
			counter: counter, instanceID: instanceID, sampledAt: sampledAt,
		})
		k.trim(maxSnapshots)
		return
	}
	// 单调递增：可覆盖尾段直接合并为最新值；若尾段是起点/重置边界则追加新的可覆盖尾段。
	if last.mutable {
		last.counter = counter
		last.sampledAt = sampledAt
		return
	}
	k.snapshots = append(k.snapshots, telemetryTrafficSnapshot{
		counter: counter, instanceID: instanceID, sampledAt: sampledAt, mutable: true,
	})
	k.trim(maxSnapshots)
}

func (k *telemetryKeyBuffer) trim(maxSnapshots int) {
	if maxSnapshots <= 0 {
		maxSnapshots = telemetryMaxFrozenSegmentsDefault
	}
	maxLen := maxSnapshots + 1
	if len(k.snapshots) <= maxLen {
		return
	}
	drop := len(k.snapshots) - maxLen
	log.Printf("dispatch: telemetry counter buffered %d snapshots, dropping %d oldest segments", len(k.snapshots), drop)
	k.snapshots = append([]telemetryTrafficSnapshot(nil), k.snapshots[drop:]...)
}

type telemetryMetricsSnapshot struct {
	metrics            store.ServerMetrics
	latencyProbeActive bool
}

type telemetryServerBuffer struct {
	version string
	metrics *telemetryMetricsSnapshot
	traffic map[string]*telemetryKeyBuffer
}

func (b *telemetryServerBuffer) ingestTraffic(instanceID string, counters []store.TrafficCounterSnapshot, sampledAt time.Time, maxFrozen int) {
	if instanceID == "" {
		return
	}
	if sampledAt.IsZero() {
		sampledAt = time.Now().UTC()
	} else {
		sampledAt = sampledAt.UTC()
	}
	if b.traffic == nil {
		b.traffic = make(map[string]*telemetryKeyBuffer)
	}
	for _, counter := range counters {
		// 与 store.applyTrafficSnapshotTx 的输入语义一致：负值忽略。
		if counter.Up < 0 || counter.Down < 0 {
			continue
		}
		key := store.TrafficCounterKey(counter)
		if key == "" {
			continue
		}
		kb := b.traffic[key]
		if kb == nil {
			kb = &telemetryKeyBuffer{}
			b.traffic[key] = kb
		}
		kb.ingest(counter, instanceID, sampledAt, maxFrozen)
	}
}

func (b *telemetryServerBuffer) snapshotCount() int {
	total := 0
	for _, kb := range b.traffic {
		total += len(kb.snapshots)
	}
	return total
}

// telemetryEntryGroup 把同一层中具有相同实例与采样时间的计数器合并为一个
// store.TelemetryTrafficEntry，避免按计数器逐条落库导致事务内 SQL 放大。
type telemetryEntryGroup struct {
	instanceID string
	sampledAt  time.Time
}

// buildTrafficEntries 按快照层号把各计数器的快照序列编织为 store 批次条目：
// 第 0 层包含所有计数器的起点快照，第 1 层包含各自的第二段快照……同一计数器
// 在条目中的出现顺序严格保持其快照时间顺序；不同计数器互不影响，跨维度共享
// 同层同时间戳的计数器可合并进同一事务条目。
func buildTrafficEntries(serverID int64, traffic map[string]*telemetryKeyBuffer) []store.TelemetryTrafficEntry {
	maxSnapshots := 0
	for _, kb := range traffic {
		if len(kb.snapshots) > maxSnapshots {
			maxSnapshots = len(kb.snapshots)
		}
	}
	if maxSnapshots == 0 {
		return nil
	}
	entries := make([]store.TelemetryTrafficEntry, 0, maxSnapshots)
	for layer := 0; layer < maxSnapshots; layer++ {
		groups := make(map[telemetryEntryGroup][]store.TrafficCounterSnapshot)
		for _, kb := range traffic {
			if layer >= len(kb.snapshots) {
				continue
			}
			snapshot := kb.snapshots[layer]
			group := telemetryEntryGroup{instanceID: snapshot.instanceID, sampledAt: snapshot.sampledAt}
			groups[group] = append(groups[group], snapshot.counter)
		}
		if len(groups) == 0 {
			continue
		}
		ordered := make([]telemetryEntryGroup, 0, len(groups))
		for group := range groups {
			ordered = append(ordered, group)
		}
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i].instanceID != ordered[j].instanceID {
				return ordered[i].instanceID < ordered[j].instanceID
			}
			return ordered[i].sampledAt.Before(ordered[j].sampledAt)
		})
		for _, group := range ordered {
			counters := groups[group]
			sort.Slice(counters, func(i, j int) bool {
				return store.TrafficCounterKey(counters[i]) < store.TrafficCounterKey(counters[j])
			})
			entries = append(entries, store.TelemetryTrafficEntry{
				ServerID: serverID, InstanceID: group.instanceID, Counters: counters, SampledAt: group.sampledAt,
			})
		}
	}
	return entries
}

// TelemetryAggregator 是控制面遥测 CQRS 写缓冲：立即更新实时读态（最新主机指标），
// 同时在内存中按服务器/维度合并待落库的版本、指标与流量快照；后台独立协程按周期
// 或高水位触发，在单个 SQLite 写事务内完成 group commit。落库失败时把整批数据
// 安全合并回缓冲等待下次重试，不阻塞 WS 读循环。
type TelemetryAggregator struct {
	opts TelemetryAggregatorOptions

	mu            sync.Mutex
	dirty         map[int64]*telemetryServerBuffer
	latestMetrics map[int64]store.ServerMetrics
	started       bool
	stopped       bool
	stats         TelemetryAggregatorStats

	flushMu sync.Mutex

	wake     chan struct{}
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	doneOnce sync.Once
}

// NewTelemetryAggregator 创建聚合器（未启动后台协程，需显式 Start）。
func NewTelemetryAggregator(opts TelemetryAggregatorOptions) *TelemetryAggregator {
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = telemetryFlushIntervalDefault
	}
	if opts.HighWaterServers <= 0 {
		opts.HighWaterServers = telemetryHighWaterServersDefault
	}
	if opts.MaxFrozenSegments <= 0 {
		opts.MaxFrozenSegments = telemetryMaxFrozenSegmentsDefault
	}
	return &TelemetryAggregator{
		opts:          opts,
		dirty:         make(map[int64]*telemetryServerBuffer),
		latestMetrics: make(map[int64]store.ServerMetrics),
		wake:          make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
	}
}

// Ingest 接收一份遥测快照：立即更新内存读态并把待落库数据合入脏缓冲。
// 非阻塞（仅短暂持锁），不会触发任何 SQLite 写入。
func (a *TelemetryAggregator) Ingest(snapshot TelemetrySnapshot) error {
	if a == nil {
		return fmt.Errorf("%w", ErrTelemetryAggregatorStopped)
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return ErrTelemetryAggregatorStopped
	}
	if snapshot.ServerID <= 0 {
		a.mu.Unlock()
		return fmt.Errorf("dispatch: invalid telemetry server id %d", snapshot.ServerID)
	}
	buf := a.dirty[snapshot.ServerID]
	if buf == nil {
		buf = &telemetryServerBuffer{}
		a.dirty[snapshot.ServerID] = buf
	}
	if snapshot.XrayVersion != "" {
		buf.version = snapshot.XrayVersion
	}
	if snapshot.Metrics != nil {
		metrics := *snapshot.Metrics
		buf.metrics = &telemetryMetricsSnapshot{metrics: metrics, latencyProbeActive: snapshot.LatencyProbeActive}
		// 实时读态：最新主机指标在写入缓冲时立即对内存读者可见。
		a.latestMetrics[snapshot.ServerID] = metrics
	}
	if snapshot.InstanceID != "" && len(snapshot.Counters) > 0 {
		sampledAt := snapshot.SampledAt
		if sampledAt.IsZero() {
			sampledAt = time.Now().UTC()
		}
		buf.ingestTraffic(snapshot.InstanceID, snapshot.Counters, sampledAt, a.opts.MaxFrozenSegments)
	}
	if buf.version == "" && buf.metrics == nil && len(buf.traffic) == 0 {
		delete(a.dirty, snapshot.ServerID)
	}
	dirtyServers := len(a.dirty)
	started := a.started
	highWater := a.opts.HighWaterServers
	a.mu.Unlock()
	if started && highWater > 0 && dirtyServers >= highWater {
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// LatestMetrics 返回该服务器最近一次上报的内存态主机指标（实时读态）。
func (a *TelemetryAggregator) LatestMetrics(serverID int64) (store.ServerMetrics, bool) {
	if a == nil {
		return store.ServerMetrics{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	metrics, ok := a.latestMetrics[serverID]
	return metrics, ok
}

// Pending 返回当前未落库的服务器数与计数器快照段数。
func (a *TelemetryAggregator) Pending() (servers int, segments int) {
	if a == nil {
		return 0, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, buf := range a.dirty {
		segments += buf.snapshotCount()
	}
	return len(a.dirty), segments
}

// Stats 返回聚合器运行统计快照。
func (a *TelemetryAggregator) Stats() TelemetryAggregatorStats {
	if a == nil {
		return TelemetryAggregatorStats{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	stats := a.stats
	stats.PendingServers = len(a.dirty)
	for _, buf := range a.dirty {
		stats.PendingSegments += buf.snapshotCount()
	}
	return stats
}

// Start 启动后台 group-commit worker（受 safeGo panic recover 保护）。
// 同一实例重复调用幂等；ctx 取消或 Stop 后 worker 退出。
func (a *TelemetryAggregator) Start(ctx context.Context) {
	if a == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.started || a.stopped {
		a.mu.Unlock()
		return
	}
	a.started = true
	interval := a.opts.FlushInterval
	a.mu.Unlock()
	safeGo("telemetry aggregator", func() {
		defer a.doneOnce.Do(func() { close(a.done) })
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.stopCh:
				return
			case <-ticker.C:
				a.flushSafely(ctx)
			case <-a.wake:
				// 脏服务器数达到高水位：立即提前刷盘，无需等待周期定时器。
				a.flushSafely(ctx)
			}
		}
	})
}

func (a *TelemetryAggregator) flushSafely(ctx context.Context) {
	runSafely("telemetry aggregator flush", func() {
		if err := a.flush(ctx); err != nil {
			log.Printf("dispatch: telemetry group commit failed, will retry: %v", err)
		}
	})
}

// Flush 同步刷出当前所有脏数据（单次批量事务）。失败时数据自动合并回缓冲并返回错误，
// 供调用方/测试确定性等待或重试。
func (a *TelemetryAggregator) Flush(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.flush(ctx)
}

type telemetryFlushPlan struct {
	batch          store.TelemetryBatch
	buffers        map[int64]*telemetryServerBuffer
	serverIDs      []int64
	metricsServers []int64
}

func (a *TelemetryAggregator) take() (telemetryFlushPlan, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.dirty) == 0 {
		return telemetryFlushPlan{}, false
	}
	ids := make([]int64, 0, len(a.dirty))
	for id := range a.dirty {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	plan := telemetryFlushPlan{
		buffers:   make(map[int64]*telemetryServerBuffer, len(ids)),
		serverIDs: ids,
	}
	for _, id := range ids {
		buf := a.dirty[id]
		delete(a.dirty, id)
		plan.buffers[id] = buf
		if buf.version != "" {
			plan.batch.ServerVersions = append(plan.batch.ServerVersions, store.TelemetryServerVersion{
				ServerID: id, XrayVersion: buf.version,
			})
		}
		if buf.metrics != nil {
			plan.batch.Metrics = append(plan.batch.Metrics, store.TelemetryMetricsEntry{
				ServerID: id, Metrics: buf.metrics.metrics, LatencyProbeActive: buf.metrics.latencyProbeActive,
			})
			plan.metricsServers = append(plan.metricsServers, id)
		}
		plan.batch.Traffic = append(plan.batch.Traffic, buildTrafficEntries(id, buf.traffic)...)
	}
	return plan, true
}

func (a *TelemetryAggregator) flush(ctx context.Context) error {
	a.flushMu.Lock()
	plan, ok := a.take()
	if !ok {
		a.flushMu.Unlock()
		return nil
	}
	a.mu.Lock()
	a.stats.FlushAttempts++
	a.mu.Unlock()

	var persistErr error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				persistErr = fmt.Errorf("telemetry persist panic: %v", recovered)
				logRecoveredPanic("telemetry aggregator persist", recovered)
			}
		}()
		if a.opts.Persist != nil {
			persistErr = a.opts.Persist(ctx, plan.batch)
		}
	}()
	if persistErr != nil {
		a.mergeBack(plan)
		a.mu.Lock()
		a.stats.FlushFailures++
		a.mu.Unlock()
		a.flushMu.Unlock()
		return persistErr
	}

	a.mu.Lock()
	a.stats.FlushSuccesses++
	a.stats.PersistedServers += int64(len(plan.serverIDs))
	a.mu.Unlock()
	a.flushMu.Unlock()

	if callback := a.opts.OnMetricsCommitted; callback != nil {
		for _, serverID := range plan.metricsServers {
			id := serverID
			runSafely("telemetry metrics callback", func() {
				callback(ctx, id)
			})
		}
	}
	return nil
}

// mergeBack 把一次失败落库的整批数据按时间顺序合并回当前缓冲：
// 旧批次的全部快照边界原样保留在前，期间新到的快照序列逐条喂入并保持
// 起点段/重置边界不可被后续递增覆盖，保证流量累计不丢失。
func (a *TelemetryAggregator) mergeBack(plan telemetryFlushPlan) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range plan.serverIDs {
		old := plan.buffers[id]
		current := a.dirty[id]
		a.dirty[id] = mergeTelemetryBuffers(old, current, a.opts.MaxFrozenSegments)
	}
}

func mergeTelemetryBuffers(old, current *telemetryServerBuffer, maxSnapshots int) *telemetryServerBuffer {
	if old == nil {
		return current
	}
	if current == nil {
		return old
	}
	merged := &telemetryServerBuffer{}
	if current.version != "" {
		merged.version = current.version
	} else {
		merged.version = old.version
	}
	if current.metrics != nil {
		merged.metrics = current.metrics
	} else {
		merged.metrics = old.metrics
	}
	merged.traffic = make(map[string]*telemetryKeyBuffer, len(old.traffic)+len(current.traffic))
	for key, kb := range old.traffic {
		merged.traffic[key] = &telemetryKeyBuffer{
			snapshots: append([]telemetryTrafficSnapshot(nil), kb.snapshots...),
		}
	}
	keys := make([]string, 0, len(current.traffic))
	for key := range current.traffic {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		currentKB := current.traffic[key]
		target := merged.traffic[key]
		if target == nil {
			target = &telemetryKeyBuffer{}
			merged.traffic[key] = target
		}
		// 按时间顺序重放新批次的快照序列；ingest 会自动保留旧尾段/重置边界。
		for _, snapshot := range currentKB.snapshots {
			target.ingest(snapshot.counter, snapshot.instanceID, snapshot.sampledAt, maxSnapshots)
		}
	}
	return merged
}

// Stop 停止后台 worker 并把剩余脏数据全部同步刷完（store 关闭前调用，确保零流量丢失）。
// 收敛顺序（N4）：先停 ticker/worker（此窗口内新到遥测继续入缓冲而不丢弃），再循环
// Flush 直到缓冲为空，并在持有状态锁时原子地关闭接收；关闭后 Ingest 返回
// ErrTelemetryAggregatorStopped。
func (a *TelemetryAggregator) Stop(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return nil
	}
	started := a.started
	a.mu.Unlock()

	// 1. 先停止后台 ticker/worker；接收端保持开放，避免关停窗口内新解包遥测被丢弃。
	a.stopOnce.Do(func() { close(a.stopCh) })
	if started {
		select {
		case <-a.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// 2. 循环最终 Flush：若刷盘期间仍有新遥测入缓冲，下一轮继续刷，直至缓冲为空后
	// 在同一把锁内标记 stopped 关闭接收，确保不会遗漏关停窗口内已解包的数据。
	for {
		if err := a.Flush(ctx); err != nil {
			return err
		}
		a.mu.Lock()
		if len(a.dirty) == 0 {
			a.stopped = true
			a.mu.Unlock()
			return nil
		}
		a.mu.Unlock()
	}
}
