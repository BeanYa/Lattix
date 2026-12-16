package store

import (
	"context"
	"database/sql"
	"sync/atomic"
)

// countedDB 包装 *sql.DB 并对每条语句/事务/连接获取计数，供性能回归测试断言
// 查询次数为常量级（O(1) 而非随数据量线性增长）。运行时开销仅一次原子自增。
type countedDB struct {
	*sql.DB
	queries atomic.Int64
}

func newCountedDB(db *sql.DB) *countedDB {
	return &countedDB{DB: db}
}

func (d *countedDB) Exec(query string, args ...any) (sql.Result, error) {
	d.queries.Add(1)
	return d.DB.Exec(query, args...)
}

func (d *countedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	d.queries.Add(1)
	return d.DB.ExecContext(ctx, query, args...)
}

func (d *countedDB) Query(query string, args ...any) (*sql.Rows, error) {
	d.queries.Add(1)
	return d.DB.Query(query, args...)
}

func (d *countedDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	d.queries.Add(1)
	return d.DB.QueryContext(ctx, query, args...)
}

func (d *countedDB) QueryRow(query string, args ...any) *sql.Row {
	d.queries.Add(1)
	return d.DB.QueryRow(query, args...)
}

func (d *countedDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	d.queries.Add(1)
	return d.DB.QueryRowContext(ctx, query, args...)
}

func (d *countedDB) Begin() (*sql.Tx, error) {
	d.queries.Add(1)
	return d.DB.Begin()
}

func (d *countedDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	d.queries.Add(1)
	return d.DB.BeginTx(ctx, opts)
}

func (d *countedDB) Prepare(query string) (*sql.Stmt, error) {
	d.queries.Add(1)
	return d.DB.Prepare(query)
}

func (d *countedDB) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	d.queries.Add(1)
	return d.DB.PrepareContext(ctx, query)
}

func (d *countedDB) Conn(ctx context.Context) (*sql.Conn, error) {
	d.queries.Add(1)
	return d.DB.Conn(ctx)
}

// QueryCount 返回自 Open/上次 ResetQueryCount 以来 Store 执行的 SQL 语句/事务数。
func (s *Store) QueryCount() int64 {
	if s.conn == nil {
		return 0
	}
	return s.conn.queries.Load()
}

// ResetQueryCount 清零查询计数（测试用）。
func (s *Store) ResetQueryCount() {
	if s.conn != nil {
		s.conn.queries.Store(0)
	}
}
