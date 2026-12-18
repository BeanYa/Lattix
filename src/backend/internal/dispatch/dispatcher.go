// Package dispatch 负责命令生命周期（§2、§4）：入队 commands 表、经 Requester 投递、
// 按响应回写命令与节点状态机；并实现 session 认证（bootstrap token 换发长期凭证，§11）。
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"lattix/backend/internal/alert"
	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

// Options 是 Dispatcher 的不可变运行配置：随 New 注入，之后不再写入，
// 运行期并发读取无需同步（D2）。
type Options struct {
	// Context 是 Dispatcher 生命周期 context（main 注入 runCtx，关停时取消）：
	// 回执/事件等无请求来源的处理统一经 baseCtx 从它派生，使关停取消传播到落库；
	// nil = Background（测试直调 Handler 的场景）。
	Context context.Context

	// Alerter 事件告警（§19）：nil = 关闭；仅状态跃迁时调用，发送方自行防抖动。
	Alerter      *alert.Notifier
	OperationLog *logging.OperationStore
	RequestLog   *logging.RequestLog

	// DestCandidates 是面板内置的 dest 白名单（§6 预检 fallback）：链编排下发
	// apply_node/portal 时携带（panel 初始化时注入，与单机节点同一份）。
	DestCandidates   []string
	PanelVersion     string
	PanelPublicURL   string
	AgentReleaseBase string
	// PanelLifecycle 读取面板生命周期快照（D7 门控与遥测降级）；nil = 视为 active（测试直调场景）。
	PanelLifecycle func() shared.PanelLifecycleSnapshot
}

// Events 是 Dispatcher 向外发布的事件回调集合：随 New 注入，之后不再写入（D2）；
// 各回调 nil = 不订阅。
type Events struct {
	OnNodePublished     func(context.Context, int64) error
	OnChainPublished    func(context.Context, int64) error
	OnEndpointPublished func(context.Context, int64) error
	// OnOnlineUsers 接收 telemetry 帧中的在线用户快照（panel.Server 注入；nil = 不记录）。
	OnOnlineUsers func(serverID int64, users []shared.OnlineUserStat, now time.Time)
	// OnServerTestCompleted 在一份服务器测试的权威结果落库后调用；
	// panel 用它把自动体检的紧凑摘要镜像到历史表（手动测试同样收到，panel 自行忽略）。
	OnServerTestCompleted func(context.Context, int64, string)
	// OnServerTestFailed 在测试命令失败/死信/被取代时调用，用于收敛体检历史状态。
	OnServerTestFailed func(context.Context, int64, string, string, string)
	// OnLatencyReport 在一轮服务器间延迟探测结果落库后调用，供自动编排器推进段间可达性观察状态机。
	OnLatencyReport func(context.Context, int64, []store.ServerLatencySample)
	// OnTelemetryMetrics 在主机遥测（含网卡累计流量）落库后调用，供自动编排器检查服务器当期流量配额。
	OnTelemetryMetrics func(context.Context, int64)
	// OnAgentCapabilitiesChanged 在 Agent 握手能力变化（如旧 Agent 升级后支持设备凭据）时调用，
	// 供面板重发布订阅快照（设备专属订阅覆盖范围随之变化）。
	OnAgentCapabilitiesChanged func(context.Context, int64)
}

// Dispatcher 串联 store 与 Requester。
type Dispatcher struct {
	st   *store.Store
	req  ws.AgentRequester
	fsm  *chainFSM    // 链路状态机：所有链状态变更的唯一入口
	efsm *endpointFSM // 共享端点状态机：所有端点状态变更的唯一入口

	opts   Options // 不可变配置（New 注入）
	events Events  // 事件回调（New 注入）

	catalogAccessSynced    sync.Map // first connection after panel startup provisions the full catalog
	deviceCapabilityActive sync.Map // serverID → 已按支持设备凭据能力同步过端点

	flushMu      sync.Mutex
	flushPending map[int64]bool // 存在即有投递在运行，true 表示需要再次扫描

	// 每服务器在途命令窗口（RC1）：限制同一连接上未回执命令数量，避免重连时把
	// 数百条排队命令一次性打爆发送缓冲；收到回执后释放窗口并继续推进下一批。
	// 槽位记录 request_id 与发送时间：回执早退路径按 request_id 释放，陈旧槽位
	// 超时回收兜底，避免窗口永久耗尽。
	sendWindowMu sync.Mutex
	sendInFlight map[int64]map[int64]inFlightCommand

	// 每次 Agent 重连的 reset+flush 串行化（按 server），避免并发 OnAgentConnect
	// 反复把刚发出的命令重置回 queued 形成全量喷发循环。
	connectLocksMu sync.Mutex
	connectLocks   map[int64]*sync.Mutex

	// 延迟 Flush 定时器：背压短重试与窗口陈旧重查使用独立定时器映射，互不掩盖。
	backpressureMu      sync.Mutex
	backpressureTimers  map[int64]*time.Timer
	windowRecheckTimers map[int64]*time.Timer

	// cleanupReconcileMu 清理任务自愈并发守卫：60s ticker 与 Agent 重连可能同时触发，
	// 重叠运行无意义（单次运行已覆盖全部链），用 TryLock 抑制重入。
	cleanupReconcileMu sync.Mutex

	testProgressMu sync.RWMutex
	testProgress   map[int64]shared.ServerTestProgressPayload

	// latencyRounds 在途测速轮次（§链路统计）：serverID → 轮次；panel 侧串行保证，
	// 同一服务器仅一轮在途，TTL 过期自动放行下一轮。
	latencyMu     sync.Mutex
	latencyRounds map[int64]latencyRound

	// versionRetryMu/versionRetry 是 Agent 版本同步退避（§Panel/Agent 版本同步）：
	// 60s ticker 的 ReconcileAgentVersions 按（serverID, 目标版本）记录最近一次升级
	// 命令入队时间，退避窗口内不重复入队，避免无法升级的服务器每 60s 堆积升级命令。
	versionRetryMu sync.Mutex
	versionRetry   map[int64]versionRetryState

	endpointRetryMu   sync.Mutex
	endpointRetriedAt map[int64]time.Time // 端点自动重试退避：key endpointID → 上次自动补发时间
	endpointApplyMu   sync.Mutex          // Preserve command order across concurrent full endpoint reconciliations.

	// xray.cleanup / xray.rebuild 的同步回执（requestID → chan），每类命令一份注册表（各自独立锁）。
	cleanupWaiters *syncWaiters[shared.CleanupXrayResult]
	rebuildWaiters *syncWaiters[shared.RebuildXrayResult]

	// Phase 3A：发布副作用 outbox 后台 worker 状态与启动去重。
	outboxOnce sync.Once
	outboxWake chan struct{}
	outboxWG   sync.WaitGroup

	// LKG 回滚串行化：失败回滚与周期恢复不得并发重复入队补偿命令。
	rollbackMu          sync.Mutex
	rollbackReconcileMu sync.Mutex

	// 遥测 CQRS 写缓冲：合并周期遥测的版本/指标/流量快照，后台 group commit 落库。
	telemetry *TelemetryAggregator

	// 测试专用屏障钩子（生产 nil）：在权威快照读取完成后、分配/入队代际前调用，
	// 用于确定性复现并发撤销/重连交错，不改变生产行为。
	testNodeSnapshotAfterRead     func(nodeID int64)
	testEndpointSnapshotAfterRead func(path string, endpointID int64)
}

// syncWaiterOut 是一次同步命令等待的投递结果。
type syncWaiterOut[R any] struct {
	result *R
	err    error
}

// syncWaiters 管理一类「同步命令 + 回执等待」命令的 waiter 注册表（requestID → chan）。
type syncWaiters[R any] struct {
	mu      sync.Mutex
	waiters map[string]chan syncWaiterOut[R]
}

func newSyncWaiters[R any]() *syncWaiters[R] {
	return &syncWaiters[R]{waiters: make(map[string]chan syncWaiterOut[R])}
}

func (w *syncWaiters[R]) register(requestID string) chan syncWaiterOut[R] {
	ch := make(chan syncWaiterOut[R], 1)
	w.mu.Lock()
	w.waiters[requestID] = ch
	w.mu.Unlock()
	return ch
}

func (w *syncWaiters[R]) unregister(requestID string) {
	w.mu.Lock()
	delete(w.waiters, requestID)
	w.mu.Unlock()
}

// deliver 把回执投递给同步等待者（handleCommandResponse 调用）。
func (w *syncWaiters[R]) deliver(requestID string, result *R, errorMessage string) {
	w.mu.Lock()
	ch, ok := w.waiters[requestID]
	delete(w.waiters, requestID)
	w.mu.Unlock()
	if !ok {
		return
	}
	out := syncWaiterOut[R]{result: result}
	if errorMessage != "" {
		out.err = fmt.Errorf("%s", errorMessage)
	}
	ch <- out
}

// New 创建 Dispatcher。opts 与 events 构造后不可变，运行期并发读取无需同步。
func New(st *store.Store, req ws.AgentRequester, opts Options, events Events) *Dispatcher {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	d := &Dispatcher{
		st: st, req: req, opts: opts, events: events, flushPending: make(map[int64]bool),
		testProgress:        make(map[int64]shared.ServerTestProgressPayload),
		latencyRounds:       make(map[int64]latencyRound),
		versionRetry:        make(map[int64]versionRetryState),
		cleanupWaiters:      newSyncWaiters[shared.CleanupXrayResult](),
		rebuildWaiters:      newSyncWaiters[shared.RebuildXrayResult](),
		endpointRetriedAt:   make(map[int64]time.Time),
		sendInFlight:        make(map[int64]map[int64]inFlightCommand),
		connectLocks:        make(map[int64]*sync.Mutex),
		backpressureTimers:  make(map[int64]*time.Timer),
		windowRecheckTimers: make(map[int64]*time.Timer),
		outboxWake:          make(chan struct{}, 1),
	}
	d.fsm = &chainFSM{d: d}
	d.efsm = &endpointFSM{d: d}
	d.telemetry = NewTelemetryAggregator(TelemetryAggregatorOptions{
		Persist: func(ctx context.Context, batch store.TelemetryBatch) error {
			if d.st == nil {
				return errors.New("dispatch: store unavailable for telemetry batch")
			}
			return d.st.ApplyTelemetryBatch(ctx, batch)
		},
		OnMetricsCommitted: func(ctx context.Context, serverID int64) {
			if d.events.OnTelemetryMetrics != nil {
				d.events.OnTelemetryMetrics(ctx, serverID)
			}
		},
	})
	return d
}

// TelemetryAggregator 返回遥测聚合器（测试/运维观测用）。
func (d *Dispatcher) TelemetryAggregator() *TelemetryAggregator {
	if d == nil {
		return nil
	}
	return d.telemetry
}

// StartTelemetryAggregator 启动遥测 group-commit 后台 worker（main 在控制面就绪后调用）。
func (d *Dispatcher) StartTelemetryAggregator(ctx context.Context) {
	if d != nil && d.telemetry != nil {
		d.telemetry.Start(ctx)
	}
}

// FlushTelemetry 同步刷出全部内存脏遥测（测试确定性等待 / 关停辅助）。
func (d *Dispatcher) FlushTelemetry(ctx context.Context) error {
	if d == nil || d.telemetry == nil {
		return nil
	}
	return d.telemetry.Flush(ctx)
}

// StopTelemetryAggregator 停止后台 worker 并同步刷完剩余脏遥测（store 关闭前调用）。
func (d *Dispatcher) StopTelemetryAggregator(ctx context.Context) error {
	if d == nil || d.telemetry == nil {
		return nil
	}
	return d.telemetry.Stop(ctx)
}

// LatestTelemetryMetrics 返回某服务器最近一次遥测上报的内存态主机指标（实时读态）。
func (d *Dispatcher) LatestTelemetryMetrics(serverID int64) (store.ServerMetrics, bool) {
	if d == nil || d.telemetry == nil {
		return store.ServerMetrics{}, false
	}
	return d.telemetry.LatestMetrics(serverID)
}

// baseCtx 返回回执/事件处理（HandleMessage 链路及 hub 回调触发的重算）的父 context：
// 随面板关停取消；未注入时为 Background（测试直调 Handler 的场景）。
func (d *Dispatcher) baseCtx() context.Context {
	return d.opts.Context
}

func (d *Dispatcher) EnqueueServerTest(
	ctx context.Context,
	serverID int64,
	categories []shared.ServerTestCategory,
	catalog shared.ServerTestCatalogSnapshot,
) (*store.ServerTestTask, error) {
	traceID := logging.TraceID(ctx)
	task, _, err := d.st.EnqueueServerTest(ctx, serverID, traceID, categories, catalog)
	if err != nil {
		return nil, err
	}
	d.finishServerTestEnqueue(ctx, serverID)
	return task, nil
}

// EnqueueServerTestInspection queues the automatic weekly inspection. It shares
// the same task/result pipeline as a manual test; the store marks its source so
// the panel can keep a compact history row after completion.
func (d *Dispatcher) EnqueueServerTestInspection(
	ctx context.Context,
	serverID int64,
	categories []shared.ServerTestCategory,
	catalog shared.ServerTestCatalogSnapshot,
) (*store.ServerTestTask, error) {
	traceID := logging.TraceID(ctx)
	task, _, err := d.st.EnqueueServerInspection(ctx, serverID, traceID, categories, catalog)
	if err != nil {
		return nil, err
	}
	d.finishServerTestEnqueue(ctx, serverID)
	return task, nil
}

func (d *Dispatcher) finishServerTestEnqueue(ctx context.Context, serverID int64) {
	d.testProgressMu.Lock()
	delete(d.testProgress, serverID)
	d.testProgressMu.Unlock()
	d.Flush(ctx, serverID)
}

func (d *Dispatcher) ServerTestProgress(serverID int64) *shared.ServerTestProgressPayload {
	d.testProgressMu.RLock()
	defer d.testProgressMu.RUnlock()
	progress, ok := d.testProgress[serverID]
	if !ok {
		return nil
	}
	copy := progress
	copy.Categories = append([]shared.ServerTestCategoryProgress(nil), progress.Categories...)
	return &copy
}

