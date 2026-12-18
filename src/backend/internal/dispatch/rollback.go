package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/shared"
)

// 已发布链路编辑/升级失败后的 Last-Known-Good（LKG）自动回滚（Phase 3A）。
//
// 背景：多跳链/共享入口在编辑新 revision 期间部分 piece 已成功下发，随后某跳失败。
// 旧实现仅把链置 active_failed 并保留部分新 piece 在 Agent 上：旧订阅仍指向旧
// published_revision，但数据面已混入新配置，形成混合态。
//
// 本文件在 failChain 之后自动执行幂等回滚：
//   - 识别新 revision 已成功下发（acked task/command）的 piece；
//   - 不属于旧 published_revision 的脏 piece → 入队 remove 清理并复位 apply 任务；
//   - 与旧 published_revision 重叠但被覆盖的 piece → 用旧 revision 的已确认载荷
//     重新下发恢复（旧快照重建兜底，兼容旧命令已过保留期）；
//   - 共享入口 staged 路由回滚到旧端点（排除带 rollback 的失败 revision），并清理
//     失败 revision 新增入口/hy2 端点，恢复旧 ServiceEndpointID；
//   - 重置受影响节点/跳 realized 状态，使 RetryChain 幂等重新编排；
//   - 订阅始终指向旧 published_revision（不触发新 revision 发布）；
//   - 回滚状态持久化在失败 revision 快照 Rollback，记录操作日志与告警。
//
// 失败回滚/周期恢复串行化在 Dispatcher.rollbackMu，重复调用幂等。

const alertEventChainRollback = "chain_rollback"

type pieceRef struct {
	Key      string
	Kind     string
	PieceID  int64
	ServerID int64
}

type restoreCommandSpec struct {
	Type string
	Data json.RawMessage
}

// rollbackEffects 收集持 rollbackMu 期间仅入队、不立即投递的副作用（待 Flush 的服务器
// 与待 reconcile 的端点），释放 rollbackMu 后统一执行，避免 Flush 中 deadLetter/oversized
// 回调 failChain→回滚 触发不可重入锁自死锁。
type rollbackEffects struct {
	flushServers       map[int64]bool
	reconcileEndpoints map[int64]bool
}

func newRollbackEffects() *rollbackEffects {
	return &rollbackEffects{flushServers: map[int64]bool{}, reconcileEndpoints: map[int64]bool{}}
}

func (e *rollbackEffects) addFlush(serverID int64) {
	if e != nil && serverID != 0 {
		e.flushServers[serverID] = true
	}
}

func (e *rollbackEffects) addReconcileEndpoint(endpointID int64) {
	if e != nil && endpointID != 0 {
		e.reconcileEndpoints[endpointID] = true
	}
}

// applyRollbackEffects 在释放 rollbackMu 之后执行入队命令的投递与旧端点 reconcile：
// 先 Flush 回滚补偿命令，再 reconcile 旧已发布端点路由。
func (d *Dispatcher) applyRollbackEffects(ctx context.Context, effects *rollbackEffects) {
	if effects == nil {
		return
	}
	servers := make([]int64, 0, len(effects.flushServers))
	for id := range effects.flushServers {
		servers = append(servers, id)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i] < servers[j] })
	for _, serverID := range servers {
		d.Flush(ctx, serverID)
	}
	endpoints := make([]int64, 0, len(effects.reconcileEndpoints))
	for id := range effects.reconcileEndpoints {
		endpoints = append(endpoints, id)
	}
	sort.Slice(endpoints, func(i, j int) bool { return endpoints[i] < endpoints[j] })
	for _, endpointID := range endpoints {
		if err := d.ReconcileSharedEndpoint(ctx, endpointID); err != nil {
			log.Printf("dispatch: rollback reconcile endpoint %d: %v", endpointID, err)
		}
	}
}

// revisionPieceRefs 从 revision 快照推导该 revision 的完整 piece 集合（含复用件，
// 而非仅 ApplyKeys）：service/forward/portal/bridge 与 planner materialize 同源。
func revisionPieceRefs(snapshot store.ChainRevisionSnapshot) map[string]pieceRef {
	refs := map[string]pieceRef{}
	directShared := snapshot.EndpointID != 0 && len(snapshot.Hops) == 1
	if snapshot.ServiceExternal == nil && snapshot.ServiceNodeID != 0 && !directShared {
		key := fmt.Sprintf("%s/%d", RevisionPieceService, snapshot.ServiceNodeID)
		refs[key] = pieceRef{Key: key, Kind: RevisionPieceService, PieceID: snapshot.ServiceNodeID, ServerID: snapshot.ServiceServerID}
	}
	for i, hop := range snapshot.Hops {
		if i < len(snapshot.Hops)-1 {
			skipEntryForward := i == 0 && len(snapshot.Hops) == 2 && hop.Transport == "hy2"
			if !skipEntryForward {
				key := fmt.Sprintf("%s/%d", RevisionPieceForward, hop.HopID)
				refs[key] = pieceRef{Key: key, Kind: RevisionPieceForward, PieceID: hop.HopID, ServerID: hop.ServerID}
			}
		}
		if hop.TunnelUUID != "" && i+1 < len(snapshot.Hops) {
			portalKey := fmt.Sprintf("%s/%d", RevisionPiecePortal, hop.HopID)
			refs[portalKey] = pieceRef{Key: portalKey, Kind: RevisionPiecePortal, PieceID: hop.HopID, ServerID: hop.ServerID}
			nextHop := snapshot.Hops[i+1]
			bridgeKey := fmt.Sprintf("%s/%d", RevisionPieceBridge, nextHop.HopID)
			refs[bridgeKey] = pieceRef{Key: bridgeKey, Kind: RevisionPieceBridge, PieceID: nextHop.HopID, ServerID: nextHop.ServerID}
		}
	}
	return refs
}

func pieceRefFromKey(key, kind string, serverID, fallbackID int64) pieceRef {
	pieceID := fallbackID
	if _, rawID, ok := strings.Cut(key, "/"); ok {
		if parsed, err := strconv.ParseInt(rawID, 10, 64); err == nil {
			pieceID = parsed
		}
	}
	return pieceRef{Key: key, Kind: kind, PieceID: pieceID, ServerID: serverID}
}

