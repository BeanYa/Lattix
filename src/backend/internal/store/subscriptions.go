package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SubscriptionModeSuggested = "suggested"
	SubscriptionModeTemplate  = "template"

	SubscriptionGenerationMissing = "missing"
	SubscriptionGenerationPending = "pending"
	SubscriptionGenerationReady   = "ready"
	SubscriptionGenerationError   = "error"
)

var DefaultBalancedCategories = []string{
	"private", "ai", "youtube", "telegram", "github", "google", "domestic", "overseas",
}

type SubscriptionProfile struct {
	UserID                      int64
	Mode                        string
	Preset                      string
	CategoriesJSON              string
	PortableTemplateID          string
	MihomoTemplateID            string
	SingboxTemplateID           string
	QuanXTemplateID             string
	AssignedPortableTemplateID  string
	AssignedMihomoTemplateID    string
	AssignedSingboxTemplateID   string
	AssignedQuanXTemplateID     string
	AssignedSuggestedCategories string // 建议规则分组指派（JSON 数组），与 AssignedPortableTemplateID 互斥
	DisableRegionGroups         bool   // 零值保留现有自动生成地区分组的行为
	UserConfigured              bool   // 用户已在订阅页自选模板配置（用户级生效，非强制指派的主策略槽位让位）
	AssignForcedPortable        bool
	AssignForcedMihomo          bool
	AssignForcedSingbox         bool
	AssignForcedQuanX           bool
	GenerationStatus            string
	GenerationError             string
	UpdatedAt                   time.Time
}

// PanelRoutingConfigured reports whether the region setting belongs to an
// administrator assignment and should be preserved during a user reset.
func (p SubscriptionProfile) PanelRoutingConfigured() bool {
	return p.AssignedPortableTemplateID != "" || p.AssignedSuggestedCategories != "" ||
		p.AssignedMihomoTemplateID != "" || p.AssignedSingboxTemplateID != "" ||
		p.AssignedQuanXTemplateID != "" || p.AssignForcedPortable ||
		p.AssignForcedMihomo || p.AssignForcedSingbox || p.AssignForcedQuanX
}

type SubscriptionTemplate struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Kind          string     `json:"kind"`
	Origin        string     `json:"origin"`
	SourceURL     string     `json:"source_url"`
	Content       string     `json:"content,omitempty"`
	ContentSHA256 string     `json:"content_sha256"`
	License       string     `json:"license"`
	Readonly      bool       `json:"readonly"`
	FetchedAt     *time.Time `json:"fetched_at,omitempty"`
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type SubscriptionFile struct {
	SnapshotID  int64
	Revision    int64
	Format      string
	ContentType string
	Content     []byte
	Warnings    []string
	GeneratedAt time.Time
}

type SubscriptionTemplateRule struct {
	TemplateID     string
	TemplateSHA256 string
	Name           string
	SourceURL      string
	Content        []byte
	ContentSHA256  string
}

type SubscriptionRuleFile struct {
	SnapshotID   int64
	Revision     int64
	Name         string
	Format       string
	SourceSHA256 string
	ContentType  string
	Content      []byte
	GeneratedAt  time.Time
}

type SubscriptionSnapshotStatus struct {
	Status      string     `json:"status"`
	Error       string     `json:"error,omitempty"`
	Revision    int64      `json:"revision"`
	SourceLabel string     `json:"source_label,omitempty"`
	GeneratedAt *time.Time `json:"generated_at,omitempty"`
}

// SubscriptionCatalog 是一次构建、只读共享的订阅目录快照：全部已发布节点、
// 服务器、链路及其已发布修订、共享端点、外部订阅节点、模板与规则缓存、默认
// 模板配置与全局面板设置。由 LoadSubscriptionCatalog 用固定数量 SQL 一次加载，
// 调用方在批次内并发只读复用（禁止修改返回的切片/map）。
type SubscriptionCatalog struct {
	Nodes                 []Node
	Servers               map[int64]Server
	Chains                []Chain
	ChainRevisions        map[int64]ChainRevision
	Endpoints             map[int64]SharedEndpoint
	ExternalSubscriptions []ExternalSubscription
	ExternalChains        map[int64][]ExternalChain
	Templates             map[string]SubscriptionTemplate
	TemplateRules         map[string][]SubscriptionTemplateRule
	DefaultConfig         SubscriptionDefaultConfig
	PanelShort            string
	ChainExitNodeIDs      map[int64]bool
}

// RulesForTemplate 返回指定模板版本缓存的远程规则（键为模板 ID + 内容摘要）。
func (c *SubscriptionCatalog) RulesForTemplate(templateID, templateSHA string) []SubscriptionTemplateRule {
	if c == nil {
		return nil
	}
	return c.TemplateRules[templateID+"\x00"+templateSHA]
}

var (
	subscriptionCatalogLoads   atomic.Int64
	subscriptionCatalogQueries atomic.Int64
)

// ResetSubscriptionCatalogStats 清零目录快照加载统计（测试用）。
func ResetSubscriptionCatalogStats() {
	subscriptionCatalogLoads.Store(0)
	subscriptionCatalogQueries.Store(0)
}

// SubscriptionCatalogStats 返回目录快照加载次数与其间执行的 SQL 数（测试用）。
func SubscriptionCatalogStats() (loads, queries int64) {
	return subscriptionCatalogLoads.Load(), subscriptionCatalogQueries.Load()
}

