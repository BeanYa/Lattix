package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"lattix/shared"
)

// 面板设置键（§10 设置页）。DB 中有值即优先于对应启动参数，重启后由 main 读取生效。
const (
	SettingTimezone        = "timezone"          // IANA 时区名（面板时间显示）；空 = 浏览器本地
	SettingPublicURL       = "public_url"        // 面板对外地址（含端口），生成安装命令/订阅链接
	SettingTrustedProxies  = "trusted_proxies"   // 追加可信反代网段（CIDR 逗号分隔）；回环与内网/容器网段内建可信，此处用于公网网段（如 CDN 回源）
	SettingTLSMode         = "tls_mode"          // off|cert|acme|path；空 = 未配置（跟随启动参数）
	SettingTLSCertPEM      = "tls_cert_pem"      // 自带证书 PEM（tls_mode=cert）
	SettingTLSKeyPEM       = "tls_key_pem"       // 私钥 PEM（tls_mode=cert）
	SettingTLSDomain       = "tls_domain"        // 域名路径模式域名（tls_mode=path）：证书位于 <tls-dir>/<域名>/
	SettingACMEDomain      = "acme_domain"       // ACME 自动证书域名（tls_mode=acme）
	SettingACMEEmail       = "acme_email"        // ACME 账号邮箱（可选）
	SettingAdminPassBcrypt = "admin_pass_bcrypt" // 管理员密码 bcrypt 哈希；空 = 使用 -admin-pass
	SettingSessionSecret   = "session_secret"    // 会话签名密钥（独立随机值 hex，不派生自口令材料）；空 = 首次使用时生成；改密后轮换
	// 事件告警（§19）：三项全空 = 告警关闭；webhook 单独可发，telegram 需 token+chat_id 同时具备。
	SettingAlertWebhookURL              = "alert_webhook_url"        // Webhook 接收端（POST JSON）
	SettingAlertTelegramBotToken        = "alert_telegram_bot_token" // Telegram Bot token（不回显，仅置位标记）
	SettingAlertTelegramChatID          = "alert_telegram_chat_id"   // Telegram 会话 ID
	SettingOperationLogLimit            = "operation_log_limit"      // 操作日志最多保留条数，默认 1000
	SettingRequestLogMaxMB              = "request_log_max_mb"       // 请求日志 JSONL 总容量 MiB，默认 10
	SettingRequestLogLevel              = "request_log_level"        // 请求日志最低记录级别 debug|info|warning|error，默认 debug
	SettingPanelInstanceID              = "panel_instance_id"
	SettingAgentSettings                = "agent_settings"
	SettingServerSettings               = "server_settings" // 面板级服务器设置默认值（JSON：{revision, xray_version}）
	SettingReleaseInspection            = "release_inspection"
	SettingAgentReleaseCache            = "agent_release_cache"
	SettingXrayReleaseCache             = "xray_release_cache"
	SettingBillingInspection            = "billing_inspection"
	SettingExchangeInspection           = "exchange_rate_inspection"
	SettingReportingCurrency            = "reporting_currency"
	SettingExchangeRateCache            = "exchange_rate_cache"
	SettingCDNNodeCatalog               = "cdn_node_catalog"
	SettingCDNNodeCatalogStatus         = "cdn_node_catalog_status"
	SettingCatalogProbeRegion           = "catalog_probe_region" // 三网测速目标省市（JSON：{province, city}），§三网测速
	SettingTrafficTimezone              = "traffic_timezone"
	SettingPanelShort                   = "panel_short"                    // 面板缩写：链路命名模板 {{PANEL_SHORT}} 与订阅「<PanelShort> 分组」组名；空 = 默认 DefaultPanelShort
	SettingSubscriptionReconcileVersion = "subscription_reconcile_version" // 启动对账标记：上次完成全员订阅重发布的面板版本

	// DefaultPanelShort 是 panel_short 未设置时的默认面板缩写。
	DefaultPanelShort = "Lattix"

	// 订阅系统全局配置（§9 落地页/多格式输出）。
	SettingSubTitle           = "sub_title"                 // 订阅页默认标题
	SettingSubAnnouncement    = "sub_announcement"          // 全局公告（Markdown）
	SettingSubCustomCSS       = "sub_custom_css"            // 自定义 CSS
	SettingSubUpdateInterval  = "sub_update_interval"       // 默认更新间隔（小时）
	SettingSubPlanName        = "sub_plan_name"             // 默认套餐名（subscription-userinfo plan_name）
	SettingSubAppURL          = "sub_app_url"               // 默认客户端跳转链接（subscription-userinfo app_url）
	SettingSubDefaultConfig   = "sub_default_config"        // 默认级模板配置（SubscriptionDefaultConfig JSON，模板指派页维护）
	SettingClientCacheTTL     = "client_cache_ttl_hours"    // 客户端安装包缓存时长（小时）
	SettingTrafficHistoryKeep = "traffic_history_retention" // 历史保留周期数

	// 流量统计分钟桶保留：清理任务每小时的删除截止线；设置合法范围（31–3650）由
	// 设置 API 校验，存储读取侧未设置/非法值一律回落 DefaultTrafficStatsRetentionDays。
	SettingTrafficStatsRetentionDays = "traffic_stats_retention_days"
	DefaultTrafficStatsRetentionDays = 60
)

