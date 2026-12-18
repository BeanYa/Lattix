// Package store 提供 SQLite 存储（设计文档 §4）。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"

	_ "modernc.org/sqlite"
)

// Schema 数据模型（§4）。commands 表同时充当离线命令队列与操作日志；
// nodes.config_template 是面板侧虚拟配置，nodes.realized_config 是 Agent 上报的实际生效值。
const Schema = `
CREATE TABLE IF NOT EXISTS servers (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    alias        TEXT    NOT NULL,
    token        TEXT    NOT NULL UNIQUE, -- 长期凭证
    last_seen_at DATETIME,
    xray_version TEXT,
    config_drift INTEGER NOT NULL DEFAULT 0,
    agent_version TEXT,
    agent_capabilities TEXT NOT NULL DEFAULT '', -- 最近一次握手声明的能力（逗号分隔，如 device_credentials_v1）
    address      TEXT    NOT NULL DEFAULT '', -- 默认公网地址：管理员填写，留空按 agent 拨入 RemoteAddr 学习（§4/§9）
    addresses    TEXT    NOT NULL DEFAULT '', -- 公网地址列表 JSON 字符串数组（含默认地址；访问流学习 + NIC 上报合并，§9）
    address_mode TEXT    NOT NULL DEFAULT 'auto', -- auto|manual；自动地址可在每次 session.open 时重新学习
    learned_addr TEXT    NOT NULL DEFAULT '',
    nic_addresses TEXT   NOT NULL DEFAULT '', -- JSON 字符串数组
    machine_type TEXT    NOT NULL DEFAULT 'direct', -- direct|nat
    allowed_ports TEXT   NOT NULL DEFAULT '', -- JSON NAT 端口映射范围
    tags         TEXT    NOT NULL DEFAULT '', -- JSON 字符串数组；名称模板 {{TAG_n}} 的来源
    country_code TEXT    NOT NULL DEFAULT '', -- ISO 3166-1 alpha-2；名称模板国家/国旗来源
    location     TEXT    NOT NULL DEFAULT '', -- 管理员填写的城市/机房位置
    non_direct   INTEGER NOT NULL DEFAULT 0, -- 非直连（大陆不可直连）：Ban 告警巡检跳过该服务器
    kind         TEXT    NOT NULL DEFAULT 'managed', -- managed（被控服务器）| external（外部直链未托管节点）
    external_link TEXT  NOT NULL DEFAULT '', -- 外部直链原文（kind=external）
    external_config TEXT NOT NULL DEFAULT '', -- 解析后的外部出口规格 JSON（shared.ExternalExit，kind=external）
    panel_latency_ms INTEGER, -- 面板到外部节点的 TCP 延迟（毫秒；NULL = 未探测/超时）
    panel_probed_at DATETIME, -- 最近一次面板探测时间
    credential_epoch INTEGER NOT NULL DEFAULT 1,
    credential_committed INTEGER NOT NULL DEFAULT 0,
    credential_pending_token TEXT NOT NULL DEFAULT '',
    credential_exchange_id TEXT NOT NULL DEFAULT '',
    last_connected_at DATETIME,
    last_disconnected_at DATETIME,
    last_reconnected_at DATETIME,
    reconnect_count INTEGER NOT NULL DEFAULT 0,
    last_disconnect_reason TEXT NOT NULL DEFAULT '',
    agent_settings_revision INTEGER NOT NULL DEFAULT 0,
    agent_settings_error TEXT NOT NULL DEFAULT '',
    agent_settings_reported_at DATETIME,
    custom_settings TEXT    NOT NULL DEFAULT '', -- 服务器级覆盖（JSON：{revision, xray_version, ...}，字段级覆盖面板默认）
    server_settings_revision INTEGER NOT NULL DEFAULT 0, -- agent 上报的已应用 effective revision
    server_settings_error TEXT   NOT NULL DEFAULT '',    -- agent 应用错误信息（透出给列表状态）
    server_settings_reported_at DATETIME,                -- 最近一次上报时间
    sort_order   INTEGER NOT NULL DEFAULT 0, -- 服务器卡片显示顺序（升序；0 回退按 id 升序）
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS providers (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL COLLATE NOCASE UNIQUE,
    website_url TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS server_billing (
    server_id                 INTEGER PRIMARY KEY REFERENCES servers(id),
    enabled                   INTEGER NOT NULL DEFAULT 0,
    provider_id               INTEGER REFERENCES providers(id),
    amount_minor              INTEGER NOT NULL DEFAULT 0,
    currency                  TEXT NOT NULL DEFAULT 'CNY',
    service_started_on        TEXT NOT NULL DEFAULT '',
    interval_count            INTEGER NOT NULL DEFAULT 1,
    interval_unit             TEXT NOT NULL DEFAULT 'month',
    next_renewal_on           TEXT NOT NULL DEFAULT '',
    status                    TEXT NOT NULL DEFAULT 'disabled',
    assumed_valid_through     TEXT NOT NULL DEFAULT '',
    last_inspected_on         TEXT NOT NULL DEFAULT '',
    status_changed_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS server_traffic_plans (
    server_id          INTEGER PRIMARY KEY REFERENCES servers(id),
    quota_bytes        INTEGER,
    accounting_mode    TEXT NOT NULL DEFAULT 'outbound',
    reset_anchor_on    TEXT NOT NULL,
    reset_count        INTEGER NOT NULL DEFAULT 1,
    reset_unit         TEXT NOT NULL DEFAULT 'month',
    tracking_started_on TEXT NOT NULL,
    updated_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS server_network_usage_daily (
    server_id   INTEGER NOT NULL REFERENCES servers(id),
    usage_date  TEXT NOT NULL,
    tx_bytes    INTEGER NOT NULL DEFAULT 0,
    rx_bytes    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (server_id, usage_date)
);

CREATE TABLE IF NOT EXISTS exchange_rates (
    base_currency  TEXT NOT NULL,
    quote_currency TEXT NOT NULL,
    rate           TEXT NOT NULL,
    rate_date      TEXT NOT NULL,
    source         TEXT NOT NULL,
    fetched_at     DATETIME NOT NULL,
    PRIMARY KEY (base_currency, quote_currency)
);

CREATE TABLE IF NOT EXISTS custom_exchange_rates (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    source_currency TEXT NOT NULL,
    source_amount   TEXT NOT NULL,
    target_currency TEXT NOT NULL,
    target_amount   TEXT NOT NULL,
    enabled         INTEGER NOT NULL DEFAULT 0,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (source_currency, target_currency)
);

CREATE TABLE IF NOT EXISTS users (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL,
    uuid       TEXT    NOT NULL UNIQUE, -- 同一用户跨所有服务器使用同一 UUID（§7）
    sub_token  TEXT    NOT NULL UNIQUE,
    expires_at INTEGER,
    expired    INTEGER NOT NULL DEFAULT 0,
    disabled   INTEGER NOT NULL DEFAULT 0,
    effective_at INTEGER, -- 生效时刻（§9；NULL=创建即生效）
    started_at   INTEGER, -- 激活扇出标记（sweeper 越过生效时刻后置位；NULL=待激活）
    is_trial     INTEGER NOT NULL DEFAULT 0, -- 试用用户标记（面板徽标/语义提示）
    quota_exhausted INTEGER NOT NULL DEFAULT 0, -- 流量配额停权（§9；周期/手动重置后清位恢复）
    traffic_limit     INTEGER NOT NULL DEFAULT 0, -- 流量配额（字节），0=不限
    traffic_reset_day INTEGER NOT NULL DEFAULT 0, -- 每月重置日（day-of-month，0=创建日，1-31）
    sub_title         TEXT    NOT NULL DEFAULT '', -- 订阅落地页标题覆盖（空=用全局）
    sub_announcement  TEXT    NOT NULL DEFAULT '', -- 订阅公告覆盖（Markdown，空=用全局）
    plan_name         TEXT    NOT NULL DEFAULT '', -- 套餐名（subscription-userinfo plan_name，空=用全局）
    app_url           TEXT    NOT NULL DEFAULT '', -- 客户端跳转链接（subscription-userinfo app_url，空=用全局）
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS nodes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT    NOT NULL DEFAULT '',
    server_id       INTEGER NOT NULL REFERENCES servers(id),
    protocol        TEXT    NOT NULL DEFAULT 'vless',
    port            INTEGER, -- NULL = Agent 自动挑选空闲端口（§7）
    config_template TEXT    NOT NULL, -- JSON，面板侧虚拟配置
    realized_config TEXT,             -- JSON，Agent 上报的实际生效值
    status          TEXT    NOT NULL DEFAULT 'pending', -- pending → applying → active | failed（§6）
    error           TEXT,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS commands (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id  TEXT    NOT NULL UNIQUE,
    trace_id    TEXT    NOT NULL,
    server_id   INTEGER NOT NULL REFERENCES servers(id),
    type        TEXT    NOT NULL,
    data        TEXT    NOT NULL, -- JSON
    status      TEXT    NOT NULL DEFAULT 'queued', -- queued/sent/acked/failed
    error       TEXT    NOT NULL DEFAULT '',
    attempts    INTEGER NOT NULL DEFAULT 0,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- 终态命令按保留期清理（ping/测速命令占线上库 40% 体积，实测 10.9 万行 / 94MB）：
-- 该索引让 DeleteTerminalCommands 走 (status, created_at) 范围扫描而不是全表扫。
CREATE INDEX IF NOT EXISTS idx_commands_status_created ON commands(status, created_at);

-- 每台服务器仅保留最新一次原子测试任务与最终报告。进度是易失的，
-- 由 Panel 进程内存维护；generation 决定迟到结果是否可覆盖。
-- source 区分管理员手动测试与自动周体检；后者在面板侧另存摘要历史。
CREATE TABLE IF NOT EXISTS server_test_tasks (
    server_id       INTEGER PRIMARY KEY REFERENCES servers(id),
    task_id         TEXT    NOT NULL UNIQUE,
    generation      INTEGER NOT NULL,
    request_id      TEXT    NOT NULL UNIQUE,
    source          TEXT    NOT NULL DEFAULT 'manual', -- manual|inspection
    status          TEXT    NOT NULL DEFAULT 'queued',
    categories      TEXT    NOT NULL, -- JSON string array
    catalog_version TEXT    NOT NULL,
    catalog_hashes  TEXT    NOT NULL, -- JSON object
    result_json     TEXT,
    result_sha256   TEXT    NOT NULL DEFAULT '',
    error_code      TEXT    NOT NULL DEFAULT '',
    error_message   TEXT    NOT NULL DEFAULT '',
    agent_version   TEXT    NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    accepted_at     DATETIME,
    started_at      DATETIME,
    completed_at    DATETIME,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 服务器周体检的面板侧历史。每行对应一次自动体检（task_id 关联
-- server_test_tasks 的当前任务）；summary_json 为压缩后的摘要，完整报告
-- 仍只由 Agent/面板各保留最后一份。历史保留最近 26 次，供运行监控汇总。
CREATE TABLE IF NOT EXISTS server_inspection_runs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id     INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    task_id       TEXT    NOT NULL UNIQUE,
    status        TEXT    NOT NULL DEFAULT 'queued',
    summary_json  TEXT    NOT NULL DEFAULT '',
    error_code    TEXT    NOT NULL DEFAULT '',
    error_message TEXT    NOT NULL DEFAULT '',
    started_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at  DATETIME,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_server_inspection_runs_server_started
    ON server_inspection_runs(server_id, started_at DESC);

CREATE TABLE IF NOT EXISTS server_test_result_chunks (
    server_id   INTEGER NOT NULL REFERENCES servers(id),
    task_id     TEXT    NOT NULL,
    generation  INTEGER NOT NULL,
    chunk_index INTEGER NOT NULL,
    chunk_count INTEGER NOT NULL,
    manifest    TEXT,
    data        BLOB NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (server_id, task_id, generation, chunk_index)
);

CREATE TABLE IF NOT EXISTS rpc_idempotency (
    operator      TEXT NOT NULL,
    route         TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_hash  TEXT NOT NULL,
    response_json TEXT NOT NULL,
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (operator, route, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_rpc_idempotency_created_at ON rpc_idempotency(created_at);

-- 用户-节点关联（§16 逐节点用户分配，默认全关）：无关联即无访问权。
CREATE TABLE IF NOT EXISTS user_nodes (
    user_id INTEGER NOT NULL REFERENCES users(id),
    node_id INTEGER NOT NULL REFERENCES nodes(id),
    PRIMARY KEY (user_id, node_id)
);

-- Server-level managed listener. Chains with a compatible profile share one
-- row and one public port; port=0 means the Agent has not realized it yet.
CREATE TABLE IF NOT EXISTS shared_endpoints (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id       INTEGER NOT NULL REFERENCES servers(id),
    protocol        TEXT    NOT NULL DEFAULT 'vless',
    port            INTEGER NOT NULL DEFAULT 0,
    profile_hash    TEXT    NOT NULL,
    config_template TEXT    NOT NULL,
    realized_config TEXT,
    last_apply_result_id INTEGER NOT NULL DEFAULT 0,
    status          TEXT    NOT NULL DEFAULT 'pending',
    error           TEXT    NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_shared_endpoints_server_port
    ON shared_endpoints(server_id, port);
CREATE INDEX IF NOT EXISTS idx_shared_endpoints_server_profile
    ON shared_endpoints(server_id, profile_hash);

-- A real user can consume many chains concurrently. access_uuid is the
-- assignment credential installed on the shared entry endpoint.
CREATE TABLE IF NOT EXISTS user_chain_assignments (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id     INTEGER NOT NULL REFERENCES users(id),
    chain_id    INTEGER NOT NULL REFERENCES chains(id),
    access_uuid TEXT    NOT NULL UNIQUE,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (user_id, chain_id)
);

-- Subscription templates are cached independently from published user files.
-- Refreshing a GitHub source updates this table only; user snapshots remain immutable.
CREATE TABLE IF NOT EXISTS subscription_templates (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    kind            TEXT NOT NULL, -- portable|acl4ssr|mihomo|singbox|quanx
    origin          TEXT NOT NULL, -- local|github
    source_url      TEXT NOT NULL DEFAULT '',
    content         TEXT NOT NULL,
    content_sha256  TEXT NOT NULL,
    license         TEXT NOT NULL DEFAULT '',
    readonly        INTEGER NOT NULL DEFAULT 0,
    fetched_at      DATETIME,
    last_attempt_at DATETIME,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Remote rule sources referenced by a template are refreshed and committed with
-- the template cache. A failed refresh leaves the last complete cache usable.
CREATE TABLE IF NOT EXISTS subscription_template_rules (
    template_id     TEXT NOT NULL REFERENCES subscription_templates(id),
    template_sha256 TEXT NOT NULL,
    name            TEXT NOT NULL,
    source_url      TEXT NOT NULL,
    content         BLOB NOT NULL,
    content_sha256  TEXT NOT NULL,
    PRIMARY KEY (template_id, name)
);

CREATE TABLE IF NOT EXISTS user_subscription_profiles (
    user_id             INTEGER PRIMARY KEY REFERENCES users(id),
    mode                TEXT NOT NULL DEFAULT 'suggested', -- suggested|template
    preset              TEXT NOT NULL DEFAULT 'balanced',
    categories          TEXT NOT NULL DEFAULT '[]', -- JSON string array
    portable_template_id TEXT NOT NULL DEFAULT '',
    mihomo_template_id  TEXT NOT NULL DEFAULT '',
    singbox_template_id TEXT NOT NULL DEFAULT '',
    quanx_template_id   TEXT NOT NULL DEFAULT '',
    assigned_portable_template_id TEXT NOT NULL DEFAULT '',
    assigned_mihomo_template_id  TEXT NOT NULL DEFAULT '',
    assigned_singbox_template_id TEXT NOT NULL DEFAULT '',
    assigned_quanx_template_id   TEXT NOT NULL DEFAULT '',
    assigned_suggested_preset    TEXT NOT NULL DEFAULT '', -- 已废弃，保留兼容；新指派使用 assigned_suggested_categories
    assigned_suggested_categories TEXT NOT NULL DEFAULT '', -- 建议规则分组指派（JSON 数组，与模板指派互斥）
    disable_region_groups INTEGER NOT NULL DEFAULT 0,
    user_configured INTEGER NOT NULL DEFAULT 0, -- 用户已在订阅页自选模板配置（用户级，优先于非强制指派）
    assign_forced_portable INTEGER NOT NULL DEFAULT 0,
    assign_forced_mihomo  INTEGER NOT NULL DEFAULT 0,
    assign_forced_singbox INTEGER NOT NULL DEFAULT 0,
    assign_forced_quanx   INTEGER NOT NULL DEFAULT 0,
    generation_status   TEXT NOT NULL DEFAULT 'missing', -- missing|pending|ready|error
    generation_error    TEXT NOT NULL DEFAULT '',
    updated_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS user_subscription_visibility (
    user_id     INTEGER PRIMARY KEY REFERENCES users(id),
    hidden_ids  TEXT NOT NULL -- JSON array of stable subscription source IDs
);

CREATE TABLE IF NOT EXISTS subscription_publication_jobs (
    sequence       INTEGER PRIMARY KEY AUTOINCREMENT,
    id             TEXT NOT NULL UNIQUE,
    user_id        INTEGER NOT NULL REFERENCES users(id),
    kind           TEXT NOT NULL CHECK (kind IN ('visibility', 'template', 'template_reset')),
    status         TEXT NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    queued_behind  INTEGER NOT NULL,
    base_url       TEXT NOT NULL,
    payload        TEXT NOT NULL,
    error          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_subscription_publication_jobs_user
    ON subscription_publication_jobs(user_id, sequence);
CREATE INDEX IF NOT EXISTS idx_subscription_publication_jobs_pending
    ON subscription_publication_jobs(user_id, sequence) WHERE status IN ('queued', 'running');

-- Every generation creates a complete immutable set of files. A single pointer
-- switch publishes all formats atomically.
CREATE TABLE IF NOT EXISTS subscription_snapshots (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id       INTEGER NOT NULL REFERENCES users(id),
    revision      INTEGER NOT NULL,
    source_label  TEXT NOT NULL,
    source_sha256 TEXT NOT NULL,
    warnings      TEXT NOT NULL DEFAULT '',
    generated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    base_url      TEXT NOT NULL DEFAULT '',
    UNIQUE (user_id, revision)
);

-- Content-addressed blob store（v41）：同一内容（SHA-256）只存一份，订阅文件与
-- 规则产物行通过 content_sha256 引用；content_sha256='' 的旧行仍读取内联 content。
CREATE TABLE IF NOT EXISTS subscription_content_blobs (
    sha256     TEXT PRIMARY KEY,
    content    BLOB NOT NULL,
    size_bytes INTEGER NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS subscription_files (
    snapshot_id  INTEGER NOT NULL REFERENCES subscription_snapshots(id),
    format       TEXT NOT NULL,
    content_type TEXT NOT NULL,
    content      BLOB NOT NULL,
    content_sha256 TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (snapshot_id, format)
);

-- Client-native rule artifacts are immutable members of the same snapshot as
-- the generated subscription files.
CREATE TABLE IF NOT EXISTS subscription_rule_files (
    snapshot_id  INTEGER NOT NULL REFERENCES subscription_snapshots(id),
    name         TEXT NOT NULL,
    format       TEXT NOT NULL, -- mihomo|singbox|quanx
    source_sha256 TEXT NOT NULL,
    content_type TEXT NOT NULL,
    content      BLOB NOT NULL,
    content_sha256 TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (snapshot_id, name, format)
);

-- 规则产物编译结果按输入内容摘要缓存（v41）：source_sha256 → 各格式产物 blob，
-- 新进程/新 Server 可直接从 DB 恢复，避免重复解析与渲染大规则集。
CREATE TABLE IF NOT EXISTS subscription_rule_artifact_cache (
    source_sha256  TEXT NOT NULL,
    render_version TEXT NOT NULL DEFAULT '',
    format         TEXT NOT NULL,
    content_sha256 TEXT NOT NULL,
    content_type   TEXT NOT NULL,
    created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (source_sha256, render_version, format)
);

CREATE TABLE IF NOT EXISTS published_subscription_snapshots (
    user_id     INTEGER PRIMARY KEY REFERENCES users(id),
    snapshot_id INTEGER NOT NULL REFERENCES subscription_snapshots(id),
    published_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_subscription_snapshots_user
    ON subscription_snapshots(user_id, revision DESC);

-- 设备专属订阅（事项 26）：每台设备有稳定公开 ID、独立密钥与独立订阅令牌。
-- 设备凭据按 (设备密钥, 资源范围) 确定性派生，节点/共享端点仅下发派生凭据；
-- 撤销采用软删除（revoked_at），保留归属以准确记账并防止撤销身份被恢复。
CREATE TABLE IF NOT EXISTS user_devices (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id           INTEGER NOT NULL REFERENCES users(id),
    public_id         TEXT    NOT NULL UNIQUE,
    name              TEXT    NOT NULL,
    secret            TEXT    NOT NULL,
    sub_token         TEXT    NOT NULL UNIQUE,
    generation_status TEXT    NOT NULL DEFAULT 'pending', -- pending|ready|error
    generation_error  TEXT    NOT NULL DEFAULT '',
    sync_error        TEXT    NOT NULL DEFAULT '',        -- 设备凭据下发失败原因（非敏感，可重试/重连补偿）
    created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    revoked_at        DATETIME
);
CREATE INDEX IF NOT EXISTS idx_user_devices_user ON user_devices(user_id, id);

-- 设备专属订阅快照：与用户订阅完全隔离（独立发布指针、文件与规则表），
-- 复用内容寻址 blob 存储以去重，但仍按设备独立缓存/ETag 与清理。
CREATE TABLE IF NOT EXISTS device_subscription_snapshots (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id     INTEGER NOT NULL REFERENCES user_devices(id),
    revision      INTEGER NOT NULL,
    source_label  TEXT NOT NULL,
    source_sha256 TEXT NOT NULL,
    warnings      TEXT NOT NULL DEFAULT '',
    generated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    base_url      TEXT NOT NULL DEFAULT '',
    UNIQUE (device_id, revision)
);
CREATE TABLE IF NOT EXISTS device_subscription_files (
    snapshot_id  INTEGER NOT NULL REFERENCES device_subscription_snapshots(id),
    format       TEXT NOT NULL,
    content_type TEXT NOT NULL,
    content      BLOB NOT NULL,
    content_sha256 TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (snapshot_id, format)
);
CREATE TABLE IF NOT EXISTS device_subscription_rule_files (
    snapshot_id  INTEGER NOT NULL REFERENCES device_subscription_snapshots(id),
    name         TEXT NOT NULL,
    format       TEXT NOT NULL,
    source_sha256 TEXT NOT NULL,
    content_type TEXT NOT NULL,
    content      BLOB NOT NULL,
    content_sha256 TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (snapshot_id, name, format)
);
CREATE TABLE IF NOT EXISTS published_device_subscription_snapshots (
    device_id   INTEGER PRIMARY KEY REFERENCES user_devices(id),
    snapshot_id INTEGER NOT NULL REFERENCES device_subscription_snapshots(id),
    published_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_device_subscription_snapshots_device
    ON device_subscription_snapshots(device_id, revision DESC);

-- 权威同步代际（事项 26 复核）：节点/共享端点的全量期望状态带单调 generation，
-- Agent 拒绝旧代际/同代不同摘要，防止旧排队同步覆盖新撤销。按 (server_id, scope)
-- 原子自增；scope 形如 node:<id> / endpoint:<id>。
CREATE TABLE IF NOT EXISTS sync_generations (
    server_id  INTEGER NOT NULL,
    scope      TEXT    NOT NULL,
    generation INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (server_id, scope)
);

-- 主机遥测（§13）：每服务器一行，最新值。
CREATE TABLE IF NOT EXISTS server_metrics (
    server_id          INTEGER PRIMARY KEY REFERENCES servers(id),
    load1              REAL    NOT NULL DEFAULT 0,
    load5              REAL    NOT NULL DEFAULT 0,
    load15             REAL    NOT NULL DEFAULT 0,
    cpu_percent        REAL,
    mem_total          INTEGER NOT NULL DEFAULT 0,
    mem_used           INTEGER NOT NULL DEFAULT 0,
    disk_total         INTEGER NOT NULL DEFAULT 0,
    disk_used          INTEGER NOT NULL DEFAULT 0,
    network_interface  TEXT    NOT NULL DEFAULT '',
    network_tx_bytes   INTEGER NOT NULL DEFAULT 0,
    network_rx_bytes   INTEGER NOT NULL DEFAULT 0,
    network_tx_bps     REAL,
    network_rx_bps     REAL,
    uptime_seconds     INTEGER NOT NULL DEFAULT 0,
    latency_ms         REAL,
    updated_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS server_metric_history (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id          INTEGER NOT NULL REFERENCES servers(id),
    load1              REAL    NOT NULL DEFAULT 0,
    load5              REAL    NOT NULL DEFAULT 0,
    load15             REAL    NOT NULL DEFAULT 0,
    cpu_percent        REAL,
    mem_total          INTEGER NOT NULL DEFAULT 0,
    mem_used           INTEGER NOT NULL DEFAULT 0,
    disk_total         INTEGER NOT NULL DEFAULT 0,
    disk_used          INTEGER NOT NULL DEFAULT 0,
    network_interface  TEXT    NOT NULL DEFAULT '',
    network_tx_bytes   INTEGER NOT NULL DEFAULT 0,
    network_rx_bytes   INTEGER NOT NULL DEFAULT 0,
    network_tx_bps     REAL,
    network_rx_bps     REAL,
    uptime_seconds     INTEGER NOT NULL DEFAULT 0,
    latency_ms         REAL,
    latency_probe_active INTEGER NOT NULL DEFAULT 1,
    sampled_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_server_metric_history_server_sampled
    ON server_metric_history(server_id, sampled_at);

-- 面板设置（§10 设置页）：key/value，DB 中的值优先于启动参数。
CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- 流量累计（§13 仅统计）：节点维度（user_uuid=''）与用户维度（node_id=0）。
-- period_start 标记当期起始（ISO8601），sweeper 周期重置时归档到 traffic_history 后清零。
CREATE TABLE IF NOT EXISTS traffic (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id      INTEGER NOT NULL DEFAULT 0,
    user_uuid    TEXT    NOT NULL DEFAULT '',
    up           INTEGER NOT NULL DEFAULT 0,
    down         INTEGER NOT NULL DEFAULT 0,
    period_start TEXT    NOT NULL DEFAULT '',
    updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (node_id, user_uuid)
);

-- 流量历史归档（审计用）：sweeper 重置时从 traffic 表归档。
CREATE TABLE IF NOT EXISTS traffic_history (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id      INTEGER NOT NULL,
    user_uuid    TEXT    NOT NULL,
    up           INTEGER NOT NULL DEFAULT 0,
    down         INTEGER NOT NULL DEFAULT 0,
    period_start TEXT    NOT NULL,
    period_end   TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_traffic_history_user
    ON traffic_history(user_uuid, period_start);

CREATE TABLE IF NOT EXISTS chains (
    id                       INTEGER PRIMARY KEY AUTOINCREMENT,
    name                     TEXT    NOT NULL DEFAULT '',
    service_node_id          INTEGER NOT NULL DEFAULT 0,
    endpoint_id              INTEGER NOT NULL DEFAULT 0,
    service_endpoint_id      INTEGER NOT NULL DEFAULT 0, -- hy2 出口侧共享监听（P4，0=无出口侧共享监听）
    service_uuid             TEXT    NOT NULL DEFAULT '',
    published_revision_id    INTEGER NOT NULL DEFAULT 0,
    desired_revision_id      INTEGER NOT NULL DEFAULT 0,
    traffic_multiplier_milli INTEGER NOT NULL DEFAULT 1000,
    status                   TEXT    NOT NULL DEFAULT 'pending',
    error                    TEXT    NOT NULL DEFAULT '',
    deleted_at               DATETIME,
    created_at               DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at               DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS endpoint_traffic_totals (
    endpoint_id INTEGER PRIMARY KEY REFERENCES shared_endpoints(id),
    up          INTEGER NOT NULL DEFAULT 0,
    down        INTEGER NOT NULL DEFAULT 0,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS chain_hops (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id           INTEGER NOT NULL REFERENCES chains(id),
    seq                INTEGER NOT NULL,
    server_id          INTEGER NOT NULL REFERENCES servers(id),
    role               TEXT    NOT NULL,
    node_id            INTEGER NOT NULL DEFAULT 0,
    status             TEXT    NOT NULL DEFAULT 'pending',
    error              TEXT    NOT NULL DEFAULT '',
    forward_port       INTEGER NOT NULL DEFAULT 0,
    address            TEXT    NOT NULL DEFAULT '', -- 本跳所选公网地址（空 = 跟随服务器默认地址；引用语义，消费时实时校验回退）
    portal_port        INTEGER NOT NULL DEFAULT 0,
    portal_public_key  TEXT    NOT NULL DEFAULT '',
    portal_server_name TEXT    NOT NULL DEFAULT '',
    tunnel_uuid        TEXT    NOT NULL DEFAULT '',
    created_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS traffic_cursors (
    server_id    INTEGER NOT NULL REFERENCES servers(id),
    counter_key  TEXT    NOT NULL,
    instance_id  TEXT    NOT NULL,
    up           INTEGER NOT NULL DEFAULT 0,
    down         INTEGER NOT NULL DEFAULT 0,
    updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (server_id, counter_key)
);

CREATE TABLE IF NOT EXISTS chain_traffic_totals (
    chain_id        INTEGER NOT NULL REFERENCES chains(id),
    hop_id          INTEGER NOT NULL DEFAULT 0,
    raw_up          INTEGER NOT NULL DEFAULT 0,
    raw_down        INTEGER NOT NULL DEFAULT 0,
    effective_up    INTEGER NOT NULL DEFAULT 0,
    effective_down  INTEGER NOT NULL DEFAULT 0,
    remainder_up    INTEGER NOT NULL DEFAULT 0,
    remainder_down  INTEGER NOT NULL DEFAULT 0,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (chain_id, hop_id)
);

CREATE TABLE IF NOT EXISTS chain_traffic_baselines (
    chain_id       INTEGER NOT NULL REFERENCES chains(id),
    hop_id         INTEGER NOT NULL DEFAULT 0,
    raw_up         INTEGER NOT NULL DEFAULT 0,
    raw_down       INTEGER NOT NULL DEFAULT 0,
    effective_up   INTEGER NOT NULL DEFAULT 0,
    effective_down INTEGER NOT NULL DEFAULT 0,
    reset_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (chain_id, hop_id)
);

CREATE TABLE IF NOT EXISTS chain_traffic_daily (
    chain_id       INTEGER NOT NULL REFERENCES chains(id),
    hop_id         INTEGER NOT NULL DEFAULT 0,
    revision_id    INTEGER NOT NULL DEFAULT 0,
    usage_date     TEXT    NOT NULL,
    timezone       TEXT    NOT NULL,
    raw_up         INTEGER NOT NULL DEFAULT 0,
    raw_down       INTEGER NOT NULL DEFAULT 0,
    effective_up   INTEGER NOT NULL DEFAULT 0,
    effective_down INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chain_id, hop_id, revision_id, usage_date, timezone)
);

CREATE TABLE IF NOT EXISTS chain_multiplier_events (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id         INTEGER NOT NULL REFERENCES chains(id),
    multiplier_milli INTEGER NOT NULL,
    effective_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 服务器间延迟最新值（§链路统计）：有向对 from→to + 探测来源（tcp 复用链路监听端口，
-- port 为该端口；icmp 的 port=0）。latency_ms 为 NULL 表示已接受但失败/超时的
-- 连通性参考样本（同 server latency_ms 约定）。数据由各 Agent 按面板下发的
-- latency.probe 轮次并行测速上报（5 分钟一轮，链路发布后立即触发）。
CREATE TABLE IF NOT EXISTS server_latency_probes (
    from_server INTEGER NOT NULL REFERENCES servers(id),
    to_server   INTEGER NOT NULL REFERENCES servers(id),
    kind        TEXT    NOT NULL,
    port        INTEGER NOT NULL DEFAULT 0,
    latency_ms  REAL,
    measured_at DATETIME NOT NULL,
    PRIMARY KEY (from_server, to_server, kind, port)
);

-- 服务器间延迟历史（24 小时保留，供趋势与排查；每小时后台清理）。
CREATE TABLE IF NOT EXISTS server_latency_history (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    from_server INTEGER NOT NULL,
    to_server   INTEGER NOT NULL,
    kind        TEXT    NOT NULL,
    port        INTEGER NOT NULL DEFAULT 0,
    latency_ms  REAL,
    measured_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_server_latency_history_time ON server_latency_history (measured_at);

-- 三网目录测速最新值（§三网测速）：from_server → 目录目标 key（省市+运营商，
-- 形如 catalog:广东:*:telecom）。latency_ms 为 NULL 表示已接受但失败/超时的
-- 样本（与 server_latency_probes 的连通性参考约定一致）。目标由面板按测速省市
-- 设置从 cdn_node_catalog 推导，随 latency.probe 轮次统一下发。
CREATE TABLE IF NOT EXISTS server_catalog_probes (
    from_server INTEGER NOT NULL REFERENCES servers(id),
    target_key  TEXT    NOT NULL,
    kind        TEXT    NOT NULL,
    latency_ms  REAL,
    measured_at DATETIME NOT NULL,
    PRIMARY KEY (from_server, target_key, kind)
);

-- 三网目录测速历史（与服务器间延迟同窗口保留，供丢包率统计与排查；每小时后台清理）。
CREATE TABLE IF NOT EXISTS server_catalog_probe_history (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    from_server INTEGER NOT NULL,
    target_key  TEXT    NOT NULL,
    kind        TEXT    NOT NULL,
    latency_ms  REAL,
    measured_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_server_catalog_probe_history_time ON server_catalog_probe_history (measured_at);

-- 服务器 Ban 观察状态（§告警分类 Ban告警）：ban-watch 巡检按三网目录测速逐轮评估，
-- 连续全丢包轮次达到 5 轮进入 suspected（疑似被 Ban），10 轮进入 banned（已被 Ban）；
-- banned 后每半小时确认一次，确认在线进入 recovering，下一轮评估在线即取消告警归 normal。
-- 状态机归 panel 维护，此处仅持久化当前快照。
CREATE TABLE IF NOT EXISTS server_ban_watch (
    server_id         INTEGER PRIMARY KEY REFERENCES servers(id),
    loss_streak       INTEGER NOT NULL DEFAULT 0,
    state             TEXT    NOT NULL DEFAULT 'normal', -- normal|suspected|banned|recovering
    streak_started_at DATETIME,
    suspected_at      DATETIME,
    banned_at         DATETIME,
    last_confirm_at   DATETIME,
    updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 流量统计明细桶（分钟级）与日汇总：多维度（user/node/endpoint/chain_hop）原始字节，
-- 不乘链路倍率（计费口径归 chain_traffic_daily）；写入挂在 ApplyTrafficSnapshot 遥测入口。
CREATE TABLE IF NOT EXISTS traffic_stats_bucket (
    server_id INTEGER NOT NULL REFERENCES servers(id),
    dim_type  TEXT    NOT NULL,
    dim_id    TEXT    NOT NULL,
    bucket_ts INTEGER NOT NULL,          -- 分钟对齐 Unix 秒
    up        INTEGER NOT NULL DEFAULT 0,
    down      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (server_id, dim_type, dim_id, bucket_ts)
);
CREATE INDEX IF NOT EXISTS idx_traffic_stats_bucket_ts ON traffic_stats_bucket(bucket_ts);
CREATE INDEX IF NOT EXISTS idx_traffic_stats_bucket_dim ON traffic_stats_bucket(dim_type, dim_id, bucket_ts);
-- 全网口径（只有 dim_type 过滤、没有 dim_id）的窗口聚合：概览页"昨日同进度"与
-- "上月尾部"扫描的是该维度全部行，旧索引会退化成按维度全扫（实测 13 天窗口 59ms）。
-- 覆盖索引把 up/down 带进索引，实测 59ms → 3.7ms（+23MB）。
CREATE INDEX IF NOT EXISTS idx_traffic_stats_bucket_fleet
    ON traffic_stats_bucket(dim_type, bucket_ts, up, down);
CREATE TABLE IF NOT EXISTS traffic_stats_daily (
    server_id  INTEGER NOT NULL REFERENCES servers(id),
    dim_type   TEXT    NOT NULL,
    dim_id     TEXT    NOT NULL,
    usage_date TEXT    NOT NULL,         -- SettingTrafficTimezone 本地日期 YYYY-MM-DD
    up         INTEGER NOT NULL DEFAULT 0,
    down       INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (server_id, dim_type, dim_id, usage_date)
);
CREATE INDEX IF NOT EXISTS idx_traffic_stats_daily_dim_date ON traffic_stats_daily(dim_type, dim_id, usage_date);

CREATE TABLE IF NOT EXISTS chain_revisions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id      INTEGER NOT NULL REFERENCES chains(id),
    revision_no   INTEGER NOT NULL,
    status        TEXT    NOT NULL DEFAULT 'applying',
    forced        INTEGER NOT NULL DEFAULT 0,
    snapshot      TEXT    NOT NULL,
    error         TEXT    NOT NULL DEFAULT '',
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    published_at  DATETIME,
    UNIQUE (chain_id, revision_no)
);

CREATE TABLE IF NOT EXISTS chain_revision_tasks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    revision_id INTEGER NOT NULL REFERENCES chain_revisions(id),
    task_key    TEXT    NOT NULL,
    phase       TEXT    NOT NULL,
    action      TEXT    NOT NULL,
    kind        TEXT    NOT NULL,
    hop_id      INTEGER NOT NULL DEFAULT 0,
    server_id   INTEGER NOT NULL DEFAULT 0,
    status      TEXT    NOT NULL DEFAULT 'pending',
    command_id  INTEGER NOT NULL DEFAULT 0,
    attempts    INTEGER NOT NULL DEFAULT 0,
    error       TEXT    NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (revision_id, task_key)
);

CREATE TABLE IF NOT EXISTS chain_hop_identities (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id    INTEGER NOT NULL REFERENCES chains(id),
    server_id   INTEGER NOT NULL,
    archived_at DATETIME,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 外部订阅（第三方机场等导入；下一版本关联用户订阅）
CREATE TABLE IF NOT EXISTS external_subscriptions (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    name                  TEXT NOT NULL,
    url                   TEXT NOT NULL UNIQUE,
    user_agent            TEXT NOT NULL DEFAULT '',
    skip_cert_verify      INTEGER NOT NULL DEFAULT 0,
    auto_update           INTEGER NOT NULL DEFAULT 1,
    update_interval_hours INTEGER NOT NULL DEFAULT 24,
    format                TEXT NOT NULL DEFAULT '',
    node_count            INTEGER NOT NULL DEFAULT 0,
    upload                INTEGER NOT NULL DEFAULT 0,
    download              INTEGER NOT NULL DEFAULT 0,
    total                 INTEGER NOT NULL DEFAULT 0,
    expire                INTEGER,
    last_sync_at          DATETIME,
    last_attempt_at       DATETIME,
    last_error            TEXT NOT NULL DEFAULT '',
    created_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS external_chains (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    subscription_id INTEGER NOT NULL REFERENCES external_subscriptions(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    protocol        TEXT NOT NULL,
    server          TEXT NOT NULL DEFAULT '',
    port            INTEGER NOT NULL DEFAULT 0,
    config          TEXT NOT NULL,
    config_sha256   TEXT NOT NULL,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_external_chains_subscription
    ON external_chains(subscription_id);

-- 用户引入外部订阅（叠加 stack / 并入 merge / 附加 nodes）；删除订阅或用户时级联清理。
CREATE TABLE IF NOT EXISTS user_external_subscriptions (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id         INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    subscription_id INTEGER NOT NULL REFERENCES external_subscriptions(id) ON DELETE CASCADE,
    mode            TEXT NOT NULL DEFAULT 'stack',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, subscription_id)
);

CREATE TABLE IF NOT EXISTS link_groups (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS link_group_chains (
    group_id   INTEGER NOT NULL REFERENCES link_groups(id) ON DELETE CASCADE,
    chain_id   INTEGER NOT NULL,
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (group_id, chain_id)
);
CREATE TABLE IF NOT EXISTS link_group_external_subscriptions (
    group_id        INTEGER NOT NULL REFERENCES link_groups(id) ON DELETE CASCADE,
    subscription_id INTEGER NOT NULL REFERENCES external_subscriptions(id) ON DELETE CASCADE,
    mode            TEXT NOT NULL DEFAULT 'stack',
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (group_id, subscription_id)
);
CREATE TABLE IF NOT EXISTS user_groups (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS user_group_members (
    user_group_id INTEGER NOT NULL REFERENCES user_groups(id) ON DELETE CASCADE,
    user_id       INTEGER NOT NULL,
    created_at    TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (user_group_id, user_id)
);
CREATE TABLE IF NOT EXISTS user_group_links (
    user_group_id INTEGER NOT NULL REFERENCES user_groups(id) ON DELETE CASCADE,
    link_group_id INTEGER NOT NULL REFERENCES link_groups(id) ON DELETE CASCADE,
    created_at    TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (user_group_id, link_group_id)
);
CREATE INDEX IF NOT EXISTS idx_user_group_members_user
    ON user_group_members(user_id);

-- 有向服务器对连通性观察状态（段间 TCP/ICMP 连续超时状态机快照）
CREATE TABLE IF NOT EXISTS server_pair_watch (
    from_server INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    to_server   INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    loss_streak INTEGER NOT NULL DEFAULT 0,
    state       TEXT    NOT NULL DEFAULT 'normal', -- normal|unreachable
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (from_server, to_server)
);

-- 自动编排故障切换事件审计记录
CREATE TABLE IF NOT EXISTS chain_failover_events (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id       INTEGER NOT NULL REFERENCES chains(id) ON DELETE CASCADE,
    seq            INTEGER NOT NULL,
    from_server_id INTEGER NOT NULL,
    to_server_id   INTEGER NOT NULL,
    reason_code    TEXT    NOT NULL, -- server_banned|pair_unreachable|quota_exhausted|agent_offline|failback|manual_switch
    reason_detail  TEXT    NOT NULL DEFAULT '',
    revision_id    INTEGER NOT NULL DEFAULT 0,
    created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_chain_failover_events_chain
    ON chain_failover_events(chain_id, created_at DESC, id DESC);

-- 链路跳位编排图（v34）：每跳以原服务器为根的 DAG，server/trigger 交替节点。
CREATE TABLE IF NOT EXISTS chain_hop_graphs (
    chain_id       INTEGER NOT NULL REFERENCES chains(id),
    seq            INTEGER NOT NULL,
    cooldown_sec   INTEGER NOT NULL DEFAULT 300,
    last_switch_at DATETIME,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (chain_id, seq)
);
CREATE TABLE IF NOT EXISTS chain_hop_graph_nodes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id        INTEGER NOT NULL REFERENCES chains(id),
    seq             INTEGER NOT NULL,
    kind            TEXT NOT NULL,              -- server | trigger
    server_id       INTEGER,
    address         TEXT NOT NULL DEFAULT '',
    listen_port     INTEGER NOT NULL DEFAULT 0,
    trigger_subject TEXT,                      -- self | root
    trigger_action  TEXT,                      -- ban_suspected | ban_banned | agent_offline | traffic_load | recovered
    priority        INTEGER NOT NULL DEFAULT 0, -- 0=auto (type rank + ordinal), 1..9999 explicit
    is_root         INTEGER NOT NULL DEFAULT 0,
    ordinal         INTEGER NOT NULL DEFAULT 0,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    trigger_config  TEXT NOT NULL DEFAULT '{}' -- 触发器配置 JSON（timeout/threshold）
);
CREATE INDEX IF NOT EXISTS idx_chain_hop_graph_nodes
    ON chain_hop_graph_nodes(chain_id, seq, ordinal);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_hop_graph_root
    ON chain_hop_graph_nodes(chain_id, seq) WHERE is_root = 1;
CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_hop_graph_server
    ON chain_hop_graph_nodes(chain_id, seq, server_id) WHERE kind = 'server';
CREATE TABLE IF NOT EXISTS chain_hop_graph_edges (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    chain_id  INTEGER NOT NULL REFERENCES chains(id),
    seq       INTEGER NOT NULL,
    from_node INTEGER NOT NULL,
    to_node   INTEGER NOT NULL,
    UNIQUE (chain_id, seq, from_node, to_node)
);
CREATE INDEX IF NOT EXISTS idx_chain_hop_graph_edges
    ON chain_hop_graph_edges(chain_id, seq);

CREATE TABLE IF NOT EXISTS orchestration_templates (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    revision INTEGER NOT NULL,
    graph_json TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS orchestration_bindings (
    chain_id INTEGER NOT NULL, seq INTEGER NOT NULL,
    template_id INTEGER NOT NULL REFERENCES orchestration_templates(id),
    template_revision INTEGER NOT NULL, overrides TEXT NOT NULL,
    PRIMARY KEY(chain_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_orchestration_template_usage ON orchestration_bindings(template_id);
-- Survives detachment/deletion of the source template. Publishing the matching
-- chain revision acknowledges this work alongside the published snapshot.
CREATE TABLE IF NOT EXISTS orchestration_sync (
    chain_id INTEGER NOT NULL, seq INTEGER NOT NULL,
    target_revision INTEGER NOT NULL,
    deployment_id INTEGER NOT NULL DEFAULT 0,
    base_address TEXT NOT NULL, base_port INTEGER NOT NULL,
    PRIMARY KEY(chain_id, seq)
);

-- 编排 worker 的失败现场（暂停提示）。保存图/编辑链路后清空。
CREATE TABLE IF NOT EXISTS chain_orchestration_states (
    chain_id   INTEGER PRIMARY KEY REFERENCES chains(id),
    error      TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

`

