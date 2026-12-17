package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// migrateLegacyOrchestrationTriggers 是 v42 的一次性历史数据迁移：
//   - 清理 chain_hop_graph_nodes 中上一跳/下一跳超时（prev|next + segment_timeout）触发器
//     及其关联边，级联清理失去所有入边的非 root 服务器/触发器孤儿节点；
//   - 若某跳图被删到缺少当前运行服务器、结构不再合法、仅剩根且无触发器，或整图为空，
//     则删除该跳编排并在 chain_orchestration_states 记录清晰提示；
//   - 同步清理 orchestration_templates.graph_json 中的遗留节点、关联边与级联孤儿节点。
func migrateLegacyOrchestrationTriggers(tx sqlTx) error {
	type graphKey struct {
		chainID int64
		seq     int
	}
	rows, err := tx.Query(`SELECT DISTINCT chain_id, seq FROM chain_hop_graph_nodes
		WHERE kind='trigger' AND (trigger_action='segment_timeout' OR trigger_subject IN ('prev','next'))
		ORDER BY chain_id, seq`)
	if err != nil {
		return fmt.Errorf("find legacy orchestration graphs: %w", err)
	}
	var keys []graphKey
	for rows.Next() {
		var key graphKey
		if err := rows.Scan(&key.chainID, &key.seq); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy orchestration graph: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	notes := make(map[int64][]string)
	for _, key := range keys {
		note, err := migrateLegacyHopGraph(tx, key.chainID, key.seq)
		if err != nil {
			return err
		}
		if note != "" {
			notes[key.chainID] = append(notes[key.chainID], note)
		}
	}
	for chainID, messages := range notes {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM chains WHERE id=?)`, chainID).Scan(&exists); err != nil {
			return fmt.Errorf("check chain %d for legacy orchestration note: %w", chainID, err)
		}
		if !exists {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO chain_orchestration_states (chain_id, error, updated_at)
			VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(chain_id) DO UPDATE SET error=excluded.error, updated_at=CURRENT_TIMESTAMP`,
			chainID, strings.Join(messages, "；")); err != nil {
			return fmt.Errorf("record legacy orchestration migration note: %w", err)
		}
	}
	return migrateLegacyOrchestrationTemplates(tx)
}

type legacyGraphNode struct {
	id         int64
	kind       string
	serverID   int64
	address    string
	listenPort int
	subject    string
	action     string
	priority   int
	isRoot     bool
	ordinal    int
	config     TriggerConfig
}

type legacyGraphEdge struct {
	from int64
	to   int64
}

func isLegacyTimeoutTrigger(subject, action string) bool {
	return action == "segment_timeout" || subject == "prev" || subject == "next"
}