type SettingMutation struct {
	Key    string
	Value  string
	Delete bool
}

// EffectivePanelShort 归一化面板缩写：去首尾空白，空值回退默认 DefaultPanelShort。
func EffectivePanelShort(raw string) string {
	if v := strings.TrimSpace(raw); v != "" {
		return v
	}
	return DefaultPanelShort
}

// GetSetting 读取一个设置；未设置返回空字符串（不视为错误）。
// 低频只读设置键命中进程内缓存，写路径（SetSetting/DeleteSetting/ApplySettings）精确失效。
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	cacheable := cachedSettingKeys[key]
	var gen uint64
	if cacheable {
		s.caches.settingsMu.RLock()
		if s.caches.settings != nil {
			if cached, ok := s.caches.settings[key]; ok {
				s.caches.settingsMu.RUnlock()
				return cached, nil
			}
		}
		gen = s.caches.settingsGen
		s.caches.settingsMu.RUnlock()
	}
	var v string
	err := s.conn.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		v, err = "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get setting %s: %w", key, err)
	}
	// agent/server 设置未建立时为空串，后续 ensureDefault* 会写入默认值；空串不入
	// 缓存，避免默认写入期间并发其他设置失效导致空值脏缓存残留。
	if cacheable && !(v == "" && (key == SettingAgentSettings || key == SettingServerSettings)) {
		s.cacheSettingIfGeneration(key, v, gen)
	}
	return v, nil
}

// SetSetting 写入一个设置（upsert）。
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.conn.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set setting %s: %w", key, err)
	}
	s.invalidateSetting(key)
	return nil
}

// DeleteSetting 删除一个设置（恢复跟随启动参数）。
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.conn.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	if err != nil {
		return fmt.Errorf("delete setting %s: %w", key, err)
	}
	s.invalidateSetting(key)
	return nil
}

