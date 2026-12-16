package store

import (
	"context"
	"database/sql"
)

// sqlTx 是 *sql.Tx 与 immediateTx 共有的最小接口，供事务内辅助函数复用。
type sqlTx interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// immediateTx 在专用连接上执行 BEGIN IMMEDIATE（显式写事务）：WAL 下事务开始即
// 取得写锁，避免「先读后写」事务在升级写锁时直接遇到 SQLITE_BUSY（busy_timeout
// 不覆盖锁升级）。不再通过全局 DSN `_txlock=immediate` 让只读事务也抢写锁。
type immediateTx struct {
	ctx    context.Context
	conn   *sql.Conn
	closed bool
}

func (s *Store) beginImmediate(ctx context.Context) (*immediateTx, error) {
	conn, err := s.conn.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &immediateTx{ctx: ctx, conn: conn}, nil
}

func (tx *immediateTx) Exec(query string, args ...any) (sql.Result, error) {
	return tx.conn.ExecContext(context.Background(), query, args...)
}

func (tx *immediateTx) Query(query string, args ...any) (*sql.Rows, error) {
	return tx.conn.QueryContext(context.Background(), query, args...)
}

func (tx *immediateTx) QueryRow(query string, args ...any) *sql.Row {
	return tx.conn.QueryRowContext(context.Background(), query, args...)
}

func (tx *immediateTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return tx.conn.ExecContext(ctx, query, args...)
}

func (tx *immediateTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return tx.conn.QueryContext(ctx, query, args...)
}

func (tx *immediateTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return tx.conn.QueryRowContext(ctx, query, args...)
}

func (tx *immediateTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return tx.conn.PrepareContext(ctx, query)
}

func (tx *immediateTx) Commit() error {
	if tx.closed {
		return sql.ErrTxDone
	}
	tx.closed = true
	ctx := context.WithoutCancel(tx.ctx)
	_, err := tx.conn.ExecContext(ctx, "COMMIT")
	if err != nil {
		_, _ = tx.conn.ExecContext(ctx, "ROLLBACK")
		_ = tx.conn.Close()
		return err
	}
	return tx.conn.Close()
}

func (tx *immediateTx) Rollback() error {
	if tx.closed {
		return sql.ErrTxDone
	}
	tx.closed = true
	ctx := context.WithoutCancel(tx.ctx)
	_, err := tx.conn.ExecContext(ctx, "ROLLBACK")
	if closeErr := tx.conn.Close(); err == nil {
		err = closeErr
	}
	return err
}
