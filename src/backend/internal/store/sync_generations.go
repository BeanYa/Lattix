package store

import (
	"context"
	"errors"
	"fmt"
)

// NextSyncGeneration 原子自增并返回 (server_id, scope) 的权威同步代际。
// 每次下发节点/共享端点全量期望状态前调用；Agent 以 generation 拒绝旧版本覆盖。
func (s *Store) NextSyncGeneration(ctx context.Context, serverID int64, scope string) (int64, error) {
	if serverID <= 0 || scope == "" {
		return 0, errors.New("invalid sync generation target")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	generation, err := nextSyncGenerationTx(ctx, tx, serverID, scope)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return generation, nil
}

// nextSyncGenerationTx 在调用方的写事务内原子自增代际，供事务快照与单独计数复用。
func nextSyncGenerationTx(ctx context.Context, tx sqlTx, serverID int64, scope string) (int64, error) {
	var generation int64
	err := tx.QueryRowContext(ctx, `INSERT INTO sync_generations(server_id, scope, generation)
		VALUES (?, ?, 1)
		ON CONFLICT(server_id, scope) DO UPDATE SET generation = sync_generations.generation + 1
		RETURNING generation`, serverID, scope).Scan(&generation)
	if err != nil {
		return 0, fmt.Errorf("next sync generation: %w", err)
	}
	return generation, nil
}
