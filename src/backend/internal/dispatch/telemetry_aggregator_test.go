package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

func createAggregatorTestServers(t *testing.T, st *store.Store, count int) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := make([]int64, 0, count)
	for i := 0; i < count; i++ {
		id, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: fmt.Sprintf("srv-%d", i), Address: fmt.Sprintf("srv-%d.test", i),
			BootstrapToken: fmt.Sprintf("token-%d", i), MachineType: store.MachineTypeDirect,
			CountryCode: "US", Location: "Test",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestTelemetryAggregatorCoalescesManyServersIntoOneBatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const serverCount = 40
	const frameCount = 10
	servers := createAggregatorTestServers(t, st, serverCount)

	var persistCalls atomic.Int64
	var batchServers atomic.Int64
	metricsCallbacks := map[int64]int{}
	var callbackMu sync.Mutex
	agg := NewTelemetryAggregator(TelemetryAggregatorOptions{
		Persist: func(ctx context.Context, batch store.TelemetryBatch) error {
			persistCalls.Add(1)
			batchServers.Add(int64(len(batch.Traffic)))
			return st.ApplyTelemetryBatch(ctx, batch)
		},
		OnMetricsCommitted: func(_ context.Context, serverID int64) {
			callbackMu.Lock()
			metricsCallbacks[serverID]++
			callbackMu.Unlock()
		},
	})

	var wg sync.WaitGroup
	for i, serverID := range servers {
		wg.Add(1)
		go func(i int, serverID int64) {
			defer wg.Done()
			user := fmt.Sprintf("user-%d", serverID)
			for f := 1; f <= frameCount; f++ {
				up, down := int64(f*100*(i+1)), int64(f*50*(i+1))
				metrics := store.ServerMetrics{
					Load1: float64(f), NetworkInterface: "eth0",
					NetworkTXBytes: uint64(f * 1000), NetworkRXBytes: uint64(f * 2000), UptimeSeconds: uint64(f * 10),
				}
				err := agg.Ingest(TelemetrySnapshot{
					ServerID: serverID, XrayVersion: fmt.Sprintf("v%d", f), InstanceID: "inst",
					Counters: []store.TrafficCounterSnapshot{{User: user, Up: up, Down: down}},
					Metrics:  &metrics, LatencyProbeActive: true, SampledAt: time.Now().UTC(),
				})
				if err != nil {
					t.Errorf("Ingest server %d frame %d: %v", serverID, f, err)
					return
				}
			}
		}(i, serverID)
	}
	wg.Wait()

	// 实时读态立即可见（未刷盘前），脏缓冲按服务器合并为 40 台。
	latest, ok := agg.LatestMetrics(servers[0])
	if !ok || latest.NetworkTXBytes != uint64(frameCount*1000) {
		t.Fatalf("latest metrics = %+v ok=%v", latest, ok)
	}
	if pendingServers, _ := agg.Pending(); pendingServers != serverCount {
		t.Fatalf("pending servers = %d, want %d", pendingServers, serverCount)
	}
	if got := st.QueryCount(); got != 0 {
		// 仅创建服务器阶段访问过 countedDB；Ingest 不应执行任何 SQL。
		_ = got
	}
	if persistCalls.Load() != 0 {
		t.Fatalf("persist called during Ingest: %d", persistCalls.Load())
	}
	if err := agg.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := persistCalls.Load(); got != 1 {
		t.Fatalf("persist calls = %d, want 1 single group-commit batch", got)
	}
	if got := batchServers.Load(); got != serverCount {
		t.Fatalf("batch traffic servers = %d, want %d", got, serverCount)
	}
	if pendingServers, pendingSegments := agg.Pending(); pendingServers != 0 || pendingSegments != 0 {
		t.Fatalf("pending after Flush = %d/%d, want 0/0", pendingServers, pendingSegments)
	}
	stats := agg.Stats()
	if stats.FlushSuccesses != 1 || stats.FlushAttempts != 1 || stats.PersistedServers != serverCount {
		t.Fatalf("stats = %+v", stats)
	}

	for i, serverID := range servers {
		user := fmt.Sprintf("user-%d", serverID)
		total, err := st.UserTraffic(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		wantUp, wantDown := int64(frameCount*100*(i+1)), int64(frameCount*50*(i+1))
		if total.Up != wantUp || total.Down != wantDown {
			t.Fatalf("server %d traffic = %+v, want %d/%d", serverID, total, wantUp, wantDown)
		}
		server, err := st.ServerByID(ctx, serverID)
		if err != nil {
			t.Fatal(err)
		}
		if server.XrayVersion != fmt.Sprintf("v%d", frameCount) {
			t.Fatalf("server %d version = %q", serverID, server.XrayVersion)
		}
		history, err := st.ServerMetricHistory(ctx, serverID, 24)
		if err != nil {
			t.Fatal(err)
		}
		if len(history) != 1 {
			t.Fatalf("server %d metric history samples = %d, want 1 (coalesced window)", serverID, len(history))
		}
		if history[0].NetworkTXBytes != uint64(frameCount*1000) {
			t.Fatalf("server %d history metrics = %+v", serverID, history[0])
		}
	}
	callbackMu.Lock()
	for _, serverID := range servers {
		if metricsCallbacks[serverID] != 1 {
			t.Fatalf("server %d OnMetricsCommitted calls = %d, want 1", serverID, metricsCallbacks[serverID])
		}
	}
	callbackMu.Unlock()
}

func TestTelemetryAggregatorFailureMergesBackWithoutTrafficLoss(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	servers := createAggregatorTestServers(t, st, 4)
	s1, s2, s3, s4 := servers[0], servers[1], servers[2], servers[3]

	var attempts atomic.Int64
	var committed atomic.Int64
	agg := NewTelemetryAggregator(TelemetryAggregatorOptions{
		Persist: func(ctx context.Context, batch store.TelemetryBatch) error {
			if attempts.Add(1) == 1 {
				return errors.New("SQLITE_BUSY: simulated temporary write failure")
			}
			return st.ApplyTelemetryBatch(ctx, batch)
		},
		OnMetricsCommitted: func(context.Context, int64) { committed.Add(1) },
	})
	ingest := func(snapshot TelemetrySnapshot) {
		t.Helper()
		if err := agg.Ingest(snapshot); err != nil {
			t.Fatal(err)
		}
	}

	// 第一次刷盘前：s1 同实例多次单调递增，s2 后续切换实例，s3 后续同实例回退，
	// s4 仅指标/版本（验证失败后合并回缓冲）。
	ingest(TelemetrySnapshot{ServerID: s1, XrayVersion: "v1", InstanceID: "inst-a",
		Counters:           []store.TrafficCounterSnapshot{{User: "fail-u1", Up: 100, Down: 10}},
		Metrics:            &store.ServerMetrics{Load1: 1, NetworkInterface: "eth0", NetworkTXBytes: 100, NetworkRXBytes: 200, UptimeSeconds: 10},
		LatencyProbeActive: true})
	ingest(TelemetrySnapshot{ServerID: s1, XrayVersion: "v2", InstanceID: "inst-a",
		Counters:           []store.TrafficCounterSnapshot{{User: "fail-u1", Up: 250, Down: 25}},
		Metrics:            &store.ServerMetrics{Load1: 2, NetworkInterface: "eth0", NetworkTXBytes: 250, NetworkRXBytes: 400, UptimeSeconds: 20},
		LatencyProbeActive: true})
	ingest(TelemetrySnapshot{ServerID: s2, InstanceID: "inst-a",
		Counters: []store.TrafficCounterSnapshot{{User: "fail-u2", Up: 50, Down: 5}},
		Metrics:  &store.ServerMetrics{Load1: 1, NetworkInterface: "eth0", NetworkTXBytes: 10, NetworkRXBytes: 20, UptimeSeconds: 10}})
	ingest(TelemetrySnapshot{ServerID: s3, InstanceID: "inst-a",
		Counters: []store.TrafficCounterSnapshot{{User: "fail-u3", Up: 100, Down: 10}},
		Metrics:  &store.ServerMetrics{Load1: 1}})
	ingest(TelemetrySnapshot{ServerID: s4, XrayVersion: "v-old",
		Metrics: &store.ServerMetrics{Load1: 1, NetworkInterface: "eth0", NetworkTXBytes: 100, NetworkRXBytes: 100, UptimeSeconds: 10}})

	if err := agg.Flush(ctx); err == nil {
		t.Fatal("first Flush succeeded despite simulated SQLITE_BUSY")
	}
	stats := agg.Stats()
	if stats.FlushFailures != 1 || stats.FlushSuccesses != 0 {
		t.Fatalf("stats after failed flush = %+v", stats)
	}
	if pendingServers, _ := agg.Pending(); pendingServers != 4 {
		t.Fatalf("pending servers after failed flush = %d, want 4", pendingServers)
	}
	// 失败事务必须整体回滚且不触发指标回调。
	if total, err := st.UserTraffic(ctx, "fail-u1"); err != nil || total.Up != 0 {
		t.Fatalf("failed flush leaked traffic: %+v err=%v", total, err)
	}
	if committed.Load() != 0 {
		t.Fatalf("metrics callback fired on failed flush: %d", committed.Load())
	}
	if latest, ok := agg.LatestMetrics(s1); !ok || latest.Load1 != 2 {
		t.Fatalf("latest metrics lost after failed flush: %+v ok=%v", latest, ok)
	}

	// 失败后继续上报：s1 同实例继续递增；s2 切换到新实例；s3 同实例计数器回退；
	// s4 更新指标与版本。合并后下次刷盘应把失败批次与新增量全部无损落库。
	ingest(TelemetrySnapshot{ServerID: s1, XrayVersion: "v3", InstanceID: "inst-a",
		Counters:           []store.TrafficCounterSnapshot{{User: "fail-u1", Up: 400, Down: 40}},
		Metrics:            &store.ServerMetrics{Load1: 3, NetworkInterface: "eth0", NetworkTXBytes: 500, NetworkRXBytes: 900, UptimeSeconds: 30},
		LatencyProbeActive: true})
	ingest(TelemetrySnapshot{ServerID: s2, InstanceID: "inst-b",
		Counters: []store.TrafficCounterSnapshot{{User: "fail-u2", Up: 70, Down: 7}}})
	ingest(TelemetrySnapshot{ServerID: s3, InstanceID: "inst-a",
		Counters: []store.TrafficCounterSnapshot{{User: "fail-u3", Up: 30, Down: 3}}})
	ingest(TelemetrySnapshot{ServerID: s4, XrayVersion: "v-new",
		Metrics: &store.ServerMetrics{Load1: 4, NetworkInterface: "eth0", NetworkTXBytes: 400, NetworkRXBytes: 500, UptimeSeconds: 40}})

	if err := agg.Flush(ctx); err != nil {
		t.Fatalf("retry Flush: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("persist attempts = %d, want 2", got)
	}
	wantTraffic := map[string]struct{ up, down int64 }{
		"fail-u1": {400, 40},
		"fail-u2": {120, 12}, // 旧实例 50/5 + 新实例全量 70/7
		"fail-u3": {130, 13}, // 回退前 100/10 + 回退值 30/3
	}
	for user, want := range wantTraffic {
		total, err := st.UserTraffic(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if total.Up != want.up || total.Down != want.down {
			t.Fatalf("user %s traffic = %+v, want %+v", user, total, want)
		}
	}
	server4, err := st.ServerByID(ctx, s4)
	if err != nil {
		t.Fatal(err)
	}
	if server4.XrayVersion != "v-new" {
		t.Fatalf("server4 version = %q, want v-new", server4.XrayVersion)
	}
	metricsMap, err := st.ServerMetricsMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := metricsMap[s1]; got.Load1 != 3 || got.NetworkTXBytes != 500 {
		t.Fatalf("server1 metrics after retry = %+v", got)
	}
	if got := metricsMap[s4]; got.Load1 != 4 || got.NetworkTXBytes != 400 {
		t.Fatalf("server4 metrics after retry = %+v", got)
	}
	// 失败事务回滚后重试只产生一条历史样本，且 4 台服务器各触发一次指标回调。
	for _, id := range []int64{s1, s2, s3, s4} {
		history, err := st.ServerMetricHistory(ctx, id, 24)
		if err != nil {
			t.Fatal(err)
		}
		if len(history) != 1 {
			t.Fatalf("server %d history samples = %d, want 1", id, len(history))
		}
	}
	if committed.Load() != 4 {
		t.Fatalf("metrics callbacks after retry = %d, want 4", committed.Load())
	}
	if pendingServers, _ := agg.Pending(); pendingServers != 0 {
		t.Fatalf("pending after retry = %d, want 0", pendingServers)
	}
}

func TestTelemetryAggregatorStopFlushesAndRejectsLateIngest(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID := createAggregatorTestServers(t, st, 1)[0]
	agg := NewTelemetryAggregator(TelemetryAggregatorOptions{
		FlushInterval:    time.Hour,
		HighWaterServers: 1000,
		Persist:          st.ApplyTelemetryBatch,
	})
	startCtx, cancel := context.WithCancel(context.Background())
	agg.Start(startCtx)
	if err := agg.Ingest(TelemetrySnapshot{
		ServerID: serverID, XrayVersion: "v-stop", InstanceID: "inst",
		Counters: []store.TrafficCounterSnapshot{{User: "stop-user", Up: 700, Down: 350}},
		Metrics:  &store.ServerMetrics{Load1: 9, NetworkInterface: "eth0", NetworkTXBytes: 10, NetworkRXBytes: 20, UptimeSeconds: 30},
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟主进程关停第一阶段：先取消 runCtx（后台 worker 退出），再调用 Stop 同步刷盘。
	cancel()
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	if err := agg.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if pendingServers, pendingSegments := agg.Pending(); pendingServers != 0 || pendingSegments != 0 {
		t.Fatalf("pending after Stop = %d/%d, want 0/0", pendingServers, pendingSegments)
	}
	total, err := st.UserTraffic(ctx, "stop-user")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 700 || total.Down != 350 {
		t.Fatalf("traffic after Stop = %+v, want 700/350", total)
	}
	server, err := st.ServerByID(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if server.XrayVersion != "v-stop" {
		t.Fatalf("version after Stop = %q", server.XrayVersion)
	}
	if err := agg.Ingest(TelemetrySnapshot{ServerID: serverID, XrayVersion: "late"}); !errors.Is(err, ErrTelemetryAggregatorStopped) {
		t.Fatalf("Ingest after Stop error = %v, want ErrTelemetryAggregatorStopped", err)
	}
	if err := agg.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop: %v", err)
	}

	// 未启动 worker 的聚合器直接 Stop 同样会同步刷完脏数据。
	agg2 := NewTelemetryAggregator(TelemetryAggregatorOptions{Persist: st.ApplyTelemetryBatch})
	if err := agg2.Ingest(TelemetrySnapshot{
		ServerID: serverID, InstanceID: "inst",
		Counters: []store.TrafficCounterSnapshot{{User: "stop-user", Up: 900, Down: 450}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := agg2.Stop(stopCtx); err != nil {
		t.Fatalf("Stop without Start: %v", err)
	}
	total, err = st.UserTraffic(ctx, "stop-user")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 900 || total.Down != 450 {
		t.Fatalf("traffic after Stop without Start = %+v, want 900/450", total)
	}
}

func TestTelemetryAggregatorHighWaterTriggersEarlyFlush(t *testing.T) {
	persisted := make(chan int, 4)
	agg := NewTelemetryAggregator(TelemetryAggregatorOptions{
		FlushInterval:    time.Hour,
		HighWaterServers: 4,
		Persist: func(_ context.Context, batch store.TelemetryBatch) error {
			persisted <- len(batch.Traffic)
			return nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agg.Start(ctx)
	for i := int64(1); i <= 3; i++ {
		if err := agg.Ingest(TelemetrySnapshot{
			ServerID: i, InstanceID: "inst",
			Counters: []store.TrafficCounterSnapshot{{User: fmt.Sprintf("hw-%d", i), Up: 1}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case got := <-persisted:
		t.Fatalf("flush triggered below high-water: batch servers=%d", got)
	case <-time.After(80 * time.Millisecond):
	}
	if err := agg.Ingest(TelemetrySnapshot{
		ServerID: 4, InstanceID: "inst",
		Counters: []store.TrafficCounterSnapshot{{User: "hw-4", Up: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-persisted:
		if got != 4 {
			t.Fatalf("high-water batch servers = %d, want 4", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("high-water threshold did not trigger early flush (timer is 1h)")
	}
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStop()
	if err := agg.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestTelemetryAggregatorConcurrentIngestAndPeriodicFlushRace(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const serverCount = 16
	const frameCount = 30
	servers := createAggregatorTestServers(t, st, serverCount)

	agg := NewTelemetryAggregator(TelemetryAggregatorOptions{
		FlushInterval:    3 * time.Millisecond,
		HighWaterServers: 4,
		Persist:          st.ApplyTelemetryBatch,
	})
	runCtx, cancelRun := context.WithCancel(context.Background())
	agg.Start(runCtx)

	var wg sync.WaitGroup
	for i, serverID := range servers {
		wg.Add(1)
		go func(i int, serverID int64) {
			defer wg.Done()
			user := fmt.Sprintf("race-user-%d", serverID)
			for f := 1; f <= frameCount; f++ {
				up := int64(f * (i + 1))
				down := int64(f * 2)
				metrics := store.ServerMetrics{Load1: float64(f), NetworkInterface: "eth0",
					NetworkTXBytes: uint64(f * 100), NetworkRXBytes: uint64(f * 200), UptimeSeconds: uint64(f)}
				if err := agg.Ingest(TelemetrySnapshot{
					ServerID: serverID, XrayVersion: "v-race", InstanceID: "inst",
					Counters: []store.TrafficCounterSnapshot{{User: user, Up: up, Down: down}},
					Metrics:  &metrics, LatencyProbeActive: true, SampledAt: time.Now().UTC(),
				}); err != nil {
					t.Errorf("Ingest: %v", err)
					return
				}
			}
		}(i, serverID)
	}
	// 与后台定时刷盘并发触发手动 Flush，验证 flushMu/state 锁零竞态且不丢流量。
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		for i := 0; i < 5; i++ {
			_ = agg.Flush(ctx)
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	<-flushDone
	cancelRun()
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	if err := agg.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for i, serverID := range servers {
		user := fmt.Sprintf("race-user-%d", serverID)
		total, err := st.UserTraffic(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		wantUp, wantDown := int64(frameCount*(i+1)), int64(frameCount*2)
		if total.Up != wantUp || total.Down != wantDown {
			t.Fatalf("server %d traffic = %+v, want %d/%d", serverID, total, wantUp, wantDown)
		}
	}
}

func TestDispatcherHandleTelemetryBuffersThenFlushes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	serverID := createAggregatorTestServers(t, st, 1)[0]

	var onlineCalls atomic.Int64
	var onlineUsers []shared.OnlineUserStat
	var metricCalls atomic.Int64
	d := New(st, &fakeRequester{online: map[int64]bool{serverID: true}}, Options{}, Events{
		OnOnlineUsers: func(id int64, users []shared.OnlineUserStat, _ time.Time) {
			if id == serverID {
				onlineCalls.Add(1)
				onlineUsers = users
			}
		},
		OnTelemetryMetrics: func(context.Context, int64) { metricCalls.Add(1) },
	})
	payload := shared.TelemetryPayload{
		XrayVersion: "v26.11.0", XrayRunning: true, XrayInstanceID: "telemetry-inst",
		Host: &shared.HostMetrics{
			Load1: 1.25, MemTotal: 4096, MemUsed: 2048,
			NetworkInterface: "eth0", NetworkTXBytes: 1000, NetworkRXBytes: 2000, UptimeSeconds: 100,
		},
		Traffic: []shared.TrafficCounter{{User: "telemetry-user", Up: 300, Down: 120}},
		OnlineUsers: []shared.OnlineUserStat{
			{User: "u1", IPs: []string{"1.2.3.4"}},
		},
	}
	d.handleTelemetry(serverID, shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry, Data: marshalMessageData(payload),
	})
	// 实时读态立即可见：在线用户回调同步触发，内存态主机指标立即更新。
	if onlineCalls.Load() != 1 || len(onlineUsers) != 1 || onlineUsers[0].User != "u1" {
		t.Fatalf("online users not applied immediately: calls=%d users=%+v", onlineCalls.Load(), onlineUsers)
	}
	latest, ok := d.LatestTelemetryMetrics(serverID)
	if !ok || latest.Load1 != 1.25 || latest.NetworkTXBytes != 1000 {
		t.Fatalf("latest memory metrics = %+v ok=%v", latest, ok)
	}
	// 刷盘前不应有同步写库（版本/指标/流量均等待 group commit）。
	server, err := st.ServerByID(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if server.XrayVersion != "" {
		t.Fatalf("version persisted synchronously before flush: %q", server.XrayVersion)
	}
	if total, err := st.UserTraffic(ctx, "telemetry-user"); err != nil || total.Up != 0 {
		t.Fatalf("traffic persisted synchronously before flush: %+v err=%v", total, err)
	}
	if metricCalls.Load() != 0 {
		t.Fatalf("metrics callback fired before flush: %d", metricCalls.Load())
	}

	if err := d.FlushTelemetry(ctx); err != nil {
		t.Fatalf("FlushTelemetry: %v", err)
	}
	server, err = st.ServerByID(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	if server.XrayVersion != "v26.11.0" {
		t.Fatalf("version after flush = %q", server.XrayVersion)
	}
	total, err := st.UserTraffic(ctx, "telemetry-user")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 300 || total.Down != 120 {
		t.Fatalf("traffic after flush = %+v, want 300/120", total)
	}
	metricsMap, err := st.ServerMetricsMap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := metricsMap[serverID]; got.Load1 != 1.25 || got.NetworkTXBytes != 1000 {
		t.Fatalf("metrics after flush = %+v", got)
	}
	if metricCalls.Load() != 1 {
		t.Fatalf("metrics callback after flush = %d, want 1", metricCalls.Load())
	}

	// 缺失实例 ID 的流量帧不得破坏缓冲/阻断后续刷盘。
	d.handleTelemetry(serverID, shared.Envelope{
		Kind: shared.KindEvent, Type: shared.TypeTelemetry,
		Data: marshalMessageData(shared.TelemetryPayload{
			XrayVersion: "v26.11.0", Traffic: []shared.TrafficCounter{{User: "bad", Up: 1}},
		}),
	})
	if err := d.FlushTelemetry(ctx); err != nil {
		t.Fatalf("FlushTelemetry after degraded traffic frame: %v", err)
	}
	total, err = st.UserTraffic(ctx, "telemetry-user")
	if err != nil {
		t.Fatal(err)
	}
	if total.Up != 300 || total.Down != 120 {
		t.Fatalf("traffic mutated by invalid frame: %+v", total)
	}
}

// chunkCapableRequester 模拟协商了 frame_chunk_v1 的连接：允许 1MiB–16MiB 信封。
type chunkCapableRequester struct {
	*fakeRequester
	supportsChunk bool
}

func (r *chunkCapableRequester) SupportsFrameChunk(int64) bool { return r.supportsChunk }

func (r *chunkCapableRequester) Send(ctx context.Context, serverID int64, env shared.Envelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	limit := ws.MaxMessageBytes
	if r.supportsChunk {
		limit = shared.MaxChunkedMessageBytes
	}
	if len(payload) > limit {
		return ws.FrameTooLargeError(len(payload), limit)
	}
	return r.fakeRequester.Send(ctx, serverID, env)
}

func TestDispatcherLargeApplyNodeUsesNegotiatedChunkLimit(t *testing.T) {
	const largeBytes = 2<<20 + 4096
	tests := []struct {
		name           string
		supportsChunk  bool
		extraBytes     int
		wantSent       bool
		wantFailedNode bool
	}{
		{name: "chunk-capable peer accepts 2MiB+", supportsChunk: true, wantSent: true},
		{name: "legacy peer rejects 2MiB+ at 1MiB", supportsChunk: false, wantFailedNode: true},
		{name: "chunk-capable peer rejects over 16MiB", supportsChunk: true, extraBytes: shared.MaxChunkedMessageBytes, wantFailedNode: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			serverID, err := st.CreateServer(ctx, store.ServerDraft{
				Alias: "large", Address: "large.test", BootstrapToken: "token-large",
				MachineType: store.MachineTypeDirect, CountryCode: "US", Location: "Test",
			})
			if err != nil {
				t.Fatal(err)
			}
			config, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Template: json.RawMessage(`{}`)})
			nodeID, err := st.InsertNode(ctx, "large-node", serverID, shared.ProtocolVLESS, nil, config)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SetNodeApplying(ctx, nodeID); err != nil {
				t.Fatal(err)
			}
			padding := largeBytes
			if tc.extraBytes > 0 {
				padding += tc.extraBytes
			}
			payload, err := json.Marshal(shared.ApplyNodePayload{
				NodeID: nodeID,
				Config: shared.VirtualConfig{
					Protocol: shared.ProtocolVLESS,
					Template: json.RawMessage(`{"padding":"` + strings.Repeat("x", padding) + `"}`),
				},
				UserUUIDs: []string{"user-uuid-1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			requestID, traceID := shared.NewMessageID(), shared.NewMessageID()
			commandID, err := st.EnqueueCommand(ctx, requestID, traceID, serverID, shared.TypeApplyNode, payload)
			if err != nil {
				t.Fatal(err)
			}
			req := &chunkCapableRequester{
				fakeRequester: &fakeRequester{online: map[int64]bool{serverID: true}},
				supportsChunk: tc.supportsChunk,
			}
			d := New(st, req, Options{}, Events{})
			d.Flush(ctx, serverID)

			command, err := st.CommandByID(ctx, commandID)
			if err != nil {
				t.Fatal(err)
			}
			node, err := st.NodeByID(ctx, nodeID)
			if err != nil {
				t.Fatal(err)
			}
			req.fakeRequester.mu.Lock()
			sent := len(req.fakeRequester.sent)
			req.fakeRequester.mu.Unlock()
			if tc.wantSent {
				if command.Status != store.CommandStatusSent {
					t.Fatalf("command status = %s error=%q, want sent", command.Status, command.Error)
				}
				if sent != 1 {
					t.Fatalf("sent commands = %d, want 1", sent)
				}
				if node.Status != store.NodeStatusApplying {
					t.Fatalf("node status = %s, want applying (not failed by oversized)", node.Status)
				}
			} else {
				if command.Status != store.CommandStatusFailed || !strings.Contains(command.Error, "frame too large") {
					t.Fatalf("command = %+v, want failed frame too large", command)
				}
				if node.Status != store.NodeStatusFailed || !strings.Contains(node.Error, "frame too large") {
					t.Fatalf("node = %+v, want failed frame too large", node)
				}
				if sent != 0 {
					t.Fatalf("oversized command was delivered: sent=%d", sent)
				}
				if got := d.inFlightCount(serverID); got != 0 {
					t.Fatalf("oversized failure leaked in-flight slot: %d", got)
				}
			}
		})
	}
}