// appliedRevisionPieces 收集本次失败 revision 已成功下发（acked）的 piece 与入口
// 端点确认状态：以 revision task 为主、命令记录交叉校验（覆盖未落 task 的历史路径）。
func (d *Dispatcher) appliedRevisionPieces(ctx context.Context, revision *store.ChainRevision) (map[string]pieceRef, bool, error) {
	refs := revisionPieceRefs(revision.Snapshot)
	applied := map[string]pieceRef{}
	entryApplied := false
	tasks, err := d.st.RevisionTasks(ctx, revision.ID)
	if err != nil {
		return nil, false, err
	}
	for _, task := range tasks {
		if task.Phase != "apply" || task.Status != store.RevisionTaskAcked {
			continue
		}
		if task.Kind == store.RevisionPieceEntry {
			entryApplied = true
			continue
		}
		ref, ok := refs[task.TaskKey]
		if !ok {
			ref = pieceRefFromKey(task.TaskKey, task.Kind, task.ServerID, task.HopID)
		}
		applied[ref.Key] = ref
	}
	if cmds, err := d.st.CommandsByType(ctx, shared.TypeApplyChainHop); err == nil {
		for i := range cmds {
			cmd := cmds[i]
			if cmd.Status != store.CommandStatusAcked {
				continue
			}
			var payload shared.ApplyChainHopPayload
			if json.Unmarshal(cmd.Data, &payload) != nil || payload.RevisionID != revision.ID || payload.HopID == 0 || payload.Kind == "" {
				continue
			}
			key := fmt.Sprintf("%s/%d", payload.Kind, payload.HopID)
			ref := pieceRef{Key: key, Kind: payload.Kind, PieceID: payload.HopID, ServerID: cmd.ServerID}
			applied[key] = ref
		}
	} else {
		return nil, false, err
	}
	if cmds, err := d.st.CommandsByType(ctx, shared.TypeApplyNode); err == nil {
		for i := range cmds {
			cmd := cmds[i]
			if cmd.Status != store.CommandStatusAcked {
				continue
			}
			var payload shared.ApplyNodePayload
			if json.Unmarshal(cmd.Data, &payload) != nil || payload.RevisionID != revision.ID || payload.NodeID == 0 {
				continue
			}
			key := fmt.Sprintf("%s/%d", RevisionPieceService, payload.NodeID)
			ref := pieceRef{Key: key, Kind: RevisionPieceService, PieceID: payload.NodeID, ServerID: cmd.ServerID}
			applied[key] = ref
		}
	} else {
		return nil, false, err
	}
	return applied, entryApplied, nil
}

// rollbackPublishedChain 是 failChain 的自动 LKG 回滚入口（幂等）。
func (d *Dispatcher) rollbackPublishedChain(ctx context.Context, chainID int64, reason string) error {
	effects := newRollbackEffects()
	var err error
	func() {
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		chain, loadErr := d.st.ChainByID(ctx, chainID)
		if loadErr != nil {
			err = loadErr
			return
		}
		err = d.performLKGRegressionLocked(ctx, chain, reason, effects)
	}()
	if err != nil {
		return err
	}
	d.applyRollbackEffects(ctx, effects)
	return nil
}

func (d *Dispatcher) performLKGRegression(ctx context.Context, chain *store.Chain, reason string) error {
	effects := newRollbackEffects()
	var err error
	func() {
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		err = d.performLKGRegressionLocked(ctx, chain, reason, effects)
	}()
	if err != nil {
		return err
	}
	d.applyRollbackEffects(ctx, effects)
	return nil
}

