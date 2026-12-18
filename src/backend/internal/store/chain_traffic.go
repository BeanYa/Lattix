package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"lattix/shared"
)

const DefaultTrafficTimezone = "Asia/Shanghai"

type TrafficCounterSnapshot struct {
	NodeID     int64
	EndpointID int64
	HopID      int64
	User       string
	Up         int64
	Down       int64
}

type ChainTraffic struct {
	ChainID       int64
	HopID         int64
	RawUp         int64
	RawDown       int64
	EffectiveUp   int64
	EffectiveDown int64
}

type ChainTrafficBucket struct {
	Date          string `json:"date"`
	RawUp         int64  `json:"raw_up"`
	RawDown       int64  `json:"raw_down"`
	EffectiveUp   int64  `json:"effective_up"`
	EffectiveDown int64  `json:"effective_down"`
}

// externalExitOwner 是链路已发布修订中的外部直链出口（服务器 + 末位跳）。
// 外部节点没有 Agent，其流量只能由入口 access 计数归属，写入出口服务器的
// traffic_stats 与外部出口跳的 chain_traffic（见 ApplyTrafficSnapshot 内存聚合）。
type externalExitOwner struct {
	serverID int64
	hopID    int64
}

// chainTrafficMeta 是已发布链在一帧遥测内的只读映射元数据：链、已发布修订、
// 末位出口跳、倍率与是否共享入口。计数器循环只做内存 map 查表，不再逐计数
// 扫描 chains 全表并反序列化快照（旧路径 O(K×H×S)）。
type chainTrafficMeta struct {
	chainID     int64
	revisionID  int64
	exitHopID   int64
	multiplier  int
	sharedEntry bool
}

type publishedChainCatalog struct {
	byServiceNode   map[[2]int64]chainTrafficMeta // {serverID, nodeID}
	byHop           map[[2]int64]chainTrafficMeta // {serverID, hopID}
	byChain         map[int64]chainTrafficMeta    // chainID（设备身份按链路后缀归属）
	externalByChain map[int64]externalExitOwner
}

type accessChainOwner struct {
	userUUID   string
	chainID    int64
	revisionID int64
	multiplier int
}

type chainAccessMeta struct {
	revisionID int64
	multiplier int
}

// loadPublishedChainCatalog 与后续流量写入处于同一 BEGIN IMMEDIATE 事务快照内，
// 一次性加载所有未删除链的已发布修订，把快照解析一次并构建 node/hop/外部出口映射表。
func (s *Store) loadPublishedChainCatalog(ctx context.Context, tx sqlTx) (*publishedChainCatalog, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.service_node_id, c.published_revision_id,
		c.traffic_multiplier_milli, r.snapshot FROM chains c
		JOIN chain_revisions r ON r.id=c.published_revision_id
		WHERE c.deleted_at IS NULL ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	catalog := &publishedChainCatalog{
		byServiceNode:   make(map[[2]int64]chainTrafficMeta),
		byHop:           make(map[[2]int64]chainTrafficMeta),
		byChain:         make(map[int64]chainTrafficMeta),
		externalByChain: make(map[int64]externalExitOwner),
	}
	for rows.Next() {
		var id, serviceNodeID, publishedID int64
		var milli int
		var raw string
		if err := rows.Scan(&id, &serviceNodeID, &publishedID, &milli, &raw); err != nil {
			return nil, err
		}
		var snapshot ChainRevisionSnapshot
		if err := json.Unmarshal([]byte(raw), &snapshot); err != nil || len(snapshot.Hops) == 0 {
			continue
		}
		exit := snapshot.Hops[len(snapshot.Hops)-1]
		meta := chainTrafficMeta{
			chainID: id, revisionID: publishedID, exitHopID: exit.HopID,
			multiplier: milli, sharedEntry: snapshot.EndpointID != 0,
		}
		catalog.byChain[id] = meta
		if serviceNodeID != 0 && snapshot.ServiceNodeID == serviceNodeID {
			key := [2]int64{snapshot.ServiceServerID, serviceNodeID}
			if _, exists := catalog.byServiceNode[key]; !exists {
				catalog.byServiceNode[key] = meta
			}
		}
		for _, hop := range snapshot.Hops {
			key := [2]int64{hop.ServerID, hop.HopID}
			if _, exists := catalog.byHop[key]; !exists {
				catalog.byHop[key] = meta
			}
		}
		if snapshot.ServiceExternal != nil {
			catalog.externalByChain[id] = externalExitOwner{serverID: exit.ServerID, hopID: exit.HopID}
		}
	}
	return catalog, rows.Err()
}

