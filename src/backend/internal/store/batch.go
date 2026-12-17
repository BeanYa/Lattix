package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// NetworkUsageTotals 是单台服务器某日/某周期的网卡累计增量。
type NetworkUsageTotals struct {
	TX int64
	RX int64
}

// PublishedSubscriptionMeta 是当前已发布订阅快照的轻量元数据（不含 BLOB）。
type PublishedSubscriptionMeta struct {
	SourceSHA256 string
	Revision     int64
	SourceLabel  string
	GeneratedAt  *time.Time
}

// UserUUIDsByAssignmentIDs 批量把共享端点分配 ID 映射为用户 UUID（在线用户快照解析用）。
func (s *Store) UserUUIDsByAssignmentIDs(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	for start := 0; start < len(ids); start += 500 {
		end := start + 500
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.conn.QueryContext(ctx, `SELECT a.id, u.uuid FROM user_chain_assignments a
			JOIN users u ON u.id=a.user_id WHERE a.id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var uuid string
			if err := rows.Scan(&id, &uuid); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = uuid
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// UserNodeIDsMap 一次性读取全部用户-节点分配（按 user_id、node_id 排序）。
func (s *Store) UserNodeIDsMap(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT user_id, node_id FROM user_nodes ORDER BY user_id, node_id`)
	if err != nil {
		return nil, fmt.Errorf("list user nodes: %w", err)
	}
	defer rows.Close()
	out := make(map[int64][]int64)
	for rows.Next() {
		var userID, nodeID int64
		if err := rows.Scan(&userID, &nodeID); err != nil {
			return nil, fmt.Errorf("scan user node: %w", err)
		}
		out[userID] = append(out[userID], nodeID)
	}
	return out, rows.Err()
}

// UserChainAssignmentsAll 一次性读取全部用户直接链路分配。
func (s *Store) UserChainAssignmentsAll(ctx context.Context) (map[int64][]UserChainAssignment, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT a.id, a.user_id, a.chain_id, c.endpoint_id,
		a.access_uuid, a.created_at FROM user_chain_assignments a
		JOIN chains c ON c.id=a.chain_id WHERE c.deleted_at IS NULL ORDER BY a.user_id, a.chain_id, a.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]UserChainAssignment)
	for rows.Next() {
		var item UserChainAssignment
		if err := rows.Scan(&item.ID, &item.UserID, &item.ChainID, &item.EndpointID,
			&item.AccessUUID, &item.CreatedAt); err != nil {
			return nil, err
		}
		out[item.UserID] = append(out[item.UserID], item)
	}
	return out, rows.Err()
}

// CatalogUserChainAssignmentsAll 一次性读取全部用户在当前目录内的生效链路分配
// （分组派生 ID=0 的身份同样按 GroupAccessUUID 生成）。
func (s *Store) CatalogUserChainAssignmentsAll(ctx context.Context) (map[int64][]UserChainAssignment, error) {
	rows, err := s.conn.QueryContext(ctx, catalogChainAssignments+` ORDER BY c.id, u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]UserChainAssignment)
	for rows.Next() {
		var a UserChainAssignment
		if err := rows.Scan(&a.UserID, &a.UserUUID, &a.ChainID, &a.EndpointID, &a.ID, &a.AccessUUID); err != nil {
			return nil, err
		}
		if a.ID == 0 {
			a.AccessUUID = GroupAccessUUID(a.UserUUID, a.ChainID)
		}
		out[a.UserID] = append(out[a.UserID], a)
	}
	return out, rows.Err()
}

// UserHiddenSubscriptionItemsAll 一次性读取全部用户已发布的隐藏订阅项。
func (s *Store) UserHiddenSubscriptionItemsAll(ctx context.Context) (map[int64]map[string]bool, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT user_id, hidden_ids FROM user_subscription_visibility`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]map[string]bool)
	for rows.Next() {
		var userID int64
		var raw string
		if err := rows.Scan(&userID, &raw); err != nil {
			return nil, err
		}
		ids := []string{}
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return nil, err
		}
		out[userID] = subscriptionVisibilitySet(ids)
	}
	return out, rows.Err()
}

