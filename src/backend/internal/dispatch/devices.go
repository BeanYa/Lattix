package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// serverSupportsDeviceCredentials 报告服务器最近一次握手的 Agent 是否支持设备凭据
// （旧 Agent 明确降级：不下发设备凭据，旧订阅与旧用户凭据继续工作）。
func (d *Dispatcher) serverSupportsDeviceCredentials(ctx context.Context, serverID int64) bool {
	srv, err := d.st.ServerByID(ctx, serverID)
	if err != nil {
		return false
	}
	return srv.SupportsDeviceCredentials()
}

// nodeDeviceClients 返回节点当前应安装的设备凭据（仅能力受支持时）。读取失败
// 必须返回错误而非按空集合覆盖节点设备凭据（调用方应失败/重试，不得静默摘除）。
func (d *Dispatcher) nodeDeviceClients(ctx context.Context, serverID, nodeID int64) ([]shared.ClientCredential, error) {
	if !d.serverSupportsDeviceCredentials(ctx, serverID) {
		return nil, nil
	}
	clients, err := d.st.CatalogNodeDeviceClients(ctx, nodeID, time.Now())
	if err != nil {
		return nil, fmt.Errorf("list device clients for node %d: %w", nodeID, err)
	}
	return clients, nil
}

// SyncNodeCredentials 为指定节点下发权威业务客户端期望状态（SyncClients），按节点
// 独立成命令（应用层可再按实际信封大小分段），每个节点带独立单调 generation：
//   - Users 为该节点当前有效用户 UUID 集合、Clients 为未撤销设备派生凭据集合；
//   - Agent 按期望集合删除未列出/已停用/已到期/配额停用/已删除/已解除分配/已撤销的
//     旧用户与设备身份（保留 tunnel:* 技术身份）并补齐缺失项；
//   - 读取用户/设备清单失败时不发送该节点的空集合（避免误删），返回明确错误；
//   - 旧 Agent（未声明设备凭据能力）直接跳过，绝不发送不可识别字段。
func (d *Dispatcher) SyncNodeCredentials(ctx context.Context, nodeIDs []int64) error {
	if len(nodeIDs) == 0 {
		return nil
	}
	nodes, err := d.st.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes for credential sync: %w", err)
	}
	servers, err := d.st.ListServers(ctx)
	if err != nil {
		return fmt.Errorf("list servers for credential sync: %w", err)
	}
	nodeByID := make(map[int64]store.Node, len(nodes))
	for _, node := range nodes {
		nodeByID[node.ID] = node
	}
	capable := make(map[int64]bool, len(servers))
	for i := range servers {
		capable[servers[i].ID] = servers[i].SupportsDeviceCredentials()
	}
	now := time.Now()
	seenNode := map[int64]bool{}
	var problems []error
	flushServers := map[int64]bool{}
	for _, nodeID := range nodeIDs {
		if seenNode[nodeID] {
			continue
		}
		seenNode[nodeID] = true
		node, ok := nodeByID[nodeID]
		if !ok {
			problems = append(problems, fmt.Errorf("sync credentials: node %d not found", nodeID))
			continue
		}
		if !capable[node.ServerID] {
			continue
		}
		var config shared.VirtualConfig
		if err := json.Unmarshal(node.ConfigTemplate, &config); err != nil || !shared.HasUserList(config.Protocol) {
			continue
		}
		users, err := d.st.CatalogNodeUserUUIDs(ctx, node.ID, now)
		if err != nil {
			problems = append(problems, fmt.Errorf("list users for node %d: %w", node.ID, err))
			continue
		}
		clients, err := d.st.CatalogNodeDeviceClients(ctx, node.ID, now)
		if err != nil {
			problems = append(problems, fmt.Errorf("list device clients for node %d: %w", node.ID, err))
			continue
		}
		generation, err := d.st.NextSyncGeneration(ctx, node.ServerID, fmt.Sprintf("node:%d", node.ID))
		if err != nil {
			problems = append(problems, fmt.Errorf("sync generation for node %d: %w", node.ID, err))
			continue
		}
		tag := shared.NodeTag(node.ID)
		payload := shared.AddUserPayload{
			Nodes:          map[string]shared.UserNodeParams{tag: {Protocol: config.Protocol, Flow: config.Flow, Method: config.Method}},
			Users:          map[string][]string{tag: users},
			Clients:        map[string][]shared.ClientCredential{tag: clients},
			SyncClients:    true,
			SyncGeneration: generation,
		}
		if len(users) == 0 {
			delete(payload.Users, tag)
		}
		if len(clients) == 0 {
			delete(payload.Clients, tag)
		}
		if _, err := d.enqueueCommand(ctx, node.ServerID, shared.TypeAddUser, payload); err != nil {
			problems = append(problems, fmt.Errorf("enqueue credentials for node %d: %w", node.ID, err))
			continue
		}
		flushServers[node.ServerID] = true
	}
	for serverID := range flushServers {
		d.Flush(ctx, serverID)
	}
	return errors.Join(problems...)
}

// SyncServerCredentials 为服务器上全部带用户列表的节点下发权威业务客户端状态。
func (d *Dispatcher) SyncServerCredentials(ctx context.Context, serverID int64) error {
	if !d.serverSupportsDeviceCredentials(ctx, serverID) {
		return nil
	}
	nodes, err := d.st.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes for credential sync: %w", err)
	}
	ids := make([]int64, 0, len(nodes))
	for _, node := range nodes {
		if node.ServerID == serverID {
			ids = append(ids, node.ID)
		}
	}
	return d.SyncNodeCredentials(ctx, ids)
}

// syncServerCredentials 保留旧内部命名（OnAgentConnect/测试使用）。
func (d *Dispatcher) syncServerCredentials(ctx context.Context, serverID int64) error {
	return d.SyncServerCredentials(ctx, serverID)
}