func (d *Dispatcher) performLKGRegressionLocked(ctx context.Context, chain *store.Chain, reason string, effects *rollbackEffects) error {
	if chain == nil || chain.PublishedRevisionID == 0 || chain.DesiredRevisionID == 0 ||
		chain.DesiredRevisionID == chain.PublishedRevisionID {
		return nil
	}
	desired, err := d.st.DesiredChainRevision(ctx, chain.ID)
	if err != nil {
		return err
	}
	published, err := d.st.PublishedChainRevision(ctx, chain.ID)
	if err != nil {
		return err
	}
	if desired.ID == published.ID {
		return nil
	}
	if desired.Status != store.RevisionStatusFailed && desired.Status != store.RevisionStatusActiveFailed &&
		desired.Status != store.RevisionStatusWaitingForAgent {
		return nil
	}
	// 幂等：同一失败 revision 已记录回滚计划时只补齐未完成的补偿任务。
	if existing, stateErr := d.st.ChainRollbackByRevision(ctx, desired.ID); stateErr == nil &&
		existing.TargetRevisionID == published.ID {
		return d.enqueuePendingRollbackTasks(ctx, desired, published.ID, effects)
	} else if stateErr != nil && !errors.Is(stateErr, store.ErrNotFound) {
		return stateErr
	}

	applied, entryApplied, err := d.appliedRevisionPieces(ctx, desired)
	if err != nil {
		return err
	}
	oldRefs := revisionPieceRefs(published.Snapshot)
	var dirtyRefs, restoreRefs []pieceRef
	var dirtyKeys, restoreKeys, resetKeys []string
	for key, appliedRef := range applied {
		resetKeys = append(resetKeys, key)
		oldRef, exists := oldRefs[key]
		switch {
		case exists && oldRef.ServerID == appliedRef.ServerID:
			restoreRefs = append(restoreRefs, oldRef)
			restoreKeys = append(restoreKeys, key)
		case exists:
			// piece 身份为 (kind, id, serverID)：同 key 跨服务器迁移时，新服务器上的
			// 已下发副本是脏 piece（必须 remove），旧服务器上的副本需恢复旧配置。
			dirtyRefs = append(dirtyRefs, appliedRef)
			restoreRefs = append(restoreRefs, oldRef)
			dirtyKeys = append(dirtyKeys, key)
			restoreKeys = append(restoreKeys, key)
		default:
			dirtyRefs = append(dirtyRefs, appliedRef)
			dirtyKeys = append(dirtyKeys, key)
		}
	}
	sort.Slice(dirtyRefs, func(i, j int) bool {
		if dirtyRefs[i].Key != dirtyRefs[j].Key {
			return dirtyRefs[i].Key < dirtyRefs[j].Key
		}
		return dirtyRefs[i].ServerID < dirtyRefs[j].ServerID
	})
	sort.Slice(restoreRefs, func(i, j int) bool {
		if restoreRefs[i].Key != restoreRefs[j].Key {
			return restoreRefs[i].Key < restoreRefs[j].Key
		}
		return restoreRefs[i].ServerID < restoreRefs[j].ServerID
	})
	sort.Strings(dirtyKeys)
	sort.Strings(restoreKeys)
	sort.Strings(resetKeys)

	// endpointTouched 仅在确实触碰入口端点（entry apply 已 ack 或 staged 标志已置位）
	// 时触发，避免 AwaitEntryEndpoint 但任何端点下发都未发生时无谓重部署健康旧端点。
	endpointTouched := entryApplied || desired.Snapshot.EntryEndpointStaged
	serviceEndpointChanged := desired.Snapshot.ServiceEndpointID != published.Snapshot.ServiceEndpointID
	var cleanupEndpointIDs []int64
	seenCleanup := map[int64]bool{}
	addCleanupEndpoint := func(id int64) {
		if id <= 0 || seenCleanup[id] || id == published.Snapshot.EndpointID || id == published.Snapshot.ServiceEndpointID {
			return
		}
		seenCleanup[id] = true
		cleanupEndpointIDs = append(cleanupEndpointIDs, id)
	}
	addCleanupEndpoint(desired.Snapshot.EndpointID)
	addCleanupEndpoint(desired.Snapshot.ServiceEndpointID)
	sort.Slice(cleanupEndpointIDs, func(i, j int) bool { return cleanupEndpointIDs[i] < cleanupEndpointIDs[j] })
	if len(dirtyKeys) == 0 && len(restoreKeys) == 0 && !endpointTouched && !serviceEndpointChanged &&
		len(cleanupEndpointIDs) == 0 {
		// 失败发生在首个 piece / 端点下发前：数据面未产生混合态，仅记录 noop 回滚状态。
		state := store.ChainRollbackState{
			Status:           store.RollbackStatusCompleted,
			TargetRevisionID: published.ID,
			Reason:           reason,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339),
		}
		return d.st.PrepareChainRollback(ctx, desired.ID, state, nil, nil, false)
	}

	var rollbackTasks []store.ChainRevisionTask
	for _, ref := range dirtyRefs {
		rollbackTasks = append(rollbackTasks, store.ChainRevisionTask{
			TaskKey: "rollback/remove/" + ref.Key, Phase: "rollback", Action: "remove",
			Kind: ref.Kind, HopID: ref.PieceID, ServerID: ref.ServerID,
		})
	}
	for _, ref := range restoreRefs {
		rollbackTasks = append(rollbackTasks, store.ChainRevisionTask{
			TaskKey: "rollback/restore/" + ref.Key, Phase: "rollback", Action: "restore",
			Kind: ref.Kind, HopID: ref.PieceID, ServerID: ref.ServerID,
		})
	}
	for _, endpointID := range cleanupEndpointIDs {
		ep, epErr := d.st.SharedEndpointByID(ctx, endpointID)
		if errors.Is(epErr, store.ErrNotFound) {
			continue
		}
		if epErr != nil {
			return epErr
		}
		rollbackTasks = append(rollbackTasks, store.ChainRevisionTask{
			TaskKey: fmt.Sprintf("rollback/cleanup_endpoint/%d", endpointID), Phase: "rollback",
			Action: "cleanup_endpoint", Kind: "shared_endpoint", HopID: endpointID, ServerID: ep.ServerID,
		})
	}
	endpointID := int64(0)
	if endpointTouched {
		endpointID = published.Snapshot.EndpointID
	}
	state := store.ChainRollbackState{
		Status:             store.RollbackStatusInProgress,
		TargetRevisionID:   published.ID,
		Reason:             reason,
		DirtyPieces:        dirtyKeys,
		RestoredPieces:     restoreKeys,
		ResetPieces:        resetKeys,
		EndpointID:         endpointID,
		ServiceEndpointID:  published.Snapshot.ServiceEndpointID,
		CleanupEndpointIDs: cleanupEndpointIDs,
		UpdatedAt:          time.Now().UTC().Format(time.RFC3339),
	}
	if err := d.st.PrepareChainRollback(ctx, desired.ID, state, rollbackTasks, resetKeys, endpointTouched); err != nil {
		return err
	}
	// 共享入口 staged 路由回滚：失败 revision 已不参与 staged 集合（rollback 表排除），
	// 旧入口/旧 hy2 出口端点的 reconcile 收集到释放锁后执行（避免持锁 Flush 死锁）。
	if endpointID != 0 {
		effects.addReconcileEndpoint(endpointID)
	}
	if published.Snapshot.ServiceEndpointID != 0 && (serviceEndpointChanged || endpointTouched) &&
		published.Snapshot.ServiceEndpointID != endpointID {
		effects.addReconcileEndpoint(published.Snapshot.ServiceEndpointID)
	}
	reloaded, err := d.st.ChainRevisionByID(ctx, desired.ID)
	if err != nil {
		return err
	}
	if err := d.enqueuePendingRollbackTasks(ctx, reloaded, published.ID, effects); err != nil {
		log.Printf("dispatch: chain %d rollback enqueue tasks: %v", chain.ID, err)
	}
	d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityWarning, Category: logging.CategoryChain, Action: "chain.lkg_rollback",
		Detail: map[string]any{
			"chain_id": chain.ID, "revision_id": desired.ID, "target_revision_id": published.ID,
			"dirty_pieces": dirtyKeys, "restored_pieces": restoreKeys, "endpoint_id": endpointID,
			"error": reason,
		},
	})
	if d.opts.Alerter != nil && (len(dirtyKeys) > 0 || len(restoreKeys) > 0 || endpointTouched) {
		serverID := int64(0)
		if len(rollbackTasks) > 0 {
			serverID = rollbackTasks[0].ServerID
		} else if len(desired.Snapshot.Hops) > 0 {
			serverID = desired.Snapshot.Hops[0].ServerID
		}
		detail := fmt.Sprintf("revision %d 部署失败（%s），已自动回滚到已发布 revision %d：清理脏 piece %d 个、恢复旧 piece %d 个",
			desired.ID, reason, published.ID, len(dirtyKeys), len(restoreKeys))
		d.opts.Alerter.Notify(serverID, alertEventChainRollback, fmt.Sprintf("chain_%d", chain.ID), detail)
	}
	return nil
}