// UserSubscriptionProfilesByUserIDs 批量读取用户订阅配置（缺行回退内置默认）。
func (s *Store) UserSubscriptionProfilesByUserIDs(ctx context.Context, userIDs []int64) (map[int64]SubscriptionProfile, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT user_id, mode, preset, categories, portable_template_id,
		mihomo_template_id, singbox_template_id, quanx_template_id,
		assigned_portable_template_id, assigned_mihomo_template_id, assigned_singbox_template_id, assigned_quanx_template_id,
		assigned_suggested_categories, disable_region_groups, user_configured,
		assign_forced_portable, assign_forced_mihomo, assign_forced_singbox, assign_forced_quanx,
		generation_status, generation_error, updated_at FROM user_subscription_profiles`)
	if err != nil {
		return nil, fmt.Errorf("query user subscription profiles: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]SubscriptionProfile, len(userIDs))
	for rows.Next() {
		var profile SubscriptionProfile
		var forcedPortable, forcedMihomo, forcedSingbox, forcedQuanx, userConfigured int
		if err := rows.Scan(&profile.UserID, &profile.Mode, &profile.Preset, &profile.CategoriesJSON,
			&profile.PortableTemplateID, &profile.MihomoTemplateID, &profile.SingboxTemplateID,
			&profile.QuanXTemplateID, &profile.AssignedPortableTemplateID, &profile.AssignedMihomoTemplateID,
			&profile.AssignedSingboxTemplateID, &profile.AssignedQuanXTemplateID,
			&profile.AssignedSuggestedCategories, &profile.DisableRegionGroups, &userConfigured,
			&forcedPortable, &forcedMihomo, &forcedSingbox, &forcedQuanx,
			&profile.GenerationStatus, &profile.GenerationError, &profile.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan user subscription profile: %w", err)
		}
		profile.UserConfigured = userConfigured != 0
		profile.AssignForcedPortable = forcedPortable != 0
		profile.AssignForcedMihomo = forcedMihomo != 0
		profile.AssignForcedSingbox = forcedSingbox != 0
		profile.AssignForcedQuanX = forcedQuanx != 0
		out[profile.UserID] = profile
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, userID := range userIDs {
		if _, ok := out[userID]; !ok {
			out[userID] = defaultSubscriptionProfile(userID)
		}
	}
	return out, nil
}

// SubscriptionSnapshotStatuses 批量读取用户订阅快照状态（与 SubscriptionSnapshotStatus 同口径）。
func (s *Store) SubscriptionSnapshotStatuses(ctx context.Context, userIDs []int64) (map[int64]SubscriptionSnapshotStatus, error) {
	profiles := make(map[int64]SubscriptionProfile)
	rows, err := s.conn.QueryContext(ctx, `SELECT user_id, mode, preset, categories, portable_template_id,
		mihomo_template_id, singbox_template_id, quanx_template_id,
		assigned_portable_template_id, assigned_mihomo_template_id, assigned_singbox_template_id, assigned_quanx_template_id,
		assigned_suggested_categories, disable_region_groups, user_configured,
		assign_forced_portable, assign_forced_mihomo, assign_forced_singbox, assign_forced_quanx,
		generation_status, generation_error, updated_at FROM user_subscription_profiles`)
	if err != nil {
		return nil, fmt.Errorf("query user subscription profiles: %w", err)
	}
	for rows.Next() {
		var profile SubscriptionProfile
		var forcedPortable, forcedMihomo, forcedSingbox, forcedQuanx, userConfigured int
		if err := rows.Scan(&profile.UserID, &profile.Mode, &profile.Preset, &profile.CategoriesJSON,
			&profile.PortableTemplateID, &profile.MihomoTemplateID, &profile.SingboxTemplateID,
			&profile.QuanXTemplateID, &profile.AssignedPortableTemplateID, &profile.AssignedMihomoTemplateID,
			&profile.AssignedSingboxTemplateID, &profile.AssignedQuanXTemplateID,
			&profile.AssignedSuggestedCategories, &profile.DisableRegionGroups, &userConfigured,
			&forcedPortable, &forcedMihomo, &forcedSingbox, &forcedQuanx,
			&profile.GenerationStatus, &profile.GenerationError, &profile.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan user subscription profile: %w", err)
		}
		profile.UserConfigured = userConfigured != 0
		profile.AssignForcedPortable = forcedPortable != 0
		profile.AssignForcedMihomo = forcedMihomo != 0
		profile.AssignForcedSingbox = forcedSingbox != 0
		profile.AssignForcedQuanX = forcedQuanx != 0
		profiles[profile.UserID] = profile
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	published := make(map[int64]SubscriptionSnapshotStatus)
	snapRows, err := s.conn.QueryContext(ctx, `SELECT p.user_id, sn.revision, sn.source_label, sn.generated_at
		FROM published_subscription_snapshots p JOIN subscription_snapshots sn ON sn.id=p.snapshot_id`)
	if err != nil {
		return nil, fmt.Errorf("query published subscription snapshots: %w", err)
	}
	for snapRows.Next() {
		var userID int64
		var status SubscriptionSnapshotStatus
		if err := snapRows.Scan(&userID, &status.Revision, &status.SourceLabel, &status.GeneratedAt); err != nil {
			snapRows.Close()
			return nil, err
		}
		published[userID] = status
	}
	if err := snapRows.Err(); err != nil {
		snapRows.Close()
		return nil, err
	}
	snapRows.Close()

	out := make(map[int64]SubscriptionSnapshotStatus, len(userIDs))
	for _, userID := range userIDs {
		profile, ok := profiles[userID]
		if !ok {
			profile = defaultSubscriptionProfile(userID)
		}
		status := SubscriptionSnapshotStatus{Status: profile.GenerationStatus, Error: profile.GenerationError}
		if snap, ok := published[userID]; ok {
			status.Revision = snap.Revision
			status.SourceLabel = snap.SourceLabel
			status.GeneratedAt = snap.GeneratedAt
		}
		out[userID] = status
	}
	return out, nil
}

// UserExternalSubscriptionModes 一次性读取全部用户-外部订阅关联模式。
func (s *Store) UserExternalSubscriptionModes(ctx context.Context) (map[int64]map[int64]string, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT user_id, subscription_id, mode FROM user_external_subscriptions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]map[int64]string)
	for rows.Next() {
		var userID, subscriptionID int64
		var mode string
		if err := rows.Scan(&userID, &subscriptionID, &mode); err != nil {
			return nil, err
		}
		if out[userID] == nil {
			out[userID] = make(map[int64]string)
		}
		out[userID][subscriptionID] = mode
	}
	return out, rows.Err()
}

// NetworkUsageDailyRange 按 server_id + usage_date 一次聚合 [from, through] 内的网卡用量。
func (s *Store) NetworkUsageDailyRange(ctx context.Context, from, through string) (map[int64]map[string]NetworkUsageTotals, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT server_id, usage_date, SUM(tx_bytes), SUM(rx_bytes)
		FROM server_network_usage_daily WHERE usage_date>=? AND usage_date<=?
		GROUP BY server_id, usage_date`, from, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]map[string]NetworkUsageTotals)
	for rows.Next() {
		var serverID int64
		var date string
		var usage NetworkUsageTotals
		if err := rows.Scan(&serverID, &date, &usage.TX, &usage.RX); err != nil {
			return nil, err
		}
		if out[serverID] == nil {
			out[serverID] = make(map[string]NetworkUsageTotals)
		}
		out[serverID][date] = usage
	}
	return out, rows.Err()
}

