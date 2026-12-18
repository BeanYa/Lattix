package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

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

// nodeDeviceClients 返回节点当前应安装的设备凭据（仅能力受支持时；失败按无设备
// 凭据降级，旧用户凭据不受影响）。
func (d *Dispatcher) nodeDeviceClients(ctx context.Context, serverID, nodeID int64) []shared.ClientCredential {
	if !d.serverSupportsDeviceCredentials(ctx, serverID) {
		return nil
	}
	clients, err := d.st.CatalogNodeDeviceClients(ctx, nodeID, time.Now())
	if err != nil {
		log.Printf("dispatch: node %d device clients: %v", nodeID, err)
		return nil
	}
	return clients
}

// syncServerCredentials 在支持设备凭据的 Agent 上线时幂等同步节点业务客户端的
// 权威期望状态（SyncClients）：
//   - 对服务器上全部带用户列表的节点下发一次 user.add（SyncClients=true）：
//     Users 为该节点当前有效用户 UUID 集合、Clients 为未撤销设备派生凭据集合；
//   - Agent 按期望集合删除未列出/已停用/已到期/配额停用/已删除/已解除分配/已撤销
//     的旧用户与设备身份（保留 tunnel:* 技术身份）并补齐缺失项，覆盖断线期间
//     撤销/停权/删除/解除分配命令丢失、死信或派发失败造成的漏删；
//   - 旧 Agent（未声明能力）直接跳过，绝不向其发送不可识别的字段。
func (d *Dispatcher) syncServerCredentials(ctx context.Context, serverID int64) error {
	if !d.serverSupportsDeviceCredentials(ctx, serverID) {
		return nil
	}
	nodes, err := d.st.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes for credential sync: %w", err)
	}
	now := time.Now()
	paramsByTag := map[string]shared.UserNodeParams{}
	usersByTag := map[string][]string{}
	clientsByTag := map[string][]shared.ClientCredential{}
	for _, node := range nodes {
		if node.ServerID != serverID {
			continue
		}
		var config shared.VirtualConfig
		if err := json.Unmarshal(node.ConfigTemplate, &config); err != nil || !shared.HasUserList(config.Protocol) {
			continue
		}
		tag := shared.NodeTag(node.ID)
		paramsByTag[tag] = shared.UserNodeParams{Protocol: config.Protocol, Flow: config.Flow, Method: config.Method}
		users, err := d.st.CatalogNodeUserUUIDs(ctx, node.ID, now)
		if err != nil {
			return fmt.Errorf("list users for node %d: %w", node.ID, err)
		}
		if len(users) > 0 {
			usersByTag[tag] = users
		}
		clients, err := d.st.CatalogNodeDeviceClients(ctx, node.ID, now)
		if err != nil {
			return fmt.Errorf("list device clients for node %d: %w", node.ID, err)
		}
		if len(clients) > 0 {
			clientsByTag[tag] = clients
		}
	}
	if len(paramsByTag) == 0 {
		return nil
	}
	if _, err := d.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
		Nodes: paramsByTag, Users: usersByTag, Clients: clientsByTag, SyncClients: true,
	}); err != nil {
		return err
	}
	return nil
}
