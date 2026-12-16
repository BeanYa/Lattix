package logging

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOperationStoreUsesWALAndAsyncFlushPersistsOnClose(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operation-async.db")
	store, err := OpenOperationStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := store.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("operation log journal_mode = %q, want wal", mode)
	}
	var syncMode int
	if err := store.db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil {
		t.Fatal(err)
	}
	if syncMode != 1 {
		t.Fatalf("operation log synchronous = %d, want 1 (NORMAL)", syncMode)
	}
	for i := 0; i < 250; i++ {
		if err := store.Record(ctx, OperationEvent{
			Category: CategoryServer, Action: "server.updated", Detail: map[string]int{"index": i},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Record 只入队：关闭必须排空并批量落盘，随后打开新连接仍能看到最新保留条目。
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOperationStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	items, total, err := reopened.List(ctx, OperationFilter{}, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 100 || len(items) != 100 {
		t.Fatalf("retained %d/%d, want 100/100 after graceful async flush", len(items), total)
	}
	if items[0].Detail != `{"index":249}` {
		t.Fatalf("newest detail = %s, want index 249", items[0].Detail)
	}
}

func TestOperationStoreAsyncRecordDoesNotBlockOnBatch(t *testing.T) {
	ctx := context.Background()
	store, err := OpenOperationStore(filepath.Join(t.TempDir(), "operation-batch.db"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Now()
	for i := 0; i < 500; i++ {
		if err := store.Record(ctx, OperationEvent{Category: CategoryAuth, Action: "auth.login"}); err != nil {
			t.Fatal(err)
		}
	}
	// 500 次入队应快速返回（异步队列批量写盘），而非 500 次独立事务 fsync。
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("async Record took %v for 500 events", elapsed)
	}
	items, total, err := store.List(ctx, OperationFilter{Category: CategoryAuth}, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 500 || len(items) != 200 {
		t.Fatalf("async list returned %d/%d, want 200/500", len(items), total)
	}
}

func TestRequestLogEnforceLimitIsThrottled(t *testing.T) {
	log, err := OpenRequestLog(filepath.Join(t.TempDir(), "requests"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close(context.Background())
	const entries = 3000
	for i := 0; i < entries; i++ {
		log.Append(RequestEntry{
			Timestamp: time.Unix(int64(i), 0), RequestID: newID(), Severity: SeverityInfo,
			Method: "GET", Path: "/api/" + strings.Repeat("x", 480), HTTPStatus: 200,
		})
	}
	status, err := log.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.UsageBytes > status.MaxBytes || status.SegmentCount < 2 {
		t.Fatalf("status = %+v, want usage <= max and rotated segments", status)
	}
	scans := log.enforceScans.Load()
	if scans == 0 {
		t.Fatal("retention enforcement never ran")
	}
	// 目录扫描必须按切段/累计阈值节流，远小于逐条写入次数。
	if scans > entries/10 {
		t.Fatalf("enforceLimit scanned directory %d times for %d writes (not throttled)", scans, entries)
	}
}
