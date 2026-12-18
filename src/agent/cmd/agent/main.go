// Lattix Agent：受控服务器上的独立二进制，systemd 托管（设计文档 §3）。
// 主动拨出至 Backend /api/agent/ws，一条 WS 长连接承担全部双向通信（§2）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"lattix/agent/internal/selfupdate"
	"lattix/agent/internal/servertest"
	"lattix/agent/internal/state"
	"lattix/agent/internal/xray"
	"lattix/shared"
)

var (
	version    = "dev"
	githubRepo = "BeanYa/Lattix"
)

func main() {
	panel := flag.String("panel", "ws://127.0.0.1:8080/api/agent/ws", "Backend WS 地址")
	token := flag.String("token", "", "bootstrap token（§11）；state 文件已有长期凭证时忽略本参数")
	statePath := flag.String("state", "/opt/lattix-agent/data/state.json", "长期凭证状态文件路径")
	settingsPath := flag.String("settings", "/opt/lattix-agent/data/settings.json", "面板同步设置文件路径")
	serverSettingsPath := flag.String("server-settings", "/opt/lattix-agent/data/server-settings.json", "面板同步服务器设置文件路径")
	xrayBin := flag.String("xray-bin", "/opt/lattix-agent/bin/xray", "xray 二进制路径")
	xrayConfig := flag.String("xray-config", "/opt/lattix-agent/config/xray.json", "xray 配置文件路径（agent 独占管理，§6）")
	xrayAPI := flag.String("xray-api", "127.0.0.1:10085", "xray gRPC API 地址")
	xrayRunner := flag.String("xray-runner", "systemd", "xray 服务控制方式：systemd | exec（dev 联调）")
	releaseBase := flag.String("xray-release-base", "", "xray release 下载基址（默认官方 GitHub，可指向镜像，§18）")
	showVersion := flag.Bool("version", false, "打印版本并退出")
	serverTestWorker := flag.Bool("server-test-worker", false, "run the internal server test worker")
	flag.Parse()
	// -token 为空时回退 LATTIX_TOKEN 环境变量（systemd EnvironmentFile 注入路径），token 不进 argv。
	*token = installToken(*token)
	*panel = normalizePanelWS(*panel)
	if *serverTestWorker {
		if err := servertest.WorkerMain(os.Stdin, os.Stdout); err != nil {
			log.Printf("server test worker: %v", err)
			os.Exit(1)
		}
		return
	}
	if *showVersion {
		fmt.Println(version)
		return
	}

	mgr := xray.NewManager(*xrayBin, *xrayConfig, *xrayAPI, xray.NewRunner(*xrayRunner, *xrayBin, *xrayConfig))
	defer mgr.Close()
	if *releaseBase != "" {
		mgr.SetReleaseBase(*releaseBase) // 镜像/代理下载源（§18）
	}
	st, err := state.Load(*statePath)
	if err != nil {
		log.Printf("load state: %v (ignored)", err)
	}
	mgr.SetChainPieces(st.ChainPieces) // 链 piece 落盘记录：重启重建 config.json 的依据（§21.1）
	document, err := state.LoadSettings(*settingsPath)
	if err != nil {
		log.Printf("load settings: %v (using defaults)", err)
	}
	runtime := newRuntimeSettings(document)
	serverDocument, err := state.LoadServerSettings(*serverSettingsPath)
	if err != nil {
		log.Printf("load server settings: %v (using defaults)", err)
	}
	serverRuntime := newServerRuntimeSettings(serverDocument)
	panelRuntime := newPanelStateTracker(st.PanelObservation)
	testManager, err := servertest.NewManager(filepath.Dir(*statePath), version)
	if err != nil {
		log.Printf("load server test task: %v (continuing in idle state)", err)
	}
	// 服务器测试在 Agent 侧异步执行，Manager 自行持久化任务与结果；命令队列
	// 不能在 after 中等待测试结束——一次体检可持续数分钟，阻塞队列会让节点、
	// 用户配置与升级命令全部滞留，重连后的首连体检尤其明显。
	commandQueue, err := newPersistentCommandQueue(
		filepath.Join(filepath.Dir(*statePath), "command-queue.json"),
		nil,
	)
	if err != nil {
		log.Printf("load command queue: %v (continuing with empty queue)", err)
	}
	resultStore, err := newCommandResultStore(
		filepath.Join(filepath.Dir(*statePath), "command-results.json"),
	)
	if err != nil {
		log.Printf("load command results: %v (continuing with empty results)", err)
	}
	upgrades := newAgentUpgradeTracker()
	upgrades.results = resultStore
	// 主循环长期依赖打包：run/handle 与会话协程共享。
	ctx := &agentContext{
		statePath:          *statePath,
		settingsPath:       *settingsPath,
		serverSettingsPath: *serverSettingsPath,
		mgr:                mgr,
		st:                 st,
		settings:           runtime,
		serverSettings:     serverRuntime,
		panel:              panelRuntime,
		tests:              testManager,
		queue:              commandQueue,
		probes:             newProbeRunner(),
		upgrades:           upgrades,
		results:            resultStore,
		observations:       newPanelObservationPersister(*statePath, st),
		session:            &activeSessionState{},
	}
	ctx.commandConn = &safeConn{route: func() *safeConn {
		conn, _ := ctx.currentSession()
		return conn
	}}
	// 权威同步协调器属于整个 Agent 生命周期（跨 WS 重连共享），并从 statePath
	// 同目录的持久化代际状态恢复；必须在任何出队命令前创建。
	_ = ctx.syncState()
	defer func() {
		if ctx.sync != nil {
			ctx.sync.Close()
		}
	}()
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()
	// Register the synchronous queue flush hook used by every process-exit
	// path (SIGTERM/SIGINT handler, agent upgrade, uninstall cleaner).
	exitFlushFn = func() {
		if commandQueue != nil {
			if err := commandQueue.Flush(); err != nil {
				log.Printf("flush command queue before exit: %v", err)
			}
		}
	}
	defer exitFlushFn()
	watchShutdownSignals(cancelRoot, exitFlushFn, func() {
		if mgr != nil {
			mgr.DisableGuardian()
		}
	})
	// xray 状态缓存周期刷新（有界 timeout），遥测/握手只读缓存不再直接 fork（RC3）。
	go mgr.RunStatusRefresh(rootCtx, 0)
	// xray 运行态崩溃自愈守护（user 模式/systemd 未拉起场景均覆盖）。
	go mgr.RunGuardian(rootCtx)
	connectionPath := filepath.Join(filepath.Dir(*statePath), "connection.json")
	// 连接状态机（state.ConnState*）：进程内跟踪当前状态并校验每次写入的转换，
	// connection.json 的状态序列保持严谨（connecting → online → backoff → connecting …，
	// 显式拒绝 → auth_rejected 终态）。
	currentConnState := state.ConnStateConnecting
	var connectionStatusMu sync.Mutex
	saveConnectionStatus := func(connected bool, stateName string, connectionErr error) {
		connectionStatusMu.Lock()
		defer connectionStatusMu.Unlock()
		if !state.ValidConnectionTransition(currentConnState, stateName) {
			log.Printf("connection state: illegal transition %s → %s (kept %s)", currentConnState, stateName, currentConnState)
			return
		}
		currentConnState = stateName
		message := ""
		if connectionErr != nil {
			message = connectionErr.Error()
			if len(message) > 512 {
				message = message[:512]
			}
		}
		if err := state.SaveConnectionStatus(connectionPath, state.ConnectionStatus{
			Connected: connected, State: currentConnState, Panel: *panel, ServerID: st.ConnectionServerID(),
			AgentVersion: version, PID: os.Getpid(), ChangedAt: time.Now().UTC(), LastError: message,
		}); err != nil {
			log.Printf("save connection status: %v", err)
		}
	}
	saveConnectionStatus(false, state.ConnStateConnecting, nil)
	tok := selectInitialToken(st.Token, *token)
	if tok == "" {
		log.Fatal("-token is required for first connect")
	}
	failures := 0
	for {
		saveConnectionStatus(false, state.ConnStateConnecting, nil)
		newTok, err := run(*panel, tok, saveConnectionStatus, ctx)
		if newTok != "" {
			tok = newTok // 内存兜底：state 落盘失败时仍能凭内存中的 token 重连（§5）
			failures = 0
		} else {
			failures++
		}
		if err != nil {
			if authenticationRejected(err) {
				saveConnectionStatus(false, state.ConnStateAuthRejected, err)
				_ = state.SaveWith(*statePath, st, func(s *state.State) {
					s.AuthRejected = true
				})
				log.Printf("connection: 面板明确拒绝当前凭证（面板可能已重建或凭证已替换）；已停止自动重试，请使用新面板安装命令重新绑定后重启 Agent")
				waitForShutdown(rootCtx)
				return
			}
			saveConnectionStatus(false, state.ConnStateBackoff, err)
			settings, _, _, _ := runtime.snapshot()
			observed, _ := panelRuntime.snapshot()
			delay := nextReconnectDelay(err, settings, failures, observed)
			log.Printf("connection: %v (retrying in %s)", err, delay.Round(time.Millisecond))
			time.Sleep(delay)
		}
	}
}