// Enqueue 将命令写入 commands 表（queued）并尽力立即投递；离线则滞留，待重连补发（§2）。
func (d *Dispatcher) Enqueue(ctx context.Context, serverID int64, typ string, payload any) (int64, error) {
	id, err := d.enqueueCommand(ctx, serverID, typ, payload)
	if err != nil {
		return 0, err
	}
	d.Flush(ctx, serverID)
	return id, nil
}

func (d *Dispatcher) enqueueCommand(ctx context.Context, serverID int64, typ string, payload any) (int64, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal payload: %w", err)
	}
	requestID := shared.NewMessageID()
	traceID := logging.TraceID(ctx)
	if traceID == "" {
		traceID = shared.NewMessageID()
	}
	return d.st.EnqueueCommand(ctx, requestID, traceID, serverID, typ, raw)
}

// EnqueueAgentUpgradeAll 为所有已登记服务器入队 agent 自升级命令。
// 命令沿用持久化队列语义，离线 agent 会在重连后收到。
func (d *Dispatcher) EnqueueAgentUpgradeAll(ctx context.Context, version, releaseBase string, force bool) (int, error) {
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		return 0, fmt.Errorf("list servers for agent upgrade: %w", err)
	}
	queued := 0
	for _, server := range servers {
		if server.IsExternal() {
			continue // 未托管外部直链节点没有 Agent，无升级目标
		}
		if _, err := d.Enqueue(ctx, server.ID, shared.TypeUpgradeAgent, shared.UpgradeAgentPayload{
			Version: version, ReleaseBase: releaseBase, Force: force,
		}); err != nil {
			return queued, fmt.Errorf("enqueue agent upgrade for server %d: %w", server.ID, err)
		}
		queued++
	}
	return queued, nil
}

const (
	uninstallMaxAttempts = 10
	uninstallRetryBase   = 100 * time.Millisecond
	uninstallRetryCap    = 10 * time.Second
)

// UninstallWithRetry makes one best-effort uninstall RPC with a bounded retry
// budget. Every delivery reuses the same request ID so the Agent can handle it
// idempotently; Panel deletion remains authoritative even when no ACK arrives.
func (d *Dispatcher) UninstallWithRetry(ctx context.Context, serverID int64, payload shared.UninstallPayload) (bool, int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, 0, fmt.Errorf("marshal uninstall payload: %w", err)
	}
	requestID := shared.NewMessageID()
	traceID := logging.TraceID(ctx)
	if traceID == "" {
		traceID = shared.NewMessageID()
	}
	commandID, err := d.st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeUninstall, raw)
	if err != nil {
		return false, 0, err
	}
	envelope := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeUninstall,
		RequestID: requestID, TraceID: traceID, Data: raw,
	}

	for attempt := 1; attempt <= uninstallMaxAttempts; attempt++ {
		if err := d.st.MarkCommandSent(ctx, commandID); err != nil {
			return false, attempt - 1, err
		}
		_ = d.send(ctx, serverID, envelope)
		acked, err := d.waitForCommandACK(ctx, requestID, uninstallRetryDelay(attempt))
		if err != nil {
			return false, attempt, err
		}
		if acked {
			return true, attempt, nil
		}
	}
	return false, uninstallMaxAttempts, nil
}

// CleanupXraySync 同步下发 xray.cleanup 并等待 agent 回执（面板「清理 xray 缓存」，
// §docs/xray-cleanup-design.md §6）：命令照常落库，回执数据经进程内 waiter 投递。
// 重发复用同一 request id（agent 命令队列按 request id 幂等去重）。
func (d *Dispatcher) CleanupXraySync(ctx context.Context, serverID int64, payload shared.CleanupXrayPayload) (*shared.CleanupXrayResult, error) {
	return runSyncCommand(ctx, d, serverID, shared.TypeCleanupXray, payload, d.cleanupWaiters,
		"marshal cleanup payload", "agent 未回执清理命令（已重试 %d 次）")
}

// RebuildXraySync 同步下发 xray.rebuild 并等待 agent 回执（面板「重建 xray 配置」，
// §docs/rebuild-xray-config-design.md）：命令照常落库，回执数据经进程内 waiter 投递。
// 重发复用同一 request id（agent 命令队列按 request id 幂等去重）。
func (d *Dispatcher) RebuildXraySync(ctx context.Context, serverID int64, payload shared.RebuildXrayPayload) (*shared.RebuildXrayResult, error) {
	return runSyncCommand(ctx, d, serverID, shared.TypeRebuildXray, payload, d.rebuildWaiters,
		"marshal rebuild payload", "agent 未回执重建命令（已重试 %d 次）")
}

// runSyncCommand 同步下发命令并等待 agent 回执（CleanupXraySync/RebuildXraySync 共用）：
// 命令照常落库，回执数据经进程内 waiter 投递；无回执则按退避重发（同 request id，agent 幂等）。
func runSyncCommand[R any](ctx context.Context, d *Dispatcher, serverID int64, typ string, payload any,
	waiters *syncWaiters[R], marshalErrHint, timeoutErrFormat string) (*R, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", marshalErrHint, err)
	}
	requestID := shared.NewMessageID()
	traceID := logging.TraceID(ctx)
	if traceID == "" {
		traceID = shared.NewMessageID()
	}
	commandID, err := d.st.EnqueueCommand(ctx, requestID, traceID, serverID, typ, raw)
	if err != nil {
		return nil, err
	}
	envelope := shared.Envelope{
		Kind: shared.KindRequest, Type: typ,
		RequestID: requestID, TraceID: traceID, Data: raw,
	}
	waiter := waiters.register(requestID)
	defer waiters.unregister(requestID)
	for attempt := 1; attempt <= uninstallMaxAttempts; attempt++ {
		if err := d.st.MarkCommandSent(ctx, commandID); err != nil {
			return nil, err
		}
		if err := d.send(ctx, serverID, envelope); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case out := <-waiter:
			return out.result, out.err
		case <-time.After(uninstallRetryDelay(attempt)):
			// 无回执则重发（同 request id，agent 幂等）
		}
	}
	return nil, fmt.Errorf(timeoutErrFormat, uninstallMaxAttempts)
}

func (d *Dispatcher) waitForCommandACK(ctx context.Context, requestID string, timeout time.Duration) (bool, error) {
	deadline := time.NewTimer(timeout)
	poll := time.NewTicker(25 * time.Millisecond)
	defer deadline.Stop()
	defer poll.Stop()
	for {
		command, err := d.st.CommandByRequestID(ctx, requestID)
		if err != nil {
			return false, err
		}
		if command.Status == store.CommandStatusAcked {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, nil
		case <-poll.C:
		}
	}
}

func uninstallRetryDelay(attempt int) time.Duration {
	delay := uninstallRetryBase
	for i := 1; i < attempt && delay < uninstallRetryCap; i++ {
		delay *= 2
	}
	if delay > uninstallRetryCap {
		return uninstallRetryCap
	}
	return delay
}

func (d *Dispatcher) enqueueRevisionTask(ctx context.Context, serverID int64, typ string, payload any,
	revisionID int64, taskKey string) (int64, error) {
	id, err := d.queueRevisionTask(ctx, serverID, typ, payload, revisionID, taskKey)
	if err != nil {
		return 0, err
	}
	d.Flush(ctx, serverID)
	return id, nil
}

func (d *Dispatcher) queueRevisionTask(ctx context.Context, serverID int64, typ string, payload any,
	revisionID int64, taskKey string) (int64, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal payload: %w", err)
	}
	requestID := shared.NewMessageID()
	traceID := logging.TraceID(ctx)
	if traceID == "" {
		traceID = shared.NewMessageID()
	}
	return d.st.EnqueueRevisionTaskCommand(ctx, requestID, traceID, serverID, typ, raw, revisionID, taskKey)
}

// ErrPanelNotActive 表示面板处于 startup/faulted，业务命令暂缓下发
// （门控自 ws 传输层上移至此，D7）；命令滞留 queued，待面板就绪后补发。
var ErrPanelNotActive = errors.New("dispatch: panel not active")

// send 是 Dispatcher 全部下发点的统一入口：startup/faulted 状态下按 isBusinessCommand
// 白名单拦截业务命令；握手、回执、上报等非业务信封不受影响，直接透传 Requester。
func (d *Dispatcher) send(ctx context.Context, serverID int64, env shared.Envelope) error {
	if lifecycle := d.panelLifecycleSnapshot(); (lifecycle.State == shared.PanelStateStartup || lifecycle.State == shared.PanelStateFaulted) &&
		isBusinessCommand(env) {
		return ErrPanelNotActive
	}
	// 发送端预检只做与连接状态无关的 16MiB 协议硬上限（超过即永久超限）；
	// 1MiB 旧版上限必须由在线且非 draining 的 Hub.Send 确认对端不支持
	// frame_chunk_v1 后才能判定为 ErrFrameTooLarge，避免把离线/重连握手未完成/
	// draining 误判成旧版连接而永久杀掉本可在重连后分片下发的大命令。
	// 仅当 Data 已超过普通小帧量级时才序列化精确计量，正常小消息零额外开销。
	if len(env.Data) > dispatchFrameCheckThreshold {
		payload, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("dispatch: encode outbound envelope type=%s: %w", env.Type, err)
		}
		if len(payload) > shared.MaxChunkedMessageBytes {
			if !d.serverSupportsSyncChunks(ctx, serverID) {
				return ws.FrameTooLargeError(len(payload), shared.MaxChunkedMessageBytes)
			}
			return d.sendChunkedEnvelope(ctx, serverID, env)
		}
	}
	return d.req.Send(ctx, serverID, env)
}

// dispatchFrameCheckThreshold 是触发精确帧体积校验的 data 阈值（远小于 16MiB 硬上限）。
const dispatchFrameCheckThreshold = 256 << 10

// panelLifecycleSnapshot 读取面板生命周期快照；未注入时视为 active（测试直调场景）。
func (d *Dispatcher) panelLifecycleSnapshot() shared.PanelLifecycleSnapshot {
	if d.opts.PanelLifecycle == nil {
		return shared.PanelLifecycleSnapshot{State: shared.PanelStateActive}
	}
	return d.opts.PanelLifecycle()
}

// isBusinessCommand 判定信封是否为业务命令（仅 Kind==Request 才判定）：
// 白名单覆盖节点/用户/链跳/共享端点/维护与 server-test 共 14 类下发命令。
func isBusinessCommand(env shared.Envelope) bool {
	if env.Kind != shared.KindRequest {
		return false
	}
	switch env.Type {
	case shared.TypeApplyNode, shared.TypeRemoveNode,
		shared.TypeApplyChainHop, shared.TypeRemoveChainHop,
		shared.TypeAddUser, shared.TypeRemoveUser,
		shared.TypeUninstall, shared.TypeUpgradeXray, shared.TypeUpgradeAgent,
		shared.TypeApplySharedEndpoint, shared.TypeRemoveSharedEndpoint,
		shared.TypeCleanupXray, shared.TypeRebuildXray,
		shared.TypeServerTestRun, shared.TypeLatencyProbe:
		return true
	default:
		return false
	}
}

// maxCommandAttempts 是命令投递次数上限；超过即死信（failed，§2）。
const maxCommandAttempts = 10

// commandSendWindow 是每服务器在途（已投递未回执）命令窗口上限（RC1）。
// var 而非 const：测试可临时调小。
var commandSendWindow = 32

// backpressureRetryDelay 是 Hub 发送队列暂满时重新触发 Flush 的退避间隔。
var backpressureRetryDelay = 250 * time.Millisecond

// commandInFlightStaleAfter 是在途槽位的陈旧回收阈值：极端情况下（回执丢失且连接
// 未重连）超过该时长仍未回收的槽位会被释放，避免窗口永久耗尽阻塞后续命令。
var commandInFlightStaleAfter = 5 * time.Minute

// commandSentTimeout 是普通 sent 命令长期无回执的恢复阈值（Phase 3A）：超过该时长
// 仍停留在 sent 的命令由陈旧槽位回收 / 周期自愈触发可控重发，达到
// maxCommandAttempts 后死信驱动节点/链/端点状态机收敛，绝不永久卡在 applying。
// var 便于测试压缩。
var commandSentTimeout = 2 * time.Minute

// longCommandSentTimeout 是已知长耗时/可能排在升级队列后的命令类型的独立超时阈值：
// xray.upgrade（下载 2×120s + API/重启 ~4.5min）、agent.upgrade（~6min）、
// server-test.run（可能排在升级后）与 xray.rebuild 均不得按普通 2 分钟阈值误判重发。
var longCommandSentTimeout = 20 * time.Minute

var longCommandTypeList = []string{
	shared.TypeUpgradeXray,
	shared.TypeUpgradeAgent,
	shared.TypeServerTestRun,
	shared.TypeRebuildXray,
}

var longCommandTypes = func() map[string]bool {
	types := make(map[string]bool, len(longCommandTypeList))
	for _, typ := range longCommandTypeList {
		types[typ] = true
	}
	return types
}()

func commandSentTimeoutFor(commandType string) time.Duration {
	if longCommandTypes[commandType] {
		return longCommandSentTimeout
	}
	return commandSentTimeout
}

// effectiveSentTimeout 返回命令在当前服务器队列状态下的有效 stale 超时：若同服务器
// 存在 sent 的长耗时命令（串行队列执行中），其他普通命令有效超时至少提升为
// longCommandSentTimeout，避免排队等待被 2 分钟阈值误判重发/死信。
func (d *Dispatcher) effectiveSentTimeout(ctx context.Context, cmd *store.Command) time.Duration {
	timeout := commandSentTimeoutFor(cmd.Type)
	if longCommandTypes[cmd.Type] {
		return timeout
	}
	hasLong, err := d.st.HasSentCommandOfTypes(ctx, cmd.ServerID, longCommandTypeList)
	if err != nil {
		log.Printf("dispatch: check sent long commands server %d: %v", cmd.ServerID, err)
		return timeout
	}
	if hasLong && longCommandSentTimeout > timeout {
		return longCommandSentTimeout
	}
	return timeout
}