func migrateLegacyHopGraph(tx sqlTx, chainID int64, seq int) (string, error) {
	nodeRows, err := tx.Query(`SELECT id, kind, server_id, address, listen_port,
		trigger_subject, trigger_action, priority, is_root, ordinal, trigger_config
		FROM chain_hop_graph_nodes WHERE chain_id=? AND seq=? ORDER BY ordinal, id`, chainID, seq)
	if err != nil {
		return "", fmt.Errorf("load legacy hop graph nodes: %w", err)
	}
	var nodes []legacyGraphNode
	for nodeRows.Next() {
		var n legacyGraphNode
		var serverID sql.NullInt64
		var subject, action sql.NullString
		var isRoot int
		var configJSON string
		if err := nodeRows.Scan(&n.id, &n.kind, &serverID, &n.address, &n.listenPort,
			&subject, &action, &n.priority, &isRoot, &n.ordinal, &configJSON); err != nil {
			nodeRows.Close()
			return "", fmt.Errorf("scan legacy hop graph node: %w", err)
		}
		n.serverID = serverID.Int64
		n.subject = subject.String
		n.action = action.String
		n.isRoot = isRoot == 1
		if err := decodeTriggerConfig(configJSON, &n.config); err != nil {
			nodeRows.Close()
			return "", err
		}
		nodes = append(nodes, n)
	}
	if err := nodeRows.Err(); err != nil {
		nodeRows.Close()
		return "", err
	}
	nodeRows.Close()

	edgeRows, err := tx.Query(`SELECT from_node, to_node FROM chain_hop_graph_edges
		WHERE chain_id=? AND seq=? ORDER BY id`, chainID, seq)
	if err != nil {
		return "", fmt.Errorf("load legacy hop graph edges: %w", err)
	}
	var edges []legacyGraphEdge
	for edgeRows.Next() {
		var e legacyGraphEdge
		if err := edgeRows.Scan(&e.from, &e.to); err != nil {
			edgeRows.Close()
			return "", fmt.Errorf("scan legacy hop graph edge: %w", err)
		}
		edges = append(edges, e)
	}
	if err := edgeRows.Err(); err != nil {
		edgeRows.Close()
		return "", err
	}
	edgeRows.Close()

	kept := make(map[int64]bool, len(nodes))
	for _, n := range nodes {
		kept[n.id] = n.kind != HopGraphKindTrigger || !isLegacyTimeoutTrigger(n.subject, n.action)
	}
	filterEdges := func() []legacyGraphEdge {
		keptEdges := make([]legacyGraphEdge, 0, len(edges))
		for _, e := range edges {
			if kept[e.from] && kept[e.to] {
				keptEdges = append(keptEdges, e)
			}
		}
		return keptEdges
	}
	edges = filterEdges()
	for {
		changed := false
		inDegree := make(map[int64]int, len(nodes))
		outDegree := make(map[int64]int, len(nodes))
		for _, e := range edges {
			inDegree[e.to]++
			outDegree[e.from]++
		}
		for _, n := range nodes {
			if !kept[n.id] {
				continue
			}
			switch n.kind {
			case HopGraphKindServer:
				if !n.isRoot && inDegree[n.id] == 0 {
					kept[n.id] = false
					changed = true
				}
			case HopGraphKindTrigger:
				if n.subject == TriggerSubjectRoot {
					if outDegree[n.id] == 0 {
						kept[n.id] = false
						changed = true
					}
				} else if inDegree[n.id] == 0 || outDegree[n.id] == 0 {
					kept[n.id] = false
					changed = true
				}
			}
		}
		if !changed {
			break
		}
		edges = filterEdges()
	}

	keptNodes := make([]legacyGraphNode, 0, len(nodes))
	for _, n := range nodes {
		if kept[n.id] {
			keptNodes = append(keptNodes, n)
		}
	}

	currentServerID, err := hopCurrentServerID(tx, chainID, seq)
	if err != nil {
		return "", err
	}

	clearGraph := func(reason string) (string, error) {
		if err := deleteChainHopGraphTx(tx, chainID, seq); err != nil {
			return "", err
		}
		if reason == "" || currentServerID == 0 {
			return "", nil
		}
		return fmt.Sprintf("第 %d 跳：%s", seq+1, reason), nil
	}

	if len(keptNodes) == 0 {
		return clearGraph("历史迁移已移除上一跳/下一跳超时触发器，该跳无剩余编排配置并已清空，请重新配置自动编排")
	}
	if reason := validateLegacyHopGraphRemainder(keptNodes, edges, currentServerID); reason != "" {
		return clearGraph(reason)
	}

	indexByID := make(map[int64]int, len(keptNodes))
	outNodes := make([]ChainHopGraphNode, 0, len(keptNodes))
	for i, n := range keptNodes {
		indexByID[n.id] = i
		outNodes = append(outNodes, ChainHopGraphNode{
			ID:         n.id,
			Kind:       n.kind,
			ServerID:   n.serverID,
			Address:    n.address,
			ListenPort: n.listenPort,
			Subject:    n.subject,
			Action:     n.action,
			Priority:   n.priority,
			IsRoot:     n.isRoot,
			Ordinal:    n.ordinal,
			Config:     n.config,
		})
	}
	outEdges := make([]ChainHopGraphEdge, 0, len(edges))
	for _, e := range edges {
		from, okFrom := indexByID[e.from]
		to, okTo := indexByID[e.to]
		if !okFrom || !okTo {
			continue
		}
		outEdges = append(outEdges, ChainHopGraphEdge{FromNode: int64(from), ToNode: int64(to)})
	}
	if err := replaceChainHopGraphTx(context.Background(), tx, chainID, seq, outNodes, outEdges); err != nil {
		return "", err
	}
	return "", nil
}

func hopCurrentServerID(tx sqlTx, chainID int64, seq int) (int64, error) {
	var serverID int64
	err := tx.QueryRow(`SELECT server_id FROM chain_hops WHERE chain_id=? AND seq=?`, chainID, seq).Scan(&serverID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query current hop server: %w", err)
	}
	return serverID, nil
}

