package dispatch

// 链路状态机（§21.1）：集中管理链状态转换合法性、副作用分派与条件驱动评估。
//
// 外部事件输入：
//   - Agent 上线/离线（hub.OnConnect / hub.OnDisconnect → Evaluate）
//   - 共享端点 ack（handleCommandResponse → Evaluate）
//   - 编排推进（advanceChain → Transition）
//   - 管理员操作（重试/删除 → Transition）
//   - 周期自愈（ReconcileStaleEndpoints → 间接触发 Evaluate）
//
// 设计原则：
//   - 所有链状态变更经本状态机的入口：Transition/Evaluate 显式校验，或
//     EditChainTopology/DeleteChain/InvalidateForServerDeletion 等前置校验 +
//     store 事务内 `WHERE status = <from>` 的 CAS 双重断言（多表事务无法走纯内存
//     状态机时的收敛方式）；任何路径不绕过转换表。
//   - 副作用（告警、端点 reconcile、订阅重建）声明式绑定到状态进入，与转换逻辑解耦。
//   - Evaluate 是幂等的：相同条件重复调用不产生多余转换或副作用。

import (
	"context"
	"errors"
	"fmt"
	"log"

	"lattix/backend/internal/alert"
	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
)

// chainTransitions 定义合法的链状态转换集合。键为当前状态，值为允许的目标状态集合。
// 未列出的转换为非法，Transition 将拒绝并记录日志。
var chainTransitions = map[string]map[string]bool{
	store.ChainStatusPending: {
		store.ChainStatusApplying:       true,
		store.ChainStatusExchangeFailed: true,
		store.ChainStatusInvalid:        true,
		store.ChainStatusDeleted:        true,
	},
	store.ChainStatusApplying: {
		store.ChainStatusActive:            true,
		store.ChainStatusActiveUnconfirmed: true, // 强制发布
		store.ChainStatusFailed:            true,
		store.ChainStatusActiveFailed:      true, // 已发布链编辑失败（published_revision_id 仍在）
		store.ChainStatusWaitingForAgent:   true, // 编辑所需 Agent 离线
		store.ChainStatusExchangeFailed:    true,
		store.ChainStatusInvalid:           true,
		store.ChainStatusDeleted:           true,
	},
	store.ChainStatusActive: {
		store.ChainStatusDegraded:       true,
		store.ChainStatusActiveFailed:   true,
		store.ChainStatusCleanupPending: true,
		store.ChainStatusApplying:       true, // 编辑
		store.ChainStatusExchangeFailed: true,
		store.ChainStatusInvalid:        true,
		store.ChainStatusDeleted:        true,
	},
	store.ChainStatusDegraded: {
		store.ChainStatusActive:         true,
		store.ChainStatusActiveFailed:   true,
		store.ChainStatusApplying:       true, // 编辑
		store.ChainStatusExchangeFailed: true,
		store.ChainStatusInvalid:        true,
		store.ChainStatusDeleted:        true,
	},
	store.ChainStatusFailed: {
		store.ChainStatusApplying:          true, // 重试
		store.ChainStatusActiveUnconfirmed: true, // 强制发布失败编辑
		store.ChainStatusExchangeFailed:    true,
		store.ChainStatusInvalid:           true,
		store.ChainStatusDeleted:           true,
	},
	store.ChainStatusActiveUnconfirmed: {
		store.ChainStatusActive:         true, // agent 确认
		store.ChainStatusApplying:       true, // 重试
		store.ChainStatusFailed:         true,
		store.ChainStatusActiveFailed:   true, // 强制发布后的任务失败（PublishedRevisionID 已置）
		store.ChainStatusExchangeFailed: true,
		store.ChainStatusInvalid:        true,
		store.ChainStatusDeleted:        true,
	},
	store.ChainStatusActiveFailed: {
		store.ChainStatusApplying:          true, // 重试
		store.ChainStatusActive:            true, // 重新评估恢复
		store.ChainStatusActiveUnconfirmed: true, // 强制发布
		store.ChainStatusExchangeFailed:    true,
		store.ChainStatusInvalid:           true,
		store.ChainStatusDeleted:           true,
	},
	store.ChainStatusWaitingForAgent: {
		store.ChainStatusApplying:          true, // Agent 上线恢复编排
		store.ChainStatusActiveUnconfirmed: true, // 强制发布
		store.ChainStatusFailed:            true,
		store.ChainStatusActiveFailed:      true, // 等待期间在途命令失败回执（已发布链编辑）
		store.ChainStatusExchangeFailed:    true,
		store.ChainStatusInvalid:           true,
		store.ChainStatusDeleted:           true,
	},
	store.ChainStatusCleanupPending: {
		store.ChainStatusActive:         true, // 清理完成恢复（运行时健康）
		store.ChainStatusDegraded:       true, // 运行时不健康优先可见（跳离线/端点未生效），清理在后台继续
		store.ChainStatusApplying:       true, // 编辑
		store.ChainStatusExchangeFailed: true,
		store.ChainStatusDeleted:        true,
		store.ChainStatusInvalid:        true,
	},
	store.ChainStatusExchangeFailed: {
		store.ChainStatusApplying: true, // 管理员编辑修复链路
		store.ChainStatusInvalid:  true, // 服务器删除
		store.ChainStatusDeleted:  true, // 管理员删除链路
	},
	store.ChainStatusInvalid: {
		store.ChainStatusApplying: true, // 替换缺失 hop 重新发布（编辑）
		store.ChainStatusDeleted:  true,
	},
}

