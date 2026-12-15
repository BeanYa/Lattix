package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func serverOrderIDs(servers []Server) []int64 {
	ids := make([]int64, len(servers))
	for i, srv := range servers {
		ids[i] = srv.ID
	}
	return ids
}

func assertInt64SliceEqual(t *testing.T, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d = %v, want %v (got=%v)", i, got[i], want[i], got)
		}
	}
}

func TestReorderServersPersistsAcrossReopenAndHandlesEdgeCases(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reorder.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	m1, err := st.CreateServer(ctx, ServerDraft{Alias: "m1", BootstrapToken: "tok-m1", MachineType: MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := st.CreateServer(ctx, ServerDraft{Alias: "e1", Address: "1.1.1.1", BootstrapToken: "tok-e1", MachineType: MachineTypeNAT, CountryCode: "HK", Kind: ServerKindExternal})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := st.CreateServer(ctx, ServerDraft{Alias: "m2", BootstrapToken: "tok-m2", MachineType: MachineTypeDirect, CountryCode: "SG"})
	if err != nil {
		t.Fatal(err)
	}
	m3, err := st.CreateServer(ctx, ServerDraft{Alias: "m3", BootstrapToken: "tok-m3", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := st.CreateServer(ctx, ServerDraft{Alias: "e2", Address: "2.2.2.2", BootstrapToken: "tok-e2", MachineType: MachineTypeNAT, CountryCode: "DE", Kind: ServerKindExternal})
	if err != nil {
		t.Fatal(err)
	}

	initial, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(initial), []int64{m1, e1, m2, m3, e2})
	for i, srv := range initial {
		if srv.SortOrder != i+1 {
			t.Fatalf("initial server %d sort_order = %d, want %d", srv.ID, srv.SortOrder, i+1)
		}
	}

	// 仅重排托管服务器子集：外部直链服务器 e1/e2 保持各自原槽位不动。
	if err := st.ReorderServers(ctx, []int64{m3, m1, m2}); err != nil {
		t.Fatal(err)
	}
	listed, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(listed), []int64{m3, e1, m1, m2, e2})

	// 仅重排外部服务器子集：托管服务器顺序保持 [m3, m1, m2]。
	if err := st.ReorderServers(ctx, []int64{e2, e1}); err != nil {
		t.Fatal(err)
	}
	listed, err = st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(listed), []int64{m3, e2, m1, m2, e1})

	// 全量重排后关闭并重新打开数据库，顺序仍持久化生效。
	if err := st.ReorderServers(ctx, []int64{m2, m3, e1, m1, e2}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reopened, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(reopened), []int64{m2, m3, e1, m1, e2})

	// 新建服务器追加到末尾；删除中间服务器后剩余顺序保持。
	m4, err := st.CreateServer(ctx, ServerDraft{Alias: "m4", BootstrapToken: "tok-m4", MachineType: MachineTypeDirect, CountryCode: "GB"})
	if err != nil {
		t.Fatal(err)
	}
	afterCreate, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(afterCreate), []int64{m2, m3, e1, m1, e2, m4})

	if err := st.DeleteServerCascade(ctx, m3); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(afterDelete), []int64{m2, e1, m1, e2, m4})
}

func TestReorderServersFallbackAndValidation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	id1, err := st.CreateServer(ctx, ServerDraft{Alias: "s1", BootstrapToken: "tok-1", MachineType: MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.CreateServer(ctx, ServerDraft{Alias: "s2", BootstrapToken: "tok-2", MachineType: MachineTypeDirect, CountryCode: "SG"})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := st.CreateServer(ctx, ServerDraft{Alias: "s3", BootstrapToken: "tok-3", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}

	// sort_order 全部为 0 或并列时，回退按 id 升序。
	if _, err := st.db.ExecContext(ctx, `UPDATE servers SET sort_order = 0`); err != nil {
		t.Fatal(err)
	}
	fallback, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(fallback), []int64{id1, id2, id3})

	// 合法重排先设为一个非默认顺序，用于验证后续非法入参不破坏现有顺序。
	if err := st.ReorderServers(ctx, []int64{id3, id1, id2}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		ids  []int64
		want error
	}{
		{name: "empty", ids: nil, want: ErrInvalidServerOrder},
		{name: "zero_id", ids: []int64{0, id1}, want: ErrInvalidServerOrder},
		{name: "negative_id", ids: []int64{-1, id1}, want: ErrInvalidServerOrder},
		{name: "duplicate_id", ids: []int64{id1, id1}, want: ErrInvalidServerOrder},
		{name: "missing_server", ids: []int64{id1, 9999}, want: ErrNotFound},
	} {
		err := st.ReorderServers(ctx, tc.ids)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	unchanged, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertInt64SliceEqual(t, serverOrderIDs(unchanged), []int64{id3, id1, id2})
}