// 响应落库（MarkCommandAcked / MarkCommandFailedWithError）SQLite BUSY 有界重试参数。
// var 便于测试压缩退避间隔。重试耗尽后仍会记录错误，命令保留 sent 交由陈旧超时恢复
// 重发/死信收敛，绝不静默丢弃回执。
var (
	commandWriteRetryAttempts  = 6
	commandWriteRetryBaseDelay = 25 * time.Millisecond
	commandWriteRetryMaxDelay  = time.Second
	staleSentCommandBatchLimit = 100
)

// inFlightCommand 是一条已投递未回执命令的窗口槽位。
type inFlightCommand struct {
	commandID int64
	requestID string
	sentAt    time.Time
}

// endpointAutoRetryMinInterval 端点自动重试最小间隔（抑制 failed 端点重复补发刷屏）。
// var 而非 const：测试可临时调小。
var endpointAutoRetryMinInterval = 60 * time.Second

// Flush serializes delivery and dead-letter handlers for each server. A concurrent
// or reentrant request schedules another pass using the dispatcher lifetime.
func (d *Dispatcher) Flush(ctx context.Context, serverID int64) {
	d.flushMu.Lock()
	if _, active := d.flushPending[serverID]; active {
		d.flushPending[serverID] = true
		d.flushMu.Unlock()
		return
	}
	d.flushPending[serverID] = false
	d.flushMu.Unlock()
	// 异常 panic 向上传播前清理 flushPending，避免该服务器后续 Flush 永久被判定为
	// "已有投递运行中"而不再补发（caller 的外层 recover/日志仍会记录 panic）。
	defer func() {
		if recovered := recover(); recovered != nil {
			d.flushMu.Lock()
			delete(d.flushPending, serverID)
			d.flushMu.Unlock()
			panic(recovered)
		}
	}()

	for {
		d.flushCommands(ctx, serverID)

		d.flushMu.Lock()
		if !d.flushPending[serverID] {
			delete(d.flushPending, serverID)
			d.flushMu.Unlock()
			return
		}
		d.flushPending[serverID] = false
		d.flushMu.Unlock()
		ctx = d.baseCtx()
	}
}

func (d *Dispatcher) flushCommands(ctx context.Context, serverID int64) {
	d.recoverStaleInFlight(ctx, serverID)
	cmds, err := d.st.QueuedCommands(ctx, serverID)
	if err != nil {
		log.Printf("dispatch: flush server %d: %v", serverID, err)
		return
	}
	if d.inFlightCount(serverID) >= commandSendWindow {
		d.scheduleWindowRecheck(serverID)
		return // 在途窗口已满：等待回执释放或陈旧槽位回收后再推进
	}
	versionMismatch := d.commandGateBlocked(ctx, serverID)
	target := strings.TrimSpace(d.opts.PanelVersion)
	for _, c := range cmds {
		if versionMismatch && !isExactAgentUpgrade(c, target) {
			continue
		}
		if c.Attempts >= maxCommandAttempts {
			d.deadLetterCommand(ctx, serverID, c)
			d.releaseInFlight(serverID, c.ID)
			continue
		}
		if !d.reserveInFlight(serverID, c.ID, c.RequestID) {
			d.scheduleWindowRecheck(serverID)
			return // 窗口已满：剩余命令滞留 queued，收到回执或回收后继续
		}
		env := shared.Envelope{
			Kind:      shared.KindRequest,
			Type:      c.Type,
			RequestID: c.RequestID,
			TraceID:   c.TraceID,
			Data:      c.Data,
		}
		// 先投递后落 sent（Agent 回执可能先到，store 接受 queued 回执）。
		if err := d.send(ctx, serverID, env); err != nil {
			d.releaseInFlight(serverID, c.ID)
			if errors.Is(err, ws.ErrBackpressure) {
				// 发送队列暂满：本轮停止并延迟重试，连接保持不断开。
				d.scheduleBackpressureRetry(serverID)
				return
			}
			if errors.Is(err, ws.ErrFrameTooLarge) {
				// 永久性超限帧：按失败回执驱动上层状态机收尾（节点/端点/链/测试），
				// 同时槽位已释放，避免卡死或重放循环。
				d.failOversizedCommand(ctx, serverID, c, err)
				continue
			}
			return // 离线或面板未就绪：剩余命令滞留 queued，待重连/就绪后补发
		}
		if err := d.st.MarkCommandSent(ctx, c.ID); err != nil {
			log.Printf("dispatch: mark sent %d: %v", c.ID, err)
		}
	}
}

func (d *Dispatcher) inFlightCount(serverID int64) int {
	d.sendWindowMu.Lock()
	defer d.sendWindowMu.Unlock()
	d.reclaimStaleInFlightLocked(serverID, time.Now())
	return len(d.sendInFlight[serverID])
}

// reclaimStaleInFlightLocked 回收超时未回执的在途槽位（调用方必须持有 sendWindowMu）。
func (d *Dispatcher) reclaimStaleInFlightLocked(serverID int64, now time.Time) int {
	inflight := d.sendInFlight[serverID]
	if len(inflight) == 0 {
		return 0
	}
	removed := 0
	for commandID, slot := range inflight {
		if now.Sub(slot.sentAt) < commandInFlightStaleAfter {
			continue
		}
		delete(inflight, commandID)
		removed++
		log.Printf("dispatch: server %d: reclaim stale in-flight slot command=%d request_id=%s age=%s",
			serverID, slot.commandID, slot.requestID, now.Sub(slot.sentAt).Round(time.Millisecond))
	}
	if len(inflight) == 0 {
		delete(d.sendInFlight, serverID)
	}
	return removed
}

// reclaimStaleInFlightSlotsLocked 回收陈旧槽位并返回被回收的槽位列表（调用方持锁）。
func (d *Dispatcher) reclaimStaleInFlightSlotsLocked(serverID int64, now time.Time) []inFlightCommand {
	inflight := d.sendInFlight[serverID]
	if len(inflight) == 0 {
		return nil
	}
	var stale []inFlightCommand
	for commandID, slot := range inflight {
		if now.Sub(slot.sentAt) < commandInFlightStaleAfter {
			continue
		}
		delete(inflight, commandID)
		stale = append(stale, slot)
		log.Printf("dispatch: server %d: reclaim stale in-flight slot command=%d request_id=%s age=%s",
			serverID, slot.commandID, slot.requestID, now.Sub(slot.sentAt).Round(time.Millisecond))
	}
	if len(inflight) == 0 {
		delete(d.sendInFlight, serverID)
	}
	return stale
}

// recoverStaleInFlight 回收陈旧在途槽位，并在命令已超过 sent 安全超时阈值时触发
// 可控重发或死信（与周期性 ReconcileStaleSentCommands 同一收敛语义）。
func (d *Dispatcher) recoverStaleInFlight(ctx context.Context, serverID int64) {
	d.sendWindowMu.Lock()
	stale := d.reclaimStaleInFlightSlotsLocked(serverID, time.Now())
	d.sendWindowMu.Unlock()
	for _, slot := range stale {
		d.recoverStaleSentCommand(ctx, serverID, slot.commandID)
	}
}

// recoverStaleSentCommand 对单条超时 sent 命令执行重发/死信收敛。
func (d *Dispatcher) recoverStaleSentCommand(ctx context.Context, serverID, commandID int64) {
	cmd, err := d.st.CommandByID(ctx, commandID)
	if err != nil || cmd.Status != store.CommandStatusSent {
		return
	}
	if !commandDeliveryTimedOut(cmd, d.effectiveSentTimeout(ctx, cmd)) {
		return
	}
	if cmd.Attempts >= maxCommandAttempts {
		d.deadLetterCommand(ctx, serverID, *cmd)
		return
	}
	requeued, err := d.st.RequeueSentCommand(ctx, cmd.ID, cmd.Attempts)
	if err != nil {
		log.Printf("dispatch: requeue stale sent command %d: %v", cmd.ID, err)
		return
	}
	if requeued {
		d.releaseInFlight(serverID, cmd.ID)
		log.Printf("dispatch: stale sent command %d (%s) requeued after receipt timeout (attempts=%d)",
			cmd.ID, cmd.Type, cmd.Attempts)
	}
}

// ReconcileStaleSentCommands 周期扫描长期无回执的 sent 命令（Phase 3A）：
// 未达投递上限的重置为 queued 重发（复用 request_id 幂等）；达到 maxCommandAttempts
// 的死信并驱动节点/链/端点状态机收敛，防止永久卡在 applying。由 60s ticker
// （ReconcileStaleEndpoints）与启动恢复调用。
func (d *Dispatcher) ReconcileStaleSentCommands(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic("ReconcileStaleSentCommands", recovered)
		}
	}()
	now := time.Now().UTC()
	normalCutoff := now.Add(-commandSentTimeout)
	longCutoff := now.Add(-longCommandSentTimeout)
	cmds, err := d.st.StaleSentCommandsByPolicy(ctx, normalCutoff, longCutoff, longCommandTypeList, staleSentCommandBatchLimit)
	if err != nil {
		log.Printf("dispatch: reconcile stale sent commands: %v", err)
		return
	}
	onlineServers := map[int64]bool{}
	for i := range cmds {
		cmd := cmds[i]
		timeout := d.effectiveSentTimeout(ctx, &cmd)
		if !commandDeliveryTimedOut(&cmd, timeout) {
			continue // 已知长耗时命令或同服务器长命令阻塞期间不得误判重发
		}
		if cmd.Attempts >= maxCommandAttempts {
			d.deadLetterCommand(ctx, cmd.ServerID, cmd)
			continue
		}
		requeued, err := d.st.RequeueSentCommand(ctx, cmd.ID, cmd.Attempts)
		if err != nil {
			log.Printf("dispatch: requeue stale sent command %d: %v", cmd.ID, err)
			continue
		}
		if !requeued {
			continue // 并发回执/重发已改变状态：不触碰槽位
		}
		// 先 CAS 成功再释放槽位，避免释放并发重发建立的新合法槽位。
		d.releaseInFlight(cmd.ServerID, cmd.ID)
		log.Printf("dispatch: stale sent command %d (%s) requeued after %s without receipt (attempts=%d)",
			cmd.ID, cmd.Type, timeout, cmd.Attempts)
		if d.req != nil && d.req.IsOnline(cmd.ServerID) {
			onlineServers[cmd.ServerID] = true
		}
	}
	for serverID := range onlineServers {
		d.Flush(ctx, serverID)
	}
}

// isRetryableStoreError 判定响应落库错误是否属于 SQLite 忙/锁竞争（可退避重试）。
func isRetryableStoreError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// retryStoreWrite 对响应落库等关键写入做有界退避重试（SQLite BUSY）。
func retryStoreWrite(ctx context.Context, op string, fn func() (bool, error)) (bool, error) {
	attempts := commandWriteRetryAttempts
	if attempts < 1 {
		attempts = 1
	}
	delay := commandWriteRetryBaseDelay
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		changed, err := fn()
		if err == nil {
			return changed, nil
		}
		lastErr = err
		if !isRetryableStoreError(err) || attempt == attempts {
			break
		}
		log.Printf("dispatch: %s attempt %d/%d failed (%v); retrying in %s", op, attempt, attempts, err, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
		if delay < commandWriteRetryMaxDelay {
			delay *= 2
			if delay > commandWriteRetryMaxDelay {
				delay = commandWriteRetryMaxDelay
			}
		}
	}
	return false, lastErr
}

// reserveInFlight 为服务器在途窗口预占一个命令槽；窗口满返回 false。
func (d *Dispatcher) reserveInFlight(serverID, commandID int64, requestID string) bool {
	d.sendWindowMu.Lock()
	defer d.sendWindowMu.Unlock()
	now := time.Now()
	d.reclaimStaleInFlightLocked(serverID, now)
	inflight := d.sendInFlight[serverID]
	if inflight == nil {
		inflight = make(map[int64]inFlightCommand)
		d.sendInFlight[serverID] = inflight
	}
	if _, exists := inflight[commandID]; exists {
		// 复用同一 commandID 重发时刷新 sentAt，避免陈旧回收误删刚重发的合法槽位。
		inflight[commandID] = inFlightCommand{commandID: commandID, requestID: requestID, sentAt: now}
		return true
	}
	if len(inflight) >= commandSendWindow {
		return false
	}
	inflight[commandID] = inFlightCommand{commandID: commandID, requestID: requestID, sentAt: now}
	return true
}

func (d *Dispatcher) releaseInFlight(serverID, commandID int64) {
	d.sendWindowMu.Lock()
	defer d.sendWindowMu.Unlock()
	inflight := d.sendInFlight[serverID]
	delete(inflight, commandID)
	if len(inflight) == 0 {
		delete(d.sendInFlight, serverID)
	}
}

// releaseInFlightByRequestID 按 request_id 释放槽位（覆盖响应早退/跨服务器/未知命令
// 等所有路径）；返回槽位所属 serverID 与是否实际释放。
func (d *Dispatcher) releaseInFlightByRequestID(serverID int64, requestID string) (int64, bool) {
	if requestID == "" {
		return 0, false
	}
	d.sendWindowMu.Lock()
	defer d.sendWindowMu.Unlock()
	if inflight := d.sendInFlight[serverID]; inflight != nil {
		for commandID, slot := range inflight {
			if slot.requestID == requestID {
				delete(inflight, commandID)
				if len(inflight) == 0 {
					delete(d.sendInFlight, serverID)
				}
				return serverID, true
			}
		}
	}
	for owner, inflight := range d.sendInFlight {
		if owner == serverID {
			continue
		}
		for commandID, slot := range inflight {
			if slot.requestID == requestID {
				delete(inflight, commandID)
				if len(inflight) == 0 {
					delete(d.sendInFlight, owner)
				}
				return owner, true
			}
		}
	}
	return 0, false
}

