// Package xray 实现 agent 侧 xray 管理（设计文档 §6）：
// 模板填充 → xray run -test 校验 → 原子落盘（agent 独占管理 config.json）→
// gRPC 热操作（主路径）→ systemctl/子进程重启（兜底）→ 回滚（重启再失败）。
package xray

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lattix/agent/internal/fileutil"
	"lattix/agent/internal/state"
	"lattix/shared"
)

// Manager 管理一台服务器上的 xray：配置文件、热操作、服务重启。
type Manager struct {
	bin         string // xray 二进制路径
	configPath  string // config.json 路径（agent 独占管理，§6）
	apiAddr     string // gRPC API 地址（同时决定骨架配置中 api inbound 的端口）
	hot         *HotClient
	runner      Runner
	releaseBase string // xray release 下载基址（§18，可指向镜像）
	mirrorBase  bool   // releaseBase 为显式设置的镜像：latest 不经 GitHub API 解析（§18）

	lastHash string // 最后一次由本 agent 落盘的配置哈希（§17 漂移检测基线）
	drifted  bool   // 已检出外部漂移：下一次 loadConfig 以净化配置为基（§17）

	chainPieces []state.ChainPiece // 链跳配置件落盘记录（§21.1，重启重建与重发幂等）

	mu sync.Mutex // 串行化一切配置变更，避免并发写坏 config.json

	// 内存配置模型：缓存最近解析的 config.json + 磁盘 mtime/size/hash 校验，
	// 避免每次 ApplyNode/mutateUser/RemoveNode 都重读并整份 Unmarshal。
	configMu    sync.Mutex
	configCache configCacheState

	// xray run -test 校验结果缓存（按配置内容 hash，LRU/FIFO 上限 128）。
	validationMu    sync.Mutex
	validationCache map[string]struct{}
	validationOrder []string

	// xray 运行态崩溃自愈守护状态（guardian.go）。
	guardianMu            sync.Mutex
	guardianDesired       bool
	guardianDisabled      bool
	guardianSuspended     int
	guardianStarted       bool
	guardianDown          bool
	guardianFailures      int
	guardianNextAttempt   time.Time
	guardianRunningSince  time.Time
	guardianSkipLogged    bool
	guardianCheckInterval time.Duration
	guardianBackoff       []time.Duration
	guardianStableAfter   time.Duration
	guardianProbeTimeout  time.Duration

	// 状态缓存（RC3）：Version/StatsInstanceID 只读缓存，绝不直接 fork；由
	// RefreshStatus（初始、升级/重启后、main 周期刷新、过期时后台刷新）更新。
	statusMu          sync.RWMutex
	status            statusSnapshot
	refreshMu         sync.Mutex
	refreshRunning    atomic.Bool
	upgradeMu         sync.Mutex // 串行化升级流程（下载/校验在 m.mu 之外）
	telemetryEnsure   atomic.Bool
	statusExecTimeout time.Duration
}

type statusSnapshot struct {
	version     string
	running     bool
	instanceID  string
	refreshedAt time.Time
	initialized bool
}

// 状态刷新相关超时/周期。var 便于测试压缩。
var (
	statusRefreshInterval = 30 * time.Second
	statusRefreshTTL      = 2 * statusRefreshInterval
	xrayStatusExecTimeout = 5 * time.Second
	xrayConfigTestTimeout = 15 * time.Second
	runnerRestartTimeout  = 15 * time.Second
	runnerShortTimeout    = 5 * time.Second
)

// defaultReleaseBase 是 xray 官方 release 下载基址。
const defaultReleaseBase = "https://github.com/XTLS/Xray-core/releases/download"

// NewManager 创建 xray 管理器。
func NewManager(bin, configPath, apiAddr string, runner Runner) *Manager {
	m := &Manager{
		bin:                   bin,
		configPath:            configPath,
		apiAddr:               apiAddr,
		hot:                   NewHotClient(apiAddr),
		runner:                runner,
		releaseBase:           defaultReleaseBase,
		statusExecTimeout:     xrayStatusExecTimeout,
		validationCache:       make(map[string]struct{}),
		guardianCheckInterval: defaultGuardianCheckInterval,
		guardianBackoff:       append([]time.Duration(nil), defaultGuardianBackoff...),
		guardianStableAfter:   defaultGuardianStableAfter,
	}
	if hookable, ok := runner.(interface{ setRestartHook(func()) }); ok && hookable != nil {
		hookable.setRestartHook(func() { m.hot.Reset() })
	}
	return m
}

