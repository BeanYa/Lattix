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
//   - 共享入口 staged 路由回滚到旧端点，清除 staged 标志并复位 entry 任务；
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
	d.rollbackMu.Lock()
	defer d.rollbackMu.Unlock()
	chain, err := d.st.ChainByID(ctx, chainID)
	if err != nil {
		return err
	}
	return d.performLKGRegressionLocked(ctx, chain, reason)
}

func (d *Dispatcher) performLKGRegression(ctx context.Context, chain *store.Chain, reason string) error {
	d.rollbackMu.Lock()
	defer d.rollbackMu.Unlock()
	return d.performLKGRegressionLocked(ctx, chain, reason)
}

func (d *Dispatcher) performLKGRegressionLocked(ctx context.Context, chain *store.Chain, reason string) error {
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
		return d.enqueuePendingRollbackTasks(ctx, desired, published.ID)
	} else if stateErr != nil && !errors.Is(stateErr, store.ErrNotFound) {
		return stateErr
	}

	applied, entryApplied, err := d.appliedRevisionPieces(ctx, desired)
	if err != nil {
		return err
	}
	oldRefs := revisionPieceRefs(published.Snapshot)
	var dirtyKeys, restoreKeys, resetKeys []string
	for key, ref := range applied {
		resetKeys = append(resetKeys, key)
		if _, exists := oldRefs[key]; exists {
			restoreKeys = append(restoreKeys, key)
		} else {
			dirtyKeys = append(dirtyKeys, key)
			_ = ref
		}
	}
	sort.Strings(dirtyKeys)
	sort.Strings(restoreKeys)
	sort.Strings(resetKeys)

	endpointTouched := entryApplied || desired.Snapshot.EntryEndpointStaged || desired.Snapshot.AwaitEntryEndpoint
	if len(dirtyKeys) == 0 && len(restoreKeys) == 0 && !endpointTouched {
		// 失败发生在首个 piece 下发前：数据面未产生混合态，仅记录 noop 回滚状态。
		state := store.ChainRollbackState{
			Status:           store.RollbackStatusCompleted,
			TargetRevisionID: published.ID,
			Reason:           reason,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339),
		}
		return d.st.PrepareChainRollback(ctx, desired.ID, state, nil, nil, false)
	}

	var rollbackTasks []store.ChainRevisionTask
	for _, key := range dirtyKeys {
		ref := applied[key]
		rollbackTasks = append(rollbackTasks, store.ChainRevisionTask{
			TaskKey: "rollback/remove/" + key, Phase: "rollback", Action: "remove",
			Kind: ref.Kind, HopID: ref.PieceID, ServerID: ref.ServerID,
		})
	}
	for _, key := range restoreKeys {
		ref := oldRefs[key]
		rollbackTasks = append(rollbackTasks, store.ChainRevisionTask{
			TaskKey: "rollback/restore/" + key, Phase: "rollback", Action: "restore",
			Kind: ref.Kind, HopID: ref.PieceID, ServerID: ref.ServerID,
		})
	}
	endpointID := int64(0)
	if endpointTouched {
		endpointID = published.Snapshot.EndpointID
	}
	state := store.ChainRollbackState{
		Status:           store.RollbackStatusInProgress,
		TargetRevisionID: published.ID,
		Reason:           reason,
		DirtyPieces:      dirtyKeys,
		RestoredPieces:   restoreKeys,
		ResetPieces:      resetKeys,
		EndpointID:       endpointID,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339),
	}
	if err := d.st.PrepareChainRollback(ctx, desired.ID, state, rollbackTasks, resetKeys, endpointTouched); err != nil {
		return err
	}
	// 共享入口 staged 路由回滚：失败 revision 已不参与 staged 集合，按已发布快照
	// 重新 reconcile 旧端点，把端点路由恢复为 LKG。
	if endpointTouched && endpointID != 0 {
		if err := d.ReconcileSharedEndpoint(ctx, endpointID); err != nil {
			log.Printf("dispatch: chain %d rollback reconcile published endpoint %d: %v", chain.ID, endpointID, err)
		}
	}
	reloaded, err := d.st.ChainRevisionByID(ctx, desired.ID)
	if err != nil {
		return err
	}
	if err := d.enqueuePendingRollbackTasks(ctx, reloaded, published.ID); err != nil {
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
func (d *Dispatcher) enqueuePendingRollbackTasks(ctx context.Context, desired *store.ChainRevision, publishedRevisionID int64) error {
	tasks, err := d.st.RevisionTasks(ctx, desired.ID)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.Phase != "rollback" || task.Status != store.RevisionTaskPending {
			continue
		}
		if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task); err != nil {
			log.Printf("dispatch: revision %d enqueue rollback task %s: %v", desired.ID, task.TaskKey, err)
		}
	}
	d.refreshRollbackStatus(ctx, desired.ID)
	return nil
}

