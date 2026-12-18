package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"lattix/shared"
)

// NodeCredentialSnapshot 是节点业务客户端权威同步的一致快照：代际与两份清单
// 在同一写事务内按「先自增代际、再读取用户/设备集合」的顺序取得。事务持有写锁，
// 并发撤销/停用/解除分配等写入只能发生在事务前或事务后，不会出现跨查询拼接的
// 过期集合配上更新代际；任意读取失败整个事务回滚（不消耗代际、不返回空集合）。
type NodeCredentialSnapshot struct {
	ServerID   int64
	Generation int64
	Users      []string
	Clients    []shared.ClientCredential
}

// NodeCredentialSnapshot 原子读取节点权威同步所需集合与单调代际。
func (s *Store) NodeCredentialSnapshot(ctx context.Context, nodeID int64, now time.Time) (*NodeCredentialSnapshot, error) {
	if nodeID <= 0 {
		return nil, errors.New("invalid node id")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var serverID int64
	var protocol string
	if err := tx.QueryRowContext(ctx, `SELECT server_id, protocol FROM nodes WHERE id = ?`, nodeID).Scan(&serverID, &protocol); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("snapshot node %d: %w", nodeID, err)
	}
	generation, err := nextSyncGenerationTx(ctx, tx, serverID, fmt.Sprintf("node:%d", nodeID))
	if err != nil {
		return nil, err
	}
	userRows, err := tx.QueryContext(ctx, `SELECT u.uuid FROM users u
		WHERE `+activeCatalogUser+`
		AND EXISTS (SELECT 1 FROM nodes n WHERE n.id=? AND (
			EXISTS (SELECT 1 FROM user_nodes a WHERE a.node_id=n.id AND a.user_id=u.id)
			OR EXISTS (SELECT 1 FROM chains c WHERE `+catalogNodePredicate+`)))
		ORDER BY u.id`, now.Unix(), now.Unix(), nodeID)
	if err != nil {
		return nil, fmt.Errorf("snapshot node %d users: %w", nodeID, err)
	}
	users := []string{}
	for userRows.Next() {
		var uuid string
		if scanErr := userRows.Scan(&uuid); scanErr != nil {
			userRows.Close()
			return nil, fmt.Errorf("snapshot node %d scan users: %w", nodeID, scanErr)
		}
		users = append(users, uuid)
	}
	if err := userRows.Err(); err != nil {
		userRows.Close()
		return nil, fmt.Errorf("snapshot node %d users: %w", nodeID, err)
	}
	userRows.Close()
	clientRows, err := tx.QueryContext(ctx, `SELECT d.secret, d.public_id FROM nodes n
		JOIN users u ON `+activeCatalogUser+`
		JOIN user_devices d ON d.user_id = u.id
		WHERE n.id = ? AND d.revoked_at IS NULL
		AND (EXISTS (SELECT 1 FROM user_nodes a WHERE a.node_id = n.id AND a.user_id = u.id)
			OR EXISTS (SELECT 1 FROM chains c WHERE `+catalogNodePredicate+`))
		ORDER BY d.id`, now.Unix(), now.Unix(), nodeID)
	if err != nil {
		return nil, fmt.Errorf("snapshot node %d clients: %w", nodeID, err)
	}
	clients := []shared.ClientCredential{}
	for clientRows.Next() {
		var secret, publicID string
		if scanErr := clientRows.Scan(&secret, &publicID); scanErr != nil {
			clientRows.Close()
			return nil, fmt.Errorf("snapshot node %d scan clients: %w", nodeID, scanErr)
		}
		clients = append(clients, shared.ClientCredential{
			ID:    DeviceCredential(secret, fmt.Sprintf("node:%d", nodeID)),
			Email: shared.FormatDeviceIdentityForProtocol(protocol, publicID, 0),
		})
	}
	if err := clientRows.Err(); err != nil {
		clientRows.Close()
		return nil, fmt.Errorf("snapshot node %d clients: %w", nodeID, err)
	}
	clientRows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &NodeCredentialSnapshot{ServerID: serverID, Generation: generation, Users: users, Clients: clients}, nil
}