// SetReleaseBase 覆盖 xray release 下载基址（§18 镜像/代理场景）。
func (m *Manager) SetReleaseBase(base string) {
	m.releaseBase = strings.TrimSuffix(base, "/")
	m.mirrorBase = true
}

// ResetForPanelRebind removes configuration owned by the previous panel only
// after the new panel has authenticated successfully. A best-effort backup is
// retained beside the old file for manual recovery.
func (m *Manager) ResetForPanelRebind() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := os.Stat(m.configPath); err == nil {
		backup := m.configPath + ".rebind-backup"
		if err := os.Rename(m.configPath, backup); err != nil {
			return fmt.Errorf("backup old xray config: %w", err)
		}
		if err := os.Chmod(backup, 0o600); err != nil {
			return fmt.Errorf("secure old xray config backup: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.chainPieces = nil
	m.lastHash = ""
	m.drifted = false
	m.invalidateConfigCache()
	m.clearGuardianDesired()
	if m.hot != nil {
		m.hot.Reset()
	}
	return nil
}

// Version 返回 xray 版本与运行状态（session.open/遥测，§13）：读取内存缓存，
// 缓存未初始化时才做一次有界同步刷新；过期则触发后台刷新并返回当前缓存值（RC3）。
func (m *Manager) Version() (string, bool) {
	status := m.cachedStatus()
	if !status.initialized {
		_ = m.RefreshStatus(context.Background())
		status = m.cachedStatus()
		return status.version, status.running
	}
	if time.Since(status.refreshedAt) >= statusRefreshTTL {
		m.triggerAsyncStatusRefresh()
	}
	return status.version, status.running
}

func (m *Manager) cachedStatus() statusSnapshot {
	m.statusMu.RLock()
	defer m.statusMu.RUnlock()
	return m.status
}

// RefreshStatus 执行一次带显式超时的状态刷新（版本、运行状态、实例 ID）。
func (m *Manager) RefreshStatus(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	previous := m.cachedStatus()
	timeout := m.statusExecTimeout
	if timeout <= 0 {
		timeout = xrayStatusExecTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	version, verErr := m.readVersion(ctx)
	if verErr != nil && previous.initialized {
		version = previous.version
	}
	running := false
	if m.runner != nil {
		running = m.runner.IsRunning(ctx)
	}
	if ctx.Err() != nil && previous.initialized {
		running = previous.running
	}
	instanceID := ""
	if provider, ok := m.runner.(interface{ InstanceID(context.Context) string }); ok && provider != nil {
		instanceID = provider.InstanceID(ctx)
	}
	if ctx.Err() != nil && previous.initialized && instanceID == "" {
		instanceID = previous.instanceID
	}
	m.statusMu.Lock()
	m.status = statusSnapshot{
		version: version, running: running, instanceID: instanceID,
		refreshedAt: time.Now(), initialized: true,
	}
	m.statusMu.Unlock()
	return nil
}

func (m *Manager) readVersion(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, m.bin, "version").Output()
	if err != nil {
		return "", err
	}
	if fields := strings.Fields(string(out)); len(fields) >= 2 {
		return fields[1], nil // "Xray 25.8.3 ..."
	}
	return "", nil
}

// triggerAsyncStatusRefresh 在缓存过期时后台刷新一次（并发去重），不阻塞调用方。
func (m *Manager) triggerAsyncStatusRefresh() {
	if !m.refreshRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer m.refreshRunning.Store(false)
		defer xrayRecoverPanic("xray status refresh")
		_ = m.RefreshStatus(context.Background())
	}()
}

// RunStatusRefresh 周期刷新 xray 状态缓存，直到 ctx 取消。
func (m *Manager) RunStatusRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = statusRefreshInterval
	}
	func() {
		defer xrayRecoverPanic("xray status refresh initial")
		_ = m.RefreshStatus(ctx)
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			func() {
				defer xrayRecoverPanic("xray status refresh loop")
				_ = m.RefreshStatus(ctx)
			}()
		}
	}
}

// Close 释放 HotClient 持有的持久化 gRPC 连接。
func (m *Manager) Close() error {
	m.DisableGuardian()
	if m.hot != nil {
		return m.hot.Close()
	}
	return nil
}