func (d *Dispatcher) nextInFlightExpiry(serverID int64) time.Time {
	d.sendWindowMu.Lock()
	defer d.sendWindowMu.Unlock()
	var earliest time.Time
	for _, slot := range d.sendInFlight[serverID] {
		expiry := slot.sentAt.Add(commandInFlightStaleAfter)
		if earliest.IsZero() || expiry.Before(earliest) {
			earliest = expiry
		}
	}
	return earliest
}

func (d *Dispatcher) releaseServerInFlight(serverID int64) {
	d.sendWindowMu.Lock()
	delete(d.sendInFlight, serverID)
	d.sendWindowMu.Unlock()
}

// connectLock 返回服务器级重连串行锁。
func (d *Dispatcher) connectLock(serverID int64) *sync.Mutex {
	d.connectLocksMu.Lock()
	defer d.connectLocksMu.Unlock()
	lock := d.connectLocks[serverID]
	if lock == nil {
		lock = &sync.Mutex{}
		d.connectLocks[serverID] = lock
	}
	return lock
}

// scheduleBackpressureRetry 在背压导致本轮 Flush 提前结束时延迟重新触发一次，
// 使用独立的背压定时器，不会被窗口陈旧重查的长定时器去重掩盖。
func (d *Dispatcher) scheduleBackpressureRetry(serverID int64) {
	d.scheduleFlushTimer(d.backpressureTimers, serverID, backpressureRetryDelay)
}

// scheduleWindowRecheck 在窗口已满时安排一次延迟重试，确保陈旧槽位被回收后
// 能自动继续投递（即使没有新回执到达）；与短背压重试定时器相互独立。
func (d *Dispatcher) scheduleWindowRecheck(serverID int64) {
	delay := commandInFlightStaleAfter
	if next := d.nextInFlightExpiry(serverID); !next.IsZero() {
		delay = time.Until(next)
		if delay < 10*time.Millisecond {
			delay = 10 * time.Millisecond
		}
	}
	// 长时间窗口也周期性唤醒，保证 reclaim 后及时推进。
	if delay > time.Minute {
		delay = time.Minute
	}
	d.scheduleFlushTimer(d.windowRecheckTimers, serverID, delay)
}

func (d *Dispatcher) scheduleFlushTimer(timers map[int64]*time.Timer, serverID int64, delay time.Duration) {
	if delay <= 0 {
		delay = 10 * time.Millisecond
	}
	d.backpressureMu.Lock()
	if _, pending := timers[serverID]; pending {
		d.backpressureMu.Unlock()
		return
	}
	timers[serverID] = time.AfterFunc(delay, func() {
		runSafely(fmt.Sprintf("flush_timer server=%d", serverID), func() {
			d.backpressureMu.Lock()
			delete(timers, serverID)
			d.backpressureMu.Unlock()
			if d.req != nil && d.req.IsOnline(serverID) {
				d.Flush(d.baseCtx(), serverID)
			}
		})
	})
	d.backpressureMu.Unlock()
}

// failOversizedCommand 处理发送端帧超限的永久性失败：命令标记 failed，并走与
// 失败回执一致的 applyCommandOutcome 收尾回调，驱动节点/端点/链/测试状态机，
// 防止停留在 applying/running；在途槽位已在调用点释放。
func (d *Dispatcher) failOversizedCommand(ctx context.Context, serverID int64, cmd store.Command, sendErr error) {
	d.releaseInFlight(serverID, cmd.ID)
	reason := fmt.Sprintf("command %d (%s) frame too large: %v", cmd.ID, cmd.Type, sendErr)
	log.Printf("dispatch: server %d: %s", serverID, reason)
	failed, err := d.st.MarkCommandFailedWithError(ctx, cmd.ID, reason)
	if err != nil {
		log.Printf("dispatch: fail oversized command %d: %v", cmd.ID, err)
		return
	}
	if !failed {
		return
	}
	p := oversizedFailurePayload(cmd)
	env := shared.Envelope{
		Kind:      shared.KindResponse,
		Type:      cmd.Type,
		RequestID: cmd.RequestID,
		TraceID:   cmd.TraceID,
		Code:      shared.CodeInternalError,
		Message:   reason,
		Data:      json.RawMessage(`{}`),
	}
	d.applyCommandOutcome(serverID, &cmd, p, env, false, reason)
}

// oversizedFailurePayload 从命令请求载荷中提取失败回执路由所需的标识字段
// （node_id / endpoint_id / hop_id+kind），使失败收尾与 Agent 失败回执一致。
func oversizedFailurePayload(cmd store.Command) shared.ApplyResultPayload {
	var p shared.ApplyResultPayload
	switch cmd.Type {
	case shared.TypeApplyNode:
		var req shared.ApplyNodePayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.NodeID = req.NodeID
		}
	case shared.TypeRemoveNode:
		var req shared.RemoveNodePayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.NodeID = req.NodeID
		}
	case shared.TypeApplyChainHop:
		var req shared.ApplyChainHopPayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.HopID, p.Kind = req.HopID, req.Kind
		}
	case shared.TypeRemoveChainHop:
		var req shared.RemoveChainHopPayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.HopID, p.Kind = req.HopID, req.Kind
		}
	case shared.TypeApplySharedEndpoint:
		var req shared.ApplySharedEndpointPayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.EndpointID = req.EndpointID
		}
	case shared.TypeRemoveSharedEndpoint:
		var req shared.RemoveSharedEndpointPayload
		if json.Unmarshal(cmd.Data, &req) == nil {
			p.EndpointID = req.EndpointID
		}
	}
	return p
}

func (d *Dispatcher) deadLetterCommand(ctx context.Context, serverID int64, cmd store.Command) {
	reason := fmt.Sprintf("command %d dead-lettered after %d attempts", cmd.ID, cmd.Attempts)
	changed, err := d.st.DeadLetterCommand(ctx, cmd.ID, reason)
	if err != nil {
		log.Printf("dispatch: dead-letter command %d: %v", cmd.ID, err)
		return
	}
	if !changed {
		return // 并发回执已落终态
	}
	// 先 CAS 成功再释放槽位，避免并发重发建立的新合法槽位被误删。
	d.releaseInFlight(serverID, cmd.ID)
	log.Printf("dispatch: %s", reason)
	d.syncRevisionTaskResult(ctx, cmd.ID)
	d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityError, Category: logging.CategoryCommand,
		Action: "command.dead_lettered", ServerID: &serverID,
		Detail: d.commandDetail(ctx, cmd, 0, reason),
	})
	if task, err := d.st.RevisionTaskByCommandID(ctx, cmd.ID); err == nil && task.Phase == "rollback" {
		if task.Action == "cleanup_endpoint" && cmd.Type == shared.TypeApplySharedEndpoint {
			d.applyRollbackEndpointCommandOutcome(ctx, task, &cmd, shared.ApplyResultPayload{}, false, reason)
		}
		return // 回滚补偿命令死信只收敛回滚状态，不得触发当前拓扑失败状态机
	}
	if h, ok := commandHandlers[cmd.Type]; ok && h.deadLetter != nil {
		h.deadLetter(d, ctx, serverID, cmd)
	}
}

// commandGateBlocked 报告该服务器的业务命令是否因 Agent 版本未同步而被门控（Flush 跳过）。
// 清理任务可达性判定必须复用同一门控：门控关闭时命令永远投不出去、attempts 不增长、
// 也就永远不会死信，若仍按「在线」阻塞链，链会永久停在 cleanup_pending。
func (d *Dispatcher) commandGateBlocked(ctx context.Context, serverID int64) bool {
	target := strings.TrimSpace(d.opts.PanelVersion)
	if target == "" || target == "dev" {
		return false
	}
	server, err := d.st.ServerByID(ctx, serverID)
	if err != nil {
		return false
	}
	return server.AgentVersion != target
}

// versionUpgradeRetryInterval 是版本同步补偿的最小重试间隔（var 便于测试压缩）。
var versionUpgradeRetryInterval = 10 * time.Minute

// versionRetryState 记录某服务器针对某目标版本的最近一次补偿入队时间。
type versionRetryState struct {
	version string
	at      time.Time
}

// ReconcileAgentVersions 周期补偿 Agent 版本同步（§Panel/Agent 版本同步）：OpenSession
// 时的 ensureAgentVersion 若因升级命令失败/死信而未收敛，版本门控会一直关闭该服务器
// 的全部业务命令投递，清理/编排命令滞留 queued。60s ticker 对在线且版本不一致的服务器
// 重试；按（服务器, 目标版本）退避，避免无法升级的服务器每次 tick 都新增升级命令。
func (d *Dispatcher) ReconcileAgentVersions(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic("ReconcileAgentVersions", recovered)
		}
	}()
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		log.Printf("dispatch: reconcile agent versions: list servers: %v", err)
		return
	}
	target := strings.TrimSpace(d.opts.PanelVersion)
	if target == "" || target == "dev" {
		return
	}
	for _, server := range servers {
		if !d.req.IsOnline(server.ID) || server.AgentVersion == target {
			continue
		}
		d.ensureAgentVersion(ctx, server.ID, server.AgentVersion, true)
	}
}

func isExactAgentUpgrade(command store.Command, version string) bool {
	if command.Type != shared.TypeUpgradeAgent {
		return false
	}
	var payload shared.UpgradeAgentPayload
	return json.Unmarshal(command.Data, &payload) == nil && payload.Version == version
}

func (d *Dispatcher) AuthenticateToken(ctx context.Context, token string) (ws.AuthResult, error) {
	srv, err := d.st.ServerByToken(ctx, token)
	if errors.Is(err, store.ErrNotFound) {
		return ws.AuthResult{}, ws.ErrAuthentication
	}
	if err != nil {
		return ws.AuthResult{}, err
	}
	if srv.IsExternal() {
		return ws.AuthResult{}, ws.ErrAuthentication
	}
	credential, err := shared.ParseCredential(token)
	if err != nil {
		return ws.AuthResult{}, ws.ErrAuthentication
	}
	panelID, err := d.st.PanelInstanceID(ctx)
	if err != nil {
		return ws.AuthResult{}, err
	}
	if credential.PanelInstanceID != panelID {
		return ws.AuthResult{}, ws.ErrAuthentication
	}
	return ws.AuthResult{ServerID: srv.ID, Reconnect: srv.LastConnectedAt != nil}, nil
}

// OpenSession records the current Agent capabilities and prepares an
// idempotent bootstrap-to-long-term credential exchange when required.
func (d *Dispatcher) OpenSession(ctx context.Context, auth ws.AuthResult, p shared.SessionOpenPayload, remoteAddr string) (ws.OpenSessionResult, error) {
	srv, err := d.st.ServerByID(ctx, auth.ServerID)
	if err != nil {
		return ws.OpenSessionResult{}, err
	}
	result := ws.OpenSessionResult{}
	if !srv.CredentialCommitted {
		if srv.CredentialPendingToken == "" {
			credential, parseErr := shared.ParseCredential(srv.Token)
			if parseErr != nil {
				return result, fmt.Errorf("invalid stored credential")
			}
			panelID, idErr := d.st.PanelInstanceID(ctx)
			if idErr != nil {
				return result, idErr
			}
			if credential.PanelInstanceID != panelID {
				return result, ws.ErrAuthentication
			}
			pending, createErr := shared.NewCredential(panelID, credential.Epoch)
			if createErr != nil {
				return result, createErr
			}
			exchangeID := shared.NewMessageID()
			if _, setErr := d.st.SetPendingCredential(ctx, srv.ID, pending, exchangeID); setErr != nil {
				return result, setErr
			}
			srv, err = d.st.ServerByID(ctx, srv.ID)
			if err != nil {
				return result, err
			}
		}
		result.IssuedToken = srv.CredentialPendingToken
		result.ExchangeID = srv.CredentialExchangeID
	}
	learnedAddr := preferredAgentAddress(remoteAddr, p.NICAddresses)
	if srv.AddressMode == store.AddressModeManual {
		remoteAddr = srv.Address
	} else {
		remoteAddr = learnedAddr
	}
	// 网卡地址候选（§9）：agent 上报非空列表时持久化。
	var nicAddrs string
	if len(p.NICAddresses) > 0 {
		if b, err := json.Marshal(p.NICAddresses); err == nil {
			nicAddrs = string(b)
		}
	}
	if err := d.st.TouchServer(ctx, srv.ID, p.XrayVersion, p.AgentVersion, remoteAddr, learnedAddr, nicAddrs); err != nil {
		log.Printf("dispatch: touch server %d: %v", srv.ID, err)
	}
	var capabilities []string
	if auth.Capabilities.SupportsDeviceCredentials() {
		capabilities = append(capabilities, shared.CapabilityDeviceCredentialsV1)
	}
	if auth.Capabilities.SupportsSyncChunks() {
		capabilities = append(capabilities, shared.CapabilitySyncChunksV1)
	}
	if err := d.st.SetServerCapabilities(ctx, srv.ID, strings.Join(capabilities, ",")); err != nil {
		log.Printf("dispatch: set server %d capabilities: %v", srv.ID, err)
	}
	// 地址列表双族采集（§9）：访问流学到的公网地址居首，NIC 公网地址全部并入去重，
	// 管理员手工条目保留；仅本次上报了网卡地址时刷新（否则无法还原手工条目）。
	if len(p.NICAddresses) > 0 {
		learnedForList := ""
		if isPublicAgentIP(learnedAddr) {
			learnedForList = learnedAddr
		}
		var nicPublic []string
		for _, candidate := range p.NICAddresses {
			if isPublicAgentIP(candidate) {
				nicPublic = append(nicPublic, candidate)
			}
		}
		if err := d.st.RefreshServerAddresses(ctx, srv, learnedForList, nicPublic); err != nil {
			log.Printf("dispatch: refresh server %d addresses: %v", srv.ID, err)
		}
	}
	d.ensureAgentVersion(ctx, srv.ID, p.AgentVersion, false)
	return result, nil
}

func (d *Dispatcher) CommitCredential(ctx context.Context, serverID int64, exchangeID string) error {
	committed, err := d.st.CommitPendingCredential(ctx, serverID, exchangeID)
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("credential exchange is no longer pending")
	}
	return nil
}