// Store 封装 SQLite 数据访问。
type Store struct {
	db          *sql.DB
	conn        *countedDB
	caches      storeCaches
	preRenderer subscriptionPreRenderer
}

func (s *Store) Ping(ctx context.Context) error {
	return s.conn.PingContext(ctx)
}

// sqliteReadPoolSize 是文件库的连接上限。WAL 下读不阻塞写、写不阻塞读，
// 但 SQLite 仍只允许一个写者；连接池只需覆盖并发读（HTTP handler/编排评估/
// 遥测落库），写事务继续由 busy_timeout 串行排队。
const sqliteReadPoolSize = 8

// Open 打开 SQLite 数据库并确保表结构存在。
func Open(path string) (*Store, error) {
	if err := secureDatabaseFile(path); err != nil {
		return nil, err
	}
	// 并发设置（§2）：busy_timeout 兜住并发写；文件库启用 WAL，读不再被写事务
	// 阻塞。单连接 + 回滚日志会让一次遥测事务期间的所有面板读排队，而编排器
	// （0.1.48）每 2s 的整机群快照读会与面板请求互相挤占。
	dsn := path
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// 只读连接池不再用 _txlock=immediate 抢写锁：写事务走显式 beginImmediate。
	dsn += sep + "_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// 内存库必须单连接：每条连接都是一个独立的内存数据库。
	_, file, err := sqliteFilePath(path)
	if err != nil {
		db.Close()
		return nil, err
	}
	if file {
		// 文件库连接级性能 PRAGMA（modernc `_pragma` 对池中每条新连接生效）：
		// NORMAL 同步在 WAL 下不丢已提交事务且省 fsync；64MiB 页缓存；临时表驻内存；
		// 256MiB mmap；每 1000 页自动 checkpoint。
		db.Close()
		fileDSN := dsn + "&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)" +
			"&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_pragma=wal_autocheckpoint(1000)"
		db, err = sql.Open("sqlite", fileDSN)
		if err != nil {
			return nil, fmt.Errorf("open sqlite: %w", err)
		}
		db.SetMaxOpenConns(sqliteReadPoolSize)
		db.SetMaxIdleConns(sqliteReadPoolSize)
		// journal_mode 是数据库文件属性，一次设置长期生效。开启失败（只读挂载、
		// 不支持共享内存的文件系统等）不得阻断启动：退回原有回滚日志语义，
		// 功能不变，只是读会被写阻塞；此时多连接只会互相抢锁，退回单连接。
		if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
			log.Printf("store: enable wal failed, falling back to rollback journal: %v", err)
			db.SetMaxOpenConns(1)
			db.SetMaxIdleConns(1)
		}
	} else {
		db.SetMaxOpenConns(1)
	}
	if err := initializeSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("init/migrate schema: %w", err)
	}
	// 查询计划统计只影响性能，采集失败不阻断启动（下次启动会重试）。
	if err := ensurePlannerStats(context.Background(), db); err != nil {
		log.Printf("store: ensure planner stats: %v", err)
	}
	return &Store{db: db, conn: newCountedDB(db)}, nil
}

