package dispatch

import (
	"context"
	"encoding/json"
	"log"

	"lattix/shared"
)

// sanitizeQueuedCommandsForLegacyAgent 在 Agent 能力降级为旧版（不支持设备凭据）时
// 处理重连队列中残留的设备/权威同步命令，避免向旧 Agent 发送不可识别字段：
//   - user.add SyncClients 或仅设备凭据（uuid 空）的同步命令 → 显式失败（不再误发）；
//   - 普通 add/remove_user 剥离 Clients/Users/SyncClients/SyncGeneration（保留旧 UUID 作用）；
//   - apply_node 剥离 Clients / SyncGeneration；
//   - apply_shared_endpoint 全部取消并由能力变更后的端点 reconcile 以旧格式重建。
//
// 取消/重写都发生在命令投递前；失败原因写入 commands.error，不静默丢弃。
func (d *Dispatcher) sanitizeQueuedCommandsForLegacyAgent(ctx context.Context, serverID int64) {
	commands, err := d.st.QueuedCommands(ctx, serverID)
	if err != nil {
		log.Printf("dispatch: sanitize queued commands server %d: list: %v", serverID, err)
		return
	}
	cancel := func(cmdID int64, reason string) {
		if _, err := d.st.MarkCommandFailedWithError(ctx, cmdID, reason); err != nil {
			log.Printf("dispatch: cancel incompatible command %d: %v", cmdID, err)
		}
	}
	rewrite := func(cmdID int64, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			log.Printf("dispatch: rewrite queued command %d: %v", cmdID, err)
			return
		}
		if _, err := d.st.RewriteQueuedCommandData(ctx, cmdID, raw); err != nil {
			log.Printf("dispatch: rewrite queued command %d: %v", cmdID, err)
		}
	}
	for _, cmd := range commands {
		switch cmd.Type {
		case shared.TypeSyncChunk:
			cancel(cmd.ID, "superseded: chunked sync not supported by current Agent capabilities")
		case shared.TypeAddUser:
			var p shared.AddUserPayload
			if json.Unmarshal(cmd.Data, &p) != nil {
				continue
			}
			if p.SyncClients || (p.UUID == "" && len(p.Clients) > 0) || (p.UUID == "" && len(p.Users) > 0) {
				cancel(cmd.ID, "superseded: device/sync_clients not supported by current Agent capabilities")
				continue
			}
			if len(p.Clients) > 0 || len(p.Users) > 0 || p.SyncClients || p.SyncGeneration != 0 {
				p.Clients = nil
				p.Users = nil
				p.SyncClients = false
				p.SyncGeneration = 0
				rewrite(cmd.ID, p)
			}
		case shared.TypeRemoveUser:
			var p shared.RemoveUserPayload
			if json.Unmarshal(cmd.Data, &p) != nil {
				continue
			}
			if p.UUID == "" && len(p.Clients) > 0 {
				cancel(cmd.ID, "superseded: device credential removal not supported by current Agent capabilities")
				continue
			}
			if len(p.Clients) > 0 {
				p.Clients = nil
				rewrite(cmd.ID, p)
			}
		case shared.TypeApplyNode:
			var p shared.ApplyNodePayload
			if json.Unmarshal(cmd.Data, &p) != nil {
				continue
			}
			if len(p.Clients) > 0 || p.SyncGeneration != 0 {
				p.Clients = nil
				p.SyncGeneration = 0
				rewrite(cmd.ID, p)
			}
		case shared.TypeApplySharedEndpoint:
			var p shared.ApplySharedEndpointPayload
			if json.Unmarshal(cmd.Data, &p) != nil {
				continue
			}
			if endpointPayloadHasDevice(p) {
				// 旧 Agent 不认识设备客户端/路由，不能安全裁剪权限边界；取消后由
				// OnAgentConnect 的能力变更分支用当前旧格式期望状态重建（幂等覆盖）。
				cancel(cmd.ID, "superseded: shared endpoint device snapshot unsupported by current Agent capabilities")
				continue
			}
			if p.SyncGeneration != 0 {
				p.SyncGeneration = 0
				rewrite(cmd.ID, p)
			}
		}
	}
}

// cancelQueuedEndpointApplies 在新版 Agent 重连/能力变化时取消尚未投递/重试的旧端点
// 快照命令，随后 OnAgentConnect 会以新 generation 重算全部已引用端点，避免旧快照
// 迟到提交或 pending 去重阻塞重连权威收敛。
func (d *Dispatcher) cancelQueuedEndpointApplies(ctx context.Context, serverID int64, reason string) {
	commands, err := d.st.QueuedCommands(ctx, serverID)
	if err != nil {
		log.Printf("dispatch: cancel pending endpoint applies server %d: %v", serverID, err)
		return
	}
	for _, cmd := range commands {
		if cmd.Type != shared.TypeApplySharedEndpoint && cmd.Type != shared.TypeRemoveSharedEndpoint {
			continue
		}
		if _, err := d.st.MarkCommandFailedWithError(ctx, cmd.ID, reason); err != nil {
			log.Printf("dispatch: cancel endpoint command %d: %v", cmd.ID, err)
		}
	}
}

func endpointPayloadHasDevice(p shared.ApplySharedEndpointPayload) bool {
	for _, client := range p.Clients {
		if shared.IsDeviceIdentity(client.Email) || shared.IsDeviceIdentity(client.ID) {
			return true
		}
	}
	for _, route := range p.Routes {
		for _, user := range route.Users {
			if shared.IsDeviceIdentity(user) {
				return true
			}
		}
	}
	return false
}

// cancelQueuedCredentialCommands 在支持设备凭据的 Agent 重连时作废旧队列中的
// 全部 user.add/user.remove：重连随后会按当前数据库状态为每个节点下发更高代际的
// 权威 SyncClients；保留旧增量命令（尤其旧版本遗留的无代际设备/用户增量）可能在
// 新快照之后重试并恢复已撤销/停用/解除分配的身份。
func (d *Dispatcher) cancelQueuedCredentialCommands(ctx context.Context, serverID int64, reason string) {
	commands, err := d.st.QueuedCommands(ctx, serverID)
	if err != nil {
		log.Printf("dispatch: cancel queued credential commands server %d: %v", serverID, err)
		return
	}
	for _, cmd := range commands {
		if cmd.Type != shared.TypeAddUser && cmd.Type != shared.TypeRemoveUser {
			continue
		}
		if _, err := d.st.MarkCommandFailedWithError(ctx, cmd.ID, reason); err != nil {
			log.Printf("dispatch: cancel credential command %d: %v", cmd.ID, err)
		}
	}
}
