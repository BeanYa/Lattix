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

// telemetryTrafficSegment 是一段同一 xray 实例的绝对计数器快照。
// 同一实例内单调递增的帧直接合并为最新值（游标折算等价于增量累加）；
// 仅在实例切换或同一计数器回退时保留旧段，保证与逐帧落库完全等价、不丢流量。
type telemetryTrafficSegment struct {
	instanceID string
	counters   map[string]store.TrafficCounterSnapshot
	sampledAt  time.Time
}

type telemetryMetricsSnapshot struct {
	metrics            store.ServerMetrics
	latencyProbeActive bool
}

type telemetryServerBuffer struct {
	version  string
	metrics  *telemetryMetricsSnapshot
	segments []telemetryTrafficSegment
}

func (b *telemetryServerBuffer) ingestTraffic(instanceID string, counters []store.TrafficCounterSnapshot, sampledAt time.Time, maxFrozen int) {
	if instanceID == "" {
		return
	}
	valid := make([]store.TrafficCounterSnapshot, 0, len(counters))
	for _, counter := range counters {
		// 与 store.applyTrafficSnapshotTx 的输入语义一致：负值忽略。
		if counter.Up < 0 || counter.Down < 0 {
			continue
		}
		if store.TrafficCounterKey(counter) == "" {
			continue
		}
		valid = append(valid, counter)
	}
	if len(valid) == 0 {
		return
	}
	if len(b.segments) == 0 {
		b.segments = append(b.segments, telemetryTrafficSegment{
			instanceID: instanceID, counters: make(map[string]store.TrafficCounterSnapshot), sampledAt: sampledAt,
		})
	} else {
		last := &b.segments[len(b.segments)-1]
		if last.instanceID != instanceID {
			b.segments = append(b.segments, telemetryTrafficSegment{
				instanceID: instanceID, counters: make(map[string]store.TrafficCounterSnapshot), sampledAt: sampledAt,
			})
		} else if sampledAt.After(last.sampledAt) {
			last.sampledAt = sampledAt
		}
	}
	activeIndex := len(b.segments) - 1
	for _, counter := range valid {
		key := store.TrafficCounterKey(counter)
		prev, ok := b.segments[activeIndex].counters[key]
		if ok && (counter.Up < prev.Up || counter.Down < prev.Down) {
			// 同一实例内计数器回退（重置）：保留旧的一段，保证与逐帧落库语义一致。
			frozen := telemetryTrafficSegment{
				instanceID: b.segments[activeIndex].instanceID,
				counters:   map[string]store.TrafficCounterSnapshot{key: prev},
				sampledAt:  b.segments[activeIndex].sampledAt,
			}
			b.segments = append(b.segments, telemetryTrafficSegment{})
			copy(b.segments[activeIndex+1:], b.segments[activeIndex:])
			b.segments[activeIndex] = frozen
			activeIndex++
		}
		b.segments[activeIndex].counters[key] = counter
	}
	b.trimSegments(maxFrozen)
}

func (b *telemetryServerBuffer) ingestSegment(seg telemetryTrafficSegment, maxFrozen int) {
	if seg.instanceID == "" || len(seg.counters) == 0 {
		return
	}
	counters := make([]store.TrafficCounterSnapshot, 0, len(seg.counters))
	for _, counter := range seg.counters {
		counters = append(counters, counter)
	}
	sort.Slice(counters, func(i, j int) bool {
		return store.TrafficCounterKey(counters[i]) < store.TrafficCounterKey(counters[j])
	})
	b.ingestTraffic(seg.instanceID, counters, seg.sampledAt, maxFrozen)
}

func (b *telemetryServerBuffer) trimSegments(maxFrozen int) {
	if maxFrozen <= 0 {
		maxFrozen = telemetryMaxFrozenSegmentsDefault
	}
	// 最后一段是当前活跃段，其余为冻结段。
	maxSegments := maxFrozen + 1
	if len(b.segments) <= maxSegments {
		return
	}
	drop := len(b.segments) - maxSegments
	log.Printf("dispatch: telemetry buffer exceeded %d frozen segments, dropping %d oldest segments", maxFrozen, drop)
	b.segments = append([]telemetryTrafficSegment(nil), b.segments[drop:]...)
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
	if buf.version == "" && buf.metrics == nil && len(buf.segments) == 0 {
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

// Pending 返回当前未落库的服务器数与流量段数。
func (a *TelemetryAggregator) Pending() (servers int, segments int) {
	if a == nil {
		return 0, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, buf := range a.dirty {
		segments += len(buf.segments)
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
		stats.PendingSegments += len(buf.segments)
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
		for _, seg := range buf.segments {
			if len(seg.counters) == 0 {
				continue
			}
			counters := make([]store.TrafficCounterSnapshot, 0, len(seg.counters))
			for _, counter := range seg.counters {
				counters = append(counters, counter)
			}
			sort.Slice(counters, func(i, j int) bool {
				return store.TrafficCounterKey(counters[i]) < store.TrafficCounterKey(counters[j])
			})
			plan.batch.Traffic = append(plan.batch.Traffic, store.TelemetryTrafficEntry{
				ServerID: id, InstanceID: seg.instanceID, Counters: counters, SampledAt: seg.sampledAt,
			})
		}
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
// 同一实例单调递增的新值直接覆盖旧值（游标仍停在旧位置，下次折算自然包含全部增量）；
// 实例切换或计数器回退则保留旧段再追加新段，保证流量累计不丢失。
func (a *TelemetryAggregator) mergeBack(plan telemetryFlushPlan) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range plan.serverIDs {
		old := plan.buffers[id]
		current := a.dirty[id]
		a.dirty[id] = mergeTelemetryBuffers(old, current, a.opts.MaxFrozenSegments)
	}
}

func mergeTelemetryBuffers(old, current *telemetryServerBuffer, maxFrozen int) *telemetryServerBuffer {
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
	// 旧段原样保留在前；把期间新到的段按时间顺序喂入合并逻辑。
	merged.segments = append([]telemetryTrafficSegment(nil), old.segments...)
	for _, seg := range current.segments {
		merged.ingestSegment(seg, maxFrozen)
	}
	return merged
}

// Stop 停止后台 worker 并同步刷完剩余脏数据（store 关闭前调用，确保零流量丢失）。
// 关闭后 Ingest 返回 ErrTelemetryAggregatorStopped。
func (a *TelemetryAggregator) Stop(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	alreadyStopped := a.stopped
	a.stopped = true
	started := a.started
	a.mu.Unlock()
	if !alreadyStopped {
		a.stopOnce.Do(func() { close(a.stopCh) })
	}
	if started {
		select {
		case <-a.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return a.Flush(ctx)
}