// ServerTrafficPlanByServerID 读取单台服务器的流量计划（缺失返回 ok=false）。
func (s *Store) ServerTrafficPlanByServerID(ctx context.Context, serverID int64) (ServerTrafficPlan, bool, error) {
	var p ServerTrafficPlan
	var quota sql.NullInt64
	err := s.conn.QueryRowContext(ctx, `SELECT server_id, quota_bytes, accounting_mode, reset_anchor_on,
		reset_count, reset_unit, tracking_started_on FROM server_traffic_plans WHERE server_id=?`, serverID).
		Scan(&p.ServerID, &quota, &p.AccountingMode, &p.ResetAnchorOn, &p.ResetCount, &p.ResetUnit, &p.TrackingStartedOn)
	if err == sql.ErrNoRows {
		return ServerTrafficPlan{}, false, nil
	}
	if err != nil {
		return ServerTrafficPlan{}, false, err
	}
	if quota.Valid {
		value := quota.Int64
		p.QuotaBytes = &value
	}
	return p, true, nil
}

// PublishedSubscriptionMeta 读取已发布订阅快照的轻量元数据（不读取文件 BLOB）。
func (s *Store) PublishedSubscriptionMeta(ctx context.Context, userID int64) (PublishedSubscriptionMeta, bool, error) {
	var meta PublishedSubscriptionMeta
	var generatedAt sql.NullTime
	err := s.conn.QueryRowContext(ctx, `SELECT sn.source_sha256, sn.revision, sn.source_label, sn.generated_at
		FROM published_subscription_snapshots p JOIN subscription_snapshots sn ON sn.id=p.snapshot_id
		WHERE p.user_id=?`, userID).Scan(&meta.SourceSHA256, &meta.Revision, &meta.SourceLabel, &generatedAt)
	if err == sql.ErrNoRows {
		return PublishedSubscriptionMeta{}, false, nil
	}
	if err != nil {
		return PublishedSubscriptionMeta{}, false, err
	}
	if generatedAt.Valid {
		t := generatedAt.Time
		meta.GeneratedAt = &t
	}
	return meta, true, nil
}