// xrayVersionAtLeast 三段数字版本比较（"26.3.27" ≥ min）；解析失败返回 false（门控拒绝）。
func xrayVersionAtLeast(version, min string) bool {
	parse := func(s string) (int, int, int, bool) {
		var a, b, c int
		if n, err := fmt.Sscanf(s, "%d.%d.%d", &a, &b, &c); err != nil || n != 3 {
			return 0, 0, 0, false
		}
		return a, b, c, true
	}
	a1, b1, c1, ok1 := parse(version)
	a2, b2, c2, ok2 := parse(min)
	if !ok1 || !ok2 {
		return false
	}
	if a1 != a2 {
		return a1 > a2
	}
	if b1 != b2 {
		return b1 > b2
	}
	return c1 >= c2
}

// StatsInstanceID identifies the current Xray process for absolute traffic
// counters. It remains stable across Agent/Panel reconnects and changes after
// Xray restarts. Reads the status cache; stale cache triggers an async refresh.
func (m *Manager) StatsInstanceID() string {
	status := m.cachedStatus()
	if !status.initialized || time.Since(status.refreshedAt) >= statusRefreshTTL {
		m.triggerAsyncStatusRefresh()
	}
	return status.instanceID
}

// ApplyNode 落地一个节点（§6 流水线），成功返回实际生效值（§7）。
// portCandidates 为受限直连 NAT 机的段内候选（§21，模板端口为 0 时按序挑选）。
func (m *Manager) ApplyNode(nodeID int64, vc shared.VirtualConfig, userUUIDs, destCandidates []string, portCandidates []int) (*shared.RealizedConfig, error) {
	return m.ApplyNodeWithClients(nodeID, vc, userUUIDs, nil, destCandidates, portCandidates)
}

// ApplyNodeWithClients 同 ApplyNode，并安装设备专属凭据（ID 认证与 email 统计
// 身份分离；需 Agent 已声明 device_credentials_v1 能力，旧面板不传该字段）。
func (m *Manager) ApplyNodeWithClients(nodeID int64, vc shared.VirtualConfig, userUUIDs []string, clients []shared.ClientCredential, destCandidates []string, portCandidates []int) (*shared.RealizedConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// hy2 版本门控（spec §3.3/§5）：xray < 26.3.27 无 hy2 inbound，明确拒绝并指向升级链路。
	if vc.Protocol == shared.ProtocolHysteria2 {
		version, _ := m.Version()
		if !xrayVersionAtLeast(version, shared.XrayMinVersionHy2) {
			return nil, fmt.Errorf("节点 xray 版本过低（hysteria2 需要 xray ≥ %s，当前 %s），请先在节点页升级 xray",
				shared.XrayMinVersionHy2, version)
		}
	}

	tag := shared.NodeTag(nodeID)
	// 1. 填充模板占位符（§7）+ dest 预检（§6 步骤 2）
	port, err := m.pickPort(vc.Port, portCandidates, tag, shared.PortLayers(vc.Protocol))
	if err != nil {
		return nil, err
	}
	inbound, realized, err := m.fillTemplateWithClients(port, tag, vc, userUUIDs, clients, destCandidates, portCandidates)
	if err != nil {
		return nil, err
	}
	// 2-4. 组装候选配置 → 校验 → 落盘
	cur, err := m.loadConfig()
	if err != nil {
		return nil, err
	}
	cand := cur.upsertInbound(tag, inbound)
	if err := m.commitConfig(cand); err != nil {
		return nil, err
	}
	// 5. gRPC 热操作（幂等：先删后加）
	if _, err := m.withRestartFallback(func() error {
		return m.hot.ReplaceInbound(tag, inbound)
	}, "apply %s", "热操作", tag); err != nil {
		return nil, err
	}
	// hy2 端口跳跃 DNAT（spec §3.2）。不变式：客户端声明 udpHop ⟺ DNAT
	// 已就绪——建立失败整体报错，不上报 realized（realized.PortHop 会驱动订阅声明跳跃段）。
	// 无条件先按 tag 清陈旧规则（原地协议变更 hy2→其他 / 重发幂等），再按期望状态建立。
	if err := m.removeUdpHopDNAT(tag); err != nil {
		return nil, err
	}
	if vc.Protocol == shared.ProtocolHysteria2 {
		if err := m.ensureUdpHopDNAT(tag, vc.PortHop, realized.Port); err != nil {
			return nil, err
		}
	}
	return realized, nil
}