// loadFrameAccessOwners 在同一写事务内批量加载本服务器共享端点上的用户分配与链访问
// 元数据，使一帧内多用户 access/group 计数不必逐条 JOIN 查询且与游标写入同快照。
func (s *Store) loadFrameAccessOwners(ctx context.Context, tx sqlTx, serverID int64, needAccess, needGroup bool, devicePublicIDs []string) (map[int64]accessChainOwner, map[int64]chainAccessMeta, map[string]string, error) {
	owners := make(map[int64]accessChainOwner)
	groupChains := make(map[int64]chainAccessMeta)
	deviceUsers := make(map[string]string, len(devicePublicIDs))
	if len(devicePublicIDs) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT d.public_id, u.uuid FROM user_devices d
			JOIN users u ON u.id = d.user_id`)
		if err != nil {
			return nil, nil, nil, err
		}
		wanted := make(map[string]struct{}, len(devicePublicIDs))
		for _, id := range devicePublicIDs {
			wanted[id] = struct{}{}
		}
		for rows.Next() {
			var publicID, userUUID string
			if err := rows.Scan(&publicID, &userUUID); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			if _, ok := wanted[publicID]; ok {
				deviceUsers[publicID] = userUUID
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		rows.Close()
	}
	if needAccess {
		rows, err := tx.QueryContext(ctx, `SELECT a.id, u.uuid, c.id, c.published_revision_id, c.traffic_multiplier_milli
			FROM user_chain_assignments a JOIN users u ON u.id=a.user_id
			JOIN chains c ON c.id=a.chain_id JOIN shared_endpoints e ON e.id=c.endpoint_id
			WHERE e.server_id=? AND c.published_revision_id!=0 AND c.deleted_at IS NULL`, serverID)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var assignmentID int64
			var owner accessChainOwner
			if err := rows.Scan(&assignmentID, &owner.userUUID, &owner.chainID, &owner.revisionID, &owner.multiplier); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			owners[assignmentID] = owner
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		rows.Close()
	}
	if needAccess || needGroup {
		rows, err := tx.QueryContext(ctx, `SELECT c.id, c.published_revision_id, c.traffic_multiplier_milli
			FROM chains c JOIN shared_endpoints e ON e.id=c.endpoint_id
			WHERE e.server_id=? AND c.published_revision_id!=0 AND c.deleted_at IS NULL`, serverID)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var chainID int64
			var meta chainAccessMeta
			if err := rows.Scan(&chainID, &meta.revisionID, &meta.multiplier); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			groupChains[chainID] = meta
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		rows.Close()
	}
	return owners, groupChains, deviceUsers, nil
}

func (s *Store) ApplyTrafficSnapshot(ctx context.Context, serverID int64, instanceID string, counters []TrafficCounterSnapshot, sampledAt time.Time) error {
	if instanceID == "" {
		return fmt.Errorf("xray instance id is required")
	}
	timezone, location := s.trafficLocation(ctx)
	// 预加载查询与后续游标/流量写入必须处于同一 BEGIN IMMEDIATE 事务快照，
	// 避免并发编辑/删链/改倍率导致无发布映射与游标数据跨快照不一致。
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	catalog, err := s.loadPublishedChainCatalog(ctx, tx)
	if err != nil {
		return err
	}
	if err := s.applyTrafficSnapshotTx(ctx, tx, catalog, serverID, instanceID, counters, sampledAt, timezone, location); err != nil {
		return err
	}
	return tx.Commit()
}

// telemetryPrepareTx 是 immediateTx 支持预处理语句的最小接口（不扩展 tx.go 的 sqlTx，
// 保持既有只读辅助函数签名不变）。
type telemetryPrepareTx interface {
	sqlTx
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

// applyTrafficSnapshotTx 在调用方已开启的 BEGIN IMMEDIATE 事务内执行单台服务器
// 的绝对计数器折算与流量/统计/链路落库。catalog 由调用方在同一事务内一次性加载，
// 批量落库多台服务器时共享同一份已发布链目录，避免重复扫描 chains 全表。
func (s *Store) applyTrafficSnapshotTx(ctx context.Context, tx telemetryPrepareTx, catalog *publishedChainCatalog,
	serverID int64, instanceID string, counters []TrafficCounterSnapshot,
	sampledAt time.Time, timezone string, location *time.Location) error {
	usageDate := sampledAt.In(location).Format("2006-01-02")
	bucketTS := sampledAt.UTC().Truncate(time.Minute).Unix()

	needAccess, needGroup := false, false
	var devicePublicIDs []string
	seenDeviceID := map[string]bool{}
	for _, counter := range counters {
		if counter.User == "" {
			continue
		}
		switch {
		case strings.HasPrefix(counter.User, "access:"):
			needAccess = true
		case strings.HasPrefix(counter.User, "group:"):
			needGroup = true
		case strings.HasPrefix(counter.User, shared.DeviceIdentityPrefix):
			if identity, ok := shared.ParseDeviceIdentity(counter.User); ok && !seenDeviceID[identity.PublicID] {
				seenDeviceID[identity.PublicID] = true
				devicePublicIDs = append(devicePublicIDs, identity.PublicID)
			}
		}
	}
	accessOwners, groupChains, deviceUsers, err := s.loadFrameAccessOwners(ctx, tx, serverID, needAccess, needGroup, devicePublicIDs)
	if err != nil {
		return err
	}

	type trafficTotalKey struct {
		nodeID int64
		user   string
	}
	type statKey struct {
		serverID int64
		dimType  string
		dimID    string
	}
	type chainHopKey struct {
		chainID int64
		hopID   int64
	}
	type chainDailyKey struct {
		chainID    int64
		hopID      int64
		revisionID int64
	}
	type chainDailyValue struct {
		rawUp         int64
		rawDown       int64
		effectiveUp   int64
		effectiveDown int64
		multiplier    int
	}
	type cursorState struct {
		instanceID string
		up         int64
		down       int64
	}

	cursors := make(map[string]cursorState)
	cursorRows, err := tx.QueryContext(ctx, `SELECT counter_key, instance_id, up, down FROM traffic_cursors WHERE server_id=?`, serverID)
	if err != nil {
		return fmt.Errorf("read traffic cursors: %w", err)
	}
	for cursorRows.Next() {
		var key, instance string
		var up, down int64
		if err := cursorRows.Scan(&key, &instance, &up, &down); err != nil {
			cursorRows.Close()
			return err
		}
		cursors[key] = cursorState{instanceID: instance, up: up, down: down}
	}
	if err := cursorRows.Err(); err != nil {
		cursorRows.Close()
		return err
	}
	cursorRows.Close()

	trafficTotals := make(map[trafficTotalKey]TrafficTotals)
	statsTotals := make(map[statKey]TrafficTotals)
	endpointTotals := make(map[int64]TrafficTotals)
	chainDaily := make(map[chainDailyKey]chainDailyValue)
	chainRaws := make(map[chainHopKey]TrafficTotals)
	touchedCursors := make(map[string]struct{})

	addTraffic := func(nodeID int64, user string, up, down int64) {
		key := trafficTotalKey{nodeID: nodeID, user: user}
		current := trafficTotals[key]
		current.Up += up
		current.Down += down
		trafficTotals[key] = current
	}
	addStat := func(targetServer int64, dimType, dimID string, up, down int64) {
		key := statKey{serverID: targetServer, dimType: dimType, dimID: dimID}
		current := statsTotals[key]
		current.Up += up
		current.Down += down
		statsTotals[key] = current
	}
	addChain := func(chainID, hopID, revisionID int64, multiplier int, up, down int64) {
		hopKey := chainHopKey{chainID: chainID, hopID: hopID}
		current := chainRaws[hopKey]
		current.Up += up
		current.Down += down
		chainRaws[hopKey] = current
		dailyKey := chainDailyKey{chainID: chainID, hopID: hopID, revisionID: revisionID}
		daily := chainDaily[dailyKey]
		daily.rawUp += up
		daily.rawDown += down
		daily.multiplier = multiplier
		chainDaily[dailyKey] = daily
	}

	for _, counter := range counters {
		if counter.Up < 0 || counter.Down < 0 {
			continue
		}
		key := trafficCounterKey(counter)
		if key == "" {
			continue
		}
		up, down := counter.Up, counter.Down
		if previous, ok := cursors[key]; ok && previous.instanceID == instanceID {
			if counter.Up >= previous.up {
				up = counter.Up - previous.up
			}
			if counter.Down >= previous.down {
				down = counter.Down - previous.down
			}
		}
		cursors[key] = cursorState{instanceID: instanceID, up: counter.Up, down: counter.Down}
		touchedCursors[key] = struct{}{}
		if up == 0 && down == 0 {
			continue
		}
		if counter.User != "" {
			if strings.HasPrefix(counter.User, "tunnel:") {
				continue
			}
			userUUID := counter.User
			chainID, revisionID, multiplier := int64(0), int64(0), 0
			access := false
			switch {
			case strings.HasPrefix(counter.User, "group:"):
				rest := strings.TrimPrefix(counter.User, "group:")
				idx := strings.LastIndex(rest, ":")
				if idx <= 0 {
					continue
				}
				parsedChainID, parseErr := strconv.ParseInt(rest[idx+1:], 10, 64)
				if parseErr != nil || parsedChainID <= 0 {
					continue
				}
				meta, ok := groupChains[parsedChainID]
				if !ok {
					continue
				}
				userUUID = rest[:idx]
				chainID = parsedChainID
				revisionID = meta.revisionID
				multiplier = meta.multiplier
				access = true
			case strings.HasPrefix(counter.User, "access:"):
				assignmentID, parseErr := strconv.ParseInt(strings.TrimPrefix(counter.User, "access:"), 10, 64)
				if parseErr != nil || assignmentID <= 0 {
					continue
				}
				owner, ok := accessOwners[assignmentID]
				if !ok {
					continue
				}
				userUUID = owner.userUUID
				chainID = owner.chainID
				revisionID = owner.revisionID
				multiplier = owner.multiplier
				access = true
			case strings.HasPrefix(counter.User, shared.DeviceIdentityPrefix):
				identity, ok := shared.ParseDeviceIdentity(counter.User)
				if !ok {
					continue
				}
				deviceUserUUID, known := deviceUsers[identity.PublicID]
				if !known {
					continue
				}
				userUUID = deviceUserUUID
				if identity.ChainID > 0 {
					if meta, ok := catalog.byChain[identity.ChainID]; ok {
						chainID = identity.ChainID
						revisionID = meta.revisionID
						multiplier = meta.multiplier
						access = true
					}
				}
			}
			addTraffic(0, userUUID, up, down)
			addStat(serverID, "user", userUUID, up, down)
			if access {
				addChain(chainID, 0, revisionID, multiplier, up, down)
				if owner, ok := catalog.externalByChain[chainID]; ok && owner.serverID != 0 {
					addStat(owner.serverID, trafficStatDimExternal, strconv.FormatInt(chainID, 10), up, down)
					if owner.hopID != 0 {
						addChain(chainID, owner.hopID, revisionID, multiplier, up, down)
					}
				}
			}
			continue
		}
		if counter.EndpointID != 0 {
			addStat(serverID, "endpoint", strconv.FormatInt(counter.EndpointID, 10), up, down)
			current := endpointTotals[counter.EndpointID]
			current.Up += up
			current.Down += down
			endpointTotals[counter.EndpointID] = current
			continue
		}
		if counter.NodeID != 0 {
			addTraffic(counter.NodeID, "", up, down)
			addStat(serverID, "node", strconv.FormatInt(counter.NodeID, 10), up, down)
			meta, ok := catalog.byServiceNode[[2]int64{serverID, counter.NodeID}]
			if !ok {
				continue
			}
			if !meta.sharedEntry {
				addChain(meta.chainID, 0, meta.revisionID, meta.multiplier, up, down)
			}
			if meta.exitHopID != 0 {
				addChain(meta.chainID, meta.exitHopID, meta.revisionID, meta.multiplier, up, down)
			}
			continue
		}
		if counter.HopID != 0 {
			meta, ok := catalog.byHop[[2]int64{serverID, counter.HopID}]
			if !ok {
				continue
			}
			addStat(serverID, "chain_hop", strconv.FormatInt(counter.HopID, 10), up, down)
			addChain(meta.chainID, counter.HopID, meta.revisionID, meta.multiplier, up, down)
		}
	}

	// 链路倍率折算依赖 chain_traffic_totals 的既有余数：事务内一次性加载全部余数，
	// 按 (chain,hop,revision) 聚合后应用一次 multiplyTraffic，再批量 upsert。
	remainders := make(map[chainHopKey][2]int64)
	if len(chainDaily) > 0 {
		remRows, err := tx.QueryContext(ctx, `SELECT chain_id, hop_id, remainder_up, remainder_down FROM chain_traffic_totals`)
		if err != nil {
			return fmt.Errorf("read chain traffic remainders: %w", err)
		}
		for remRows.Next() {
			var chainID, hopID, remainderUp, remainderDown int64
			if err := remRows.Scan(&chainID, &hopID, &remainderUp, &remainderDown); err != nil {
				remRows.Close()
				return err
			}
			remainders[chainHopKey{chainID: chainID, hopID: hopID}] = [2]int64{remainderUp, remainderDown}
		}
		if err := remRows.Err(); err != nil {
			remRows.Close()
			return err
		}
		remRows.Close()
	}
	dailyKeys := make([]chainDailyKey, 0, len(chainDaily))
	for key := range chainDaily {
		dailyKeys = append(dailyKeys, key)
	}
	sort.Slice(dailyKeys, func(i, j int) bool {
		if dailyKeys[i].chainID != dailyKeys[j].chainID {
			return dailyKeys[i].chainID < dailyKeys[j].chainID
		}
		if dailyKeys[i].hopID != dailyKeys[j].hopID {
			return dailyKeys[i].hopID < dailyKeys[j].hopID
		}
		return dailyKeys[i].revisionID < dailyKeys[j].revisionID
	})
	type chainTotalValue struct {
		rawUp         int64
		rawDown       int64
		effectiveUp   int64
		effectiveDown int64
		remainderUp   int64
		remainderDown int64
	}
	chainTotals := make(map[chainHopKey]chainTotalValue)
	for _, key := range dailyKeys {
		value := chainDaily[key]
		hopKey := chainHopKey{chainID: key.chainID, hopID: key.hopID}
		remainder := remainders[hopKey]
		effectiveUp, nextRemainderUp := multiplyTraffic(value.rawUp, value.multiplier, remainder[0])
		effectiveDown, nextRemainderDown := multiplyTraffic(value.rawDown, value.multiplier, remainder[1])
		remainders[hopKey] = [2]int64{nextRemainderUp, nextRemainderDown}
		value.effectiveUp, value.effectiveDown = effectiveUp, effectiveDown
		chainDaily[key] = value
		total := chainTotals[hopKey]
		total.rawUp += value.rawUp
		total.rawDown += value.rawDown
		total.effectiveUp += effectiveUp
		total.effectiveDown += effectiveDown
		total.remainderUp = nextRemainderUp
		total.remainderDown = nextRemainderDown
		chainTotals[hopKey] = total
	}

	var stmts []*sql.Stmt
	defer func() {
		for _, stmt := range stmts {
			_ = stmt.Close()
		}
	}()
	prepare := func(query string) (*sql.Stmt, error) {
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, stmt)
		return stmt, nil
	}

	if len(touchedCursors) > 0 {
		stmt, err := prepare(`INSERT INTO traffic_cursors (server_id, counter_key, instance_id, up, down, updated_at)
			VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(server_id, counter_key) DO UPDATE SET instance_id=excluded.instance_id,
			up=excluded.up, down=excluded.down, updated_at=excluded.updated_at`)
		if err != nil {
			return err
		}
		for key := range touchedCursors {
			state := cursors[key]
			if _, err := stmt.ExecContext(ctx, serverID, key, state.instanceID, state.up, state.down); err != nil {
				return fmt.Errorf("save traffic cursor: %w", err)
			}
		}
	}
	if len(trafficTotals) > 0 {
		stmt, err := prepare(`INSERT INTO traffic (node_id, user_uuid, up, down, updated_at)
			VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(node_id, user_uuid) DO UPDATE SET up=up+excluded.up, down=down+excluded.down,
			updated_at=excluded.updated_at`)
		if err != nil {
			return err
		}
		for key, value := range trafficTotals {
			if _, err := stmt.ExecContext(ctx, key.nodeID, key.user, value.Up, value.Down); err != nil {
				return fmt.Errorf("save traffic total: %w", err)
			}
		}
	}
	if len(statsTotals) > 0 {
		bucketStmt, err := prepare(`INSERT INTO traffic_stats_bucket (server_id, dim_type, dim_id, bucket_ts, up, down)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(server_id, dim_type, dim_id, bucket_ts) DO UPDATE SET
			up=up+excluded.up, down=down+excluded.down`)
		if err != nil {
			return err
		}
		dailyStmt, err := prepare(`INSERT INTO traffic_stats_daily (server_id, dim_type, dim_id, usage_date, up, down)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(server_id, dim_type, dim_id, usage_date) DO UPDATE SET
			up=up+excluded.up, down=down+excluded.down`)
		if err != nil {
			return err
		}
		for key, value := range statsTotals {
			if _, err := bucketStmt.ExecContext(ctx, key.serverID, key.dimType, key.dimID, bucketTS, value.Up, value.Down); err != nil {
				return fmt.Errorf("save traffic stats bucket: %w", err)
			}
			if _, err := dailyStmt.ExecContext(ctx, key.serverID, key.dimType, key.dimID, usageDate, value.Up, value.Down); err != nil {
				return fmt.Errorf("save traffic stats daily: %w", err)
			}
		}
	}
	if len(endpointTotals) > 0 {
		stmt, err := prepare(`INSERT INTO endpoint_traffic_totals (endpoint_id, up, down, updated_at)
			VALUES (?, ?, ?, CURRENT_TIMESTAMP) ON CONFLICT(endpoint_id) DO UPDATE SET
			up=up+excluded.up, down=down+excluded.down, updated_at=excluded.updated_at`)
		if err != nil {
			return err
		}
		for endpointID, value := range endpointTotals {
			if _, err := stmt.ExecContext(ctx, endpointID, value.Up, value.Down); err != nil {
				return fmt.Errorf("save endpoint traffic total: %w", err)
			}
		}
	}
	if len(chainTotals) > 0 {
		stmt, err := prepare(`INSERT INTO chain_traffic_totals
			(chain_id, hop_id, raw_up, raw_down, effective_up, effective_down, remainder_up, remainder_down, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(chain_id, hop_id) DO UPDATE SET
			raw_up=raw_up+excluded.raw_up, raw_down=raw_down+excluded.raw_down,
			effective_up=effective_up+excluded.effective_up, effective_down=effective_down+excluded.effective_down,
			remainder_up=excluded.remainder_up, remainder_down=excluded.remainder_down,
			updated_at=excluded.updated_at`)
		if err != nil {
			return err
		}
		for key, value := range chainTotals {
			if _, err := stmt.ExecContext(ctx, key.chainID, key.hopID, value.rawUp, value.rawDown,
				value.effectiveUp, value.effectiveDown, value.remainderUp, value.remainderDown); err != nil {
				return fmt.Errorf("save chain traffic total: %w", err)
			}
		}
	}
	if len(dailyKeys) > 0 {
		stmt, err := prepare(`INSERT INTO chain_traffic_daily
			(chain_id, hop_id, revision_id, usage_date, timezone, raw_up, raw_down, effective_up, effective_down)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(chain_id, hop_id, revision_id, usage_date, timezone) DO UPDATE SET
			raw_up=raw_up+excluded.raw_up, raw_down=raw_down+excluded.raw_down,
			effective_up=effective_up+excluded.effective_up, effective_down=effective_down+excluded.effective_down`)
		if err != nil {
			return err
		}
		for _, key := range dailyKeys {
			value := chainDaily[key]
			if _, err := stmt.ExecContext(ctx, key.chainID, key.hopID, key.revisionID, usageDate, timezone,
				value.rawUp, value.rawDown, value.effectiveUp, value.effectiveDown); err != nil {
				return fmt.Errorf("save chain traffic daily: %w", err)
			}
		}
	}
	for _, stmt := range stmts {
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	stmts = nil
	return nil
}

// TrafficCounterKey 返回计数器快照的稳定合并键（与游标表 counter_key 同口径），
// 供控制面内存聚合器在落库前按服务器/维度合并同一计数器。
func TrafficCounterKey(counter TrafficCounterSnapshot) string {
	return trafficCounterKey(counter)
}

func trafficCounterKey(counter TrafficCounterSnapshot) string {
	switch {
	case counter.NodeID > 0:
		return "node:" + strconv.FormatInt(counter.NodeID, 10)
	case counter.HopID > 0:
		return "hop:" + strconv.FormatInt(counter.HopID, 10)
	case counter.EndpointID > 0:
		return "endpoint:" + strconv.FormatInt(counter.EndpointID, 10)
	case counter.User != "":
		return "user:" + counter.User
	default:
		return ""
	}
}

func multiplyTraffic(value int64, multiplier int, remainder int64) (int64, int64) {
	whole := value / 1000
	fraction := value % 1000
	effective := whole*int64(multiplier) + (fraction*int64(multiplier)+remainder)/1000
	nextRemainder := (fraction*int64(multiplier) + remainder) % 1000
	return effective, nextRemainder
}

func (s *Store) TrafficLocation(ctx context.Context) (string, *time.Location) {
	return s.trafficLocation(ctx)
}

func mustLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return location
}

func (s *Store) ChainTrafficTotals(ctx context.Context, chainID int64) ([]ChainTraffic, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT t.chain_id, t.hop_id,
		t.raw_up-COALESCE(b.raw_up,0), t.raw_down-COALESCE(b.raw_down,0),
		t.effective_up-COALESCE(b.effective_up,0), t.effective_down-COALESCE(b.effective_down,0)
		FROM chain_traffic_totals t LEFT JOIN chain_traffic_baselines b
		ON b.chain_id=t.chain_id AND b.hop_id=t.hop_id WHERE t.chain_id=? ORDER BY t.hop_id`, chainID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainTraffic
	for rows.Next() {
		var item ChainTraffic
		if err := rows.Scan(&item.ChainID, &item.HopID, &item.RawUp, &item.RawDown, &item.EffectiveUp, &item.EffectiveDown); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ResetChainTraffic(ctx context.Context, chainID int64) error {
	_, err := s.conn.ExecContext(ctx, `INSERT INTO chain_traffic_baselines
		(chain_id, hop_id, raw_up, raw_down, effective_up, effective_down, reset_at)
		SELECT chain_id, hop_id, raw_up, raw_down, effective_up, effective_down, CURRENT_TIMESTAMP
		FROM chain_traffic_totals WHERE chain_id=?
		ON CONFLICT(chain_id, hop_id) DO UPDATE SET raw_up=excluded.raw_up, raw_down=excluded.raw_down,
		effective_up=excluded.effective_up, effective_down=excluded.effective_down, reset_at=excluded.reset_at`, chainID)
	return err
}

func (s *Store) SetChainTrafficMultiplier(ctx context.Context, chainID int64, milli int) error {
	if milli < 1 || milli > 1_000_000 {
		return fmt.Errorf("traffic multiplier must be between 0.001 and 1000.000")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE chains SET traffic_multiplier_milli=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, milli, chainID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chain_multiplier_events (chain_id, multiplier_milli) VALUES (?, ?)`, chainID, milli); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ChainTrafficDaily(ctx context.Context, chainID, hopID int64, since string) ([]ChainTrafficBucket, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT usage_date, SUM(raw_up), SUM(raw_down),
		SUM(effective_up), SUM(effective_down) FROM chain_traffic_daily
		WHERE chain_id=? AND hop_id=? AND usage_date>=? GROUP BY usage_date ORDER BY usage_date`, chainID, hopID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ChainTrafficBucket, 0)
	for rows.Next() {
		var bucket ChainTrafficBucket
		if err := rows.Scan(&bucket.Date, &bucket.RawUp, &bucket.RawDown, &bucket.EffectiveUp, &bucket.EffectiveDown); err != nil {
			return nil, err
		}
		out = append(out, bucket)
	}
	return out, rows.Err()
}

// ChainDailyTraffic 是某日一条链（或其单跳）的流量桶（原始与折算字节）。
type ChainDailyTraffic struct {
	ChainID       int64 `json:"chain_id"`
	HopID         int64 `json:"hop_id"`
	RawUp         int64 `json:"raw_up"`
	RawDown       int64 `json:"raw_down"`
	EffectiveUp   int64 `json:"effective_up"`
	EffectiveDown int64 `json:"effective_down"`
}

// ChainDailyTrafficByDate 返回指定日期（流量统计时区口径）的逐链逐跳流量桶，
// hop_id=0 为链合计（入口用户口径），hop_id>0 为各跳转发口径（链路一览负载列）。
func (s *Store) ChainDailyTrafficByDate(ctx context.Context, usageDate string) ([]ChainDailyTraffic, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT chain_id, hop_id, SUM(raw_up), SUM(raw_down),
		SUM(effective_up), SUM(effective_down) FROM chain_traffic_daily
		WHERE usage_date=? GROUP BY chain_id, hop_id ORDER BY chain_id, hop_id`, usageDate)
	if err != nil {
		return nil, fmt.Errorf("chain daily traffic: %w", err)
	}
	defer rows.Close()
	out := make([]ChainDailyTraffic, 0)
	for rows.Next() {
		var item ChainDailyTraffic
		if err := rows.Scan(&item.ChainID, &item.HopID, &item.RawUp, &item.RawDown,
			&item.EffectiveUp, &item.EffectiveDown); err != nil {
			return nil, fmt.Errorf("scan chain daily traffic: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