// LoadSubscriptionCatalog 以固定数量的批量查询加载订阅目录快照（与用户数无关）。
// 全部读取包裹在单个只读事务内：SQLite WAL 下读事务不阻塞写者，同时避免并发
// 模板/规则刷新时读到“新模板 + 旧规则”的撕裂快照。加载完成后返回的数据结构
// 严格只读，可被同批次所有并发 worker 共享。
func (s *Store) LoadSubscriptionCatalog(ctx context.Context) (*SubscriptionCatalog, error) {
	before := s.QueryCount()
	fail := func(err error) (*SubscriptionCatalog, error) {
		subscriptionCatalogQueries.Add(s.QueryCount() - before)
		return nil, err
	}
	tx, err := s.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	catalog := &SubscriptionCatalog{
		Servers:        map[int64]Server{},
		ChainRevisions: map[int64]ChainRevision{},
		Endpoints:      map[int64]SharedEndpoint{},
		ExternalChains: map[int64][]ExternalChain{},
		Templates:      map[string]SubscriptionTemplate{},
		TemplateRules:  map[string][]SubscriptionTemplateRule{},
	}

	nodes, err := s.loadCatalogNodes(ctx, tx)
	if err != nil {
		return fail(err)
	}
	catalog.Nodes = nodes
	servers, err := s.loadCatalogServers(ctx, tx)
	if err != nil {
		return fail(err)
	}
	for _, server := range servers {
		catalog.Servers[server.ID] = server
	}
	chains, err := s.loadCatalogChains(ctx, tx)
	if err != nil {
		return fail(err)
	}
	catalog.Chains = chains

	revisionRows, err := tx.QueryContext(ctx, `SELECT r.id, r.chain_id, r.revision_no, r.status, r.forced,
		r.snapshot, r.error, r.created_at, r.published_at FROM chain_revisions r
		JOIN chains c ON c.published_revision_id = r.id WHERE c.deleted_at IS NULL`)
	if err != nil {
		return fail(err)
	}
	for revisionRows.Next() {
		revision, scanErr := scanRevision(revisionRows)
		if scanErr != nil {
			revisionRows.Close()
			return fail(scanErr)
		}
		catalog.ChainRevisions[revision.ChainID] = *revision
	}
	if err := revisionRows.Err(); err != nil {
		revisionRows.Close()
		return fail(err)
	}
	if err := revisionRows.Close(); err != nil {
		return fail(err)
	}

	endpointRows, err := tx.QueryContext(ctx, `SELECT `+endpointCols+` FROM shared_endpoints ORDER BY id`)
	if err != nil {
		return fail(err)
	}
	for endpointRows.Next() {
		endpoint, scanErr := scanEndpoint(endpointRows)
		if scanErr != nil {
			endpointRows.Close()
			return fail(scanErr)
		}
		catalog.Endpoints[endpoint.ID] = *endpoint
	}
	if err := endpointRows.Err(); err != nil {
		endpointRows.Close()
		return fail(err)
	}
	if err := endpointRows.Close(); err != nil {
		return fail(err)
	}

	externalRows, err := tx.QueryContext(ctx, `SELECT `+externalSubscriptionColumns+`
		FROM external_subscriptions ORDER BY id`)
	if err != nil {
		return fail(err)
	}
	for externalRows.Next() {
		sub, scanErr := scanExternalSubscription(externalRows)
		if scanErr != nil {
			externalRows.Close()
			return fail(scanErr)
		}
		catalog.ExternalSubscriptions = append(catalog.ExternalSubscriptions, sub)
	}
	if err := externalRows.Err(); err != nil {
		externalRows.Close()
		return fail(err)
	}
	if err := externalRows.Close(); err != nil {
		return fail(err)
	}
	externalChainRows, err := tx.QueryContext(ctx, `SELECT id, subscription_id, name, protocol,
		server, port, config, config_sha256, created_at FROM external_chains ORDER BY subscription_id, id`)
	if err != nil {
		return fail(err)
	}
	for externalChainRows.Next() {
		var chain ExternalChain
		var createdAt sql.NullTime
		var config string
		if scanErr := externalChainRows.Scan(&chain.ID, &chain.SubscriptionID, &chain.Name, &chain.Protocol,
			&chain.Server, &chain.Port, &config, &chain.ConfigSHA256, &createdAt); scanErr != nil {
			externalChainRows.Close()
			return fail(scanErr)
		}
		chain.Config = json.RawMessage(config)
		chain.CreatedAt = createdAt.Time
		catalog.ExternalChains[chain.SubscriptionID] = append(catalog.ExternalChains[chain.SubscriptionID], chain)
	}
	if err := externalChainRows.Err(); err != nil {
		externalChainRows.Close()
		return fail(err)
	}
	if err := externalChainRows.Close(); err != nil {
		return fail(err)
	}

	templateRows, err := tx.QueryContext(ctx, `SELECT id, name, kind, origin, source_url, content, content_sha256,
		license, readonly, fetched_at, last_attempt_at, last_error, created_at, updated_at
		FROM subscription_templates ORDER BY id`)
	if err != nil {
		return fail(err)
	}
	for templateRows.Next() {
		template, scanErr := scanSubscriptionTemplate(templateRows)
		if scanErr != nil {
			templateRows.Close()
			return fail(scanErr)
		}
		catalog.Templates[template.ID] = template
	}
	if err := templateRows.Err(); err != nil {
		templateRows.Close()
		return fail(err)
	}
	if err := templateRows.Close(); err != nil {
		return fail(err)
	}
	ruleRows, err := tx.QueryContext(ctx, `SELECT template_id, template_sha256, name, source_url,
		content, content_sha256 FROM subscription_template_rules ORDER BY template_id, name`)
	if err != nil {
		return fail(err)
	}
	for ruleRows.Next() {
		var rule SubscriptionTemplateRule
		if scanErr := ruleRows.Scan(&rule.TemplateID, &rule.TemplateSHA256, &rule.Name,
			&rule.SourceURL, &rule.Content, &rule.ContentSHA256); scanErr != nil {
			ruleRows.Close()
			return fail(scanErr)
		}
		key := rule.TemplateID + "\x00" + rule.TemplateSHA256
		catalog.TemplateRules[key] = append(catalog.TemplateRules[key], rule)
	}
	if err := ruleRows.Err(); err != nil {
		ruleRows.Close()
		return fail(err)
	}
	if err := ruleRows.Close(); err != nil {
		return fail(err)
	}

	settingRows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings WHERE key IN (?, ?)`,
		SettingSubDefaultConfig, SettingPanelShort)
	if err != nil {
		return fail(err)
	}
	var defaultRaw, panelShortRaw string
	for settingRows.Next() {
		var key, value string
		if scanErr := settingRows.Scan(&key, &value); scanErr != nil {
			settingRows.Close()
			return fail(scanErr)
		}
		switch key {
		case SettingSubDefaultConfig:
			defaultRaw = value
		case SettingPanelShort:
			panelShortRaw = value
		}
	}
	if err := settingRows.Err(); err != nil {
		settingRows.Close()
		return fail(err)
	}
	if err := settingRows.Close(); err != nil {
		return fail(err)
	}
	if defaultRaw != "" {
		if err := json.Unmarshal([]byte(defaultRaw), &catalog.DefaultConfig); err != nil {
			return fail(fmt.Errorf("parse sub default config: %w", err))
		}
	}
	catalog.PanelShort = EffectivePanelShort(panelShortRaw)

	catalog.ChainExitNodeIDs = map[int64]bool{}
	for _, chain := range chains {
		if chain.ServiceNodeID != 0 {
			catalog.ChainExitNodeIDs[chain.ServiceNodeID] = true
		}
	}
	for _, revision := range catalog.ChainRevisions {
		if revision.Snapshot.ServiceNodeID > 0 {
			catalog.ChainExitNodeIDs[revision.Snapshot.ServiceNodeID] = true
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	subscriptionCatalogLoads.Add(1)
	// 10 条 SELECT 在只读事务内执行（*sql.Tx 不经过 countedDB），连同 BeginTx 显式计入统计。
	const catalogSelectQueries = 10
	subscriptionCatalogQueries.Add(s.QueryCount() - before + catalogSelectQueries)
	return catalog, nil
}

func (s *Store) loadCatalogNodes(ctx context.Context, tx *sql.Tx) ([]Node, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes n JOIN servers s ON s.id = n.server_id ORDER BY n.id`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, fmt.Errorf("scan node: %w", err)
		}
		out = append(out, *n)
	}
	return out, rows.Err()
}

func (s *Store) loadCatalogServers(ctx context.Context, tx *sql.Tx) ([]Server, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+serverCols+` FROM servers ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list servers: %w", err)
	}
	defer rows.Close()
	var out []Server
	for rows.Next() {
		server, err := scanServer(rows)
		if err != nil {
			return nil, fmt.Errorf("scan server: %w", err)
		}
		out = append(out, *server)
	}
	return out, rows.Err()
}

func (s *Store) loadCatalogChains(ctx context.Context, tx *sql.Tx) ([]Chain, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+chainCols+` FROM chains WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list chains: %w", err)
	}
	defer rows.Close()
	out := []Chain{}
	for rows.Next() {
		chain, err := scanChain(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chain: %w", err)
		}
		out = append(out, *chain)
	}
	return out, rows.Err()
}

