package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"lattix/backend/internal/logging"
	"lattix/backend/internal/store"
	"lattix/shared"
)

// 链编排状态机（§21.1 五阶段）：出口业务 apply_node → 反向链 portal（出口→入口方向）
// → 反向链 bridge（携带对应 portal 回执的 pubkey/port/uuid/shortID/sni）
// → forward（出口→入口方向）→ 全部跳 active 则链 active。
// 每步经 commands 表下发 apply_chain_hop（离线留队列，复用 §2 重发/死信语义）；
// 任一失败/死信 → 链 failed 且 error 定位到跳，重试只重放失败 piece。
//
// 编排器无内存状态：piece 进度完全由 commands 表（queued/sent=在途，acked=完成，
// failed=待重试重放）与 chain_hops 回执列（portal_port/forward_port 等）推导，重启安全。
// 反向链标记：跳 i → i+1 为反向链当且仅当 hops[i].tunnel_uuid 非空（建链时按下游入站能力快照，
// portal 在跳 i 所在上游机，bridge 在跳 i+1 所在下游机；tunnel_domain 取上游跳 id）。

// StartChain 启动建链编排（panel 建链落库后调用）：链置 applying 并推进第一步。
func (d *Dispatcher) StartChain(ctx context.Context, chainID int64) error {
	if err := d.fsm.Transition(ctx, chainID, store.ChainStatusApplying, "建链编排启动"); err != nil {
		return err
	}
	d.advanceChain(context.Background(), chainID)
	return nil
}

// ResumeChains reconstructs orchestration progress from persisted revisions,
// tasks, and commands. It closes the crash window between acknowledging one
// piece and enqueueing the next, and resumes cleanup not queued before exit.
func (d *Dispatcher) ResumeChains(ctx context.Context) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic("ResumeChains", recovered)
			err = fmt.Errorf("resume chains panic: %v", recovered)
		}
	}()
	chains, err := d.st.ListChains(ctx)
	if err != nil {
		return err
	}
	for _, chain := range chains {
		if chain.PublishedRevisionID != 0 {
			if revision, err := d.st.PublishedChainRevision(ctx, chain.ID); err == nil {
				d.enqueueCleanupTasks(ctx, revision)
			}
		}
		if chain.DesiredRevisionID == 0 {
			continue
		}
		d.recoverEntryEndpointTask(ctx, chain.DesiredRevisionID)
		switch chain.Status {
		case store.ChainStatusApplying, store.ChainStatusActiveUnconfirmed:
			d.advanceChain(ctx, chain.ID)
		case store.ChainStatusActive:
			// 发布窗口竞态遗留（revision 已 active 但未发布）：重启后补发（评审 P2-8）。
			d.maybePublishReadyRevision(ctx, chain.ID)
		case store.ChainStatusWaitingForAgent:
			// 启动时全部 Agent 离线，保持等待；Agent 重连后由
			// ResumeChainsByServer 完成 waiting_for_agent → applying 并推进编排。
			continue
		}
	}
	// 清理任务自愈（启动入口）：废弃已删服务器任务、补入/复位清理队列并按可达性
	// 重算链状态（避免重启后旧 revision 清理任务继续卡住 cleanup_pending）。
	d.ReconcileChainCleanups(ctx)
	// LKG 回滚自愈：补做崩溃窗口内未落地的回滚计划，收敛 pending/悬空补偿任务。
	d.ReconcileChainRollbacks(ctx)
	// 陈旧 sent 命令超时恢复：重启后长时间无回执的命令重发/死信收敛。
	d.ReconcileStaleSentCommands(ctx)
	// 发布副作用 outbox 自愈：扫描未完成条目，拉起后台有界 worker 并重置退避。
	d.ResumePublishOutbox(ctx)
	return nil
}

// RetryChain 重试失败链（§21 只重放失败 piece）：失败跳复位 pending，链回到 applying 后继续编排。
// 已完成的 piece（portal 回执列 / acked 命令）不会重发。
func (d *Dispatcher) RetryChain(ctx context.Context, chainID int64) error {
	// 与 LKG 回滚/强制发布/新编辑共享 rollbackMu：重试同一事务内废弃旧回滚任务及
	// queued/sent 补偿命令并删除回滚状态，杜绝补偿命令晚于新编排执行反转数据面。
	// 锁内只做 DB 状态迁移；advanceChain（会 Flush，可能触发 deadLetter/oversized
	// failChain）在释放锁后执行，避免不可重入 rollbackMu 自死锁。
	err := func() error {
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		chain, err := d.st.ChainByID(ctx, chainID)
		if err != nil {
			return err
		}
		if chain.Status != store.ChainStatusFailed && chain.Status != store.ChainStatusActiveFailed {
			return fmt.Errorf("仅 failed 状态的链可重试（当前 %s）", chain.Status)
		}
		if revision, err := d.st.DesiredChainRevision(ctx, chainID); err == nil {
			if err := d.st.PrepareRevisionForRetry(ctx, revision.ID, "重试编排"); err != nil {
				return err
			}
		}
		hops, err := d.st.ChainHops(ctx, chainID)
		if err != nil {
			return err
		}
		for _, h := range hops {
			if h.Status == store.HopStatusFailed {
				if err := d.st.SetChainHopStatus(ctx, h.ID, store.HopStatusPending, ""); err != nil {
					return err
				}
			}
		}
		if err := d.fsm.Transition(ctx, chainID, store.ChainStatusApplying, "重试编排"); err != nil {
			return err
		}
		return nil
	}()
	if err != nil {
		return err
	}
	d.advanceChain(context.Background(), chainID)
	return nil
}