// RemoveNode 删除一个节点（幂等）。
func (m *Manager) RemoveNode(nodeID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	tag := shared.NodeTag(nodeID)
	cur, err := m.loadConfig()
	if err != nil {
		return err
	}
	cand, existed := cur.removeInbound(tag)
	if existed {
		if err := m.commitConfig(cand); err != nil {
			return err
		}
		if _, err := m.withRestartFallback(func() error {
			return m.hot.RemoveInbound(tag)
		}, "remove %s", "热删除", tag); err != nil {
			return err
		}
	}
	// hy2 端口跳跃 DNAT 清理（与 inbound 同生共死；幂等：无规则/未开跳跃 = no-op）。
	return m.removeUdpHopDNAT(tag)
}

// AddUser 向 params 列出的节点 inbound 热加入一个用户（§5、§8、§16）；
// params 按 tag 提供各协议条目构造参数（热操作不支持的协议自动回退重启）。
func (m *Manager) AddUser(uuid string, params map[string]shared.UserNodeParams) error {
	return m.mutateUser(uuid, true, params)
}

// RemoveUser 从 params 列出的节点 inbound 热移除一个用户（§5、§8、§16）。
func (m *Manager) RemoveUser(uuid string, params map[string]shared.UserNodeParams) error {
	return m.mutateUser(uuid, false, params)
}

// UserMutation describes one pure user add/remove change inside a coalesced batch.
// UUID 是旧版共用用户身份（ID=email）；Clients 是按 node tag 分组的设备专属凭据
// （ID 认证 + email 统计身份，两者可同时出现于同一载荷）。
type UserMutation struct {
	UUID        string
	Clients     map[string][]shared.ClientCredential
	Users       map[string][]string
	SyncClients bool
	Add         bool
	Params      map[string]shared.UserNodeParams
}

// ApplyUserMutations merges a batch of pure user add/remove changes into one
// in-memory config edit, one validation/atomic commit, and per-user hot RPCs
// reusing the shared HotClient long-lived connection. It returns one error per
// input mutation; a nil entry means the change is effective.
func (m *Manager) ApplyUserMutations(mutations []UserMutation) []error {
	errs := make([]error, len(mutations))
	if len(mutations) == 0 {
		return errs
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	cur, err := m.loadConfig()
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	type pendingClientOp struct {
		legacy bool
		add    bool
		uuid   string
		cred   shared.ClientCredential
	}
	type pendingHotOp struct {
		index  int
		tag    string
		params shared.UserNodeParams
		ops    []pendingClientOp
	}
	var pending []pendingHotOp
	for i, op := range mutations {
		if op.SyncClients {
			// 权威全量期望状态：只走 syncNodeClients 的真实差异计算，绝不再叠加
			// 增量 mutateClients/mutateCredentialClients（避免整批凭据被重复热加，
			// 或每条变化触发整表多次反序列化）。
			cand, delta, tags := cur.syncNodeClients(op.Params, op.Users, op.Clients)
			if len(tags) > 0 {
				cur = cand
				for _, tag := range tags {
					var ops []pendingClientOp
					for _, userUUID := range delta.RemoveUsers[tag] {
						ops = append(ops, pendingClientOp{legacy: true, add: false, uuid: userUUID})
					}
					for _, userUUID := range delta.AddUsers[tag] {
						ops = append(ops, pendingClientOp{legacy: true, add: true, uuid: userUUID})
					}
					for _, cred := range delta.Removals[tag] {
						ops = append(ops, pendingClientOp{add: false, cred: cred})
					}
					for _, cred := range delta.Additions[tag] {
						ops = append(ops, pendingClientOp{add: true, cred: cred})
					}
					if len(ops) == 0 {
						continue
					}
					pending = append(pending, pendingHotOp{
						index: i, tag: tag, params: op.Params[tag], ops: ops,
					})
				}
			}
			continue
		}
		if op.UUID != "" {
			cand, tags := cur.mutateClients(op.UUID, op.Add, op.Params)
			if len(tags) > 0 {
				cur = cand
				for _, tag := range tags {
					pending = append(pending, pendingHotOp{
						index: i, tag: tag, params: op.Params[tag],
						ops: []pendingClientOp{{legacy: true, add: op.Add, uuid: op.UUID}},
					})
				}
			}
		}
		if len(op.Clients) > 0 {
			cand, tags := cur.mutateCredentialClients(op.Add, op.Params, op.Clients)
			if len(tags) > 0 {
				cur = cand
				for _, tag := range tags {
					creds := op.Clients[tag]
					if len(creds) == 0 {
						continue
					}
					ops := make([]pendingClientOp, 0, len(creds))
					for _, cred := range creds {
						ops = append(ops, pendingClientOp{add: op.Add, cred: cred})
					}
					pending = append(pending, pendingHotOp{
						index: i, tag: tag, params: op.Params[tag], ops: ops,
					})
				}
			}
		}
	}
	if len(pending) == 0 {
		return errs
	}
	if err := m.commitConfig(cur); err != nil {
		for _, op := range pending {
			errs[op.index] = err
		}
		return errs
	}
	restarted := false
	for _, op := range pending {
		if restarted {
			break
		}
		opCopy := op
		hotOK, err := m.withRestartFallback(func() error {
			for _, clientOp := range opCopy.ops {
				if clientOp.legacy {
					if clientOp.add {
						if err := m.hot.AddUser(opCopy.tag, opCopy.params, clientOp.uuid); err != nil {
							return err
						}
					} else if err := m.hot.RemoveUser(opCopy.tag, opCopy.params, clientOp.uuid); err != nil {
						return err
					}
					continue
				}
				if clientOp.add {
					if err := m.hot.AddUserCredential(opCopy.tag, opCopy.params, clientOp.cred); err != nil {
						return err
					}
				} else if err := m.hot.RemoveUserCredential(opCopy.tag, opCopy.params, clientOp.cred); err != nil {
					return err
				}
			}
			return nil
		}, "%s user on %s", "热同步用户", opCopy.tag)
		if err != nil {
			// Restart fallback failed and rolled the config back to the
			// pre-batch snapshot: every changed mutation in this batch failed.
			for _, changed := range pending {
				if errs[changed.index] == nil {
					errs[changed.index] = err
				}
			}
			return errs
		}
		if !hotOK {
			// Restart loaded the full committed config for all users at once.
			restarted = true
			break
		}
	}
	return errs
}

func (m *Manager) mutateUser(uuid string, add bool, params map[string]shared.UserNodeParams) error {
	return m.ApplyUserMutations([]UserMutation{{UUID: uuid, Add: add, Params: params}})[0]
}

// PurgeXray 停止并移除 agent 管理的 xray（uninstall purge_xray=true，§5）：
// 停止运行中的 xray 后删除二进制（含升级备份 .bak）与 config.json。
func (m *Manager) PurgeXray() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disableGuardianLocked()
	m.invalidateConfigCache()
	m.clearValidationCache()
	if m.hot != nil {
		_ = m.hot.Close()
	}
	resume := m.suspendGuardian()
	defer resume()
	if m.runner != nil {
		if err := m.runner.Stop(context.Background()); err != nil {
			log.Printf("xray: purge stop: %v", err)
			return
		}
	}
	for _, p := range []string{m.bin, m.bin + ".bak", m.configPath} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("xray: purge remove %s: %v", p, err)
		}
	}
}

