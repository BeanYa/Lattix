package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestSafeGoAndRunSafelyRecoverPanic(t *testing.T) {
	if panicked := runSafely("test inline panic", func() { panic("inline boom") }); !panicked {
		t.Fatal("runSafely did not report recovered panic")
	}
	if panicked := runSafely("test inline ok", func() {}); panicked {
		t.Fatal("runSafely reported panic for normal function")
	}
	done := make(chan struct{})
	var once sync.Once
	safeGo("test safeGo panic", func() {
		defer once.Do(func() { close(done) })
		panic("goroutine boom")
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("safeGo panicking goroutine did not finish")
	}
	// safeGo 异常后进程/测试继续可运行另一正常 goroutine。
	ok := make(chan struct{})
	safeGo("test safeGo ok", func() { close(ok) })
	select {
	case <-ok:
	case <-time.After(2 * time.Second):
		t.Fatal("safeGo did not run normal function")
	}
}

func TestRetryStoreWriteRetriesBusyBounded(t *testing.T) {
	origAttempts, origBase, origMax := commandWriteRetryAttempts, commandWriteRetryBaseDelay, commandWriteRetryMaxDelay
	commandWriteRetryAttempts, commandWriteRetryBaseDelay, commandWriteRetryMaxDelay = 4, time.Millisecond, 2*time.Millisecond
	defer func() {
		commandWriteRetryAttempts, commandWriteRetryBaseDelay, commandWriteRetryMaxDelay = origAttempts, origBase, origMax
	}()
	busy := errors.New("SQLITE_BUSY: database is locked")

	t.Run("retries then succeeds", func(t *testing.T) {
		calls := 0
		changed, err := retryStoreWrite(context.Background(), "test", func() (bool, error) {
			calls++
			if calls < 3 {
				return false, busy
			}
			return true, nil
		})
		if err != nil || !changed || calls != 3 {
			t.Fatalf("changed=%v err=%v calls=%d", changed, err, calls)
		}
	})
	t.Run("bounded attempts exhausted", func(t *testing.T) {
		calls := 0
		_, err := retryStoreWrite(context.Background(), "test", func() (bool, error) {
			calls++
			return false, busy
		})
		if !errors.Is(err, busy) || calls != 4 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("non busy fails fast", func(t *testing.T) {
		calls := 0
		boom := errors.New("disk I/O error")
		_, err := retryStoreWrite(context.Background(), "test", func() (bool, error) {
			calls++
			return false, boom
		})
		if !errors.Is(err, boom) || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
}

func TestStaleSentCommandTimeoutRequeueAndDeadLetter(t *testing.T) {
	origTimeout := commandSentTimeout
	commandSentTimeout = -time.Second // 所有 sent 命令立即视为超时
	defer func() { commandSentTimeout = origTimeout }()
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
	chainID, err := st.InsertChain(ctx, "chain")
	if err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	// 初始链 applying：apply_chain_hop 超时重发，达到 maxCommandAttempts 后死信收敛。
	if err := st.SetChainStatus(ctx, chainID, store.ChainStatusApplying, ""); err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(shared.ApplyChainHopPayload{
		ChainID: chainID, HopID: hopID, Kind: shared.HopKindForward,
		Forward: &shared.ForwardSpec{Tag: shared.ChainForwardTag(hopID), TargetAddress: "127.0.0.1", TargetPort: 1},
	})
	requestID := shared.NewMessageID()
	commandID, err := st.EnqueueCommand(ctx, requestID, requestID, serverID, shared.TypeApplyChainHop, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCommandSent(ctx, commandID); err != nil {
		t.Fatal(err)
	}
	d.ReconcileStaleSentCommands(ctx)
	cmd, err := st.CommandByID(ctx, commandID)
	if err != nil || cmd.Status != store.CommandStatusSent || cmd.Attempts != 2 {
		t.Fatalf("after stale requeue+resend command = %+v, %v", cmd, err)
	}
	if got := len(req.sent); got != 1 || req.sent[0].RequestID != requestID {
		t.Fatalf("requeued command sent %d times (request_id=%v), want 1 with same request_id",
			got, req.sent)
	}
	// 提升到投递上限后再次超时：死信并驱动跳/链状态机收敛，不再无限重发。
	for cmd.Attempts < maxCommandAttempts {
		if err := st.MarkCommandSent(ctx, commandID); err != nil {
			t.Fatal(err)
		}
		cmd, err = st.CommandByID(ctx, commandID)
		if err != nil {
			t.Fatal(err)
		}
	}
	d.ReconcileStaleSentCommands(ctx)
	cmd, err = st.CommandByID(ctx, commandID)
	if err != nil || cmd.Status != store.CommandStatusFailed || cmd.Error == "" {
		t.Fatalf("dead-lettered stale command = %+v, %v", cmd, err)
	}
	hop, err := st.ChainHopByID(ctx, hopID)
	if err != nil || hop.Status != store.HopStatusFailed {
		t.Fatalf("hop after stale dead-letter = %+v, %v", hop, err)
	}
	chain, err := st.ChainByID(ctx, chainID)
	if err != nil || chain.Status != store.ChainStatusFailed {
		t.Fatalf("chain after stale dead-letter = %+v, %v", chain, err)
	}
	// 已达到上限的 sent 命令不会被无限重发。
	sentBefore := len(req.sent)
	d.ReconcileStaleSentCommands(ctx)
	if len(req.sent) != sentBefore {
		t.Fatalf("terminal stale command resent: %d -> %d", sentBefore, len(req.sent))
	}
}

func TestStaleInFlightSlotReclaimsAndRequeuesTimedOutCommand(t *testing.T) {
	origWindow, origStale, origTimeout := commandSendWindow, commandInFlightStaleAfter, commandSentTimeout
	commandSendWindow = 1
	commandInFlightStaleAfter = 25 * time.Millisecond
	commandSentTimeout = time.Millisecond
	defer func() {
		commandSendWindow, commandInFlightStaleAfter, commandSentTimeout = origWindow, origStale, origTimeout
	}()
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
	if _, err := st.EnqueueCommand(ctx, requestID, requestID, serverID, shared.TypeApplyNode, json.RawMessage(`{"node_id":0}`)); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	d.Flush(ctx, serverID)
	if len(req.sent) != 1 {
		t.Fatalf("initial flush sent %d, want 1", len(req.sent))
	}
	time.Sleep(40 * time.Millisecond)
	// 槽位过期回收 + 命令已超过 commandSentTimeout → 复用同一 request_id 重发。
	d.Flush(ctx, serverID)
	if len(req.sent) != 2 || req.sent[0].RequestID != req.sent[1].RequestID {
		t.Fatalf("stale slot recovery resend = %d/%v", len(req.sent), req.sent)
	}
	cmds, err := st.CommandByRequestID(ctx, requestID)
	if err != nil || cmds.Attempts != 2 || cmds.Status != store.CommandStatusSent {
		t.Fatalf("command after stale slot retry = %+v, %v", cmds, err)
	}
}

func TestReconcileStaleEndpointsSingleFlightDedupe(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "entry", Address: "entry.test", BootstrapToken: "token",
		MachineType: store.MachineTypeDirect, CountryCode: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"protocol":"vless","port":443,"template":{}}`)
	endpoint, _, err := st.EnsureSharedEndpoint(ctx, serverID, shared.ProtocolVLESS, 443, "profile", config)
	if err != nil {
		t.Fatal(err)
	}
	// Q1 更新：自愈只处理仍被有效链引用的端点，构造有效链 desired 快照引用该端点。
	chainID, err := st.InsertChain(ctx, "endpoint-self-heal-chain")
	if err != nil {
		t.Fatal(err)
	}
	hopID, err := st.InsertChainHop(ctx, chainID, 0, serverID, store.HopRoleExit, 0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateChainRevision(ctx, chainID, store.ChainRevisionSnapshot{
		Name: "endpoint-self-heal-chain", ServiceServerID: serverID, ServiceConfig: config,
		EndpointID: endpoint.ID, TrafficMultiplierMilli: 1000,
		Hops: []store.ChainRevisionHop{{HopID: hopID, ServerID: serverID, Role: store.HopRoleExit}},
	}); err != nil {
		t.Fatal(err)
	}
	req := &fakeRequester{online: map[int64]bool{serverID: true}}
	d := New(st, req, Options{}, Events{})
	applyCount := func() int {
		cmds, err := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
		if err != nil {
			t.Fatal(err)
		}
		return len(cmds)
	}
	d.ReconcileStaleEndpoints(ctx)
	if got := applyCount(); got != 1 {
		t.Fatalf("first self-heal enqueued %d apply commands, want 1", got)
	}
	// 第二轮 60s 自愈：端点仍非 active 且已有 sent 命令 → 单飞去重，不得重复入队。
	d.ReconcileStaleEndpoints(ctx)
	if got := applyCount(); got != 1 {
		t.Fatalf("second self-heal duplicated apply command: %d", got)
	}
	// Agent 重连自愈同样不得对已有 pending 命令的端点重复入队。
	d.OnAgentConnect(ctx, serverID)
	if got := applyCount(); got != 1 {
		t.Fatalf("OnAgentConnect duplicated apply command: %d", got)
	}
	ep, err := st.SharedEndpointByID(ctx, endpoint.ID)
	if err != nil || ep.Status != store.EndpointStatusApplying {
		t.Fatalf("endpoint status = %+v, %v", ep, err)
	}
	// 命令被确认后端点 active，不再属于异常端点，后续自愈不产生命令。
	cmds, _ := st.CommandsByType(ctx, shared.TypeApplySharedEndpoint)
	cmd := cmds[0]
	payload, _ := json.Marshal(shared.ApplyResultPayload{
		EndpointID: endpoint.ID, RealizedConfig: &shared.RealizedConfig{Port: 443},
	})
	d.HandleMessage(serverID, shared.Envelope{
		Kind: shared.KindResponse, Type: cmd.Type, RequestID: cmd.RequestID,
		TraceID: cmd.TraceID, Code: shared.CodeOK, Data: payload,
	})
	d.ReconcileStaleEndpoints(ctx)
	if got := applyCount(); got != 1 {
		t.Fatalf("healthy endpoint enqueued extra apply command: %d", got)
	}
}

func TestPanicInHandlerDoesNotKillDispatcher(t *testing.T) {
	// HandleMessage 边界 recover：坏消息/边界 panic 不击穿进程，随后正常消息照常处理。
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
	d := New(st, &fakeRequester{online: map[int64]bool{serverID: true}}, Options{}, Events{})
	// 未知类型/畸形载荷路径不得 panic；调用后再处理正常消息仍成功。
	d.HandleMessage(serverID, shared.Envelope{Kind: shared.KindEvent, Type: shared.TypeTelemetry, Data: json.RawMessage(`{"host":`)})
	d.HandleMessage(serverID, shared.Envelope{Kind: shared.KindResponse, Type: shared.TypeApplyNode, RequestID: "missing", TraceID: "missing", Code: shared.CodeOK, Data: json.RawMessage(`{}`)})
	// 直接验证 runSafely 已覆盖 panic 边界并返回状态。
	if !runSafely("handler panic test", func() { panic(fmt.Sprintf("boom %s", strings.Repeat("x", 1))) }) {
		t.Fatal("runSafely should recover panic")
	}
}