// advanceChain 按当前 DB 状态推进链编排一步（每次至多一个在途 piece，回执到达后再推进）。
// 触发点：建链/重试、apply_chain_hop 回执、出口节点 apply_result。
func (d *Dispatcher) advanceChain(ctx context.Context, chainID int64) {
	chain, err := d.st.ChainByID(ctx, chainID)
	if err != nil {
		log.Printf("dispatch: chain %d: %v", chainID, err)
		return
	}
	if chain.Status != store.ChainStatusApplying && chain.Status != store.ChainStatusActiveUnconfirmed {
		return // 仅编排中的链可推进（failed 等重试，active/degraded 已完成编排）
	}
	hops, err := d.st.ChainHops(ctx, chainID)
	if err != nil || len(hops) < 1 {
		log.Printf("dispatch: chain %d hops: %v", chainID, err)
		return
	}
	revisionID := int64(0)
	endpointID := chain.EndpointID
	serviceEndpointID := chain.ServiceEndpointID
	var snapshot *store.ChainRevisionSnapshot
	if revision, revisionErr := d.st.DesiredChainRevision(ctx, chainID); revisionErr == nil {
		revisionID = revision.ID
		endpointID = revision.Snapshot.EndpointID
		serviceEndpointID = revision.Snapshot.ServiceEndpointID
		snap := revision.Snapshot
		snapshot = &snap
	}
	pieces, err := d.chainPieces(ctx, chainID, revisionID)
	if err != nil {
		log.Printf("dispatch: chain %d pieces: %v", chainID, err)
		return
	}
	if snapshot != nil {
		applyKeys := map[string]bool{}
		for _, key := range snapshot.ApplyKeys {
			applyKeys[key] = true
		}
		for _, hop := range snapshot.Hops {
			for _, kind := range []string{RevisionPieceForward, RevisionPiecePortal, RevisionPieceBridge} {
				// 复用 piece（不在 apply_keys）：标记为已 acked，编排不得重发。
				// pieces 的读取键为 pieceKey（"<hopID>|<kind>"），apply_keys 为
				// revisionPieceKey（"<kind>/<hopID>"）——两者命名空间不同，须分别使用。
				if !applyKeys[revisionPieceKey(kind, hop.HopID)] {
					pieces[pieceKey(hop.HopID, kind)] = store.CommandStatusAcked
				}
			}
		}
	}
	servers := map[int64]*store.Server{}
	for i := range hops {
		srv, err := d.st.ServerByID(ctx, hops[i].ServerID)
		if err != nil {
			log.Printf("dispatch: chain %d hop %d server %d: %v", chainID, hops[i].ID, hops[i].ServerID, err)
			return
		}
		servers[hops[i].ServerID] = srv
	}
	exit := hops[len(hops)-1]

	// 未托管外部直链出口（§未托管服务器与外部直链出口链路）：无出口业务节点、
	// 无 apply_node，出口跳本身无配置件（forward 只到末位托管跳）——直接置 active。
	external := snapshot != nil && snapshot.ServiceExternal != nil
	var externalExit *shared.ExternalExit
	if external {
		externalExit = snapshot.ServiceExternal
	}
	var exitNode *store.Node
	var rc shared.RealizedConfig
	if external {
		if exit.Status != store.HopStatusActive {
			if err := d.st.SetChainHopStatus(ctx, exit.ID, store.HopStatusActive, ""); err != nil {
				log.Printf("dispatch: chain %d external exit %d active: %v", chainID, exit.ID, err)
				return
			}
		}
		rc.Port = externalExit.Port
	} else {
		// 阶段 1：出口业务 inbound（apply_node；NAT 受限直连机自动端口时携带 port_candidates）。
		node, err := d.st.NodeByID(ctx, exit.NodeID)
		if err != nil {
			log.Printf("dispatch: chain %d exit node %d: %v", chainID, exit.NodeID, err)
			return
		}
		// hy2 出口共享监听（P4）：出口监听由共享端点承载，不走 apply_node。
		// 端点未 active → 触发 reconcile 并等待回执（端点状态机 onEnter 触发受影响链的
		// advance）；active → 镜像 realized 到出口节点（幂等）后继续本调用内的后续阶段
		//（store 层 SetNodeActive 不触发编排推进，故镜像后重读节点直接下落）。
		if serviceEndpointID != 0 && node.Status != store.NodeStatusActive {
			svcEndpoint, err := d.st.SharedEndpointByID(ctx, serviceEndpointID)
			if err != nil {
				log.Printf("dispatch: chain %d service endpoint %d: %v", chainID, serviceEndpointID, err)
				return
			}
			if svcEndpoint.Status != store.EndpointStatusActive {
				if svcEndpoint.Status != store.EndpointStatusApplying {
					if err := d.ReconcileSharedEndpoint(ctx, serviceEndpointID); err != nil {
						log.Printf("dispatch: chain %d reconcile service endpoint: %v", chainID, err)
					}
				}
				return // 等端点 apply 回执
			}
			if err := d.st.SetNodeActive(ctx, node.ID, svcEndpoint.RealizedConfig); err != nil {
				log.Printf("dispatch: chain %d mirror service endpoint realized: %v", chainID, err)
				return
			}
			node, err = d.st.NodeByID(ctx, node.ID)
			if err != nil {
				log.Printf("dispatch: chain %d exit node %d reload: %v", chainID, exit.NodeID, err)
				return
			}
		}
		// 发布快照的 realized 取镜像后的最新节点（hy2 共享监听会在此重读节点，
		// 提前绑定指针会把 pending/空 realized 的旧对象写进 revision，端点路由随之缺 outbound）。
		exitNode = node
		if endpointID != 0 && len(hops) == 1 {
			if !d.confirmRevisionEntryEndpoint(ctx, revisionID, snapshot, hops, node) {
				return
			}
			if hops[0].Status != store.HopStatusActive {
				if err := d.st.SetChainHopStatus(ctx, hops[0].ID, store.HopStatusActive, ""); err != nil {
					return
				}
			}
			if err := d.fsm.Transition(ctx, chainID, store.ChainStatusActive, "单跳共享端点编排完成"); err != nil {
				return
			}
			d.publishDesiredRevision(ctx, chainID, hops, node)
			return
		}
		switch node.Status {
		case store.NodeStatusPending, store.NodeStatusFailed:
			// pending = 首次下发；failed = 链重试只重放失败 piece（§21）。
			var vc shared.VirtualConfig
			if err := json.Unmarshal(node.ConfigTemplate, &vc); err != nil {
				log.Printf("dispatch: chain %d node %d 虚拟配置损坏: %v", chainID, node.ID, err)
				return
			}
			uuids, err := d.st.CatalogNodeUserUUIDs(ctx, node.ID, time.Now())
			if err != nil {
				log.Printf("dispatch: chain %d node %d users: %v", chainID, node.ID, err)
				return
			}
			clients, clientErr := d.nodeDeviceClients(ctx, exit.ServerID, node.ID)
			if clientErr != nil {
				log.Printf("dispatch: chain %d node %d device clients: %v", chainID, node.ID, clientErr)
				return
			}
			payload := shared.ApplyNodePayload{
				RevisionID:     revisionID,
				NodeID:         node.ID,
				Config:         vc,
				UserUUIDs:      uuids,
				Clients:        clients,
				DestCandidates: d.opts.DestCandidates,
			}
			// NAT 受限直连机总是携带监听侧候选（自动挑选 + 手动端口段内校验，§21）。
			payload.PortCandidates = listenCandidatesOf(servers[exit.ServerID])
			if err := d.st.SetNodeApplying(ctx, node.ID); err != nil {
				log.Printf("dispatch: chain %d node %d applying: %v", chainID, node.ID, err)
				return
			}
			var commandID int64
			if revisionID != 0 {
				commandID, err = d.enqueueRevisionTask(ctx, exit.ServerID, shared.TypeApplyNode, payload,
					revisionID, revisionPieceKey(RevisionPieceService, node.ID))
			} else {
				commandID, err = d.Enqueue(ctx, exit.ServerID, shared.TypeApplyNode, payload)
			}
			if err != nil {
				log.Printf("dispatch: chain %d enqueue apply_node: %v", chainID, err)
			}
			_ = commandID
			return
		case store.NodeStatusApplying:
			return // 等待回执
		}
		if err := json.Unmarshal(node.RealizedConfig, &rc); err != nil || rc.Port == 0 {
			log.Printf("dispatch: chain %d: 出口节点 %d realized_config 不可用: %v", chainID, node.ID, err)
			return
		}
		if len(hops) == 1 {
			if hops[0].ForwardPort != rc.Port {
				if err := d.st.SetChainHopForwardPort(ctx, hops[0].ID, rc.Port); err != nil {
					log.Printf("dispatch: chain %d single-hop port: %v", chainID, err)
					return
				}
				hops[0].ForwardPort = rc.Port
			}
			if hops[0].Status != store.HopStatusActive {
				if err := d.st.SetChainHopStatus(ctx, hops[0].ID, store.HopStatusActive, ""); err != nil {
					return
				}
			}
			if err := d.fsm.Transition(ctx, chainID, store.ChainStatusActive, "单跳编排完成"); err != nil {
				log.Printf("dispatch: chain %d active: %v", chainID, err)
			}
			d.publishDesiredRevision(ctx, chainID, hops, exitNode)
			return
		}
	}

	// 阶段 2：反向链 portal（出口→入口方向逐个；portal 在反向链上游机）。
	for i := len(hops) - 2; i >= 0; i-- {
		up, down := hops[i], hops[i+1]
		if up.TunnelUUID == "" || (up.PortalPort != 0 && up.PortalPublicKey != "") {
			continue // 直连段无 portal / 已完成
		}
		if up.Status == store.HopStatusFailed || pieceInFlight(pieces, up.ID, shared.HopKindPortal) {
			return
		}
		// bridge 在下游机执行：拨入地址按下游机可达的地址族解析，portal 监听族随之派生
		// （仅 IPv4 出口机反向拨 IPv6 入口机时取入口机 IPv4，避免 tunnel 永久建不起来）。
		portalDialAddress := store.ResolveDialableAddress(servers[up.ServerID], servers[down.ServerID], up.Address)
		spec := &shared.PortalSpec{
			Tag:            shared.ChainPortalTag(up.ID),
			TunnelDomain:   shared.TunnelDomain(chainID, up.ID),
			Port:           0, // 自动（NAT 受限直连机从可用段分配，§21）
			PortCandidates: listenCandidatesOf(servers[up.ServerID]),
			TunnelUUID:     up.TunnelUUID,
			ShortID:        tunnelShortID(up.TunnelUUID),
			Dest:           d.portalDest(),
			ServerNames:    []string{destHost(d.portalDest())},
			ListenFamily:   listenFamilyOf(portalDialAddress), // bridge 将拨入的地址族（§9）
		}
		d.enqueueHop(ctx, chainID, revisionID, up, shared.HopKindPortal, shared.ApplyChainHopPayload{
			ChainID:        chainID,
			RevisionID:     revisionID,
			HopID:          up.ID,
			Kind:           shared.HopKindPortal,
			Portal:         spec,
			DestCandidates: d.opts.DestCandidates,
		})
		return
	}

	// 阶段 3：反向链 bridge（下游机；携带对应 portal 回执的 pubkey/port 与下发值 uuid/shortID/sni）。
	for i := len(hops) - 2; i >= 0; i-- {
		up, down := hops[i], hops[i+1]
		if up.TunnelUUID == "" || pieces[pieceKey(down.ID, shared.HopKindBridge)] == store.CommandStatusAcked {
			continue
		}
		if down.Status == store.HopStatusFailed || pieceInFlight(pieces, down.ID, shared.HopKindBridge) {
			return
		}
		upSrv := servers[up.ServerID]
		// bridge 拨入地址：hop 引用实时解析，失效回退默认；再按执行 bridge 的下游机
		// 可达地址族收敛（与上面 portal 的 listen_family 同一口径）。
		portalAddress := store.ResolveDialableAddress(upSrv, servers[down.ServerID], up.Address)
		serverName := up.PortalServerName
		if serverName == "" {
			serverName = destHost(d.portalDest()) // 回退白名单首位（旧回执无 server_name）
		}
		spec := &shared.BridgeSpec{
			TunnelDomain:  shared.TunnelDomain(chainID, up.ID),
			PortalAddress: portalAddress,
			PortalPort:    publicPortOf(upSrv, up.PortalPort), // bridge 外拨，取公网侧端口
			TunnelUUID:    up.TunnelUUID,
			PublicKey:     up.PortalPublicKey,
			ShortID:       tunnelShortID(up.TunnelUUID),
			ServerName:    serverName, // portal 回执的实际 SNI（dest 预检可能 fallback）
		}
		d.enqueueHop(ctx, chainID, revisionID, down, shared.HopKindBridge, shared.ApplyChainHopPayload{
			ChainID:    chainID,
			RevisionID: revisionID,
			HopID:      down.ID,
			Kind:       shared.HopKindBridge,
			Bridge:     spec,
		})
		return
	}

	// 阶段 4：forward（出口→入口方向：中间跳先，入口最后——客户端永不见到半成品入口）。
	// 目标：反向链 → 127.0.0.1:下一跳监听端口 + via_tunnel_domain；
	// 直连 → 下一跳 server.address:公网端口（出口跳 = 出口业务 realized 端口）。
	// hy2 段治理与末段拨号参数（P4 §3.2）：快照 ServiceConfig 的 port_hop 决定逐跳保留
	// 段长；跳 transport 取自 revision 快照（chain_hops 表不存 transport 列）。
	hopTransports := map[int64]string{}
	portHop := ""
	hopSpanStart := 0
	serviceUUID := ""
	if snapshot != nil {
		for _, h := range snapshot.Hops {
			hopTransports[h.HopID] = h.Transport
		}
		serviceUUID = snapshot.ServiceUUID
		var svcVirtual struct {
			PortHop string `json:"port_hop"`
		}
		if err := json.Unmarshal(snapshot.ServiceConfig, &svcVirtual); err == nil && svcVirtual.PortHop != "" {
			if start, _, err := shared.ParsePortHop(svcVirtual.PortHop); err == nil {
				portHop = svcVirtual.PortHop
				hopSpanStart = start
			}
		}
	}
	for i := len(hops) - 2; i >= 0; i-- {
		hop := hops[i]
		transport := hopTransports[hop.ID]
		// 入口终结 2 跳 hy2（P4 §3.2）：入口即末跳，共享端点直接以 hy2 outbound 拨出口，
		// hop0 无 forward 管道（piece 亦不在 apply_keys，双保险）。
		if i == 0 && len(hops) == 2 && transport == "hy2" {
			continue
		}
		if hop.ForwardPort != 0 && pieces[pieceKey(hop.ID, shared.HopKindForward)] == store.CommandStatusAcked {
			continue
		}
		if hop.Status == store.HopStatusFailed || pieceInFlight(pieces, hop.ID, shared.HopKindForward) {
			return
		}
		spec := &shared.ForwardSpec{
			Tag:  shared.ChainForwardTag(hop.ID),
			Port: hop.ForwardPort, // 0 = 自动（用户未指定的入口/中间跳）
			// dokodemo 管道按出口协议分层：ss 出口监听 tcp,udp（UDP 中转），其余 tcp（§3.2）。
			// 外部直链出口协议均为 TCP 承载（UDP 协议不入外部出口），管道恒 tcp。
			Network: forwardPipeLayers(external, exitNode),
		}
		if i == 0 && endpointID != 0 {
			spec.LocalOnly = true
		}
		// NAT 受限直连机非回环监听（手动/自动端口）总是携带监听侧候选（§21）：
		// 自动 → Agent 段内挑空闲；手动 → Agent 校验段内归属（面板已校验，双保险）。
		if !spec.LocalOnly {
			spec.PortCandidates = listenCandidatesOf(servers[hop.ServerID])
			// 监听族按本跳解析后的公网地址派生：IPv6 字面量 → 监听 ::（§9）。
			spec.ListenFamily = listenFamilyOf(store.ResolveServerAddress(servers[hop.ServerID], hop.Address))
		}
		// hy2 端到端跳跃段（P4 §3.2）：出口 port_hop 非空时，各跳保留段
		// [forward_port, forward_port+段长-1]（全跳同段，逐端口 1:1；段终点随 spec 下发）。
		if transport != "hy2" {
			spec.HopPortEnd = shared.ForwardPortHopEnd(spec.Port, portHop)
		}
		// 入口终结末段（transport="hy2"）：本跳 xray 以 hy2 outbound 直拨出口（UDP），
		// 不再生成 freedom 直连；拨号参数 = 出口公网地址 + realized + 派生 tunnel 口令。
		if transport == "hy2" {
			dial := &shared.Hy2DialSpec{
				Address:      store.ResolveServerAddress(servers[exit.ServerID], exit.Address),
				Port:         publicPortOf(servers[exit.ServerID], rc.Port),
				Auth:         shared.Hy2UserPassword(serviceUUID),
				SNI:          rc.SNI,
				CertSHA256:   rc.CertSHA256,
				ObfsPassword: rc.ObfsPassword,
				UpMbps:       rc.UpMbps,
				DownMbps:     rc.DownMbps,
				PortHop:      rc.PortHop,
			}
			if rc.PortHop != "" {
				if start, _, err := shared.ParsePortHop(rc.PortHop); err == nil {
					dial.Port = publicPortOf(servers[exit.ServerID], start) // 段起点为基址
				}
			}
			spec.Hy2Target = dial
			spec.Network = "udp" // 本跳 dokodemo 只接 UDP（入口侧流量已是 UDP 隧道包）
		}
		reverse := hop.TunnelUUID != "" // 本跳 → 下一跳为反向链
		next := hops[i+1]
		if i == len(hops)-2 {
			// 下一跳为出口：外部直链出口 → 拨外部节点 host:port；托管出口 → 出口业务
			// realized 端口。
			if external {
				spec.TargetAddress = store.ResolveServerAddress(servers[next.ServerID], "")
				spec.TargetPort = externalExit.Port
			} else if reverse {
				spec.TargetAddress = "127.0.0.1"
				spec.TargetPort = rc.Port
				spec.ViaTunnelDomain = shared.TunnelDomain(chainID, hop.ID)
			} else {
				spec.TargetAddress = store.ResolveServerAddress(servers[next.ServerID], next.Address)
				spec.TargetPort = publicPortOf(servers[next.ServerID], rc.Port)
				// hy2 端到端跳跃段（评审 #1）：agent 段内附加 inbound 按 TargetPort 同号
				// 换算目标端口，而出口 DNAT 只覆盖段——末段目标须为段起点，否则段内
				// 仅起点端口可通（入口终结末段与端点 route 路径无此换算，不受影响）。
				if portHop != "" && transport != "hy2" {
					spec.TargetPort = publicPortOf(servers[next.ServerID], hopSpanStart)
				}
			}
		} else {
			// 下一跳为中间跳：目标 = 其 forward 端口（反向取回环监听侧，直连取公网侧）。
			if reverse {
				spec.TargetAddress = "127.0.0.1"
				spec.TargetPort = next.ForwardPort
				spec.ViaTunnelDomain = shared.TunnelDomain(chainID, hop.ID)
			} else {
				spec.TargetAddress = store.ResolveServerAddress(servers[next.ServerID], next.Address)
				spec.TargetPort = publicPortOf(servers[next.ServerID], next.ForwardPort)
			}
		}
		d.enqueueHop(ctx, chainID, revisionID, hop, shared.HopKindForward, shared.ApplyChainHopPayload{
			ChainID:    chainID,
			RevisionID: revisionID,
			HopID:      hop.ID,
			Kind:       shared.HopKindForward,
			Forward:    spec,
		})
		return
	}

	if !d.confirmRevisionEntryEndpoint(ctx, revisionID, snapshot, hops, exitNode) {
		return
	}
	// 阶段 5：全部 piece 完成 → 跳 active → 链 active（随后按在线性推导是否 degraded）。
	for i := range hops {
		if hops[i].Status != store.HopStatusActive {
			if err := d.st.SetChainHopStatus(ctx, hops[i].ID, store.HopStatusActive, ""); err != nil {
				log.Printf("dispatch: chain %d hop %d active: %v", chainID, hops[i].ID, err)
				return
			}
		}
	}
	if err := d.fsm.Transition(ctx, chainID, store.ChainStatusActive, "编排完成"); err != nil {
		log.Printf("dispatch: chain %d active: %v", chainID, err)
		return
	}
	log.Printf("dispatch: chain %d active（%d 跳）", chainID, len(hops))
	d.publishDesiredRevision(ctx, chainID, hops, exitNode)
	d.fsm.Evaluate(ctx, chainID)
}