// validChainTransition 检查从 from 到 to 的状态转换是否合法。
func validChainTransition(from, to string) bool {
	if from == to {
		return true // 幂等
	}
	targets, ok := chainTransitions[from]
	if !ok {
		return false
	}
	return targets[to]
}

// chainFSM 是链路状态机，嵌入 Dispatcher 使用。所有链状态变更的唯一入口。
type chainFSM struct {
	d *Dispatcher // 反向引用，用于访问 st/req/opts 等基础设施
}

// Transition 执行一次显式链状态转换：校验合法性 → 持久化 → 分派副作用。
// 非法转换返回 error 并记录日志（不 panic，保持系统韧性）。
func (f *chainFSM) Transition(ctx context.Context, chainID int64, to, detail string) error {
	chain, err := f.d.st.ChainByID(ctx, chainID)
	if err != nil {
		return fmt.Errorf("chain_fsm: chain %d: %w", chainID, err)
	}
	return f.transitionFrom(ctx, chain, to, detail)
}

func (f *chainFSM) transitionFrom(ctx context.Context, chain *store.Chain, to, detail string) error {
	chainID := chain.ID
	from := chain.Status
	if from == to && (to != store.ChainStatusActive || chain.Error == "") {
		return nil // 幂等，不触发副作用
	}
	if !validChainTransition(from, to) {
		log.Printf("chain_fsm: chain %d: illegal transition %s → %s (detail: %s)", chainID, from, to, detail)
		return fmt.Errorf("chain_fsm: illegal transition %s → %s", from, to)
	}
	statusDetail := detail
	if to == store.ChainStatusActive {
		// 正常运行态不携带错误；转换原因保留在日志与副作用上下文中。
		statusDetail = ""
	}
	if err := f.d.st.SetChainStatus(ctx, chainID, to, statusDetail, from); err != nil {
		if errors.Is(err, store.ErrChainStatusChanged) {
			return fmt.Errorf("chain_fsm: chain %d: %w (expected %s)", chainID, err, from)
		}
		return fmt.Errorf("chain_fsm: chain %d persist %s: %w", chainID, to, err)
	}
	if from == to {
		return nil // 仅清除历史残留说明，不重复触发进入状态副作用。
	}
	log.Printf("chain_fsm: chain %d: %s → %s (%s)", chainID, from, to, detail)
	f.onEnter(ctx, chain, to, detail)
	return nil
}