// waitForShutdown keeps the managed process alive after an explicit credential
// rejection. This prevents systemd Restart=always and the user-mode watchdog
// from turning a terminal authentication result into an infinite retry loop.
// A reinstall/restart supplies a new bootstrap credential and terminates this
// process through SIGTERM/SIGINT (handled by watchShutdownSignals in main).
func waitForShutdown(ctx context.Context) {
	<-ctx.Done()
}

// shutdownSequence performs the ordered graceful-exit work shared by every
// shutdown trigger: cancel background work, synchronously flush the command
// queue first, then disable xray crash recovery (which may wait on m.mu for a
// long xray operation) and exit. Flushing before disable guarantees SIGTERM
// never loses queued commands to a blocked DisableGuardian call.
func shutdownSequence(cancel context.CancelFunc, flush func(), disable func(), exit func(int)) {
	if cancel != nil {
		cancel()
	}
	if flush != nil {
		flush()
	}
	if disable != nil {
		disable()
	}
	if exit != nil {
		exit(0)
	}
}

// watchShutdownSignals unifies SIGTERM/SIGINT handling in main: it cancels
// background work, disables xray crash recovery and synchronously flushes the
// command queue before exiting.
func watchShutdownSignals(cancel context.CancelFunc, flush func(), disable func()) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer recoverGoroutine("shutdown signal handler")
		sig := <-sigCh
		log.Printf("signal %s received: cancelling and flushing command queue before exit", sig)
		shutdownSequence(cancel, flush, disable, exitProcessFn)
	}()
}

// safeConn 串行化 WS 写帧（业务回执与遥测协程并发写，gorilla 不允许并发写）。
// route 非空时表示这是一个动态路由写句柄：每次写入解析到当前活跃连接，
// 使跨重连执行的离线命令回执能够落到新连接而不是已关闭的旧连接。
type safeConn struct {
	conn  *websocket.Conn
	mu    sync.Mutex
	route func() *safeConn
	// peerCapabilities 是 Panel 在 WS 握手响应头声明的能力集合（构造后不可变）。
	// 旧版 Panel 不返回该头时为空集，维持 1MiB 单帧语义，100% 向后兼容。
	peerCapabilities shared.Capabilities
	// capture 非空时仅捕获回执而不写网络（应用层分段同步重组载荷后以原命令
	// request_id/type 执行，捕获回执后由分段处理器统一写回当前连接）。
	capture func(shared.Envelope)
}

// supportsFrameChunk 报告 Panel 是否协商了 frame_chunk_v1。
func (s *safeConn) supportsFrameChunk() bool {
	return s != nil && s.peerCapabilities.SupportsFrameChunk()
}

var errNoActiveSession = errors.New("no active agent session")

func (s *safeConn) target() *safeConn {
	if s == nil {
		return nil
	}
	if s.route != nil {
		return s.route()
	}
	return s
}

// active reports whether the route currently resolves to a live WS connection.
func (s *safeConn) active() bool {
	target := s.target()
	if target == nil {
		return false
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	return target.conn != nil
}

// WS 应用层心跳（§2）：Agent 每 30s 发 Ping，Panel 回 Pong；任一侧
// wsReadTimeout 内无任何字节即判定连接死亡并由外层策略退避重连。
const wsReadTimeout = 90 * time.Second

// wsWriteTimeout 是 pong 应答等控制帧的单次写超时。
const wsWriteTimeout = 10 * time.Second

// wsBusinessWriteTimeout 是业务 JSON 帧的显式写期限（15–30s）；超时关闭连接重连。
var wsBusinessWriteTimeout = 20 * time.Second

// wsUpgradeExitDelay 是自升级发送 WS Close 后等待内核刷新发送缓冲再退出的时间。
const wsUpgradeExitDelay = 250 * time.Millisecond

// wsDialTimeout 是拨号连接到 Panel 的单次显式超时（含 TCP + WS 握手）。
var wsDialTimeout = 15 * time.Second

// wsInitialHeartbeatMaxDelay 限制连接建立后首个心跳的随机延迟上限（≤10s）。
const wsInitialHeartbeatMaxDelay = 10 * time.Second

// maxWSMessageBytes bounds a single control-plane envelope in either
// direction. Normal configuration and telemetry messages are far smaller.
const maxWSMessageBytes = 1 << 20

var errFrameTooLarge = errors.New("websocket frame exceeds maximum message size")

// 分片重组器参数与 GC 周期使用包级 var，便于测试注入短超时/短清理周期。
var (
	agentChunkAssemblerOptions = shared.DefaultChunkAssemblerOptions()
	agentChunkGCInterval       = shared.ChunkGCInterval
)

func (s *safeConn) writeJSON(v any) error {
	if s.capture != nil {
		if env, ok := v.(shared.Envelope); ok {
			s.capture(env)
			return nil
		}
	}
	target := s.target()
	if target == nil {
		return errNoActiveSession
	}
	if target != s {
		return target.writeJSON(v)
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	limit := maxWSMessageBytes
	if target.supportsFrameChunk() {
		limit = shared.MaxChunkedMessageBytes
	}
	if len(payload) > limit {
		return fmt.Errorf("%w: %d bytes > %d bytes", errFrameTooLarge, len(payload), limit)
	}
	var frames [][]byte
	if target.supportsFrameChunk() && len(payload) > shared.FrameChunkThreshold {
		chunks, err := shared.EncodeFrameChunks(payload)
		if err != nil {
			return fmt.Errorf("%w: %v", errFrameTooLarge, err)
		}
		frames = make([][]byte, 0, len(chunks))
		for _, chunk := range chunks {
			raw, err := json.Marshal(chunk)
			if err != nil {
				return err
			}
			frames = append(frames, raw)
		}
	} else {
		frames = [][]byte{payload}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return errNoActiveSession
	}
	for _, frame := range frames {
		if err := s.conn.SetWriteDeadline(time.Now().Add(wsBusinessWriteTimeout)); err != nil {
			_ = s.conn.Close()
			return err
		}
		if err := s.conn.WriteMessage(websocket.TextMessage, frame); err != nil {
			// 写超时/写失败说明连接已不可用：关闭底层连接，让读循环返回并触发重连。
			_ = s.conn.Close()
			return err
		}
	}
	return nil
}

// writeControl 不再持有 safeConn.mu：gorilla/websocket 内部已串行化控制帧写，
// 避免心跳 Ping 与业务 writeJSON 互相阻塞（RC6）。
func (s *safeConn) writeControl(messageType int, data []byte) error {
	target := s.target()
	if target == nil {
		return errNoActiveSession
	}
	if target != s {
		return target.writeControl(messageType, data)
	}
	if s.conn == nil {
		return errNoActiveSession
	}
	return s.conn.WriteControl(messageType, data, time.Now().Add(wsWriteTimeout))
}

func (s *safeConn) writeClose(code int, reason string) error {
	return s.writeControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason))
}

