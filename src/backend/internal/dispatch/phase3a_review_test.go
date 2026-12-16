package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func beginChainUpgrade(t *testing.T, f *threeHopFixture, mutate func(*store.ChainRevisionSnapshot), port *int, serviceChanged bool) *store.ChainRevision {
	t.Helper()
	ctx := context.Background()
	chain, err := f.st.ChainByID(ctx, f.chainID)
	if err != nil {
		t.Fatal(err)
	}
	desired := f.oldRev.Snapshot
	desired.Hops = append([]store.ChainRevisionHop(nil), f.oldRev.Snapshot.Hops...)
	desired.ApplyKeys = nil
	if mutate != nil {
		mutate(&desired)
	}
	plan, err := PlanRevision(
		revisionTopologyForTest(1, f.oldRev.Snapshot),
		revisionTopologyForTest(2, desired),
	)
	if err != nil {
		t.Fatal(err)
	}
	edit := &store.RevisionEdit{ExpectedDesiredID: chain.DesiredRevisionID, ExpectedPublishedID: chain.PublishedRevisionID}
	for _, piece := range plan.Apply {
		desired.ApplyKeys = append(desired.ApplyKeys, piece.Key)
		edit.Tasks = append(edit.Tasks, store.ChainRevisionTask{
			TaskKey: piece.Key, Phase: "apply", Action: "apply",
			Kind: piece.Kind, HopID: piece.HopID, ServerID: piece.ServerID,
		})
	}
	newRev := &store.ChainRevision{ChainID: f.chainID, Snapshot: desired, Edit: edit}
	if err := f.d.EditChainTopology(ctx, newRev, shared.ProtocolVLESS, port, serviceChanged); err != nil {
		t.Fatal(err)
	}
	if err := f.d.StartChain(ctx, f.chainID); err != nil {
		t.Fatal(err)
	}
	return newRev
}

// driveThreeHopBridgeFailure 驱动 3 跳链升级到「service 成功、portal 成功、bridge 失败」，
// 触发自动 LKG 回滚并返回失败 revision。
func driveThreeHopBridgeFailure(t *testing.T, f *threeHopFixture) *store.ChainRevision {
	t.Helper()
	ctx := context.Background()
	newPort := 5443
	newVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Port: newPort, Template: json.RawMessage(`{"network":"ws"}`)}
	newConfig, _ := json.Marshal(newVC)
	newRev := beginChainUpgrade(t, f, func(desired *store.ChainRevisionSnapshot) {
		desired.Name = "three-hop-v2"
		desired.ServiceConfig = newConfig
		desired.ServiceRealized = nil
		desired.Hops[1].Transport = "reverse"
		desired.Hops[1].TunnelUUID = "tun-bc"
	}, &newPort, true)
	// 1) 新 service 成功（带 public_key 以备 ForcePublish 测试）。
	respondPendingCommand(t, f.st, f.d, f.serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: newPort, PublicKey: "pk-new"},
	})
	// 2) mid portal 成功。
	respondPendingCommand(t, f.st, f.d, f.serverB, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: f.hopB, Kind: shared.HopKindPortal,
		RealizedConfig: &shared.RealizedConfig{Port: 31000, PublicKey: "pk-portal", ServerName: "portal-new"},
	})
	// 3) exit bridge 失败 → 回滚。
	bridgeCmd := latestPendingCommand(t, f.st, f.serverC, shared.TypeApplyChainHop)
	var bridgePayload shared.ApplyChainHopPayload
	if err := json.Unmarshal(bridgeCmd.Data, &bridgePayload); err != nil || bridgePayload.Kind != shared.HopKindBridge {
		t.Fatalf("expected bridge command, got %+v (%v)", bridgePayload, err)
	}
	respondPendingCommand(t, f.st, f.d, f.serverC, shared.TypeApplyChainHop, shared.CodeInternalError, "bridge exploded", shared.ApplyResultPayload{
		HopID: f.hopC, Kind: shared.HopKindBridge,
	})
	chain, err := f.st.ChainByID(ctx, f.chainID)
	if err != nil || chain.Status != store.ChainStatusActiveFailed {
		t.Fatalf("chain after bridge failure = %+v, %v", chain, err)
	}
	return newRev
}

func rollbackTaskCommands(t *testing.T, st *store.Store, revisionID int64) ([]store.ChainRevisionTask, []store.Command) {
	t.Helper()
	ctx := context.Background()
	tasks, err := st.RevisionTasks(ctx, revisionID)
	if err != nil {
		t.Fatal(err)
	}
	var rollbackTasks []store.ChainRevisionTask
	var cmds []store.Command
	for _, task := range tasks {
		if task.Phase != "rollback" {
			continue
		}
		rollbackTasks = append(rollbackTasks, task)
		if task.CommandID > 0 {
			cmd, err := st.CommandByID(ctx, task.CommandID)
			if err != nil {
				t.Fatal(err)
			}
			cmds = append(cmds, *cmd)
		}
	}
	return rollbackTasks, cmds
}

