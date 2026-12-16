package panel

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestOnlineUsersTrackerResolvesAccessBatchOutsideLock(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	chainID, _ := newTestEndpointChainStore(t, st, "online-batch")
	userUUID := "11111111-2222-3333-4444-555555555555"
	bobUUID := "11111111-2222-3333-4444-555555555556"
	userID, err := st.InsertUser(ctx, "alice", userUUID, "alice-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	added, _, err := st.SetUserChains(ctx, userID, []int64{chainID})
	if err != nil || len(added) != 1 {
		t.Fatalf("assignment added=%+v err=%v", added, err)
	}
	accessID := added[0].ID

	started := make(chan struct{})
	release := make(chan struct{})
	var batchCalls atomic.Int32
	batch := onlineUserBatchResolver(st)
	tracker := &OnlineUsersTracker{
		resolve: onlineUserResolver(st),
		resolveBatch: func(ids []int64) map[int64]string {
			if batchCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			return batch(ids)
		},
	}
	now := testOnlineNow()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tracker.ApplySnapshot(1, []shared.OnlineUserStat{
			{User: "access:" + strconv.FormatInt(accessID, 10), IPs: []string{"1.1.1.1", "1.1.1.2"}},
			{User: "access:999999", IPs: []string{"3.3.3.3"}},
			{User: bobUUID, IPs: []string{"4.4.4.4"}},
		}, now)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("resolveBatch was not invoked once for the frame")
	}
	// 身份解析（含数据库查询）在 tracker 锁外执行：解析阻塞时其他读请求不应被锁住。
	queryDone := make(chan int, 1)
	go func() { queryDone <- tracker.ConnectionsByUser("nobody", now) }()
	select {
	case got := <-queryDone:
		if got != 0 {
			t.Fatalf("ConnectionsByUser(nobody) = %d, want 0", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ConnectionsByUser blocked while resolveBatch was running (resolution must be outside lock)")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ApplySnapshot did not finish")
	}
	if got := batchCalls.Load(); got != 1 {
		t.Fatalf("resolveBatch calls = %d, want 1 for one frame with multiple access identities", got)
	}
	counts := tracker.ConnectionsByUsers([]string{userUUID, bobUUID, "missing"}, now)
	if counts[userUUID] != 2 {
		t.Fatalf("ConnectionsByUsers[alice] = %d, want 2 (access identity mapped to 2 IPs)", counts[userUUID])
	}
	if counts[bobUUID] != 1 {
		t.Fatalf("ConnectionsByUsers[bob] = %d, want 1", counts[bobUUID])
	}
	if counts["missing"] != 0 {
		t.Fatalf("ConnectionsByUsers[missing] = %d, want 0", counts["missing"])
	}
	// 无效 access 身份被丢弃；多服务器去重与陈旧快照过滤保持正确。
	tracker.ApplySnapshot(2, []shared.OnlineUserStat{
		{User: userUUID, IPs: []string{"1.1.1.2", "5.5.5.5"}},
	}, now)
	if got := tracker.ConnectionsByUser(userUUID, now); got != 3 {
		t.Fatalf("ConnectionsByUser after second server = %d, want 3 (1.1.1.1/1.1.1.2/5.5.5.5)", got)
	}
	if got := tracker.ConnectionsByUser(userUUID, now.Add(2*FreshnessWindow)); got != 0 {
		t.Fatalf("stale ConnectionsByUser = %d, want 0", got)
	}
}

func TestOnlineUsersTrackerConcurrentBatchApplyAndQuery(t *testing.T) {
	var tracker OnlineUsersTracker
	tracker.resolveBatch = func(ids []int64) map[int64]string {
		out := make(map[int64]string, len(ids))
		for _, id := range ids {
			out[id] = "uuid-" + strconv.FormatInt(id, 10)
		}
		return out
	}
	now := testOnlineNow()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for j := 0; j < 150; j++ {
				ts := now.Add(time.Duration(j) * time.Second)
				tracker.ApplySnapshot(id+1, []shared.OnlineUserStat{
					{User: "access:7", IPs: []string{"1.1.1.1", "1.1.1.2"}},
					{User: "access:8", IPs: []string{"2.2.2.2"}},
				}, ts)
				counts := tracker.ConnectionsByUsers([]string{"uuid-7", "uuid-8", "uuid-9"}, ts)
				if counts["uuid-7"] != 2 || counts["uuid-8"] != 1 || counts["uuid-9"] != 0 {
					t.Errorf("batch counts = %+v", counts)
					return
				}
			}
		}(int64(i))
	}
	wg.Wait()
}