// enqueuePendingRollbackTasks 入队仍未创建的 rollback 补偿任务（pending 状态）。
// 调用方必须持有 rollbackMu；命令只入队不 Flush（副作用收集到 effects 释放锁后执行）。
func (d *Dispatcher) enqueuePendingRollbackTasks(ctx context.Context, desired *store.ChainRevision, publishedRevisionID int64, effects *rollbackEffects) error {
	if !d.rollbackWorkValid(ctx, desired.ID, publishedRevisionID) {
		return nil
	}
	tasks, err := d.st.RevisionTasks(ctx, desired.ID)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.Phase != "rollback" || task.Status != store.RevisionTaskPending {
			continue
		}
		if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task, effects); err != nil {
			log.Printf("dispatch: revision %d enqueue rollback task %s: %v", desired.ID, task.TaskKey, err)
		}
	}
	d.refreshRollbackStatus(ctx, desired.ID)
	return nil
}

// rollbackWorkValid 持 rollbackMu 校验失败 revision 仍处于失败态、链仍指向该
// desired revision，且回滚状态记录仍存在：防止 RetryChain/ForcePublish/新编辑
// 废弃回滚后，迟到的补偿任务/命令晚于新编排入队反转数据面。
func (d *Dispatcher) rollbackWorkValid(ctx context.Context, failedRevisionID, publishedRevisionID int64) bool {
	revision, err := d.st.ChainRevisionByID(ctx, failedRevisionID)
	if err != nil {
		return false
	}
	if revision.Status != store.RevisionStatusFailed && revision.Status != store.RevisionStatusActiveFailed &&
		revision.Status != store.RevisionStatusWaitingForAgent {
		return false
	}
	chain, err := d.st.ChainByID(ctx, revision.ChainID)
	if err != nil || chain.DesiredRevisionID != failedRevisionID {
		return false
	}
	state, err := d.st.ChainRollbackByRevision(ctx, failedRevisionID)
	if err != nil || state == nil {
		return false
	}
	if publishedRevisionID != 0 && state.TargetRevisionID != publishedRevisionID {
		return false
	}
	return true
}

func (d *Dispatcher) enqueueRollbackTask(ctx context.Context, failedRevisionID, publishedRevisionID int64, task store.ChainRevisionTask, effects *rollbackEffects) error {
	if task.Status != store.RevisionTaskPending {
		return nil
	}
	if !d.rollbackWorkValid(ctx, failedRevisionID, publishedRevisionID) {
		return nil
	}
	if task.Action == "cleanup_endpoint" {
		return d.enqueueEndpointCleanupTask(ctx, failedRevisionID, task, effects)
	}
	srv, err := d.st.ServerByID(ctx, task.ServerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = d.st.SetRevisionTaskResult(ctx, task.ID, false, "服务器已删除")
			return nil
		}
		return err
	}
	if srv.IsExternal() {
		// 外部直链节点无 Agent，无需补偿命令；标记完成让回滚收敛。
		_ = d.st.SetRevisionTaskResult(ctx, task.ID, true, "")
		return nil
	}
	switch task.Action {
	case "remove":
		if task.Kind == RevisionPieceService {
			_, err = d.queueRevisionTask(ctx, task.ServerID, shared.TypeRemoveNode,
				shared.RemoveNodePayload{NodeID: task.HopID}, failedRevisionID, task.TaskKey)
		} else {
			_, err = d.queueRevisionTask(ctx, task.ServerID, shared.TypeRemoveChainHop,
				shared.RemoveChainHopPayload{HopID: task.HopID, Kind: task.Kind}, failedRevisionID, task.TaskKey)
		}
	case "restore":
		key := strings.TrimPrefix(task.TaskKey, "rollback/restore/")
		ref := pieceRef{Key: key, Kind: task.Kind, PieceID: task.HopID, ServerID: task.ServerID}
		spec, specErr := d.restoreSpecForPublishedPiece(ctx, publishedRevisionID, ref)
		if specErr != nil {
			_ = d.st.SetRevisionTaskResult(ctx, task.ID, false, specErr.Error())
			return specErr
		}
		_, err = d.queueRevisionTask(ctx, task.ServerID, spec.Type, spec.Data, failedRevisionID, task.TaskKey)
	default:
		err = fmt.Errorf("unknown rollback action %q", task.Action)
	}
	if err != nil {
		return err
	}
	effects.addFlush(task.ServerID)
	return nil
}