// SubscriptionPublicationActive 报告当前 ctx 是否携带指定用户的发布任务隔离上下文。
func SubscriptionPublicationActive(ctx context.Context, userID int64) bool {
	return subscriptionPublicationFromContext(ctx, userID) != nil
}

// ---- 链路列表批量加载（/api/chain/list 去 N+1） ----

// AllChainHops 一次性读取所有链跳（按 chain_id, seq 排序）。
func (s *Store) AllChainHops(ctx context.Context) (map[int64][]ChainHop, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+chainHopCols+` FROM chain_hops ORDER BY chain_id, seq, id`)
	if err != nil {
		return nil, fmt.Errorf("list chain hops: %w", err)
	}
	defer rows.Close()
	out := make(map[int64][]ChainHop)
	for rows.Next() {
		h, err := scanChainHop(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chain hop: %w", err)
		}
		out[h.ChainID] = append(out[h.ChainID], *h)
	}
	return out, rows.Err()
}

// ChainRevisionsByIDs 按 id 批量读取链路修订（每个 revision 的 snapshot 仅反序列化一次）。
func (s *Store) ChainRevisionsByIDs(ctx context.Context, ids []int64) (map[int64]ChainRevision, error) {
	out := make(map[int64]ChainRevision, len(ids))
	seen := make(map[int64]bool, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += 500 {
		end := start + 500
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.conn.QueryContext(ctx, `SELECT id, chain_id, revision_no, status, forced,
			snapshot, error, created_at, published_at FROM chain_revisions
			WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var revision ChainRevision
			var forced int
			var snapshot string
			var published sql.NullTime
			if err := rows.Scan(&revision.ID, &revision.ChainID, &revision.RevisionNo, &revision.Status,
				&forced, &snapshot, &revision.Error, &revision.CreatedAt, &published); err != nil {
				rows.Close()
				return nil, err
			}
			revision.Forced = forced != 0
			if err := json.Unmarshal([]byte(snapshot), &revision.Snapshot); err != nil {
				// 单条坏 JSON 不得清空整批：跳过该修订，其余链仍返回完整 revision 信息。
				log.Printf("store: skip malformed chain revision %d snapshot: %v", revision.ID, err)
				continue
			}
			if published.Valid {
				t := published.Time
				revision.PublishedAt = &t
			}
			out[revision.ID] = revision
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// RevisionTasksByRevisionIDs 按 revision 批量读取修订任务。
func (s *Store) RevisionTasksByRevisionIDs(ctx context.Context, ids []int64) (map[int64][]ChainRevisionTask, error) {
	out := make(map[int64][]ChainRevisionTask)
	seen := make(map[int64]bool, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += 500 {
		end := start + 500
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.conn.QueryContext(ctx, `SELECT id, revision_id, task_key, phase, action, kind, hop_id,
			server_id, status, command_id, error FROM chain_revision_tasks
			WHERE revision_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY revision_id, id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var task ChainRevisionTask
			if err := rows.Scan(&task.ID, &task.RevisionID, &task.TaskKey, &task.Phase, &task.Action, &task.Kind,
				&task.HopID, &task.ServerID, &task.Status, &task.CommandID, &task.Error); err != nil {
				rows.Close()
				return nil, err
			}
			out[task.RevisionID] = append(out[task.RevisionID], task)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// AllSharedEndpoints 一次性读取全部共享端点。
func (s *Store) AllSharedEndpoints(ctx context.Context) (map[int64]SharedEndpoint, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT `+endpointCols+` FROM shared_endpoints ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]SharedEndpoint)
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out[ep.ID] = *ep
	}
	return out, rows.Err()
}

// ChainCountsByEndpoint 一次性统计各共享端点引用的未删链数量。
func (s *Store) ChainCountsByEndpoint(ctx context.Context) (map[int64]int, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT endpoint_id, COUNT(*) FROM chains
		WHERE endpoint_id<>0 AND deleted_at IS NULL GROUP BY endpoint_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]int)
	for rows.Next() {
		var endpointID int64
		var count int
		if err := rows.Scan(&endpointID, &count); err != nil {
			return nil, err
		}
		out[endpointID] = count
	}
	return out, rows.Err()
}