// Evaluate 条件驱动评估：根据当前运行时条件（服务器在线性 + 端点就绪性 + 跳状态）
// 推导链应处于 active 还是 degraded，并在需要时执行转换与副作用。
// 对 active/degraded/cleanup_pending 生效（编排中/失败等状态由编排/管理员显式驱动）：
// cleanup_pending 只是清理展示态，运行时不健康必须推导为 degraded 并告警，不得被掩盖。
//
// 触发时机：
//   - Agent 上线/离线（RecomputeChainsByServer）
//   - 端点 ack 后
//   - 链路发布/清理状态刷新后（publishDesiredRevision / refreshCleanupStatus）
//   - 周期自愈后
func (f *chainFSM) Evaluate(ctx context.Context, chainID int64) {
	chain, err := f.d.st.ChainByID(ctx, chainID)
	if err != nil {
		return
	}
	if chain.Status != store.ChainStatusActive && chain.Status != store.ChainStatusDegraded &&
		chain.Status != store.ChainStatusCleanupPending {
		return // 非运行时状态不参与条件评估
	}
	// active 与 cleanup_pending 在运行时不满足条件时都推导为 degraded（降级优先于清理展示）。
	runtimeDegradable := chain.Status == store.ChainStatusActive ||
		chain.Status == store.ChainStatusCleanupPending
	hops, err := f.d.st.ChainHops(ctx, chainID)
	if err != nil {
		return
	}

	// 条件 1：全部跳 server 在线。未托管外部直链出口无 Agent（永不「在线」），
	// 不参与在线性推导——它在链内只贡献末段拨号目标。
	for i := range hops {
		if f.d.hopServerExternal(ctx, hops[i].ServerID) {
			continue
		}
		if !f.d.req.IsOnline(hops[i].ServerID) {
			if observer, ok := f.d.req.(interface{ IsUpdating(int64) bool }); ok && observer.IsUpdating(hops[i].ServerID) {
				continue // Planned control-plane restart does not imply a data-plane fault.
			}
			detail := fmt.Sprintf("跳 %d（%s，server %d）离线", hops[i].ID, hops[i].Role, hops[i].ServerID)
			if runtimeDegradable {
				f.degrade(ctx, chain, hops[i].ServerID, detail)
			}
			return
		}
	}

	// 条件 2：共享端点（若有）已 active。
	if chain.EndpointID != 0 {
		endpoint, err := f.d.st.SharedEndpointByID(ctx, chain.EndpointID)
		if err != nil || endpoint.Status != store.EndpointStatusActive {
			// An already realized listener continues serving while its replay waits
			// behind the priority Agent upgrade. Other-hop outages were checked above;
			// failed and never-realized endpoints still follow ordinary health rules.
			if endpoint != nil && endpoint.Status == store.EndpointStatusApplying && len(endpoint.RealizedConfig) != 0 {
				if observer, ok := f.d.req.(interface{ IsUpdating(int64) bool }); ok && observer.IsUpdating(endpoint.ServerID) {
					return
				}
			}
			// cleanup_pending 下的端点重部署窗口（applying）视为部署中，不据此降级：
			// 否则每次发布/每 60s reconcile 都会 cleanup_pending→degraded→active 抖动并刷
			// 操作日志。部署失败会转 failed（此时降级），回执丢失由 ReconcileStaleEndpoints 重试。
			if chain.Status == store.ChainStatusCleanupPending && endpoint != nil &&
				endpoint.Status == store.EndpointStatusApplying && len(endpoint.RealizedConfig) != 0 {
				return
			}
			if runtimeDegradable {
				detail := fmt.Sprintf("共享入口（endpoint %d）尚未生效", chain.EndpointID)
				var serverID int64
				if endpoint != nil {
					serverID = endpoint.ServerID
					if endpoint.Status == store.EndpointStatusFailed {
						detail = fmt.Sprintf("共享入口（endpoint %d）部署失败: %s", chain.EndpointID, endpoint.Error)
					}
				}
				f.degrade(ctx, chain, serverID, detail)
			}
			// 自动重试：端点服务器在线且无在途部署命令（applying）时重新下发部署命令。
			// applying 意味着已有 apply_shared_endpoint 在途（回执会再触发 Evaluate），
			// 重复下发违反 Evaluate 幂等承诺，且会在 agent 侧因端口已被自身 xray
			// 持有而误报失败（重发复用端口的幂等语义见 agent xray.ApplySharedEndpoint）。
			if endpoint != nil && endpoint.Status != store.EndpointStatusApplying && f.d.req.IsOnline(endpoint.ServerID) {
				if !f.d.allowEndpointAutoRetry(endpoint.ID) {
					log.Printf("chain_fsm: chain %d endpoint %d auto-retry suppressed (interval %s)",
						chainID, endpoint.ID, endpointAutoRetryMinInterval)
					return
				}
				if err := f.d.ReconcileSharedEndpoint(ctx, chain.EndpointID); err != nil {
					log.Printf("chain_fsm: chain %d auto-reconcile endpoint %d: %v", chainID, chain.EndpointID, err)
				}
			}
			return
		}
	}

	// 健康 active 链也清除旧版本写入 error 的清理说明。
	if chain.Status == store.ChainStatusActive && chain.Error != "" {
		for _, hop := range hops {
			if hop.Status != store.HopStatusActive {
				return
			}
		}
		_ = f.transitionFrom(ctx, chain, store.ChainStatusActive, "")
	}
	// 全部条件满足：若当前 degraded 则恢复 active。
	if chain.Status == store.ChainStatusDegraded {
		for i := range hops {
			if hops[i].Status != store.HopStatusActive {
				return // 跳未就绪，不恢复
			}
		}
		if err := f.transitionFrom(ctx, chain, store.ChainStatusActive, ""); err != nil {
			return
		}
		f.d.maybePublishReadyRevision(ctx, chainID)
		f.d.recordOperation(logging.OperationEvent{
			Severity: logging.SeverityInfo, Category: logging.CategoryChain, Action: "chain.recovered",
			Detail: map[string]any{"chain_id": chainID},
		})
	}
}