// PublishedSubscriptionDetails 是当前已发布快照的渲染元数据（不含文件 BLOB）。
type PublishedSubscriptionDetails struct {
	SnapshotID   int64
	Revision     int64
	SourceLabel  string
	SourceSHA256 string
	BaseURL      string
	Warnings     []string
	GeneratedAt  time.Time
}

// PublishedSubscriptionDetails 读取已发布快照元数据，供按需 -pre 预览复用原
// 发布地址、修订号、生成时间与 warnings。
func (s *Store) PublishedSubscriptionDetails(ctx context.Context, userID int64) (PublishedSubscriptionDetails, bool, error) {
	var details PublishedSubscriptionDetails
	var warningsJSON string
	err := s.conn.QueryRowContext(ctx, `SELECT sn.id, sn.revision, sn.source_label, sn.source_sha256,
		sn.base_url, COALESCE(sn.warnings, ''), sn.generated_at
		FROM published_subscription_snapshots p JOIN subscription_snapshots sn ON sn.id = p.snapshot_id
		WHERE p.user_id = ?`, userID).Scan(&details.SnapshotID, &details.Revision, &details.SourceLabel,
		&details.SourceSHA256, &details.BaseURL, &warningsJSON, &details.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PublishedSubscriptionDetails{}, false, nil
	}
	if err != nil {
		return PublishedSubscriptionDetails{}, false, fmt.Errorf("query published subscription details: %w", err)
	}
	if warningsJSON != "" {
		_ = json.Unmarshal([]byte(warningsJSON), &details.Warnings)
	}
	return details, true, nil
}

func defaultSubscriptionProfile(userID int64) SubscriptionProfile {
	return SubscriptionProfile{
		UserID: userID, Mode: SubscriptionModeSuggested, Preset: "balanced",
		CategoriesJSON:   `["private","ai","youtube","telegram","github","google","domestic","overseas"]`,
		GenerationStatus: SubscriptionGenerationMissing,
	}
}

// presetCategorySets 建议规则预设的默认生效分类（与 sub/policy.go 的 presetCategories 保持一致）。
// 仅用于迁移回填旧 preset 指派；新指派使用 assigned_suggested_categories。
var presetCategorySets = map[string][]string{
	"minimal":       {"private", "domestic", "overseas"},
	"balanced":      DefaultBalancedCategories,
	"comprehensive": {"private", "ads", "network-test", "ai", "youtube", "crypto", "bilibili", "streaming", "social", "telegram", "github", "steam-download", "gaming", "google", "microsoft", "apple", "education", "finance", "cloud", "domestic", "overseas"},
}

// SubscriptionDefaultConfig 是默认级模板配置（全局一份，模板指派页维护）：
// 建议规则分组与中立模板二选一，均空 = 未配置默认级。地区分组开关随默认级
// 一并生效（未设置 = 开启）。
type SubscriptionDefaultConfig struct {
	SuggestedCategories string // JSON 字符串数组，与 PortableTemplateID 互斥
	PortableTemplateID  string // "" = 未配置
	DisableRegionGroups bool   // 零值 = 开启地区分组
}

func (c SubscriptionDefaultConfig) Empty() bool {
	return c.SuggestedCategories == "" && c.PortableTemplateID == ""
}

// SubscriptionDefaultConfig 读取默认级模板配置（未配置返回零值，不视为错误）。
func (s *Store) SubscriptionDefaultConfig(ctx context.Context) (SubscriptionDefaultConfig, error) {
	var cfg SubscriptionDefaultConfig
	raw, err := s.GetSetting(ctx, SettingSubDefaultConfig)
	if err != nil || raw == "" {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return SubscriptionDefaultConfig{}, fmt.Errorf("parse sub default config: %w", err)
	}
	return cfg, nil
}