// forwardPipeLayers 返回 forward 管道的监听层：外部直链出口恒 tcp（外部协议均为
// TCP 承载），托管出口按出口协议分层（ss 为 tcp,udp，§3.2）。
func forwardPipeLayers(external bool, exitNode *store.Node) string {
	if external || exitNode == nil {
		return "tcp"
	}
	return shared.PortLayers(exitNode.Protocol)
}

func (d *Dispatcher) publishDesiredRevision(ctx context.Context, chainID int64, hops []store.ChainHop, node *store.Node) {
	revision, err := d.st.DesiredChainRevision(ctx, chainID)
	if err != nil {
		return
	}
	if node != nil {
		revision.Snapshot.ServiceRealized = append(json.RawMessage(nil), node.RealizedConfig...)
	}
	mergeSnapshotHopFields(&revision.Snapshot, hops, false)
	if err := d.st.UpdateChainRevision(ctx, revision.ID, store.RevisionStatusActive, "", revision.Snapshot); err != nil {
		log.Printf("dispatch: chain %d revision snapshot: %v", chainID, err)
		return
	}
	previous, _ := d.st.PublishedChainRevision(ctx, chainID)
	if err := d.st.PublishChainRevision(ctx, revision.ID, false, store.ChainStatusActive); err != nil {
		if errors.Is(err, store.ErrEntryEndpointUnconfirmed) {
			d.recoverEntryEndpointTask(ctx, revision.ID)
			return
		}
		if errors.Is(err, store.ErrChainStatusChanged) {
			// 发布窗口内链状态被并发改写（Evaluate 降级等）：revision 已置 active 但
			// 尚未发布。链恢复 active 后由 maybePublishReadyRevision 补发（评审 P2-8）。
			log.Printf("dispatch: chain %d publish raced with chain status change; deferred to recovery", chainID)
			d.fsm.Evaluate(ctx, chainID)
			return
		}
		log.Printf("dispatch: chain %d publish revision: %v", chainID, err)
		return
	}
	// 链路拓扑变化（§链路统计）：立即触发一轮全量测速（在途轮次完成后依次执行）。
	probeCtx := context.WithoutCancel(ctx)
	safeGo("dispatch.latency_probe_round", func() { d.RunLatencyProbeRound(probeCtx) })
	if d.events.OnChainPublished != nil {
		if err := d.events.OnChainPublished(ctx, chainID); err != nil {
			log.Printf("dispatch: enqueue subscriptions for chain %d: %v", chainID, err)
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindChainPublished, chainID)
		}
	} else {
		d.completePublishOutbox(ctx, store.OutboxKindChainPublished, chainID)
	}
	if err := d.cleanupPublishedRevision(ctx, previous, revision); err != nil {
		log.Printf("dispatch: chain %d cleanup published revision: %v", chainID, err)
	}
	if err := d.reconcilePublishedEndpoints(ctx, previous, revision, revision.Snapshot.AwaitEntryEndpoint); err != nil {
		log.Printf("dispatch: chain %d reconcile shared endpoint: %v", chainID, err)
	}
	if revision.Snapshot.EndpointID != 0 {
		// 端点刚置 applying，立即重算链状态（若端点未 active 则链进入 degraded，待 ack 后恢复）。
		d.fsm.Evaluate(ctx, chainID)
	}
}

