package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const legacySchema = `
CREATE TABLE servers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    alias TEXT NOT NULL,
    token TEXT NOT NULL UNIQUE,
    last_seen_at DATETIME,
    xray_version TEXT,
    config_drift INTEGER NOT NULL DEFAULT 0,
    agent_version TEXT,
    address TEXT NOT NULL DEFAULT '',
    learned_addr TEXT NOT NULL DEFAULT '',
    nic_addresses TEXT NOT NULL DEFAULT '',
    machine_type TEXT NOT NULL DEFAULT 'direct',
    allowed_ports TEXT NOT NULL DEFAULT '',
    tags TEXT NOT NULL DEFAULT '',
    country_code TEXT NOT NULL DEFAULT '',
    location TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    uuid TEXT NOT NULL UNIQUE,
    sub_token TEXT NOT NULL UNIQUE,
    expires_at INTEGER,
    expired INTEGER NOT NULL DEFAULT 0,
    disabled INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE nodes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    server_id INTEGER NOT NULL REFERENCES servers(id),
    protocol TEXT NOT NULL DEFAULT 'vless',
    port INTEGER,
    config_template TEXT NOT NULL,
    realized_config TEXT,
    status TEXT NOT NULL DEFAULT 'pending',
    error TEXT,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE commands (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id INTEGER NOT NULL REFERENCES servers(id),
    type TEXT NOT NULL,
    payload TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'queued',
    error TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE chains (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE server_metrics (
    server_id INTEGER PRIMARY KEY REFERENCES servers(id),
    load1 REAL NOT NULL DEFAULT 0,
    cpu_percent REAL NOT NULL DEFAULT 0,
    mem_total INTEGER NOT NULL DEFAULT 0,
    mem_used INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
PRAGMA user_version = 2;
`

func TestOpenMigratesLegacySchemaAndPreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO servers
		(alias, token, address, learned_addr) VALUES ('legacy', 'token', '203.0.113.10', '198.51.100.5')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commands
		(server_id, type, payload, status, attempts) VALUES (1, 'apply_node', '{"node":1}', 'acked', 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO server_metrics
		(server_id, load1, cpu_percent, mem_total, mem_used) VALUES (1, 0.5, 20, 1024, 512)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var requestID, traceID, data, status, addressMode string
	var attempts int
	if err := st.db.QueryRow(`SELECT request_id, trace_id, data, status, attempts FROM commands WHERE id = 1`).
		Scan(&requestID, &traceID, &data, &status, &attempts); err != nil {
		t.Fatal(err)
	}
	if requestID != "legacy-1" || traceID != "legacy-1" || data != `{"node":1}` || status != "acked" || attempts != 2 {
		t.Fatalf("migrated command = %q %q %q %q %d", requestID, traceID, data, status, attempts)
	}
	if err := st.db.QueryRow(`SELECT address_mode FROM servers WHERE id = 1`).Scan(&addressMode); err != nil {
		t.Fatal(err)
	}
	if addressMode != "manual" {
		t.Fatalf("address_mode = %q, want manual", addressMode)
	}
	assertColumns(t, st.db, "servers", "credential_epoch", "agent_settings_revision", "agent_settings_error", "agent_settings_reported_at", "address_mode", "sort_order")
	assertColumns(t, st.db, "server_metrics", "load5", "load15", "disk_total", "network_interface", "latency_ms")
	assertColumns(t, st.db, "server_metric_history", "latency_probe_active")
	assertColumns(t, st.db, "chains", "service_node_id", "published_revision_id", "desired_revision_id", "traffic_multiplier_milli", "deleted_at", "updated_at")
	assertColumns(t, st.db, "chain_traffic_daily", "revision_id", "timezone", "effective_up", "effective_down")
	assertColumns(t, st.db, "chain_revision_tasks", "phase", "action", "kind", "command_id", "attempts")
	assertColumns(t, st.db, "subscription_templates", "content_sha256", "last_attempt_at", "last_error")
	assertColumns(t, st.db, "subscription_template_rules", "template_sha256", "source_url", "content_sha256")
	assertColumns(t, st.db, "subscription_snapshots", "revision", "source_sha256", "generated_at", "warnings")
	assertColumns(t, st.db, "subscription_rule_files", "name", "format", "source_sha256", "content")
	assertColumns(t, st.db, "user_subscription_profiles", "assigned_suggested_categories")
	if err := st.SaveServerMetrics(context.Background(), 1, ServerMetrics{}, true); err != nil {
		t.Fatalf("write nullable metrics after migration: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// A second start must not repeat the data migration or duplicate rows.
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM commands`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("command count after second open = %d, want 1", count)
	}
}

// 存量库已是前一版本（21）时也必须补列；仅用 v2 旧库会掩盖漏升 schemaVersion。
func TestOpenMigratesV21SubscriptionRegionGroupsAndPreservesSnapshots(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v21.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "existing", "existing-uuid", "existing-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := st.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	profile.CategoriesJSON = `["private"]`
	profile.AssignedPortableTemplateID, profile.AssignForcedPortable = "existing-template", true
	if err := st.SaveUserSubscriptionProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishSubscriptionSnapshot(ctx, userID, "existing-source", "existing-sha", map[string]SubscriptionFile{
		"links": {Format: "links", ContentType: "text/plain", Content: []byte("existing-subscription")},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	// 还原本次功能前已存在的表与版本号，模拟线上 v0.1.12 数据库。
	if _, err := st.db.Exec(`ALTER TABLE user_subscription_profiles DROP COLUMN disable_region_groups; PRAGMA user_version = 21;`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	profile, err = st.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		t.Fatalf("v21 upgrade left subscription profile unreadable: %v", err)
	}
	if profile.DisableRegionGroups || profile.CategoriesJSON != `["private"]` || profile.AssignedPortableTemplateID != "existing-template" || !profile.AssignForcedPortable {
		t.Fatalf("migration changed existing subscription settings: %+v", profile)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version=%d, want %d", version, schemaVersion)
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "links")
	if err != nil {
		t.Fatal(err)
	}
	if file.Revision != 1 || string(file.Content) != "existing-subscription" {
		t.Fatalf("migration changed existing snapshot: %+v", file)
	}
	profile.DisableRegionGroups = true
	if err := st.SaveUserSubscriptionProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	profile, err = st.UserSubscriptionProfile(ctx, userID)
	if err != nil || !profile.DisableRegionGroups {
		t.Fatalf("second start lost region setting: %+v, err=%v", profile, err)
	}
}

func TestOpenRollsBackFailedMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE servers (id INTEGER PRIMARY KEY, alias TEXT NOT NULL, token TEXT NOT NULL UNIQUE);
		CREATE TABLE commands (id INTEGER PRIMARY KEY, server_id INTEGER NOT NULL, type TEXT NOT NULL);
		PRAGMA user_version = 2;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err := Open(path); err == nil {
		st.Close()
		t.Fatal("Open succeeded for an unmigratable commands table")
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("schema version after rollback = %d, want 2", version)
	}
	columns := columnNames(t, db, "servers")
	if columns["credential_epoch"] {
		t.Fatal("migration changes were not rolled back")
	}
}

func TestNormalizeNodeRealityMinClientVer(t *testing.T) {
	reality := `{"protocol":"vless","port":0,"template":{"tag":"node_1","port":443,` +
		`"protocol":"vless","streamSettings":{"network":"tcp","security":"reality",` +
		`"realitySettings":{"show":false,"dest":"dl.google.com:443","serverNames":["dl.google.com"],` +
		`"privateKey":"{{PRIVATE_KEY}}","shortIds":["0123abcd"]}}}}`
	fixed, err := normalizeNodeRealityMinClientVer([]byte(reality))
	if err != nil {
		t.Fatal(err)
	}
	var vc struct {
		Template struct {
			StreamSettings struct {
				RealitySettings map[string]any `json:"realitySettings"`
			} `json:"streamSettings"`
		} `json:"template"`
	}
	if err := json.Unmarshal(fixed, &vc); err != nil {
		t.Fatal(err)
	}
	if vc.Template.StreamSettings.RealitySettings["minClientVer"] != "0" {
		t.Fatalf("minClientVer 应被注入 0: %s", fixed)
	}
	if string(fixed) == reality {
		t.Fatal("缺 minClientVer 的模板应被改写")
	}

	// 已显式声明 → 原样保留。
	explicit := `{"protocol":"vless","template":{"streamSettings":{"security":"reality",` +
		`"realitySettings":{"minClientVer":"0"}}}}`
	if out, err := normalizeNodeRealityMinClientVer([]byte(explicit)); err != nil || string(out) != explicit {
		t.Fatalf("已声明 minClientVer 的模板不应被改写: %s %v", out, err)
	}

	// 非 reality 模板（无 realitySettings）→ 原样保留。
	plain := `{"protocol":"shadowsocks","template":{"port":8388}}`
	if out, err := normalizeNodeRealityMinClientVer([]byte(plain)); err != nil || string(out) != plain {
		t.Fatalf("非 reality 模板不应被改写: %s %v", out, err)
	}

	// 坏 JSON → 报错（交由调用方失败启动，避免静默吞损坏数据）。
	if _, err := normalizeNodeRealityMinClientVer([]byte(`not json`)); err == nil {
		t.Fatal("坏 JSON 应返回错误")
	}
}

func TestOpenMigratesNodeRealityMinClientVer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	serverID, err := st.CreateServer(context.Background(), ServerDraft{Alias: "legacy", Address: "203.0.113.10", BootstrapToken: "token", MachineType: MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	stale := `{"protocol":"vless","template":{"tag":"node_1","port":443,"protocol":"vless",` +
		`"streamSettings":{"network":"tcp","security":"reality",` +
		`"realitySettings":{"dest":"dl.google.com:443","serverNames":["dl.google.com"],` +
		`"privateKey":"{{PRIVATE_KEY}}","shortIds":["0123abcd"]}}}}`
	good := `{"protocol":"vless","template":{"streamSettings":{"security":"reality",` +
		`"realitySettings":{"minClientVer":"0","dest":"dl.google.com:443"}}}}`
	if _, err := st.InsertNode(context.Background(), "stale", serverID, "vless", nil, json.RawMessage(stale)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertNode(context.Background(), "good", serverID, "vless", nil, json.RawMessage(good)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启触发迁移：存量缺 minClientVer 的模板被修复，已修复的不动。
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.db.Query(`SELECT name, config_template FROM nodes ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var name, tmpl string
		if err := rows.Scan(&name, &tmpl); err != nil {
			t.Fatal(err)
		}
		got[name] = tmpl
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stale", "good"} {
		if !strings.Contains(got[name], `"minClientVer":"0"`) {
			t.Fatalf("节点 %s 模板应含 minClientVer=0: %s", name, got[name])
		}
	}
	if got["good"] != good {
		t.Fatalf("已修复模板不应被改写: %s", got["good"])
	}
	if !strings.Contains(got["stale"], `"shortIds":["0123abcd"]`) {
		t.Fatalf("修复不应丢失模板其他字段: %s", got["stale"])
	}
}

// TestMigrateLegacyPreservesSubToken 验证存量库迁移到 schemaVersion 12 后，
// 既有用户 sub_token 原样保留（订阅地址不变，用户硬约束）。
func TestMigrateLegacyPreservesSubToken(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	// 与 TestOpenMigratesLegacySchemaAndPreservesData 相同的 legacy 建表语句（users 含 sub_token）。
	if _, err := legacy.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL, uuid TEXT NOT NULL UNIQUE, sub_token TEXT NOT NULL UNIQUE,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO users (name, uuid, sub_token) VALUES ('a','ua','legacy-token-1')`); err != nil {
		t.Fatal(err)
	}
	_ = legacy.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	var version int
	if err := st.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var token string
	if err := st.db.QueryRowContext(ctx, `SELECT sub_token FROM users WHERE name='a'`).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if token != "legacy-token-1" {
		t.Fatalf("迁移后 sub_token = %q, want legacy-token-1", token)
	}
	// 迁移后 6 张分组新表全部存在。
	rows, err := st.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"link_groups", "link_group_chains", "link_group_external_subscriptions",
		"user_groups", "user_group_members", "user_group_links",
	} {
		if !tables[want] {
			t.Fatalf("迁移后缺少分组表 %s", want)
		}
	}
}

// TestOpenBackfillsAssignedSuggestedCategories 验证 v14 库的旧建议规则预设指派
// 迁移到 v15 时展开为分组列表，效果不变。
func TestOpenBackfillsAssignedSuggestedCategories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "suggested.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 v14 库：旧表带 assigned_suggested_preset 指派，无新列。
	if _, err := db.Exec(legacySchema + `
CREATE TABLE user_subscription_profiles (
    user_id INTEGER PRIMARY KEY,
    mode TEXT NOT NULL DEFAULT 'suggested',
    preset TEXT NOT NULL DEFAULT 'balanced',
    categories TEXT NOT NULL DEFAULT '[]',
    portable_template_id TEXT NOT NULL DEFAULT '',
    mihomo_template_id TEXT NOT NULL DEFAULT '',
    singbox_template_id TEXT NOT NULL DEFAULT '',
    quanx_template_id TEXT NOT NULL DEFAULT '',
    assigned_portable_template_id TEXT NOT NULL DEFAULT '',
    assigned_mihomo_template_id TEXT NOT NULL DEFAULT '',
    assigned_singbox_template_id TEXT NOT NULL DEFAULT '',
    assigned_quanx_template_id TEXT NOT NULL DEFAULT '',
    assigned_suggested_preset TEXT NOT NULL DEFAULT '',
    assign_forced_portable INTEGER NOT NULL DEFAULT 0,
    assign_forced_mihomo INTEGER NOT NULL DEFAULT 0,
    assign_forced_singbox INTEGER NOT NULL DEFAULT 0,
    assign_forced_quanx INTEGER NOT NULL DEFAULT 0,
    generation_status TEXT NOT NULL DEFAULT 'missing',
    generation_error TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO user_subscription_profiles (user_id, mode, preset, categories, assigned_suggested_preset, generation_status)
VALUES (1, 'suggested', 'balanced', '["ai"]', 'comprehensive', 'missing');
PRAGMA user_version = 14;`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var got string
	if err := st.db.QueryRow(`SELECT assigned_suggested_categories FROM user_subscription_profiles WHERE user_id = 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(got), &ids); err != nil {
		t.Fatal(err)
	}
	if len(ids) != len(presetCategorySets["comprehensive"]) {
		t.Fatalf("backfilled categories = %v", ids)
	}
	for _, want := range presetCategorySets["comprehensive"] {
		found := false
		for _, id := range ids {
			if id == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("backfilled categories missing %q: %v", want, ids)
		}
	}
}

// TestMigrateUserGroupMembersUnique 验证 v15 库的重复成员行在 v16 迁移时去重
// （每用户保留最小 user_group_id），并落地 user_id 唯一索引兜底。
func TestMigrateUserGroupMembersUnique(t *testing.T) {
	path := filepath.Join(t.TempDir(), "members.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_groups (id, name) VALUES (1, 'A'), (2, 'B')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_group_members (user_group_id, user_id)
		VALUES (2, 10), (1, 10), (1, 11)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 15`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	var version int
	if err := st.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_group_members WHERE user_id = 10`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("user 10 应只保留一行, count = %d", count)
	}
	var groupID int64
	if err := st.db.QueryRowContext(ctx, `SELECT user_group_id FROM user_group_members WHERE user_id = 10`).Scan(&groupID); err != nil {
		t.Fatal(err)
	}
	if groupID != 1 {
		t.Fatalf("user 10 应保留最小 user_group_id=1, got %d", groupID)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO user_group_members (user_group_id, user_id) VALUES (2, 11)`); err == nil {
		t.Fatal("唯一索引应拒绝同一用户加入第二个分组")
	}
}

// TestMigrateV18ServiceEndpointID 验证 chains.service_endpoint_id 列迁移（P4）：
// 存量库（v17）升级后列存在且存量行为 0（端到端现状）。
func TestMigrateV18ServiceEndpointID(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 17`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chains (name, status) VALUES ('legacy', 'active')`); err != nil {
		t.Fatal(err)
	}
	st := &Store{db: db}
	if err := initializeSchema(db); err != nil {
		t.Fatal(err)
	}
	_ = st
	var version, serviceEndpointID int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	if err := db.QueryRow(`SELECT service_endpoint_id FROM chains WHERE name='legacy'`).
		Scan(&serviceEndpointID); err != nil {
		t.Fatalf("迁移后列缺失或读失败: %v", err)
	}
	if serviceEndpointID != 0 {
		t.Fatalf("存量行应为 0: %d", serviceEndpointID)
	}
}

// TestMigrateV37ServerSortOrder 验证 v37 存量库升级到 v38 后补齐 servers.sort_order，
// 存量行按 id 回填且新建服务器自动追加在末尾。
func TestMigrateV37ServerSortOrder(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v37.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id1, err := st.CreateServer(ctx, ServerDraft{Alias: "srv-1", BootstrapToken: "tok-1", MachineType: MachineTypeDirect, CountryCode: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.CreateServer(ctx, ServerDraft{Alias: "srv-2", BootstrapToken: "tok-2", MachineType: MachineTypeDirect, CountryCode: "SG"})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := st.CreateServer(ctx, ServerDraft{Alias: "srv-3", BootstrapToken: "tok-3", MachineType: MachineTypeDirect, CountryCode: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE servers DROP COLUMN sort_order; PRAGMA user_version = 37;`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	assertColumns(t, st.db, "servers", "sort_order")

	servers, err := st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 3 || servers[0].ID != id1 || servers[1].ID != id2 || servers[2].ID != id3 {
		t.Fatalf("unexpected migrated server order: %+v", servers)
	}
	for _, srv := range servers {
		if srv.SortOrder != int(srv.ID) {
			t.Fatalf("server %d sort_order = %d, want %d", srv.ID, srv.SortOrder, srv.ID)
		}
	}

	id4, err := st.CreateServer(ctx, ServerDraft{Alias: "srv-4", BootstrapToken: "tok-4", MachineType: MachineTypeDirect, CountryCode: "DE"})
	if err != nil {
		t.Fatal(err)
	}
	servers, err = st.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 4 || servers[3].ID != id4 || servers[3].SortOrder != int(id3)+1 {
		t.Fatalf("newly created server after migration = %+v", servers)
	}
}

func assertColumns(t *testing.T, db *sql.DB, table string, expected ...string) {
	t.Helper()
	columns := columnNames(t, db, table)
	for _, name := range expected {
		if !columns[name] {
			t.Errorf("%s.%s is missing after migration", table, name)
		}
	}
}

func columnNames(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns[name] = true
	}
	return columns
}

// TestOpenMigratesV39PublishOutboxAndRollbackTable 覆盖 v39 → v40 存量库升级：
// publish_outbox / chain_revision_rollbacks 由 migrations.go 幂等建表（不在迁移前
// Schema 中，避免依赖新表的语句先于建表执行），旧数据保留，重复打开幂等。
func TestOpenMigratesV39PublishOutboxAndRollbackTable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v39.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(Schema, "publish_outbox") || strings.Contains(Schema, "chain_revision_rollbacks") {
		t.Fatal("v40 新表不得放入迁移前执行的 Schema")
	}
	if err := st.SetSetting(ctx, "upgrade_marker", "keep-me"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DROP TABLE publish_outbox; DROP TABLE chain_revision_rollbacks;
		ALTER TABLE chain_revision_tasks DROP COLUMN attempts; PRAGMA user_version = 39;`); err != nil {
		t.Fatalf("prepare v39 schema: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade v39 -> v40: %v", err)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 43 {
		t.Fatalf("schema version = %d (schemaVersion=%d), want 43", version, schemaVersion)
	}
	assertColumns(t, st.db, "publish_outbox",
		"event_key", "kind", "target_id", "payload", "status", "attempts",
		"available_at", "last_error", "created_at", "updated_at", "done_at")
	assertColumns(t, st.db, "chain_revision_rollbacks",
		"revision_id", "target_revision_id", "status", "reason",
		"dirty_pieces", "restored_pieces", "reset_pieces", "endpoint_id",
		"service_endpoint_id", "cleanup_endpoint_ids", "error", "updated_at")
	assertColumns(t, st.db, "chain_revision_tasks", "attempts")
	for _, index := range []string{
		"idx_publish_outbox_status_available",
		"idx_publish_outbox_kind_target",
		"idx_chain_revision_rollbacks_status",
	} {
		var count int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("index %s missing after v40 migration", index)
		}
	}
	if got, err := st.GetSetting(ctx, "upgrade_marker"); err != nil || got != "keep-me" {
		t.Fatalf("existing setting lost: %q, %v", got, err)
	}
	// 新表可正常写入与读取（验证迁移后的表结构可直接使用）。
	if err := st.EnqueuePublishOutbox(ctx, "test:event", OutboxKindChainPublished, 9, map[string]any{"ok": true}); err != nil {
		t.Fatalf("enqueue after migration: %v", err)
	}
	entries, err := st.PublishOutboxPending(ctx, 10)
	if err != nil || len(entries) != 1 || entries[0].TargetID != 9 {
		t.Fatalf("pending outbox after migration = %+v, %v", entries, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 二次打开（已是 v40）幂等，不丢 outbox 数据。
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	entries, err = st.PublishOutboxPending(ctx, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("second open lost outbox: %+v, %v", entries, err)
	}
}

// TestOpenMigratesV40SubscriptionContentAddressedStorage 覆盖 v40 → v41 存量库
// 升级：新增内容寻址表/列/索引由迁移补齐，与全新库 Schema 完全一致；升级前
// 已发布的内联 content 快照与 -pre 行无损可读，重复打开幂等。
func TestOpenMigratesV40SubscriptionContentAddressedStorage(t *testing.T) {
	ctx := context.Background()
	fresh, err := Open(filepath.Join(t.TempDir(), "fresh-v41.db"))
	if err != nil {
		t.Fatal(err)
	}
	freshSchema := captureSubscriptionStorageSchema(t, fresh.db)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "upgrade-v40.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.InsertUser(ctx, "legacy", "legacy-uuid", "legacy-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.db.Exec(`INSERT INTO subscription_snapshots
		(user_id, revision, source_label, source_sha256, warnings) VALUES (?, 1, 'legacy', 'legacy-sha', '')`, userID)
	if err != nil {
		t.Fatal(err)
	}
	snapshotID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_files (snapshot_id, format, content_type, content)
		VALUES (?, 'clash', 'text/yaml', ?)`, snapshotID, []byte("v40-clash")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_files (snapshot_id, format, content_type, content)
		VALUES (?, 'clash-pre', 'text/yaml', ?)`, snapshotID, []byte("v40-clash-pre")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_rule_files
		(snapshot_id, name, format, source_sha256, content_type, content)
		VALUES (?, 'legacy-rule', 'mihomo', 'legacy-rule-sha', 'text/yaml', ?)`,
		snapshotID, []byte("v40-rule")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO published_subscription_snapshots (user_id, snapshot_id) VALUES (?, ?)`,
		userID, snapshotID); err != nil {
		t.Fatal(err)
	}
	// 还原 v40 表结构：移除 v41 索引/新表/新列并回退 user_version。
	if _, err := st.db.Exec(`DROP INDEX IF EXISTS idx_subscription_files_content_sha;
		DROP INDEX IF EXISTS idx_subscription_rule_files_content_sha;
		DROP INDEX IF EXISTS idx_subscription_rule_artifact_cache_content_sha;
		DROP TABLE IF EXISTS subscription_content_blobs;
		DROP TABLE IF EXISTS subscription_rule_artifact_cache;
		ALTER TABLE subscription_snapshots DROP COLUMN base_url;
		ALTER TABLE subscription_files DROP COLUMN content_sha256;
		ALTER TABLE subscription_rule_files DROP COLUMN content_sha256;
		PRAGMA user_version = 40;`); err != nil {
		t.Fatalf("prepare v40 schema: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade v40 -> v41: %v", err)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 43 {
		t.Fatalf("schema version = %d (schemaVersion=%d), want 43", version, schemaVersion)
	}
	assertColumns(t, st.db, "subscription_snapshots", "base_url")
	assertColumns(t, st.db, "subscription_files", "content_sha256")
	assertColumns(t, st.db, "subscription_rule_files", "content_sha256")
	assertColumns(t, st.db, "subscription_content_blobs", "sha256", "content", "size_bytes", "created_at")
	assertColumns(t, st.db, "subscription_rule_artifact_cache",
		"source_sha256", "render_version", "format", "content_sha256", "content_type", "created_at")
	upgradedSchema := captureSubscriptionStorageSchema(t, st.db)
	if upgradedSchema != freshSchema {
		t.Fatalf("upgraded v41 schema differs from fresh v41 schema\nfresh:\n%s\nupgraded:\n%s", freshSchema, upgradedSchema)
	}
	for _, index := range []string{
		"idx_subscription_files_content_sha",
		"idx_subscription_rule_files_content_sha",
		"idx_subscription_rule_artifact_cache_content_sha",
	} {
		var count int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("index %s missing after v41 migration", index)
		}
	}
	// 升级前已发布的内联 content 行（正式文件、-pre 行、规则文件）无损可读。
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil || string(file.Content) != "v40-clash" {
		t.Fatalf("legacy inline file after upgrade = %q, err %v", file.Content, err)
	}
	pre, err := st.PublishedSubscriptionFile(ctx, userID, "clash-pre")
	if err != nil || string(pre.Content) != "v40-clash-pre" {
		t.Fatalf("legacy inline -pre after upgrade = %q, err %v", pre.Content, err)
	}
	rule, err := st.SubscriptionRuleFile(ctx, userID, "legacy-rule-sha", "mihomo", "legacy-rule")
	if err != nil || string(rule.Content) != "v40-rule" {
		t.Fatalf("legacy inline rule after upgrade = %q, err %v", rule.Content, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// 二次打开幂等且数据保留。
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	file, err = st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil || string(file.Content) != "v40-clash" {
		t.Fatalf("legacy inline file after reopen = %q, err %v", file.Content, err)
	}
}

// TestOpenMigratesV41OrchestrationTriggerConfig 覆盖 v41 → v42：
//   - 新增 chain_hop_graph_nodes.trigger_config 列，升级库与全新库 schema/索引一致；
//   - 清理 prev/next segment_timeout 触发器并级联清理孤儿备选节点；
//   - 若当前运行服务器被清掉或仅剩根且无触发器，则清空该跳图并记录提示；
//   - 同步清理 orchestration_templates.graph_json 的遗留触发器、边与孤儿备选。
func TestOpenMigratesV41OrchestrationTriggerConfig(t *testing.T) {
	ctx := context.Background()
	fresh, err := Open(filepath.Join(t.TempDir(), "fresh-v42.db"))
	if err != nil {
		t.Fatal(err)
	}
	freshSchema := captureOrchestrationGraphSchema(t, fresh.db)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "upgrade-v41.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createServer := func(alias, addr string) int64 {
		t.Helper()
		id, err := st.CreateServer(ctx, ServerDraft{
			Alias: alias, Address: addr, BootstrapToken: "tok-" + alias,
			MachineType: MachineTypeDirect, CountryCode: "JP",
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := createServer("A1", "203.0.113.1")
	a2 := createServer("A2", "203.0.113.2")
	a3 := createServer("A3", "203.0.113.3")
	m1 := createServer("M1", "203.0.113.4")
	m2 := createServer("M2", "203.0.113.5")
	c1 := createServer("C1", "203.0.113.6")
	c2 := createServer("C2", "203.0.113.7")
	c3 := createServer("C3", "203.0.113.8")
	g1, err := st.InsertChain(ctx, "legacy-g1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertChainHop(ctx, g1, 0, a1, HopRoleEntry, 0, 443, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertChainHop(ctx, g1, 1, m2, HopRoleExit, 0, 8443, ""); err != nil {
		t.Fatal(err)
	}
	g2, err := st.InsertChain(ctx, "legacy-g2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertChainHop(ctx, g2, 0, c1, HopRoleExit, 0, 8443, ""); err != nil {
		t.Fatal(err)
	}
	insertNode := func(tx sqlTx, chainID int64, seq int, kind string, serverID int64, subject, action string, root bool, ordinal int) int64 {
		t.Helper()
		var server any
		if serverID > 0 {
			server = serverID
		}
		var subjectArg, actionArg any
		if subject != "" {
			subjectArg = subject
		}
		if action != "" {
			actionArg = action
		}
		res, err := tx.Exec(`INSERT INTO chain_hop_graph_nodes
			(chain_id, seq, kind, server_id, address, listen_port, trigger_subject, trigger_action, priority, is_root, ordinal)
			VALUES (?, ?, ?, ?, '', 0, ?, ?, 0, ?, ?)`,
			chainID, seq, kind, server, subjectArg, actionArg, boolInt(root), ordinal)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertEdge := func(tx sqlTx, chainID int64, seq int, from, to int64) {
		t.Helper()
		if _, err := tx.Exec(`INSERT INTO chain_hop_graph_edges (chain_id, seq, from_node, to_node) VALUES (?, ?, ?, ?)`,
			chainID, seq, from, to); err != nil {
			t.Fatal(err)
		}
	}
	insertGraph := func(chainID int64, seq int) {
		t.Helper()
		if _, err := st.db.Exec(`INSERT INTO chain_hop_graphs (chain_id, seq, cooldown_sec) VALUES (?, ?, 300)`, chainID, seq); err != nil {
			t.Fatal(err)
		}
	}

	// 先保持 v42 建表，再插入 v41 形态数据（不含 trigger_config）。
	insertGraph(g1, 0)
	insertGraph(g1, 1)
	insertGraph(g2, 0)
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// g1 seq0：保留 ban_banned -> A2；移除 prev/segment_timeout -> A3 及孤儿 A3。
	nRoot := insertNode(tx, g1, 0, HopGraphKindServer, a1, "", "", true, 0)
	nBan := insertNode(tx, g1, 0, HopGraphKindTrigger, 0, TriggerSubjectSelf, TriggerActionBanBanned, false, 1)
	nA2 := insertNode(tx, g1, 0, HopGraphKindServer, a2, "", "", false, 2)
	nLegacyA := insertNode(tx, g1, 0, HopGraphKindTrigger, 0, "prev", "segment_timeout", false, 3)
	nA3 := insertNode(tx, g1, 0, HopGraphKindServer, a3, "", "", false, 4)
	insertEdge(tx, g1, 0, nRoot, nBan)
	insertEdge(tx, g1, 0, nBan, nA2)
	insertEdge(tx, g1, 0, nRoot, nLegacyA)
	insertEdge(tx, g1, 0, nLegacyA, nA3)

	// g1 seq1：当前运行服务器 M2 仅由 legacy 触发器指向；清理后当前服务器被移除 → 整图清空。
	nM1 := insertNode(tx, g1, 1, HopGraphKindServer, m1, "", "", true, 0)
	nLegacyM := insertNode(tx, g1, 1, HopGraphKindTrigger, 0, "next", "segment_timeout", false, 1)
	nM2 := insertNode(tx, g1, 1, HopGraphKindServer, m2, "", "", false, 2)
	insertEdge(tx, g1, 1, nM1, nLegacyM)
	insertEdge(tx, g1, 1, nLegacyM, nM2)

	// g2 seq0：仅剩根 C1 + legacy 触发器 + 孤儿 C2 → 清空。
	nC1 := insertNode(tx, g2, 0, HopGraphKindServer, c1, "", "", true, 0)
	nLegacyC := insertNode(tx, g2, 0, HopGraphKindTrigger, 0, "prev", "segment_timeout", false, 1)
	nC2 := insertNode(tx, g2, 0, HopGraphKindServer, c2, "", "", false, 2)
	insertEdge(tx, g2, 0, nC1, nLegacyC)
	insertEdge(tx, g2, 0, nLegacyC, nC2)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// 模板：保留 ban_banned -> C2；移除 next/segment_timeout -> C3 及孤儿 C3。
	tplGraph := OrchestrationGraph{
		Nodes: []OrchestrationNodeInput{
			{Kind: HopGraphKindServer, ServerID: c1, IsRoot: true},
			{Kind: HopGraphKindTrigger, Subject: TriggerSubjectSelf, Action: TriggerActionBanBanned},
			{Kind: HopGraphKindServer, ServerID: c2},
			{Kind: HopGraphKindTrigger, Subject: "next", Action: "segment_timeout"},
			{Kind: HopGraphKindServer, ServerID: c3},
		},
		Edges: []OrchestrationEdgeInput{{From: 0, To: 1}, {From: 1, To: 2}, {From: 0, To: 3}, {From: 3, To: 4}},
	}
	rawTpl, err := json.Marshal(tplGraph)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.db.Exec(`INSERT INTO orchestration_templates (name, revision, graph_json) VALUES (?, ?, ?)`,
		"legacy-tpl", 3, string(rawTpl))
	if err != nil {
		t.Fatal(err)
	}
	tplID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	// 还原 v41 表结构并回退版本号。
	if _, err := st.db.Exec(`ALTER TABLE chain_hop_graph_nodes DROP COLUMN trigger_config;
		PRAGMA user_version = 41;`); err != nil {
		t.Fatalf("prepare v41 schema: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade v41 -> v42: %v", err)
	}
	defer st.Close()
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || schemaVersion != 43 {
		t.Fatalf("schema version = %d (schemaVersion=%d), want 43", version, schemaVersion)
	}
	assertColumns(t, st.db, "chain_hop_graph_nodes", "trigger_config")
	upgradedSchema := captureOrchestrationGraphSchema(t, st.db)
	if upgradedSchema != freshSchema {
		t.Fatalf("upgraded v42 schema differs from fresh v42 schema\nfresh:\n%s\nupgraded:\n%s", freshSchema, upgradedSchema)
	}

	// g1 seq0：legacy 触发器与孤儿 A3 被清理，其余图保留，且新列默认 '{}'。
	g, err := st.ChainHopGraph(ctx, g1, 0)
	if err != nil || g == nil {
		t.Fatalf("graph g1/0 after migration: %+v, %v", g, err)
	}
	if len(g.Nodes) != 3 || len(g.Edges) != 2 {
		t.Fatalf("g1/0 should keep 3 nodes / 2 edges, got nodes=%+v edges=%+v", g.Nodes, g.Edges)
	}
	for _, node := range g.Nodes {
		if node.Action == "segment_timeout" || node.Subject == "prev" || node.Subject == "next" {
			t.Fatalf("legacy trigger left in g1/0: %+v", node)
		}
	}
	var configRaw string
	if err := st.db.QueryRow(`SELECT trigger_config FROM chain_hop_graph_nodes WHERE chain_id=? AND seq=0 LIMIT 1`, g1).Scan(&configRaw); err != nil || configRaw != "{}" {
		t.Fatalf("trigger_config default = %q, err %v", configRaw, err)
	}
	// g1 seq1：当前运行服务器被删 → 清空并记录提示；同链 seq0 保留但链上记录第 2 跳提示。
	if g, err := st.ChainHopGraph(ctx, g1, 1); err != nil || g != nil {
		t.Fatalf("g1/1 should be cleared, got %+v, %v", g, err)
	}
	msg, err := st.ChainOrchestrationError(ctx, g1)
	if err != nil || !strings.Contains(msg, "第 2 跳") || !strings.Contains(msg, "当前运行服务器") {
		t.Fatalf("g1 orchestration error = %q, err %v", msg, err)
	}

	// g2 seq0：仅剩根且无触发器 → 清空；错误提示仅属于 g2。
	if g, err := st.ChainHopGraph(ctx, g2, 0); err != nil || g != nil {
		t.Fatalf("g2/0 should be cleared, got %+v, %v", g, err)
	}
	msg, err = st.ChainOrchestrationError(ctx, g2)
	if err != nil || !strings.Contains(msg, "仅剩根") {
		t.Fatalf("g2 orchestration error = %q, err %v", msg, err)
	}

	// 模板清理：保留 root C1 + ban_banned + C2，移除 legacy 与孤儿 C3。
	tpl, err := st.OrchestrationTemplate(ctx, tplID)
	if err != nil {
		t.Fatal(err)
	}
	if tpl.Revision != 3 || len(tpl.Nodes) != 3 || len(tpl.Edges) != 2 {
		t.Fatalf("template after migration = %+v", tpl)
	}
	for _, node := range tpl.Nodes {
		if node.Action == "segment_timeout" || node.Subject == "prev" || node.Subject == "next" {
			t.Fatalf("legacy trigger left in template: %+v", node)
		}
		if node.Kind == HopGraphKindServer && node.ServerID == c3 {
			t.Fatalf("orphan template server C3 left: %+v", node)
		}
	}
}

func captureOrchestrationGraphSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	rows, err := db.Query(`PRAGMA table_info(chain_hop_graph_nodes)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "col %s %s notnull=%d default=%q pk=%d\n", name, typ, notNull, dflt.String, pk)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	indexRows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name IN ('chain_hop_graph_nodes','chain_hop_graph_edges','chain_hop_graphs') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer indexRows.Close()
	for indexRows.Next() {
		var name string
		if err := indexRows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		infoRows, err := db.Query(`PRAGMA index_info(` + name + `)`)
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for infoRows.Next() {
			var seqno, cid int
			var col string
			if err := infoRows.Scan(&seqno, &cid, &col); err != nil {
				infoRows.Close()
				t.Fatal(err)
			}
			cols = append(cols, col)
		}
		if err := infoRows.Err(); err != nil {
			infoRows.Close()
			t.Fatal(err)
		}
		infoRows.Close()
		fmt.Fprintf(&b, "index %s %s\n", name, strings.Join(cols, ","))
	}
	if err := indexRows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func captureSubscriptionStorageSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	tables := []string{
		"subscription_snapshots", "subscription_files", "subscription_rule_files",
		"subscription_content_blobs", "subscription_rule_artifact_cache",
	}
	var b strings.Builder
	for _, table := range tables {
		fmt.Fprintf(&b, "TABLE %s\n", table)
		rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var cid, notNull, pk int
			var name, typ string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "col %s %s notnull=%d default=%q pk=%d\n", name, typ, notNull, dflt.String, pk)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		indexRows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name=? AND name NOT LIKE 'sqlite_%' ORDER BY name`, table)
		if err != nil {
			t.Fatal(err)
		}
		var indexes []string
		for indexRows.Next() {
			var name string
			if err := indexRows.Scan(&name); err != nil {
				indexRows.Close()
				t.Fatal(err)
			}
			indexes = append(indexes, name)
		}
		if err := indexRows.Err(); err != nil {
			indexRows.Close()
			t.Fatal(err)
		}
		indexRows.Close()
		for _, name := range indexes {
			infoRows, err := db.Query(`PRAGMA index_info(` + name + `)`)
			if err != nil {
				t.Fatal(err)
			}
			var cols []string
			for infoRows.Next() {
				var seqno, cid int
				var col string
				if err := infoRows.Scan(&seqno, &cid, &col); err != nil {
					infoRows.Close()
					t.Fatal(err)
				}
				cols = append(cols, col)
			}
			if err := infoRows.Err(); err != nil {
				infoRows.Close()
				t.Fatal(err)
			}
			infoRows.Close()
			fmt.Fprintf(&b, "index %s %s\n", name, strings.Join(cols, ","))
		}
	}
	return b.String()
}