// enqueueEndpointCleanupTask 处理失败 revision 新增端点的清理补偿任务（持 rollbackMu）：
//   - 无其他引用：Active/Applying 端点同步收敛 DB 为 pending 清空 realized，入队
//     remove_shared_endpoint 并关联 rollback task 等待真实回执（不提前 ack）；
//   - 仍被其他发布链共享：仅 reconcile 移除失败 revision 的 staged 路由，入队
//     apply_shared_endpoint 同样关联 rollback task 等待回执。
func (d *Dispatcher) enqueueEndpointCleanupTask(ctx context.Context, failedRevisionID int64, task store.ChainRevisionTask, effects *rollbackEffects) error {
	// 与正常端点 reconcile 共用 endpointApplyMu：锁序为 rollbackMu → endpointApplyMu
	// （endpoint 路径不反向获取 rollbackMu），确保回滚清理与并发重算的端点快照/代际
	// 顺序一致且不持锁执行网络/Flush。
	d.endpointApplyMu.Lock()
	defer d.endpointApplyMu.Unlock()
	ep, err := d.st.SharedEndpointByID(ctx, task.HopID)
	if errors.Is(err, store.ErrNotFound) {
		_ = d.st.SetRevisionTaskResult(ctx, task.ID, true, "")
		return nil
	}
	if err != nil {
		return err
	}
	srv, err := d.st.ServerByID(ctx, ep.ServerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = d.st.SetRevisionTaskResult(ctx, task.ID, true, "")
			return nil
		}
		return err
	}
	if srv.IsExternal() {
		_ = d.st.SetRevisionTaskResult(ctx, task.ID, true, "")
		return nil
	}
	referencedByOthers, err := d.st.SharedEndpointReferencedByOthers(ctx, ep.ID, failedRevisionID)
	if err != nil {
		return err
	}
	if referencedByOthers {
		generation, genErr := d.st.NextSyncGeneration(ctx, srv.ID, fmt.Sprintf("endpoint:%d", ep.ID))
		if genErr != nil {
			return genErr
		}
		_, server, payload, skip, err := d.prepareSharedEndpointPayload(ctx, ep.ID, 0, nil)
		if err != nil {
			return err
		}
		if skip {
			_ = d.st.SetRevisionTaskResult(ctx, task.ID, true, "")
			return nil
		}
		if d.testEndpointSnapshotAfterRead != nil {
			d.testEndpointSnapshotAfterRead("rollback", ep.ID)
		}
		payload.SyncGeneration = generation
		if err := d.efsm.Transition(ctx, ep.ID, store.EndpointStatusApplying, "回滚清理失败 revision 端点路由", nil); err != nil {
			return err
		}
		if _, err := d.queueRevisionTask(ctx, server.ID, shared.TypeApplySharedEndpoint, payload, failedRevisionID, task.TaskKey); err != nil {
			return err
		}
		effects.addFlush(server.ID)
		return nil
	}
	// 无其他引用：Active/Applying 同步收敛 DB 状态，避免 DB Active 而 Agent 已 remove。
	if ep.Status == store.EndpointStatusActive || ep.Status == store.EndpointStatusApplying {
		if err := d.st.SetSharedEndpointPending(ctx, ep.ID); err != nil && !errors.Is(err, store.ErrStateTransition) {
			return err
		}
	}
	if _, err := d.queueRevisionTask(ctx, ep.ServerID, shared.TypeRemoveSharedEndpoint,
		shared.RemoveSharedEndpointPayload{EndpointID: ep.ID}, failedRevisionID, task.TaskKey); err != nil {
		return err
	}
	effects.addFlush(ep.ServerID)
	return nil
}

// restoreSpecForPublishedPiece 由旧已发布快照重建恢复载荷：绝不复用原始旧命令
// 载荷（其 UserUUIDs 已过期、自动端口为 0 会重选随机/复用新 revision 端口）。
func (d *Dispatcher) restoreSpecForPublishedPiece(ctx context.Context, publishedRevisionID int64, ref pieceRef) (restoreCommandSpec, error) {
	published, err := d.st.ChainRevisionByID(ctx, publishedRevisionID)
	if err != nil {
		return restoreCommandSpec{}, err
	}
	return d.buildPublishedPieceRestoreSpec(ctx, published, ref)
}

