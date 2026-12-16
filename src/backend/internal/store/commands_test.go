package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"lattix/shared"
)

// TestCommandResponseAcceptedWhileQueued 覆盖 Flush 的 send → MarkCommandSent 落库窗口：
// Agent 回执可能先于 MarkCommandSent 到达，此时命令仍为 queued；回执必须照常落终态，
// 否则命令会永久停在 sent、关联 revision 任务永久 queued（重连前不再补发）。
func TestCommandResponseAcceptedWhileQueued(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "s", Address: "s.example.com",
		BootstrapToken: "token", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	commandID, err := st.EnqueueCommand(ctx, "req-1", "trace-1", serverID,
		"chain-hop.remove", json.RawMessage(`{"hop_id":1,"kind":"forward"}`))
	if err != nil {
		t.Fatal(err)
	}
	// 回执先到：命令仍是 queued。
	acked, err := st.MarkCommandAcked(ctx, commandID)
	if err != nil || !acked {
		t.Fatalf("ack queued command = %v err=%v, want true", acked, err)
	}
	// Flush 随后的 MarkCommandSent 不得把已终态的 acked 翻回 sent。
	if err := st.MarkCommandSent(ctx, commandID); err != nil {
		t.Fatal(err)
	}
	command, err := st.CommandByID(ctx, commandID)
	if err != nil {
		t.Fatal(err)
	}
	if command.Status != CommandStatusAcked {
		t.Fatalf("command status = %s, want acked", command.Status)
	}
	if command.Attempts != 0 {
		t.Fatalf("command attempts = %d, want 0 (sent mark must be a no-op)", command.Attempts)
	}
	// 迟到/重复回执不得翻回终态。
	if again, err := st.MarkCommandAcked(ctx, commandID); err != nil || again {
		t.Fatalf("duplicate ack = %v err=%v, want false", again, err)
	}
}

// TestRequeueSentCommandCAS 覆盖清理超时重发的 store 语义：仅 sent → queued 可迁移，
// 已终态命令不得被复位（迟到回执/并发终态优先）。
func TestRequeueSentCommandCAS(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "s", Address: "s.example.com",
		BootstrapToken: "token", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	commandID, err := st.EnqueueCommand(ctx, "req-requeue", "trace-requeue", serverID,
		"chain-hop.remove", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, commandID); err != nil {
		t.Fatal(err)
	}
	requeued, err := st.RequeueSentCommand(ctx, commandID, 1)
	if err != nil || !requeued {
		t.Fatalf("requeue sent command = %v err=%v, want true", requeued, err)
	}
	if command, _ := st.CommandByID(ctx, commandID); command.Status != CommandStatusQueued {
		t.Fatalf("command status = %s, want queued", command.Status)
	}
	if again, err := st.RequeueSentCommand(ctx, commandID, 1); err != nil || again {
		t.Fatalf("requeue queued command = %v err=%v, want false", again, err)
	}
	if err := st.MarkCommandSent(ctx, commandID); err != nil {
		t.Fatal(err)
	}
	// A timeout observed before reconnect cannot requeue the newer delivery.
	if stale, err := st.RequeueSentCommand(ctx, commandID, 1); err != nil || stale {
		t.Fatalf("requeue stale delivery = %v err=%v, want false", stale, err)
	}
	if acked, err := st.MarkCommandAcked(ctx, commandID); err != nil || !acked {
		t.Fatalf("ack resent command = %v err=%v", acked, err)
	}
	if requeued, err := st.RequeueSentCommand(ctx, commandID, 2); err != nil || requeued {
		t.Fatalf("requeue acked command = %v err=%v, want false", requeued, err)
	}
	if command, _ := st.CommandByID(ctx, commandID); command.Status != CommandStatusAcked {
		t.Fatalf("terminal command flipped: %s", command.Status)
	}
}