// withRestartFallback 执行一次热操作（§6 步骤 5）；失败时记日志（logFmt 为
// "xray: hot ... failed" 文案的中段）并重启兜底（§6 步骤 6），重启再失败则
// 恢复上一份可用配置并再次重启（§6 步骤 7），错误文案以 opDesc 开头。
// hotOK 为 false 表示已走重启兜底（mutateUser 借此跳过后续 tag 的热操作）。
func (m *Manager) withRestartFallback(hotOp func() error, logFmt, opDesc string, logArgs ...any) (hotOK bool, err error) {
	hotErr := hotOp()
	if hotErr == nil {
		return true, nil
	}
	log.Printf("xray: hot "+logFmt+" failed: %v (fallback to restart)", append(logArgs, hotErr)...)
	if rerr := m.restartRunnerAndRefresh(context.Background()); rerr != nil {
		m.restorePrev()
		_ = m.restartRunnerAndRefresh(context.Background())
		return false, fmt.Errorf("%s失败(%v)且重启失败(%v)，已回滚配置", opDesc, hotErr, rerr)
	}
	return false, nil
}

// commitConfig 落地候选配置：写临时文件 → xray run -test 校验（§6 步骤 3）→
// 备份当前配置 → 原子替换（§6 步骤 4）。
// 内存配置缓存与按内容 hash 的校验缓存用于消除批量操作中重复整份读取、
// 无变化重写与重复子进程校验；失败路径与原子落盘/回滚语义保持不变。
func (m *Manager) commitConfig(cand fullConfig) error {
	b, err := json.MarshalIndent(cand, "", "  ")
	if err != nil {
		return err
	}
	h := hashBytes(b)
	if !m.drifted && m.configFileMatchesHash(h) {
		// No-op write, but validation must still be proven for this content
		// hash (never trust an unvalidated external disk config).
		if !m.validationCached(h) {
			if err := m.validateConfigFile(m.configPath, h); err != nil {
				return err
			}
		}
		// Refresh .prev to the current disk snapshot before returning: a later
		// hot-RPC failure + restart failure must roll back to this snapshot,
		// not to an older pre-operational config.
		prev, prevErr := m.previousConfigBytes()
		if prevErr == nil {
			if err := m.writePrevBackup(prev); err != nil {
				return err
			}
			m.lastHash = h
			m.drifted = false
			m.noteDesiredRunning()
			return nil
		}
		if !errors.Is(prevErr, os.ErrNotExist) {
			return fmt.Errorf("snapshot previous xray config: %w", prevErr)
		}
		// The file disappeared between the hash check and snapshot; fall
		// through to the normal atomic write path.
	}
	dir := filepath.Dir(m.configPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}

	if !m.validationCached(h) {
		if err := m.validateConfigFile(tmpPath, h); err != nil {
			os.Remove(tmpPath)
			return err
		}
	}
	// 备份上一份可用配置（回滚用，§6 步骤 7）。
	prev, prevErr := m.previousConfigBytes()
	switch {
	case prevErr == nil:
		if err := m.writePrevBackup(prev); err != nil {
			os.Remove(tmpPath)
			return err
		}
	case errors.Is(prevErr, os.ErrNotExist):
		// No previous config exists; drop any stale .prev so rollback cannot
		// resurrect an unrelated older config.
		if err := os.Remove(m.configPath + ".prev"); err != nil && !errors.Is(err, os.ErrNotExist) {
			os.Remove(tmpPath)
			return err
		}
	default:
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot previous xray config: %w", prevErr)
	}
	if err := os.Rename(tmpPath, m.configPath); err != nil {
		return err
	}
	if err := os.Chmod(m.configPath, 0o600); err != nil {
		return err
	}
	m.lastHash = h    // §17 漂移检测基线
	m.drifted = false // 已按受管状态落盘，漂移视为修复
	m.storeConfigCache(cand.clone(), b, h)
	m.noteDesiredRunning()
	return nil
}

