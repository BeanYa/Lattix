package store

import (
	"context"
	"fmt"

	"lattix/shared"
)

// PortOccupant 是一台服务器上一个已被占用端口的画像（端口冲突前置治理的数据源）。
// PortEnd=0 表示单端口；PortEnd>0 表示连续保留段 [Port,PortEnd]（hy2 端口跳跃段，§3.2）。
type PortOccupant struct {
	Port     int
	PortEnd  int
	Layers   string // "tcp" / "udp" / "tcp,udp"
	Source   string // "node" | "endpoint" | "chain_forward" | "chain_portal"
	Protocol string
	ChainID  int64 // 0 = 无链归属（独立节点）
	RefName  string
}

// PortOccupants 汇总服务器上全部受管端口占用：业务节点、共享端点、链路逐跳
// forward/portal 监听。仅返回 port>0 的确定占用（port=0 待 agent 分配的不构成冲突）。
func (s *Store) PortOccupants(ctx context.Context, serverID int64) ([]PortOccupant, error) {
	var out []PortOccupant

	appendRows := func(query, source string, fixedLayers string, args ...any) error {
		rows, err := s.conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o PortOccupant
			o.Source = source
			if err := rows.Scan(&o.Port, &o.Protocol, &o.ChainID, &o.RefName); err != nil {
				return err
			}
			if fixedLayers != "" {
				o.Layers = fixedLayers
			} else {
				o.Layers = shared.PortLayers(o.Protocol)
			}
			out = append(out, o)
		}
		return rows.Err()
	}

	// 业务节点（协议决定层）；归属链 = 以该节点为出口业务节点的未删链。
	if err := appendRows(`SELECT n.port, n.protocol, COALESCE(c.id,0), n.name
		FROM nodes n LEFT JOIN chains c ON c.service_node_id=n.id AND c.deleted_at IS NULL
		WHERE n.server_id=? AND n.port IS NOT NULL AND n.port>0`, "node", "", serverID); err != nil {
		return nil, fmt.Errorf("query node occupants: %w", err)
	}
	// 共享端点（pending/applying/active 均视为将占用；port=0 未分配的不算）。
	if err := appendRows(`SELECT e.port, e.protocol,
		COALESCE((SELECT c2.id FROM chains c2 WHERE c2.endpoint_id=e.id AND c2.deleted_at IS NULL
			ORDER BY c2.id LIMIT 1),0), 'shared-endpoint #' || e.id
		FROM shared_endpoints e
		WHERE e.server_id=? AND e.port>0 AND e.status IN ('pending','applying','active')`,
		"endpoint", "", serverID); err != nil {
		return nil, fmt.Errorf("query endpoint occupants: %w", err)
	}
	// 链路逐跳 forward：dokodemo 管道按出口业务协议分层（ss 出口 tcp,udp，其余 tcp，§3.2）；
	// 服务节点缺失（异常数据）回退 vless=tcp 保持保守。portal 为 vless+reality，恒 tcp。
	if err := appendRows(`SELECT h.forward_port, COALESCE(n.protocol, 'vless'), c.id, c.name
		FROM chain_hops h JOIN chains c ON c.id=h.chain_id AND c.deleted_at IS NULL
		LEFT JOIN nodes n ON n.id=c.service_node_id
		WHERE h.server_id=? AND h.forward_port>0`, "chain_forward", "", serverID); err != nil {
		return nil, fmt.Errorf("query forward occupants: %w", err)
	}
	if err := appendRows(`SELECT h.portal_port, 'vless', c.id, c.name
		FROM chain_hops h JOIN chains c ON c.id=h.chain_id AND c.deleted_at IS NULL
		WHERE h.server_id=? AND h.portal_port>0`, "chain_portal", "tcp", serverID); err != nil {
		return nil, fmt.Errorf("query portal occupants: %w", err)
	}

	// hy2 跳跃段保留（§3.2 端口段治理）：hy2 节点/共享端点 config_template 含非空
	// port_hop（"a-b"）时，该段在 udp 层整体保留（段行 Port=a, PortEnd=b）。
	// 段行不走 appendRows（列序不同），既有四条查询的 PortEnd 由 Go 零值兜底为 0。
	hopExpr := func(col string) string { return fmt.Sprintf(`json_extract(%s, '$.port_hop')`, col) }
	hopStart := func(col string) string {
		e := hopExpr(col)
		return fmt.Sprintf(`CAST(substr(%s, 1, instr(%s, '-') - 1) AS INTEGER)`, e, e)
	}
	hopEnd := func(col string) string {
		e := hopExpr(col)
		return fmt.Sprintf(`CAST(substr(%s, instr(%s, '-') + 1) AS INTEGER)`, e, e)
	}
	appendDetailedRows := func(query string, args ...any) error {
		rows, err := s.conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o PortOccupant
			var forwardPortHop string
			if err := rows.Scan(&o.Port, &o.PortEnd, &o.ChainID, &o.RefName, &o.Source, &o.Protocol, &forwardPortHop); err != nil {
				return err
			}
			if forwardPortHop != "" {
				o.PortEnd = shared.ForwardPortHopEnd(o.Port, forwardPortHop)
			}
			o.Layers = shared.PortLayers(o.Protocol)
			out = append(out, o)
		}
		return rows.Err()
	}
	if err := appendDetailedRows(fmt.Sprintf(`SELECT %s, %s,
		COALESCE((SELECT c.id FROM chains c WHERE c.service_node_id=n.id AND c.deleted_at IS NULL),0),
		n.name, 'node', n.protocol, '' FROM nodes n
		WHERE n.server_id=? AND n.protocol='hysteria' AND %s <> ''`,
		hopStart("n.config_template"), hopEnd("n.config_template"), hopExpr("n.config_template")), serverID); err != nil {
		return nil, fmt.Errorf("query hy2 node hop spans: %w", err)
	}
	if err := appendDetailedRows(fmt.Sprintf(`SELECT %s, %s,
		COALESCE((SELECT c.id FROM chains c WHERE c.service_endpoint_id=e.id AND c.deleted_at IS NULL
			ORDER BY c.id LIMIT 1),0),
		'shared-endpoint #' || e.id, 'endpoint', e.protocol, ''
		FROM shared_endpoints e WHERE e.server_id=? AND e.protocol='hysteria'
		AND e.status IN ('pending','applying','active') AND %s <> ''`,
		hopStart("e.config_template"), hopEnd("e.config_template"), hopExpr("e.config_template")), serverID); err != nil {
		return nil, fmt.Errorf("query hy2 endpoint hop spans: %w", err)
	}
	// hy2 链逐跳转发保留段（端到端跳跃）：段 = [forward_port, forward_port + 段长 - 1]，
	// 段长从出口节点 config_template 的 port_hop 解析；port_hop 空 = 单端口现状（不产段行）。
	if err := appendDetailedRows(fmt.Sprintf(`SELECT h.forward_port,
		h.forward_port + %s - %s, c.id, c.name, 'chain_forward', n.protocol, ''
		FROM chain_hops h JOIN chains c ON c.id=h.chain_id AND c.deleted_at IS NULL
		JOIN nodes n ON n.id=c.service_node_id
		WHERE h.server_id=? AND h.forward_port>0 AND n.protocol='hysteria' AND %s <> ''`,
		hopEnd("n.config_template"), hopStart("n.config_template"), hopExpr("n.config_template")), serverID); err != nil {
		return nil, fmt.Errorf("query hy2 chain hop spans: %w", err)
	}

	// A saved template can claim its next listener before the worker is able
	// to create the deployment. Count the durable target during that window.
	if err := appendDetailedRows(`WITH pending AS (
		SELECT g.listen_port, c.id, c.name, c.endpoint_id,
			CASE WHEN (h.seq=0 AND c.endpoint_id<>0) OR (h.role='exit' AND c.service_endpoint_id<>0)
				THEN 'endpoint' ELSE 'chain_forward' END AS source,
			CASE WHEN h.seq=0 AND c.endpoint_id<>0 THEN 'vless' ELSE COALESCE(n.protocol,'vless') END AS protocol,
			CASE WHEN h.role<>'exit' AND NOT (h.seq=0 AND c.endpoint_id<>0)
				AND COALESCE(json_extract(r.snapshot,'$.hops[' || p.seq || '].transport'),'')<>'hy2'
				THEN COALESCE(json_extract(r.snapshot,'$.service_config.port_hop'),'') ELSE '' END AS port_hop
		FROM orchestration_sync p
		JOIN chains c ON c.id=p.chain_id AND c.deleted_at IS NULL
		JOIN chain_hops h ON h.chain_id=p.chain_id AND h.seq=p.seq
		JOIN chain_hop_graph_nodes g ON g.chain_id=p.chain_id AND g.seq=p.seq AND g.server_id=h.server_id AND g.kind='server'
		LEFT JOIN chain_revisions r ON r.id=COALESCE(NULLIF(p.deployment_id,0),c.published_revision_id)
		LEFT JOIN nodes n ON n.id=c.service_node_id
		WHERE h.server_id=? AND g.listen_port<>p.base_port
	)
	SELECT CASE WHEN listen_port=0 THEN CAST(substr(port_hop, 1, instr(port_hop, '-') - 1) AS INTEGER) ELSE listen_port END,
		0, id, name, source, protocol, port_hop
	FROM pending WHERE listen_port>0 OR (endpoint_id=0 AND port_hop<>'')`, serverID); err != nil {
		return nil, fmt.Errorf("query pending orchestration ports: %w", err)
	}
	return out, nil
}