// SaveSubscriptionDefaultConfig 写入默认级模板配置（空配置 = 清除默认级）。
func (s *Store) SaveSubscriptionDefaultConfig(ctx context.Context, cfg SubscriptionDefaultConfig) error {
	if cfg.Empty() {
		return s.SetSetting(ctx, SettingSubDefaultConfig, "")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.SetSetting(ctx, SettingSubDefaultConfig, string(raw))
}

// EffectiveProfile 按四级优先级合并模板配置，返回订阅构建实际使用的 profile：
// 强制级（强制指派）> 用户级（订阅页自选，UserConfigured）> 面板级（非强制指派）
// > 默认级（全局默认配置 def）；四级均缺席时保留 profile 原值（内置默认）。
func EffectiveProfile(p SubscriptionProfile, def SubscriptionDefaultConfig) SubscriptionProfile {
	// 主策略槽位逐级解析；用户级生效（UserConfigured）时非强制指派与默认级让位。
	switch {
	case p.AssignForcedPortable && (p.AssignedSuggestedCategories != "" || p.AssignedPortableTemplateID != ""):
		if p.AssignedSuggestedCategories != "" {
			p.Mode = SubscriptionModeSuggested
			p.Preset = "balanced" // 占位值；发布标签不再依赖 preset 名。
			p.CategoriesJSON = p.AssignedSuggestedCategories
		} else {
			p.Mode = SubscriptionModeTemplate
			p.PortableTemplateID = p.AssignedPortableTemplateID
		}
	case !p.UserConfigured:
		switch {
		case p.AssignedSuggestedCategories != "":
			p.Mode = SubscriptionModeSuggested
			p.Preset = "balanced"
			p.CategoriesJSON = p.AssignedSuggestedCategories
		case p.AssignedPortableTemplateID != "":
			p.Mode = SubscriptionModeTemplate
			p.PortableTemplateID = p.AssignedPortableTemplateID
		case def.SuggestedCategories != "":
			p.Mode = SubscriptionModeSuggested
			p.Preset = "balanced"
			p.CategoriesJSON = def.SuggestedCategories
			p.DisableRegionGroups = def.DisableRegionGroups
		case def.PortableTemplateID != "":
			p.Mode = SubscriptionModeTemplate
			p.PortableTemplateID = def.PortableTemplateID
			p.DisableRegionGroups = def.DisableRegionGroups
		}
	}
	// 客户端原生槽位保持兜底语义：强制指派最高；用户未选（跟随主策略）时
	// 非强制指派仍生效，未指派则保留用户原值。
	if p.AssignedMihomoTemplateID != "" && (p.AssignForcedMihomo || p.MihomoTemplateID == "") {
		p.MihomoTemplateID = p.AssignedMihomoTemplateID
	}
	if p.AssignedSingboxTemplateID != "" && (p.AssignForcedSingbox || p.SingboxTemplateID == "") {
		p.SingboxTemplateID = p.AssignedSingboxTemplateID
	}
	if p.AssignedQuanXTemplateID != "" && (p.AssignForcedQuanX || p.QuanXTemplateID == "") {
		p.QuanXTemplateID = p.AssignedQuanXTemplateID
	}
	return p
}

func (s *Store) UserSubscriptionProfile(ctx context.Context, userID int64) (SubscriptionProfile, error) {
	profile, err := readUserSubscriptionProfile(ctx, s.conn, userID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.UserByID(ctx, userID); err != nil {
			return SubscriptionProfile{}, err
		}
		profile, err = defaultSubscriptionProfile(userID), nil
	}
	if err != nil {
		return SubscriptionProfile{}, err
	}
	return subscriptionPublicationFromContext(ctx, userID).profile(profile), nil
}

func readUserSubscriptionProfile(ctx context.Context, db subscriptionPublicationQueryer, userID int64) (SubscriptionProfile, error) {
	var profile SubscriptionProfile
	var forcedPortable, forcedMihomo, forcedSingbox, forcedQuanx, userConfigured int
	err := db.QueryRowContext(ctx, `SELECT user_id, mode, preset, categories, portable_template_id,
		mihomo_template_id, singbox_template_id, quanx_template_id,
		assigned_portable_template_id, assigned_mihomo_template_id, assigned_singbox_template_id, assigned_quanx_template_id,
		assigned_suggested_categories, disable_region_groups, user_configured,
		assign_forced_portable, assign_forced_mihomo, assign_forced_singbox, assign_forced_quanx,
		generation_status, generation_error, updated_at FROM user_subscription_profiles WHERE user_id = ?`, userID).Scan(
		&profile.UserID, &profile.Mode, &profile.Preset, &profile.CategoriesJSON,
		&profile.PortableTemplateID, &profile.MihomoTemplateID, &profile.SingboxTemplateID,
		&profile.QuanXTemplateID, &profile.AssignedPortableTemplateID, &profile.AssignedMihomoTemplateID,
		&profile.AssignedSingboxTemplateID, &profile.AssignedQuanXTemplateID,
		&profile.AssignedSuggestedCategories, &profile.DisableRegionGroups, &userConfigured,
		&forcedPortable, &forcedMihomo, &forcedSingbox, &forcedQuanx,
		&profile.GenerationStatus, &profile.GenerationError, &profile.UpdatedAt)
	if err != nil {
		return SubscriptionProfile{}, fmt.Errorf("query user subscription profile: %w", err)
	}
	profile.UserConfigured = userConfigured != 0
	profile.AssignForcedPortable = forcedPortable != 0
	profile.AssignForcedMihomo = forcedMihomo != 0
	profile.AssignForcedSingbox = forcedSingbox != 0
	profile.AssignForcedQuanX = forcedQuanx != 0
	return profile, nil
}

func (s *Store) SaveUserSubscriptionProfile(ctx context.Context, profile SubscriptionProfile) error {
	forcedPortable, forcedMihomo := 0, 0
	forcedSingbox, forcedQuanx := 0, 0
	userConfigured := 0
	if profile.AssignForcedPortable {
		forcedPortable = 1
	}
	if profile.AssignForcedMihomo {
		forcedMihomo = 1
	}
	if profile.AssignForcedSingbox {
		forcedSingbox = 1
	}
	if profile.AssignForcedQuanX {
		forcedQuanx = 1
	}
	if profile.UserConfigured {
		userConfigured = 1
	}
	_, err := s.conn.ExecContext(ctx, `INSERT INTO user_subscription_profiles
		(user_id, mode, preset, categories, portable_template_id, mihomo_template_id,
		 singbox_template_id, quanx_template_id, assigned_portable_template_id, assigned_mihomo_template_id,
		 assigned_singbox_template_id, assigned_quanx_template_id,
		 assigned_suggested_categories, disable_region_groups, user_configured,
		 assign_forced_portable, assign_forced_mihomo,
		 assign_forced_singbox, assign_forced_quanx, generation_status, generation_error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', CURRENT_TIMESTAMP)
		ON CONFLICT(user_id) DO UPDATE SET mode=excluded.mode, preset=excluded.preset,
		categories=excluded.categories, portable_template_id=excluded.portable_template_id,
		mihomo_template_id=excluded.mihomo_template_id, singbox_template_id=excluded.singbox_template_id,
		quanx_template_id=excluded.quanx_template_id,
		assigned_portable_template_id=excluded.assigned_portable_template_id,
		assigned_mihomo_template_id=excluded.assigned_mihomo_template_id,
		assigned_singbox_template_id=excluded.assigned_singbox_template_id,
		assigned_quanx_template_id=excluded.assigned_quanx_template_id,
		assigned_suggested_categories=excluded.assigned_suggested_categories,
		disable_region_groups=excluded.disable_region_groups,
		user_configured=excluded.user_configured,
		assign_forced_portable=excluded.assign_forced_portable,
		assign_forced_mihomo=excluded.assign_forced_mihomo,
		assign_forced_singbox=excluded.assign_forced_singbox,
		assign_forced_quanx=excluded.assign_forced_quanx,
		generation_status=excluded.generation_status,
		generation_error='', updated_at=CURRENT_TIMESTAMP`,
		profile.UserID, profile.Mode, profile.Preset, profile.CategoriesJSON,
		profile.PortableTemplateID, profile.MihomoTemplateID, profile.SingboxTemplateID,
		profile.QuanXTemplateID, profile.AssignedPortableTemplateID, profile.AssignedMihomoTemplateID,
		profile.AssignedSingboxTemplateID, profile.AssignedQuanXTemplateID,
		profile.AssignedSuggestedCategories, profile.DisableRegionGroups, userConfigured,
		forcedPortable, forcedMihomo, forcedSingbox, forcedQuanx, profile.GenerationStatus)
	if err != nil {
		return fmt.Errorf("save user subscription profile: %w", err)
	}
	return nil
}

// ValidateSubscriptionProfileTemplates 校验用户自选（用户级）模板槽位：模板存在、
// 类型匹配且有缓存内容。panel 与 sub 的配置入口共用。
func (s *Store) ValidateSubscriptionProfileTemplates(ctx context.Context, profile SubscriptionProfile) error {
	selections := []struct {
		id    string
		kinds map[string]bool
	}{
		{profile.PortableTemplateID, map[string]bool{"portable": true, "acl4ssr": true}},
		{profile.MihomoTemplateID, map[string]bool{"mihomo": true}},
		{profile.SingboxTemplateID, map[string]bool{"singbox": true}},
		{profile.QuanXTemplateID, map[string]bool{"quanx": true}},
	}
	for _, selection := range selections {
		id, kinds := selection.id, selection.kinds
		if id == "" {
			continue
		}
		template, err := s.SubscriptionTemplateByID(ctx, id)
		if err != nil {
			return fmt.Errorf("订阅模板 %q 不存在", id)
		}
		if !kinds[template.Kind] {
			return fmt.Errorf("订阅模板 %q 类型不匹配", template.Name)
		}
		if strings.TrimSpace(template.Content) == "" {
			return fmt.Errorf("订阅模板 %q 尚无有效缓存", template.Name)
		}
	}
	return nil
}

func (s *Store) SetSubscriptionGenerationError(ctx context.Context, userID int64, message string) error {
	// A failed proposal leaves the published configuration and its status intact.
	if subscriptionPublicationFromContext(ctx, userID) != nil {
		return nil
	}
	profile, err := s.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		return err
	}
	profile.GenerationStatus = SubscriptionGenerationError
	if err := s.SaveUserSubscriptionProfile(ctx, profile); err != nil {
		return err
	}
	_, err = s.conn.ExecContext(ctx, `UPDATE user_subscription_profiles SET generation_error = ? WHERE user_id = ?`, message, userID)
	return err
}

func (s *Store) PublishSubscriptionSnapshot(
	ctx context.Context,
	userID int64,
	sourceLabel, sourceSHA string,
	files map[string]SubscriptionFile,
	rules []SubscriptionRuleFile,
	warnings []string,
) (SubscriptionSnapshotStatus, error) {
	return s.publishSubscriptionSnapshot(ctx, userID, sourceLabel, sourceSHA, "", files, rules, warnings)
}