// activeSessionState 跟踪当前已 ready 的活跃 WS 会话，供跨重连的离线命令
// 执行器在最终回执阶段路由到当前连接。
type activeSessionState struct {
	mu      sync.RWMutex
	conn    *safeConn
	latency *latencyTracker
}

func (s *activeSessionState) set(conn *safeConn, latency *latencyTracker) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.conn, s.latency = conn, latency
	s.mu.Unlock()
}

func (s *activeSessionState) clear(conn *safeConn) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.conn == conn {
		s.conn, s.latency = nil, nil
	}
	s.mu.Unlock()
}

func (s *activeSessionState) current() (*safeConn, *latencyTracker) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn, s.latency
}

// agentContext 打包 agent 主循环的长期依赖：落盘路径、本地状态、各运行时
// 设置源与功能管理器。main 构造一次，run/handle 与会话协程共享，
// 避免同一组依赖成群穿越参数列表。
type agentContext struct {
	statePath          string
	settingsPath       string
	serverSettingsPath string
	mgr                *xray.Manager
	st                 *state.State
	settings           *runtimeSettings
	serverSettings     *serverRuntimeSettings
	panel              *panelStateTracker
	tests              *servertest.Manager
	queue              *persistentCommandQueue
	probes             *probeRunner
	upgrades           *agentUpgradeTracker
	results            *commandResultStore
	observations       *panelObservationPersister
	session            *activeSessionState
	commandConn        *safeConn
	sync               *syncCoordinator
	// syncApply 仅测试注入：替换分段同步重组后对完整内层命令的执行器（生产为
	// handle 递归执行并捕获回执；nil 即生产路径）。
	syncApply func(inner shared.Envelope, ctx *agentContext, latency *latencyTracker) *shared.Envelope
}

// syncState 惰性创建本 Agent 进程的分段同步协调器（命令队列单线程执行，无需额外锁）。
// 状态文件位于 state 同目录，持久化各目标已应用的最高代际/摘要/回执缓存，保证
// 进程重启后持久化队列中的旧快照仍被拒绝。
func (c *agentContext) syncState() *syncCoordinator {
	if c.sync == nil {
		stateFile := ""
		if c.statePath != "" {
			stateFile = filepath.Join(filepath.Dir(c.statePath), "sync-state.json")
		}
		c.sync = newSyncCoordinatorWithPersistence(defaultSyncCoordinatorLimits(), stateFile)
	}
	return c.sync
}

func (c *agentContext) setActiveSession(conn *safeConn, latency *latencyTracker) {
	if c.session != nil {
		c.session.set(conn, latency)
	}
}

func (c *agentContext) clearActiveSession(conn *safeConn) {
	if c.session != nil {
		c.session.clear(conn)
	}
}

func (c *agentContext) currentSession() (*safeConn, *latencyTracker) {
	if c.session == nil {
		return nil, nil
	}
	return c.session.current()
}

// executeQueuedCommand 执行持久化命令队列中的命令：写回执通过 ctx.commandConn
// 动态路由到当前活跃连接，命令执行期间重连也能落到新连接（RC1/RC7）。
func (c *agentContext) executeQueuedCommand(envelope shared.Envelope, fallbackConn *safeConn, fallbackLatency *latencyTracker) {
	// 先确保父 ctx 持有共享协调器再做值拷贝；否则每个出队副本都会从 nil 惰性
	// 新建协调器，分片/代际状态无法跨出队保留（跨 WS 重连与普通命令同样失效）。
	_ = c.syncState()
	direct := *c
	direct.queue = nil
	writer := c.commandConn
	if writer == nil {
		writer = fallbackConn
	}
	latency := fallbackLatency
	if _, currentLatency := c.currentSession(); currentLatency != nil {
		latency = currentLatency
	}
	if latency == nil {
		latency = newLatencyTracker()
	}
	handle(writer, envelope, latency, &direct)
}