// mergeSnapshotHopFields 把最新 hop 的端口/密钥字段合并回 revision 快照（发布与强制发布共用）。
// keepNonZeroForward 为 true 时仅在 hop.ForwardPort 非零时覆盖（强制发布保留快照中已确认的入口端口）。
func mergeSnapshotHopFields(snapshot *store.ChainRevisionSnapshot, hops []store.ChainHop, keepNonZeroForward bool) {
	byID := make(map[int64]store.ChainHop, len(hops))
	for _, hop := range hops {
		byID[hop.ID] = hop
	}
	for i := range snapshot.Hops {
		hop, ok := byID[snapshot.Hops[i].HopID]
		if !ok {
			continue
		}
		if !keepNonZeroForward || hop.ForwardPort != 0 {
			snapshot.Hops[i].ForwardPort = hop.ForwardPort
		}
		snapshot.Hops[i].PortalPort = hop.PortalPort
		snapshot.Hops[i].PortalPublicKey = hop.PortalPublicKey
		snapshot.Hops[i].PortalServerName = hop.PortalServerName
	}
}

// reconcilePublishedEndpoints 发布后按快照引用变化 reconcile 共享端点：旧端点不再被引用
// 时回收、新端点置 applying。新旧端点都会尝试 reconcile，返回首个原始错误
// （不包装，调用方决定记日志还是中断流程）。
func (d *Dispatcher) reconcilePublishedEndpoints(ctx context.Context, previous, revision *store.ChainRevision, entryApplied bool) error {
	var firstErr error
	if previous != nil && previous.Snapshot.EndpointID != 0 &&
		previous.Snapshot.EndpointID != revision.Snapshot.EndpointID {
		if err := d.reconcileOrCleanupReplacedEndpoint(ctx, previous.Snapshot.EndpointID); err != nil {
			firstErr = err
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindEndpointReconcile, previous.Snapshot.EndpointID)
		}
	}
	if revision.Snapshot.EndpointID != 0 {
		var realizedPayload json.RawMessage
		if entryApplied {
			realizedPayload = d.confirmedEntryPayload(ctx, revision.ID)
		}
		if err := d.reconcileSharedEndpoint(ctx, revision.Snapshot.EndpointID, 0, realizedPayload); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindEndpointReconcile, revision.Snapshot.EndpointID)
		}
	}
	// hy2 出口共享监听（P4）：与入口端点同模式 reconcile（0 跳过、新旧去重）。
	if previous != nil && previous.Snapshot.ServiceEndpointID != 0 &&
		previous.Snapshot.ServiceEndpointID != revision.Snapshot.ServiceEndpointID {
		if err := d.reconcileOrCleanupReplacedEndpoint(ctx, previous.Snapshot.ServiceEndpointID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindEndpointReconcile, previous.Snapshot.ServiceEndpointID)
		}
	}
	if revision.Snapshot.ServiceEndpointID != 0 &&
		revision.Snapshot.ServiceEndpointID != revision.Snapshot.EndpointID {
		if err := d.ReconcileSharedEndpoint(ctx, revision.Snapshot.ServiceEndpointID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindEndpointReconcile, revision.Snapshot.ServiceEndpointID)
		}
	}
	return firstErr
}