// PublishSubscriptionSnapshotWithBaseURL 与 PublishSubscriptionSnapshot 相同，
// 并记录本次发布的 baseURL：按需渲染 -pre 预览时保持与正式发布完全一致的远程
// 规则地址。
func (s *Store) PublishSubscriptionSnapshotWithBaseURL(
	ctx context.Context,
	userID int64,
	sourceLabel, sourceSHA, baseURL string,
	files map[string]SubscriptionFile,
	rules []SubscriptionRuleFile,
	warnings []string,
) (SubscriptionSnapshotStatus, error) {
	return s.publishSubscriptionSnapshot(ctx, userID, sourceLabel, sourceSHA, baseURL, files, rules, warnings)
}

func (s *Store) publishSubscriptionSnapshot(
	ctx context.Context,
	userID int64,
	sourceLabel, sourceSHA, baseURL string,
	files map[string]SubscriptionFile,
	rules []SubscriptionRuleFile,
	warnings []string,
) (SubscriptionSnapshotStatus, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	defer tx.Rollback()
	warningsJSON := ""
	if len(warnings) > 0 {
		encoded, err := json.Marshal(warnings)
		if err != nil {
			return SubscriptionSnapshotStatus{}, err
		}
		warningsJSON = string(encoded)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) + 1 FROM subscription_snapshots WHERE user_id = ?`, userID).Scan(&revision); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO subscription_snapshots
		(user_id, revision, source_label, source_sha256, warnings, base_url) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, revision, sourceLabel, sourceSHA, warningsJSON, baseURL)
	if err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("insert subscription snapshot: %w", err)
	}
	snapshotID, err := res.LastInsertId()
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	for format, file := range files {
		digest, err := insertSubscriptionContentBlobTx(ctx, tx, file.Content)
		if err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("store %s subscription blob: %w", format, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO subscription_files
			(snapshot_id, format, content_type, content, content_sha256) VALUES (?, ?, ?, X'', ?)`,
			snapshotID, format, file.ContentType, digest); err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("insert %s subscription file: %w", format, err)
		}
	}
	for _, rule := range rules {
		digest, err := insertSubscriptionContentBlobTx(ctx, tx, rule.Content)
		if err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("store %s/%s subscription rule blob: %w", rule.Format, rule.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO subscription_rule_files
			(snapshot_id, name, format, source_sha256, content_type, content, content_sha256)
			VALUES (?, ?, ?, ?, ?, X'', ?)`,
			snapshotID, rule.Name, rule.Format, rule.SourceSHA256, rule.ContentType, digest); err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("insert %s/%s subscription rule: %w", rule.Format, rule.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO published_subscription_snapshots
		(user_id, snapshot_id, published_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(user_id) DO UPDATE SET snapshot_id=excluded.snapshot_id, published_at=CURRENT_TIMESTAMP`,
		userID, snapshotID); err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("publish subscription snapshot: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_subscription_profiles
		(user_id, mode, preset, categories, generation_status) VALUES (?, 'suggested', 'balanced', ?, 'ready')
		ON CONFLICT(user_id) DO UPDATE SET generation_status='ready', generation_error='', updated_at=CURRENT_TIMESTAMP`,
		userID, defaultSubscriptionProfile(userID).CategoriesJSON); err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("mark subscription ready: %w", err)
	}
	// 旧快照保留最近两条（revision 与 revision-1）；更旧快照连同 <format>-pre
	// 历史行一并清理。先收集即将失去引用的 blob 摘要，删除后只对这些候选做
	// 引用计数回收（O(变更文件数)，不做全表扫描）。
	candidates, err := subscriptionBlobCandidatesTx(ctx, tx, userID, snapshotID, revision-1)
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_rule_files WHERE snapshot_id IN
		(SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ? AND revision < ?)`,
		userID, snapshotID, revision-1); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_files WHERE
		(snapshot_id IN (SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ? AND revision < ?))
		OR (format LIKE '%-pre' AND snapshot_id IN (SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ?))`,
		userID, snapshotID, revision-1, userID, snapshotID); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_snapshots
		WHERE user_id = ? AND id != ? AND revision < ?`, userID, snapshotID, revision-1); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if err := pruneCandidateSubscriptionBlobsTx(ctx, tx, candidates); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if err := subscriptionPublicationFromContext(ctx, userID).complete(ctx, tx); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if err := tx.Commit(); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	now := time.Now().UTC()
	return SubscriptionSnapshotStatus{
		Status: SubscriptionGenerationReady, Revision: revision, SourceLabel: sourceLabel, GeneratedAt: &now,
	}, nil
}

func subscriptionContentDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// insertSubscriptionContentBlobTx 内容寻址写入：相同 SHA-256 在 DB 中只保留一份。
func insertSubscriptionContentBlobTx(ctx context.Context, tx sqlTx, content []byte) (string, error) {
	digest := subscriptionContentDigest(content)
	if _, err := tx.ExecContext(ctx, `INSERT INTO subscription_content_blobs
		(sha256, content, size_bytes, created_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(sha256) DO NOTHING`, digest, content, len(content)); err != nil {
		return "", err
	}
	return digest, nil
}