// TestRollbackRebuildsSnapshotUsersAndAutoPorts 覆盖 P1-3：回滚恢复必须从旧 published
// 快照重建——service 使用当前有效用户（增删/过期用户不回归）并固定旧 realized 端口；
// forward 固定旧 realized ForwardPort，绝不复用过期旧命令载荷。
func TestRollbackRebuildsSnapshotUsersAndAutoPorts(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	// 基线发布后新增两个有效用户、一个已过期用户、一个已禁用用户。
	activeA, err := f.st.InsertUser(ctx, "active-a", "uuid-active-a", "tok-active-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	activeB, err := f.st.InsertUser(ctx, "active-b", "uuid-active-b", "tok-active-b", nil)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if _, err := f.st.InsertUser(ctx, "expired-c", "uuid-expired-c", "tok-expired-c", &past); err != nil {
		t.Fatal(err)
	}
	disabledD, err := f.st.InsertUser(ctx, "disabled-d", "uuid-disabled-d", "tok-disabled-d", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetUserDisabled(ctx, disabledD, true); err != nil {
		t.Fatal(err)
	}
	_ = activeA
	_ = activeB

	newPort := 5443
	newVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Port: newPort, Template: json.RawMessage(`{"network":"ws"}`)}
	newConfig, _ := json.Marshal(newVC)
	// 旧基线 hopB.ForwardPort 由 Agent 自动分配并固化为 2443；新 revision 改为 0 自动，
	// 计划会重发 forward/hopB 并产生新端口，回滚必须恢复旧 2443。
	beginChainUpgrade(t, f, func(desired *store.ChainRevisionSnapshot) {
		desired.Name = "three-hop-users-ports"
		desired.ServiceConfig = newConfig
		desired.ServiceRealized = nil
		desired.Hops[1].ForwardPort = 0
	}, &newPort, true)
	// 新 service 成功（Agent 自动端口仍 5443）。
	respondPendingCommand(t, f.st, f.d, f.serverC, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: newPort, PublicKey: "pk-new"},
	})
	// 新 forward B 成功（模拟新的自动端口 35555）。
	respondPendingCommand(t, f.st, f.d, f.serverB, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: f.hopB, Kind: shared.HopKindForward, RealizedConfig: &shared.RealizedConfig{Port: 35555},
	})
	// 入口 forward A 失败 → 回滚已应用的 service + forward B。
	respondPendingCommand(t, f.st, f.d, f.serverA, shared.TypeApplyChainHop, shared.CodeInternalError, "entry forward failed", shared.ApplyResultPayload{
		HopID: f.hopA, Kind: shared.HopKindForward,
	})

	restoreService := latestPendingCommand(t, f.st, f.serverC, shared.TypeApplyNode)
	var servicePayload shared.ApplyNodePayload
	if err := json.Unmarshal(restoreService.Data, &servicePayload); err != nil {
		t.Fatal(err)
	}
	if servicePayload.NodeID != f.nodeID || servicePayload.Config.Port != 4433 {
		t.Fatalf("service restore must fix old realized port 4433: %+v", servicePayload)
	}
	if len(servicePayload.UserUUIDs) != 2 {
		t.Fatalf("service restore users = %v, want exactly active users", servicePayload.UserUUIDs)
	}
	gotUsers := map[string]bool{}
	for _, uuid := range servicePayload.UserUUIDs {
		gotUsers[uuid] = true
	}
	if !gotUsers["uuid-active-a"] || !gotUsers["uuid-active-b"] ||
		gotUsers["uuid-expired-c"] || gotUsers["uuid-disabled-d"] {
		t.Fatalf("service restore users must reflect current active catalog: %v", servicePayload.UserUUIDs)
	}
	restoreForward := latestPendingCommand(t, f.st, f.serverB, shared.TypeApplyChainHop)
	var forwardPayload shared.ApplyChainHopPayload
	if err := json.Unmarshal(restoreForward.Data, &forwardPayload); err != nil {
		t.Fatal(err)
	}
	if forwardPayload.Kind != shared.HopKindForward || forwardPayload.HopID != f.hopB || forwardPayload.Forward == nil {
		t.Fatalf("expected forward restore payload, got %+v", forwardPayload)
	}
	if forwardPayload.Forward.Port != 2443 {
		t.Fatalf("forward restore must fix old realized port 2443, got %d", forwardPayload.Forward.Port)
	}
}