// validateConfigFile runs xray run -test with an explicit timeout and caches
// success by config content hash.
func (m *Manager) validateConfigFile(path, hash string) error {
	testCtx, cancelTest := context.WithTimeout(context.Background(), xrayConfigTestTimeout)
	out, err := exec.CommandContext(testCtx, m.bin, "run", "-test", "-config", path).CombinedOutput()
	cancelTest()
	if err != nil {
		return fmt.Errorf("xray 配置校验失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	m.rememberValidated(hash)
	return nil
}

func (m *Manager) writePrevBackup(prev []byte) error {
	return fileutil.WriteFileAtomic(m.configPath+".prev", prev, 0o600)
}

// ConfigDrift 检测配置文件是否被外部修改（§17 reconcile）：
// 与最后一次由本 agent 落盘的哈希比对；首次调用以当前文件为基线
// （agent 停机期间的外部改动无法区分，视为基线）；文件被删除视为漂移。
func (m *Manager) ConfigDrift() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	info, err := os.Stat(m.configPath)
	if errors.Is(err, os.ErrNotExist) {
		m.invalidateConfigCache()
		m.drifted = m.lastHash != "" // 文件被删除视为漂移
		return m.drifted, nil
	}
	if err != nil {
		return false, err
	}
	h, err := m.configHashForStat(info)
	if err != nil {
		return false, err
	}
	if m.lastHash == "" {
		m.lastHash = h
		return false, nil
	}
	m.drifted = h != m.lastHash
	return m.drifted, nil
}

// hashBytes 计算配置内容的漂移检测哈希（§17）。
func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// restorePrev 恢复上一份可用配置（§6 步骤 7）；同步漂移检测基线（§17），避免误报。
func (m *Manager) restorePrev() {
	if _, err := os.Stat(m.configPath + ".prev"); err == nil {
		if err := os.Rename(m.configPath+".prev", m.configPath); err != nil {
			log.Printf("xray: restore prev config: %v", err)
			return
		}
		if err := os.Chmod(m.configPath, 0o600); err != nil {
			log.Printf("xray: secure restored config: %v", err)
			return
		}
		if b, err := os.ReadFile(m.configPath); err == nil {
			h := hashBytes(b)
			m.lastHash = h
			var fc fullConfig
			if json.Unmarshal(b, &fc) == nil {
				m.storeConfigCache(fc, b, h)
			} else {
				m.invalidateConfigCache()
			}
		} else {
			m.invalidateConfigCache()
		}
	}
}

// loadConfig 读取 config.json；不存在或损坏时以骨架重建（agent 独占管理，§6）。
// 重建（缺失/损坏/漂移净化）均并入落盘的链 piece 记录（§21.1，与节点同等地位）。
// 常规路径命中内存配置缓存（mtime/size/hash 校验），外部文件变化时自动重载。
func (m *Manager) loadConfig() (fullConfig, error) {
	m.configMu.Lock()
	defer m.configMu.Unlock()

	info, err := os.Stat(m.configPath)
	if errors.Is(err, os.ErrNotExist) {
		m.configCache = configCacheState{}
		return m.mergePieces(m.skeleton()), nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(m.configPath, 0o600); err != nil {
			return nil, fmt.Errorf("secure xray config permissions: %w", err)
		}
		if refreshed, statErr := os.Stat(m.configPath); statErr == nil {
			info = refreshed
		}
	}
	if m.configCache.metadataMatches(info) {
		if m.drifted {
			return m.sanitizeDriftedConfig(m.configCache.parsed), nil
		}
		return m.configCache.parsed.clone(), nil
	}
	b, err := os.ReadFile(m.configPath)
	if errors.Is(err, os.ErrNotExist) {
		m.configCache = configCacheState{}
		return m.mergePieces(m.skeleton()), nil
	}
	if err != nil {
		return nil, err
	}
	h := hashBytes(b)
	if m.configCache.valid && m.configCache.hash == h {
		m.configCache.modTime = info.ModTime()
		m.configCache.size = info.Size()
		m.configCache.raw = b
		m.configCache.identity = fileIdentityFromInfo(info)
		if m.drifted {
			return m.sanitizeDriftedConfig(m.configCache.parsed), nil
		}
		return m.configCache.parsed.clone(), nil
	}
	var fc fullConfig
	if err := json.Unmarshal(b, &fc); err != nil {
		broken := m.configPath + ".broken"
		log.Printf("xray: config corrupted, backup to %s and rebuild skeleton", broken)
		if rerr := os.Rename(m.configPath, broken); rerr != nil {
			return nil, rerr
		}
		if rerr := os.Chmod(broken, 0o600); rerr != nil {
			return nil, rerr
		}
		m.configCache = configCacheState{}
		return m.mergePieces(m.skeleton()), nil
	}
	m.configCache = configCacheState{
		valid: true, parsed: fc, raw: b, hash: h,
		modTime: info.ModTime(), size: info.Size(),
		identity: fileIdentityFromInfo(info),
	}
	if m.drifted {
		return m.sanitizeDriftedConfig(fc), nil
	}
	return fc.clone(), nil
}

// skeleton 生成基础配置：api.listen 直接监听 gRPC（热操作 + stats 查询通道）+ freedom outbound。
// policy 开启 inbound/用户级流量统计（§13）；用户级要求 clients 带 level: 0（见 clientEntry）。
func (m *Manager) skeleton() fullConfig {
	var fc fullConfig
	if err := json.Unmarshal([]byte(fmt.Sprintf(skeletonJSON, m.apiAddr)), &fc); err != nil {
		panic(err) // 常量模板，必然合法
	}
	return fc
}

const skeletonJSON = `{
  "log": {"loglevel": "warning"},
  "api": {"tag": "api", "listen": %q, "services": ["HandlerService", "StatsService"]},
  "stats": {},
  "policy": {
    "levels": {"0": {"statsUserUplink": true, "statsUserDownlink": true}},
    "system": {"statsInboundUplink": true, "statsInboundDownlink": true}
  },
  "inbounds": [],
  "outbounds": [{"protocol": "freedom", "tag": "direct"}]
}`

// QueryStats 拉取 xray 流量计数器（§13 遥测）。
func (m *Manager) QueryStats() (map[string]int64, error) {
	return m.hot.QueryStats()
}

// QueryOnlineUsers 拉取全部在线用户及源 IP（§13 遥测）。
// 老 xray 核心无 GetUsersStats 时在 hot client 内回退旧 API；更老核心
// 返回 Unimplemented 错误（由调用方降级）。
func (m *Manager) QueryOnlineUsers() ([]shared.OnlineUserStat, error) {
	return m.hot.QueryOnlineUsers()
}

// TelemetryFeaturesSatisfied 是无锁快速判定（读取内存配置缓存，不获取 m.mu）：
// 仅检查当前配置是否已包含遥测所需的 stats/policy/StatsService 字段。
func (m *Manager) TelemetryFeaturesSatisfied() bool {
	cand, ok := m.peekConfig()
	if !ok || cand == nil {
		return false
	}
	if _, ok := cand["stats"]; !ok {
		return false
	}
	if _, changed := ensureStatsPolicy(cand["policy"]); changed {
		return false
	}
	if _, changed := ensureStatsAPI(cand["api"], m.apiAddr); changed {
		return false
	}
	return true
}

// EnsureTelemetryFeaturesAsync 供握手路径调用：先做无锁快速判定，已满足直接
// 返回；不满足时后台异步执行，绝不在 session.ready 之前阻塞等待 m.mu（RC3）。
func (m *Manager) EnsureTelemetryFeaturesAsync() {
	if m.TelemetryFeaturesSatisfied() {
		return
	}
	if !m.telemetryEnsure.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer m.telemetryEnsure.Store(false)
		defer xrayRecoverPanic("ensure telemetry features")
		if m.TelemetryFeaturesSatisfied() {
			return
		}
		if err := m.EnsureTelemetryFeatures(); err != nil {
			log.Printf("ensure telemetry features: %v (traffic stats may be unavailable)", err)
			return
		}
		m.triggerAsyncStatusRefresh()
	}()
}