// subscriptionBlobCandidatesTx 收集即将随旧快照/旧 -pre 行删除而可能失去引用的
// content_sha256 候选（旧内联行 content_sha256=” 不参与）。
func subscriptionBlobCandidatesTx(ctx context.Context, tx sqlTx, userID, snapshotID, staleBefore int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT content_sha256 FROM (
		SELECT content_sha256 FROM subscription_files
			WHERE content_sha256 != '' AND (
				snapshot_id IN (SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ? AND revision < ?)
				OR (format LIKE '%-pre' AND snapshot_id IN (SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ?))
			)
		UNION
		SELECT content_sha256 FROM subscription_rule_files
			WHERE content_sha256 != '' AND snapshot_id IN
				(SELECT id FROM subscription_snapshots WHERE user_id = ? AND id != ? AND revision < ?)
	)`, userID, snapshotID, staleBefore, userID, snapshotID, userID, snapshotID, staleBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, err
		}
		candidates = append(candidates, digest)
	}
	return candidates, rows.Err()
}

// pruneCandidateSubscriptionBlobsTx 仅删除候选集合中已不被任何快照文件、规则
// 文件或规则编译缓存引用的 blob（并发读取方在单条 SQL 内完成 JOIN，且写事务
// 与发布事务串行，不会误删仍在引用的内容）。
func pruneCandidateSubscriptionBlobsTx(ctx context.Context, tx sqlTx, candidates []string) error {
	if len(candidates) == 0 {
		return nil
	}
	for start := 0; start < len(candidates); start += 400 {
		end := start + 400
		if end > len(candidates) {
			end = len(candidates)
		}
		chunk := candidates[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk))
		for i, digest := range chunk {
			placeholders[i] = "?"
			args = append(args, digest)
		}
		query := `DELETE FROM subscription_content_blobs
			WHERE sha256 IN (` + strings.Join(placeholders, ",") + `)
			AND NOT EXISTS (SELECT 1 FROM subscription_files f WHERE f.content_sha256 = subscription_content_blobs.sha256)
			AND NOT EXISTS (SELECT 1 FROM subscription_rule_files r WHERE r.content_sha256 = subscription_content_blobs.sha256)
			AND NOT EXISTS (SELECT 1 FROM device_subscription_files df WHERE df.content_sha256 = subscription_content_blobs.sha256)
			AND NOT EXISTS (SELECT 1 FROM device_subscription_rule_files dr WHERE dr.content_sha256 = subscription_content_blobs.sha256)
			AND NOT EXISTS (SELECT 1 FROM subscription_rule_artifact_cache c WHERE c.content_sha256 = subscription_content_blobs.sha256)`
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("prune subscription content blobs: %w", err)
		}
	}
	return nil
}

// PruneOrphanSubscriptionBlobs 安全垃圾回收：清理不再被任何订阅文件/规则文件/
// 规则编译缓存引用的孤儿 blob；同时淘汰已无模板规则且无快照引用的规则编译缓存
// 条目；传入 currentRenderVersion 时同时淘汰旧渲染版本的规则编译缓存（旧版本
// 缓存永不再被当前进程使用，其 blob 仍被规则快照引用时由下面的 NOT EXISTS 保留）。
// minAge > 0 时只清理早于该时长的 blob（额外宽限期），minAge == 0 立即清理。
func (s *Store) PruneOrphanSubscriptionBlobs(ctx context.Context, minAge time.Duration, currentRenderVersion ...string) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if len(currentRenderVersion) > 0 && currentRenderVersion[0] != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_rule_artifact_cache
			WHERE render_version != ?`, currentRenderVersion[0]); err != nil {
			return 0, fmt.Errorf("prune stale render version rule artifact cache: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_rule_artifact_cache
		WHERE NOT EXISTS (SELECT 1 FROM subscription_rule_files rf
			WHERE rf.source_sha256 = subscription_rule_artifact_cache.source_sha256)
		AND NOT EXISTS (SELECT 1 FROM device_subscription_rule_files drf
			WHERE drf.source_sha256 = subscription_rule_artifact_cache.source_sha256)
		AND NOT EXISTS (SELECT 1 FROM subscription_template_rules tr
			WHERE tr.content_sha256 = subscription_rule_artifact_cache.source_sha256)`); err != nil {
		return 0, fmt.Errorf("prune subscription rule artifact cache: %w", err)
	}
	query := `DELETE FROM subscription_content_blobs
		WHERE NOT EXISTS (SELECT 1 FROM subscription_files f WHERE f.content_sha256 = subscription_content_blobs.sha256)
		AND NOT EXISTS (SELECT 1 FROM subscription_rule_files r WHERE r.content_sha256 = subscription_content_blobs.sha256)
		AND NOT EXISTS (SELECT 1 FROM device_subscription_files df WHERE df.content_sha256 = subscription_content_blobs.sha256)
		AND NOT EXISTS (SELECT 1 FROM device_subscription_rule_files dr WHERE dr.content_sha256 = subscription_content_blobs.sha256)
		AND NOT EXISTS (SELECT 1 FROM subscription_rule_artifact_cache c WHERE c.content_sha256 = subscription_content_blobs.sha256)`
	args := []any{}
	if minAge > 0 {
		cutoff := time.Now().UTC().Add(-minAge).Format("2006-01-02 15:04:05")
		query += ` AND created_at <= ?`
		args = append(args, cutoff)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("prune orphan subscription blobs: %w", err)
	}
	deleted, _ := result.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

// SubscriptionRuleArtifact 是规则产物编译结果的内容寻址缓存条目。
type SubscriptionRuleArtifact struct {
	SourceSHA256  string
	RenderVersion string
	Format        string
	ContentType   string
	Content       []byte
	ContentSHA256 string
}

// SubscriptionRuleArtifacts 读取某规则输入摘要与渲染器版本的 DB 编译缓存
// （含三格式产物）；不同 render_version 互不命中，避免规则渲染升级后复用陈旧产物。
func (s *Store) SubscriptionRuleArtifacts(ctx context.Context, sourceSHA256, renderVersion string) (map[string]SubscriptionRuleArtifact, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT c.source_sha256, c.render_version, c.format, c.content_type,
		c.content_sha256, b.content, b.size_bytes
		FROM subscription_rule_artifact_cache c
		LEFT JOIN subscription_content_blobs b ON b.sha256 = c.content_sha256
		WHERE c.source_sha256 = ? AND c.render_version = ?`, sourceSHA256, renderVersion)
	if err != nil {
		return nil, fmt.Errorf("query subscription rule artifact cache: %w", err)
	}
	defer rows.Close()
	out := map[string]SubscriptionRuleArtifact{}
	for rows.Next() {
		var artifact SubscriptionRuleArtifact
		var content []byte
		var size sql.NullInt64
		if err := rows.Scan(&artifact.SourceSHA256, &artifact.RenderVersion, &artifact.Format, &artifact.ContentType,
			&artifact.ContentSHA256, &content, &size); err != nil {
			return nil, err
		}
		if !size.Valid {
			// blob 已被回收的缓存项视作未命中，由调用方重新编译修复。
			continue
		}
		artifact.Content = content
		out[artifact.Format] = artifact
	}
	return out, rows.Err()
}