// TestRollbackCrossServerServiceMigrationCleansNewServer 覆盖 P1-2：service piece 身份
// 为 (kind,id,serverID)，出口服务器迁移中途失败时新服务器脏 node 必须 remove、旧服务器
// 必须恢复旧配置。
func TestRollbackCrossServerServiceMigrationCleansNewServer(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	newExit, err := f.st.CreateServer(ctx, store.ServerDraft{
		Alias: "D", Address: "d.example.com", BootstrapToken: "tok-d",
		MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.req.mu.Lock()
	f.req.online[newExit] = true
	f.req.mu.Unlock()
	newPort := 5443
	newVC := shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Port: newPort, Template: json.RawMessage(`{"network":"ws"}`)}
	newConfig, _ := json.Marshal(newVC)
	beginChainUpgrade(t, f, func(desired *store.ChainRevisionSnapshot) {
		desired.Name = "three-hop-migrated-exit"
		desired.ServiceServerID = newExit
		desired.ServiceConfig = newConfig
		desired.ServiceRealized = nil
		desired.Hops[2].ServerID = newExit
	}, &newPort, true)
	// 新出口服务器 D 上 service apply_node 成功。
	respondPendingCommand(t, f.st, f.d, newExit, shared.TypeApplyNode, shared.CodeOK, "", shared.ApplyResultPayload{
		NodeID: f.nodeID, RealizedConfig: &shared.RealizedConfig{Port: newPort, PublicKey: "pk-new"},
	})
	// mid forward 成功，随后入口 forward 失败。
	respondPendingCommand(t, f.st, f.d, f.serverB, shared.TypeApplyChainHop, shared.CodeOK, "", shared.ApplyResultPayload{
		HopID: f.hopB, Kind: shared.HopKindForward, RealizedConfig: &shared.RealizedConfig{Port: 35555},
	})
	respondPendingCommand(t, f.st, f.d, f.serverA, shared.TypeApplyChainHop, shared.CodeInternalError, "entry forward failed", shared.ApplyResultPayload{
		HopID: f.hopA, Kind: shared.HopKindForward,
	})

	chain, _ := f.st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusActiveFailed {
		t.Fatalf("chain status = %s", chain.Status)
	}
	state, err := f.st.ChainRollbackByRevision(ctx, chain.DesiredRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	wantService := fmt.Sprintf("service/%d", f.nodeID)
	foundDirty, foundRestored := false, false
	for _, key := range state.DirtyPieces {
		if key == wantService {
			foundDirty = true
		}
	}
	for _, key := range state.RestoredPieces {
		if key == wantService {
			foundRestored = true
		}
	}
	if !foundDirty || !foundRestored {
		t.Fatalf("cross-server service must be dirty on new server and restored on old: %+v", state)
	}
	// 新服务器 D 必须收到 remove_node 清理脏监听；旧服务器 C 收到旧配置恢复。
	removeCmd := latestPendingCommand(t, f.st, newExit, shared.TypeRemoveNode)
	var removePayload shared.RemoveNodePayload
	if err := json.Unmarshal(removeCmd.Data, &removePayload); err != nil || removePayload.NodeID != f.nodeID {
		t.Fatalf("new server remove_node payload = %+v (%v)", removePayload, err)
	}
	restoreService := latestPendingCommand(t, f.st, f.serverC, shared.TypeApplyNode)
	var servicePayload shared.ApplyNodePayload
	if err := json.Unmarshal(restoreService.Data, &servicePayload); err != nil {
		t.Fatal(err)
	}
	if servicePayload.NodeID != f.nodeID || servicePayload.Config.Port != 4433 {
		t.Fatalf("old server service restore = %+v", servicePayload)
	}
	restoreForward := latestPendingCommand(t, f.st, f.serverB, shared.TypeApplyChainHop)
	var forwardPayload shared.ApplyChainHopPayload
	if err := json.Unmarshal(restoreForward.Data, &forwardPayload); err != nil || forwardPayload.Forward == nil ||
		forwardPayload.Forward.Port != 2443 {
		t.Fatalf("old forward restore = %+v (%v)", forwardPayload, err)
	}
	// rollback 任务中 remove 落在新服务器、restore 落在旧服务器。
	tasks, _ := f.st.RevisionTasks(ctx, chain.DesiredRevisionID)
	removeServer, restoreServer := int64(0), int64(0)
	for _, task := range tasks {
		if task.Phase != "rollback" || task.Kind != store.RevisionPieceService {
			continue
		}
		switch task.Action {
		case "remove":
			removeServer = task.ServerID
		case "restore":
			restoreServer = task.ServerID
		}
	}
	if removeServer != newExit || restoreServer != f.serverC {
		t.Fatalf("service rollback task servers: remove=%d restore=%d (want %d/%d)",
			removeServer, restoreServer, newExit, f.serverC)
	}
}

// TestRetryChainAbandonsRollbackWorkAndOrdersNewCommands 覆盖 P1-1：RetryChain 在同一事务
// 内废弃 phase=rollback 任务及 queued/sent 补偿命令、删除回滚状态，新编排命令严格晚于
// 被废弃的回滚命令入队。
func TestRetryChainAbandonsRollbackWorkAndOrdersNewCommands(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	newRev := driveThreeHopBridgeFailure(t, f)
	rollbackTasks, rollbackCmds := rollbackTaskCommands(t, f.st, newRev.ID)
	if len(rollbackTasks) == 0 || len(rollbackCmds) == 0 {
		t.Fatalf("expected queued rollback tasks/commands: tasks=%+v cmds=%+v", rollbackTasks, rollbackCmds)
	}
	maxRollbackCmdID := int64(0)
	for _, cmd := range rollbackCmds {
		if cmd.ID > maxRollbackCmdID {
			maxRollbackCmdID = cmd.ID
		}
		if cmd.Status != store.CommandStatusSent && cmd.Status != store.CommandStatusQueued {
			t.Fatalf("rollback command not in-flight before retry: %+v", cmd)
		}
	}
	if err := f.d.RetryChain(ctx, f.chainID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retry did not delete rollback state: %v", err)
	}
	tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Status != store.RevisionTaskAbandoned {
			t.Fatalf("rollback task not abandoned by retry: %+v", task)
		}
	}
	for _, old := range rollbackCmds {
		cmd, err := f.st.CommandByID(ctx, old.ID)
		if err != nil || cmd.Status != store.CommandStatusAbandoned {
			t.Fatalf("rollback command not abandoned by retry: %+v, %v", cmd, err)
		}
	}
	// Retry 立即重新下发新的 apply_node；命令 ID 严格大于被废弃的回滚命令，保证 Agent
	// 按 FIFO 先执行旧回滚（若已发送）再执行新编排，绝不反转数据面。
	retryService := latestPendingCommand(t, f.st, f.serverC, shared.TypeApplyNode)
	if retryService.ID <= maxRollbackCmdID {
		t.Fatalf("retry command id %d must be newer than rollback command id %d", retryService.ID, maxRollbackCmdID)
	}
	var payload shared.ApplyNodePayload
	if err := json.Unmarshal(retryService.Data, &payload); err != nil || payload.RevisionID != newRev.ID || payload.Config.Port != 5443 {
		t.Fatalf("retry service payload = %+v (%v)", payload, err)
	}
	chain, _ := f.st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusApplying {
		t.Fatalf("chain status after retry = %s", chain.Status)
	}
}

// TestForcePublishRevisionAbandonsRollbackWork 覆盖 P1-1：强制发布在同一事务内废弃旧回滚
// 任务/命令并删除回滚状态，残留补偿命令不会覆盖强制发布结果。
func TestForcePublishRevisionAbandonsRollbackWork(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	newRev := driveThreeHopBridgeFailure(t, f)
	rollbackTasks, rollbackCmds := rollbackTaskCommands(t, f.st, newRev.ID)
	if len(rollbackTasks) == 0 || len(rollbackCmds) == 0 {
		t.Fatalf("expected rollback work before force publish")
	}
	if err := f.d.ForcePublishRevision(ctx, f.chainID); err != nil {
		t.Fatalf("force publish failed: %v", err)
	}
	chain, _ := f.st.ChainByID(ctx, f.chainID)
	if chain.Status != store.ChainStatusActiveUnconfirmed || chain.PublishedRevisionID != newRev.ID {
		t.Fatalf("chain after force publish = %+v", chain)
	}
	if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("force publish did not delete rollback state: %v", err)
	}
	tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Status != store.RevisionTaskAbandoned {
			t.Fatalf("rollback task not abandoned by force publish: %+v", task)
		}
	}
	for _, old := range rollbackCmds {
		cmd, err := f.st.CommandByID(ctx, old.ID)
		if err != nil || cmd.Status != store.CommandStatusAbandoned {
			t.Fatalf("rollback command not abandoned by force publish: %+v, %v", cmd, err)
		}
	}
}