// reconcileOrCleanupReplacedEndpoint 处理修订发布后被替换掉的旧共享端点：
// 若旧端点因服务器转为受限 NAT/仅出口档而越界且不再被任何链引用，直接删行并下发移除，
// 避免在 Agent 上继续保留越界端口监听；其余场景沿用常规 ReconcileSharedEndpoint。
func (d *Dispatcher) reconcileOrCleanupReplacedEndpoint(ctx context.Context, oldID int64) error {
	ep, err := d.st.SharedEndpointByID(ctx, oldID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	srv, err := d.st.ServerByID(ctx, ep.ServerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if srv.IsExternal() {
		return nil
	}
	staleOrOutOfRange := false
	if srv.MachineType == store.MachineTypeNAT {
		if ranges, parseErr := shared.ParsePortRanges(srv.AllowedPorts); parseErr == nil && len(ranges) > 0 &&
			ep.Port > 0 && !shared.InListenRanges(ranges, ep.Port) {
			staleOrOutOfRange = true
		} else if parseErr == nil && len(ranges) == 0 && ep.Protocol == shared.ProtocolHysteria2 {
			var cfg struct {
				PortHop string `json:"port_hop"`
			}
			if json.Unmarshal(ep.ConfigTemplate, &cfg) == nil && cfg.PortHop != "" {
				staleOrOutOfRange = true
			}
		}
	}
	if staleOrOutOfRange {
		deleted, delErr := d.st.DeleteSharedEndpointIfUnused(ctx, oldID)
		if delErr != nil {
			return delErr
		}
		if deleted {
			_, err := d.Enqueue(ctx, ep.ServerID, shared.TypeRemoveSharedEndpoint,
				shared.RemoveSharedEndpointPayload{EndpointID: oldID})
			return err
		}
	}
	return d.ReconcileSharedEndpoint(ctx, oldID)
}

// maybePublishReadyRevision 自愈发布窗口竞态（评审 P2-8）：链已 active 且 desired
// revision 已被置为 active 却尚未发布（PublishChainRevision CAS 被并发状态改写
// 打断）时，在链恢复 active 后于此补发发布，避免新 revision 无人再发布。
func (d *Dispatcher) maybePublishReadyRevision(ctx context.Context, chainID int64) {
	chain, err := d.st.ChainByID(ctx, chainID)
	if err != nil || chain.Status != store.ChainStatusActive || chain.DesiredRevisionID == 0 {
		return
	}
	revision, err := d.st.DesiredChainRevision(ctx, chainID)
	if err != nil || revision.Status != store.RevisionStatusActive {
		return
	}
	var node *store.Node
	if revision.Snapshot.ServiceExternal == nil {
		node, err = d.st.NodeByID(ctx, revision.Snapshot.ServiceNodeID)
		if err != nil {
			log.Printf("dispatch: chain %d ready revision %d node: %v", chainID, revision.ID, err)
			return
		}
	}
	hops, err := d.st.ChainHops(ctx, chainID)
	if err != nil || len(hops) == 0 {
		log.Printf("dispatch: chain %d ready revision %d hops: %v", chainID, revision.ID, err)
		return
	}
	log.Printf("dispatch: chain %d re-publishing ready revision %d", chainID, revision.ID)
	d.publishDesiredRevision(ctx, chainID, hops, node)
}

func (d *Dispatcher) ForcePublishRevision(ctx context.Context, chainID int64) error {
	// 与 LKG 回滚/RetryChain/新编辑共享 rollbackMu：强制发布在同一事务内废弃旧
	// 回滚任务/命令并删除回滚状态，防止残留补偿命令覆盖强制发布结果。锁内只做校验、
	// 状态更新与发布事务；订阅回调/清理/端点 reconcile/advanceChain 全部释放锁后执行。
	var revision *store.ChainRevision
	var chain *store.Chain
	var previous *store.ChainRevision
	err := func() error {
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		var err error
		revision, err = d.st.DesiredChainRevision(ctx, chainID)
		if err != nil {
			return err
		}
		// 链状态机校验强制发布前置状态：编排中（applying/waiting_for_agent）、
		// 已强制发布（active_unconfirmed）、失败编辑（failed/active_failed）。
		// 已上线（active/degraded/cleanup_pending/invalid）与已删除链不允许强制发布。
		var chainErr error
		chain, chainErr = d.st.ChainByID(ctx, chainID)
		if chainErr != nil {
			return chainErr
		}
		switch chain.Status {
		case store.ChainStatusApplying, store.ChainStatusWaitingForAgent,
			store.ChainStatusActiveUnconfirmed, store.ChainStatusFailed, store.ChainStatusActiveFailed:
		default:
			return fmt.Errorf("强制发布失败：链路状态 %s 不允许强制发布（仅编排中或失败的链可强制发布）", chain.Status)
		}
		if !validChainTransition(chain.Status, store.ChainStatusActiveUnconfirmed) {
			return fmt.Errorf("强制发布失败：链路状态 %s 不允许强制发布", chain.Status)
		}
		if target := strings.TrimSpace(d.opts.PanelVersion); target != "" && target != "dev" {
			tasks, err := d.st.RevisionTasks(ctx, revision.ID)
			if err != nil {
				return err
			}
			for _, task := range tasks {
				if task.Phase != "apply" || task.Status == store.RevisionTaskAcked {
					continue
				}
				server, err := d.st.ServerByID(ctx, task.ServerID)
				if err != nil {
					return fmt.Errorf("强制发布失败：任务服务器 %d 不存在", task.ServerID)
				}
				if server.AgentVersion != target {
					return fmt.Errorf("强制发布失败：服务器 %s 的 Agent 版本为 %q，须先同步到 Panel 版本 %s",
						server.Alias, server.AgentVersion, target)
				}
			}
		}
		previous, _ = d.st.PublishedChainRevision(ctx, chainID)
		directShared := revision.Snapshot.EndpointID != 0 && len(revision.Snapshot.Hops) == 1
		// 外部直链出口无出口业务节点：订阅入口恒为入口 Endpoint，不需要出口生效参数。
		if revision.Snapshot.ServiceExternal == nil && len(revision.Snapshot.ServiceRealized) == 0 && !directShared {
			var source json.RawMessage
			if node, err := d.st.NodeByID(ctx, revision.Snapshot.ServiceNodeID); err == nil && len(node.RealizedConfig) > 0 {
				source = node.RealizedConfig
			} else if previous != nil {
				source = previous.Snapshot.ServiceRealized
			}
			if len(source) == 0 {
				return fmt.Errorf("强制发布失败：出口 Agent 尚未产生可用于订阅的生效参数")
			}
			realized, err := forcedServiceRealized(revision.Snapshot.ServiceConfig, source)
			if err != nil {
				return err
			}
			revision.Snapshot.ServiceRealized = realized
		}
		if hops, err := d.st.ChainHops(ctx, chainID); err == nil {
			mergeSnapshotHopFields(&revision.Snapshot, hops, true)
		}
		if len(revision.Snapshot.Hops) == 1 && revision.Snapshot.Hops[0].ForwardPort == 0 {
			var realized shared.RealizedConfig
			if json.Unmarshal(revision.Snapshot.ServiceRealized, &realized) == nil {
				revision.Snapshot.Hops[0].ForwardPort = realized.Port
			}
		}
		if len(revision.Snapshot.Hops) == 0 || revision.Snapshot.Hops[0].ForwardPort == 0 && !directShared {
			return fmt.Errorf("强制发布失败：入口 Agent 尚未确认可用于订阅的监听端口；请指定固定入口端口或等待 Agent 在线")
		}
		// 强制发布废弃旧回滚：清除失败 revision 的 staged 标志，发布后按已发布快照重建路由。
		revision.Snapshot.EntryEndpointStaged = false
		if err := d.st.UpdateChainRevisionForForcePublish(ctx, revision.ID, store.RevisionStatusActiveUnconfirmed, "", revision.Snapshot); err != nil {
			return err
		}
		// 发布事务（DB/outbox，无 Flush）仍在锁内提交，避免并发编辑/重试插入；
		// 订阅回调/清理入队/端点 reconcile/advanceChain（均可能 Flush）在释放锁后执行。
		if err := d.st.PublishChainRevision(ctx, revision.ID, true, chain.Status); err != nil {
			if errors.Is(err, store.ErrChainStatusChanged) {
				return fmt.Errorf("强制发布失败：链路状态已并发变化，请刷新后重试: %w", err)
			}
			return err
		}
		return nil
	}()
	if err != nil {
		return err
	}
	if err := d.finishForcedPublishEffects(ctx, chainID, previous, revision); err != nil {
		return err
	}
	d.advanceChain(context.Background(), chainID)
	return nil
}

// finishForcedPublishEffects 强制发布提交后的副作用（释放 rollbackMu 后执行）：
// 通知订阅重建、清理旧 revision 并 reconcile 端点。
func (d *Dispatcher) finishForcedPublishEffects(ctx context.Context, chainID int64,
	previous *store.ChainRevision, revision *store.ChainRevision) error {
	if d.events.OnChainPublished != nil {
		if err := d.events.OnChainPublished(ctx, chainID); err != nil {
			log.Printf("dispatch: enqueue subscriptions for chain %d: %v", chainID, err)
		} else {
			d.completePublishOutbox(ctx, store.OutboxKindChainPublished, chainID)
		}
	} else {
		d.completePublishOutbox(ctx, store.OutboxKindChainPublished, chainID)
	}
	if err := d.cleanupPublishedRevision(ctx, previous, revision); err != nil {
		log.Printf("dispatch: chain %d cleanup published revision: %v", chainID, err)
	}
	if err := d.reconcilePublishedEndpoints(ctx, previous, revision, false); err != nil {
		return err
	}
	return nil
}

func forcedServiceRealized(serviceConfig, previousRealized json.RawMessage) (json.RawMessage, error) {
	var virtual shared.VirtualConfig
	if err := json.Unmarshal(serviceConfig, &virtual); err != nil {
		return nil, fmt.Errorf("强制发布失败：出口协议配置损坏")
	}
	var realized shared.RealizedConfig
	if err := json.Unmarshal(previousRealized, &realized); err != nil || realized.Port == 0 {
		return nil, fmt.Errorf("强制发布失败：没有可复用的出口生效端口")
	}
	if virtual.Port != 0 {
		realized.Port = virtual.Port
	}
	realized.Flow = virtual.Flow
	realized.Network = virtual.Network
	realized.ServiceName = virtual.ServiceName
	realized.Path = virtual.Path
	realized.Mode = virtual.Mode
	realized.Host = virtual.Host
	realized.Method = virtual.Method
	realized.Fingerprint = virtual.Fingerprint
	realized.ObfsPassword = virtual.ObfsPassword
	realized.UpMbps = virtual.UpMbps
	realized.DownMbps = virtual.DownMbps
	realized.PortHop = virtual.PortHop
	if shared.IsRealityProtocol(virtual.Protocol) && realized.PublicKey == "" {
		return nil, fmt.Errorf("强制发布失败：新 Reality 配置尚无 Agent 生成的 public_key，请等待出口 Agent 在线")
	}
	if virtual.Encryption != "" && realized.Encryption == "" {
		return nil, fmt.Errorf("强制发布失败：VLESS Encryption 尚无 Agent 生成的客户端参数，请等待出口 Agent 在线")
	}
	if virtual.Protocol == shared.ProtocolShadowsocks && shared.Is2022Method(virtual.Method) && realized.PSK == "" {
		return nil, fmt.Errorf("强制发布失败：Shadowsocks 2022 尚无 Agent 生成的 PSK，请等待出口 Agent 在线")
	}
	if virtual.Protocol == shared.ProtocolHysteria2 && realized.SNI == "" {
		return nil, fmt.Errorf("强制发布失败：hysteria2 尚无 Agent 上报的 TLS 参数，请等待出口 Agent 在线")
	}
	raw, err := json.Marshal(realized)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (d *Dispatcher) cleanupPublishedRevision(ctx context.Context, previous, current *store.ChainRevision) error {
	if previous == nil || current == nil || previous.ID == current.ID {
		return nil
	}
	if err := d.enqueueCleanupTasks(ctx, current); err != nil {
		return err
	}
	// 正常路径清理任务全部入队后同步完成 outbox；失败保留 pending 由 worker 重试。
	d.completePublishOutbox(ctx, store.OutboxKindCleanupPublished, current.ID)
	return nil
}

func (d *Dispatcher) enqueueCleanupTasks(ctx context.Context, current *store.ChainRevision) error {
	tasks, err := d.st.RevisionTasks(ctx, current.ID)
	if err != nil {
		log.Printf("dispatch: revision %d cleanup tasks: %v", current.ID, err)
		return err
	}
	var firstErr error
	for _, task := range tasks {
		if task.Phase != "cleanup" || task.Status != store.RevisionTaskPending {
			continue
		}
		if err := d.enqueueCleanupTask(ctx, current, task); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	d.refreshCleanupStatus(ctx, current.ID)
	return firstErr
}

// enqueueCleanupTask 入队单条 pending 清理任务（remove_node / remove_chain_hop）。
// 目标服务器已删除时直接废弃任务：既无投递目标，也不应再参与链状态推导。
func (d *Dispatcher) enqueueCleanupTask(ctx context.Context, revision *store.ChainRevision, task store.ChainRevisionTask) error {
	srv, err := d.st.ServerByID(ctx, task.ServerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			d.abandonCleanupTask(ctx, task, "服务器已删除")
			return nil
		}
		log.Printf("dispatch: revision %d cleanup task %s server %d: %v",
			revision.ID, task.TaskKey, task.ServerID, err)
		return err
	}
	if srv.IsExternal() {
		d.abandonCleanupTask(ctx, task, "服务器已转为外部直链节点")
		return nil
	}
	if task.Kind == RevisionPieceService {
		_, err = d.enqueueRevisionTask(ctx, task.ServerID, shared.TypeRemoveNode,
			shared.RemoveNodePayload{NodeID: task.HopID}, revision.ID, task.TaskKey)
	} else {
		_, err = d.enqueueRevisionTask(ctx, task.ServerID, shared.TypeRemoveChainHop,
			shared.RemoveChainHopPayload{HopID: task.HopID, Kind: task.Kind}, revision.ID, task.TaskKey)
	}
	if err != nil {
		log.Printf("dispatch: revision %d enqueue cleanup %s: %v", revision.ID, task.TaskKey, err)
	}
	return err
}

// abandonCleanupTask 废弃清理任务（目标服务器已删除等无投递目标场景）。
func (d *Dispatcher) abandonCleanupTask(ctx context.Context, task store.ChainRevisionTask, reason string) {
	abandoned, err := d.st.AbandonRevisionTask(ctx, task.ID, reason)
	if err != nil {
		log.Printf("dispatch: abandon cleanup task %d: %v", task.ID, err)
		return
	}
	if abandoned {
		log.Printf("dispatch: cleanup task %d (%s) abandoned: %s", task.ID, task.TaskKey, reason)
	}
}

// refreshCleanupStatus 按清理任务可达性刷新链状态（§21.1 清理阶段）。阻塞语义：
//   - 仅 pending/queued 且目标服务器存在、在线且业务命令未被版本门控时阻塞
//     （链 → cleanup_pending，展示清理进度）；
//   - 目标服务器离线/已删除不阻塞：remove 命令保留在 commands 队列，Agent 重连后照常下发；
//   - 版本门控（Agent 版本未同步）期间业务命令一律不投递、attempts 不增长、也不会死信，
//     按「在线」阻塞会让链永久停在 cleanup_pending，故不阻塞；
//   - acked/failed/abandoned 为终态，不阻塞（死信/回执失败不得让链永久等待）。
//
// cleanup_pending 只是清理展示态，不能掩盖运行时健康：结尾统一 Evaluate，让跳离线、
// 端点未生效等运行时不满足条件时按既有 FSM 推导为 degraded（带告警与可操作原因）。
// 无阻塞任务（含已无清理任务的历史残留）时 cleanup_pending → active 后再 Evaluate。
func (d *Dispatcher) refreshCleanupStatus(ctx context.Context, revisionID int64) {
	revision, err := d.st.ChainRevisionByID(ctx, revisionID)
	if err != nil {
		return
	}
	tasks, err := d.st.RevisionTasks(ctx, revisionID)
	if err != nil {
		log.Printf("dispatch: revision %d cleanup tasks: %v", revisionID, err)
		return
	}
	blocking := false
	for _, task := range tasks {
		if task.Phase != "cleanup" {
			continue
		}
		if d.cleanupTaskBlocks(ctx, task) {
			blocking = true
			break
		}
	}
	chain, err := d.st.ChainByID(ctx, revision.ChainID)
	if err != nil || chain.DesiredRevisionID != 0 || chain.PublishedRevisionID != revisionID {
		return
	}
	if blocking {
		// 仅从 active 进入 cleanup_pending：degraded 优先级更高（运行时不可用必须可见），
		// 否则 cleanup_pending ↔ degraded 会在周期 refresh/Evaluate 之间来回抖动。
		if chain.Status == store.ChainStatusActive {
			if err := d.fsm.transitionFrom(ctx, chain, store.ChainStatusCleanupPending,
				"旧 revision 配置等待清理"); err != nil {
				return
			}
		}
		d.fsm.Evaluate(ctx, chain.ID)
		return
	}
	if chain.Status == store.ChainStatusCleanupPending {
		if err := d.fsm.transitionFrom(ctx, chain, store.ChainStatusActive,
			"清理任务不再阻塞（已结束或暂不可投递）"); err != nil {
			return
		}
	}
	d.fsm.Evaluate(ctx, chain.ID)
}

// cleanupTaskBlocks 报告清理任务是否仍阻塞链状态：仅 pending/queued 且目标服务器
// 存在、在线、业务命令未被版本门控时阻塞（命令可实际下发）。离线/已删除目标与
// 版本门控由 reconcile 收敛队列，不阻塞链状态。
func (d *Dispatcher) cleanupTaskBlocks(ctx context.Context, task store.ChainRevisionTask) bool {
	switch task.Status {
	case store.RevisionTaskAcked, store.RevisionTaskFailed, store.RevisionTaskAbandoned:
		return false
	}
	srv, err := d.st.ServerByID(ctx, task.ServerID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("dispatch: cleanup task %d server %d: %v", task.ID, task.ServerID, err)
		}
		return false
	}
	if srv.IsExternal() {
		return false
	}
	if !d.req.IsOnline(task.ServerID) {
		return false
	}
	// 版本未同步期间命令永远投不出去（Flush 门控），不能作为「清理中」的阻塞依据。
	return !d.commandGateBlocked(ctx, task.ServerID)
}

// enqueueHop 跳进入 applying 并下发 apply_chain_hop（离线留 commands 队列补发，§2）。
func (d *Dispatcher) enqueueHop(ctx context.Context, chainID, revisionID int64, hop store.ChainHop, kind string, payload shared.ApplyChainHopPayload) {
	if err := d.st.SetChainHopStatus(ctx, hop.ID, store.HopStatusApplying, ""); err != nil {
		log.Printf("dispatch: chain %d hop %d applying: %v", chainID, hop.ID, err)
		return
	}
	var err error
	if revisionID != 0 {
		_, err = d.enqueueRevisionTask(ctx, hop.ServerID, shared.TypeApplyChainHop, payload,
			revisionID, revisionPieceKey(kind, hop.ID))
	} else {
		_, err = d.Enqueue(ctx, hop.ServerID, shared.TypeApplyChainHop, payload)
	}
	if err != nil {
		log.Printf("dispatch: chain %d hop %d enqueue %s: %v", chainID, hop.ID, kind, err)
	}
}

// handleChainHopResult 处理链跳配置件回执（§21.1，apply_result 带 hop_id 时由 handleApplyResult 路由至此）：
// portal/forward 回执的 realized port/public_key 写回 chain_hops 并推进编排；
// 失败定位到跳并置链 failed。remove_chain_hop 的回执到达时跳行已删（删链流程），仅记日志。
func (d *Dispatcher) handleChainHopResult(serverID int64, p shared.ApplyResultPayload, responseError string) {
	ctx := d.baseCtx()
	hop, err := d.st.ChainHopByID(ctx, p.HopID)
	if err != nil {
		log.Printf("dispatch: server %d: apply_result hop %d 不存在（可能为删链回执）: %v", serverID, p.HopID, err)
		return
	}
	if hop.ServerID != serverID {
		log.Printf("dispatch: server %d: apply_result hop %d 属于 server %d，忽略", serverID, p.HopID, hop.ServerID)
		return
	}
	if responseError != "" {
		d.failHop(ctx, hop, fmt.Sprintf("%s: %s", p.Kind, responseError))
		return
	}
	switch p.Kind {
	case shared.HopKindPortal:
		if p.RealizedConfig == nil || p.RealizedConfig.Port == 0 || p.RealizedConfig.PublicKey == "" {
			d.failHop(ctx, hop, "portal 回执缺少 realized port/public_key")
			return
		}
		if err := d.st.SetChainHopPortalRealized(ctx, hop.ID, p.RealizedConfig.Port, p.RealizedConfig.PublicKey, p.RealizedConfig.ServerName); err != nil {
			log.Printf("dispatch: hop %d portal realized: %v", hop.ID, err)
			return
		}
	case shared.HopKindForward:
		if p.RealizedConfig == nil || p.RealizedConfig.Port == 0 {
			d.failHop(ctx, hop, "forward 回执缺少 realized port")
			return
		}
		if err := d.st.SetChainHopForwardPort(ctx, hop.ID, p.RealizedConfig.Port); err != nil {
			log.Printf("dispatch: hop %d forward realized: %v", hop.ID, err)
			return
		}
	case shared.HopKindBridge:
		// 无回执字段：commands 表 acked 即完成记录。
	default:
		log.Printf("dispatch: server %d: apply_result hop %d 未知 kind %q，忽略", serverID, p.HopID, p.Kind)
		return
	}
	log.Printf("dispatch: server %d: chain %d hop %d %s acked", serverID, hop.ChainID, hop.ID, p.Kind)
	d.advanceChain(ctx, hop.ChainID)
}

// failHop 置跳 failed 并定位链 failed（回执失败与回执缺字段两条路径共用）。
func (d *Dispatcher) failHop(ctx context.Context, hop *store.ChainHop, errMsg string) {
	if err := d.st.SetChainHopStatus(ctx, hop.ID, store.HopStatusFailed, errMsg); err != nil {
		log.Printf("dispatch: hop %d failed: %v", hop.ID, err)
	}
	d.failChain(ctx, hop.ChainID, hop, errMsg)
}

// failChain 置链 failed 并把错误定位到跳（§21：跨机部分失败 → 链 failed 定位到跳）。
// 状态迁移与 LKG 回滚命令入队都在 rollbackMu 内完成（与 Retry/ForcePublish/新编辑
// 互斥），Flush/reconcile 等副作用释放锁后执行，杜绝持锁 Flush 触发 failChain 自死锁。
func (d *Dispatcher) failChain(ctx context.Context, chainID int64, hop *store.ChainHop, errMsg string) {
	locate := fmt.Sprintf("跳 %d（%s，server %d）: %s", hop.ID, hop.Role, hop.ServerID, errMsg)
	effects := newRollbackEffects()
	func() {
		d.rollbackMu.Lock()
		defer d.rollbackMu.Unlock()
		status := store.ChainStatusFailed
		hasPublished := false
		if chain, err := d.st.ChainByID(ctx, chainID); err == nil && chain.PublishedRevisionID != 0 {
			status = store.ChainStatusActiveFailed
			hasPublished = true
		}
		if revision, err := d.st.DesiredChainRevision(ctx, chainID); err == nil {
			revisionStatus := store.RevisionStatusFailed
			if revision.Forced {
				revisionStatus = store.RevisionStatusActiveFailed
			}
			if err := d.st.SetChainRevisionStatus(ctx, revision.ID, revisionStatus, locate); err != nil {
				log.Printf("dispatch: chain %d revision %d status %s: %v", chainID, revision.ID, revisionStatus, err)
			}
		}
		if err := d.fsm.Transition(ctx, chainID, status, locate); err != nil {
			log.Printf("dispatch: chain %d failed: %v", chainID, err)
		}
		// 已发布链的编辑/升级失败：自动回滚到健康的 Last-Known-Good revision，
		// 清理/恢复本次新 revision 已下发的 piece，消灭数据面混合态（锁内仅入队）。
		if hasPublished {
			if chain, err := d.st.ChainByID(ctx, chainID); err != nil {
				log.Printf("dispatch: chain %d LKG rollback load chain: %v", chainID, err)
			} else if rbErr := d.performLKGRegressionLocked(ctx, chain, locate, effects); rbErr != nil {
				log.Printf("dispatch: chain %d LKG rollback: %v", chainID, rbErr)
			}
		}
	}()
	log.Printf("dispatch: chain %d failed: %s", chainID, locate)
	d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityError, Category: logging.CategoryChain, Action: "chain.failed",
		ServerID: &hop.ServerID, Detail: map[string]any{"chain_id": chainID, "hop_id": hop.ID, "error": locate},
	})
	d.applyRollbackEffects(ctx, effects)
}

