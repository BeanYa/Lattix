package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/shared"
)

// errOutboxDeferPendingApply 表示 outbox 端点条目在等待在途 apply_shared_endpoint
// 命令终态（或确认其载荷是否已覆盖期望状态），属于可预期延迟而非真正失败：
// 只延后 available_at，不递增 attempts，避免服务器长时间离线时耗尽死信预算。
var errOutboxDeferPendingApply = errors.New("publish outbox deferred: endpoint apply pending")

// publishOutboxDeferDelay 是等待在途端点 apply 的固定退避（var 便于测试）。
var publishOutboxDeferDelay = 30 * time.Second

// 发布副作用持久化 Outbox 消费器（Phase 3A）。
//
// store 在同一次发布写事务内把后续副作用写入 publish_outbox；dispatch 在正常
// 路径同步执行这些副作用成功后将对应条目标记完成（CompletePublishOutboxKindTarget），
// 因此正常运行不会重复执行。一旦进程在提交后崩溃或同步副作用失败，未完成条目
// 由本文件的后台有界 worker（面板启动 ResumeChains → ResumePublishOutbox 拉起）
// 幂等消费、失败退避重试，彻底消除「发布已提交但订阅/端点路由等副作用丢失」。
var (
	publishOutboxBatchSize    = 32
	publishOutboxMaxBatches   = 4
	publishOutboxPollInterval = 5 * time.Second
	publishOutboxRetryBase    = 2 * time.Second
	publishOutboxRetryCap     = 5 * time.Minute
	publishOutboxMaxAttempts  = 10
)

// ResumePublishOutbox 面板启动自愈入口：重置遗留退避时间，立即扫描未完成条目，
// 并在生命周期 context 可取消（生产 runCtx）时拉起后台有界 worker。
func (d *Dispatcher) ResumePublishOutbox(ctx context.Context) {
	if err := d.st.ResetPublishOutboxBackoff(ctx); err != nil {
		log.Printf("dispatch: reset publish outbox backoff: %v", err)
	}
	if d.opts.Context != nil && d.opts.Context.Done() != nil {
		d.outboxOnce.Do(func() {
			d.outboxWG.Add(1)
			safeGo("dispatch.publish_outbox_worker", func() {
				defer d.outboxWG.Done()
				d.runPublishOutboxWorker(d.baseCtx())
			})
		})
		d.wakePublishOutbox()
		return
	}
	if err := d.ProcessPublishOutboxOnce(ctx); err != nil {
		log.Printf("dispatch: process publish outbox: %v", err)
	}
}

func (d *Dispatcher) wakePublishOutbox() {
	select {
	case d.outboxWake <- struct{}{}:
	default:
	}
}

// WaitPublishOutbox 等待后台 outbox worker 退出（调用方先取消 Options.Context），
// 供优雅关停短暂等待 worker 停止写库。
func (d *Dispatcher) WaitPublishOutbox(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		d.outboxWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Dispatcher) runPublishOutboxWorker(ctx context.Context) {
	ticker := time.NewTicker(publishOutboxPollInterval)
	defer ticker.Stop()
	for {
		if err := d.ProcessPublishOutboxOnce(ctx); err != nil && ctx.Err() == nil {
			log.Printf("dispatch: publish outbox pass: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-d.outboxWake:
		case <-ticker.C:
		}
	}
}

// ProcessPublishOutboxOnce 有界消费一批到期 pending 条目（单次最多
// publishOutboxBatchSize * publishOutboxMaxBatches 条），失败按退避时间安排重试。
func (d *Dispatcher) ProcessPublishOutboxOnce(ctx context.Context) error {
	for pass := 0; pass < publishOutboxMaxBatches; pass++ {
		entries, err := d.st.PublishOutboxDue(ctx, time.Now(), publishOutboxBatchSize)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := d.dispatchPublishOutboxEntry(ctx, entry); err != nil {
				if errors.Is(err, errOutboxDeferPendingApply) {
					availableAt := time.Now().Add(publishOutboxDeferDelay)
					if _, deferErr := d.st.DeferPublishOutbox(ctx, entry.ID, entry.Attempts, err.Error(), availableAt); deferErr != nil {
						log.Printf("dispatch: defer publish outbox %d: %v", entry.ID, deferErr)
					}
					log.Printf("dispatch: publish outbox %s/%d (id=%d) deferred without consuming attempts: %v",
						entry.Kind, entry.TargetID, entry.ID, err)
					continue
				}
				nextAttempt := entry.Attempts + 1
				if nextAttempt >= publishOutboxMaxAttempts {
					dead, deadErr := d.st.DeadPublishOutbox(ctx, entry.ID, entry.Attempts, err.Error())
					if deadErr != nil {
						log.Printf("dispatch: dead-letter publish outbox %d: %v", entry.ID, deadErr)
					} else if dead {
						log.Printf("dispatch: publish outbox %s/%d (id=%d) dead-lettered after %d attempts: %v",
							entry.Kind, entry.TargetID, entry.ID, nextAttempt, err)
						d.recordOperation(logging.OperationEvent{
							Severity: logging.SeverityError, Category: logging.CategoryCommand,
							Action: "publish_outbox.dead_lettered",
							Detail: map[string]any{"outbox_id": entry.ID, "kind": entry.Kind,
								"target_id": entry.TargetID, "attempts": nextAttempt, "error": err.Error()},
						})
					}
					continue
				}
				delay := publishOutboxBackoff(nextAttempt)
				availableAt := time.Now().Add(delay)
				if _, retryErr := d.st.RetryPublishOutbox(ctx, entry.ID, entry.Attempts, err.Error(), availableAt); retryErr != nil {
					log.Printf("dispatch: schedule publish outbox retry %d: %v", entry.ID, retryErr)
				}
				log.Printf("dispatch: publish outbox %s/%d (id=%d) failed (attempt %d): %v; retry in %s",
					entry.Kind, entry.TargetID, entry.ID, nextAttempt, err, delay)
				continue
			}
			if err := d.st.CompletePublishOutbox(ctx, entry.ID); err != nil {
				log.Printf("dispatch: complete publish outbox %d: %v", entry.ID, err)
			}
		}
		if len(entries) < publishOutboxBatchSize {
			return nil
		}
	}
	return nil
}

func publishOutboxBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := publishOutboxRetryBase
	for i := 1; i < attempt && delay < publishOutboxRetryCap; i++ {
		delay *= 2
		if delay > publishOutboxRetryCap {
			return publishOutboxRetryCap
		}
	}
	return delay
}

func (d *Dispatcher) dispatchPublishOutboxEntry(ctx context.Context, entry store.PublishOutboxEntry) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic(fmt.Sprintf("publish_outbox kind=%s target=%d id=%d", entry.Kind, entry.TargetID, entry.ID), recovered)
			err = fmt.Errorf("panic: %v", recovered)
		}
	}()
	switch entry.Kind {
	case store.OutboxKindChainPublished:
		if d.events.OnChainPublished != nil {
			return d.events.OnChainPublished(ctx, entry.TargetID)
		}
		return nil
	case store.OutboxKindNodePublished:
		if d.events.OnNodePublished != nil {
			return d.events.OnNodePublished(ctx, entry.TargetID)
		}
		return nil
	case store.OutboxKindEndpointPublished:
		ep, loadErr := d.st.SharedEndpointByID(ctx, entry.TargetID)
		if loadErr != nil {
			if errors.Is(loadErr, store.ErrNotFound) {
				return nil
			}
			return loadErr
		}
		return d.endpointPublishedSideEffects(ctx, ep.ID, ep.Status)
	case store.OutboxKindEndpointReconcile:
		var payload struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(entry.Payload, &payload)
		ep, loadErr := d.st.SharedEndpointByID(ctx, entry.TargetID)
		if loadErr != nil {
			if errors.Is(loadErr, store.ErrNotFound) {
				return nil
			}
			return loadErr
		}
		if payload.Action == "cleanup_old" {
			// cleanup_old 必须始终完成清理：不得因旧端点存在在途 apply 就提前标 done；
			// 返回可重试错误等待旧命令终态后下一轮再清理。
			if d.pendingEndpointApplyExists(ctx, ep.ServerID, ep.ID) {
				return fmt.Errorf("%w: cleanup_old endpoint %d still has pending apply command",
					errOutboxDeferPendingApply, ep.ID)
			}
			if cleanupErr := d.reconcileOrCleanupReplacedEndpoint(ctx, ep.ID); cleanupErr != nil {
				if errors.Is(cleanupErr, store.ErrNotFound) {
					return nil
				}
				return cleanupErr
			}
			return nil
		}
		pendingCmd, pendingErr := d.st.PendingApplySharedEndpointCommand(ctx, ep.ServerID, ep.ID)
		if pendingErr != nil && !errors.Is(pendingErr, store.ErrNotFound) {
			return pendingErr
		}
		if pendingErr == nil && pendingCmd != nil {
			// reconcile 仅在在途 apply 载荷已覆盖当前期望状态时跳过；否则退避重试，
			// 等在途命令终态（回执/死信/stale 回收）后再下发最新期望。
			_, _, desired, skip, prepErr := d.prepareSharedEndpointPayload(ctx, ep.ID, 0, nil)
			if prepErr != nil {
				if errors.Is(prepErr, store.ErrNotFound) {
					return nil
				}
				return prepErr
			}
			if skip {
				return nil
			}
			desiredRaw, marshalErr := json.Marshal(desired)
			if marshalErr != nil {
				return marshalErr
			}
			// 代际字段每次 reconcile 自增，属于命令元数据；比较期望状态时忽略。
			pendingRaw := pendingCmd.Data
			var pendingPayload shared.ApplySharedEndpointPayload
			if json.Unmarshal(pendingCmd.Data, &pendingPayload) == nil {
				pendingPayload.SyncGeneration = 0
				if normalized, normalizeErr := json.Marshal(pendingPayload); normalizeErr == nil {
					pendingRaw = normalized
				}
			}
			if !sameJSONPayload(desiredRaw, pendingRaw) {
				return fmt.Errorf("%w: endpoint %d pending apply command %d payload differs from desired state",
					errOutboxDeferPendingApply, ep.ID, pendingCmd.ID)
			}
			log.Printf("dispatch: publish outbox endpoint_reconcile %d skipped: pending apply command %d already covers desired state",
				ep.ID, pendingCmd.ID)
			return nil
		}
		if reconcileErr := d.ReconcileSharedEndpoint(ctx, ep.ID); reconcileErr != nil {
			if errors.Is(reconcileErr, store.ErrNotFound) {
				return nil
			}
			return reconcileErr
		}
		return nil
	case store.OutboxKindCleanupPublished:
		revision, loadErr := d.st.ChainRevisionByID(ctx, entry.TargetID)
		if loadErr != nil {
			if errors.Is(loadErr, store.ErrNotFound) {
				return nil
			}
			return loadErr
		}
		return d.enqueueCleanupTasks(ctx, revision)
	default:
		log.Printf("dispatch: ignore unknown publish outbox kind %q id=%d", entry.Kind, entry.ID)
		return nil
	}
}