func (d *Dispatcher) enqueueRollbackTask(ctx context.Context, failedRevisionID, publishedRevisionID int64, task store.ChainRevisionTask) error {
	if task.Status != store.RevisionTaskPending {
		return nil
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
			_, err = d.enqueueRevisionTask(ctx, task.ServerID, shared.TypeRemoveNode,
				shared.RemoveNodePayload{NodeID: task.HopID}, failedRevisionID, task.TaskKey)
		} else {
			_, err = d.enqueueRevisionTask(ctx, task.ServerID, shared.TypeRemoveChainHop,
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
		_, err = d.enqueueRevisionTask(ctx, task.ServerID, spec.Type, spec.Data, failedRevisionID, task.TaskKey)
	default:
		err = fmt.Errorf("unknown rollback action %q", task.Action)
	}
	if err != nil {
		return err
	}
	return nil
}

// restoreSpecForPublishedPiece 返回旧 published_revision 某 piece 的恢复载荷：
// 优先复用旧 revision 已 acked 的原始命令载荷（精确保真），旧命令已过保留期/缺失时
// 由旧快照重新构造等价载荷。
func (d *Dispatcher) restoreSpecForPublishedPiece(ctx context.Context, publishedRevisionID int64, ref pieceRef) (restoreCommandSpec, error) {
	published, err := d.st.ChainRevisionByID(ctx, publishedRevisionID)
	if err != nil {
		return restoreCommandSpec{}, err
	}
	if tasks, err := d.st.RevisionTasks(ctx, published.ID); err == nil {
		for _, task := range tasks {
			if task.Phase != "apply" || task.TaskKey != ref.Key || task.CommandID == 0 {
				continue
			}
			cmd, cmdErr := d.st.CommandByID(ctx, task.CommandID)
			if cmdErr == nil && cmd.Status == store.CommandStatusAcked {
				return restoreCommandSpec{Type: cmd.Type, Data: cmd.Data}, nil
			}
		}
	}
	if ref.Kind == RevisionPieceService {
		if cmds, err := d.st.CommandsByType(ctx, shared.TypeApplyNode); err == nil {
			for i := len(cmds) - 1; i >= 0; i-- {
				cmd := cmds[i]
				if cmd.Status != store.CommandStatusAcked {
					continue
				}
				var payload shared.ApplyNodePayload
				if json.Unmarshal(cmd.Data, &payload) == nil && payload.RevisionID == published.ID && payload.NodeID == ref.PieceID {
					return restoreCommandSpec{Type: cmd.Type, Data: cmd.Data}, nil
				}
			}
		}
	} else {
		if cmds, err := d.st.CommandsByType(ctx, shared.TypeApplyChainHop); err == nil {
			for i := len(cmds) - 1; i >= 0; i-- {
				cmd := cmds[i]
				if cmd.Status != store.CommandStatusAcked {
					continue
				}
				var payload shared.ApplyChainHopPayload
				if json.Unmarshal(cmd.Data, &payload) == nil && payload.RevisionID == published.ID &&
					payload.HopID == ref.PieceID && payload.Kind == ref.Kind {
					return restoreCommandSpec{Type: cmd.Type, Data: cmd.Data}, nil
				}
			}
		}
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
		uuids, err := d.st.CatalogNodeUserUUIDs(ctx, ref.PieceID, time.Now())
		if err != nil {
			return restoreCommandSpec{}, err
		}
		payload := shared.ApplyNodePayload{
			RevisionID: published.ID, NodeID: ref.PieceID, Config: vc, UserUUIDs: uuids,
			DestCandidates: d.opts.DestCandidates,
		}
		if len(snapshot.Hops) > 0 {
			exitHop := snapshot.Hops[len(snapshot.Hops)-1]
			if srv, err := d.st.ServerByID(ctx, exitHop.ServerID); err == nil {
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
		spec := &shared.PortalSpec{
			Tag: shared.ChainPortalTag(hop.HopID), TunnelDomain: shared.TunnelDomain(published.ChainID, hop.HopID),
			PortCandidates: listenCandidatesOf(srv), TunnelUUID: hop.TunnelUUID,
			ShortID: tunnelShortID(hop.TunnelUUID), Dest: d.portalDest(),
			ServerNames:  []string{destHost(d.portalDest())},
			ListenFamily: listenFamilyOf(store.ResolveServerAddress(srv, hop.Address)),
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
		serverName := up.PortalServerName
		if serverName == "" {
			serverName = destHost(d.portalDest())
		}
		spec := &shared.BridgeSpec{
			TunnelDomain:  shared.TunnelDomain(published.ChainID, up.HopID),
			PortalAddress: store.ResolveServerAddress(upSrv, up.Address),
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

// ReconcileChainRollbacks 周期/启动自愈 LKG 回滚：
//   - 已失败且已发布旧 revision 的链缺少 Rollback 状态（提交失败后崩溃窗口）→ 补做回滚；
//   - 已有 Rollback 但补偿任务 pending/queued 悬空/终态结果未回写 → 收敛任务并刷新状态；
//   - 回滚目标端点未生效且无在途命令 → 重新 reconcile 旧端点路由。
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
	chains, err := d.st.ListChains(ctx)
	if err != nil {
		log.Printf("dispatch: reconcile chain rollbacks: list chains: %v", err)
		return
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
			if err := d.performLKGRegression(ctx, &chain, chain.Error); err != nil {
				log.Printf("dispatch: recover rollback chain %d revision %d: %v", chain.ID, desired.ID, err)
			}
			continue
		}
		if stateErr != nil {
			log.Printf("dispatch: load rollback state revision %d: %v", desired.ID, stateErr)
			continue
		}
		d.reconcileRollbackTasks(ctx, desired, state.TargetRevisionID)
		d.refreshRollbackStatus(ctx, desired.ID)
		if state.EndpointID != 0 {
			if ep, err := d.st.SharedEndpointByID(ctx, state.EndpointID); err == nil &&
				ep.Status != store.EndpointStatusActive &&
				!d.pendingEndpointApplyExists(ctx, ep.ServerID, ep.ID) {
				if err := d.ReconcileSharedEndpoint(ctx, ep.ID); err != nil {
					log.Printf("dispatch: reconcile rollback endpoint %d: %v", ep.ID, err)
				}
			}
		}
	}
}

func (d *Dispatcher) reconcileRollbackTasks(ctx context.Context, desired *store.ChainRevision, publishedRevisionID int64) {
	tasks, err := d.st.RevisionTasks(ctx, desired.ID)
	if err != nil {
		log.Printf("dispatch: revision %d rollback tasks: %v", desired.ID, err)
		return
	}
	for _, task := range tasks {
		if task.Phase != "rollback" {
			continue
		}
		switch task.Status {
		case store.RevisionTaskPending:
			if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task); err != nil {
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
					if err := d.enqueueRollbackTask(ctx, desired.ID, publishedRevisionID, task); err != nil {
						log.Printf("dispatch: revision %d re-enqueue rollback task %s: %v", desired.ID, task.TaskKey, err)
					}
				}
				continue
			}
			switch cmd.Status {
			case store.CommandStatusAcked, store.CommandStatusFailed, store.CommandStatusAbandoned:
				d.syncRevisionTaskResult(ctx, cmd.ID)
			}
		}
	}
}