// advanceChainByNode 出口业务节点 apply 成功后推进所属链编排（阶段 2 起）；非链出口节点直接返回。
func (d *Dispatcher) advanceChainByNode(ctx context.Context, nodeID int64) {
	hop, err := d.st.ChainHopByNodeID(ctx, nodeID)
	if err != nil {
		return
	}
	d.advanceChain(ctx, hop.ChainID)
}

// failChainByNode 出口业务节点失败/死信时定位所属链 failed（仅编排中的链；
// 已 active 链的节点独立重试失败不翻转链状态）。
func (d *Dispatcher) failChainByNode(ctx context.Context, nodeID int64, reason string) {
	hop, err := d.st.ChainHopByNodeID(ctx, nodeID)
	if err != nil {
		return
	}
	chain, err := d.st.ChainByID(ctx, hop.ChainID)
	if err != nil || (chain.Status != store.ChainStatusApplying && chain.Status != store.ChainStatusPending &&
		chain.Status != store.ChainStatusActiveUnconfirmed) {
		return
	}
	if err := d.st.SetChainHopStatus(ctx, hop.ID, store.HopStatusFailed, reason); err != nil {
		log.Printf("dispatch: hop %d failed: %v", hop.ID, err)
	}
	d.failChain(ctx, hop.ChainID, hop, reason)
}