// TrafficStatsRetentionDays 返回流量统计分钟桶保留天数：未设置、非数字或非正值均回落
// DefaultTrafficStatsRetentionDays（与设置 API 的 31–3650 校验解耦，读取侧只做回退）。
func (s *Store) TrafficStatsRetentionDays(ctx context.Context) (int, error) {
	raw, err := s.GetSetting(ctx, SettingTrafficStatsRetentionDays)
	if err != nil {
		return 0, err
	}
	if raw == "" {
		return DefaultTrafficStatsRetentionDays, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days <= 0 {
		return DefaultTrafficStatsRetentionDays, nil
	}
	return days, nil
}

// PanelInstanceID returns the stable identity of this logical panel. Database
// backup/restore retains it; a fresh database creates a new identity.
func (s *Store) PanelInstanceID(ctx context.Context) (string, error) {
	s.caches.panelIDMu.RLock()
	if s.caches.panelIDSet {
		value := s.caches.panelID
		s.caches.panelIDMu.RUnlock()
		return value, nil
	}
	s.caches.panelIDMu.RUnlock()

	// 只读查询直接走普通读路径，不开启写事务（不抢写锁）。
	var value string
	err := s.conn.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingPanelInstanceID).Scan(&value)
	if err == nil && value != "" {
		s.caches.panelIDMu.Lock()
		if !s.caches.panelIDSet {
			s.caches.panelID = value
			s.caches.panelIDSet = true
		}
		s.caches.panelIDMu.Unlock()
		return value, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("get panel instance id: %w", err)
	}
	candidate, err := shared.NewPanelInstanceID()
	if err != nil {
		return "", fmt.Errorf("create panel instance id: %w", err)
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO NOTHING`, SettingPanelInstanceID, candidate); err != nil {
		return "", fmt.Errorf("save panel instance id: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingPanelInstanceID).Scan(&value); err != nil {
		return "", fmt.Errorf("read panel instance id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.caches.panelIDMu.Lock()
	if !s.caches.panelIDSet {
		s.caches.panelID = value
		s.caches.panelIDSet = true
	}
	cached := s.caches.panelID
	s.caches.panelIDMu.Unlock()
	return cached, nil
}

// ensureDefaultAgentSettings 在显式写事务内创建默认 Agent 设置并回读真实值：
// 即使并发更新已写入非空值，条件 upsert 也不会覆盖，且回读保证返回数据库实际值。
func (s *Store) ensureDefaultAgentSettings(ctx context.Context) (string, error) {
	gen := s.settingsGeneration()
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingAgentSettings).Scan(&raw)
	if err == nil && raw != "" {
		if err := tx.Commit(); err != nil {
			return "", err
		}
		s.cacheSettingIfGeneration(SettingAgentSettings, raw, gen)
		return raw, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("get agent settings: %w", err)
	}
	defaults := shared.DefaultAgentSettings()
	encoded, err := json.Marshal(defaults)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE settings.value = ''`,
		SettingAgentSettings, string(encoded)); err != nil {
		return "", fmt.Errorf("save default agent settings: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingAgentSettings).Scan(&raw); err != nil {
		return "", fmt.Errorf("read default agent settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.cacheSettingIfGeneration(SettingAgentSettings, raw, gen)
	return raw, nil
}

// AgentSettings returns the global desired Agent settings, creating defaults
// on first use.
func (s *Store) AgentSettings(ctx context.Context) (shared.AgentSettings, error) {
	s.caches.agentMu.RLock()
	if s.caches.agentValid {
		settings := s.caches.agent
		s.caches.agentMu.RUnlock()
		return settings, nil
	}
	gen := s.caches.agentGen
	s.caches.agentMu.RUnlock()

	raw, err := s.GetSetting(ctx, SettingAgentSettings)
	if err != nil {
		return shared.AgentSettings{}, err
	}
	if raw == "" {
		raw, err = s.ensureDefaultAgentSettings(ctx)
		if err != nil {
			return shared.AgentSettings{}, err
		}
	}
	var settings shared.AgentSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return shared.AgentSettings{}, fmt.Errorf("decode agent settings: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return shared.AgentSettings{}, fmt.Errorf("validate stored agent settings: %w", err)
	}
	s.caches.agentMu.Lock()
	if s.caches.agentGen == gen {
		s.caches.agentGen++
		s.caches.agent = settings
		s.caches.agentValid = true
	}
	s.caches.agentMu.Unlock()
	return settings, nil
}

// UpdateAgentSettings replaces the desired object and increments its revision
// in the same database transaction.
func (s *Store) UpdateAgentSettings(ctx context.Context, desired shared.AgentSettings) (shared.AgentSettings, error) {
	updated, err := s.ApplySettings(ctx, nil, &desired)
	if err != nil {
		return shared.AgentSettings{}, err
	}
	return *updated, nil
}

// ApplySettings persists one settings form submission and an optional Agent
// settings revision as a single transaction.
func (s *Store) ApplySettings(
	ctx context.Context,
	mutations []SettingMutation,
	desiredAgent *shared.AgentSettings,
) (*shared.AgentSettings, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, mutation := range mutations {
		if mutation.Key == "" {
			return nil, errors.New("setting key is empty")
		}
		if mutation.Delete {
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, mutation.Key); err != nil {
				return nil, fmt.Errorf("delete setting %s: %w", mutation.Key, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`, mutation.Key, mutation.Value); err != nil {
			return nil, fmt.Errorf("set setting %s: %w", mutation.Key, err)
		}
	}
	if desiredAgent == nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		for _, mutation := range mutations {
			s.invalidateSetting(mutation.Key)
		}
		return nil, nil
	}

	current := shared.DefaultAgentSettings()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingAgentSettings).Scan(&raw)
	if err == nil {
		if err := json.Unmarshal([]byte(raw), &current); err != nil {
			return nil, fmt.Errorf("decode agent settings: %w", err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get agent settings: %w", err)
	}
	updated := *desiredAgent
	updated.Revision = current.Revision + 1
	if err := updated.Validate(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(updated)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		SettingAgentSettings, string(encoded)); err != nil {
		return nil, fmt.Errorf("save agent settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, mutation := range mutations {
		s.invalidateSetting(mutation.Key)
	}
	s.invalidateSetting(SettingAgentSettings)
	return &updated, nil
}

// serverSettingsValue 是 settings 表默认值与 servers.custom_settings 共用的存储结构。
type serverSettingsValue struct {
	Revision    int64   `json:"revision"`
	XrayVersion *string `json:"xray_version,omitempty"`
}

// DefaultServerSettings 返回面板级默认服务器设置与当前 revision，首次读取时建默认
// （xray_version=latest，保持现状行为）。
// 注意：存储值始终保证 XrayVersion 非 nil（否则下发生效文档会被
// ServerSettingsDocument.Validate 拒绝，造成 sync 错误循环）。
func (s *Store) ensureDefaultServerSettings(ctx context.Context) (string, error) {
	gen := s.settingsGeneration()
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingServerSettings).Scan(&raw)
	if err == nil && raw != "" {
		if err := tx.Commit(); err != nil {
			return "", err
		}
		s.cacheSettingIfGeneration(SettingServerSettings, raw, gen)
		return raw, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("get server settings: %w", err)
	}
	value := serverSettingsValue{Revision: 1, XrayVersion: shared.DefaultServerSettings().XrayVersion}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE settings.value = ''`,
		SettingServerSettings, string(encoded)); err != nil {
		return "", fmt.Errorf("save default server settings: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingServerSettings).Scan(&raw); err != nil {
		return "", fmt.Errorf("read default server settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.cacheSettingIfGeneration(SettingServerSettings, raw, gen)
	return raw, nil
}

func (s *Store) DefaultServerSettings(ctx context.Context) (shared.ServerSettings, int64, error) {
	s.caches.defaultServerMu.RLock()
	if s.caches.defaultServerValid {
		settings, revision := cloneServerSettings(s.caches.defaultServer), s.caches.defaultServerRev
		s.caches.defaultServerMu.RUnlock()
		return settings, revision, nil
	}
	gen := s.caches.defaultServerGen
	s.caches.defaultServerMu.RUnlock()

	raw, err := s.GetSetting(ctx, SettingServerSettings)
	if err != nil {
		return shared.ServerSettings{}, 0, err
	}
	if raw == "" {
		raw, err = s.ensureDefaultServerSettings(ctx)
		if err != nil {
			return shared.ServerSettings{}, 0, err
		}
	}
	var value serverSettingsValue
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return shared.ServerSettings{}, 0, fmt.Errorf("decode server settings: %w", err)
	}
	if err := shared.ValidateXrayVersion(xrayVersionOrEmpty(value.XrayVersion)); err != nil {
		return shared.ServerSettings{}, 0, fmt.Errorf("validate stored server settings: %w", err)
	}
	settings := shared.ServerSettings{XrayVersion: cloneStringPtr(value.XrayVersion)}
	s.caches.defaultServerMu.Lock()
	if s.caches.defaultServerGen == gen {
		s.caches.defaultServerGen++
		s.caches.defaultServer = cloneServerSettings(settings)
		s.caches.defaultServerRev = value.Revision
		s.caches.defaultServerValid = true
	}
	s.caches.defaultServerMu.Unlock()
	return cloneServerSettings(settings), value.Revision, nil
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// UpdateDefaultServerSettings 替换面板默认并在同一事务内递增 revision。
func (s *Store) UpdateDefaultServerSettings(ctx context.Context, desired shared.ServerSettings) (int64, error) {
	if err := desired.Validate(); err != nil {
		return 0, err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	revision := int64(0)
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingServerSettings).Scan(&raw)
	if err == nil {
		var current serverSettingsValue
		if err := json.Unmarshal([]byte(raw), &current); err != nil {
			return 0, fmt.Errorf("decode server settings: %w", err)
		}
		revision = current.Revision
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("get server settings: %w", err)
	}
	// 归一化：nil XrayVersion 按空串存储（保持文档校验不变式：xray_version 必填）。
	normalized := desired.XrayVersion
	if normalized == nil {
		empty := ""
		normalized = &empty
	}
	value := serverSettingsValue{Revision: revision + 1, XrayVersion: normalized}
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		SettingServerSettings, string(encoded)); err != nil {
		return 0, fmt.Errorf("save server settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.invalidateSetting(SettingServerSettings)
	return value.Revision, nil
}

func xrayVersionOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