// run 建立连接并完成首连认证，返回本次换发/确认的 token 与断开原因；到达 online
// （session.ready 完成）时经 saveConnectionStatus 落盘 online 快照（与外层同一连接状态机校验）。
// ctx.st 为已加载的落盘状态：session.open 换发后更新凭证字段并整体落盘（保留链 piece 记录）。
func run(panel, token string, saveConnectionStatus func(connected bool, stateName string, connectionErr error), ctx *agentContext) (string, error) {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	// 声明本 Agent 支持的大帧分片能力：旧版 Panel 会忽略未知 HTTP 头（能力集为空），
	// 仅当新版 Panel 在握手响应头返回 frame_chunk_v1 时才启用分片发送/接收。
	header.Set(shared.CapabilitiesHeader, shared.FormatCapabilities(
		shared.CapabilityFrameChunkV1, shared.CapabilityDeviceCredentialsV1,
		shared.CapabilitySyncChunksV1))
	dialCtx, cancelDial := context.WithTimeout(context.Background(), wsDialTimeout)
	conn, response, err := websocket.DefaultDialer.DialContext(dialCtx, panel, header)
	cancelDial()
	if err != nil {
		if response != nil && response.Body != nil {
			defer response.Body.Close()
		}
		if explicitAuthenticationRejection(response) {
			return "", errAuthenticationRejected
		}
		if panelTemporarilyUnavailable(response) {
			if panelFaultedResponse(response) {
				return "", errPanelFaulted
			}
			return "", errPanelDraining
		}
		if detail := handshakeErrorDescription(response); detail != "" {
			return "", fmt.Errorf("%w [%s]", err, detail)
		}
		return "", err
	}
	defer conn.Close()
	peerCapabilities := responseCapabilities(response)
	// 发送端严格按对端响应头声明决定是否分片；接收端始终具备 ChunkAssembler，
	// 即使反向代理单向剥离了响应能力头，Panel 发来的合法 frame.chunk（每片约
	// 350KiB < 1MiB 读上限）仍可被安全重组，避免断连死循环。
	if peerCapabilities.SupportsFrameChunk() {
		conn.SetReadLimit(shared.MaxChunkedMessageBytes)
	} else {
		conn.SetReadLimit(maxWSMessageBytes)
	}
	done := make(chan struct{})
	defer close(done)
	sc := &safeConn{conn: conn, peerCapabilities: peerCapabilities}
	assembler := shared.NewChunkAssembler(agentChunkAssemblerOptions)
	allowChunk := true
	defer assembler.Reset()
	go func() {
		defer recoverGoroutine("chunk gc")
		ticker := time.NewTicker(agentChunkGCInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				assembler.GCExpired()
			case <-done:
				return
			}
		}
	}()

	// 独立的 liveness Ping 负责保活；latency Ping 只在 active 生命周期采样。
	conn.SetReadDeadline(time.Now().Add(wsReadTimeout))

	// Every authenticated WebSocket starts with an application session open.
	xrayVer, xrayRunning := ctx.mgr.Version()
	openID := shared.NewMessageID()
	open := shared.Envelope{
		Kind:      shared.KindRequest,
		Type:      shared.TypeSessionOpen,
		RequestID: openID,
		TraceID:   openID,
		Data: mustJSON(shared.SessionOpenPayload{
			ProtocolVersion: 1,
			AgentVersion:    version,
			XrayVersion:     xrayVer,
			XrayRunning:     xrayRunning,
			NICAddresses:    nonLoopbackAddrs(),
			LastLifecycle:   lifecycleVersion(ctx.st.PanelObservation),
		}),
	}
	if err := sc.writeJSON(open); err != nil {
		return "", fmt.Errorf("send session open: %w", err)
	}

	// The first response carries the complete lifecycle snapshot.
	var resp shared.Envelope
	if err := readChunkedEnvelope(conn, assembler, allowChunk, &resp); err != nil {
		return "", fmt.Errorf("read session open response: %w", err)
	}
	if err := resp.Validate(); err != nil {
		return "", fmt.Errorf("invalid session open response: %w", err)
	}
	if resp.Kind != shared.KindResponse || resp.Type != shared.TypeSessionOpen || resp.RequestID != openID {
		return "", fmt.Errorf("unexpected first frame: kind=%s type=%s request_id=%s",
			resp.Kind, resp.Type, resp.RequestID)
	}
	if resp.Code != shared.CodeOK {
		return "", fmt.Errorf("session open failed: %s: %s", resp.Code, resp.Message)
	}
	var opened shared.SessionOpenResult
	if err := json.Unmarshal(resp.Data, &opened); err != nil {
		return "", fmt.Errorf("bad session open result: %w", err)
	}
	newToken := token
	if opened.IssuedToken != "" {
		newToken = opened.IssuedToken
	}
	credential, err := shared.ParseCredential(newToken)
	if err != nil {
		return "", fmt.Errorf("bad issued credential: %w", err)
	}
	crossPanelRebind := ctx.st.PanelInstanceID != "" && ctx.st.PanelInstanceID != credential.PanelInstanceID
	if crossPanelRebind {
		if err := ctx.mgr.ResetForPanelRebind(); err != nil {
			return "", fmt.Errorf("reset previous panel configuration: %w", err)
		}
		ctx.st.Reset()
		ctx.settings.resetForPanelRebind()
	}
	if opened.PanelState.PanelInstanceID != credential.PanelInstanceID ||
		!ctx.panel.apply(opened.PanelState, true) {
		return "", fmt.Errorf("invalid panel lifecycle snapshot")
	}
	saved := state.SaveWith(ctx.statePath, ctx.st, func(s *state.State) {
		s.Token, s.ServerID = newToken, opened.ServerID
		s.PanelInstanceID, s.CredentialEpoch = credential.PanelInstanceID, credential.Epoch
		s.PanelObservation = &opened.PanelState
		s.AuthRejected = false
	}) == nil
	if !saved {
		// 落盘失败由外层内存兜底（§5），但进程重启前未落盘将需凭证刷新。
		log.Printf("save state: failed (WARNING: in-memory token will be used for reconnects)")
	}
	log.Printf("authenticated as server %d session=%s kind=%s", opened.ServerID, opened.SessionID, opened.SessionKind)
	// 握手路径非阻塞：快速判定已满足则跳过，不满足时后台异步确保，绝不在
	// session.ready 之前等待 xray 配置锁（RC3）。
	ctx.mgr.EnsureTelemetryFeaturesAsync()
	latency := newLatencyTracker()
	latency.setEnabled(opened.PanelState.State == shared.PanelStateActive)
	conn.SetPongHandler(func(data string) error {
		conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		return latency.handlePong(data)
	})
	if opened.CredentialExchangeID != "" && saved {
		if err := exchangeCredentialChunked(sc, conn, assembler, allowChunk, opened.CredentialExchangeID); err != nil {
			return newToken, err
		}
	}
	// A lightweight keepalive proves the new session in both directions. It is
	// deliberately excluded from latency samples.
	time.Sleep(time.Duration(rand.Intn(1001)) * time.Millisecond)
	if err := sendLiveness(sc); err != nil {
		return newToken, fmt.Errorf("initial liveness: %w", err)
	}
	if err := markSessionReadyChunked(sc, conn, assembler, allowChunk, opened.SessionID, ctx.panel, ctx.statePath, ctx.st, latency); err != nil {
		return newToken, err
	}
	saveConnectionStatus(true, state.ConnStateOnline, nil)
	ctx.setActiveSession(sc, latency)
	defer ctx.clearActiveSession(sc)
	upgradeAttachment, err := ctx.upgrades.attach(sc, saveConnectionStatus)
	if err != nil {
		return newToken, fmt.Errorf("report agent lifecycle: %w", err)
	}
	defer func() {
		// Unblock any current lifecycle writer before waiting for its attachment lock.
		_ = conn.Close()
		ctx.upgrades.detach(upgradeAttachment)
	}()
	ctx.tests.Attach(func(envelope shared.Envelope) error { return sc.writeJSON(envelope) })
	defer ctx.tests.Detach()
	queueAttachment := ctx.queue.AttachBatch(
		func(envelope shared.Envelope) {
			// 队列内命令已随日志落盘，直接分发不再入队；回执动态路由到当前活跃连接。
			ctx.executeQueuedCommand(envelope, sc, latency)
		},
		func(envelopes []shared.Envelope) bool {
			return ctx.executeQueuedCommandBatch(envelopes, sc, latency)
		},
	)
	defer ctx.queue.Detach(queueAttachment)
	var resultAttachment uint64
	if ctx.results != nil {
		resultAttachment = ctx.results.Attach(func(envelope shared.Envelope) error {
			return sc.writeJSON(envelope)
		})
		defer ctx.results.Detach(resultAttachment)
	}
	agentSync := ctx.agentSettingsSync()
	serverSync := ctx.serverSettingsSync()
	agentSync.send(sc)
	serverSync.send(sc)
	maybeReconcileXray(ctx.mgr, ctx.serverSettings)

	// Liveness remains active in every connected lifecycle state.
	go func() {
		defer recoverGoroutine("heartbeat")
		time.Sleep(time.Duration(rand.Int63n(int64(wsInitialHeartbeatMaxDelay) + 1)))
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := sendLiveness(sc); err != nil {
					log.Printf("liveness: %v", err)
					_ = conn.Close()
					return
				}
			case <-done:
				return
			}
		}
	}()
	go runLatencyProbes(done, conn, sc, latency, ctx.panel)

	// Telemetry does not wait for a latency sample.
	go func() {
		defer recoverGoroutine("telemetry")
		t := newTelemetry(ctx.mgr, latency.snapshot)
		send := func() bool {
			for _, env := range buildTelemetryEnvelopes(t.collect()) {
				if err := sc.writeJSON(env); err != nil {
					logTelemetryError(err)
					return false
				}
			}
			return true
		}
		if !send() {
			return
		}
		for {
			if !ctx.settings.waitInterval(done, func(settings shared.AgentSettings) time.Duration {
				return time.Duration(settings.Telemetry.IntervalSeconds) * time.Second
			}) {
				return
			}
			if !send() {
				return
			}
		}
	}()

	// 配置漂移检测（§17 reconcile）：仅在状态变化时上报。
	go func() {
		defer recoverGoroutine("drift detection")
		drifted := false
		check := func() bool {
			d, err := ctx.mgr.ConfigDrift()
			if err != nil {
				log.Printf("drift check: %v", err)
				return true
			}
			if d != drifted {
				drifted = d
				if d {
					log.Printf("config drift detected: config.json 被外部修改")
				}
				messageID := shared.NewMessageID()
				env := shared.Envelope{
					Kind:      shared.KindEvent,
					Type:      shared.TypeDriftReport,
					RequestID: messageID,
					TraceID:   messageID,
					Data:      mustJSON(shared.DriftPayload{Drifted: d}),
				}
				if err := sc.writeJSON(env); err != nil {
					log.Printf("drift report: %v", err)
					return false
				}
			}
			return true
		}
		if !check() {
			return
		}
		for {
			if !ctx.settings.waitInterval(done, func(settings shared.AgentSettings) time.Duration {
				return time.Duration(settings.DriftDetection.IntervalSeconds) * time.Second
			}) {
				return
			}
			if !check() {
				return
			}
		}
	}()

	go periodicSettingsPull(done, func() error { return agentSync.send(sc) })
	go periodicSettingsPull(done, func() error { return serverSync.send(sc) })

	for {
		var env shared.Envelope
		if err := readChunkedEnvelope(conn, assembler, allowChunk, &env); err != nil {
			return newToken, err
		}
		conn.SetReadDeadline(time.Now().Add(wsReadTimeout)) // 任何消息到达即续期
		handle(sc, env, latency, ctx)
	}
}