// TestConcurrentRetryForceAndRollbackSerialize 覆盖 P1-1 并发：回滚、RetryChain、
// ForcePublishRevision 并发触发时通过 rollbackMu + 事务 CAS 串行化，最终状态一致且没有
// 活跃（非 abandoned）的回滚任务/命令残留。
func TestConcurrentRetryForceAndRollbackSerialize(t *testing.T) {
	for iteration := 0; iteration < 2; iteration++ {
		f := newThreeHopFixture(t)
		newRev := driveThreeHopBridgeFailure(t, f)
		ctx := context.Background()
		var wg sync.WaitGroup
		errs := make([]error, 3)
		wg.Add(3)
		go func() { defer wg.Done(); errs[0] = f.d.rollbackPublishedChain(ctx, f.chainID, "race rollback") }()
		go func() { defer wg.Done(); errs[1] = f.d.RetryChain(ctx, f.chainID) }()
		go func() { defer wg.Done(); errs[2] = f.d.ForcePublishRevision(ctx, f.chainID) }()
		wg.Wait()
		if errs[2] != nil {
			t.Fatalf("iteration %d: force publish failed in race: %v (rollback=%v retry=%v)",
				iteration, errs[2], errs[0], errs[1])
		}
		chain, _ := f.st.ChainByID(ctx, f.chainID)
		if chain.Status != store.ChainStatusActiveUnconfirmed || chain.PublishedRevisionID != newRev.ID {
			t.Fatalf("iteration %d: final chain = %+v", iteration, chain)
		}
		if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("iteration %d: rollback state survived race: %v", iteration, err)
		}
		tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
		for _, task := range tasks {
			if task.Phase == "rollback" && task.Status != store.RevisionTaskAbandoned {
				t.Fatalf("iteration %d: active rollback task survived race: %+v", iteration, task)
			}
		}
		for _, cmd := range []store.Command{} {
			_ = cmd
		}
		cmds, err := f.st.CommandsByType(ctx, shared.TypeRemoveChainHop)
		if err != nil {
			t.Fatal(err)
		}
		for _, cmd := range cmds {
			if cmd.Status == store.CommandStatusQueued || cmd.Status == store.CommandStatusSent {
				// 允许强制发布后正常编排命令，但回滚补偿命令（来自 rollback task）必须已废弃。
				var payload shared.RemoveChainHopPayload
				if json.Unmarshal(cmd.Data, &payload) == nil && payload.HopID == f.hopB {
					task, taskErr := f.st.RevisionTaskByCommandID(ctx, cmd.ID)
					if taskErr == nil && task.Phase == "rollback" {
						t.Fatalf("iteration %d: live rollback command survived race: %+v", iteration, cmd)
					}
				}
			}
		}
	}
}