// SaveSubscriptionRuleArtifacts 把规则编译产物按输入摘要与渲染器版本写入 DB
// 内容寻址缓存。
func (s *Store) SaveSubscriptionRuleArtifacts(ctx context.Context, sourceSHA256, renderVersion string, artifacts []SubscriptionRuleArtifact) error {
	if len(artifacts) == 0 {
		return nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	candidates := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		digest, err := insertSubscriptionContentBlobTx(ctx, tx, artifact.Content)
		if err != nil {
			return fmt.Errorf("store rule artifact blob: %w", err)
		}
		var previous string
		err = tx.QueryRowContext(ctx, `SELECT content_sha256 FROM subscription_rule_artifact_cache
			WHERE source_sha256 = ? AND render_version = ? AND format = ?`,
			sourceSHA256, renderVersion, artifact.Format).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if previous != "" && previous != digest {
			candidates = append(candidates, previous)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO subscription_rule_artifact_cache
			(source_sha256, render_version, format, content_sha256, content_type, created_at)
			VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(source_sha256, render_version, format) DO UPDATE SET
				content_sha256 = excluded.content_sha256,
				content_type = excluded.content_type,
				created_at = CURRENT_TIMESTAMP`,
			sourceSHA256, renderVersion, artifact.Format, digest, artifact.ContentType); err != nil {
			return fmt.Errorf("save rule artifact cache: %w", err)
		}
	}
	if err := pruneCandidateSubscriptionBlobsTx(ctx, tx, candidates); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SubscriptionRuleFile(
	ctx context.Context, userID int64, version, format, name string,
) (SubscriptionRuleFile, error) {
	var file SubscriptionRuleFile
	var contentSHA string
	var blobSHA sql.NullString
	err := s.conn.QueryRowContext(ctx, `SELECT rf.snapshot_id, sn.revision, rf.name, rf.format,
		rf.source_sha256, rf.content_type,
		CASE WHEN rf.content_sha256 != '' THEN b.content ELSE rf.content END,
		rf.content_sha256, b.sha256, sn.generated_at FROM subscription_snapshots sn
		JOIN subscription_rule_files rf ON rf.snapshot_id=sn.id
		LEFT JOIN subscription_content_blobs b ON b.sha256 = rf.content_sha256
		WHERE sn.user_id=? AND rf.source_sha256=? AND rf.format=? AND rf.name=?
		ORDER BY sn.revision DESC LIMIT 1`,
		userID, version, format, name).Scan(&file.SnapshotID, &file.Revision, &file.Name,
		&file.Format, &file.SourceSHA256, &file.ContentType, &file.Content, &contentSHA, &blobSHA, &file.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriptionRuleFile{}, ErrNotFound
	}
	if err != nil {
		return SubscriptionRuleFile{}, fmt.Errorf("query subscription rule file: %w", err)
	}
	if contentSHA != "" && !blobSHA.Valid {
		return SubscriptionRuleFile{}, fmt.Errorf("subscription rule content blob %s is missing", contentSHA)
	}
	return file, nil
}

// subscriptionPreRenderer 按 Store 实例保存 -pre 按需渲染回调（sub.New 注入）；
// 实例字段在 Store.Close() 时置空，避免包级 map 泄漏 *Store / *Server 引用。
type subscriptionPreRenderer struct {
	mu sync.RWMutex
	fn func(ctx context.Context, userID int64, format string) (SubscriptionFile, error)
}

func (r *subscriptionPreRenderer) set(renderer func(ctx context.Context, userID int64, format string) (SubscriptionFile, error)) {
	r.mu.Lock()
	r.fn = renderer
	r.mu.Unlock()
}

func (r *subscriptionPreRenderer) get() func(ctx context.Context, userID int64, format string) (SubscriptionFile, error) {
	r.mu.RLock()
	renderer := r.fn
	r.mu.RUnlock()
	return renderer
}

func (r *subscriptionPreRenderer) clear() { r.set(nil) }

// SetSubscriptionPreRenderer 注册 -pre 订阅文件按需渲染器：当当前快照没有旧版
// 落盘的 <format>-pre 行时，PublishedSubscriptionFile 回调渲染器实时生成，保持
// 面板预览 API 与公共 -pre 路径的兼容。仅作用于当前 Store 实例。
func (s *Store) SetSubscriptionPreRenderer(renderer func(ctx context.Context, userID int64, format string) (SubscriptionFile, error)) {
	s.preRenderer.set(renderer)
}

func (s *Store) PublishedSubscriptionFile(ctx context.Context, userID int64, format string) (SubscriptionFile, error) {
	var file SubscriptionFile
	var warningsJSON string
	var contentSHA string
	var blobSHA sql.NullString
	err := s.conn.QueryRowContext(ctx, `SELECT f.snapshot_id, sn.revision, f.format, f.content_type,
		CASE WHEN f.content_sha256 != '' THEN b.content ELSE f.content END,
		f.content_sha256, b.sha256, COALESCE(sn.warnings, ''), sn.generated_at
		FROM published_subscription_snapshots p
		JOIN subscription_snapshots sn ON sn.id = p.snapshot_id
		JOIN subscription_files f ON f.snapshot_id = sn.id
		LEFT JOIN subscription_content_blobs b ON b.sha256 = f.content_sha256
		WHERE p.user_id = ? AND f.format = ?`, userID, format).Scan(
		&file.SnapshotID, &file.Revision, &file.Format, &file.ContentType, &file.Content,
		&contentSHA, &blobSHA, &warningsJSON, &file.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		if base, ok := strings.CutSuffix(format, "-pre"); ok {
			if renderer := s.preRenderer.get(); renderer != nil {
				return renderer(ctx, userID, base)
			}
		}
		return SubscriptionFile{}, ErrNotFound
	}
	if err != nil {
		return SubscriptionFile{}, fmt.Errorf("query published subscription file: %w", err)
	}
	if contentSHA != "" && !blobSHA.Valid {
		return SubscriptionFile{}, fmt.Errorf("subscription content blob %s is missing", contentSHA)
	}
	if warningsJSON != "" {
		_ = json.Unmarshal([]byte(warningsJSON), &file.Warnings)
	}
	return file, nil
}

func (s *Store) SubscriptionSnapshotStatus(ctx context.Context, userID int64) (SubscriptionSnapshotStatus, error) {
	profile, err := s.UserSubscriptionProfile(ctx, userID)
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	status := SubscriptionSnapshotStatus{Status: profile.GenerationStatus, Error: profile.GenerationError}
	err = s.conn.QueryRowContext(ctx, `SELECT sn.revision, sn.source_label, sn.generated_at
		FROM published_subscription_snapshots p JOIN subscription_snapshots sn ON sn.id=p.snapshot_id
		WHERE p.user_id=?`, userID).Scan(&status.Revision, &status.SourceLabel, &status.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return status, nil
	}
	return status, err
}

func (s *Store) SubscriptionUserIDsForNode(ctx context.Context, nodeID int64) ([]int64, error) {
	return querySubscriptionUserIDs(ctx, s.conn, `SELECT user_id FROM user_nodes WHERE node_id=? ORDER BY user_id`, nodeID)
}

// SubscriptionUserIDsGenerationErrored 返回订阅生成处于错误状态的用户（启动对账
// 用：每次启动无条件重发布，底层故障修复后重启即自愈）。
func (s *Store) SubscriptionUserIDsGenerationErrored(ctx context.Context) ([]int64, error) {
	return querySubscriptionUserIDs(ctx, s.conn,
		`SELECT user_id FROM user_subscription_profiles WHERE generation_status='error' ORDER BY user_id`)
}

func (s *Store) SubscriptionUserIDsForChain(ctx context.Context, chainID int64) ([]int64, error) {
	return querySubscriptionUserIDs(ctx, s.conn, `SELECT user_id FROM (
		SELECT user_id FROM user_chain_assignments WHERE chain_id=?
		UNION SELECT un.user_id FROM user_nodes un
			JOIN chains c ON c.service_node_id=un.node_id WHERE c.id=?
		UNION SELECT ugm.user_id FROM user_group_members ugm
			JOIN user_group_links ugl ON ugl.user_group_id = ugm.user_group_id
			JOIN link_group_chains lgc ON lgc.group_id = ugl.link_group_id
			WHERE lgc.chain_id=?) ORDER BY user_id`, chainID, chainID, chainID)
}

func (s *Store) SubscriptionUserIDsForEndpoint(ctx context.Context, endpointID int64) ([]int64, error) {
	return querySubscriptionUserIDs(ctx, s.conn, `SELECT user_id FROM (
		SELECT DISTINCT a.user_id FROM user_chain_assignments a
			JOIN chains c ON c.id=a.chain_id
			WHERE c.endpoint_id=? AND c.deleted_at IS NULL
		UNION SELECT DISTINCT ugm.user_id FROM user_group_members ugm
			JOIN user_group_links ugl ON ugl.user_group_id = ugm.user_group_id
			JOIN link_group_chains lgc ON lgc.group_id = ugl.link_group_id
			JOIN chains c ON c.id = lgc.chain_id
			WHERE c.endpoint_id=? AND c.deleted_at IS NULL) ORDER BY user_id`, endpointID, endpointID)
}

func (s *Store) SubscriptionUserIDsForServer(ctx context.Context, serverID int64) ([]int64, error) {
	direct, err := querySubscriptionUserIDs(ctx, s.conn, `SELECT DISTINCT un.user_id FROM user_nodes un
		JOIN nodes n ON n.id=un.node_id WHERE n.server_id=?`, serverID)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(direct))
	for _, id := range direct {
		seen[id] = true
	}
	rows, err := s.conn.QueryContext(ctx, `SELECT c.id, r.snapshot FROM chains c
		JOIN chain_revisions r ON r.id=c.published_revision_id WHERE c.published_revision_id != 0`)
	if err != nil {
		return nil, err
	}
	type affectedChain struct {
		chainID       int64
		serviceNodeID int64
	}
	var affectedChains []affectedChain
	for rows.Next() {
		var chainID int64
		var raw string
		if err := rows.Scan(&chainID, &raw); err != nil {
			return nil, err
		}
		var snapshot struct {
			ServiceNodeID   int64 `json:"service_node_id"`
			ServiceServerID int64 `json:"service_server_id"`
			Hops            []struct {
				ServerID int64 `json:"server_id"`
			} `json:"hops"`
		}
		if json.Unmarshal([]byte(raw), &snapshot) != nil {
			continue
		}
		affected := snapshot.ServiceServerID == serverID
		for _, hop := range snapshot.Hops {
			affected = affected || hop.ServerID == serverID
		}
		if !affected {
			continue
		}
		affectedChains = append(affectedChains, affectedChain{chainID: chainID, serviceNodeID: snapshot.ServiceNodeID})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, chain := range affectedChains {
		for _, query := range []struct {
			text string
			arg  int64
		}{
			{`SELECT user_id FROM user_chain_assignments WHERE chain_id=?`, chain.chainID},
			{`SELECT user_id FROM user_nodes WHERE node_id=?`, chain.serviceNodeID},
			{`SELECT DISTINCT ugm.user_id FROM user_group_members ugm
				JOIN user_group_links ugl ON ugl.user_group_id = ugm.user_group_id
				JOIN link_group_chains lgc ON lgc.group_id = ugl.link_group_id
				WHERE lgc.chain_id=?`, chain.chainID},
		} {
			ids, err := querySubscriptionUserIDs(ctx, s.conn, query.text, query.arg)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				seen[id] = true
			}
		}
	}
	out := make([]int64, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func querySubscriptionUserIDs(ctx context.Context, q queryer, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) ListSubscriptionTemplates(ctx context.Context) ([]SubscriptionTemplate, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT id, name, kind, origin, source_url, content, content_sha256,
		license, readonly, fetched_at, last_attempt_at, last_error, created_at, updated_at
		FROM subscription_templates ORDER BY readonly DESC, name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubscriptionTemplate
	for rows.Next() {
		template, err := scanSubscriptionTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, template)
	}
	return out, rows.Err()
}

func (s *Store) SubscriptionTemplateByID(ctx context.Context, id string) (SubscriptionTemplate, error) {
	template, err := scanSubscriptionTemplate(s.conn.QueryRowContext(ctx, `SELECT id, name, kind, origin,
		source_url, content, content_sha256, license, readonly, fetched_at, last_attempt_at, last_error,
		created_at, updated_at FROM subscription_templates WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriptionTemplate{}, ErrNotFound
	}
	return template, err
}

type scanner interface{ Scan(...any) error }

func scanSubscriptionTemplate(row scanner) (SubscriptionTemplate, error) {
	var template SubscriptionTemplate
	var readonly int
	var fetched, attempted sql.NullTime
	err := row.Scan(&template.ID, &template.Name, &template.Kind, &template.Origin, &template.SourceURL,
		&template.Content, &template.ContentSHA256, &template.License, &readonly, &fetched, &attempted,
		&template.LastError, &template.CreatedAt, &template.UpdatedAt)
	if err != nil {
		return SubscriptionTemplate{}, err
	}
	template.Readonly = readonly != 0
	if fetched.Valid {
		template.FetchedAt = &fetched.Time
	}
	if attempted.Valid {
		template.LastAttemptAt = &attempted.Time
	}
	return template, nil
}

func (s *Store) UpsertSubscriptionTemplate(ctx context.Context, template SubscriptionTemplate) error {
	return s.UpsertSubscriptionTemplateWithRules(ctx, template, nil, false)
}

// UpsertSubscriptionTemplateWithRules atomically updates a template and its
// complete referenced-rule cache when replaceRules is true.
func (s *Store) UpsertSubscriptionTemplateWithRules(
	ctx context.Context, template SubscriptionTemplate, rules []SubscriptionTemplateRule, replaceRules bool,
) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	readonly := 0
	if template.Readonly {
		readonly = 1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO subscription_templates
		(id, name, kind, origin, source_url, content, content_sha256, license, readonly,
		 fetched_at, last_attempt_at, last_error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, origin=excluded.origin,
		source_url=excluded.source_url, content=excluded.content, content_sha256=excluded.content_sha256,
		license=excluded.license, readonly=excluded.readonly, fetched_at=excluded.fetched_at,
		last_attempt_at=excluded.last_attempt_at, last_error=excluded.last_error, updated_at=CURRENT_TIMESTAMP`,
		template.ID, template.Name, template.Kind, template.Origin, template.SourceURL, template.Content,
		template.ContentSHA256, template.License, readonly, template.FetchedAt, template.LastAttemptAt,
		template.LastError)
	if err != nil {
		return err
	}
	if replaceRules {
		if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_template_rules WHERE template_id=?`, template.ID); err != nil {
			return err
		}
		for _, rule := range rules {
			if _, err := tx.ExecContext(ctx, `INSERT INTO subscription_template_rules
				(template_id, template_sha256, name, source_url, content, content_sha256)
				VALUES (?, ?, ?, ?, ?, ?)`, template.ID, rule.TemplateSHA256, rule.Name,
				rule.SourceURL, rule.Content, rule.ContentSHA256); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) SubscriptionTemplateRules(ctx context.Context, templateID, templateSHA string) ([]SubscriptionTemplateRule, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT template_id, template_sha256, name, source_url,
		content, content_sha256 FROM subscription_template_rules
		WHERE template_id=? AND template_sha256=? ORDER BY name`, templateID, templateSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []SubscriptionTemplateRule
	for rows.Next() {
		var rule SubscriptionTemplateRule
		if err := rows.Scan(&rule.TemplateID, &rule.TemplateSHA256, &rule.Name,
			&rule.SourceURL, &rule.Content, &rule.ContentSHA256); err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

func (s *Store) EnsureSubscriptionTemplate(ctx context.Context, template SubscriptionTemplate) error {
	readonly := 0
	if template.Readonly {
		readonly = 1
	}
	_, err := s.conn.ExecContext(ctx, `INSERT INTO subscription_templates
		(id, name, kind, origin, source_url, content, content_sha256, license, readonly)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind,
		origin=excluded.origin, source_url=excluded.source_url,
		content=CASE WHEN excluded.origin='builtin' THEN excluded.content ELSE subscription_templates.content END,
		content_sha256=CASE WHEN excluded.origin='builtin' THEN excluded.content_sha256 ELSE subscription_templates.content_sha256 END,
		license=excluded.license, readonly=excluded.readonly, updated_at=CURRENT_TIMESTAMP`,
		template.ID, template.Name, template.Kind, template.Origin, template.SourceURL,
		template.Content, template.ContentSHA256, template.License, readonly)
	return err
}

func (s *Store) DeleteSubscriptionTemplate(ctx context.Context, id string) error {
	var refs int
	if err := s.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_subscription_profiles WHERE
		portable_template_id=? OR mihomo_template_id=? OR singbox_template_id=? OR quanx_template_id=?
		OR assigned_portable_template_id=? OR assigned_mihomo_template_id=? OR assigned_singbox_template_id=? OR assigned_quanx_template_id=?`,
		id, id, id, id, id, id, id, id).Scan(&refs); err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("template is used by %d user profiles", refs)
	}
	// 默认级模板同样受保护：删除会让回落用户失去兜底配置。
	if cfg, err := s.SubscriptionDefaultConfig(ctx); err == nil && cfg.PortableTemplateID == id {
		return fmt.Errorf("template is used by the subscription default config")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM subscription_template_rules WHERE template_id=?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM subscription_templates WHERE id=? AND readonly=0`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}