// AllChainTrafficTotals 一次性读取全部链的逐跳流量合计（含重置基线扣减）。
func (s *Store) AllChainTrafficTotals(ctx context.Context) (map[int64][]ChainTraffic, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT t.chain_id, t.hop_id,
		t.raw_up-COALESCE(b.raw_up,0), t.raw_down-COALESCE(b.raw_down,0),
		t.effective_up-COALESCE(b.effective_up,0), t.effective_down-COALESCE(b.effective_down,0)
		FROM chain_traffic_totals t LEFT JOIN chain_traffic_baselines b
		ON b.chain_id=t.chain_id AND b.hop_id=t.hop_id ORDER BY t.chain_id, t.hop_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]ChainTraffic)
	for rows.Next() {
		var item ChainTraffic
		if err := rows.Scan(&item.ChainID, &item.HopID, &item.RawUp, &item.RawDown, &item.EffectiveUp, &item.EffectiveDown); err != nil {
			return nil, err
		}
		out[item.ChainID] = append(out[item.ChainID], item)
	}
	return out, rows.Err()
}

// AllChainOrchestrationErrors 一次性读取全部链路编排错误（非空）。
func (s *Store) AllChainOrchestrationErrors(ctx context.Context) (map[int64]string, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT chain_id, error FROM chain_orchestration_states`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var chainID int64
		var message string
		if err := rows.Scan(&chainID, &message); err != nil {
			return nil, err
		}
		if message != "" {
			out[chainID] = message
		}
	}
	return out, rows.Err()
}

// AllChainHopGraphs 一次性读取全部链路的编排图（图/节点/边/模板绑定与同步状态）。
func (s *Store) AllChainHopGraphs(ctx context.Context) (map[int64]map[int]ChainHopGraph, error) {
	out := make(map[int64]map[int]ChainHopGraph)
	graphRows, err := s.conn.QueryContext(ctx, `SELECT chain_id, seq, cooldown_sec, last_switch_at
		FROM chain_hop_graphs ORDER BY chain_id, seq`)
	if err != nil {
		return nil, err
	}
	for graphRows.Next() {
		var chainID int64
		var g ChainHopGraph
		var last sql.NullTime
		if err := graphRows.Scan(&chainID, &g.Seq, &g.CooldownSec, &last); err != nil {
			graphRows.Close()
			return nil, err
		}
		g.ChainID = chainID
		if last.Valid {
			t := last.Time
			g.LastSwitchAt = &t
		}
		if out[chainID] == nil {
			out[chainID] = make(map[int]ChainHopGraph)
		}
		out[chainID][g.Seq] = g
	}
	if err := graphRows.Err(); err != nil {
		graphRows.Close()
		return nil, err
	}
	graphRows.Close()
	if len(out) == 0 {
		return out, nil
	}

	nodeRows, err := s.conn.QueryContext(ctx, `SELECT chain_id, seq, id, kind, server_id, address, listen_port,
		trigger_subject, trigger_action, priority, is_root, ordinal, trigger_config
		FROM chain_hop_graph_nodes ORDER BY chain_id, seq, ordinal, id`)
	if err != nil {
		return nil, err
	}
	for nodeRows.Next() {
		var chainID int64
		var seq int
		var n ChainHopGraphNode
		var serverID sql.NullInt64
		var subject, action sql.NullString
		var isRoot int
		var configJSON string
		if err := nodeRows.Scan(&chainID, &seq, &n.ID, &n.Kind, &serverID, &n.Address, &n.ListenPort,
			&subject, &action, &n.Priority, &isRoot, &n.Ordinal, &configJSON); err != nil {
			nodeRows.Close()
			return nil, err
		}
		n.ServerID = serverID.Int64
		n.Subject = subject.String
		n.Action = action.String
		n.IsRoot = isRoot == 1
		if err := decodeTriggerConfig(configJSON, &n.Config); err != nil {
			nodeRows.Close()
			return nil, err
		}
		graphs := out[chainID]
		if graphs == nil {
			continue
		}
		g, ok := graphs[seq]
		if !ok {
			continue
		}
		g.Nodes = append(g.Nodes, n)
		graphs[seq] = g
	}
	if err := nodeRows.Err(); err != nil {
		nodeRows.Close()
		return nil, err
	}
	nodeRows.Close()

	edgeRows, err := s.conn.QueryContext(ctx, `SELECT chain_id, seq, from_node, to_node
		FROM chain_hop_graph_edges ORDER BY chain_id, seq, id`)
	if err != nil {
		return nil, err
	}
	for edgeRows.Next() {
		var chainID int64
		var seq int
		var e ChainHopGraphEdge
		if err := edgeRows.Scan(&chainID, &seq, &e.FromNode, &e.ToNode); err != nil {
			edgeRows.Close()
			return nil, err
		}
		graphs := out[chainID]
		if graphs == nil {
			continue
		}
		g, ok := graphs[seq]
		if !ok {
			continue
		}
		g.Edges = append(g.Edges, e)
		graphs[seq] = g
	}
	if err := edgeRows.Err(); err != nil {
		edgeRows.Close()
		return nil, err
	}
	edgeRows.Close()

	bindingRows, err := s.conn.QueryContext(ctx, `SELECT g.chain_id, g.seq, COALESCE(t.id,0), COALESCE(t.name,''),
		COALESCE(b.template_revision,0), COALESCE(b.overrides,'[]'), p.seq IS NOT NULL, COALESCE(p.target_revision,b.template_revision,0)
		FROM chain_hop_graphs g LEFT JOIN orchestration_bindings b USING(chain_id,seq)
		LEFT JOIN orchestration_templates t ON t.id=b.template_id LEFT JOIN orchestration_sync p USING(chain_id,seq)
		ORDER BY g.chain_id, g.seq`)
	if err != nil {
		return nil, err
	}
	defer bindingRows.Close()
	for bindingRows.Next() {
		var chainID int64
		var seq int
		var b OrchestrationBinding
		var raw string
		var pending bool
		if err := bindingRows.Scan(&chainID, &seq, &b.TemplateID, &b.TemplateName, &b.Revision, &raw, &pending, &b.SourceRevision); err != nil {
			return nil, err
		}
		graphs := out[chainID]
		if graphs == nil {
			continue
		}
		g, ok := graphs[seq]
		if !ok {
			continue
		}
		g.SyncPending = pending
		if b.TemplateID != 0 {
			if err := json.Unmarshal([]byte(raw), &b.Overrides); err != nil {
				// 单条坏绑定 JSON 只跳过该绑定，不影响其他链/图。
				log.Printf("store: skip malformed orchestration binding chain=%d seq=%d: %v", chainID, seq, err)
				continue
			}
			g.Binding = &b
		}
		graphs[seq] = g
	}
	return out, bindingRows.Err()
}

// ChainFailoverEventsByChain 一次读取每条链最近 limit 条故障切换事件。
func (s *Store) ChainFailoverEventsByChain(ctx context.Context, limit int) (map[int64][]ChainFailoverEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.conn.QueryContext(ctx, `SELECT id, chain_id, seq, from_server_id, to_server_id,
		reason_code, reason_detail, revision_id, created_at FROM (
		SELECT id, chain_id, seq, from_server_id, to_server_id, reason_code, reason_detail,
			revision_id, created_at,
			ROW_NUMBER() OVER (PARTITION BY chain_id ORDER BY created_at DESC, id DESC) AS event_rank
		FROM chain_failover_events
	) WHERE event_rank <= ? ORDER BY chain_id, created_at DESC, id DESC`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]ChainFailoverEvent)
	for rows.Next() {
		var ev ChainFailoverEvent
		if err := rows.Scan(&ev.ID, &ev.ChainID, &ev.Seq, &ev.FromServerID, &ev.ToServerID,
			&ev.ReasonCode, &ev.ReasonDetail, &ev.RevisionID, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out[ev.ChainID] = append(out[ev.ChainID], ev)
	}
	return out, rows.Err()
}
