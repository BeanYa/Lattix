package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// ReconcileSharedEndpoint sends one complete desired-state document. This
// makes assignment add/remove and chain publication naturally idempotent and
// keeps the number of Xray routing rules proportional to chains, not users.
func (d *Dispatcher) ReconcileSharedEndpoint(ctx context.Context, endpointID int64) error {
	return d.reconcileSharedEndpoint(ctx, endpointID, 0, nil)
}

func (d *Dispatcher) reconcileSharedEndpoint(ctx context.Context, endpointID, revisionID int64, realizedPayload json.RawMessage) error {
	d.endpointApplyMu.Lock()
	var flushServer int64
	defer func() {
		d.endpointApplyMu.Unlock()
		if flushServer != 0 {
			d.Flush(ctx, flushServer)
		}
	}()
	endpoint, err := d.st.SharedEndpointByID(ctx, endpointID)
	if err != nil {
		return err
	}
	generation, err := d.st.NextSyncGeneration(ctx, endpoint.ServerID, fmt.Sprintf("endpoint:%d", endpointID))
	if err != nil {
		return err
	}
	_, server, payload, skip, err := d.prepareSharedEndpointPayload(ctx, endpointID, revisionID, realizedPayload)
	if err != nil || skip {
		return err
	}
	if d.testEndpointSnapshotAfterRead != nil {
		d.testEndpointSnapshotAfterRead("reconcile", endpointID)
	}
	payload.SyncGeneration = generation
	if err := d.efsm.Transition(ctx, endpointID, store.EndpointStatusApplying, "下发端点部署命令", nil); err != nil {
		return err
	}
	if revisionID == 0 {
		_, err = d.enqueueCommand(ctx, server.ID, shared.TypeApplySharedEndpoint, payload)
	} else {
		_, err = d.queueRevisionTask(ctx, server.ID, shared.TypeApplySharedEndpoint, payload, revisionID, store.RevisionPieceEntry)
	}
	if err == nil {
		flushServer = server.ID
	}
	return err
}