// readChunkedEnvelope 读取下一条完整业务信封：普通文本帧保持原有解码语义；
// 分片帧经连接自带的 ChunkAssembler 重组并校验总字节与 sha256 后返回原始 JSON，
// 上层 handle 完全无感。接收端不依赖对端能力头（allowChunk 仅保留签名兼容），
// 避免反向代理单向剥离响应头导致合法分片被拒绝；安全护栏完全由 assembler 承担。
func readChunkedEnvelope(conn *websocket.Conn, assembler *shared.ChunkAssembler, allowChunk bool, target *shared.Envelope) error {
	_ = allowChunk
	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if messageType != websocket.TextMessage {
			return errors.New("message must be a JSON text frame")
		}
		if shared.IsFrameChunk(data) {
			if assembler == nil {
				return errors.New("frame.chunk received without chunk assembler")
			}
			chunk, chunkData, err := shared.DecodeFrameChunkWithData(data)
			if err != nil {
				return err
			}
			assembled, complete, err := assembler.AcceptDecoded(chunk, chunkData)
			if err != nil {
				return err
			}
			if !complete {
				continue
			}
			data = assembled
		}
		return json.Unmarshal(data, target)
	}
}

// responseCapabilities 从 Panel 的 WS 握手响应头解析能力集合；旧版 Panel 不返回
// 该头时能力集为空，Agent 保持 1MiB 单帧语义。
func responseCapabilities(response *http.Response) shared.Capabilities {
	if response == nil {
		return shared.Capabilities{}
	}
	return shared.ParseCapabilities(response.Header.Get(shared.CapabilitiesHeader))
}

func lifecycleVersion(snapshot *shared.PanelLifecycleSnapshot) *shared.LifecycleVersion {
	if snapshot == nil || snapshot.Epoch == "" || snapshot.Revision == 0 {
		return nil
	}
	version := snapshot.Version()
	return &version
}

func exchangeCredential(sc *safeConn, conn *websocket.Conn, exchangeID string) error {
	return exchangeCredentialChunked(sc, conn, nil, false, exchangeID)
}

func exchangeCredentialChunked(sc *safeConn, conn *websocket.Conn, assembler *shared.ChunkAssembler, allowChunk bool, exchangeID string) error {
	id := shared.NewMessageID()
	request := shared.Envelope{
		Kind: shared.KindRequest, Type: shared.TypeCredentialCommit,
		RequestID: id, TraceID: id,
		Data: mustJSON(shared.CredentialCommitPayload{ExchangeID: exchangeID}),
	}
	if err := sc.writeJSON(request); err != nil {
		return fmt.Errorf("send credential commit: %w", err)
	}
	response, err := readExpectedResponseChunked(conn, assembler, allowChunk, shared.TypeCredentialCommit, id)
	if err != nil {
		return fmt.Errorf("credential commit: %w", err)
	}
	if response.Code != shared.CodeOK {
		return fmt.Errorf("credential commit failed: %s: %s", response.Code, response.Message)
	}
	return nil
}

func markSessionReady(sc *safeConn, conn *websocket.Conn, sessionID string,
	panelRuntime *panelStateTracker, statePath string, st *state.State, latency *latencyTracker) error {
	return markSessionReadyChunked(sc, conn, nil, false, sessionID, panelRuntime, statePath, st, latency)
}

func markSessionReadyChunked(sc *safeConn, conn *websocket.Conn, assembler *shared.ChunkAssembler, allowChunk bool, sessionID string,
	panelRuntime *panelStateTracker, statePath string, st *state.State, latency *latencyTracker) error {
	for attempts := 0; attempts < 3; attempts++ {
		observed, _ := panelRuntime.snapshot()
		id := shared.NewMessageID()
		request := shared.Envelope{
			Kind: shared.KindRequest, Type: shared.TypeSessionReady,
			RequestID: id, TraceID: id,
			Data: mustJSON(shared.SessionReadyPayload{
				SessionID: sessionID, Lifecycle: observed.Version(),
			}),
		}
		if err := sc.writeJSON(request); err != nil {
			return fmt.Errorf("send session ready: %w", err)
		}
		response, err := readExpectedResponseChunked(conn, assembler, allowChunk, shared.TypeSessionReady, id)
		if err != nil {
			return fmt.Errorf("session ready: %w", err)
		}
		if response.Code == shared.CodeOK {
			return nil
		}
		if response.Code != shared.CodeConflict {
			return fmt.Errorf("session ready failed: %s: %s", response.Code, response.Message)
		}
		var current shared.PanelLifecycleSnapshot
		if err := json.Unmarshal(response.Data, &current); err != nil ||
			current.PanelInstanceID != st.PanelInstanceID || !panelRuntime.apply(current, false) {
			return fmt.Errorf("session ready returned invalid lifecycle")
		}
		latency.setEnabled(current.State == shared.PanelStateActive)
		if err := state.SaveWith(statePath, st, func(s *state.State) {
			s.PanelObservation = &current
		}); err != nil {
			log.Printf("save panel lifecycle: %v", err)
		}
	}
	return fmt.Errorf("session ready lifecycle changed repeatedly")
}

func readExpectedResponse(conn *websocket.Conn, typ, requestID string) (shared.Envelope, error) {
	return readExpectedResponseChunked(conn, nil, false, typ, requestID)
}

func readExpectedResponseChunked(conn *websocket.Conn, assembler *shared.ChunkAssembler, allowChunk bool, typ, requestID string) (shared.Envelope, error) {
	var response shared.Envelope
	if err := readChunkedEnvelope(conn, assembler, allowChunk, &response); err != nil {
		return response, err
	}
	if err := response.Validate(); err != nil {
		return response, err
	}
	if response.Kind != shared.KindResponse || response.Type != typ || response.RequestID != requestID {
		return response, fmt.Errorf("unexpected response: kind=%s type=%s request_id=%s",
			response.Kind, response.Type, response.RequestID)
	}
	return response, nil
}

func runLatencyProbes(done <-chan struct{}, conn *websocket.Conn, sc *safeConn,
	latency *latencyTracker, panelRuntime *panelStateTracker) {
	defer recoverGoroutine("latency probes")
	for {
		observed, changed := panelRuntime.snapshot()
		if observed.State != shared.PanelStateActive {
			select {
			case <-changed:
				continue
			case <-done:
				return
			}
		}

		resumeWindow := time.Duration(observed.LatencyResumeWindowMS) * time.Millisecond
		if resumeWindow < 5*time.Second {
			resumeWindow = 5 * time.Second
		}
		if resumeWindow > 5*time.Minute {
			resumeWindow = 5 * time.Minute
		}
		resume := time.NewTimer(time.Duration(rand.Int63n(int64(resumeWindow) + 1)))
		select {
		case <-resume.C:
		case <-changed:
			if !resume.Stop() {
				<-resume.C
			}
			continue
		case <-done:
			if !resume.Stop() {
				<-resume.C
			}
			return
		}
		if err := latency.sendProbe(sc); err != nil {
			log.Printf("latency probe: %v", err)
			_ = conn.Close()
			return
		}

		ticker := time.NewTicker(heartbeatInterval)
		selectLoop := true
		for selectLoop {
			select {
			case <-ticker.C:
				if err := latency.sendProbe(sc); err != nil {
					log.Printf("latency probe: %v", err)
					_ = conn.Close()
					ticker.Stop()
					return
				}
			case <-changed:
				ticker.Stop()
				selectLoop = false
			case <-done:
				ticker.Stop()
				return
			}
		}
	}
}

