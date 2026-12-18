package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"lattix/shared"
)

// schemaVersion must be incremented whenever Schema changes. Migrations run
// before the rest of the backend starts, in the same transaction as schema setup.
// v24: 链路统计重构——延迟按有向服务器对（tcp/icmp+端口）保存；丢弃 v23 按跳探测表。
// v25: 三网目录测速——新增 server_catalog_probes(+history)，随 Schema 建表（无存量迁移）。
// v26: 告警分类——新增 server_ban_watch（Ban 观察状态机快照），随 Schema 建表（无存量迁移）。
// v27: 非直连属性——servers.non_direct（大陆不可直连，Ban 告警巡检跳过）。
// v28: 模板配置三级化——user_subscription_profiles.user_configured 标记用户级自选
// （订阅页自助保存），生效优先级 强制级 > 用户级 > 面板级（非强制指派/默认）。
// v29: 服务器周体检——server_test_tasks.source 区分手动/自动；新增
// server_inspection_runs 保存面板侧摘要历史（Agent 仍只保留最后一份完整报告）。
// v30: 用户订阅隐藏项与持久发布队列，随 Schema 建表。
// v31: 未托管服务器（外部直链）——servers.kind/external_link/external_config；
// 外部节点仅作链路最后一跳（无 Agent、无入站能力）。
// v32: 外部节点面板探测——servers.panel_latency_ms/panel_probed_at（面板侧 TCP 连通
// 延迟，替代无 Agent 时缺失的三网测速与性能监控）。
// v33: 链路跳位备选池与自动编排（未发布，v34 取代，因此不建表）。
// v34: 链路跳位编排图——新增 chain_hop_graphs/nodes/edges、chain_orchestration_states；
// 保留 server_pair_watch / chain_failover_events。v33 的两张表从未发布，无需迁移。
// v35: 保留期与查询计划——新增 idx_commands_status_created（终态命令分批清理）与
// idx_traffic_stats_bucket_fleet（全网维度窗口聚合的覆盖索引），随 Schema 建索引，
// 存量库首次启动时补建（空表无数据成本，线上 87 万桶约 1s）。
// v36: versioned orchestration templates, bindings and durable synchronization.
// v37: shared endpoints persist the command ID of their latest apply result.
// v38: servers.sort_order persists customizable server card display order.
// v39: 性能快赢热点索引——chain_hops(chain_id,seq)/(server_id,chain_id,seq)、
// commands(server_id,status,id)、traffic_stats_daily(dim_type,usage_date)、
// chain_traffic_daily(usage_date,chain_id,hop_id)、server_metric_history(sampled_at)
// 与 (latency_probe_active,server_id,sampled_at)、user_nodes(node_id,user_id)。
// v40: 发布副作用持久化 outbox——新增 publish_outbox（migrations.go 幂等建表，
// 不放进迁移前执行的 Schema，避免旧库升级时依赖新表的语句先于建表执行）。
// v41: 订阅产物内容寻址去重——subscription_content_blobs /
// subscription_rule_artifact_cache，subscription_files / subscription_rule_files
// 增加 content_sha256（旧内联 content 行保留可读），subscription_snapshots 增加
// base_url（按需渲染 -pre 预览时保持原发布地址语义）。
// v42: 自动编排触发器改造——chain_hop_graph_nodes 新增 trigger_config（JSON，默认 '{}'）；
// 一次性清理上一跳/下一跳超时触发器及其孤儿备选节点，并同步清理编排模板。
// v43: 在线 IP 与在线设备（事项 26）——users 设备表 user_devices 与设备专属订阅
// 快照表（随 Schema 建表）；servers.agent_capabilities 记录握手能力（旧 Agent 明确降级）。
// v44: 权威同步代际表 sync_generations（随 Schema 幂等建表），用于节点/共享端点全量
// 期望状态的旧版本保护；旧库启动时由 Schema 的 IF NOT EXISTS 自动补齐。
const schemaVersion = 44