// completePublishOutbox 在同步副作用成功执行后把同 kind/target 的 pending 条目
// 标记完成；失败仅记日志，遗留条目仍由后台 worker 幂等重试。
func (d *Dispatcher) completePublishOutbox(ctx context.Context, kind string, targetID int64) {
	if targetID == 0 {
		return
	}
	if err := d.st.CompletePublishOutboxKindTarget(ctx, kind, targetID); err != nil {
		log.Printf("dispatch: complete publish outbox %s/%d: %v", kind, targetID, err)
	}
}

// endpointPublishedSideEffects 是端点发布（active/failed）后的统一副作用：
// 重算使用该端点的链、active 时推进引用其 service endpoint 的链编排，并触发受影响
// 用户订阅重建。正常路径（endpointFSM.onEnter）与 outbox 自愈共用，保证幂等。
func (d *Dispatcher) endpointPublishedSideEffects(ctx context.Context, endpointID int64, status string) error {
	if chainIDs, err := d.st.ChainIDsByEndpoint(ctx, endpointID); err != nil {
		log.Printf("endpoint_fsm: endpoint %d chain ids: %v", endpointID, err)
	} else {
		for _, cid := range chainIDs {
			d.fsm.Evaluate(ctx, cid)
		}
	}
	if status == store.EndpointStatusActive {
		chains, err := d.st.ChainsByServiceEndpoint(ctx, endpointID)
		if err != nil {
			log.Printf("endpoint_fsm: endpoint %d service chains: %v", endpointID, err)
		}
		for _, chain := range chains {
			d.advanceChain(ctx, chain.ID)
		}
	}
	if d.events.OnEndpointPublished != nil {
		if err := d.events.OnEndpointPublished(ctx, endpointID); err != nil {
			log.Printf("endpoint_fsm: enqueue subscriptions for endpoint %d: %v", endpointID, err)
			return err
		}
	}
	return nil
}

func sameJSONPayload(rawA, rawB json.RawMessage) bool {
	var valueA, valueB any
	if json.Unmarshal(rawA, &valueA) != nil || json.Unmarshal(rawB, &valueB) != nil {
		return false
	}
	canonicalA, errA := json.Marshal(valueA)
	canonicalB, errB := json.Marshal(valueB)
	return errA == nil && errB == nil && string(canonicalA) == string(canonicalB)
}