func (d *Dispatcher) ensureAgentVersion(ctx context.Context, serverID int64, reported string, reconcile bool) {
	target := strings.TrimSpace(d.opts.PanelVersion)
	if target == "" || target == "dev" || reported == target {
		return
	}
	flush, err := d.prepareAgentUpgrade(ctx, serverID, target, reconcile)
	if err != nil {
		log.Printf("dispatch: server %d synchronize agent to %s: %v", serverID, target, err)
	} else if flush {
		d.Flush(ctx, serverID)
	}
}

func (d *Dispatcher) prepareAgentUpgrade(ctx context.Context, serverID int64, target string, reconcile bool) (bool, error) {
	// Session establishment and periodic recovery can both schedule an upgrade.
	d.versionRetryMu.Lock()
	defer d.versionRetryMu.Unlock()

	commands, err := d.st.PendingCommandsByType(ctx, serverID, shared.TypeUpgradeAgent)
	if err != nil {
		return false, err
	}
	for _, command := range commands {
		if !isExactAgentUpgrade(command, target) {
			continue
		}
		switch command.Status {
		case store.CommandStatusQueued:
			return reconcile, nil // session.ready will flush for a new connection
		case store.CommandStatusSent:
			timeout := versionUpgradeRetryInterval
			if effective := d.effectiveSentTimeout(ctx, &command); effective > timeout {
				timeout = effective
			}
			if reconcile && commandDeliveryTimedOut(&command, timeout) {
				return d.st.RequeueSentCommand(ctx, command.ID, command.Attempts)
			}
			return false, nil
		}
	}

	if state, ok := d.versionRetry[serverID]; ok && state.version == target &&
		time.Since(state.at) < versionUpgradeRetryInterval {
		return false, nil
	}
	if _, err := d.enqueueCommand(ctx, serverID, shared.TypeUpgradeAgent, shared.UpgradeAgentPayload{
		Version: target, ReleaseBase: d.opts.AgentReleaseBase,
	}); err != nil {
		return false, err
	}
	d.versionRetry[serverID] = versionRetryState{version: target, at: time.Now()}
	return true, nil
}

// preferredAgentAddress keeps a publicly routable socket peer when available.
// Some container managers SNAT published connections to the bridge gateway; in
// that case the agent's reported public NIC is a better subscription address.
func preferredAgentAddress(remoteAddr string, nicAddresses []string) string {
	if isPublicAgentIP(remoteAddr) {
		return remoteAddr
	}
	var publicIPv6 string
	for _, candidate := range nicAddresses {
		if !isPublicAgentIP(candidate) {
			continue
		}
		if ip := net.ParseIP(candidate); ip != nil && ip.To4() != nil {
			return candidate
		}
		if publicIPv6 == "" {
			publicIPv6 = candidate
		}
	}
	if publicIPv6 != "" {
		return publicIPv6
	}
	return remoteAddr
}

func isPublicAgentIP(value string) bool {
	ip := net.ParseIP(value)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	// RFC 6598 shared address space is not publicly routable.
	_, sharedRange, _ := net.ParseCIDR("100.64.0.0/10")
	return !sharedRange.Contains(ip)
}

// OnAgentConnect 在 agent session.ready 完成后调用（ws.Hub.OnConnect）：
// 重置 sent 未终态的命令为 queued（§2 重发语义）并补发全部滞留命令；
// 同时自愈该服务器上未 active 的共享端点（重新下发 apply_shared_endpoint）；
// 恢复该服务器上处于编排中的链（覆盖 Agent 离线期间编排停滞场景）。
func (d *Dispatcher) OnAgentConnect(ctx context.Context, serverID int64) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic(fmt.Sprintf("OnAgentConnect server=%d", serverID), recovered)
		}
	}()
	// 串行化同一服务器的重连复位与首轮补发：避免并发 OnConnect 把刚投递的命令
	// 再次 Reset 回 queued 造成重复全量喷发。窗口上限由 flushCommands 保证。
	lock := d.connectLock(serverID)
	lock.Lock()
	defer lock.Unlock()
	d.releaseServerInFlight(serverID)
	if err := d.st.ResetSentCommands(ctx, serverID); err != nil {
		log.Printf("dispatch: reset sent commands for server %d: %v", serverID, err)
	}
	// 能力判定必须先于 Flush：降级到旧 Agent 时先剥离/取消旧排队命令里的设备与
	// 权威同步字段，避免把当前 Agent 不认识的载荷发出去；升级/新版重连先作废旧
	// 端点快照命令，再以新 generation 重算。
	deviceCapable := d.serverSupportsDeviceCredentials(ctx, serverID)
	prevCapability, seenCapability := d.deviceCapabilityActive.Load(serverID)
	prevSupported, _ := prevCapability.(bool)
	capabilityChanged := !seenCapability || prevSupported != deviceCapable
	d.deviceCapabilityActive.Store(serverID, deviceCapable)
	if !deviceCapable {
		d.sanitizeQueuedCommandsForLegacyAgent(ctx, serverID)
	}
	if deviceCapable {
		d.cancelQueuedEndpointApplies(ctx, serverID, "superseded by Agent reconnect authoritative sync")
		d.cancelQueuedCredentialCommands(ctx, serverID, "superseded by Agent reconnect authoritative sync")
	}
	if deviceCapable {
		if syncErr := d.syncServerCredentials(ctx, serverID); syncErr != nil {
			log.Printf("dispatch: sync device credentials server %d: %v", serverID, syncErr)
		}
	}
	d.Flush(ctx, serverID)
	if capabilityChanged && d.events.OnAgentCapabilitiesChanged != nil {
		d.events.OnAgentCapabilitiesChanged(ctx, serverID)
	}
	// 自愈：服务器上有未生效的共享端点时重新 reconcile（覆盖命令丢失/死信场景）。
	// 能力变化（旧 Agent 升级/降级）时重算全部端点：补入或摘除设备客户端/路由。
	_, alreadySynced := d.catalogAccessSynced.LoadOrStore(serverID, true)
	var endpoints []store.SharedEndpoint
	var err error
	switch {
	case deviceCapable:
		// 支持设备凭据的服务器：syncServerCredentials 已下发节点业务客户端权威
		// 期望状态；每次重连都重算全部已引用共享端点，确保离线期间撤销/停权/删除/
		// 解除分配或派发失败遗留的旧用户/设备客户端与路由身份被权威清理
		//（端点配置未变时 Agent 复用现有进程，不触发无谓重启）。
		endpoints, err = d.st.SharedEndpointsByServer(ctx, serverID)
	case alreadySynced && !capabilityChanged:
		endpoints, err = d.st.NonActiveEndpointsByServer(ctx, serverID)
	default:
		endpoints, err = d.st.SharedEndpointsByServer(ctx, serverID)
		if !alreadySynced || capabilityChanged {
			if nodeErr := d.provisionCatalogNodes(ctx, serverID); nodeErr != nil {
				log.Printf("dispatch: provision catalog nodes on server %d: %v", serverID, nodeErr)
				d.catalogAccessSynced.Delete(serverID)
			}
		}
	}
	if err != nil {
		d.catalogAccessSynced.Delete(serverID)
		log.Printf("dispatch: list shared endpoints for server %d: %v", serverID, err)
		return
	}
	referenced, refErr := d.st.ReferencedEndpointIDs(ctx, serverID)
	if refErr != nil {
		log.Printf("dispatch: referenced endpoints for server %d: %v", serverID, refErr)
		referenced = map[int64]bool{}
	}
	for _, ep := range endpoints {
		if !referenced[ep.ID] {
			log.Printf("dispatch: reconcile shared endpoint %d on connect skipped: not referenced by any valid chain", ep.ID)
			continue
		}
		if d.pendingEndpointApplyExists(ctx, ep.ServerID, ep.ID) {
			log.Printf("dispatch: reconcile shared endpoint %d on connect skipped: pending apply command already queued/in-flight", ep.ID)
			continue
		}
		if err := d.ReconcileSharedEndpoint(ctx, ep.ID); err != nil {
			log.Printf("dispatch: reconcile shared endpoint %d on connect: %v", ep.ID, err)
		}
	}
	// 恢复编排：该服务器上 applying/waiting_for_agent/active_unconfirmed 的链重新推进。
	d.fsm.ResumeChainsByServer(ctx, serverID)
	// 清理任务自愈：重连后清理命令恢复可达，补入队/复位队列并按可达性重算链状态，
	// 覆盖 cleanup_pending 卡死场景。
	d.ReconcileChainCleanups(ctx)
	// LKG 回滚补偿任务自愈 + 发布副作用 outbox 唤醒。
	d.ReconcileChainRollbacks(ctx)
	d.wakePublishOutbox()
}

// ReconcileStaleEndpoints 周期性自愈：遍历所有未 active 的共享端点，对服务器在线的重新下发部署命令。
// 覆盖命令死信、命令丢失、服务器短暂离线后恢复等场景。由 main.go 定时调用。
func (d *Dispatcher) ReconcileStaleEndpoints(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic("ReconcileStaleEndpoints", recovered)
		}
	}()
	d.ReconcileStaleSentCommands(ctx)
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		log.Printf("dispatch: reconcile stale endpoints: list servers: %v", err)
		return
	}
	for _, srv := range servers {
		if !d.req.IsOnline(srv.ID) {
			continue
		}
		endpoints, err := d.st.NonActiveEndpointsByServer(ctx, srv.ID)
		if err != nil {
			log.Printf("dispatch: reconcile stale endpoints server %d: %v", srv.ID, err)
			continue
		}
		referenced, refErr := d.st.ReferencedEndpointIDs(ctx, srv.ID)
		if refErr != nil {
			log.Printf("dispatch: referenced endpoints for server %d: %v", srv.ID, refErr)
			referenced = map[int64]bool{}
		}
		for _, ep := range endpoints {
			if !referenced[ep.ID] {
				log.Printf("dispatch: reconcile stale endpoint %d skipped: not referenced by any valid chain", ep.ID)
				continue
			}
			if d.pendingEndpointApplyExists(ctx, srv.ID, ep.ID) {
				// 单飞去重：该端点已有待执行/在途 apply_shared_endpoint 命令，
				// 60s 自愈不得重复入队造成命令风暴。
				log.Printf("dispatch: reconcile stale endpoint %d skipped: pending apply command already queued/in-flight", ep.ID)
			} else if err := d.ReconcileSharedEndpoint(ctx, ep.ID); err != nil {
				log.Printf("dispatch: reconcile stale endpoint %d: %v", ep.ID, err)
			} else {
				log.Printf("dispatch: reconcile stale endpoint %d (server %d, status %s)", ep.ID, srv.ID, ep.Status)
			}
			// 兜底链评估：覆盖回执丢失等边缘场景导致的链状态过期
			//（Evaluate 幂等且 active→degraded 仅首次触发告警，重复调用无副作用）。
			if chainIDs, err := d.st.ChainIDsByEndpoint(ctx, ep.ID); err == nil {
				for _, cid := range chainIDs {
					d.fsm.Evaluate(ctx, cid)
				}
			}
		}
	}
	d.ReconcileChainRollbacks(ctx)
}

// pendingEndpointApplyExists 报告端点是否已有 queued/sent 的 apply_shared_endpoint
// 命令（异常端点自愈单飞去重；查询失败按不存在处理以保持自愈能力）。
func (d *Dispatcher) pendingEndpointApplyExists(ctx context.Context, serverID, endpointID int64) bool {
	exists, err := d.st.HasPendingApplySharedEndpoint(ctx, serverID, endpointID)
	if err != nil {
		log.Printf("dispatch: check pending apply for endpoint %d: %v", endpointID, err)
		return false
	}
	return exists
}

// ChainFSM 返回链路状态机：所有链状态变更的唯一入口（panel 侧 FSM 语义操作直调，
// 如 handleDeleteServer 的 InvalidateForServerDeletion，§10）。
func (d *Dispatcher) ChainFSM() *chainFSM { return d.fsm }

// HandleMessage 处理 agent 上行业务信封（注入 ws.Hub.OnMessage）。
// 单条坏载荷/边界 panic 只记录堆栈并丢弃该消息，绝不击穿面板进程。
func (d *Dispatcher) HandleMessage(serverID int64, env shared.Envelope) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic(fmt.Sprintf("HandleMessage server=%d type=%s", serverID, env.Type), recovered)
		}
	}()
	switch env.Kind {
	case shared.KindResponse:
		d.handleCommandResponse(serverID, env)
	case shared.KindRequest:
		switch env.Type {
		case shared.TypeSettingsSync:
			d.handleAgentSettingsSync(serverID, env)
		case shared.TypeServerSettingsSync:
			d.handleServerSettingsSync(serverID, env)
		case shared.TypeServerTestResult:
			d.handleServerTestResult(serverID, env)
		default:
			log.Printf("dispatch: server %d: ignore request type=%s request_id=%s",
				serverID, env.Type, env.RequestID)
		}
	case shared.KindEvent:
		switch env.Type {
		case shared.TypeTelemetry:
			d.handleTelemetry(serverID, env)
		case shared.TypeDriftReport:
			d.handleDriftReport(serverID, env)
		case shared.TypeServerTestProgress:
			d.handleServerTestProgress(serverID, env)
		case shared.TypeLatencyReport:
			d.handleLatencyReport(serverID, env)
		default:
			log.Printf("dispatch: server %d: ignore event type=%s request_id=%s",
				serverID, env.Type, env.RequestID)
		}
	default:
		log.Printf("dispatch: server %d: ignore kind=%s type=%s request_id=%s",
			serverID, env.Kind, env.Type, env.RequestID)
	}
}