// buildPublishedPieceRestoreSpec 由旧已发布快照构造恢复命令载荷（命令过保留期兜底）。
func (d *Dispatcher) buildPublishedPieceRestoreSpec(ctx context.Context, published *store.ChainRevision, ref pieceRef) (restoreCommandSpec, error) {
	snapshot := published.Snapshot
	switch ref.Kind {
	case RevisionPieceService:
		var vc shared.VirtualConfig
		if err := json.Unmarshal(snapshot.ServiceConfig, &vc); err != nil {
			return restoreCommandSpec{}, fmt.Errorf("restore service piece %s: decode config: %w", ref.Key, err)
		}
		// 固定旧 realized 端口（自动分配端口原先 Config.Port=0，重发会重选端口并
		// 使旧订阅/端点路由失效）。
		var oldRealized shared.RealizedConfig
		if len(snapshot.ServiceRealized) > 0 && json.Unmarshal(snapshot.ServiceRealized, &oldRealized) == nil &&
			oldRealized.Port > 0 {
			vc.Port = oldRealized.Port
		}
		// 用户列表按当前有效用户重建，避免恢复已删/过期用户或丢掉新增用户。
		uuids, err := d.st.CatalogNodeUserUUIDs(ctx, ref.PieceID, time.Now())
		if err != nil {
			return restoreCommandSpec{}, err
		}
		exitServerID := snapshot.ServiceServerID
		if len(snapshot.Hops) > 0 {
			exitServerID = snapshot.Hops[len(snapshot.Hops)-1].ServerID
		}
		clients, clientErr := d.nodeDeviceClients(ctx, exitServerID, ref.PieceID)
		if clientErr != nil {
			return restoreCommandSpec{}, clientErr
		}
		payload := shared.ApplyNodePayload{
			RevisionID: published.ID, NodeID: ref.PieceID, Config: vc, UserUUIDs: uuids,
			Clients:        clients,
			DestCandidates: d.opts.DestCandidates,
		}
		if exitServerID != 0 {
			if srv, err := d.st.ServerByID(ctx, exitServerID); err == nil {
				payload.PortCandidates = listenCandidatesOf(srv)
			}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		return restoreCommandSpec{Type: shared.TypeApplyNode, Data: raw}, nil
	case RevisionPiecePortal:
		hop, ok := findSnapshotHop(snapshot.Hops, ref.PieceID)
		if !ok {
			return restoreCommandSpec{}, fmt.Errorf("restore portal piece %s: hop missing", ref.Key)
		}
		srv, err := d.st.ServerByID(ctx, hop.ServerID)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		hopIndex := -1
		for i, h := range snapshot.Hops {
			if h.HopID == hop.HopID {
				hopIndex = i
				break
			}
		}
		if hopIndex < 0 || hopIndex+1 >= len(snapshot.Hops) {
			return restoreCommandSpec{}, fmt.Errorf("restore portal piece %s: downstream hop missing", ref.Key)
		}
		downSrv, err := d.st.ServerByID(ctx, snapshot.Hops[hopIndex+1].ServerID)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		serverNames := []string{destHost(d.portalDest())}
		if hop.PortalServerName != "" {
			serverNames = []string{hop.PortalServerName}
		}
		spec := &shared.PortalSpec{
			Tag: shared.ChainPortalTag(hop.HopID), TunnelDomain: shared.TunnelDomain(published.ChainID, hop.HopID),
			Port: hop.PortalPort, PortCandidates: listenCandidatesOf(srv), TunnelUUID: hop.TunnelUUID,
			ShortID: tunnelShortID(hop.TunnelUUID), Dest: d.portalDest(),
			ServerNames:  serverNames,
			ListenFamily: listenFamilyOf(store.ResolveDialableAddress(srv, downSrv, hop.Address)),
		}
		raw, err := json.Marshal(shared.ApplyChainHopPayload{
			ChainID: published.ChainID, RevisionID: published.ID, HopID: hop.HopID,
			Kind: shared.HopKindPortal, Portal: spec, DestCandidates: d.opts.DestCandidates,
		})
		if err != nil {
			return restoreCommandSpec{}, err
		}
		return restoreCommandSpec{Type: shared.TypeApplyChainHop, Data: raw}, nil
	case RevisionPieceBridge:
		upIndex := -1
		for i := 0; i+1 < len(snapshot.Hops); i++ {
			if snapshot.Hops[i+1].HopID == ref.PieceID && snapshot.Hops[i].TunnelUUID != "" {
				upIndex = i
				break
			}
		}
		if upIndex < 0 {
			return restoreCommandSpec{}, fmt.Errorf("restore bridge piece %s: upstream tunnel hop missing", ref.Key)
		}
		up := snapshot.Hops[upIndex]
		upSrv, err := d.st.ServerByID(ctx, up.ServerID)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		downSrv, err := d.st.ServerByID(ctx, snapshot.Hops[upIndex+1].ServerID)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		serverName := up.PortalServerName
		if serverName == "" {
			serverName = destHost(d.portalDest())
		}
		spec := &shared.BridgeSpec{
			TunnelDomain:  shared.TunnelDomain(published.ChainID, up.HopID),
			PortalAddress: store.ResolveDialableAddress(upSrv, downSrv, up.Address),
			PortalPort:    publicPortOf(upSrv, up.PortalPort), TunnelUUID: up.TunnelUUID,
			PublicKey: up.PortalPublicKey, ShortID: tunnelShortID(up.TunnelUUID), ServerName: serverName,
		}
		raw, err := json.Marshal(shared.ApplyChainHopPayload{
			ChainID: published.ChainID, RevisionID: published.ID, HopID: ref.PieceID,
			Kind: shared.HopKindBridge, Bridge: spec,
		})
		if err != nil {
			return restoreCommandSpec{}, err
		}
		return restoreCommandSpec{Type: shared.TypeApplyChainHop, Data: raw}, nil
	case RevisionPieceForward:
		hopIndex := -1
		for i, hop := range snapshot.Hops {
			if hop.HopID == ref.PieceID {
				hopIndex = i
				break
			}
		}
		if hopIndex < 0 || hopIndex >= len(snapshot.Hops)-1 {
			return restoreCommandSpec{}, fmt.Errorf("restore forward piece %s: hop missing", ref.Key)
		}
		spec, err := d.buildSnapshotForwardSpec(ctx, published, hopIndex)
		if err != nil {
			return restoreCommandSpec{}, err
		}
		raw, err := json.Marshal(shared.ApplyChainHopPayload{
			ChainID: published.ChainID, RevisionID: published.ID, HopID: ref.PieceID,
			Kind: shared.HopKindForward, Forward: spec,
		})
		if err != nil {
			return restoreCommandSpec{}, err
		}
		return restoreCommandSpec{Type: shared.TypeApplyChainHop, Data: raw}, nil
	}
	return restoreCommandSpec{}, fmt.Errorf("unsupported restore piece kind %q", ref.Kind)
}

func findSnapshotHop(hops []store.ChainRevisionHop, hopID int64) (store.ChainRevisionHop, bool) {
	for _, hop := range hops {
		if hop.HopID == hopID {
			return hop, true
		}
	}
	return store.ChainRevisionHop{}, false
}

func (d *Dispatcher) buildSnapshotForwardSpec(ctx context.Context, published *store.ChainRevision, hopIndex int) (*shared.ForwardSpec, error) {
	snapshot := published.Snapshot
	hop := snapshot.Hops[hopIndex]
	next := snapshot.Hops[hopIndex+1]
	servers := make(map[int64]*store.Server, len(snapshot.Hops))
	for _, h := range snapshot.Hops {
		srv, err := d.st.ServerByID(ctx, h.ServerID)
		if err != nil {
			return nil, err
		}
		servers[h.ServerID] = srv
	}
	var rc shared.RealizedConfig
	if err := json.Unmarshal(snapshot.ServiceRealized, &rc); err != nil || rc.Port == 0 {
		return nil, fmt.Errorf("restore forward piece: published service realized unavailable")
	}
	external := snapshot.ServiceExternal != nil
	layers := "tcp"
	if !external {
		var svc struct {
			Protocol string `json:"protocol"`
		}
		if json.Unmarshal(snapshot.ServiceConfig, &svc) == nil {
			layers = shared.PortLayers(svc.Protocol)
		}
	}
	portHop := ""
	var svcVirtual struct {
		PortHop string `json:"port_hop"`
	}
	if json.Unmarshal(snapshot.ServiceConfig, &svcVirtual) == nil {
		portHop = svcVirtual.PortHop
	}
	spec := &shared.ForwardSpec{
		Tag: shared.ChainForwardTag(hop.HopID), Port: hop.ForwardPort, Network: layers,
	}
	if hopIndex == 0 && snapshot.EndpointID != 0 {
		spec.LocalOnly = true
	}
	if !spec.LocalOnly {
		srv := servers[hop.ServerID]
		spec.PortCandidates = listenCandidatesOf(srv)
		spec.ListenFamily = listenFamilyOf(store.ResolveServerAddress(srv, hop.Address))
	}
	transport := hop.Transport
	if transport != "hy2" {
		spec.HopPortEnd = shared.ForwardPortHopEnd(spec.Port, portHop)
	}
	exitSrv := servers[snapshot.Hops[len(snapshot.Hops)-1].ServerID]
	if transport == "hy2" {
		dial := &shared.Hy2DialSpec{
			Address: store.ResolveServerAddress(exitSrv, snapshot.Hops[len(snapshot.Hops)-1].Address),
			Port:    publicPortOf(exitSrv, rc.Port), Auth: shared.Hy2UserPassword(snapshot.ServiceUUID),
			SNI: rc.SNI, CertSHA256: rc.CertSHA256, ObfsPassword: rc.ObfsPassword,
			UpMbps: rc.UpMbps, DownMbps: rc.DownMbps, PortHop: rc.PortHop,
		}
		if rc.PortHop != "" {
			if start, _, err := shared.ParsePortHop(rc.PortHop); err == nil {
				dial.Port = publicPortOf(exitSrv, start)
			}
		}
		spec.Hy2Target = dial
		spec.Network = "udp"
	}
	reverse := hop.TunnelUUID != ""
	if hopIndex == len(snapshot.Hops)-2 {
		if external {
			spec.TargetAddress = store.ResolveServerAddress(servers[next.ServerID], next.Address)
			spec.TargetPort = snapshot.ServiceExternal.Port
		} else if reverse {
			spec.TargetAddress = "127.0.0.1"
			spec.TargetPort = rc.Port
			spec.ViaTunnelDomain = shared.TunnelDomain(published.ChainID, hop.HopID)
		} else {
			nextSrv := servers[next.ServerID]
			spec.TargetAddress = store.ResolveServerAddress(nextSrv, next.Address)
			spec.TargetPort = publicPortOf(nextSrv, rc.Port)
			if portHop != "" && transport != "hy2" {
				if start, _, err := shared.ParsePortHop(portHop); err == nil {
					spec.TargetPort = publicPortOf(nextSrv, start)
				}
			}
		}
	} else if reverse {
		spec.TargetAddress = "127.0.0.1"
		spec.TargetPort = next.ForwardPort
		spec.ViaTunnelDomain = shared.TunnelDomain(published.ChainID, hop.HopID)
	} else {
		nextSrv := servers[next.ServerID]
		spec.TargetAddress = store.ResolveServerAddress(nextSrv, next.Address)
		spec.TargetPort = publicPortOf(nextSrv, next.ForwardPort)
	}
	return spec, nil
}

// refreshRollbackStatus 根据 rollback 任务终态刷新失败 revision 快照上的回滚状态，
// 并记录完成/失败事件（失败同时告警）。
func (d *Dispatcher) refreshRollbackStatus(ctx context.Context, revisionID int64) {
	revision, err := d.st.ChainRevisionByID(ctx, revisionID)
	if err != nil {
		return
	}
	state, err := d.st.ChainRollbackByRevision(ctx, revisionID)
	if err != nil || state == nil {
		return
	}
	tasks, err := d.st.RevisionTasks(ctx, revisionID)
	if err != nil {
		return
	}
	total, done := 0, 0
	var failures []string
	for _, task := range tasks {
		if task.Phase != "rollback" {
			continue
		}
		total++
		switch task.Status {
		case store.RevisionTaskAcked:
			done++
		case store.RevisionTaskFailed, store.RevisionTaskAbandoned:
			failures = append(failures, fmt.Sprintf("%s: %s", task.TaskKey, task.Error))
		}
	}
	previousStatus := state.Status
	switch {
	case len(failures) > 0:
		if previousStatus == store.RollbackStatusFailed {
			return
		}
		state.Status = store.RollbackStatusFailed
		state.Error = strings.Join(failures, "; ")
	case total == 0 || done == total:
		if previousStatus == store.RollbackStatusCompleted {
			return
		}
		state.Status = store.RollbackStatusCompleted
		state.Error = ""
	default:
		if previousStatus == store.RollbackStatusInProgress {
			return
		}
		state.Status = store.RollbackStatusInProgress
	}
	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	updated, err := d.st.UpdateChainRollbackState(ctx, revisionID, *state)
	if err != nil {
		log.Printf("dispatch: update rollback state revision %d: %v", revisionID, err)
		return
	}
	if !updated {
		return
	}
	serverID := int64(0)
	if len(revision.Snapshot.Hops) > 0 {
		serverID = revision.Snapshot.Hops[0].ServerID
	}
	switch state.Status {
	case store.RollbackStatusFailed:
		d.recordOperation(logging.OperationEvent{
			Severity: logging.SeverityError, Category: logging.CategoryChain, Action: "chain.lkg_rollback_failed",
			Detail: map[string]any{"chain_id": revision.ChainID, "revision_id": revisionID,
				"target_revision_id": state.TargetRevisionID, "error": state.Error},
		})
		if d.opts.Alerter != nil {
			d.opts.Alerter.Notify(serverID, "chain_rollback_failed", fmt.Sprintf("chain_%d", revision.ChainID),
				fmt.Sprintf("revision %d 回滚到已发布 revision %d 未完成：%s", revisionID, state.TargetRevisionID, state.Error))
		}
	case store.RollbackStatusCompleted:
		d.recordOperation(logging.OperationEvent{
			Severity: logging.SeverityInfo, Category: logging.CategoryChain, Action: "chain.lkg_rollback_completed",
			Detail: map[string]any{"chain_id": revision.ChainID, "revision_id": revisionID,
				"target_revision_id": state.TargetRevisionID, "dirty_pieces": state.DirtyPieces,
				"restored_pieces": state.RestoredPieces},
		})
	}
}

// rollbackEndpointCleanupMaxAttempts 是 cleanup_endpoint 任务失败后的最大重试次数上限
// （按端点历史清理命令数估算，防止永久坏端点无限重试；超限保持 failed 并由 alert 告警）。
var rollbackEndpointCleanupMaxAttempts = 10

// ReconcileChainRollbacks 周期/启动自愈 LKG 回滚：
//   - 已失败且已发布旧 revision 的链缺少 Rollback 状态（提交失败后崩溃窗口）→ 补做回滚；
//   - 已有 Rollback 但补偿任务 pending/queued 悬空/终态结果未回写 → 收敛任务并刷新状态；
//   - CleanupEndpointIDs 缺失清理任务补建，失败 remove/apply 清理任务有界重试；
//   - 回滚目标端点未生效且无在途命令 → 重新 reconcile 旧端点路由。
//
// 持锁期间只做 DB 状态与命令入队（不 Flush/reconcile），释放锁后统一执行副作用。
func (d *Dispatcher) ReconcileChainRollbacks(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic("ReconcileChainRollbacks", recovered)
		}
	}()
	if !d.rollbackReconcileMu.TryLock() {
		return
	}
	defer d.rollbackReconcileMu.Unlock()
	effects := newRollbackEffects()
	err := func() error {
		// 与 failChain 回滚、RetryChain、ForcePublishRevision、EditChainTopology 共享
		// rollbackMu：整个回滚自愈状态/入队阶段持锁，避免补偿任务与新编排交叉反转数据面。
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		chains, err := d.st.ListChains(ctx)
		if err != nil {
			return fmt.Errorf("list chains: %w", err)
		}
		for i := range chains {
			chain := chains[i]
			if chain.PublishedRevisionID == 0 || chain.DesiredRevisionID == 0 ||
				(chain.Status != store.ChainStatusActiveFailed && chain.Status != store.ChainStatusFailed) {
				continue
			}
			desired, err := d.st.DesiredChainRevision(ctx, chain.ID)
			if err != nil || desired.ID == chain.PublishedRevisionID {
				continue
			}
			state, stateErr := d.st.ChainRollbackByRevision(ctx, desired.ID)
			if errors.Is(stateErr, store.ErrNotFound) {
				// 崩溃窗口：链已置失败但尚未落地回滚计划，立即补做（幂等）。
				if err := d.performLKGRegressionLocked(ctx, &chain, chain.Error, effects); err != nil {
					log.Printf("dispatch: recover rollback chain %d revision %d: %v", chain.ID, desired.ID, err)
				}
				continue
			}
			if stateErr != nil {
				log.Printf("dispatch: load rollback state revision %d: %v", desired.ID, stateErr)
				continue
			}
			d.reconcileRollbackTasks(ctx, desired, state, effects)
			d.refreshRollbackStatus(ctx, desired.ID)
			for _, endpointID := range []int64{state.EndpointID, state.ServiceEndpointID} {
				if endpointID == 0 {
					continue
				}
				if ep, err := d.st.SharedEndpointByID(ctx, endpointID); err == nil &&
					ep.Status != store.EndpointStatusActive &&
					!d.pendingEndpointApplyExists(ctx, ep.ServerID, ep.ID) {
					effects.addReconcileEndpoint(ep.ID)
				}
			}
		}
		return nil
	}()
	if err != nil {
		log.Printf("dispatch: reconcile chain rollbacks: %v", err)
	}
	d.applyRollbackEffects(ctx, effects)
}