// prepareSharedEndpointPayload 构建共享端点完整期望状态文档（纯构建，不含状态
// 迁移/命令入队/Flush），供正常 reconcile 与回滚端点清理复用。skip=true 表示无需
// 下发（外部直链服务器或 realizedPayload 与当前期望完全一致）。
func (d *Dispatcher) prepareSharedEndpointPayload(ctx context.Context, endpointID, revisionID int64, realizedPayload json.RawMessage) (*store.SharedEndpoint, *store.Server, shared.ApplySharedEndpointPayload, bool, error) {
	endpoint, err := d.st.SharedEndpointByID(ctx, endpointID)
	if err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	var config shared.VirtualConfig
	if err := json.Unmarshal(endpoint.ConfigTemplate, &config); err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, fmt.Errorf("decode shared endpoint %d: %w", endpointID, err)
	}
	server, err := d.st.ServerByID(ctx, endpoint.ServerID)
	if err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	// hy2 出口共享监听（P4 §3.2）：无路由（出口即终点，freedom 出站）；
	// clients = 入口终结链的 tunnel 身份 ∪ 端到端链的业务用户 UUID。
	if endpoint.Protocol == shared.ProtocolHysteria2 {
		chains, err := d.st.ChainsByServiceEndpoint(ctx, endpointID)
		if err != nil {
			return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
		}
		payload := shared.ApplySharedEndpointPayload{EndpointID: endpointID, Config: config}
		if server.IsExternal() {
			return endpoint, server, payload, true, nil
		}
		if server.MachineType == "nat" {
			payload.PortCandidates = listenCandidatesOf(server)
		}
		// 监听族（§9）：拨入方按跳所选地址连接——入口终结链由入口端点直拨出口跳，
		// 端到端链由上一跳直拨出口跳；单跳链客户端直接连本监听，取唯一跳。
		listenFamily := ""
		for _, chain := range chains {
			if chain.PublishedRevisionID == 0 ||
				chain.Status == store.ChainStatusInvalid || chain.Status == store.ChainStatusDeleted ||
				chain.Status == store.ChainStatusExchangeFailed {
				continue
			}
			revision, err := d.st.PublishedChainRevision(ctx, chain.ID)
			if err != nil || len(revision.Snapshot.Hops) == 0 {
				continue
			}
			hop := revision.Snapshot.Hops[0]
			if len(revision.Snapshot.Hops) > 1 {
				hop = revision.Snapshot.Hops[len(revision.Snapshot.Hops)-1]
			}
			if d.endpointHopAddressFamily(ctx, hop) == shared.AddressFamilyIPv6 {
				listenFamily = shared.AddressFamilyIPv6
				break
			}
		}
		if payload.Config, err = withEndpointListenFamily(payload.Config, listenFamily); err != nil {
			return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
		}
		for _, chain := range chains {
			if chain.Status == store.ChainStatusInvalid || chain.Status == store.ChainStatusDeleted ||
				chain.Status == store.ChainStatusExchangeFailed {
				continue
			}
			if chain.EndpointID != 0 && chain.ServiceUUID != "" {
				payload.Clients = append(payload.Clients, shared.ClientCredential{
					ID: chain.ServiceUUID, Email: "tunnel:" + chain.ServiceUUID})
			}
		}
		uuids, err := d.st.CatalogServiceEndpointUsers(ctx, endpointID, time.Now())
		if err != nil {
			return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
		}
		for _, uuid := range uuids {
			payload.Clients = append(payload.Clients, shared.ClientCredential{ID: uuid, Email: uuid})
		}
		if server.SupportsDeviceCredentials() {
			deviceChains, err := d.st.CatalogServiceEndpointDeviceChains(ctx, endpointID, time.Now())
			if err != nil {
				return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
			}
			for _, item := range deviceChains {
				payload.Clients = append(payload.Clients, shared.ClientCredential{
					ID:    store.DeviceCredential(item.Secret, fmt.Sprintf("chain:%d", item.ChainID)),
					Email: shared.FormatDeviceIdentityForProtocol(endpoint.Protocol, item.PublicID, item.ChainID),
				})
			}
		}
		sort.Slice(payload.Clients, func(i, j int) bool { return payload.Clients[i].Email < payload.Clients[j].Email })
		return endpoint, server, payload, false, nil
	}
	staged, err := d.st.StagedEntryEndpointRevisions(ctx, endpointID)
	if err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	stagedIDs := make([]int64, 0, len(staged))
	tracked := revisionID == 0
	for id, rev := range staged {
		stagedIDs = append(stagedIDs, id)
		tracked = tracked || rev.ID == revisionID
	}
	if !tracked {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, fmt.Errorf("revision %d is no longer staged for entry endpoint %d", revisionID, endpointID)
	}
	assignments, err := d.st.CatalogEndpointAssignments(ctx, endpointID, time.Now(), stagedIDs...)
	if err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	assignmentsByChain := map[int64][]store.UserChainAssignment{}
	for _, assignment := range assignments {
		assignmentsByChain[assignment.ChainID] = append(assignmentsByChain[assignment.ChainID], assignment)
	}
	var deviceRoutes map[int64][]store.DeviceChain
	if server.SupportsDeviceCredentials() {
		deviceRoutes, err = d.st.CatalogEndpointDeviceRoutes(ctx, endpointID, time.Now(), stagedIDs...)
		if err != nil {
			return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
		}
	}
	chains, err := d.st.ListChains(ctx)
	if err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	payload := shared.ApplySharedEndpointPayload{
		EndpointID: endpointID, Config: config, DestCandidates: d.opts.DestCandidates,
	}
	if server.IsExternal() {
		return endpoint, server, payload, true, nil
	}
	if server.MachineType == "nat" {
		payload.PortCandidates = listenCandidatesOf(server)
	}
	// 监听族（§9）：客户端按入口跳所选公网地址拨入共享入口，任一成员链入口跳解析
	// 为 IPv6 时端点须监听 "::"（双栈同听，IPv4 客户端不受影响）。
	listenFamily := ""
	for _, chain := range chains {
		if chain.PublishedRevisionID == 0 ||
			chain.Status == store.ChainStatusInvalid || chain.Status == store.ChainStatusDeleted ||
			chain.Status == store.ChainStatusExchangeFailed {
			continue
		}
		revision := staged[chain.ID]
		if revision == nil {
			revision, err = d.st.PublishedChainRevision(ctx, chain.ID)
			if err != nil {
				continue
			}
		}
		if revision.Snapshot.EndpointID != endpointID || len(revision.Snapshot.Hops) == 0 {
			continue
		}
		if d.endpointHopAddressFamily(ctx, revision.Snapshot.Hops[0]) == shared.AddressFamilyIPv6 {
			listenFamily = shared.AddressFamilyIPv6
		}
		route := shared.SharedEndpointRoute{ChainID: chain.ID, Direct: len(revision.Snapshot.Hops) == 1,
			TunnelUUID: revision.Snapshot.ServiceUUID}
		for _, assignment := range assignmentsByChain[chain.ID] {
			identity := assignment.Identity()
			payload.Clients = append(payload.Clients, shared.ClientCredential{
				ID: assignment.AccessUUID, Email: identity,
			})
			route.Users = append(route.Users, identity)
		}
		for _, item := range deviceRoutes[chain.ID] {
			identity := shared.FormatDeviceIdentityForProtocol(endpoint.Protocol, item.PublicID, chain.ID)
			payload.Clients = append(payload.Clients, shared.ClientCredential{
				ID:    store.DeviceCredential(item.Secret, fmt.Sprintf("chain:%d", chain.ID)),
				Email: identity,
			})
			route.Users = append(route.Users, identity)
		}
		if len(route.Users) == 0 {
			continue
		}
		if !route.Direct && revision.Snapshot.ServiceExternal != nil {
			// 外部直链出口（未托管服务器）：入口端点按外部协议规格渲染 outbound，
			// 拨本链入口 forward 回环端口——链跳把字节纯 TCP 转发到外部节点，
			// 外部节点用自己的凭据认证客户端并出网（用户可见入口仍是本服务器）。
			entry := revision.Snapshot.Hops[0]
			if entry.ForwardPort == 0 {
				continue
			}
			route.External = revision.Snapshot.ServiceExternal
			route.TunnelUUID = ""
			route.TargetAddress = "127.0.0.1"
			route.TargetPort = entry.ForwardPort
		} else if !route.Direct {
			entry := revision.Snapshot.Hops[0]
			if err := json.Unmarshal(revision.Snapshot.ServiceRealized, &route.Target); err != nil {
				continue
			}
			var svc struct {
				Protocol string `json:"protocol"`
			}
			_ = json.Unmarshal(revision.Snapshot.ServiceConfig, &svc)
			// 入口终结 2 跳 hy2（P4 §3.2）：端点直接以 hy2 outbound 拨出口
			//（出口公网地址 + realized 端口），不再绕回环管道；其余维持回环现状。
			if svc.Protocol == shared.ProtocolHysteria2 && len(revision.Snapshot.Hops) == 2 &&
				revision.Snapshot.Hops[0].Transport == "hy2" {
				exitHop := revision.Snapshot.Hops[1]
				exitSrv, err := d.st.ServerByID(ctx, exitHop.ServerID)
				if err != nil || route.Target.Port == 0 {
					continue
				}
				route.ExitProtocol = shared.ProtocolHysteria2
				route.TargetAddress = store.ResolveServerAddress(exitSrv, exitHop.Address)
				route.TargetPort = publicPortOf(exitSrv, route.Target.Port)
			} else {
				if entry.ForwardPort == 0 || len(revision.Snapshot.ServiceRealized) == 0 {
					continue
				}
				route.TargetAddress = "127.0.0.1"
				route.TargetPort = entry.ForwardPort
			}
		}
		sort.Strings(route.Users)
		payload.Routes = append(payload.Routes, route)
	}
	sort.Slice(payload.Clients, func(i, j int) bool { return payload.Clients[i].Email < payload.Clients[j].Email })
	sort.Slice(payload.Routes, func(i, j int) bool { return payload.Routes[i].ChainID < payload.Routes[j].ChainID })
	if payload.Config, err = withEndpointListenFamily(payload.Config, listenFamily); err != nil {
		return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
	}
	if len(realizedPayload) > 0 {
		current, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, shared.ApplySharedEndpointPayload{}, false, err
		}
		// 代际字段属于每次 reconcile 的运行时代际元数据，不参与“期望状态是否一致”
		// 判定：确认于旧命令的 payload 带旧 generation，需归一化为 0 再比较。
		normalized := realizedPayload
		var confirmed shared.ApplySharedEndpointPayload
		if json.Unmarshal(realizedPayload, &confirmed) == nil {
			confirmed.SyncGeneration = 0
			if raw, normalizeErr := json.Marshal(confirmed); normalizeErr == nil {
				normalized = raw
			}
		}
		if bytes.Equal(current, normalized) {
			return endpoint, server, payload, true, nil
		}
	}
	return endpoint, server, payload, false, nil
}