func (d *Dispatcher) handleServerTestProgress(serverID int64, env shared.Envelope) {
	var progress shared.ServerTestProgressPayload
	if err := json.Unmarshal(env.Data, &progress); err != nil || progress.SchemaVersion != shared.ServerTestSchemaVersion ||
		!shared.ValidMessageID(progress.TaskID) || progress.Generation < 1 || progress.Sequence == 0 ||
		(progress.Status != shared.ServerTestAccepted && progress.Status != shared.ServerTestRunning) {
		log.Printf("dispatch: server %d: invalid server test progress", serverID)
		return
	}
	task, err := d.st.ServerTestByServerID(d.baseCtx(), serverID)
	if err != nil || task.TaskID != progress.TaskID || task.Generation != progress.Generation || task.Status.Terminal() {
		return
	}
	d.testProgressMu.Lock()
	previous, exists := d.testProgress[serverID]
	if !exists || previous.TaskID != progress.TaskID || progress.Sequence > previous.Sequence {
		d.testProgress[serverID] = progress
	}
	d.testProgressMu.Unlock()
	if _, err := d.st.UpdateServerTestState(d.baseCtx(), serverID, progress.TaskID, progress.Generation, progress.Status); err != nil {
		log.Printf("dispatch: server %d: persist server test state: %v", serverID, err)
	}
}

func (d *Dispatcher) handleServerTestResult(serverID int64, env shared.Envelope) {
	ctx := d.baseCtx()
	var chunk shared.ServerTestResultChunkPayload
	if err := json.Unmarshal(env.Data, &chunk); err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInvalidArgument, "invalid server test result chunk", nil)
		return
	}
	outcome, err := d.st.SaveServerTestResultChunk(ctx, serverID, chunk)
	if err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInvalidArgument, err.Error(), nil)
		return
	}
	if outcome == store.ServerTestChunkComplete || outcome == store.ServerTestChunkSuperseded {
		d.testProgressMu.Lock()
		delete(d.testProgress, serverID)
		d.testProgressMu.Unlock()
	}
	switch outcome {
	case store.ServerTestChunkComplete:
		if d.events.OnServerTestCompleted != nil {
			d.events.OnServerTestCompleted(ctx, serverID, chunk.TaskID)
		}
	case store.ServerTestChunkSuperseded:
		if d.events.OnServerTestFailed != nil {
			d.events.OnServerTestFailed(ctx, serverID, chunk.TaskID, "superseded", "测试任务已被新的任务取代")
		}
	}
	d.replyAgentRequest(ctx, serverID, env, shared.CodeOK, "", shared.ServerTestResultACK{Status: string(outcome)})
}

func (d *Dispatcher) handleAgentSettingsSync(serverID int64, env shared.Envelope) {
	handleSettingsSync(d, serverID, env, agentSettingsSync)
}

// handleServerSettingsSync 处理 agent.settings.sync 的平行通道：agent 上报已应用
// effective revision，面板比对后返回逐服务器合并的 ServerSettingsDocument。
func (d *Dispatcher) handleServerSettingsSync(serverID int64, env shared.Envelope) {
	handleSettingsSync(d, serverID, env, serverSettingsSync)
}

// settingsSyncSpec 描述一条 settings.sync 通道（agent 全局 / server 逐服务器合并）的
// 差异化步骤；公共流程见 handleSettingsSync。
type settingsSyncSpec[E any] struct {
	invalidPayloadMsg string // payload 解析失败的回执文案
	reportErrMsg      string // 上报落库失败的回执文案
	loadErrMsg        string // 加载生效配置失败的回执文案
	// report 落库 agent 上报的已应用 revision 与错误。
	report func(d *Dispatcher, ctx context.Context, serverID, appliedRevision int64, lastApplyError string) error
	// load 读取当前生效配置快照。
	load func(d *Dispatcher, ctx context.Context, serverID int64) (E, error)
	// buildResult 比对上报与生效配置构造回执结果（Changed 时携带完整文档）。
	buildResult func(d *Dispatcher, ctx context.Context, payload shared.SettingsSyncPayload, panelID string, effective E) any
}

// handleSettingsSync 是两条 settings.sync 通道共用的处理流程：
// 解析 payload → 截断超长错误 → 落库上报 → 加载生效配置 → 比对后按需回包配置文档。
func handleSettingsSync[E any](d *Dispatcher, serverID int64, env shared.Envelope, spec settingsSyncSpec[E]) {
	ctx := d.baseCtx()
	var payload shared.SettingsSyncPayload
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInvalidArgument, spec.invalidPayloadMsg, nil)
		return
	}
	if len(payload.LastApplyError) > 512 {
		payload.LastApplyError = payload.LastApplyError[:512]
	}
	if err := spec.report(d, ctx, serverID, payload.AppliedRevision, payload.LastApplyError); err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInternalError, spec.reportErrMsg, nil)
		return
	}
	effective, err := spec.load(d, ctx, serverID)
	if err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInternalError, spec.loadErrMsg, nil)
		return
	}
	panelID, err := d.st.PanelInstanceID(ctx)
	if err != nil {
		d.replyAgentRequest(ctx, serverID, env, shared.CodeInternalError, "failed to load panel identity", nil)
		return
	}
	d.replyAgentRequest(ctx, serverID, env, shared.CodeOK, "", spec.buildResult(d, ctx, payload, panelID, effective))
}

// agentSettingsSync 是 agent 全局设置通道的描述。
var agentSettingsSync = settingsSyncSpec[shared.AgentSettings]{
	invalidPayloadMsg: "invalid settings sync payload",
	reportErrMsg:      "failed to record settings status",
	loadErrMsg:        "failed to load settings",
	report: func(d *Dispatcher, ctx context.Context, serverID, appliedRevision int64, lastApplyError string) error {
		return d.st.ReportAgentSettings(ctx, serverID, appliedRevision, lastApplyError)
	},
	load: func(d *Dispatcher, ctx context.Context, _ int64) (shared.AgentSettings, error) {
		return d.st.AgentSettings(ctx)
	},
	buildResult: func(d *Dispatcher, ctx context.Context, payload shared.SettingsSyncPayload, panelID string, settings shared.AgentSettings) any {
		changed := payload.PanelInstanceID != panelID ||
			payload.AppliedRevision != settings.Revision ||
			payload.LastApplyError != ""
		result := shared.AgentSettingsSyncResult{Changed: changed}
		if changed {
			result.Settings = &shared.AgentSettingsDocument{
				SchemaVersion: shared.AgentSettingsSchemaVersion,
				Panel: shared.PanelMetadata{
					InstanceID: panelID,
					Version:    d.opts.PanelVersion,
					PublicURL:  d.panelPublicURL(ctx),
					WSURL:      panelWSURL(d.panelPublicURL(ctx)),
				},
				Agent: settings,
			}
		}
		return result
	},
}

// serverSettingsEffective 是 server 通道的生效配置快照（逐服务器合并结果 + revision）。
type serverSettingsEffective struct {
	settings shared.ServerSettings
	revision int64
}

// serverSettingsSync 是逐服务器合并设置通道的描述。
var serverSettingsSync = settingsSyncSpec[serverSettingsEffective]{
	invalidPayloadMsg: "invalid server settings sync payload",
	reportErrMsg:      "failed to record server settings status",
	loadErrMsg:        "failed to load server settings",
	report: func(d *Dispatcher, ctx context.Context, serverID, appliedRevision int64, lastApplyError string) error {
		return d.st.ReportServerSettings(ctx, serverID, appliedRevision, lastApplyError)
	},
	load: func(d *Dispatcher, ctx context.Context, serverID int64) (serverSettingsEffective, error) {
		settings, revision, err := d.st.EffectiveServerSettings(ctx, serverID)
		if err != nil {
			return serverSettingsEffective{}, err
		}
		return serverSettingsEffective{settings: settings, revision: revision}, nil
	},
	buildResult: func(_ *Dispatcher, _ context.Context, payload shared.SettingsSyncPayload, panelID string, effective serverSettingsEffective) any {
		changed := (payload.PanelInstanceID != "" && payload.PanelInstanceID != panelID) ||
			payload.AppliedRevision != effective.revision ||
			payload.LastApplyError != ""
		result := shared.ServerSettingsSyncResult{Changed: changed}
		if changed {
			result.Settings = &shared.ServerSettingsDocument{
				SchemaVersion: shared.ServerSettingsSchemaVersion,
				Revision:      effective.revision,
				Server:        effective.settings,
			}
		}
		return result
	},
}

func (d *Dispatcher) replyAgentRequest(ctx context.Context, serverID int64, request shared.Envelope, code, message string, data any) {
	if data == nil {
		data = struct{}{}
	}
	response := shared.Envelope{
		Kind: shared.KindResponse, Type: request.Type,
		RequestID: request.RequestID, TraceID: request.TraceID,
		Code: code, Message: message, Data: marshalMessageData(data),
	}
	if err := d.send(ctx, serverID, response); err != nil {
		log.Printf("dispatch: server %d: send %s response: %v", serverID, request.Type, err)
	}
}

func (d *Dispatcher) panelPublicURL(ctx context.Context) string {
	if value, err := d.st.GetSetting(ctx, store.SettingPublicURL); err == nil && value != "" {
		return strings.TrimRight(value, "/")
	}
	return strings.TrimRight(d.opts.PanelPublicURL, "/")
}

func panelWSURL(publicURL string) string {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/api/agent/ws"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// NotifyAgentSettingsChanged is best effort. Agents also pull after session.open and
// periodically, so losing this hint cannot leave them permanently stale.
func (d *Dispatcher) NotifyAgentSettingsChanged(ctx context.Context, revision int64) {
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		log.Printf("dispatch: list agents for settings notification: %v", err)
		return
	}
	for _, server := range servers {
		if !d.req.IsOnline(server.ID) {
			continue
		}
		id := shared.NewMessageID()
		env := shared.Envelope{
			Kind: shared.KindEvent, Type: shared.TypeSettingsChanged,
			RequestID: id, TraceID: id,
			Data: marshalMessageData(shared.AgentSettingsChangedPayload{Revision: revision}),
		}
		if err := d.send(ctx, server.ID, env); err != nil {
			log.Printf("dispatch: notify server %d settings revision %d: %v", server.ID, revision, err)
		}
	}
}

// NotifyServerSettingsChanged is best effort; agents also pull after session.open
// and periodically. serverID=0 notifies every online server (default changed),
// otherwise only that server (custom override changed).
func (d *Dispatcher) NotifyServerSettingsChanged(ctx context.Context, serverID int64, revision int64) {
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		log.Printf("dispatch: list agents for server settings notification: %v", err)
		return
	}
	for _, server := range servers {
		if serverID != 0 && server.ID != serverID {
			continue
		}
		if !d.req.IsOnline(server.ID) {
			continue
		}
		id := shared.NewMessageID()
		env := shared.Envelope{
			Kind: shared.KindEvent, Type: shared.TypeServerSettingsChanged,
			RequestID: id, TraceID: id,
			Data: marshalMessageData(shared.ServerSettingsChangedPayload{Revision: revision}),
		}
		if err := d.send(ctx, server.ID, env); err != nil {
			log.Printf("dispatch: notify server %d server settings revision %d: %v", server.ID, revision, err)
		}
	}
}

func marshalMessageData(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

// handleTelemetry 处理周期遥测（§13）：实时读态（在线用户、内存态最新主机指标）
// 立即更新；需落库的 xray 版本、主机指标、流量快照合入 TelemetryAggregator 内存
// 缓冲，由后台 worker 以周期/高水位触发的单次 SQLite 事务批量落库，不阻塞读循环。
func (d *Dispatcher) handleTelemetry(serverID int64, env shared.Envelope) {
	var p shared.TelemetryPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Printf("dispatch: server %d: bad telemetry data: %v", serverID, err)
		return
	}
	if d.telemetry == nil {
		d.handleTelemetryImmediately(serverID, p)
		return
	}
	now := time.Now().UTC()
	snapshot := TelemetrySnapshot{
		ServerID: serverID, XrayVersion: p.XrayVersion, SampledAt: now,
	}
	if p.Host != nil {
		metrics := store.ServerMetrics{
			Load1: p.Host.Load1, Load5: p.Host.Load5, Load15: p.Host.Load15,
			CPUPercent: p.Host.CPUPercent, MemTotal: p.Host.MemTotal, MemUsed: p.Host.MemUsed,
			DiskTotal: p.Host.DiskTotal, DiskUsed: p.Host.DiskUsed,
			NetworkInterface: p.Host.NetworkInterface,
			NetworkTXBytes:   p.Host.NetworkTXBytes, NetworkRXBytes: p.Host.NetworkRXBytes,
			NetworkTXBPS: p.Host.NetworkTXBPS, NetworkRXBPS: p.Host.NetworkRXBPS,
			UptimeSeconds: p.Host.UptimeSeconds, LatencyMS: p.Host.LatencyMS,
		}
		snapshot.Metrics = &metrics
		snapshot.LatencyProbeActive = d.latencyProbeActive(p.Host.LatencyProbeActive)
	}
	if len(p.Traffic) > 0 {
		if p.XrayInstanceID == "" {
			// 与旧同步路径一致：缺少实例 ID 的流量快照无法折算增量，记录错误并丢弃。
			log.Printf("dispatch: server %d: apply traffic snapshot: xray instance id is required", serverID)
		} else {
			counters := make([]store.TrafficCounterSnapshot, 0, len(p.Traffic))
			for _, counter := range p.Traffic {
				counters = append(counters, store.TrafficCounterSnapshot{
					NodeID: counter.NodeID, EndpointID: counter.EndpointID, HopID: counter.HopID, User: counter.User,
					Up: counter.Up, Down: counter.Down,
				})
			}
			snapshot.InstanceID = p.XrayInstanceID
			snapshot.Counters = counters
		}
	}
	if snapshot.XrayVersion != "" || snapshot.Metrics != nil || len(snapshot.Counters) > 0 {
		if err := d.telemetry.Ingest(snapshot); err != nil && !errors.Is(err, ErrTelemetryAggregatorStopped) {
			log.Printf("dispatch: server %d: buffer telemetry: %v", serverID, err)
		}
	}
	// 链路延迟探测已重构为面板调度的 latency.probe 轮次（§链路统计，dispatch/latency.go）。
	// 在线用户快照：每帧全量覆盖该服务器记录（空快照 [] = 清除，保留在线时为 0 的语义）。
	// nil = 该帧未携带在线数据（agent 查询失败/不支持），保留旧快照直至新鲜度窗口过期。
	if p.OnlineUsers != nil && d.events.OnOnlineUsers != nil {
		d.events.OnOnlineUsers(serverID, p.OnlineUsers, now)
	}
}