// TestStaleSentTimeoutByCommandType 覆盖 P1-4：长耗时/排队命令类型必须使用 ≥15 分钟
// 独立阈值，绝不按普通 2 分钟阈值误判重发推高 attempts。
func TestStaleSentTimeoutByCommandType(t *testing.T) {
	for _, typ := range []string{
		shared.TypeUpgradeXray, shared.TypeUpgradeAgent,
		shared.TypeServerTestRun, shared.TypeRebuildXray,
	} {
		if got := commandSentTimeoutFor(typ); got < 15*time.Minute {
			t.Fatalf("%s timeout = %s, want >= 15m", typ, got)
		}
	}
	if got := commandSentTimeoutFor(shared.TypeApplyNode); got != commandSentTimeout {
		t.Fatalf("normal command timeout = %s, want %s", got, commandSentTimeout)
	}
	origNormal, origLong := commandSentTimeout, longCommandSentTimeout
	commandSentTimeout = -time.Second // 普通命令立即超时
	longCommandSentTimeout = time.Hour
	defer func() { commandSentTimeout, longCommandSentTimeout = origNormal, origLong }()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	normalServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "normal", Address: "normal.test", BootstrapToken: "token-normal",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	longServer, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "long", Address: "long.test", BootstrapToken: "token-long",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{normalServer: true, longServer: true}}
	d := New(st, req, Options{}, Events{})
	enqueueSent := func(serverID int64, typ string, data json.RawMessage) int64 {
		reqID := shared.NewMessageID()
		cmdID, err := st.EnqueueCommand(ctx, reqID, reqID, serverID, typ, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkCommandSent(ctx, cmdID); err != nil {
			t.Fatal(err)
		}
		return cmdID
	}
	normalID := enqueueSent(normalServer, shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`))
	longIDs := map[string]int64{}
	longRequestIDs := map[string]string{}
	for _, typ := range []string{
		shared.TypeUpgradeXray, shared.TypeUpgradeAgent,
		shared.TypeServerTestRun, shared.TypeRebuildXray,
	} {
		cmdID := enqueueSent(longServer, typ, json.RawMessage(`{}`))
		longIDs[typ] = cmdID
		cmd, _ := st.CommandByID(ctx, cmdID)
		longRequestIDs[typ] = cmd.RequestID
	}
	d.ReconcileStaleSentCommands(ctx)
	normal, err := st.CommandByID(ctx, normalID)
	if err != nil || normal.Attempts != 2 || normal.Status != store.CommandStatusSent {
		t.Fatalf("normal command after stale recovery = %+v, %v", normal, err)
	}
	for typ, id := range longIDs {
		cmd, err := st.CommandByID(ctx, id)
		if err != nil || cmd.Attempts != 1 || cmd.Status != store.CommandStatusSent {
			t.Fatalf("long command %s was prematurely retried: %+v, %v", typ, cmd, err)
		}
	}
	req.mu.Lock()
	sent := append([]shared.Envelope(nil), req.sent...)
	req.mu.Unlock()
	for typ, reqID := range longRequestIDs {
		for _, env := range sent {
			if env.RequestID == reqID {
				t.Fatalf("long command %s was resent during normal execution window", typ)
			}
		}
	}
	if len(sent) != 1 || sent[0].RequestID != normal.RequestID {
		t.Fatalf("expected only normal command resend, got %+v", sent)
	}
}

// TestOnAgentConnectReleasesConnectLockOnPanic 覆盖 P2-1：锁内 panic 后 recover 必须解锁，
// 后续同服务器重连不得永久死锁。
func TestOnAgentConnectReleasesConnectLockOnPanic(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "agent", Address: "agent.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID := shared.NewMessageID()
	if _, err := st.EnqueueCommand(ctx, requestID, requestID, serverID, shared.TypeAddUser, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	req := &panicOnceRequester{fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}}}
	d := New(st, req, Options{}, Events{})
	// 第一次连接：Flush 发送触发 panic，被 OnAgentConnect 外层 recover 吞掉；defer 必须解锁。
	d.OnAgentConnect(ctx, serverID)
	done := make(chan struct{})
	go func() {
		d.OnAgentConnect(ctx, serverID)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connectLock leaked after panic inside OnAgentConnect")
	}
	req.mu.Lock()
	sent := len(req.sent)
	req.mu.Unlock()
	if sent != 1 {
		t.Fatalf("second OnAgentConnect sent %d commands, want 1", sent)
	}
}

type panicOnceRequester struct {
	*fakeRequester
	mu       sync.Mutex
	panicked bool
}

func (p *panicOnceRequester) Send(ctx context.Context, serverID int64, env shared.Envelope) error {
	p.mu.Lock()
	first := !p.panicked
	p.panicked = true
	p.mu.Unlock()
	if first {
		panic("send boom")
	}
	return p.fakeRequester.Send(ctx, serverID, env)
}

// TestReserveInFlightRefreshesSentAt 覆盖 P2-4：同 commandID 重发命中已有槽位时刷新
// sentAt，防止陈旧回收误删刚重发的合法槽位。
func TestReserveInFlightRefreshesSentAt(t *testing.T) {
	orig := commandInFlightStaleAfter
	commandInFlightStaleAfter = 40 * time.Millisecond
	defer func() { commandInFlightStaleAfter = orig }()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := New(st, &fakeRequester{online: map[int64]bool{}}, Options{}, Events{})
	if !d.reserveInFlight(1, 42, "req-42") {
		t.Fatal("initial reserve failed")
	}
	time.Sleep(25 * time.Millisecond)
	if !d.reserveInFlight(1, 42, "req-42") {
		t.Fatal("re-reserve failed")
	}
	time.Sleep(25 * time.Millisecond) // 距首次 50ms > 40ms，距刷新 25ms < 40ms
	if got := d.inFlightCount(1); got != 1 {
		t.Fatalf("reserveInFlight did not refresh sentAt, stale slot reclaimed (inflight=%d)", got)
	}
}

// --- P1-5 共享入口端点回滚 ---

type sharedEndpointRollbackFixture struct {
	st          *store.Store
	d           *Dispatcher
	req         *fakeRequester
	serverID    int64
	chainID     int64
	hopID       int64
	oldEndpoint *store.SharedEndpoint
	oldRev      *store.ChainRevision
	oldConfig   json.RawMessage
}

func newSharedEndpointRollbackFixture(t *testing.T) *sharedEndpointRollbackFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(t.TempDir() + "/shared-endpoint-review.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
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
	respondPendingCommand(t, st, d, serverID, shared.TypeApplySharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{
		EndpointID: oldEndpoint.ID, RealizedConfig: &shared.RealizedConfig{Port: 443},
	})
	oldRev, err := st.PublishedChainRevision(ctx, deployment.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	return &sharedEndpointRollbackFixture{
		st: st, d: d, req: req, serverID: serverID, chainID: deployment.ChainID,
		hopID: deployment.Hops[0].HopID, oldEndpoint: oldEndpoint, oldRev: oldRev, oldConfig: oldConfig,
	}
}

func (f *sharedEndpointRollbackFixture) failNewEndpoint(t *testing.T, newEndpoint *store.SharedEndpoint) *store.ChainRevision {
	t.Helper()
	ctx := context.Background()
	desired := f.oldRev.Snapshot
	desired.EndpointID = newEndpoint.ID
	desired.AwaitEntryEndpoint = true
	desired.EntryEndpointStaged = false
	desired.ApplyKeys = nil
	chain, err := f.st.ChainByID(ctx, f.chainID)
	if err != nil {
		t.Fatal(err)
	}
	edit := &store.RevisionEdit{ExpectedDesiredID: chain.DesiredRevisionID, ExpectedPublishedID: chain.PublishedRevisionID}
	edit.Tasks = append(edit.Tasks, store.ChainRevisionTask{
		TaskKey: store.RevisionPieceEntry, Phase: "apply", Action: "apply",
		Kind: store.RevisionPieceEntry, HopID: f.hopID, ServerID: f.serverID,
	})
	newRev := &store.ChainRevision{ChainID: f.chainID, Snapshot: desired, Edit: edit}
	if err := f.d.EditChainTopology(ctx, newRev, shared.ProtocolVLESS, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := f.d.StartChain(ctx, f.chainID); err != nil {
		t.Fatal(err)
	}
	newCmd := latestPendingCommand(t, f.st, f.serverID, shared.TypeApplySharedEndpoint)
	var payload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(newCmd.Data, &payload); err != nil || payload.EndpointID != newEndpoint.ID {
		t.Fatalf("expected new endpoint apply, got %+v (%v)", payload, err)
	}
	respondPendingCommand(t, f.st, f.d, f.serverID, shared.TypeApplySharedEndpoint, shared.CodeInternalError, "entry bind failed", shared.ApplyResultPayload{
		EndpointID: newEndpoint.ID,
	})
	return newRev
}

// TestRollbackReconcilesSharedNewEndpointWhenStillReferenced 覆盖 P1-5：失败 revision
// 新增端点仍被其他链引用时不得下线监听，而是 reconcile 移除失败 revision 的 staged 路由。
func TestRollbackReconcilesSharedNewEndpointWhenStillReferenced(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	newEndpoint, _, err := f.st.EnsureSharedEndpoint(ctx, f.serverID, shared.ProtocolVLESS, 8443, "profile-new",
		json.RawMessage(`{"protocol":"vless","port":8443,"template":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	// 另一条已发布链共享同一新端点，清理时必须保留监听并只移除失败 revision 路由。
	otherChainID, err := f.st.InsertChain(ctx, "other-chain")
	if err != nil {
		t.Fatal(err)
	}
	otherRev, err := f.st.CreateChainRevision(ctx, otherChainID, store.ChainRevisionSnapshot{
		Name: "other", EndpointID: newEndpoint.ID, TrafficMultiplierMilli: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.PublishChainRevision(ctx, otherRev.ID, false); err != nil {
		t.Fatal(err)
	}
	newRev := f.failNewEndpoint(t, newEndpoint)
	state, err := f.st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || len(state.CleanupEndpointIDs) != 1 || state.CleanupEndpointIDs[0] != newEndpoint.ID {
		t.Fatalf("rollback state = %+v, %v", state, err)
	}
	removes, err := f.st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removes) != 0 {
		t.Fatalf("shared new endpoint must not be removed: %+v, %v", removes, err)
	}
	ep, err := f.st.SharedEndpointByID(ctx, newEndpoint.ID)
	if err != nil || ep.Status != store.EndpointStatusApplying {
		t.Fatalf("shared new endpoint after rollback = %+v, %v", ep, err)
	}
	// 清理任务 reconcile 新端点（移除失败 revision 路由）生成 apply 命令。
	commands, err := f.st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	foundNewApply := false
	for i := len(commands) - 1; i >= 0; i-- {
		cmd := commands[i]
		if cmd.Status != store.CommandStatusQueued && cmd.Status != store.CommandStatusSent {
			continue
		}
		var payload shared.ApplySharedEndpointPayload
		if json.Unmarshal(cmd.Data, &payload) == nil && payload.EndpointID == newEndpoint.ID {
			foundNewApply = true
			break
		}
	}
	if !foundNewApply {
		t.Fatalf("shared endpoint cleanup did not reconcile new endpoint: %+v", commands)
	}
	if staged, err := f.st.StagedEntryEndpointRevisions(ctx, newEndpoint.ID); err != nil || len(staged) != 0 {
		t.Fatalf("failed revision must be excluded from staged endpoints: %+v, %v", staged, err)
	}
}

// TestRollbackSkipsHealthyOldEndpointWhenEntryNeverStaged 覆盖 P1-5 收紧 endpointTouched：
// AwaitEntryEndpoint=true 但入口端点尚未 staged/apply 时失败，不得重部署健康旧端点。
func TestRollbackSkipsHealthyOldEndpointWhenEntryNeverStaged(t *testing.T) {
	ctx := context.Background()
	f := newSharedEndpointRollbackFixture(t)
	beforeCmds, _ := f.st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	desired := f.oldRev.Snapshot
	desired.AwaitEntryEndpoint = true
	desired.EntryEndpointStaged = false
	newRev, err := f.st.CreateChainRevision(ctx, f.chainID, desired)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetChainRevisionStatus(ctx, newRev.ID, store.RevisionStatusFailed, "failed before endpoint staging"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetChainStatus(ctx, f.chainID, store.ChainStatusActiveFailed, "failed before endpoint staging"); err != nil {
		t.Fatal(err)
	}
	chain, _ := f.st.ChainByID(ctx, f.chainID)
	if err := f.d.performLKGRegression(ctx, chain, "failed before endpoint staging"); err != nil {
		t.Fatal(err)
	}
	ep, err := f.st.SharedEndpointByID(ctx, f.oldEndpoint.ID)
	if err != nil || ep.Status != store.EndpointStatusActive {
		t.Fatalf("healthy old endpoint redeployed unnecessarily: %+v, %v", ep, err)
	}
	afterCmds, _ := f.st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	if len(afterCmds) != len(beforeCmds) {
		t.Fatalf("rollback enqueued endpoint apply without any endpoint touch: %d -> %d", len(beforeCmds), len(afterCmds))
	}
}

// TestRollbackRestoresPublishedServiceEndpointAndCleansNew 覆盖 P1-5：失败 revision
// 切换 hy2 ServiceEndpointID 时，回滚记录并恢复旧 ServiceEndpointID，同时清理新端点。
func TestRollbackRestoresPublishedServiceEndpointAndCleansNew(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "exit", Address: "exit.example.com", BootstrapToken: "tok",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldConfig := json.RawMessage(`{"protocol":"hysteria2","port":2443,"template":{}}`)
	newConfig := json.RawMessage(`{"protocol":"hysteria2","port":3443,"template":{}}`)
	oldSvc, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolHysteria2, 2443, "svc-old", oldConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSharedEndpointActive(ctx, oldSvc.ID, json.RawMessage(`{"port":2443}`)); err != nil {
		t.Fatal(err)
	}
	newSvc, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolHysteria2, 3443, "svc-new", newConfig)
	if err != nil {
		t.Fatal(err)
	}
	chainID, err := st.InsertChain(ctx, "hy2-chain")
	if err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	oldRev, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "hy2", ServiceServerID: serverID, ServiceConfig: oldConfig,
		ServiceEndpointID: oldSvc.ID, ServiceUUID: "svc-uuid", TrafficMultiplierMilli: 1000,
		Hops: []store.ChainRevisionHop{{HopID: hopID, ServerID: serverID, Role: store.HopRoleExit}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishChainRevision(ctx, oldRev.ID, false); err != nil {
		t.Fatal(err)
	}
	// 清理基线发布 outbox。
	pending, err := st.PublishOutboxPending(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range pending {
		if err := st.CompletePublishOutbox(ctx, entry.ID); err != nil {
			t.Fatal(err)
		}
	}
	desired := oldRev.Snapshot
	desired.Name = "hy2-v2"
	desired.ServiceEndpointID = newSvc.ID
	newRev, err := st.CreateChainRevision(ctx, chainID, desired)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainRevisionStatus(ctx, newRev.ID, store.RevisionStatusFailed, "service endpoint failed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetChainStatus(ctx, chainID, store.ChainStatusActiveFailed, "service endpoint failed"); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	chain, _ := st.ChainByID(ctx, chainID)
	if err := d.performLKGRegression(ctx, chain, "service endpoint failed"); err != nil {
		t.Fatal(err)
	}
	state, err := st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ServiceEndpointID != oldSvc.ID || len(state.CleanupEndpointIDs) != 1 || state.CleanupEndpointIDs[0] != newSvc.ID {
		t.Fatalf("service endpoint rollback state = %+v", state)
	}
	oldAfter, err := st.SharedEndpointByID(ctx, oldSvc.ID)
	if err != nil || oldAfter.Status != store.EndpointStatusApplying {
		t.Fatalf("old service endpoint not restored: %+v, %v", oldAfter, err)
	}
	restoreCmd := latestPendingCommand(t, st, serverID, shared.TypeApplySharedEndpoint)
	var restorePayload shared.ApplySharedEndpointPayload
	if err := json.Unmarshal(restoreCmd.Data, &restorePayload); err != nil || restorePayload.EndpointID != oldSvc.ID {
		t.Fatalf("expected old service endpoint apply, got %+v (%v)", restorePayload, err)
	}
	newAfter, err := st.SharedEndpointByID(ctx, newSvc.ID)
	if err != nil || newAfter.Status != store.EndpointStatusPending {
		t.Fatalf("new service endpoint after rollback = %+v, %v", newAfter, err)
	}
	removeCmds, err := st.CommandsByType(ctx, shared.TypeRemoveSharedEndpoint)
	if err != nil || len(removeCmds) != 1 {
		t.Fatalf("new service endpoint cleanup command = %+v, %v", removeCmds, err)
	}
	var removePayload shared.RemoveSharedEndpointPayload
	if err := json.Unmarshal(removeCmds[0].Data, &removePayload); err != nil || removePayload.EndpointID != newSvc.ID {
		t.Fatalf("remove_shared_endpoint payload = %+v (%v)", removePayload, err)
	}
	// R1：remove 回执确认后状态收敛，60s 自愈/重连不得复活新 hy2 端点。
	task, err := st.RevisionTaskByCommandID(ctx, removeCmds[0].ID)
	if err != nil || task.Action != "cleanup_endpoint" || task.Status != store.RevisionTaskQueued {
		t.Fatalf("service endpoint cleanup task = %+v, %v", task, err)
	}
	respondPendingCommand(t, st, d, serverID, shared.TypeRemoveSharedEndpoint, shared.CodeOK, "", shared.ApplyResultPayload{})
	state, err = st.ChainRollbackByRevision(ctx, newRev.ID)
	if err != nil || state.Status != store.RollbackStatusCompleted {
		t.Fatalf("rollback state after remove ack = %+v, %v", state, err)
	}
	beforeNewSvcApplies := countApplyCommandsForEndpoint(t, st, newSvc.ID)
	d.ReconcileStaleEndpoints(ctx)
	d.OnAgentConnect(ctx, serverID)
	if after := countApplyCommandsForEndpoint(t, st, newSvc.ID); after != beforeNewSvcApplies {
		t.Fatalf("self-heal revived rolled-back hy2 service endpoint: %d -> %d", beforeNewSvcApplies, after)
	}
	newAfter, err = st.SharedEndpointByID(ctx, newSvc.ID)
	if err != nil || newAfter.Status != store.EndpointStatusPending || len(newAfter.RealizedConfig) != 0 {
		t.Fatalf("new service endpoint after self-heal = %+v, %v", newAfter, err)
	}
}

// TestAbandonChainRevisionAbandonsRollbackWork 覆盖 P1-1 新编辑放弃路径：旧失败
// revision 被新编辑取代时，同事务废弃 rollback 任务/命令并删除回滚状态。
func TestAbandonChainRevisionAbandonsRollbackWork(t *testing.T) {
	ctx := context.Background()
	f := newThreeHopFixture(t)
	newRev := driveThreeHopBridgeFailure(t, f)
	_, rollbackCmds := rollbackTaskCommands(t, f.st, newRev.ID)
	if len(rollbackCmds) == 0 {
		t.Fatal("expected rollback commands before abandon")
	}
	if err := f.st.AbandonChainRevision(ctx, newRev.ID, "被新编辑取代"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ChainRollbackByRevision(ctx, newRev.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandon did not delete rollback state: %v", err)
	}
	tasks, _ := f.st.RevisionTasks(ctx, newRev.ID)
	for _, task := range tasks {
		if task.Phase == "rollback" && task.Status != store.RevisionTaskAbandoned {
			t.Fatalf("rollback task not abandoned: %+v", task)
		}
	}
	for _, old := range rollbackCmds {
		cmd, err := f.st.CommandByID(ctx, old.ID)
		if err != nil || cmd.Status != store.CommandStatusAbandoned {
			t.Fatalf("rollback command not abandoned: %+v, %v", cmd, err)
		}
	}
}
