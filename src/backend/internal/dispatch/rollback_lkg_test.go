package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func latestPendingCommand(t *testing.T, st *store.Store, serverID int64, typ string) store.Command {
	t.Helper()
	cmds, err := st.CommandsByType(context.Background(), typ)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(cmds) - 1; i >= 0; i-- {
		c := cmds[i]
		if c.ServerID == serverID && (c.Status == store.CommandStatusQueued || c.Status == store.CommandStatusSent) {
			return c
		}
	}
	t.Fatalf("server %d 无待执行 %s 命令", serverID, typ)
	return store.Command{}
}

func respondPendingCommand(t *testing.T, st *store.Store, d *Dispatcher, serverID int64, typ string, code, message string, payload shared.ApplyResultPayload) store.Command {
	t.Helper()
	cmd := latestPendingCommand(t, st, serverID, typ)
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	d.HandleMessage(serverID, shared.Envelope{
		Kind: shared.KindResponse, Type: cmd.Type, RequestID: cmd.RequestID,
		TraceID: cmd.TraceID, Code: code, Message: message, Data: data,
	})
	return cmd
}

type threeHopFixture struct {
	st         *store.Store
	d          *Dispatcher
	req        *fakeRequester
	chainID    int64
	nodeID     int64
	oldRev     *store.ChainRevision
	oldService []byte
	serverA    int64
	serverB    int64
	serverC    int64
	hopA       int64
	hopB       int64
	hopC       int64
	publishN   *int
}