// RecomputeChainsByServer 重算受影响链的 degraded 状态（§21.1，hub 注册/注销连接时调用）：
// 链任一跳 server 离线 → degraded + chain_degraded 告警（§19 防抖沿用）；
// 全部跳 server 在线且跳均 active → 恢复 active。
func (d *Dispatcher) RecomputeChainsByServer(serverID int64) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logRecoveredPanic(fmt.Sprintf("RecomputeChainsByServer server=%d", serverID), recovered)
		}
	}()
	ctx := d.baseCtx()
	hops, err := d.st.ChainHopsByServerID(ctx, serverID)
	if err != nil {
		log.Printf("dispatch: recompute chains by server %d: %v", serverID, err)
		return
	}
	seen := map[int64]bool{}
	for _, h := range hops {
		if seen[h.ChainID] {
			continue
		}
		seen[h.ChainID] = true
		d.fsm.Evaluate(ctx, h.ChainID)
	}
}

// pieceKey 是 piece 进度表的键（"<hopID>|<kind>"）。
func pieceKey(hopID int64, kind string) string { return fmt.Sprintf("%d|%s", hopID, kind) }

// pieceInFlight 报告该 piece 是否有在途命令（queued/sent）。
func pieceInFlight(pieces map[string]string, hopID int64, kind string) bool {
	st := pieces[pieceKey(hopID, kind)]
	return st == store.CommandStatusQueued || st == store.CommandStatusSent
}

