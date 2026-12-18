package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// CatalogUsersRelevantServers 批量返回每个用户“实际相关”的服务器集合：
//   - 用户直接分配的节点所在服务器；
//   - 已发布/生效链路的各跳服务器、入口/出口共享端点所在服务器
//     （面板目录模型下有效用户共享已发布链路授权）。
//
// 一次性批量查询（用户分配一次 + 全部链修订一次 + 端点映射一次），供在线样本
// 新鲜度/过期范围按用户过滤，避免 UI 层逐用户/逐链 N+1 查询。
func (s *Store) CatalogUsersRelevantServers(ctx context.Context, userIDs []int64) (map[int64]map[int64]bool, error) {
	result := make(map[int64]map[int64]bool, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	for _, id := range userIDs {
		result[id] = map[int64]bool{}
	}
	// 共享端点 → 服务器映射。
	endpointServer := map[int64]int64{}
	epRows, err := s.conn.QueryContext(ctx, `SELECT id, server_id FROM shared_endpoints`)
	if err != nil {
		return nil, fmt.Errorf("list endpoints for relevant servers: %w", err)
	}
	for epRows.Next() {
		var epID, srvID int64
		if err := epRows.Scan(&epID, &srvID); err != nil {
			epRows.Close()
			return nil, err
		}
		endpointServer[epID] = srvID
	}
	if err := epRows.Err(); err != nil {
		epRows.Close()
		return nil, err
	}
	epRows.Close()

	chainServers := map[int64]bool{}
	rows, err := s.conn.QueryContext(ctx, `SELECT c.endpoint_id, c.service_endpoint_id, r.snapshot
		FROM chains c JOIN chain_revisions r ON r.id = c.published_revision_id
		WHERE `+catalogChain)
	if err != nil {
		return nil, fmt.Errorf("list published chains for relevant servers: %w", err)
	}
	for rows.Next() {
		var endpointID, serviceEndpointID int64
		var raw []byte
		if err := rows.Scan(&endpointID, &serviceEndpointID, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if srvID := endpointServer[endpointID]; srvID > 0 {
			chainServers[srvID] = true
		}
		if srvID := endpointServer[serviceEndpointID]; srvID > 0 {
			chainServers[srvID] = true
		}
		var snapshot ChainRevisionSnapshot
		if json.Unmarshal(raw, &snapshot) == nil {
			for _, hop := range snapshot.Hops {
				if hop.ServerID > 0 {
					chainServers[hop.ServerID] = true
				}
			}
			if snapshot.ServiceServerID > 0 {
				chainServers[snapshot.ServiceServerID] = true
			}
			if srvID := endpointServer[snapshot.EndpointID]; srvID > 0 {
				chainServers[srvID] = true
			}
			if srvID := endpointServer[snapshot.ServiceEndpointID]; srvID > 0 {
				chainServers[srvID] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(userIDs)), ",")
	args := make([]any, len(userIDs))
	for i, id := range userIDs {
		args[i] = id
	}
	assignRows, err := s.conn.QueryContext(ctx, `SELECT a.user_id, n.server_id FROM user_nodes a
		JOIN nodes n ON n.id = a.node_id WHERE a.user_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("list assigned node servers: %w", err)
	}
	defer assignRows.Close()
	for assignRows.Next() {
		var userID, serverID int64
		if err := assignRows.Scan(&userID, &serverID); err != nil {
			return nil, err
		}
		if _, ok := result[userID]; ok && serverID > 0 {
			result[userID][serverID] = true
		}
	}
	if err := assignRows.Err(); err != nil {
		return nil, err
	}
	for userID := range result {
		for srvID := range chainServers {
			result[userID][srvID] = true
		}
	}
	return result, nil
}