// validateLegacyHopGraphRemainder 检查清理后的图是否仍符合新版本编排图约束；
// 返回空串表示合法，否则返回用于 `chain_orchestration_states` 的中文提示。
func validateLegacyHopGraphRemainder(nodes []legacyGraphNode, edges []legacyGraphEdge, currentServerID int64) string {
	const prefix = "历史迁移已移除上一跳/下一跳超时触发器，但剩余编排图不再有效并已清空，请重新配置自动编排"
	if currentServerID == 0 {
		return prefix + "（当前跳位不存在）"
	}
	byID := make(map[int64]legacyGraphNode, len(nodes))
	serverIDs := make(map[int64]bool)
	rootID := int64(0)
	rootCount := 0
	currentPresent := false
	for _, n := range nodes {
		byID[n.id] = n
		if n.kind == HopGraphKindServer {
			if n.serverID <= 0 || serverIDs[n.serverID] {
				return prefix + "（服务器节点无效或重复）"
			}
			serverIDs[n.serverID] = true
			if n.serverID == currentServerID {
				currentPresent = true
			}
			if n.isRoot {
				rootID = n.id
				rootCount++
			}
		}
	}
	if rootCount != 1 {
		return prefix + "（根服务器缺失或重复）"
	}
	if !currentPresent {
		return "历史迁移已移除上一跳/下一跳超时触发器，但当前运行服务器不在剩余编排图中，该跳编排已清空，请重新配置自动编排"
	}
	if len(nodes) == 1 && nodes[0].id == rootID {
		return "历史迁移已移除上一跳/下一跳超时触发器，该跳仅剩根服务器并已清空编排，请重新配置自动编排"
	}
	in := make(map[int64][]int64, len(nodes))
	out := make(map[int64][]int64, len(nodes))
	seenEdges := make(map[[2]int64]bool, len(edges))
	for _, e := range edges {
		if e.from == e.to {
			return prefix + "（存在自环）"
		}
		if _, okFrom := byID[e.from]; !okFrom {
			return prefix + "（边端点不存在）"
		}
		if _, okTo := byID[e.to]; !okTo {
			return prefix + "（边端点不存在）"
		}
		key := [2]int64{e.from, e.to}
		if seenEdges[key] {
			return prefix + "（存在重复连线）"
		}
		seenEdges[key] = true
		fromNode, toNode := byID[e.from], byID[e.to]
		if !((fromNode.kind == HopGraphKindServer && toNode.kind == HopGraphKindTrigger) ||
			(fromNode.kind == HopGraphKindTrigger && toNode.kind == HopGraphKindServer)) {
			return prefix + "（连线未按服务器/触发器交替）"
		}
		out[e.from] = append(out[e.from], e.to)
		in[e.to] = append(in[e.to], e.from)
	}
	for _, n := range nodes {
		switch n.kind {
		case HopGraphKindServer:
			if !n.isRoot && len(in[n.id]) == 0 {
				return prefix + "（存在没有来源触发器的备选服务器）"
			}
			if n.isRoot && len(in[n.id]) > 0 {
				for _, fromID := range in[n.id] {
					if byID[fromID].kind != HopGraphKindTrigger {
						return prefix + "（根服务器入边非法）"
					}
				}
			}
		case HopGraphKindTrigger:
			switch {
			case n.subject == TriggerSubjectRoot && n.action == TriggerActionRecovered:
				if len(in[n.id]) != 0 || len(out[n.id]) != 1 || out[n.id][0] != rootID {
					return prefix + "（原节点恢复触发器连接非法）"
				}
			case n.subject == TriggerSubjectSelf && (n.action == TriggerActionBanSuspected ||
				n.action == TriggerActionBanBanned || n.action == TriggerActionAgentOffline ||
				n.action == TriggerActionTrafficLoad):
				if len(in[n.id]) != 1 || len(out[n.id]) != 1 {
					return prefix + "（触发器必须且只能连接一个所属服务器与一个目标服务器）"
				}
				owner, target := byID[in[n.id][0]], byID[out[n.id][0]]
				if owner.kind != HopGraphKindServer || target.kind != HopGraphKindServer || owner.id == target.id {
					return prefix + "（触发器连接非法）"
				}
			default:
				return prefix + "（存在未知触发器类型）"
			}
		default:
			return prefix + "（存在未知节点类型）"
		}
	}
	// 从根与原节点恢复触发器出发必须可达全部节点。
	visited := make(map[int64]bool, len(nodes))
	queue := []int64{rootID}
	visited[rootID] = true
	for _, n := range nodes {
		if n.kind == HopGraphKindTrigger && n.subject == TriggerSubjectRoot {
			visited[n.id] = true
			queue = append(queue, n.id)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, to := range out[id] {
			if !visited[to] {
				visited[to] = true
				queue = append(queue, to)
			}
		}
	}
	for _, n := range nodes {
		if !visited[n.id] {
			return prefix + "（存在从根不可达的节点）"
		}
	}
	return ""
}

func migrateLegacyOrchestrationTemplates(tx sqlTx) error {
	rows, err := tx.Query(`SELECT id, graph_json FROM orchestration_templates ORDER BY id`)
	if err != nil {
		return fmt.Errorf("load orchestration templates for migration: %w", err)
	}
	type templateRow struct {
		id  int64
		raw string
	}
	var templates []templateRow
	for rows.Next() {
		var row templateRow
		if err := rows.Scan(&row.id, &row.raw); err != nil {
			rows.Close()
			return fmt.Errorf("scan orchestration template: %w", err)
		}
		templates = append(templates, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, row := range templates {
		var graph OrchestrationGraph
		if err := json.Unmarshal([]byte(row.raw), &graph); err != nil {
			return fmt.Errorf("decode orchestration template %d: %w", row.id, err)
		}
		cleaned, changed, ok := cleanLegacyTemplateGraph(graph)
		if !changed || !ok {
			continue
		}
		raw, err := json.Marshal(cleaned)
		if err != nil {
			return fmt.Errorf("encode orchestration template %d: %w", row.id, err)
		}
		if _, err := tx.Exec(`UPDATE orchestration_templates SET graph_json=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
			string(raw), row.id); err != nil {
			return fmt.Errorf("update orchestration template %d: %w", row.id, err)
		}
	}
	return nil
}

func cleanLegacyTemplateGraph(graph OrchestrationGraph) (OrchestrationGraph, bool, bool) {
	changed := false
	kept := make([]bool, len(graph.Nodes))
	for i, n := range graph.Nodes {
		kept[i] = !(n.Kind == HopGraphKindTrigger && isLegacyTimeoutTrigger(n.Subject, n.Action))
		if !kept[i] {
			changed = true
		}
	}
	if !changed {
		return graph, false, true
	}
	edges := make([]OrchestrationEdgeInput, 0, len(graph.Edges))
	for _, e := range graph.Edges {
		if e.From >= 0 && e.From < len(kept) && e.To >= 0 && e.To < len(kept) && kept[e.From] && kept[e.To] {
			edges = append(edges, e)
		}
	}
	filterIdx := func() []OrchestrationEdgeInput {
		out := make([]OrchestrationEdgeInput, 0, len(edges))
		for _, e := range edges {
			if kept[e.From] && kept[e.To] {
				out = append(out, e)
			}
		}
		return out
	}
	edges = filterIdx()
	for {
		removed := false
		inDegree := make([]int, len(graph.Nodes))
		outDegree := make([]int, len(graph.Nodes))
		for _, e := range edges {
			outDegree[e.From]++
			inDegree[e.To]++
		}
		for i, n := range graph.Nodes {
			if !kept[i] {
				continue
			}
			switch n.Kind {
			case HopGraphKindServer:
				if !n.IsRoot && inDegree[i] == 0 {
					kept[i] = false
					removed = true
				}
			case HopGraphKindTrigger:
				if n.Subject == TriggerSubjectRoot {
					if outDegree[i] == 0 {
						kept[i] = false
						removed = true
					}
				} else if inDegree[i] == 0 || outDegree[i] == 0 {
					kept[i] = false
					removed = true
				}
			}
		}
		if !removed {
			break
		}
		edges = filterIdx()
	}
	newIndex := make(map[int]int, len(graph.Nodes))
	nodes := make([]OrchestrationNodeInput, 0, len(graph.Nodes))
	rootCount := 0
	for i, n := range graph.Nodes {
		if !kept[i] {
			continue
		}
		newIndex[i] = len(nodes)
		nodes = append(nodes, n)
		if n.Kind == HopGraphKindServer && n.IsRoot {
			rootCount++
		}
	}
	if rootCount != 1 {
		// 损坏到没有唯一根节点的模板不自动改写，避免把不可用数据改成另一份不可用数据。
		return graph, false, false
	}
	newEdges := make([]OrchestrationEdgeInput, 0, len(edges))
	for _, e := range edges {
		from, okFrom := newIndex[e.From]
		to, okTo := newIndex[e.To]
		if !okFrom || !okTo {
			continue
		}
		newEdges = append(newEdges, OrchestrationEdgeInput{From: from, To: to})
	}
	return OrchestrationGraph{Nodes: nodes, Edges: newEdges}, true, true
}