// chainPieces 从 commands 表推导该链各 piece 最新命令状态（按 id 升序后者覆盖前者）。
// LKG 回滚会把已下发 piece 的 apply 任务复位为 pending 且清空 command_id（旧命令仍
// 是 acked 历史记录）：此类被复位任务覆盖为未完成状态，确保 RetryChain 重新下发。
func (d *Dispatcher) chainPieces(ctx context.Context, chainID, revisionID int64) (map[string]string, error) {
	cmds, err := d.st.CommandsByType(ctx, shared.TypeApplyChainHop)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, c := range cmds {
		var p shared.ApplyChainHopPayload
		if err := json.Unmarshal(c.Data, &p); err != nil || p.ChainID != chainID || p.HopID == 0 || p.RevisionID != revisionID {
			continue
		}
		m[pieceKey(p.HopID, p.Kind)] = c.Status
	}
	if revisionID != 0 {
		if tasks, taskErr := d.st.RevisionTasks(ctx, revisionID); taskErr == nil {
			for _, task := range tasks {
				if task.Phase != "apply" || task.Status != store.RevisionTaskPending || task.CommandID != 0 ||
					task.Kind == store.RevisionPieceService || task.Kind == store.RevisionPieceEntry {
					continue
				}
				hopID := task.HopID
				if _, rawID, ok := strings.Cut(task.TaskKey, "/"); ok {
					if parsed, err := strconv.ParseInt(rawID, 10, 64); err == nil {
						hopID = parsed
					}
				}
				if hopID != 0 {
					m[pieceKey(hopID, task.Kind)] = "pending"
				}
			}
		}
	}
	return m, nil
}

// portalDest 返回 portal 的 Reality dest（白名单首位，隧道 inbound 复用 §6 同一白名单，§21 PoC）。
func (d *Dispatcher) portalDest() string {
	if len(d.opts.DestCandidates) > 0 {
		return d.opts.DestCandidates[0]
	}
	return "dl.google.com:443"
}

// tunnelShortID 由 tunnel_uuid 确定性派生 portal 的 short_id（bridge 侧需同一值，
// chain_hops 不另存列；取 sha256 前 8 字节 hex）。
func tunnelShortID(tunnelUUID string) string {
	sum := sha256.Sum256([]byte(tunnelUUID))
	return hex.EncodeToString(sum[:8])
}

// destHost 取 dest（host:port）的 host 部分（portal serverNames / bridge SNI）。
func destHost(dest string) string {
	if h, _, err := net.SplitHostPort(dest); err == nil {
		return h
	}
	return dest
}

// listenCandidatesOf 返回服务器 NAT 端口段的监听侧候选端口（无段/非 NAT 返回 nil）。
func listenCandidatesOf(srv *store.Server) []int {
	ranges, err := shared.ParsePortRanges(srv.AllowedPorts)
	if err != nil || len(ranges) == 0 {
		return nil
	}
	return shared.ListenCandidates(ranges)
}

// listenFamilyOf 按拨入本跳的公网地址派生监听族（§9）：IPv6 字面量 → "ipv6"
// （agent 监听 "::"，双栈同听）；IPv4/域名 → ""（默认 0.0.0.0，兼容旧 agent）。
func listenFamilyOf(addr string) string {
	if shared.AddressFamily(addr) == shared.AddressFamilyIPv6 {
		return shared.AddressFamilyIPv6
	}
	return ""
}

// publicPortOf 按服务器端口段把监听端口换算为公网端口（非 1:1 映射，§21）；
// 无段或不在段内时按 1:1 返回监听端口本身。
func publicPortOf(srv *store.Server, listen int) int {
	ranges, err := shared.ParsePortRanges(srv.AllowedPorts)
	if err != nil || len(ranges) == 0 {
		return listen
	}
	if pub, ok := shared.PublicPort(ranges, listen); ok {
		return pub
	}
	return listen
}

// EditChainTopology 编辑链路入口：先经链状态机校验（当前状态 → applying），
// 再以 CAS 事务替换工作拓扑（store.ReplaceWorkingChainTopology 带 fromStatus 守卫）。
// 合法编辑前置状态：active/degraded/cleanup_pending（已上线链）、failed/active_failed
// （失败链以失败 revision 为基线）、invalid（替换缺失 hop 重新发布）、pending/applying。
func (d *Dispatcher) EditChainTopology(ctx context.Context, revision *store.ChainRevision, protocol string, port *int, serviceChanged bool) error {
	// 新编辑放弃路径与回滚互斥：等当前回滚补偿命令入队完成后再替换工作拓扑，随后
	// panel 的 AbandonChainRevision 会在事务内废弃旧 revision 的 rollback 任务/命令。
	d.rollbackMu.Lock()
	defer d.rollbackMu.Unlock()
	chain, err := d.st.ChainByID(ctx, revision.ChainID)
	if err != nil {
		return fmt.Errorf("chain_fsm: chain %d: %w", revision.ChainID, err)
	}
	if !validChainTransition(chain.Status, store.ChainStatusApplying) {
		log.Printf("chain_fsm: chain %d: illegal transition %s → applying (edit topology)", revision.ChainID, chain.Status)
		return fmt.Errorf("chain_fsm: illegal transition %s → applying", chain.Status)
	}
	if err := d.st.ReplaceWorkingChainTopology(ctx, revision, protocol, port, serviceChanged, chain.Status); err != nil {
		if errors.Is(err, store.ErrChainStatusChanged) {
			return fmt.Errorf("chain_fsm: chain %d: %w (expected %s)", revision.ChainID, err, chain.Status)
		}
		return err
	}
	log.Printf("chain_fsm: chain %d: %s → applying (edit topology)", revision.ChainID, chain.Status)
	return nil
}

// StartChainOrWait 启动编辑编排：所需 Agent 全部在线时推进编排（StartChain）；
// 存在离线的必需服务器时进入 waiting_for_agent（§21.1 离线语义），编排暂停，
// 待 Agent 上线后由 ResumeChainsByServer 恢复。detail 记录等待原因。
func (d *Dispatcher) StartChainOrWait(ctx context.Context, chainID int64, waitForAgent bool, detail string) error {
	if waitForAgent {
		return d.fsm.Transition(ctx, chainID, store.ChainStatusWaitingForAgent, detail)
	}
	return d.StartChain(ctx, chainID)
}

// DeleteChain 删除链路入口：经链状态机校验（任意非终态 → deleted）后以 CAS 事务
// 软删除（store.DeleteChain 带 fromStatus 守卫），并记录操作日志。
// 已删除的链幂等返回 nil。
func (d *Dispatcher) DeleteChain(ctx context.Context, chainID int64) error {
	d.rollbackMu.Lock()
	defer d.rollbackMu.Unlock()
	chain, err := d.st.ChainByID(ctx, chainID)
	if err != nil {
		return err
	}
	if chain.Status == store.ChainStatusDeleted {
		return nil // 幂等：重复删除不触发副作用
	}
	if !validChainTransition(chain.Status, store.ChainStatusDeleted) {
		log.Printf("chain_fsm: chain %d: illegal transition %s → deleted", chainID, chain.Status)
		return fmt.Errorf("chain_fsm: illegal transition %s → deleted", chain.Status)
	}
	if err := d.st.DeleteChain(ctx, chainID, chain.Status); err != nil {
		if errors.Is(err, store.ErrChainStatusChanged) {
			return fmt.Errorf("chain_fsm: chain %d: %w (expected %s)", chainID, err, chain.Status)
		}
		return fmt.Errorf("chain_fsm: chain %d delete: %w", chainID, err)
	}
	log.Printf("chain_fsm: chain %d: %s → deleted", chainID, chain.Status)
	d.recordOperation(logging.OperationEvent{
		Severity: logging.SeverityInfo, Category: logging.CategoryChain, Action: "chain.deleted",
		Detail: map[string]any{"chain_id": chainID},
	})
	return nil
}