// endpointHopAddressFamily 返回跳解析后的公网地址族（§9）：跳地址引用优先，引用
// 失效/为空回退服务器默认地址；服务器或地址不可用时返回空串（不参与监听族推导）。
func (d *Dispatcher) endpointHopAddressFamily(ctx context.Context, hop store.ChainRevisionHop) string {
	server, err := d.st.ServerByID(ctx, hop.ServerID)
	if err != nil {
		return ""
	}
	address := store.ResolveServerAddress(server, hop.Address)
	if address == "" {
		return ""
	}
	return shared.AddressFamily(address)
}

// withEndpointListenFamily 按监听族注入共享端点监听地址（§9）：IPv6 字面量拨入要求
// 监听 "::"（双栈同听，IPv4 客户端仍可连入）；其他族不注入，保持 xray 默认 0.0.0.0，
// 不改动无需 IPv6 的既有部署。只影响下发副本，不写回端点 config_template。
func withEndpointListenFamily(config shared.VirtualConfig, family string) (shared.VirtualConfig, error) {
	if family != shared.AddressFamilyIPv6 {
		return config, nil
	}
	var template map[string]any
	if err := json.Unmarshal(config.Template, &template); err != nil {
		return config, fmt.Errorf("decode endpoint template for listen family: %w", err)
	}
	template["listen"] = "::"
	raw, err := json.Marshal(template)
	if err != nil {
		return config, err
	}
	config.Template = raw
	return config, nil
}