// newThreeHopFixture 部署一条 3 跳直连链（A entry → B middle → C exit）并完成发布，
// 作为 LKG 基线 revision。
func newThreeHopFixture(t *testing.T) *threeHopFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/lkg.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	mkServer := func(alias, addr, token string) int64 {
		id, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: alias, Address: addr, BootstrapToken: token,
			MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	serverA := mkServer("A", "a.example.com", "tok-a")
	serverB := mkServer("B", "b.example.com", "tok-b")
	serverC := mkServer("C", "c.example.com", "tok-c")
	oldVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)}
	oldConfig, _ := json.Marshal(oldVC)
	deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
		Name: "three-hop", ServiceServerID: serverC, ServiceProtocol: shared.ProtocolVLESS,
		ServiceConfig: oldConfig, ServiceUUID: "svc-three", TrafficMultiplierMilli: 1000,
		Hops: []store.InitialChainHop{
			{ServerID: serverA, Role: store.HopRoleEntry, Transport: "direct", ForwardPort: 18443},
			{ServerID: serverB, Role: store.HopRoleMiddle, Transport: "direct"},
			{ServerID: serverC, Role: store.HopRoleExit, Transport: "direct"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(deployment.Hops) != 3 {
		t.Fatalf("deployment hops = %d", len(deployment.Hops))
	}
	req := &fakeRequester{online: map[int64]bool{serverA: true, serverB: true, serverC: true}}
	publishN := 0
	d := New(st, req, Options{DestCandidates: []string{"dl.google.com:443"}}, Events{
		OnChainPublished: func(context.Context, int64) error { publishN++; return nil },
	})
	// 阶段 1：出口业务 apply_node。
	if err := d.StartChain(ctx, deployment.ChainID); err != nil {
		t.Fatal(err)
	}
	respondPendingCommand(t, st, d, serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: deployment.NodeID, RealizedConfig: &shared.RealizedConfig{Port: 4433},
	})
	// 阶段 4：middle forward（hop2）→ entry forward（hop1）。
	respondPendingCommand(t, st, d, serverB, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: deployment.Hops[1].HopID, Kind: shared.HopKindForward,
		RealizedConfig: &shared.RealizedConfig{Port: 2443},
	})
	respondPendingCommand(t, st, d, serverA, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: deployment.Hops[0].HopID, Kind: shared.HopKindForward,
		RealizedConfig: &shared.RealizedConfig{Port: 18443},
	})
	chain, err := st.ChainByID(ctx, deployment.ChainID)
	if err != nil || chain.Status != store.ChainStatusActive || chain.PublishedRevisionID != deployment.RevisionID {
		t.Fatalf("baseline chain = %+v, %v", chain, err)
	}
	oldRev, err := st.PublishedChainRevision(ctx, deployment.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	// 保存旧 service apply_node 原始载荷，用于断言回滚恢复命令精确保真。
	oldTasks, err := st.RevisionTasks(ctx, oldRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	var oldService []byte
	for _, task := range oldTasks {
		if task.TaskKey == fmt.Sprintf("service/%d", deployment.NodeID) {
			cmd, err := st.CommandByID(ctx, task.CommandID)
			if err != nil {
				t.Fatal(err)
			}
			oldService = append([]byte(nil), cmd.Data...)
		}
	}
	if len(oldService) == 0 {
		t.Fatal("baseline service command payload missing")
	}
	// 基线发布副作用已同步完成：outbox 不残留 pending。
	if pending, err := st.PublishOutboxPending(ctx, 100); err != nil || len(pending) != 0 {
		t.Fatalf("baseline outbox pending = %+v, %v", pending, err)
	}
	return &threeHopFixture{
		st: st, d: d, req: req, chainID: deployment.ChainID, nodeID: deployment.NodeID,
		oldRev: oldRev, oldService: oldService,
		serverA: serverA, serverB: serverB, serverC: serverC,
		hopA: deployment.Hops[0].HopID, hopB: deployment.Hops[1].HopID, hopC: deployment.Hops[2].HopID,
		publishN: &publishN,
	}
}

func revisionTopologyForTest(revisionID int64, snapshot store.ChainRevisionSnapshot) RevisionTopology {
	hops := make([]RevisionHopSpec, 0, len(snapshot.Hops))
	var svc struct {
		Protocol string `json:"protocol"`
	}
	_ = json.Unmarshal(snapshot.ServiceConfig, &svc)
	forwardLayers := shared.PortLayers(svc.Protocol)
	for index, hop := range snapshot.Hops {
		settings, _ := json.Marshal(map[string]any{
			"tunnel_uuid":    hop.TunnelUUID,
			"local_only":     index == 0 && snapshot.EndpointID != 0,
			"address":        hop.Address,
			"forward_layers": forwardLayers,
		})
		hops = append(hops, RevisionHopSpec{
			HopID: hop.HopID, ServerID: hop.ServerID, Transport: hop.Transport,
			ListenPort: hop.ForwardPort, Settings: settings,
		})
	}
	return RevisionTopology{
		RevisionID: revisionID, ServiceID: snapshot.ServiceNodeID, Service: snapshot.ServiceConfig,
		Hops: hops, ServiceEndpointID: snapshot.ServiceEndpointID,
		DirectShared: snapshot.EndpointID != 0 && len(snapshot.Hops) == 1,
		External:     snapshot.ServiceExternal,
	}
}

// TestThreeHopChainPartialFailureRollsBackToLKG 覆盖 Phase 3A 核心场景：
// 3 跳链升级新 revision，第 1 个 piece（新 service）与第 2 个 piece（mid portal）
// 成功下发，第 3 个 piece（exit bridge）失败 → 自动回滚到 LKG：
//   - 新 revision 已下发但不属于旧 published_revision 的脏 portal 加入清理任务；
//   - 被覆盖的旧 service piece 重新下发旧配置恢复；
//   - 订阅仍指向旧 published_revision（未发布新 revision）；
//   - 回滚状态/任务持久化、重复触发幂等；RetryChain 正确复位并重发被回滚 piece。
func TestThreeHopChainPartialFailureRollsBackToLKG(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	st, d := f.st, f.d
	chain, err := st.ChainByID(ctx, f.chainID)
	if err != nil {
		t.Fatal(err)
	}
	// 构造升级 revision：出口服务配置变化 + mid→exit 改反向隧道，新增 portal/bridge。
	newPort := 5443
	newVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Port: newPort, Template: json.RawMessage(`{"network":"ws"}`)}
	newConfig, _ := json.Marshal(newVC)
	desired := f.oldRev.Snapshot
	desired.Name = "three-hop-v2"
	desired.ServiceConfig = newConfig
	desired.ServiceRealized = nil
	desired.ApplyKeys = nil
	desired.Hops = append([]store.ChainRevisionHop(nil), f.oldRev.Snapshot.Hops...)
	desired.Hops[1].Transport = "reverse"
	desired.Hops[1].TunnelUUID = "tun-bc"
	plan, err := PlanRevision(
		revisionTopologyForTest(1, f.oldRev.Snapshot),
		revisionTopologyForTest(2, desired),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Apply) < 3 {
		t.Fatalf("expected multiple apply pieces, got %+v", plan.Apply)
	}
	edit := &store.RevisionEdit{ExpectedDesiredID: chain.DesiredRevisionID, ExpectedPublishedID: chain.PublishedRevisionID}
	for _, piece := range plan.Apply {
		desired.ApplyKeys = append(desired.ApplyKeys, piece.Key)
		edit.Tasks = append(edit.Tasks, store.ChainRevisionTask{
			TaskKey: piece.Key, Phase: "apply", Action: "apply",
			Kind: piece.Kind, HopID: piece.HopID, ServerID: piece.ServerID,
		})
	}
	// 确认新 revision 需要下发 service + portal + bridge；服务配置变化。
	hasService, hasPortal, hasBridge := false, false, false
	for _, piece := range plan.Apply {
		switch piece.Key {
		case fmt.Sprintf("service/%d", f.nodeID):
			hasService = true
		case fmt.Sprintf("portal/%d", f.hopB):
			hasPortal = true
		case fmt.Sprintf("bridge/%d", f.hopC):
			hasBridge = true
		}
	}
	if !hasService || !hasPortal || !hasBridge {
		t.Fatalf("plan apply missing pieces: service=%v portal=%v bridge=%v (%+v)", hasService, hasPortal, hasBridge, plan.Apply)
	}
	newRev := &store.ChainRevision{ChainID: f.chainID, Snapshot: desired, Edit: edit}
	if err := d.EditChainTopology(ctx, newRev, shared.ProtocolVLESS, &newPort, true); err != nil {
		t.Fatal(err)
	}
	if err := d.StartChain(ctx, f.chainID); err != nil {
		t.Fatal(err)
	}
	// 第 1 个 piece：新 service apply_node 成功。
	respondPendingCommand(t, st, d, f.serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: newPort},
	})
	// 第 2 个 piece：mid portal 成功。
	respondPendingCommand(t, st, d, f.serverB, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: f.hopB, Kind: shared.HopKindPortal,
		RealizedConfig: &shared.RealizedConfig{Port: 31000, PublicKey: "pk-new", ServerName: "portal-new"},
	})
	// 第 3 个 piece：exit bridge 失败 → 触发自动 LKG 回滚。
	bridgeCmd := latestPendingCommand(t, st, f.serverC, shared.TypeApplyChainHop)
	var bridgePayload shared.ApplyChainHopPayload
	if err := json.Unmarshal(bridgeCmd.Data, &bridgePayload); err != nil || bridgePayload.Kind != shared.HopKindBridge {
		t.Fatalf("expected bridge command, got %+v (%v)", bridgePayload, err)
	}
	respondPendingCommand(t, st, d, f.serverC, shared.TypeApplyChainHop, shared.CodeInternalError, "bridge exploded", shared.ApplyResultPayload{
		HopID: f.hopC, Kind: shared.HopKindBridge,
	})

	chain, _ = st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusActiveFailed {
		t.Fatalf("chain status after failure = %s, want active_failed", chain.Status)
	}
	if chain.PublishedRevisionID != f.oldRev.ID || chain.DesiredRevisionID != newRev.ID {
		t.Fatalf("chain revisions after rollback: published=%d desired=%d (want %d/%d)",
			chain.PublishedRevisionID, chain.DesiredRevisionID, f.oldRev.ID, newRev.ID)
	}
	published, err := st.PublishedChainRevision(ctx, f.chainID)
	if err != nil || published.ID != f.oldRev.ID {
		t.Fatalf("published revision = %+v, %v（必须保持 LKG）", published, err)
	}
	if *f.publishN != 1 {
		t.Fatalf("new revision must not publish on failure: publish callbacks = %d", *f.publishN)
	}
	state, err := st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.TargetRevisionID != f.oldRev.ID || state.Reason == "" {
		t.Fatalf("rollback state = %+v", state)
	}
	wantDirty := fmt.Sprintf("portal/%d", f.hopB)
	wantRestore := fmt.Sprintf("service/%d", f.nodeID)
	if len(state.DirtyPieces) != 1 || state.DirtyPieces[0] != wantDirty {
		t.Fatalf("rollback dirty pieces = %v, want [%s]", state.DirtyPieces, wantDirty)
	}
	if len(state.RestoredPieces) != 1 || state.RestoredPieces[0] != wantRestore {
		t.Fatalf("rollback restored pieces = %v, want [%s]", state.RestoredPieces, wantRestore)
	}
	if state.Status != store.RollbackStatusInProgress {
		t.Fatalf("rollback initial status = %s, want in_progress", state.Status)
	}
	// 已下发的新 revision apply 任务复位 pending，确保 RetryChain 重新下发。
	tasks, err := st.RevisionTasks(ctx, newRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	rollbackTaskCount := 0
	applyReset := map[string]bool{}
	for _, task := range tasks {
		if task.Phase == "rollback" {
			rollbackTaskCount++
			if task.Status != store.RevisionTaskQueued || task.CommandID == 0 {
				t.Fatalf("rollback task not queued/linked: %+v", task)
			}
			continue
		}
		if task.Phase == "apply" && task.Status == store.RevisionTaskPending && task.CommandID == 0 {
			applyReset[task.TaskKey] = true
		}
	}
	if rollbackTaskCount != 2 {
		t.Fatalf("rollback tasks = %d, want 2 (remove dirty + restore old)", rollbackTaskCount)
	}
	if !applyReset[wantDirty] || !applyReset[wantRestore] {
		t.Fatalf("rolled-back apply tasks not reset: %+v", applyReset)
	}
	// 脏 portal 入队清理；旧 service 用旧 revision 原始载荷恢复。
	removeCmd := latestPendingCommand(t, st, f.serverB, shared.TypeRemoveChainHop)
	var removePayload shared.RemoveChainHopPayload
	if err := json.Unmarshal(removeCmd.Data, &removePayload); err != nil {
		t.Fatal(err)
	}
	if removePayload.HopID != f.hopB || removePayload.Kind != shared.HopKindPortal {
		t.Fatalf("dirty cleanup payload = %+v", removePayload)
	}
	restoreCmd := latestPendingCommand(t, st, f.serverC, shared.TypeApplyNode)
	var restorePayload shared.ApplyNodePayload
	if err := json.Unmarshal(restoreCmd.Data, &restorePayload); err != nil {
		t.Fatal(err)
	}
	if restorePayload.NodeID != f.nodeID || restorePayload.Config.Port != 4433 {
		t.Fatalf("restore service payload = %+v（必须恢复旧配置并固定旧 realized 端口 4433）", restorePayload)
	}
	if bytes.Equal(restoreCmd.Data, f.oldService) {
		t.Fatalf("restore payload must be rebuilt from published snapshot, not copied from stale command: %s", restoreCmd.Data)
	}
	// 受影响节点/跳 realized 状态复位：node 置 failed 供 RetryChain 重新 apply；
	// 新 revision 已写回的 portal 回执字段清零，避免重试跳过 portal。
	node, err := st.NodeByID(ctx, f.nodeID)
	if err != nil || node.Status != store.NodeStatusFailed {
		t.Fatalf("node after rollback = %+v, %v", node, err)
	}
	hopB, err := st.ChainHopByID(ctx, f.hopB)
	if err != nil || hopB.PortalPort != 0 || hopB.PortalPublicKey != "" {
		t.Fatalf("hopB portal realized not reset: %+v, %v", hopB, err)
	}
	// 确认回滚补偿命令：回执只收敛回滚任务，不得改写当前节点/拓扑状态。
	rollbackCmdCount := countPhase3ACommands(t, st)
	respondPendingCommand(t, st, d, f.serverB, shared.TypeRemoveChainHop, shared.CodeOK, "", shared.ApplyResultPayload{})
	respondPendingCommand(t, st, d, f.serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: 4433},
	})
	state, err = st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback state after ack = %+v, %v", state, err)
	}
	chain, _ = st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusActiveFailed || chain.PublishedRevisionID != f.oldRev.ID {
		t.Fatalf("chain mutated by rollback receipts: %+v", chain)
	}
	if *f.publishN != 1 {
		t.Fatalf("rollback receipts triggered publish callback: %d", *f.publishN)
	}
	if node, _ := st.NodeByID(ctx, f.nodeID); node.Status != store.NodeStatusFailed {
		t.Fatalf("rollback restore receipt mutated node status: %+v", node)
	}
	// 幂等：重复 failChain / 周期自愈不重复入队补偿命令，也不生成新任务。
	hopC, err := st.ChainHopByID(ctx, f.hopC)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.rollbackPublishedChain(ctx, f.chainID, "duplicate failure"); err != nil {
		t.Fatal(err)
	}
	d.ReconcileChainRollbacks(ctx)
	if got := countPhase3ACommands(t, st); got != rollbackCmdCount {
		t.Fatalf("idempotent rollback duplicated commands: %d -> %d", rollbackCmdCount, got)
	}
	_ = hopC
	// RetryChain：清空回滚状态并重新编排；被回滚/失败的 apply 任务复位重发。
	if err := d.RetryChain(ctx, f.chainID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChainRollbackByRevision(ctx, newRev.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retry did not clear rollback state: %v", err)
	}
	chain, _ = st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusApplying {
		t.Fatalf("chain status after retry = %s", chain.Status)
	}
	retryService := latestPendingCommand(t, st, f.serverC, shared.TypeApplyNode)
	var retryPayload shared.ApplyNodePayload
	if err := json.Unmarshal(retryService.Data, &retryPayload); err != nil {
		t.Fatal(err)
	}
	if retryPayload.RevisionID != newRev.ID || retryPayload.Config.Port != newPort {
		t.Fatalf("retry did not re-apply rolled-back service piece: %+v", retryPayload)
	}
	// 重试后 service 成功 → portal 重新下发（证明 portal 字段清理与任务复位生效）。
	respondPendingCommand(t, st, d, f.serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: newPort},
	})
	portalCmd := latestPendingCommand(t, st, f.serverB, shared.TypeApplyChainHop)
	var portalPayload shared.ApplyChainHopPayload
	if err := json.Unmarshal(portalCmd.Data, &portalPayload); err != nil || portalPayload.Kind != shared.HopKindPortal {
		t.Fatalf("retry did not re-apply rolled-back portal piece: %+v (%v)", portalPayload, err)
	}
}