// TestCommandFailureAcceptedWhileQueued 覆盖失败回执同窗口：queued → failed 合法且携带原因。
func TestCommandFailureAcceptedWhileQueued(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{Alias: "s", Address: "s.example.com",
		BootstrapToken: "token", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	commandID, err := st.EnqueueCommand(ctx, "req-2", "trace-2", serverID,
		"shared-endpoint.apply", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	failed, err := st.MarkCommandFailedWithError(ctx, commandID, "apply failed")
	if err != nil || !failed {
		t.Fatalf("fail queued command = %v err=%v, want true", failed, err)
	}
	command, err := st.CommandByID(ctx, commandID)
	if err != nil {
		t.Fatal(err)
	}
	if command.Status != CommandStatusFailed || command.Error != "apply failed" {
		t.Fatalf("command = %+v, want failed with reason", command)
	}
	if again, err := st.MarkCommandFailedWithError(ctx, commandID, "late"); err != nil || again {
		t.Fatalf("duplicate failure = %v err=%v, want false", again, err)
	}
	if command, _ := st.CommandByID(ctx, commandID); command.Error != "apply failed" {
		t.Fatalf("terminal error overwritten: %q", command.Error)
	}
}

func TestStaleSentCommandsAndPendingEndpointApplyQuery(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, ServerDraft{
		Alias: "srv", Address: "srv.example.com", BootstrapToken: "tok",
		MachineType: MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	apply := json.RawMessage(`{"endpoint_id":7,"config":{},"clients":null,"routes":null}`)
	requestID := shared.NewMessageID()
	commandID, err := st.EnqueueCommand(ctx, requestID, requestID, serverID, shared.TypeApplySharedEndpoint, apply)
	if err != nil {
		t.Fatal(err)
	}
	// queued 视为待执行命令。
	pending, err := st.HasPendingApplySharedEndpoint(ctx, serverID, 7)
	if err != nil || !pending {
		t.Fatalf("queued endpoint command pending=%v err=%v", pending, err)
	}
	if pending, err := st.HasPendingApplySharedEndpoint(ctx, serverID, 8); err != nil || pending {
		t.Fatalf("different endpoint pending=%v err=%v", pending, err)
	}
	if err := st.MarkCommandSent(ctx, commandID); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.HasPendingApplySharedEndpoint(ctx, serverID, 7); err != nil || !pending {
		t.Fatalf("sent endpoint command pending=%v err=%v", pending, err)
	}
	if cmds, err := st.StaleSentCommands(ctx, time.Now().Add(time.Hour), 10); err != nil || len(cmds) != 1 || cmds[0].ID != commandID {
		t.Fatalf("stale sent commands = %+v, %v", cmds, err)
	}
	if cmds, err := st.StaleSentCommands(ctx, time.Now().Add(-time.Hour), 10); err != nil || len(cmds) != 0 {
		t.Fatalf("fresh sent should not be stale: %+v, %v", cmds, err)
	}
	requeued, err := st.RequeueSentCommand(ctx, commandID, 1)
	if err != nil || !requeued {
		t.Fatalf("requeue sent command = %v, %v", requeued, err)
	}
	if ok, err := st.MarkCommandAcked(ctx, commandID); err != nil || !ok {
		t.Fatalf("ack requeued command = %v, %v", ok, err)
	}
	if pending, err := st.HasPendingApplySharedEndpoint(ctx, serverID, 7); err != nil || pending {
		t.Fatalf("terminal endpoint command still pending=%v err=%v", pending, err)
	}
}

func TestStaleSentCommandsByPolicyServerWideLongAndStarvation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	longServer, err := st.CreateServer(ctx, ServerDraft{
		Alias: "long", Address: "long.example.com", BootstrapToken: "tok-long",
		MachineType: MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	shortServer, err := st.CreateServer(ctx, ServerDraft{
		Alias: "short", Address: "short.example.com", BootstrapToken: "tok-short",
		MachineType: MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	enqueueSent := func(serverID int64, typ string, data json.RawMessage, age time.Duration) int64 {
		reqID := shared.NewMessageID()
		id, err := st.EnqueueCommand(ctx, reqID, reqID, serverID, typ, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkCommandSent(ctx, id); err != nil {
			t.Fatal(err)
		}
		old := time.Now().UTC().Add(-age).Format(sqliteTimestampLayout)
		if _, err := st.db.Exec(`UPDATE commands SET updated_at=? WHERE id=?`, old, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 120 条未超时长命令排在旧 LIMIT 100 候选前，验证 SQL 过滤避免饥饿。
	for i := 0; i < 120; i++ {
		enqueueSent(longServer, shared.TypeUpgradeXray, json.RawMessage(`{}`), 4*time.Minute)
	}
	longID := enqueueSent(longServer, shared.TypeUpgradeXray, json.RawMessage(`{}`), 3*time.Minute)
	normalLongServerID := enqueueSent(longServer, shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`), 3*time.Minute)
	normalShortServerID := enqueueSent(shortServer, shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`), 3*time.Minute)
	now := time.Now().UTC()
	longTypes := []string{shared.TypeUpgradeXray, shared.TypeUpgradeAgent, shared.TypeServerTestRun, shared.TypeRebuildXray}
	cmds, err := st.StaleSentCommandsByPolicy(ctx, now.Add(-2*time.Minute), now.Add(-20*time.Minute), longTypes, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 1 || cmds[0].ID != normalShortServerID {
		t.Fatalf("policy stale commands = %+v, want only short-server normal command %d", cmds, normalShortServerID)
	}
	for _, cmd := range cmds {
		if cmd.ID == longID || cmd.ID == normalLongServerID {
			t.Fatalf("unexpected stale command on long-blocked server: %+v", cmd)
		}
	}
	// 长命令本身超过 20 分钟长超时后才 stale；同服务器 3 分钟普通命令仍受 20 分钟提升保护。
	oldLong := now.Add(-25 * time.Minute).Format(sqliteTimestampLayout)
	if _, err := st.db.Exec(`UPDATE commands SET updated_at=? WHERE id=?`, oldLong, longID); err != nil {
		t.Fatal(err)
	}
	cmds, err = st.StaleSentCommandsByPolicy(ctx, now.Add(-2*time.Minute), now.Add(-20*time.Minute), longTypes, 100)
	if err != nil {
		t.Fatal(err)
	}
	foundLong, foundNormalLong, foundShort := false, false, false
	for _, cmd := range cmds {
		switch cmd.ID {
		case longID:
			foundLong = true
		case normalLongServerID:
			foundNormalLong = true
		case normalShortServerID:
			foundShort = true
		}
	}
	if !foundLong || foundNormalLong || !foundShort {
		t.Fatalf("stale policy long=%v normalLong=%v short=%v cmds=%+v", foundLong, foundNormalLong, foundShort, cmds)
	}
}