// handle 按消息类型分发：命令响应沿用请求的 type/request_id/trace_id。
// 任何命令处理路径的 panic 都被隔离并回执内部错误，绝不让单条异常命令击穿 Agent。
func handle(sc *safeConn, env shared.Envelope, latency *latencyTracker, ctx *agentContext) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic recovered handling %s request_id=%s: %v\n%s",
				env.Type, env.RequestID, r, debug.Stack())
			if env.Kind == shared.KindRequest {
				replyCode(sc, env, shared.CodeInternalError, "internal error", nil)
			}
		}
	}()
	if env.Kind == shared.KindRequest && env.Type == shared.TypeLifecycleChanged {
		var payload shared.LifecycleChangedPayload
		if err := json.Unmarshal(env.Data, &payload); err != nil ||
			payload.PanelState.PanelInstanceID != ctx.st.PanelInstanceID ||
			!ctx.panel.apply(payload.PanelState, false) {
			replyCode(sc, env, shared.CodeInvalidArgument, "invalid lifecycle snapshot", nil)
			return
		}
		latency.setEnabled(payload.PanelState.State == shared.PanelStateActive)
		if ctx.observations != nil {
			// 异步合并落盘，读循环只做内存快照更新与回执（RC6）。
			ctx.observations.Schedule(payload.PanelState)
		} else if err := state.SaveWith(ctx.statePath, ctx.st, func(s *state.State) {
			s.PanelObservation = &payload.PanelState
		}); err != nil {
			log.Printf("save panel lifecycle: %v", err)
		}
		replyCode(sc, env, shared.CodeOK, "", struct{}{})
		return
	}
	if env.Kind == shared.KindResponse && env.Type == shared.TypeSettingsSync {
		ctx.agentSettingsSync().handleResponse(sc, env)
		return
	}
	if env.Kind == shared.KindResponse && env.Type == shared.TypeServerSettingsSync {
		ctx.serverSettingsSync().handleResponse(sc, env)
		return
	}
	if env.Kind == shared.KindResponse && ctx.tests.HandleResponse(env) {
		return
	}
	if env.Kind == shared.KindEvent && env.Type == shared.TypeSettingsChanged {
		if err := ctx.agentSettingsSync().send(sc); err != nil {
			log.Printf("settings changed pull: %v", err)
		}
		return
	}
	if env.Kind == shared.KindEvent && env.Type == shared.TypeServerSettingsChanged {
		if err := ctx.serverSettingsSync().send(sc); err != nil {
			log.Printf("server settings changed pull: %v", err)
		}
		return
	}
	if env.Kind == shared.KindRequest && ctx.queue != nil {
		if err := ctx.queue.Submit(env); err != nil {
			replyCode(sc, env, shared.CodeInternalError, err.Error(), struct{}{})
		}
		return
	}
	if env.Kind != shared.KindRequest {
		log.Printf("ignore non-request message kind=%s type=%s request_id=%s", env.Kind, env.Type, env.RequestID)
		return
	}
	switch env.Type {
	case shared.TypeLatencyProbe:
		var p shared.LatencyProbePayload
		if !parseData(sc, env, &p) {
			return
		}
		if len(p.Targets) == 0 {
			replyCode(sc, env, shared.CodeInvalidArgument, "empty probe targets", struct{}{})
			return
		}
		// 单飞：同一时刻仅一轮（§链路统计）。忙时回 Conflict，panel 下一轮重发。
		if !ctx.probes.tryStart(p.RoundID) {
			replyCode(sc, env, shared.CodeConflict, "latency probe round already running", struct{}{})
			return
		}
		log.Printf("latency.probe request_id=%s round=%s targets=%d", env.RequestID, p.RoundID, len(p.Targets))
		replyCode(sc, env, shared.CodeAccepted, "", struct{}{})
		timeout := time.Duration(p.TimeoutMS) * time.Millisecond
		if timeout <= 0 || timeout > 2*time.Minute {
			timeout = time.Minute
		}
		// 异步执行（Accepted 已应答）：并行测 m 个目标，整轮截止后经 latency.report
		// 事件回报，不阻塞命令队列中的其余命令。
		go func() {
			defer ctx.probes.done()
			defer recoverGoroutine("latency probe round")
			results := runLatencyProbeRound(p.Targets, timeout)
			messageID := shared.NewMessageID()
			if err := sc.writeJSON(shared.Envelope{
				Kind:      shared.KindEvent,
				Type:      shared.TypeLatencyReport,
				RequestID: messageID,
				TraceID:   messageID,
				Data: mustJSON(shared.LatencyProbeReportPayload{
					RoundID: p.RoundID, Results: results,
				}),
			}); err != nil {
				log.Printf("latency.report round=%s: %v", p.RoundID, err)
			}
		}()

	case shared.TypeServerTestRun:
		var p shared.ServerTestRunPayload
		if !parseData(sc, env, &p) {
			return
		}
		if err := p.Validate(); err != nil {
			replyCode(sc, env, shared.CodeInvalidArgument, err.Error(), struct{}{})
			return
		}
		if err := ctx.tests.Accept(p); err != nil {
			replyCode(sc, env, shared.CodeConflict, err.Error(), struct{}{})
			return
		}
		log.Printf("server-test.run request_id=%s task=%s generation=%d categories=%d", env.RequestID, p.TaskID, p.Generation, len(p.Categories))
		replyCode(sc, env, shared.CodeAccepted, "", struct{}{})

	case shared.TypeSyncChunk:
		handleSyncChunk(sc, env, latency, ctx)

	case shared.TypeApplyNode:
		var p shared.ApplyNodePayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("node.apply request_id=%s node=%d users=%d clients=%d", env.RequestID, p.NodeID, len(p.UserUUIDs), len(p.Clients))
		realized, err := ctx.mgr.ApplyNodeWithClients(p.NodeID, p.Config, p.UserUUIDs, p.Clients, p.DestCandidates, p.PortCandidates)
		if err != nil {
			log.Printf("node.apply failed request_id=%s node=%d: %v", env.RequestID, p.NodeID, err)
		}
		replyResult(sc, env, resultOf(p.NodeID, realized), err)

	case shared.TypeApplyChainHop:
		var p shared.ApplyChainHopPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("chain-hop.apply request_id=%s chain=%d hop=%d kind=%s", env.RequestID, p.ChainID, p.HopID, p.Kind)
		realized, err := ctx.mgr.ApplyChainHop(p)
		if err != nil {
			log.Printf("chain-hop.apply failed request_id=%s chain=%d hop=%d kind=%s: %v",
				env.RequestID, p.ChainID, p.HopID, p.Kind, err)
		}
		if err == nil {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
		}
		replyResult(sc, env, resultOfHop(p.HopID, p.Kind, realized), err)

	case shared.TypeApplySharedEndpoint:
		var p shared.ApplySharedEndpointPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("shared-endpoint.apply request_id=%s endpoint=%d clients=%d routes=%d",
			env.RequestID, p.EndpointID, len(p.Clients), len(p.Routes))
		target := shared.ExtractSyncTarget(shared.TypeApplySharedEndpoint, env.Data)
		digest := shared.DigestPayload(env.Data)
		if !guardSyncTarget(sc, env, ctx, target, digest) {
			return
		}
		realized, err := ctx.mgr.ApplySharedEndpoint(p)
		if err != nil {
			log.Printf("shared-endpoint.apply failed request_id=%s endpoint=%d clients=%d routes=%d: %v",
				env.RequestID, p.EndpointID, len(p.Clients), len(p.Routes), err)
		}
		if err == nil {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
			ctx.syncState().RecordTargetSuccess(target, digest, syncCachedResponse{
				Code: shared.CodeOK, Data: mustJSON(resultOfEndpoint(p.EndpointID, realized)),
			})
		}
		replyResult(sc, env, resultOfEndpoint(p.EndpointID, realized), err)

	case shared.TypeRemoveSharedEndpoint:
		var p shared.RemoveSharedEndpointPayload
		if !parseData(sc, env, &p) {
			return
		}
		err := ctx.mgr.RemoveSharedEndpoint(p.EndpointID)
		if err != nil {
			log.Printf("shared-endpoint.remove failed request_id=%s endpoint=%d: %v", env.RequestID, p.EndpointID, err)
		}
		if err == nil {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
		}
		replyResult(sc, env, resultOfEndpoint(p.EndpointID, nil), err)

	case shared.TypeCleanupXray:
		var p shared.CleanupXrayPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("xray.cleanup request_id=%s dry_run=%v expected_inbounds=%d expected_pieces=%d",
			env.RequestID, p.DryRun, len(p.ExpectedInboundTags), len(p.ExpectedPieces))
		result, err := ctx.mgr.CleanupXray(p)
		if err == nil {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
		}
		replyResult(sc, env, shared.ApplyResultPayload{Cleanup: result}, err)

	case shared.TypeRebuildXray:
		var p shared.RebuildXrayPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("xray.rebuild request_id=%s nodes=%d expected_inbounds=%d expected_pieces=%d",
			env.RequestID, len(p.Nodes), len(p.ExpectedInboundTags), len(p.ExpectedPieces))
		result, err := ctx.mgr.RebuildXray(p)
		if err != nil {
			log.Printf("xray.rebuild failed request_id=%s: %v", env.RequestID, err)
		} else {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
		}
		replyResult(sc, env, shared.ApplyResultPayload{Rebuild: result}, err)

	case shared.TypeRemoveChainHop:
		var p shared.RemoveChainHopPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("chain-hop.remove request_id=%s hop=%d kind=%s", env.RequestID, p.HopID, p.Kind)
		err := ctx.mgr.RemoveChainHop(p.HopID, p.Kind)
		if err != nil {
			log.Printf("chain-hop.remove failed request_id=%s hop=%d kind=%s: %v", env.RequestID, p.HopID, p.Kind, err)
		}
		if err == nil {
			persistChainPieces(ctx.statePath, ctx.st, ctx.mgr)
		}
		replyResult(sc, env, resultOfHop(p.HopID, p.Kind, nil), err)

	case shared.TypeRemoveNode:
		var p shared.RemoveNodePayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("node.remove request_id=%s node=%d", env.RequestID, p.NodeID)
		err := ctx.mgr.RemoveNode(p.NodeID)
		replyResult(sc, env, resultOf(p.NodeID, nil), err)

	case shared.TypeAddUser:
		var p shared.AddUserPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("user.add request_id=%s uuid_present=%t clients=%d sync_clients=%t", env.RequestID, p.UUID != "", credentialCount(p.Clients), p.SyncClients)
		if len(p.Nodes) == 0 || (p.UUID == "" && credentialCount(p.Clients) == 0 && !p.SyncClients) {
			replyCode(sc, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
			return
		}
		target := shared.SyncTarget{}
		digest := ""
		guarded := p.SyncClients || p.SyncGeneration > 0
		if guarded {
			target = shared.ExtractSyncTarget(shared.TypeAddUser, env.Data)
			digest = shared.DigestPayload(env.Data)
			if !guardSyncTarget(sc, env, ctx, target, digest) {
				return
			}
		} else if nodesHaveAppliedSync(ctx, p.Nodes) {
			// 权威快照已生效后，拒绝旧式无代际增量 add/remove（其重试可能在
			// 新快照之后重新加回已撤销/停用/解除分配的设备或用户）。
			replyCode(sc, env, shared.CodeConflict, "stale non-authoritative client mutation ignored", resultOf(0, nil))
			return
		}
		err := ctx.mgr.ApplyUserMutations([]xray.UserMutation{{UUID: p.UUID, Clients: p.Clients, Users: p.Users, SyncClients: p.SyncClients, Add: true, Params: p.Nodes}})[0]
		if err == nil && guarded {
			ctx.syncState().RecordTargetSuccess(target, digest, syncCachedResponse{
				Code: shared.CodeOK, Data: mustJSON(resultOf(0, nil)),
			})
		}
		replyResult(sc, env, resultOf(0, nil), err) // NodeID 0 = 非节点命令

	case shared.TypeRemoveUser:
		var p shared.RemoveUserPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("user.remove request_id=%s uuid_present=%t clients=%d", env.RequestID, p.UUID != "", credentialCount(p.Clients))
		if len(p.Nodes) == 0 || (p.UUID == "" && credentialCount(p.Clients) == 0) {
			replyCode(sc, env, shared.CodeInvalidArgument, "nodes field required", resultOf(0, nil))
			return
		}
		if nodesHaveAppliedSync(ctx, p.Nodes) {
			replyCode(sc, env, shared.CodeConflict, "stale non-authoritative client mutation ignored", resultOf(0, nil))
			return
		}
		err := ctx.mgr.ApplyUserMutations([]xray.UserMutation{{UUID: p.UUID, Clients: p.Clients, Add: false, Params: p.Nodes}})[0]
		replyResult(sc, env, resultOf(0, nil), err)

	case shared.TypeUpgradeXray:
		var p shared.UpgradeXrayPayload
		if !parseData(sc, env, &p) {
			return
		}
		if replayStoredLongCommandResult(sc, ctx.results, env) {
			log.Printf("xray.upgrade request_id=%s version=%s replayed from persisted result", env.RequestID, p.Version)
			return
		}
		log.Printf("xray.upgrade request_id=%s version=%s", env.RequestID, p.Version)
		err := ctx.mgr.UpgradeXray(p.Version)
		code, message := shared.CodeOK, ""
		if err != nil {
			code, message = shared.CodeInternalError, err.Error()
		}
		if werr := writeLongCommandResult(sc, ctx.results, env, code, message, resultOf(0, nil)); werr != nil {
			log.Printf("reply %s: %v", env.Type, werr)
		}

	case shared.TypeUpgradeAgent:
		// 自升级（§18）：先完成下载校验与原子替换，回执后退出，由 systemd 拉起新二进制。
		var p shared.UpgradeAgentPayload
		if !parseData(sc, env, &p) {
			return
		}
		if replayStoredLongCommandResult(sc, ctx.results, env) {
			log.Printf("agent.upgrade request_id=%s version=%s force=%v replayed from persisted result", env.RequestID, p.Version, p.Force)
			return
		}
		log.Printf("agent.upgrade request_id=%s version=%s force=%v", env.RequestID, p.Version, p.Force)
		performAgentUpgrade(ctx.upgrades, env, func() (bool, error) {
			return selfupdate.Apply(p.Version, p.ReleaseBase, version, githubRepo, p.Force)
		}, func() { go exitAfter(wsUpgradeExitDelay) })

	case shared.TypeUninstall:
		// 先回执再自毁：panel 删除服务器时下发（§10）。
		var p shared.UninstallPayload
		if !parseData(sc, env, &p) {
			return
		}
		log.Printf("agent.uninstall request_id=%s purge_xray=%v", env.RequestID, p.PurgeXray)
		replyResult(sc, env, resultOf(0, nil), nil)
		_ = sc.writeClose(websocket.CloseGoingAway, "agent uninstall")
		scheduleUninstall(p.PurgeXray, ctx.mgr)

	default:
		log.Printf("recv unknown type=%s request_id=%s", env.Type, env.RequestID)
		replyCode(sc, env, shared.CodeUnsupportedAction, "unsupported action", nil)
	}
}