func countPhase3ACommands(t *testing.T, st *store.Store) int {
	t.Helper()
	total := 0
	for _, typ := range []string{
		shared.TypeApplyNode, shared.TypeApplyChainHop, shared.TypeRemoveNode, shared.TypeRemoveChainHop,
		shared.TypeApplySharedEndpoint, shared.TypeRemoveSharedEndpoint,
	} {
		cmds, err := st.CommandsByType(context.Background(), typ)
		if err != nil {
			t.Fatal(err)
		}
		total += len(cmds)
	}
	return total
}

// TestSharedEntryEndpointFailureRollsBackAndRestoresLKG 覆盖入口共享端点部分下发失败：
// 已发布链模板同步切到新入口端点，新端点 apply 失败 → 自动把旧已发布端点路由恢复为
// LKG（重新 reconcile 旧端点），新 revision 不发布；RetryChain 重新下发新端点。
func TestSharedEntryEndpointFailureRollsBackAndRestoresLKG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/endpoint-lkg.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "entry", Address: "entry.example.com", BootstrapToken: "tok-entry",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldConfig := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	oldEndpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile-old", oldConfig)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := st.CreateInitialChainDeployment(ctx, store.InitialChainDeployment{
		Name: "entry-chain", ServiceServerID: serverID, ServiceProtocol: shared.ProtocolVLESS,
		ServiceConfig: oldConfig, EndpointID: oldEndpoint.ID, ServiceUUID: "svc-entry",
		TrafficMultiplierMilli: 1000,
		Hops:                   []store.InitialChainHop{{ServerID: serverID, Role: store.HopRoleExit, Transport: "direct"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	if err := d.StartChain(ctx, deployment.ChainID); err != nil {
		t.Fatal(err)
	}
	// 发布后 reconcile 旧端点，回执确认后链 active。
	respondPendingCommand(t, st, d, serverID, shared.TypeApplySharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{
		EndpointID: oldEndpoint.ID, RealizedConfig: &shared.RealizedConfig{Port: 443},
	})
	chain, err := st.ChainByID(ctx, deployment.ChainID)
	if err != nil || chain.Status != store.ChainStatusActive {
		t.Fatalf("baseline chain = %+v, %v", chain, err)
	}
	oldRev, err := st.PublishedChainRevision(ctx, deployment.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	// 新入口端点 + 模板同步语义（AwaitEntryEndpoint=true，仅通过 entry_endpoint task 发布）。
	newConfig := json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`)
	newEndpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 8443, "profile-new", newConfig)
	if err != nil {
		t.Fatal(err)
	}
	desired := oldRev.Snapshot
	desired.EndpointID = newEndpoint.ID
	desired.AwaitEntryEndpoint = true
	desired.EntryEndpointStaged = false
	desired.ApplyKeys = nil
	edit := &store.RevisionEdit{ExpectedDesiredID: chain.DesiredRevisionID, ExpectedPublishedID: chain.PublishedRevisionID}
	edit.Tasks = append(edit.Tasks, store.ChainRevisionTask{
		TaskKey: store.RevisionPieceEntry, Phase: "apply", Action: "apply",
		Kind: store.RevisionPieceEntry, HopID: deployment.Hops[0].HopID, ServerID: serverID,
	})
	newRev := &store.ChainRevision{ChainID: deployment.ChainID, Snapshot: desired, Edit: edit}
	if err := d.EditChainTopology(ctx, newRev, shared.ProtocolVLESS, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := d.StartChain(ctx, deployment.ChainID); err != nil {
		t.Fatal(err)
	}
	// 新端点 apply 失败 → 触发回滚。
	newEndpointCmd := latestPendingCommand(t, st, serverID, shared.TypeApplySharedEndpoint)
	var newPayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(newEndpointCmd.Data, &newPayload); err != nil || newPayload.EndpointID != newEndpoint.ID {
		t.Fatalf("expected new endpoint apply, got %+v (%v)", newPayload, err)
	}
	respondPendingCommand(t, st, d, serverID, shared.TypeApplySharedEndpoint, shared.CodeInternalError, "entry bind failed", shared.ApplyResultPayload{
		EndpointID: newEndpoint.ID,
	})
	chain, _ = st.ChainByID(ctx, deployment.ChainID)
	if chain.Status != store.ChainStatusActiveFailed || chain.PublishedRevisionID != oldRev.ID {
		t.Fatalf("chain after endpoint failure = %+v", chain)
	}
	state, err := st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.TargetRevisionID != oldRev.ID || state.EndpointID != oldEndpoint.ID ||
		state.Status != store.RollbackStatusInProgress ||
		len(state.CleanupEndpointIDs) != 1 || state.CleanupEndpointIDs[0] != newEndpoint.ID {
		t.Fatalf("endpoint rollback state = %+v, %v", state, err)
	}
	// cleanup_endpoint 任务不得提前 ack：remove 命令与 rollback task 关联，需等待真实回执。
	removeCmd := latestPendingCommand(t, st, serverID, shared.TypeRemoveSharedEndpoint)
	cleanupTask, err := st.RevisionTaskByCommandID(ctx, removeCmd.ID)
	if err != nil || cleanupTask.Phase != "rollback" || cleanupTask.Action != "cleanup_endpoint" ||
		cleanupTask.Status != store.RevisionTaskQueued {
		t.Fatalf("cleanup endpoint task not tracking remove command: task=%+v err=%v", cleanupTask, err)
	}
	respondPendingCommand(t, st, d, serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	state, err = st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("endpoint rollback state after remove ack = %+v, %v", state, err)
	}
	// 旧已发布端点被重新 reconcile（恢复 LKG 路由），且不发布新 revision。
	oldEndpointAfter, err := st.SharedEndpointByID(ctx, oldEndpoint.ID)
	if err != nil || oldEndpointAfter.Status != store.EndpointStatusApplying {
		t.Fatalf("old endpoint after rollback = %+v, %v", oldEndpointAfter, err)
	}
	restoreCmd := latestPendingCommand(t, st, serverID, shared.TypeApplySharedEndpoint)
	var restorePayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(restoreCmd.Data, &restorePayload); err != nil || restorePayload.EndpointID != oldEndpoint.ID {
		t.Fatalf("expected old endpoint restore apply, got %+v (%v)", restorePayload, err)
	}
	// 失败 revision 新增且无其他引用的端点下线清理：保留 failed 状态/错误（不覆盖失败
	// 原因）并入队 remove_shared_endpoint；保留行供 RetryChain 重新下发；失败 revision
	// 不再参与 staged 路由集合。
	newEndpointAfter, err := st.SharedEndpointByID(ctx, newEndpoint.ID)
	if err != nil || newEndpointAfter.Status != store.EndpointStatusFailed || newEndpointAfter.Error != "entry bind failed" ||
		len(newEndpointAfter.RealizedConfig) != 0 {
		t.Fatalf("new endpoint after rollback = %+v, %v", newEndpointAfter, err)
	}
	removeCmds, err := st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removeCmds) != 1 {
		t.Fatalf("cleanup remove_shared_endpoint commands = %+v, %v", removeCmds, err)
	}
	var removePayload shared.RemoveSharedEndpointPayload
	if err := json.Unmarshal(removeCmds[0].Data, &removePayload); err != nil || removePayload.EndpointID != newEndpoint.ID {
		t.Fatalf("remove_shared_endpoint payload = %+v (%v)", removePayload, err)
	}
	if staged, err := st.StagedEntryEndpointRevisions(ctx, newEndpoint.ID); err != nil || len(staged) != 0 {
		t.Fatalf("failed revision must be excluded from staged endpoints: %+v, %v", staged, err)
	}
	// RetryChain 重新下发新端点部署命令。
	if err := d.RetryChain(ctx, deployment.ChainID); err != nil {
		t.Fatal(err)
	}
	retryCmd := latestPendingCommand(t, st, serverID, shared.TypeApplySharedEndpoint)
	var retryPayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(retryCmd.Data, &retryPayload); err != nil || retryPayload.EndpointID != newEndpoint.ID {
		t.Fatalf("retry did not re-apply failed endpoint: %+v (%v)", retryPayload, err)
	}
	if retryCmd.ID <= newEndpointCmd.ID {
		t.Fatalf("retry reused failed endpoint command %d", retryCmd.ID)
	}
}