type columnMigration struct {
	name       string
	definition string
}

func initializeSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d", version, schemaVersion)
	}
	if _, err := tx.Exec(Schema); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if version < schemaVersion {
		if err := migrateSchema(tx); err != nil {
			return fmt.Errorf("migrate schema from version %d to %d: %w", version, schemaVersion, err)
		}
		if version < 30 {
			if err := migrateSubscriptionCatalogAccess(tx); err != nil {
				return fmt.Errorf("migrate subscription catalog access: %w", err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
			return fmt.Errorf("record schema version: %w", err)
		}
	}
	if err := migrateCustomExchangeRates(tx); err != nil {
		return fmt.Errorf("migrate custom exchange rates: %w", err)
	}
	if err := migrateNodeRealityMinClientVer(tx); err != nil {
		return fmt.Errorf("migrate node reality templates: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO server_traffic_plans
		(server_id, quota_bytes, accounting_mode, reset_anchor_on, reset_count, reset_unit, tracking_started_on)
		SELECT id, NULL, 'outbound', date('now'), 1, 'month', date('now') FROM servers`); err != nil {
		return fmt.Errorf("initialize server traffic plans: %w", err)
	}
	return tx.Commit()
}

func migrateSchema(tx sqlTx) error {
	serversAdded, err := ensureColumns(tx, "servers", []columnMigration{
		{"config_drift", "INTEGER NOT NULL DEFAULT 0"},
		{"agent_version", "TEXT"},
		{"agent_capabilities", "TEXT NOT NULL DEFAULT ''"},
		{"address", "TEXT NOT NULL DEFAULT ''"},
		{"learned_addr", "TEXT NOT NULL DEFAULT ''"},
		{"nic_addresses", "TEXT NOT NULL DEFAULT ''"},
		{"machine_type", "TEXT NOT NULL DEFAULT 'direct'"},
		{"allowed_ports", "TEXT NOT NULL DEFAULT ''"},
		{"tags", "TEXT NOT NULL DEFAULT ''"},
		{"country_code", "TEXT NOT NULL DEFAULT ''"},
		{"location", "TEXT NOT NULL DEFAULT ''"},
		{"non_direct", "INTEGER NOT NULL DEFAULT 0"},
		{"credential_epoch", "INTEGER NOT NULL DEFAULT 1"},
		{"credential_committed", "INTEGER NOT NULL DEFAULT 0"},
		{"credential_pending_token", "TEXT NOT NULL DEFAULT ''"},
		{"credential_exchange_id", "TEXT NOT NULL DEFAULT ''"},
		{"last_connected_at", "DATETIME"},
		{"last_disconnected_at", "DATETIME"},
		{"last_reconnected_at", "DATETIME"},
		{"reconnect_count", "INTEGER NOT NULL DEFAULT 0"},
		{"last_disconnect_reason", "TEXT NOT NULL DEFAULT ''"},
		{"agent_settings_revision", "INTEGER NOT NULL DEFAULT 0"},
		{"agent_settings_error", "TEXT NOT NULL DEFAULT ''"},
		{"agent_settings_reported_at", "DATETIME"},
		{"custom_settings", "TEXT NOT NULL DEFAULT ''"},
		{"server_settings_revision", "INTEGER NOT NULL DEFAULT 0"},
		{"server_settings_error", "TEXT NOT NULL DEFAULT ''"},
		{"server_settings_reported_at", "DATETIME"},
		{"address_mode", "TEXT NOT NULL DEFAULT 'auto'"},
		{"addresses", "TEXT NOT NULL DEFAULT ''"},
		{"kind", "TEXT NOT NULL DEFAULT 'managed'"},
		{"external_link", "TEXT NOT NULL DEFAULT ''"},
		{"external_config", "TEXT NOT NULL DEFAULT ''"},
		{"panel_latency_ms", "INTEGER"},
		{"panel_probed_at", "DATETIME"},
		{"sort_order", "INTEGER NOT NULL DEFAULT 0"},
	})
	if err != nil {
		return err
	}
	if serversAdded["sort_order"] {
		// 存量服务器按 id 升序初始化 sort_order，保持迁移前后显示顺序完全一致。
		if _, err := tx.Exec(`UPDATE servers SET sort_order = id WHERE sort_order = 0`); err != nil {
			return fmt.Errorf("backfill servers.sort_order: %w", err)
		}
	}
	if serversAdded["addresses"] {
		// 存量服务器的当前公网地址作为地址列表唯一条目（默认地址仍由 address 列表达）。
		if _, err := tx.Exec(`UPDATE servers SET addresses = json_array(address)
			WHERE addresses = '' AND address != ''`); err != nil {
			return fmt.Errorf("backfill servers.addresses: %w", err)
		}
	}
	if serversAdded["address_mode"] {
		// Before address_mode existed, matching address/learned_addr values were
		// learned automatically; other non-empty addresses were administrator supplied.
		if _, err := tx.Exec(`UPDATE servers SET address_mode = CASE
			WHEN address = '' OR address = learned_addr THEN 'auto' ELSE 'manual' END`); err != nil {
			return fmt.Errorf("backfill servers.address_mode: %w", err)
		}
	}
	if serversAdded["credential_committed"] {
		columns, err := tableColumns(tx, "servers")
		if err != nil {
			return err
		}
		backfill := `UPDATE servers SET credential_committed = 1`
		if columns["last_seen_at"] {
			backfill = `UPDATE servers SET credential_committed = CASE
				WHEN last_seen_at IS NULL THEN 0 ELSE 1 END`
		}
		if _, err := tx.Exec(backfill); err != nil {
			return fmt.Errorf("backfill servers.credential_committed: %w", err)
		}
	}

	for table, columns := range map[string][]columnMigration{
		"users": {
			{"expires_at", "INTEGER"},
			{"expired", "INTEGER NOT NULL DEFAULT 0"},
			{"disabled", "INTEGER NOT NULL DEFAULT 0"},
			{"effective_at", "INTEGER"},
			{"started_at", "INTEGER"},
			{"is_trial", "INTEGER NOT NULL DEFAULT 0"},
			{"quota_exhausted", "INTEGER NOT NULL DEFAULT 0"},
			{"traffic_limit", "INTEGER NOT NULL DEFAULT 0"},
			{"traffic_reset_day", "INTEGER NOT NULL DEFAULT 0"},
			{"sub_title", "TEXT NOT NULL DEFAULT ''"},
			{"sub_announcement", "TEXT NOT NULL DEFAULT ''"},
			{"plan_name", "TEXT NOT NULL DEFAULT ''"},
			{"app_url", "TEXT NOT NULL DEFAULT ''"},
		},
		"traffic": {
			{"period_start", "TEXT NOT NULL DEFAULT ''"},
		},
		"nodes": {{"name", "TEXT NOT NULL DEFAULT ''"}},
		"chains": {
			{"name", "TEXT NOT NULL DEFAULT ''"},
			{"service_node_id", "INTEGER NOT NULL DEFAULT 0"},
			{"endpoint_id", "INTEGER NOT NULL DEFAULT 0"},
			{"service_uuid", "TEXT NOT NULL DEFAULT ''"},
			{"published_revision_id", "INTEGER NOT NULL DEFAULT 0"},
			{"desired_revision_id", "INTEGER NOT NULL DEFAULT 0"},
			{"traffic_multiplier_milli", "INTEGER NOT NULL DEFAULT 1000"},
			{"deleted_at", "DATETIME"},
			{"updated_at", "DATETIME"},
			{"service_endpoint_id", "INTEGER NOT NULL DEFAULT 0"}, // hy2 出口侧共享监听（P4，0=无）
		},
		"chain_hops": {
			{"address", "TEXT NOT NULL DEFAULT ''"},
		},
		"chain_hop_graph_nodes": {
			{"trigger_config", "TEXT NOT NULL DEFAULT '{}'"},
		},
		"chain_revision_tasks": {
			{"attempts", "INTEGER NOT NULL DEFAULT 0"},
		},
		"server_metrics": {
			{"load5", "REAL NOT NULL DEFAULT 0"},
			{"load15", "REAL NOT NULL DEFAULT 0"},
			{"disk_total", "INTEGER NOT NULL DEFAULT 0"},
			{"disk_used", "INTEGER NOT NULL DEFAULT 0"},
			{"network_interface", "TEXT NOT NULL DEFAULT ''"},
			{"network_tx_bytes", "INTEGER NOT NULL DEFAULT 0"},
			{"network_rx_bytes", "INTEGER NOT NULL DEFAULT 0"},
			{"network_tx_bps", "REAL"},
			{"network_rx_bps", "REAL"},
			{"uptime_seconds", "INTEGER NOT NULL DEFAULT 0"},
			{"latency_ms", "REAL"},
		},
		"server_metric_history": {
			{"latency_probe_active", "INTEGER NOT NULL DEFAULT 1"},
		},
		"server_test_tasks": {
			{"source", "TEXT NOT NULL DEFAULT 'manual'"},
		},
		"shared_endpoints": {
			{"last_apply_result_id", "INTEGER NOT NULL DEFAULT 0"},
		},
		"subscription_snapshots": {
			{"warnings", "TEXT NOT NULL DEFAULT ''"},
			{"base_url", "TEXT NOT NULL DEFAULT ''"},
		},
		"subscription_files": {
			{"content_sha256", "TEXT NOT NULL DEFAULT ''"},
		},
		"subscription_rule_files": {
			{"content_sha256", "TEXT NOT NULL DEFAULT ''"},
		},
		"user_subscription_profiles": {
			{"disable_region_groups", "INTEGER NOT NULL DEFAULT 0"},
			{"user_configured", "INTEGER NOT NULL DEFAULT 0"},
			{"assigned_portable_template_id", "TEXT NOT NULL DEFAULT ''"},
			{"assigned_mihomo_template_id", "TEXT NOT NULL DEFAULT ''"},
			{"assigned_singbox_template_id", "TEXT NOT NULL DEFAULT ''"},
			{"assigned_quanx_template_id", "TEXT NOT NULL DEFAULT ''"},
			{"assigned_suggested_preset", "TEXT NOT NULL DEFAULT ''"},
			{"assign_forced_portable", "INTEGER NOT NULL DEFAULT 0"},
			{"assign_forced_mihomo", "INTEGER NOT NULL DEFAULT 0"},
			{"assign_forced_singbox", "INTEGER NOT NULL DEFAULT 0"},
			{"assign_forced_quanx", "INTEGER NOT NULL DEFAULT 0"},
		},
	} {
		if _, err := ensureColumns(tx, table, columns); err != nil {
			return err
		}
	}
	// v24 链路统计重构：延迟改按有向服务器对保存（server_latency_probes，随 Schema 建表），
	// v23 的按跳探测表整体废弃（24h 保留的遥测数据，无迁移价值）。
	if _, err := tx.Exec(`DROP TABLE IF EXISTS chain_hop_probes;
		DROP TABLE IF EXISTS chain_hop_probe_history;`); err != nil {
		return fmt.Errorf("drop legacy chain hop probe tables: %w", err)
	}
	if err := migrateServerMetrics(tx); err != nil {
		return err
	}
	addedProfiles, err := ensureColumns(tx, "user_subscription_profiles", []columnMigration{
		{"assigned_suggested_categories", "TEXT NOT NULL DEFAULT ''"},
	})
	if err != nil {
		return err
	}
	if addedProfiles["assigned_suggested_categories"] {
		// 旧建议规则预设指派展开为分组列表，效果不变。
		for preset, ids := range presetCategorySets {
			raw, err := json.Marshal(ids)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE user_subscription_profiles
				SET assigned_suggested_categories = ?
				WHERE assigned_suggested_preset = ? AND assigned_suggested_categories = ''`,
				string(raw), preset); err != nil {
				return fmt.Errorf("backfill assigned_suggested_categories: %w", err)
			}
		}
	}
	if err := migrateUserGroupMembersUnique(tx); err != nil {
		return err
	}
	if err := migrateCommands(tx); err != nil {
		return err
	}
	if err := migratePublishOutbox(tx); err != nil {
		return err
	}
	if err := migrateSubscriptionContentAddressedStorage(tx); err != nil {
		return err
	}
	if err := migrateChainRollbackTable(tx); err != nil {
		return err
	}
	if err := migrateLegacyOrchestrationTriggers(tx); err != nil {
		return err
	}
	if _, err := ensureColumns(tx, "user_devices", []columnMigration{
		{"sync_error", "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	return migratePerformanceIndexes(tx)
}

// migratePerformanceIndexes 创建 v39 热点查询索引（幂等；旧库升级与迁移单测均走此路径）。
func migratePerformanceIndexes(tx sqlTx) error {
	statements := []string{
		`CREATE INDEX IF NOT EXISTS idx_chain_hops_chain_seq
			ON chain_hops(chain_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_chain_hops_server_chain_seq
			ON chain_hops(server_id, chain_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_commands_server_status_id
			ON commands(server_id, status, id)`,
		`CREATE INDEX IF NOT EXISTS idx_traffic_stats_daily_dim_type_date
			ON traffic_stats_daily(dim_type, usage_date)`,
		`CREATE INDEX IF NOT EXISTS idx_chain_traffic_daily_date_chain_hop
			ON chain_traffic_daily(usage_date, chain_id, hop_id)`,
		`CREATE INDEX IF NOT EXISTS idx_server_metric_history_sampled
			ON server_metric_history(sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_server_metric_history_active_server_sampled
			ON server_metric_history(latency_probe_active, server_id, sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_user_nodes_node_user
			ON user_nodes(node_id, user_id)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("create performance index: %w", err)
		}
	}
	return nil
}

// migrateUserGroupMembersUnique 实施「一用户仅属一个用户分组」约束：先为存量
// 重复成员行去重（每用户保留最小 user_group_id），再建唯一索引兜底。
// 不能在 Schema 中直接声明：旧库带重复行时 CREATE UNIQUE INDEX 会失败。
func migrateUserGroupMembersUnique(tx sqlTx) error {
	if _, err := tx.Exec(`DELETE FROM user_group_members
		WHERE EXISTS (SELECT 1 FROM user_group_members o
			WHERE o.user_id = user_group_members.user_id
				AND o.user_group_id < user_group_members.user_group_id)`); err != nil {
		return fmt.Errorf("dedupe user group members: %w", err)
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_group_members_unique_user
		ON user_group_members(user_id)`); err != nil {
		return fmt.Errorf("create unique user group member index: %w", err)
	}
	return nil
}

// migrateSubscriptionContentAddressedStorage 幂等创建 v41 内容寻址存储对象：
// 新表（subscription_content_blobs / subscription_rule_artifact_cache）由 Schema 与
// 本函数一致建表；已有表通过 ensureColumns 补 content_sha256 / base_url 列后，
// 再创建引用新列的索引（不能在迁移前的 Schema 中建索引，旧库此时尚无新列）。
func migrateSubscriptionContentAddressedStorage(tx sqlTx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS subscription_content_blobs (
			sha256     TEXT PRIMARY KEY,
			content    BLOB NOT NULL,
			size_bytes INTEGER NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS subscription_rule_artifact_cache (
			source_sha256  TEXT NOT NULL,
			render_version TEXT NOT NULL DEFAULT '',
			format         TEXT NOT NULL,
			content_sha256 TEXT NOT NULL,
			content_type   TEXT NOT NULL,
			created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (source_sha256, render_version, format)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_subscription_files_content_sha
			ON subscription_files(content_sha256)`,
		`CREATE INDEX IF NOT EXISTS idx_subscription_rule_files_content_sha
			ON subscription_rule_files(content_sha256)`,
		`CREATE INDEX IF NOT EXISTS idx_subscription_rule_artifact_cache_content_sha
			ON subscription_rule_artifact_cache(content_sha256)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate subscription content blobs: %w", err)
		}
	}
	return nil
}

func ensureColumns(tx sqlTx, table string, migrations []columnMigration) (map[string]bool, error) {
	columns, err := tableColumns(tx, table)
	if err != nil {
		return nil, err
	}
	added := make(map[string]bool)
	for _, migration := range migrations {
		if columns[migration.name] {
			continue
		}
		query := fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, migration.name, migration.definition)
		if _, err := tx.Exec(query); err != nil {
			return nil, fmt.Errorf("add %s.%s: %w", table, migration.name, err)
		}
		added[migration.name] = true
	}
	return added, nil
}

func tableColumns(tx sqlTx, table string) (map[string]bool, error) {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, fmt.Errorf("inspect table %s: %w", table, err)
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, fmt.Errorf("inspect table %s: %w", table, err)
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

func migrateCommands(tx sqlTx) error {
	columns, err := tableColumns(tx, "commands")
	if err != nil {
		return err
	}
	required := []string{"request_id", "trace_id", "data", "error"}
	current := true
	for _, name := range required {
		current = current && columns[name]
	}
	if current {
		return nil
	}
	if !columns["payload"] && !columns["data"] {
		return fmt.Errorf("commands table has neither payload nor data column")
	}

	expression := func(column, fallback string) string {
		if columns[column] {
			return column
		}
		return fallback
	}
	values := []string{
		"id",
		expression("request_id", `printf('legacy-%d', id)`),
		expression("trace_id", `printf('legacy-%d', id)`),
		"server_id", "type",
		expression("data", "payload"),
		expression("status", `'queued'`),
		expression("error", `''`),
		expression("attempts", "0"),
		expression("created_at", "CURRENT_TIMESTAMP"),
		expression("updated_at", "CURRENT_TIMESTAMP"),
	}
	statements := []string{
		`ALTER TABLE commands RENAME TO commands_legacy`,
		`CREATE TABLE commands (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL UNIQUE,
			trace_id TEXT NOT NULL,
			server_id INTEGER NOT NULL REFERENCES servers(id),
			type TEXT NOT NULL,
			data TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'queued',
			error TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO commands
			(id, request_id, trace_id, server_id, type, data, status, error, attempts, created_at, updated_at)
			SELECT ` + strings.Join(values, ", ") + ` FROM commands_legacy`,
		`DROP TABLE commands_legacy`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate commands table: %w", err)
		}
	}
	return nil
}

func migrateServerMetrics(tx sqlTx) error {
	rows, err := tx.Query(`PRAGMA table_info(server_metrics)`)
	if err != nil {
		return fmt.Errorf("inspect server_metrics: %w", err)
	}
	cpuNotNull := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return fmt.Errorf("inspect server_metrics: %w", err)
		}
		if name == "cpu_percent" {
			cpuNotNull = notNull != 0
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !cpuNotNull {
		return nil
	}

	statements := []string{
		`ALTER TABLE server_metrics RENAME TO server_metrics_legacy`,
		`CREATE TABLE server_metrics (
			server_id INTEGER PRIMARY KEY REFERENCES servers(id),
			load1 REAL NOT NULL DEFAULT 0,
			load5 REAL NOT NULL DEFAULT 0,
			load15 REAL NOT NULL DEFAULT 0,
			cpu_percent REAL,
			mem_total INTEGER NOT NULL DEFAULT 0,
			mem_used INTEGER NOT NULL DEFAULT 0,
			disk_total INTEGER NOT NULL DEFAULT 0,
			disk_used INTEGER NOT NULL DEFAULT 0,
			network_interface TEXT NOT NULL DEFAULT '',
			network_tx_bytes INTEGER NOT NULL DEFAULT 0,
			network_rx_bytes INTEGER NOT NULL DEFAULT 0,
			network_tx_bps REAL,
			network_rx_bps REAL,
			uptime_seconds INTEGER NOT NULL DEFAULT 0,
			latency_ms REAL,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO server_metrics
			SELECT server_id, load1, load5, load15, cpu_percent, mem_total, mem_used,
				disk_total, disk_used, network_interface, network_tx_bytes, network_rx_bytes,
				network_tx_bps, network_rx_bps, uptime_seconds, latency_ms, updated_at
			FROM server_metrics_legacy`,
		`DROP TABLE server_metrics_legacy`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate server_metrics table: %w", err)
		}
	}
	return nil
}

func migrateCustomExchangeRates(tx sqlTx) error {
	// The latest row wins for databases that allowed several destinations for
	// the same source currency.
	if _, err := tx.Exec(`DELETE FROM custom_exchange_rates
		WHERE id NOT IN (SELECT MAX(id) FROM custom_exchange_rates GROUP BY source_currency)`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_custom_exchange_rates_source
		ON custom_exchange_rates(source_currency)`)
	return err
}

// migrateNodeRealityMinClientVer 为存量节点模板兜底注入 Reality minClientVer=0：
// xray 26.7.11+ 在 realitySettings 缺省时默认要求客户端版本 ≥ 26.3.27，会拒绝
// 版本声明较旧的客户端（mihomo/clash 等）；面板在 26.7 默认值引入前创建的模板
// 缺失该字段，须在升级后修复存量数据。幂等：已含 minClientVer 的模板原样保留。
func migrateNodeRealityMinClientVer(tx sqlTx) error {
	rows, err := tx.Query(`SELECT id, config_template FROM nodes`)
	if err != nil {
		return fmt.Errorf("query node templates: %w", err)
	}
	defer rows.Close()
	type nodeTemplate struct {
		id  int64
		raw string
	}
	var stale []nodeTemplate
	for rows.Next() {
		var nt nodeTemplate
		if err := rows.Scan(&nt.id, &nt.raw); err != nil {
			return fmt.Errorf("scan node template: %w", err)
		}
		fixed, err := normalizeNodeRealityMinClientVer([]byte(nt.raw))
		if err != nil || string(fixed) == nt.raw {
			continue
		}
		stale = append(stale, nodeTemplate{id: nt.id, raw: string(fixed)})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, nt := range stale {
		if _, err := tx.Exec(`UPDATE nodes SET config_template = ? WHERE id = ?`, nt.raw, nt.id); err != nil {
			return fmt.Errorf("update node %d template: %w", nt.id, err)
		}
	}
	return nil
}

// normalizeNodeRealityMinClientVer 在节点虚拟配置的 Reality 模板中注入 minClientVer=0
// （缺省时新 xray 默认 26.3.27 拒绝旧客户端）。无 realitySettings 或已显式声明的模板
// 原样返回（第二个返回值同输入时由调用方跳过更新）。
func normalizeNodeRealityMinClientVer(raw []byte) ([]byte, error) {
	var vc shared.VirtualConfig
	if err := json.Unmarshal(raw, &vc); err != nil {
		return nil, err
	}
	var tmpl map[string]any
	if err := json.Unmarshal(vc.Template, &tmpl); err != nil {
		return nil, err
	}
	ss, ok := tmpl["streamSettings"].(map[string]any)
	if !ok {
		return raw, nil
	}
	rs, ok := ss["realitySettings"].(map[string]any)
	if !ok {
		return raw, nil
	}
	if _, ok := rs["minClientVer"]; ok {
		return raw, nil
	}
	rs["minClientVer"] = "0"
	out, err := json.Marshal(tmpl)
	if err != nil {
		return nil, err
	}
	vc.Template = out
	return json.Marshal(vc)
}