// hopServerExternal 报告跳所属服务器是否为未托管外部直链节点（无 Agent，
// 不参与在线性/延迟/订阅可用性推导）。查询失败按托管处理（保持既有语义）。
func (d *Dispatcher) hopServerExternal(ctx context.Context, serverID int64) bool {
	server, err := d.st.ServerByID(ctx, serverID)
	if err != nil {
		return false
	}
	return server.IsExternal()
}

// degrade 执行 active → degraded 转换并分派副作用（告警 + 日志）。
func (f *chainFSM) degrade(ctx context.Context, chain *store.Chain, serverID int64, detail string) {
	if err := f.transitionFrom(ctx, chain, store.ChainStatusDegraded, detail); err != nil {
		return
	}
	f.d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityWarning, Category: logging.CategoryChain, Action: "chain.degraded",
		Detail: map[string]any{"chain_id": chain.ID, "endpoint_id": chain.EndpointID, "reason": detail},
	})
	if serverID != 0 && f.d.opts.Alerter != nil {
		f.d.opts.Alerter.Notify(serverID, alert.EventChainDegraded, fmt.Sprintf("chain_%d", chain.ID), detail)
	}
}

// WaitForAgent 编辑完成后所需 Agent 离线（§21.1 离线语义）：applying → waiting_for_agent。
// 编排暂停，待任一相关 Agent 上线后由 ResumeChainsByServer 恢复推进。
func (f *chainFSM) WaitForAgent(ctx context.Context, chainID int64, detail string) error {
	return f.Transition(ctx, chainID, store.ChainStatusWaitingForAgent, detail)
}