// EnsureTelemetryFeatures 确保当前配置包含遥测所需的
// stats/policy/StatsService（缺失则落盘并重启 xray 生效，尽力而为）。
func (m *Manager) EnsureTelemetryFeatures() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cur, err := m.loadConfig()
	if err != nil {
		return err
	}
	cand := cur.clone()
	changed := false
	if _, ok := cand["stats"]; !ok {
		cand["stats"] = json.RawMessage(`{}`)
		changed = true
	}
	policy, policyChanged := ensureStatsPolicy(cand["policy"])
	if policyChanged {
		cand["policy"] = policy
		changed = true
	}
	api, apiChanged := ensureStatsAPI(cand["api"], m.apiAddr)
	if apiChanged {
		cand["api"] = api
		changed = true
	}
	if !changed {
		return nil
	}
	if err := m.commitConfig(cand); err != nil {
		return err
	}
	// policy/services 变更需重启生效。
	if err := m.restartRunnerAndRefresh(context.Background()); err != nil {
		return err
	}
	return nil
}

func ensureStatsPolicy(raw json.RawMessage) (json.RawMessage, bool) {
	policy := map[string]any{}
	changed := len(raw) == 0 || json.Unmarshal(raw, &policy) != nil
	if policy == nil {
		policy = map[string]any{}
		changed = true
	}
	levels, ok := policy["levels"].(map[string]any)
	if !ok {
		levels = map[string]any{}
		policy["levels"] = levels
		changed = true
	}
	level, ok := levels["0"].(map[string]any)
	if !ok {
		level = map[string]any{}
		levels["0"] = level
		changed = true
	}
	for _, key := range []string{"statsUserUplink", "statsUserDownlink", "statsUserOnline"} {
		if enabled, ok := level[key].(bool); !ok || !enabled {
			level[key] = true
			changed = true
		}
	}
	system, ok := policy["system"].(map[string]any)
	if !ok {
		system = map[string]any{}
		policy["system"] = system
		changed = true
	}
	for _, key := range []string{"statsInboundUplink", "statsInboundDownlink"} {
		if enabled, ok := system[key].(bool); !ok || !enabled {
			system[key] = true
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	encoded, _ := json.Marshal(policy)
	return encoded, true
}

func ensureStatsAPI(raw json.RawMessage, listen string) (json.RawMessage, bool) {
	api := map[string]any{}
	changed := len(raw) == 0 || json.Unmarshal(raw, &api) != nil
	if api == nil {
		api = map[string]any{}
		changed = true
	}
	if tag, ok := api["tag"].(string); !ok || tag == "" {
		api["tag"] = "api"
		changed = true
	}
	if current, ok := api["listen"].(string); !ok || current != listen {
		api["listen"] = listen
		changed = true
	}
	services, ok := api["services"].([]any)
	if !ok {
		services = nil
		changed = true
	}
	for _, required := range []string{"HandlerService", "StatsService"} {
		found := false
		for _, service := range services {
			if service == required {
				found = true
				break
			}
		}
		if !found {
			services = append(services, required)
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	api["services"] = services
	encoded, _ := json.Marshal(api)
	return encoded, true
}