func hasRollbackCleanupTask(tasks []store.ChainRevisionTask, endpointID int64) bool {
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Action == "cleanup_endpoint" && task.HopID == endpointID {
			return true
		}
	}
	return false
}

func (d *Dispatcher) reconcileRollbackTasks(ctx context.Context, desired *store.ChainRevision, state *store.ChainRollbackState, effects *rollbackEffects) {
	tasks, err := d.st.RevisionTasks(ctx, desired.ID)
	if err != nil {
		log.Printf("dispatch: revision %d rollback tasks: %v", desired.ID, err)
		return
	}
	// 兜底补建失败 revision 新增端点缺失的 rollback cleanup 任务（兼容旧状态/异常窗口）。
	for _, endpointID := range state.CleanupEndpointIDs {
		if endpointID <= 0 || hasRollbackCleanupTask(tasks, endpointID) {
			continue
		}
		ep, epErr := d.st.SharedEndpointByID(ctx, endpointID)
		if errors.Is(epErr, store.ErrNotFound) {
			continue
		}
		if epErr != nil {
			log.Printf("dispatch: revision %d cleanup endpoint %d: %v", desired.ID, endpointID, epErr)
			continue
		}
		key := fmt.Sprintf("rollback/cleanup_endpoint/%d", endpointID)
		taskID, addErr := d.st.AddRevisionTask(ctx, store.ChainRevisionTask{
			RevisionID: desired.ID, TaskKey: key, Phase: "rollback", Action: "cleanup_endpoint",
			Kind: "shared_endpoint", HopID: endpointID, ServerID: ep.ServerID,
		})
		if addErr != nil {
			log.Printf("dispatch: revision %d add cleanup endpoint task %d: %v", desired.ID, endpointID, addErr)
			continue
		}
		tasks = append(tasks, store.ChainRevisionTask{
			ID: taskID, RevisionID: desired.ID, TaskKey: key, Phase: "rollback",
			Action: "cleanup_endpoint", Kind: "shared_endpoint", HopID: endpointID,
			ServerID: ep.ServerID, Status: store.RevisionTaskPending,
		})
	}
	publishedRevisionID := state.TargetRevisionID
	for _, task := range tasks {
		if task.Phase != "rollback" {
			continue
		}
		switch task.Status {
		case store.RevisionTaskPending:
			if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task, effects); err != nil {
				log.Printf("dispatch: revision %d enqueue rollback task %s: %v", desired.ID, task.TaskKey, err)
			}
		case store.RevisionTaskQueued:
			cmd, cmdErr := d.st.CommandByID(ctx, task.CommandID)
			if cmdErr != nil {
				if !errors.Is(cmdErr, store.ErrNotFound) {
					log.Printf("dispatch: rollback task %d command %d: %v", task.ID, task.CommandID, cmdErr)
					continue
				}
				reset, resetErr := d.st.ResetQueuedRevisionTask(ctx, task.ID, task.CommandID)
				if resetErr != nil {
					log.Printf("dispatch: reset rollback task %d: %v", task.ID, resetErr)
					continue
				}
				if reset {
					task.Status = store.RevisionTaskPending
					task.CommandID = 0
					if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task, effects); err != nil {
						log.Printf("dispatch: revision %d re-enqueue rollback task %s: %v", desired.ID, task.TaskKey, err)
					}
				}
				continue
			}
			switch cmd.Status {
			case store.CommandStatusAcked, store.CommandStatusFailed, store.CommandStatusAbandoned:
				d.syncRevisionTaskResult(ctx, cmd.ID)
			}
		case store.RevisionTaskFailed:
			if task.Action != "cleanup_endpoint" {
				continue
			}
			reset, resetErr := d.st.RetryFailedRollbackTask(ctx, task.ID, task.CommandID, rollbackEndpointCleanupMaxAttempts)
			if resetErr != nil {
				log.Printf("dispatch: reset failed cleanup task %d: %v", task.ID, resetErr)
				continue
			}
			if reset {
				task.Status = store.RevisionTaskPending
				task.CommandID = 0
				if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task, effects); err != nil {
					log.Printf("dispatch: revision %d re-enqueue cleanup endpoint task %s: %v", desired.ID, task.TaskKey, err)
				}
			}
		}
	}
}