// periodicSettingsPull 周期 pull 设置同步：changed 事件丢失时的恢复路径
// （48–72s 随机抖动，避免多 agent 同步打面板）。
func periodicSettingsPull(done <-chan struct{}, pull func() error) {
	defer recoverGoroutine("settings pull")
	for {
		// Periodic pull is the recovery path for a lost changed hint.
		timer := time.NewTimer(time.Duration(48+rand.Intn(25)) * time.Second)
		select {
		case <-timer.C:
		case <-done:
			if !timer.Stop() {
				<-timer.C
			}
			return
		}
		if err := pull(); err != nil {
			return
		}
	}
}

// settingsSync 描述一类面板设置同步（agent settings / server settings）的协议差异：
// 消息类型、日志名、运行时状态与文档应用回调。send/handleResponse 主流程两类共用；
// name/docName 区分两类日志文案（保持不变）。
type settingsSync struct {
	name     string // 短名：settings | server settings
	docName  string // 文档名：agent settings | server settings
	syncType string // WS 请求类型
	fail     func(message string)
	snapshot func() (panelID string, revision int64, applyError string)
	// apply 解析、校验、落盘并应用 changed 文档，返回应用的 revision；
	// 失败时已调用 fail 并记录日志，ok=false。
	apply func(raw json.RawMessage) (revision int64, ok bool)
	after func() // 可空：server settings 每次响应后尝试 xray 版本对齐
}

func (s settingsSync) send(sc *safeConn) error {
	panelID, revision, applyError := s.snapshot()
	id := shared.NewMessageID()
	return sc.writeJSON(shared.Envelope{
		Kind: shared.KindRequest, Type: s.syncType,
		RequestID: id, TraceID: id,
		Data: mustJSON(shared.SettingsSyncPayload{
			PanelInstanceID: panelID,
			AppliedRevision: revision,
			LastApplyError:  applyError,
		}),
	})
}