// handleTelemetryImmediately 是未构造聚合器时的兼容同步路径（仅直接构造 Dispatcher
// 的极端测试场景使用；正常控制面始终走 group commit 聚合路径）。
func (d *Dispatcher) handleTelemetryImmediately(serverID int64, p shared.TelemetryPayload) {
	ctx := d.baseCtx()
	if d.st != nil && p.XrayVersion != "" {
		if err := d.st.UpdateServerVersion(ctx, serverID, p.XrayVersion); err != nil {
			log.Printf("dispatch: server %d: update xray version: %v", serverID, err)
		}
	}
	if d.st != nil && p.Host != nil {
		latencyProbeActive := d.latencyProbeActive(p.Host.LatencyProbeActive)
		metrics := store.ServerMetrics{
			Load1: p.Host.Load1, Load5: p.Host.Load5, Load15: p.Host.Load15,
			CPUPercent: p.Host.CPUPercent, MemTotal: p.Host.MemTotal, MemUsed: p.Host.MemUsed,
			DiskTotal: p.Host.DiskTotal, DiskUsed: p.Host.DiskUsed,
			NetworkInterface: p.Host.NetworkInterface,
			NetworkTXBytes:   p.Host.NetworkTXBytes, NetworkRXBytes: p.Host.NetworkRXBytes,
			NetworkTXBPS: p.Host.NetworkTXBPS, NetworkRXBPS: p.Host.NetworkRXBPS,
			UptimeSeconds: p.Host.UptimeSeconds, LatencyMS: p.Host.LatencyMS,
		}
		if err := d.st.SaveServerMetrics(ctx, serverID, metrics, latencyProbeActive); err != nil {
			log.Printf("dispatch: server %d: upsert metrics: %v", serverID, err)
		} else if d.events.OnTelemetryMetrics != nil {
			d.events.OnTelemetryMetrics(ctx, serverID)
		}
	}
	if d.st != nil && len(p.Traffic) > 0 {
		counters := make([]store.TrafficCounterSnapshot, 0, len(p.Traffic))
		for _, counter := range p.Traffic {
			counters = append(counters, store.TrafficCounterSnapshot{
				NodeID: counter.NodeID, EndpointID: counter.EndpointID, HopID: counter.HopID, User: counter.User,
				Up: counter.Up, Down: counter.Down,
			})
		}
		if err := d.st.ApplyTrafficSnapshot(ctx, serverID, p.XrayInstanceID, counters, time.Now().UTC()); err != nil {
			log.Printf("dispatch: server %d: apply traffic snapshot: %v", serverID, err)
		}
	}
	if p.OnlineUsers != nil && d.events.OnOnlineUsers != nil {
		d.events.OnOnlineUsers(serverID, p.OnlineUsers, time.Now().UTC())
	}
}

func (d *Dispatcher) latencyProbeActive(reported *bool) bool {
	if d.opts.PanelLifecycle != nil && d.opts.PanelLifecycle().State != shared.PanelStateActive {
		return false
	}
	return reported == nil || *reported
}

// handleDriftReport 落库配置漂移状态（§17 reconcile，仅在变化时上报）。
func (d *Dispatcher) handleDriftReport(serverID int64, env shared.Envelope) {
	var p shared.DriftPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Printf("dispatch: server %d: bad drift data: %v", serverID, err)
		return
	}
	if err := d.st.SetServerDrift(d.baseCtx(), serverID, p.Drifted); err != nil {
		log.Printf("dispatch: server %d: set drift: %v", serverID, err)
		return
	}
	if p.Drifted {
		log.Printf("dispatch: server %d: 配置漂移（外部修改），待管理员修复", serverID)
		if d.opts.Alerter != nil {
			d.opts.Alerter.Notify(serverID, alert.EventConfigDrift, "", "xray 配置被外部修改，待管理员修复")
		}
		d.recordOperation(logging.OperationEvent{
			Severity: logging.SeverityWarning, Category: logging.CategoryServer,
			Action: "server.config_drift_detected", ServerID: &serverID,
			Detail:    "xray 配置被外部修改，待管理员修复",
			RequestID: env.RequestID, TraceID: env.TraceID,
		})
	} else {
		d.recordOperation(logging.OperationEvent{
			Severity: logging.SeverityInfo, Category: logging.CategoryServer,
			Action: "server.config_drift_cleared", ServerID: &serverID,
			RequestID: env.RequestID, TraceID: env.TraceID,
		})
	}
}

// handleCommandResponse 回写命令状态与节点状态机：成功 acked/active，失败 failed。
// 无论解析、归属、关联、落库哪一步早退，deferred finishCommandResponse 都按
// request_id 释放对应在途槽位并推进下一批，绝不泄漏窗口。
func (d *Dispatcher) handleCommandResponse(serverID int64, env shared.Envelope) {
	defer d.finishCommandResponse(serverID, env.RequestID)
	ctx := d.baseCtx()
	var p shared.ApplyResultPayload
	if err := json.Unmarshal(env.Data, &p); err != nil {
		log.Printf("dispatch: server %d: bad response data: %v", serverID, err)
		return
	}
	// 归属校验：只接受命令所属服务器的回执，防跨服务器伪造/串线（§5）。
	cmd, err := d.st.CommandByRequestID(ctx, env.RequestID)
	if err != nil {
		log.Printf("dispatch: server %d: response for unknown request %s: %v", serverID, env.RequestID, err)
		return
	}
	cmdID := cmd.ID
	if cmd.ServerID != serverID {
		log.Printf("dispatch: server %d: response for command %d owned by server %d, ignored", serverID, cmdID, cmd.ServerID)
		return
	}
	if env.Type != cmd.Type || env.TraceID != cmd.TraceID {
		log.Printf("dispatch: server %d: response correlation mismatch command=%d", serverID, cmdID)
		return
	}
	d.logWebSocketRPC(serverID, *cmd, env)
	if env.Code == shared.CodeOK || env.Code == shared.CodeAccepted {
		// queued/sent → acked：回执可能先于 MarkCommandSent 落库（Flush send→mark 窗口）；
		// 死信后迟到的重复回执不得翻回终态，也不得触碰节点状态机。
		acked, err := retryStoreWrite(ctx, fmt.Sprintf("ack command %d", cmdID), func() (bool, error) {
			return d.st.MarkCommandAcked(ctx, cmdID)
		})
		if err != nil {
			log.Printf("dispatch: ack command %d failed after retries: %v", cmdID, err)
			return
		}
		if !acked {
			log.Printf("dispatch: server %d: response for command %d already terminal, ignored", serverID, cmdID)
			return
		}
		d.applyCommandOutcome(serverID, cmd, p, env, true, "")
	} else {
		errorMessage := env.Message
		if errorMessage == "" {
			errorMessage = env.Code
		}
		failed, err := retryStoreWrite(ctx, fmt.Sprintf("fail command %d", cmdID), func() (bool, error) {
			return d.st.MarkCommandFailedWithError(ctx, cmdID, errorMessage)
		})
		if err != nil {
			log.Printf("dispatch: fail command %d failed after retries: %v", cmdID, err)
			return
		}
		if !failed {
			log.Printf("dispatch: server %d: response for command %d already terminal, ignored", serverID, cmdID)
			return
		}
		d.applyCommandOutcome(serverID, cmd, p, env, false, errorMessage)
	}
}

// finishCommandResponse 释放 request_id 对应的在途槽位（跨服务器响应也能回收归属
// 服务器的槽位），并立即推进对应服务器的下一批排队命令（RC1）。
func (d *Dispatcher) finishCommandResponse(serverID int64, requestID string) {
	owner, released := d.releaseInFlightByRequestID(serverID, requestID)
	if !released {
		return
	}
	target := owner
	if target == 0 {
		target = serverID
	}
	if d.req != nil && d.req.IsOnline(target) {
		d.Flush(d.baseCtx(), target)
	}
}

// applyCommandOutcome 命令落终态后的收尾（成功/失败共用）：server_test_run 等接管型
// 命令自行维护任务状态；其余先通用记账（revision task 结果 + 操作日志），再按命令类型
// 注册的 handler 处理，未注册的走 payload 通用分支（hop → 链编排，endpoint → 端点状态机，
// node → 节点状态机）。
// applyRollbackEndpointCommandOutcome 将 rollback cleanup_endpoint 的 apply_shared_endpoint
// 回执写入端点状态机（共享端点移除失败 revision 路由后恢复 active/failed）。
func (d *Dispatcher) applyRollbackEndpointCommandOutcome(ctx context.Context, task *store.ChainRevisionTask, cmd *store.Command, p shared.ApplyResultPayload, success bool, errorMessage string) {
	if task == nil || task.Action != "cleanup_endpoint" || cmd == nil || cmd.Type != shared.TypeApplySharedEndpoint {
		return
	}
	endpointID := p.EndpointID
	if endpointID == 0 {
		var payload shared.ApplySharedEndpointPayload
		if json.Unmarshal(cmd.Data, &payload) == nil {
			endpointID = payload.EndpointID
		}
	}
	if endpointID == 0 {
		return
	}
	if _, _, err := d.efsm.ApplyResult(ctx, endpointID, cmd.ID, p.RealizedConfig, success, errorMessage); err != nil {
		log.Printf("dispatch: rollback cleanup endpoint %d apply result: %v", endpointID, err)
	}
}

func (d *Dispatcher) applyCommandOutcome(serverID int64, cmd *store.Command, p shared.ApplyResultPayload,
	env shared.Envelope, success bool, errorMessage string) {
	ctx := d.baseCtx()
	// LKG 回滚补偿命令（phase=rollback）：只同步回滚任务结果与审计日志，绝不触碰
	// 当前失败/重试拓扑的 chain_hops / node / endpoint 状态机；共享端点 cleanup_endpoint
	// 的 apply_shared_endpoint 回执仍需更新端点状态（active/failed）。
	if task, err := d.st.RevisionTaskByCommandID(ctx, cmd.ID); err == nil && task.Phase == "rollback" {
		if task.Action == "cleanup_endpoint" && cmd.Type == shared.TypeApplySharedEndpoint {
			d.applyRollbackEndpointCommandOutcome(ctx, task, cmd, p, success, errorMessage)
		}
		d.syncRevisionTaskResult(ctx, cmd.ID)
		d.recordCommandOutcome(ctx, serverID, cmd, p, env, success, errorMessage)
		return
	}
	if h, ok := commandHandlers[cmd.Type]; ok && h.takeover != nil {
		h.takeover(d, serverID, cmd, env, success, errorMessage)
		return
	}
	if cmd.Type == shared.TypeApplySharedEndpoint {
		if revision, task := d.entryEndpointByCommand(ctx, cmd.ID); task != nil {
			d.recordCommandOutcome(ctx, serverID, cmd, p, env, success, errorMessage)
			d.applyEntryEndpointResult(ctx, cmd, revision, task, p, success, errorMessage)
			return
		}
	}
	d.syncRevisionTaskResult(ctx, cmd.ID)
	d.recordCommandOutcome(ctx, serverID, cmd, p, env, success, errorMessage)
	if h, ok := commandHandlers[cmd.Type]; ok && h.respond != nil {
		h.respond(d, serverID, cmd, p, success, errorMessage)
		return
	}
	// 链跳配置件回执（§21）：路由到链编排器，不触碰节点状态机（失败定位到跳，链置 failed）。
	if p.HopID != 0 {
		d.handleChainHopResult(serverID, p, errorMessage)
		return
	}
	if p.EndpointID != 0 {
		endpointID, ok := commandEndpointID(*cmd)
		if !ok || endpointID != p.EndpointID {
			log.Printf("dispatch: command %d endpoint response correlation mismatch", cmd.ID)
			return
		}
		if _, _, err := d.efsm.ApplyResult(ctx, endpointID, cmd.ID, p.RealizedConfig, success, errorMessage); err != nil {
			log.Printf("dispatch: shared endpoint %d: %v", p.EndpointID, err)
		}
		return
	}
	// NodeID 0 表示非节点命令（add_user/remove_user 等），不触碰节点状态机。
	if p.NodeID != 0 {
		if success {
			realized, _ := json.Marshal(p.RealizedConfig)
			if err := d.st.SetNodeActive(ctx, p.NodeID, realized); err != nil {
				log.Printf("dispatch: node %d active: %v", p.NodeID, err)
			} else if d.events.OnNodePublished != nil {
				if err := d.events.OnNodePublished(ctx, p.NodeID); err != nil {
					log.Printf("dispatch: enqueue subscriptions for node %d: %v", p.NodeID, err)
				} else {
					d.completePublishOutbox(ctx, store.OutboxKindNodePublished, p.NodeID)
				}
			} else {
				d.completePublishOutbox(ctx, store.OutboxKindNodePublished, p.NodeID)
			}
			log.Printf("dispatch: server %d: node %d active (command %d)", serverID, p.NodeID, cmd.ID)
			d.advanceChainByNode(ctx, p.NodeID) // 链出口业务就绪 → 推进链编排（§21 阶段 2 起）
		} else {
			if err := d.st.SetNodeFailed(ctx, p.NodeID, errorMessage); err != nil {
				log.Printf("dispatch: node %d failed: %v", p.NodeID, err)
			}
			log.Printf("dispatch: server %d: node %d failed (command %d): %s", serverID, p.NodeID, cmd.ID, errorMessage)
			d.alertNodeFailed(serverID, p.NodeID, errorMessage)
			d.failChainByNode(ctx, p.NodeID, errorMessage) // 链出口业务失败 → 链 failed 定位到跳（§21）
		}
		return
	}
	if success {
		log.Printf("dispatch: server %d: command %d acked", serverID, cmd.ID)
	} else {
		log.Printf("dispatch: server %d: command %d failed: %s", serverID, cmd.ID, errorMessage)
	}
}