// InvalidateForServerDeletion 服务器删除时级联失效链（§10）：
// 校验转换合法性 → 事务性废弃命令/修订/跳 → 记录操作日志。
// 由 panel.handleDeleteServer 调用，替代直接调用 store.InvalidateChainForServerDeletion。
func (f *chainFSM) InvalidateForServerDeletion(ctx context.Context, chainID, serverID int64, reason string) error {
	chain, err := f.d.st.ChainByID(ctx, chainID)
	if err != nil {
		return fmt.Errorf("chain_fsm: chain %d: %w", chainID, err)
	}
	if !validChainTransition(chain.Status, store.ChainStatusInvalid) {
		log.Printf("chain_fsm: chain %d: illegal invalidation from %s", chainID, chain.Status)
		return fmt.Errorf("chain_fsm: illegal invalidation from %s", chain.Status)
	}
	if err := f.d.st.InvalidateChainForServerDeletion(ctx, chainID, serverID, reason, chain.Status); err != nil {
		if errors.Is(err, store.ErrChainStatusChanged) {
			return fmt.Errorf("chain_fsm: chain %d: %w (expected %s)", chainID, err, chain.Status)
		}
		return fmt.Errorf("chain_fsm: chain %d invalidate: %w", chainID, err)
	}
	log.Printf("chain_fsm: chain %d: %s → invalid (server %d deleted: %s)", chainID, chain.Status, serverID, reason)
	f.onEnter(ctx, chain, store.ChainStatusInvalid, reason)
	f.d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityWarning, Category: logging.CategoryChain, Action: "chain.invalidated",
		ServerID: &serverID, Detail: map[string]any{"chain_id": chainID, "reason": reason},
	})
	return nil
}

// MarkExchangeFailed 服务器类型转换无法自动适配链路时将链标记为 exchange_failed：
// 校验转换合法性 → 事务性废弃在途任务并保留 chain_hops → 撤出订阅与共享端点路由 → 记录操作日志。
func (f *chainFSM) MarkExchangeFailed(ctx context.Context, chainID, serverID int64, reason string) error {
	chain, err := f.d.st.ChainByID(ctx, chainID)
	if err != nil {
		return fmt.Errorf("chain_fsm: chain %d: %w", chainID, err)
	}
	if !validChainTransition(chain.Status, store.ChainStatusExchangeFailed) {
		log.Printf("chain_fsm: chain %d: illegal exchange_failed transition from %s", chainID, chain.Status)
		return fmt.Errorf("chain_fsm: illegal exchange_failed transition from %s", chain.Status)
	}
	if err := f.d.st.MarkChainExchangeFailed(ctx, chainID, reason, chain.Status); err != nil {
		if errors.Is(err, store.ErrChainStatusChanged) {
			return fmt.Errorf("chain_fsm: chain %d: %w (expected %s)", chainID, err, chain.Status)
		}
		return fmt.Errorf("chain_fsm: chain %d mark exchange_failed: %w", chainID, err)
	}
	log.Printf("chain_fsm: chain %d: %s → exchange_failed (server %d: %s)", chainID, chain.Status, serverID, reason)
	f.onEnter(ctx, chain, store.ChainStatusExchangeFailed, reason)
	f.d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityWarning, Category: logging.CategoryChain, Action: "chain.exchange_failed",
		ServerID: &serverID, Detail: map[string]any{"chain_id": chainID, "reason": reason},
	})
	return nil
}