// plannerStatsTables 是决定面板查询计划的大表。
var plannerStatsTables = []string{"traffic_stats_bucket", "commands"}

// ensurePlannerStats 在为文件库首次打开且缺少统计时执行一次 ANALYZE。
// 没有 sqlite_stat1 时 SQLite 只能按默认猜测选索引，实测会把
// "WHERE dim_type=? AND bucket_ts BETWEEN ?" 选成按维度扫描（82ms，ANALYZE 后 1.4ms）。
func ensurePlannerStats(ctx context.Context, db *sql.DB) error {
	missing, err := plannerStatsMissing(ctx, db)
	if err != nil {
		return err
	}
	if !missing {
		return nil
	}
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		return fmt.Errorf("analyze: %w", err)
	}
	return nil
}

// plannerStatsMissing 报告是否缺少查询优化统计（缺 sqlite_stat1 或大表无统计行）。
func plannerStatsMissing(ctx context.Context, db *sql.DB) (bool, error) {
	var hasTable int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sqlite_stat1'").Scan(&hasTable); err != nil {
		return false, err
	}
	if hasTable == 0 {
		return true, nil
	}
	for _, table := range plannerStatsTables {
		if !validSQLiteIdentifier(table) {
			return false, fmt.Errorf("planner stats: invalid table name %q", table)
		}
		// 空表没有可采样的行，ANALYZE 也不会写入统计，跳过以免每次启动重跑。
		var present int
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+")").Scan(&present); err != nil {
			return false, err
		}
		if present == 0 {
			continue
		}
		// 任一索引缺统计行 → 需要重新 ANALYZE：新增索引后计划会继续用旧索引。
		var missing int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master m
			WHERE m.type='index' AND m.tbl_name=?
			  AND NOT EXISTS (SELECT 1 FROM sqlite_stat1 s WHERE s.tbl=? AND s.idx=m.name)`, table, table).Scan(&missing); err != nil {
			return false, err
		}
		if missing > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) AnalyzeTables(ctx context.Context, tables ...string) error {
	for _, table := range tables {
		if !validSQLiteIdentifier(table) {
			return fmt.Errorf("analyze: invalid table name %q", table)
		}
		if _, err := s.conn.ExecContext(ctx, "ANALYZE "+table); err != nil {
			return fmt.Errorf("analyze %s: %w", table, err)
		}
	}
	return nil
}

func validSQLiteIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// secureDatabaseFile ensures credentials and private keys stored in SQLite are
// never left world-readable. In-memory DSNs do not have a backing file.
func secureDatabaseFile(dsn string) error {
	path, ok, err := sqliteFilePath(dsn)
	if err != nil || !ok {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		f, createErr := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr != nil {
			return fmt.Errorf("create sqlite database: %w", createErr)
		}
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("close new sqlite database: %w", closeErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect sqlite database: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("sqlite database path must be a regular file: %s", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("secure sqlite database permissions: %w", err)
	}
	return nil
}

func sqliteFilePath(dsn string) (string, bool, error) {
	base, query, _ := strings.Cut(dsn, "?")
	if base == ":memory:" || base == "file::memory:" {
		return "", false, nil
	}
	if strings.HasPrefix(base, "file:") {
		values, err := url.ParseQuery(query)
		if err != nil {
			return "", false, fmt.Errorf("parse sqlite DSN: %w", err)
		}
		if values.Get("mode") == "memory" {
			return "", false, nil
		}
		base, err = url.PathUnescape(strings.TrimPrefix(base, "file:"))
		if err != nil {
			return "", false, fmt.Errorf("parse sqlite file path: %w", err)
		}
	}
	if base == "" {
		return "", false, errors.New("sqlite database path is empty")
	}
	return base, true, nil
}

// Close 关闭底层数据库连接。
func (s *Store) Close() error {
	s.preRenderer.clear()
	if s.conn != nil {
		return s.conn.Close()
	}
	return s.db.Close()
}

// Backup 经 VACUUM INTO 导出一致性快照到 destPath（§19 备份下载）。
// destPath 须不存在或为空文件；单连接 + busy_timeout 下与并发读写安全共存。
func (s *Store) Backup(ctx context.Context, destPath string) error {
	created, err := prepareBackupFile(destPath)
	if err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, `VACUUM INTO ?`, destPath); err != nil {
		if created {
			_ = os.Remove(destPath)
		}
		return fmt.Errorf("vacuum into: %w", err)
	}
	if err := os.Chmod(destPath, 0o600); err != nil {
		return fmt.Errorf("secure backup permissions: %w", err)
	}
	return nil
}

func prepareBackupFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		f, createErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr != nil {
			return false, fmt.Errorf("create backup file: %w", createErr)
		}
		if closeErr := f.Close(); closeErr != nil {
			_ = os.Remove(path)
			return false, fmt.Errorf("close new backup file: %w", closeErr)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect backup file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("backup path must be a regular file: %s", path)
	}
	if info.Size() != 0 {
		return false, fmt.Errorf("backup file must be empty: %s", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return false, fmt.Errorf("secure backup permissions: %w", err)
	}
	return false, nil
}