// recordCommandOutcome 记录命令回执的通用操作日志（command.succeeded / command.failed）。
func (d *Dispatcher) recordCommandOutcome(ctx context.Context, serverID int64, cmd *store.Command,
	p shared.ApplyResultPayload, env shared.Envelope, success bool, errorMessage string) {
	severity := logging.SeverityInfo
	action := "command.succeeded"
	if !success {
		severity = logging.SeverityError
		action = "command.failed"
	}
	d.recordOperation(logging.OperationEvent{
		Severity: severity, Category: logging.CategoryCommand,
		Action: action, ServerID: &serverID, NodeID: optionalID(p.NodeID),
		Detail:    d.commandDetail(ctx, *cmd, p.HopID, errorMessage),
		RequestID: env.RequestID, TraceID: env.TraceID,
	})
}

// commandHandler 按命令类型注册回执/死信处理，收敛原先分散在 4 处的类型分派
// （handleCommandResponse 成功/失败级联、Flush 死信、commandEndpointID）；
// 新增需要特殊处理的命令类型时在此登记一项即可。
type commandHandler struct {
	// takeover 非 nil 时完全接管回执处理（在通用记账前调用）。
	takeover func(d *Dispatcher, serverID int64, cmd *store.Command, env shared.Envelope, success bool, errorMessage string)
	// respond 非 nil 时在通用记账后处理回执，并跳过 payload 通用分支。
	respond func(d *Dispatcher, serverID int64, cmd *store.Command, p shared.ApplyResultPayload, success bool, errorMessage string)
	// deadLetter 非 nil 时死信后执行状态机收尾（节点/端点/跳置 failed）。
	deadLetter func(d *Dispatcher, ctx context.Context, serverID int64, cmd store.Command)
	// endpointID 非 nil 时从命令数据解析 shared-endpoint id（操作日志附带 endpoint/chain 归属用）。
	endpointID func(cmd store.Command) (int64, bool)
}

// commandHandlers 是命令类型的处理注册表（键为 shared.TypeXxx 命令类型）。
// 在 init 中构建：注册项闭包引用 Dispatcher 方法（efsm.Transition 等），而这些方法又经
// Flush/applyCommandOutcome 反查本表，包级变量直接初始化会构成初始化循环。
var commandHandlers map[string]commandHandler

func init() {
	commandHandlers = map[string]commandHandler{
		shared.TypeServerTestRun: {
			takeover: func(d *Dispatcher, serverID int64, cmd *store.Command, env shared.Envelope, success bool, errorMessage string) {
				ctx := d.baseCtx()
				var testPayload shared.ServerTestRunPayload
				if err := json.Unmarshal(cmd.Data, &testPayload); err == nil {
					if success {
						if _, err := d.st.UpdateServerTestState(ctx, serverID, testPayload.TaskID, testPayload.Generation, shared.ServerTestAccepted); err != nil {
							log.Printf("dispatch: server %d: accept server test: %v", serverID, err)
						}
					} else if err := d.st.FailServerTestCommand(ctx, serverID, testPayload.TaskID, testPayload.Generation, env.Code, errorMessage); err != nil {
						log.Printf("dispatch: server %d: fail server test command: %v", serverID, err)
					} else if d.events.OnServerTestFailed != nil {
						d.events.OnServerTestFailed(ctx, serverID, testPayload.TaskID, env.Code, errorMessage)
					}
				}
				if !success {
					d.testProgressMu.Lock()
					delete(d.testProgress, serverID)
					d.testProgressMu.Unlock()
				}
			},
			// 死信与失败回执同路径收尾：测试任务不能停在 queued，
			// 同时让自动体检历史关闭为 failed。
			deadLetter: func(d *Dispatcher, ctx context.Context, serverID int64, cmd store.Command) {
				var testPayload shared.ServerTestRunPayload
				if json.Unmarshal(cmd.Data, &testPayload) != nil {
					return
				}
				reason := "测试命令投递次数用尽（死信）"
				if err := d.st.FailServerTestCommand(ctx, serverID, testPayload.TaskID, testPayload.Generation,
					"command_dead_lettered", reason); err != nil {
					log.Printf("dispatch: server %d: fail dead-lettered server test: %v", serverID, err)
				}
				if d.events.OnServerTestFailed != nil {
					d.events.OnServerTestFailed(ctx, serverID, testPayload.TaskID,
						"command_dead_lettered", reason)
				}
				d.testProgressMu.Lock()
				delete(d.testProgress, serverID)
				d.testProgressMu.Unlock()
			},
		},
		// xray.cleanup：差异/结果投递给同步等待者（面板清理接口），不触碰节点状态机；
		// 失败回执同样投递，保留命令失败记录。
		shared.TypeCleanupXray: {
			respond: func(d *Dispatcher, serverID int64, cmd *store.Command, p shared.ApplyResultPayload, success bool, errorMessage string) {
				d.cleanupWaiters.deliver(cmd.RequestID, p.Cleanup, errorMessage)
				if success {
					log.Printf("dispatch: server %d: cleanup xray command %d acked", serverID, cmd.ID)
				} else {
					log.Printf("dispatch: server %d: cleanup xray command %d failed: %s", serverID, cmd.ID, errorMessage)
				}
			},
		},
		shared.TypeRebuildXray: {
			respond: func(d *Dispatcher, serverID int64, cmd *store.Command, p shared.ApplyResultPayload, success bool, errorMessage string) {
				d.rebuildWaiters.deliver(cmd.RequestID, p.Rebuild, errorMessage)
				if success {
					log.Printf("dispatch: server %d: rebuild xray command %d acked", serverID, cmd.ID)
				} else {
					log.Printf("dispatch: server %d: rebuild xray command %d failed: %s", serverID, cmd.ID, errorMessage)
				}
			},
		},
		// latency.probe：Accepted 即接管（结果经 latency.report 事件异步落库，
		// §链路统计）；失败/死信立即放行该服务器的下一轮。
		shared.TypeLatencyProbe: {
			takeover: func(d *Dispatcher, serverID int64, cmd *store.Command, env shared.Envelope, success bool, errorMessage string) {
				if !success {
					d.clearLatencyRound(serverID)
				}
			},
		},
		shared.TypeRemoveChainHop: {respond: respondRemoveCommand},
		shared.TypeRemoveNode:     {respond: respondRemoveCommand},
		shared.TypeApplyNode: {
			// apply_node 死信：节点不能永远卡 applying，置 failed 供管理员重试（§6）。
			deadLetter: func(d *Dispatcher, ctx context.Context, serverID int64, cmd store.Command) {
				var p shared.ApplyNodePayload
				if err := json.Unmarshal(cmd.Data, &p); err == nil && p.NodeID != 0 {
					reason := fmt.Sprintf("command %d dead-lettered after %d attempts", cmd.ID, cmd.Attempts)
					if err := d.st.SetNodeFailed(ctx, p.NodeID, reason); err != nil {
						log.Printf("dispatch: dead-letter node %d failed: %v", p.NodeID, err)
					}
					d.alertNodeFailed(serverID, p.NodeID, reason)
					d.failChainByNode(ctx, p.NodeID, reason) // 链出口业务死信 → 链 failed 定位到跳（§21）
				}
			},
		},
		shared.TypeApplySharedEndpoint: {
			deadLetter: func(d *Dispatcher, ctx context.Context, _ int64, cmd store.Command) {
				var p shared.ApplySharedEndpointPayload
				if json.Unmarshal(cmd.Data, &p) == nil && p.EndpointID != 0 {
					if _, _, err := d.efsm.ApplyResult(ctx, p.EndpointID, cmd.ID, nil, false,
						fmt.Sprintf("command %d dead-lettered after %d attempts", cmd.ID, cmd.Attempts)); err != nil {
						log.Printf("dispatch: dead-letter endpoint command %d: %v", cmd.ID, err)
					}
				}
				if revision, _ := d.entryEndpointByCommand(ctx, cmd.ID); revision != nil {
					d.advanceChain(ctx, revision.ChainID)
				}
			},
			endpointID: func(cmd store.Command) (int64, bool) {
				var p shared.ApplySharedEndpointPayload
				if json.Unmarshal(cmd.Data, &p) == nil && p.EndpointID != 0 {
					return p.EndpointID, true
				}
				return 0, false
			},
		},
		// apply_chain_hop 死信：跳置 failed，链 failed 定位到跳（§21）。
		shared.TypeApplyChainHop: {
			deadLetter: func(d *Dispatcher, ctx context.Context, _ int64, cmd store.Command) {
				var p shared.ApplyChainHopPayload
				if err := json.Unmarshal(cmd.Data, &p); err == nil && p.HopID != 0 {
					reason := fmt.Sprintf("command %d dead-lettered after %d attempts", cmd.ID, cmd.Attempts)
					if hop, err := d.st.ChainHopByID(ctx, p.HopID); err == nil {
						d.failHop(ctx, hop, reason)
					}
				}
			},
		},
		shared.TypeRemoveSharedEndpoint: {
			respond: respondRemoveCommand,
			endpointID: func(cmd store.Command) (int64, bool) {
				var p shared.RemoveSharedEndpointPayload
				if json.Unmarshal(cmd.Data, &p) == nil && p.EndpointID != 0 {
					return p.EndpointID, true
				}
				return 0, false
			},
		},
	}
}

// respondRemoveCommand 处理清理类命令（remove_*）回执：只更新命令/修订任务，
// 不得触碰当前工作拓扑的节点状态；清理失败保留任务记录，不能让已发布的数据面 revision 回滚或失效。
func respondRemoveCommand(_ *Dispatcher, serverID int64, cmd *store.Command, _ shared.ApplyResultPayload, success bool, errorMessage string) {
	if success {
		log.Printf("dispatch: server %d: cleanup command %d acked", serverID, cmd.ID)
	} else {
		log.Printf("dispatch: server %d: cleanup command %d failed: %s", serverID, cmd.ID, errorMessage)
	}
}

func (d *Dispatcher) syncRevisionTaskResult(ctx context.Context, commandID int64) {
	revisionID, err := d.st.SyncRevisionTaskResult(ctx, commandID)
	if err != nil {
		log.Printf("dispatch: sync revision task result for command %d: %v", commandID, err)
		return
	}
	if revisionID != 0 {
		d.refreshCleanupStatus(ctx, revisionID)
		d.refreshRollbackStatus(ctx, revisionID)
	}
}

// commandDetail 构造命令操作日志 Detail：统一携带 command_id/type/attempts/hop_id，
// shared-endpoint 命令附加 endpoint_id 与使用它的 chain_ids，失败/死信附加 error。
func (d *Dispatcher) commandDetail(ctx context.Context, cmd store.Command, hopID int64, errMsg string) map[string]any {
	detail := map[string]any{
		"command_id": cmd.ID,
		"type":       cmd.Type,
		"hop_id":     hopID,
		"attempts":   cmd.Attempts,
	}
	if endpointID, ok := commandEndpointID(cmd); ok {
		detail["endpoint_id"] = endpointID
		if chainIDs, err := d.st.ChainIDsByEndpoint(ctx, endpointID); err != nil {
			log.Printf("dispatch: chain ids for endpoint %d: %v", endpointID, err)
		} else if len(chainIDs) > 0 {
			detail["chain_ids"] = chainIDs
		}
	}
	if errMsg != "" {
		detail["error"] = errMsg
	}
	return detail
}

// commandEndpointID 从命令数据解析 shared-endpoint 相关命令的端点 id（非端点命令返回 false）。
// 解析逻辑随命令类型注册在 commandHandlers（endpointID 字段）。
func commandEndpointID(cmd store.Command) (int64, bool) {
	if h, ok := commandHandlers[cmd.Type]; ok && h.endpointID != nil {
		return h.endpointID(cmd)
	}
	return 0, false
}

func (d *Dispatcher) logWebSocketRPC(serverID int64, cmd store.Command, env shared.Envelope) {
	if d.opts.RequestLog == nil {
		return
	}
	duration := int64(0)
	if cmd.UpdatedAt != "" {
		if sentAt, err := time.Parse("2006-01-02 15:04:05", cmd.UpdatedAt); err == nil {
			duration = time.Since(sentAt).Milliseconds()
		}
	}
	logging.LogWebSocketRPC(d.opts.RequestLog, logging.RequestEntry{
		RequestID:  env.RequestID,
		TraceID:    env.TraceID,
		RPCType:    env.Type,
		RPCCode:    env.Code,
		DurationMS: duration,
		Attributes: map[string]string{
			"server_id":  fmt.Sprintf("%d", serverID),
			"command_id": fmt.Sprintf("%d", cmd.ID),
		},
		ErrorSummary: env.Message,
	})
}

// allowEndpointAutoRetry 端点自动重试退避：距上次自动补发不足间隔时拒绝；允许时记录本次时间。
func (d *Dispatcher) allowEndpointAutoRetry(endpointID int64) bool {
	d.endpointRetryMu.Lock()
	defer d.endpointRetryMu.Unlock()
	if last, ok := d.endpointRetriedAt[endpointID]; ok && time.Since(last) < endpointAutoRetryMinInterval {
		return false
	}
	d.endpointRetriedAt[endpointID] = time.Now()
	return true
}

// clearEndpointRetry 清除端点的自动重试退避记录（apply 成功回执时调用）。
func (d *Dispatcher) clearEndpointRetry(endpointID int64) {
	d.endpointRetryMu.Lock()
	defer d.endpointRetryMu.Unlock()
	delete(d.endpointRetriedAt, endpointID)
}

// alertNodeFailed 上报节点置 failed 事件（§19）：apply_result 失败与死信两条路径共用。
func (d *Dispatcher) alertNodeFailed(serverID, nodeID int64, reason string) {
	if d.opts.Alerter == nil {
		return
	}
	d.opts.Alerter.Notify(serverID, alert.EventNodeFailed, fmt.Sprintf("node_%d", nodeID), reason)
}

func (d *Dispatcher) recordOperation(event logging.OperationEvent) {
	if d.opts.OperationLog == nil {
		return
	}
	if err := d.opts.OperationLog.Record(d.baseCtx(), event); err != nil {
		log.Printf("dispatch: record operation %s: %v", event.Action, err)
	}
}

func optionalID(value int64) *int64 {
	if value == 0 {
		return nil
	}
	return &value
}
