package dispatch

import (
	"context"
	"encoding/json"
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

// syncServerDeviceCredentials 在支持设备凭据的 Agent 上线时幂等补齐设备凭据：
//   - 为服务器上全部带用户列表的节点下发一次 add_user（仅 Clients，按 tag 分组的
//     派生凭据；重复下发幂等）；
//   - 对全部已撤销设备身份下发一次 remove_user 兜底清理（覆盖断线期间撤销命令
//     丢失/死信）。
//
// 旧 Agent（未声明能力）直接跳过，绝不向其发送不可识别的设备凭据字段。
func (d *Dispatcher) syncServerDeviceCredentials(ctx context.Context, serverID int64) {
	if !d.serverSupportsDeviceCredentials(ctx, serverID) {
		return
	}
	nodes, err := d.st.ListNodes(ctx)
	if err != nil {
		log.Printf("dispatch: sync device credentials server %d: list nodes: %v", serverID, err)
		return
	}
	paramsByTag := map[string]shared.UserNodeParams{}
	clientsByTag := map[string][]shared.ClientCredential{}
	allTags := map[string]shared.UserNodeParams{}
	for _, node := range nodes {
		if node.ServerID != serverID {
			continue
		}
		var config shared.VirtualConfig
		if err := json.Unmarshal(node.ConfigTemplate, &config); err != nil || !shared.HasUserList(config.Protocol) {
			continue
		}
		tag := shared.NodeTag(node.ID)
		param := shared.UserNodeParams{Protocol: config.Protocol, Flow: config.Flow, Method: config.Method}
		allTags[tag] = param
		clients, err := d.st.CatalogNodeDeviceClients(ctx, node.ID, time.Now())
		if err != nil {
			log.Printf("dispatch: sync device credentials node %d: %v", node.ID, err)
			continue
		}
		if len(clients) > 0 {
			paramsByTag[tag] = param
			clientsByTag[tag] = clients
		}
	}
	if len(clientsByTag) > 0 {
		if _, err := d.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
			Nodes: paramsByTag, Clients: clientsByTag,
		}); err != nil {
			log.Printf("dispatch: sync device credentials add server %d: %v", serverID, err)
		}
	}
	revoked, err := d.st.CatalogRevokedDeviceEmails(ctx)
	if err != nil {
		log.Printf("dispatch: sync device credentials revoked list: %v", err)
		return
	}
	if len(revoked) > 0 && len(allTags) > 0 {
		removeByTag := make(map[string][]shared.ClientCredential, len(allTags))
		for tag := range allTags {
			removeByTag[tag] = revoked
		}
		if _, err := d.Enqueue(ctx, serverID, shared.TypeRemoveUser, shared.RemoveUserPayload{
			Nodes: allTags, Clients: removeByTag,
		}); err != nil {
			log.Printf("dispatch: sync device credentials remove server %d: %v", serverID, err)
		}
	}
}