func (s settingsSync) handleResponse(sc *safeConn, env shared.Envelope) {
	if env.Code != shared.CodeOK {
		s.fail(env.Message)
		log.Printf("%s sync failed: %s: %s", s.name, env.Code, env.Message)
		return
	}
	var result struct {
		Changed  bool             `json:"changed"`
		Settings *json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(env.Data, &result); err != nil {
		s.fail("invalid " + s.name + " sync response")
		return
	}
	if !result.Changed {
		if s.after != nil {
			s.after()
		}
		return
	}
	if result.Settings == nil {
		s.fail(s.name + " sync response omitted settings")
		return
	}
	revision, ok := s.apply(*result.Settings)
	if !ok {
		return
	}
	log.Printf("applied %s revision=%d", s.docName, revision)
	if err := s.send(sc); err != nil {
		log.Printf("confirm %s revision: %v", s.docName, err)
	}
	if s.after != nil {
		s.after()
	}
}

// agentSettingsSync 返回 agent settings 同步描述（文档为 AgentSettingsDocument）。
func (c *agentContext) agentSettingsSync() settingsSync {
	return settingsSync{
		name: "settings", docName: "agent settings",
		syncType: shared.TypeSettingsSync,
		fail:     c.settings.fail,
		snapshot: func() (string, int64, string) {
			_, panelID, revision, applyError := c.settings.snapshot()
			return panelID, revision, applyError
		},
		apply: func(raw json.RawMessage) (int64, bool) {
			var document shared.AgentSettingsDocument
			if err := json.Unmarshal(raw, &document); err != nil {
				c.settings.fail("invalid settings sync response")
				return 0, false
			}
			if err := document.Validate(); err != nil {
				c.settings.fail(err.Error())
				log.Printf("reject panel settings: %v", err)
				return 0, false
			}
			if err := state.SaveSettings(c.settingsPath, document); err != nil {
				c.settings.fail(err.Error())
				log.Printf("save panel settings: %v", err)
				return 0, false
			}
			c.settings.apply(document)
			return document.Agent.Revision, true
		},
	}
}

// serverSettingsSync 返回 server settings 同步描述；after 钩子在每次响应后
// 尝试 xray 版本对齐（含未变更的响应，与原实现一致）。
func (c *agentContext) serverSettingsSync() settingsSync {
	return settingsSync{
		name: "server settings", docName: "server settings",
		syncType: shared.TypeServerSettingsSync,
		fail:     c.serverSettings.fail,
		snapshot: func() (string, int64, string) {
			_, panelID, revision, applyError := c.serverSettings.snapshot()
			return panelID, revision, applyError
		},
		apply: func(raw json.RawMessage) (int64, bool) {
			var document shared.ServerSettingsDocument
			if err := json.Unmarshal(raw, &document); err != nil {
				c.serverSettings.fail("invalid server settings sync response")
				return 0, false
			}
			if err := document.Validate(); err != nil {
				c.serverSettings.fail(err.Error())
				log.Printf("reject panel server settings: %v", err)
				return 0, false
			}
			if err := state.SaveServerSettings(c.serverSettingsPath, document); err != nil {
				c.serverSettings.fail(err.Error())
				log.Printf("save panel server settings: %v", err)
				return 0, false
			}
			c.serverSettings.apply(document)
			return document.Revision, true
		},
		after: func() { maybeReconcileXray(c.mgr, c.serverSettings) },
	}
}

type xrayReconcileManager interface {
	Version() (string, bool)
	UpgradeXray(string) error
}

// maybeReconcileXray 自动对齐 xray 版本：完全异步执行，不从 WS 读循环同步
// fork 子进程；期望固定版本且与二进制版本不一致时升级，latest/未设置永不自动升级。
func maybeReconcileXray(mgr *xray.Manager, runtime *serverRuntimeSettings) {
	maybeReconcileXrayWith(mgr, runtime)
}

func maybeReconcileXrayWith(mgr xrayReconcileManager, runtime *serverRuntimeSettings) {
	if mgr == nil || runtime == nil {
		return
	}
	go reconcileXrayVersion(mgr, runtime)
}

// reconcileXrayVersion 区分「进程短暂未运行」与「版本不匹配」：
// 版本比较始终使用二进制版本（缓存）；进程未运行时若二进制版本未知则跳过，
// 不再把空版本当成不匹配而触发无意义的升级重启。
func reconcileXrayVersion(mgr xrayReconcileManager, runtime *serverRuntimeSettings) {
	defer recoverGoroutine("xray version reconcile")
	ver, running := mgr.Version()
	if ver == "" {
		if !running {
			log.Printf("server settings: xray 进程暂未运行且二进制版本未知，跳过自动对齐")
		}
		return
	}
	desired, ok := runtime.shouldReconcile(ver)
	if !ok || !runtime.beginReconcile() {
		return
	}
	defer runtime.endReconcile()
	if !running {
		log.Printf("server settings: xray 进程暂未运行（二进制版本 %s），按版本不匹配对齐到 %s", ver, desired)
	}
	log.Printf("server settings: 对齐 xray 版本 %s（当前 %s）", desired, ver)
	if err := mgr.UpgradeXray(desired); err != nil {
		runtime.markAttempt(desired, err)
		log.Printf("server settings: xray 对齐失败: %v", err)
		return
	}
	runtime.markAttempt(desired, nil)
}

func parseData(sc *safeConn, env shared.Envelope, v any) bool {
	// 宽容解码：忽略未知字段，保证 Panel 先升级新增可选字段时旧 Agent 不断连。
	// 保持原有空数据/非法 JSON 的拒绝语义（json.Decoder 对空输入同样报错）。
	if err := json.Unmarshal(env.Data, v); err != nil {
		log.Printf("bad %s data: %v", env.Type, err)
		replyCode(sc, env, shared.CodeInvalidArgument, "invalid message data", nil)
		return false
	}
	return true
}

func resultOf(nodeID int64, realized *shared.RealizedConfig) shared.ApplyResultPayload {
	return shared.ApplyResultPayload{NodeID: nodeID, RealizedConfig: realized}
}

func resultOfEndpoint(endpointID int64, realized *shared.RealizedConfig) shared.ApplyResultPayload {
	return shared.ApplyResultPayload{EndpointID: endpointID, RealizedConfig: realized}
}

// resultOfHop 构造链跳配置件回执（§21.1）：hop_id/kind 定位 piece，NodeID 恒 0。
func resultOfHop(hopID int64, kind string, realized *shared.RealizedConfig) shared.ApplyResultPayload {
	return shared.ApplyResultPayload{HopID: hopID, Kind: kind, RealizedConfig: realized}
}

// persistChainPieces 把链 piece 记录随 state 落盘（重启重建 config.json 的依据，§21.1）。
func persistChainPieces(statePath string, st *state.State, mgr *xray.Manager) {
	if err := state.SaveWith(statePath, st, func(s *state.State) {
		s.ChainPieces = mgr.ChainPieces()
	}); err != nil {
		log.Printf("save state (chain pieces): %v", err)
	}
}

func replyResult(sc *safeConn, request shared.Envelope, data any, err error) {
	if err != nil {
		replyCode(sc, request, shared.CodeInternalError, err.Error(), data)
		return
	}
	replyCode(sc, request, shared.CodeOK, "", data)
}

func replyCode(sc *safeConn, request shared.Envelope, code, message string, data any) {
	env := shared.Envelope{
		Kind:      shared.KindResponse,
		Type:      request.Type,
		RequestID: request.RequestID,
		TraceID:   request.TraceID,
		Code:      code,
		Message:   message,
		Data:      mustJSON(data),
	}
	if err := sc.writeJSON(env); err != nil {
		log.Printf("reply %s: %v", request.Type, err)
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// nonLoopbackAddrs 枚举本机网卡的非回环 IP（v4/v6，跳过 down 的接口），
// 随 session.open 上报作为面板公网地址候选（§9）。采集失败返回 nil，不阻断连接。
func nonLoopbackAddrs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			out = append(out, ip.String())
		}
	}
	return out
}