// ResumeChainsByServer 恢复指定服务器上处于编排中的链（Agent 重连后调用）：
// applying/waiting_for_agent/active_unconfirmed 状态的链重新推进编排。
// 与 ResumeChains（启动时全量恢复）互补，覆盖运行时 Agent 重连场景。
func (f *chainFSM) ResumeChainsByServer(ctx context.Context, serverID int64) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic(fmt.Sprintf("ResumeChainsByServer server=%d", serverID), recovered)
		}
	}()
	hops, err := f.d.st.ChainHopsByServerID(ctx, serverID)
	if err != nil {
		log.Printf("chain_fsm: resume chains by server %d: %v", serverID, err)
		return
	}
	seen := map[int64]bool{}
	for _, h := range hops {
		if seen[h.ChainID] {
			continue
		}
		seen[h.ChainID] = true
		chain, err := f.d.st.ChainByID(ctx, h.ChainID)
		if err != nil {
			continue
		}
		// 等待中的 revision 随 Agent 上线复位（创建/编辑两路径统一，§21.1）。
		if revision, err := f.d.st.DesiredChainRevision(ctx, chain.ID); err == nil &&
			revision.Status == store.RevisionStatusWaitingForAgent {
			if err := f.d.st.SetChainRevisionStatus(ctx, revision.ID, store.RevisionStatusApplying, ""); err != nil {
				log.Printf("chain_fsm: chain %d revision %d resume: %v", chain.ID, revision.ID, err)
			}
		}
		switch chain.Status {
		case store.ChainStatusApplying, store.ChainStatusActiveUnconfirmed:
			log.Printf("chain_fsm: chain %d: resuming orchestration (agent reconnected, server %d)", chain.ID, serverID)
			f.d.advanceChain(ctx, chain.ID)
		case store.ChainStatusWaitingForAgent:
			log.Printf("chain_fsm: chain %d: required agent online, resuming orchestration (server %d)", chain.ID, serverID)
			if err := f.Transition(ctx, chain.ID, store.ChainStatusApplying, "Agent 上线恢复编排"); err != nil {
				log.Printf("chain_fsm: chain %d resume from waiting_for_agent: %v", chain.ID, err)
				continue
			}
			f.d.advanceChain(ctx, chain.ID)
		}
	}
}

// onEnter 状态进入副作用分派。仅在 Transition 成功持久化后调用。
// 注意：详细的失败日志/告警由调用方（failChain）处理，此处仅做轻量级通用副作用。
func (f *chainFSM) onEnter(ctx context.Context, chain *store.Chain, state, detail string) {
	switch state {
	case store.ChainStatusInvalid, store.ChainStatusExchangeFailed:
		if f.d.events.OnChainPublished != nil {
			if err := f.d.events.OnChainPublished(ctx, chain.ID); err != nil {
				log.Printf("chain_fsm: enqueue subscriptions for %s chain %d: %v", state, chain.ID, err)
			}
		}
		if state == store.ChainStatusExchangeFailed {
			if chain.EndpointID != 0 {
				if err := f.d.ReconcileSharedEndpoint(ctx, chain.EndpointID); err != nil {
					log.Printf("chain_fsm: reconcile shared endpoint %d for exchange_failed chain %d: %v", chain.EndpointID, chain.ID, err)
				}
			}
			if chain.ServiceEndpointID != 0 && chain.ServiceEndpointID != chain.EndpointID {
				if err := f.d.ReconcileSharedEndpoint(ctx, chain.ServiceEndpointID); err != nil {
					log.Printf("chain_fsm: reconcile service endpoint %d for exchange_failed chain %d: %v", chain.ServiceEndpointID, chain.ID, err)
				}
			}
		}
	case store.ChainStatusApplying:
		// 重试进入 applying：记录操作日志。
		if chain.Status == store.ChainStatusFailed || chain.Status == store.ChainStatusActiveFailed {
			f.d.recordOperation(logging.OperationEvent{
				Severity: logging.SeverityInfo, Category: logging.CategoryChain, Action: "chain.retry",
				Detail: map[string]any{"chain_id": chain.ID},
			})
		}
	}
}
