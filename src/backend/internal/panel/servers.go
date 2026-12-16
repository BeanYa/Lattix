package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"lattix/backend/internal/external"
	"lattix/backend/internal/progress"
	"lattix/backend/internal/store"
	"lattix/backend/internal/ws"
	"lattix/shared"
)

// serverObserveStages 是服务器重建/修复/清理共用观察的阶段定义。
var serverObserveStages = []progress.Stage{
	{Key: "db", Label: "校验并写入数据库"},
	{Key: "dispatch", Label: "下发命令"},
	{Key: "ack", Label: "等待 agent 回执"},
}

// metricsDTO 是主机指标的 API 表示（§13）。
type metricsDTO struct {
	Load1            float64  `json:"load1"`
	Load5            float64  `json:"load5"`
	Load15           float64  `json:"load15"`
	CPUPercent       *float64 `json:"cpu_percent"`
	MemTotal         uint64   `json:"mem_total"`
	MemUsed          uint64   `json:"mem_used"`
	DiskTotal        uint64   `json:"disk_total"`
	DiskUsed         uint64   `json:"disk_used"`
	NetworkInterface string   `json:"network_interface"`
	NetworkTXBytes   uint64   `json:"network_tx_bytes"`
	NetworkRXBytes   uint64   `json:"network_rx_bytes"`
	NetworkTXBPS     *float64 `json:"network_tx_bps"`
	NetworkRXBPS     *float64 `json:"network_rx_bps"`
	UptimeSeconds    uint64   `json:"uptime_seconds"`
	LatencyMS        *float64 `json:"latency_ms"`
	UpdatedAt        string   `json:"updated_at"`
}

// Agent 设置同步状态（serverDTO.agent_settings_status 取值，仿 store.BillingAssumedValid 常量先例收口）。
const (
	settingsStatusPending = "pending"
	settingsStatusFailed  = "failed"
	settingsStatusSynced  = "synced"
)

// serverBanWatchDTO 是服务器 Ban 观察状态的 API 表示（§告警分类 Ban告警）。
type serverBanWatchDTO struct {
	State      string     `json:"state"`               // normal|suspected|banned|recovering
	LossStreak int64      `json:"loss_streak"`         // 连续三网 100% 丢包轮次
	BannedAt   *time.Time `json:"banned_at,omitempty"` // 判定已被 Ban 的时刻
}

// serverDTO 是服务器对象的 API 表示。
type serverDTO struct {
	ID                           int64                  `json:"id"`
	Alias                        string                 `json:"alias"`
	ConnectionState              string                 `json:"connection_state"`
	SessionID                    string                 `json:"session_id,omitempty"`
	SessionKind                  string                 `json:"session_kind,omitempty"`
	LastConnectedAt              *time.Time             `json:"last_connected_at"`
	LastDisconnectedAt           *time.Time             `json:"last_disconnected_at"`
	LastReconnectedAt            *time.Time             `json:"last_reconnected_at"`
	ReconnectCount               int64                  `json:"reconnect_count"`
	LastDisconnectReason         string                 `json:"last_disconnect_reason"`
	LastSeenAt                   *time.Time             `json:"last_seen_at"`
	XrayVersion                  string                 `json:"xray_version"`
	AgentVersion                 string                 `json:"agent_version"`              // session.open 上报的 agent 版本
	Address                      string                 `json:"address"`                    // 默认公网地址（session.open 记录，订阅用，§9）
	Addresses                    []string               `json:"addresses"`                  // 公网地址列表（§9；首项通常为访问流学习地址，链路按跳引用）
	LearnedAddr                  string                 `json:"learned_addr"`               // 拨入学习公网地址（容器网关回退到 agent 公网网卡，§9）
	NICAddresses                 []string               `json:"nic_addresses"`              // agent 上报的网卡非回环地址（§9），编辑地址时的内置候选
	ConfigDrift                  bool                   `json:"config_drift"`               // 配置漂移标志（§17）
	MachineType                  string                 `json:"machine_type"`               // direct|nat（§21）
	AllowedPorts                 []shared.PortRange     `json:"allowed_ports"`              // NAT 可用端口段（§21），空 = 无段（仅出口档/direct）
	Tags                         []string               `json:"tags"`                       // 管理标签；按顺序供名称模板 {{TAG_n}} 使用
	CountryCode                  string                 `json:"country_code"`               // ISO 3166-1 alpha-2
	Location                     string                 `json:"location"`                   // 城市或机房位置
	NonDirect                    bool                   `json:"non_direct"`                 // 非直连（大陆不可直连）：Ban 告警巡检跳过（§告警分类）
	Kind                         string                 `json:"kind"`                       // managed|external（未托管外部直链节点）
	ExternalLink                 string                 `json:"external_link,omitempty"`    // 外部直链原文（kind=external）
	ExternalExit                 *shared.ExternalExit   `json:"external_exit,omitempty"`    // 外部出口规格（服务器编辑表单回填，管理员 API 同信任域）
	PanelLatencyMS               *int                   `json:"panel_latency_ms,omitempty"` // 面板到外部节点的 TCP 延迟（毫秒；空 = 未探测/超时）
	PanelProbedAt                *time.Time             `json:"panel_probed_at,omitempty"`  // 最近一次面板探测时间
	CustomSettings               *shared.ServerSettings `json:"custom_settings"`            // 服务器覆盖（customsetting），nil = 跟随面板默认
	EffectiveXrayVersion         string                 `json:"effective_xray_version"`     // 合并后的生效 xray 版本，空 = 未设置
	AgentSettingsStatus          string                 `json:"agent_settings_status"`
	AgentSettingsRevision        int64                  `json:"agent_settings_revision"`
	AgentSettingsDesiredRevision int64                  `json:"agent_settings_desired_revision"`
	AgentSettingsError           string                 `json:"agent_settings_error"`
	AgentSettingsReportedAt      *time.Time             `json:"agent_settings_reported_at"`
	Metrics                      *metricsDTO            `json:"metrics"` // 主机遥测最新值（§13），无数据为 null
	Billing                      *billingDTO            `json:"billing"`
	TrafficPlan                  trafficPlanDTO         `json:"traffic_plan"`
	BanWatch                     *serverBanWatchDTO     `json:"ban_watch"` // Ban 告警观察（§告警分类），null = 从未进入观察
	SortOrder                    int                    `json:"sort_order"`
	CreatedAt                    time.Time              `json:"created_at"`
}

type serverCustomSettingsValue struct {
	Revision    int64   `json:"revision"`
	XrayVersion *string `json:"xray_version,omitempty"`
}

func parseServerCustomSettings(raw string) (*serverCustomSettingsValue, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var value serverCustomSettingsValue
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, err
	}
	return &value, nil
}

func customServerSettingsFromRow(srv store.Server) *shared.ServerSettings {
	value, err := parseServerCustomSettings(srv.CustomSettings)
	if err != nil || value == nil || value.XrayVersion == nil {
		return nil
	}
	return &shared.ServerSettings{XrayVersion: value.XrayVersion}
}

func effectiveXrayVersionFrom(defaultSettings shared.ServerSettings, defaultOK bool, raw string) string {
	if !defaultOK {
		return ""
	}
	value, err := parseServerCustomSettings(raw)
	if err != nil {
		return ""
	}
	if value != nil && value.XrayVersion != nil {
		return *value.XrayVersion
	}
	if defaultSettings.XrayVersion == nil {
		return ""
	}
	return *defaultSettings.XrayVersion
}

// serverDTOPreload 是服务器 DTO 组装共享的低频只读设置快照。
type serverDTOPreload struct {
	agentSettings           shared.AgentSettings
	agentSettingsOK         bool
	defaultServerSettings   shared.ServerSettings
	defaultServerSettingsOK bool
}

// serverListSnapshot 是 /api/server/list 一次性批量加载的只读数据。
type serverListSnapshot struct {
	preload           serverDTOPreload
	billing           map[int64]store.ServerBilling
	plans             map[int64]store.ServerTrafficPlan
	planUsages        map[int64]trafficPlanUsageResult
	providers         map[int64]store.Provider
	reportingCurrency string
	rates             []store.ExchangeRate
	ratesErr          error
	customRates       []store.CustomExchangeRate
	customRatesErr    error
}

func (s *Server) loadServerDTOPreload(ctx context.Context) serverDTOPreload {
	preload := serverDTOPreload{}
	if desired, err := s.st.AgentSettings(ctx); err == nil {
		preload.agentSettings = desired
		preload.agentSettingsOK = true
	}
	if defaults, _, err := s.st.DefaultServerSettings(ctx); err == nil {
		preload.defaultServerSettings = defaults
		preload.defaultServerSettingsOK = true
	}
	return preload
}

func (s *Server) toServerDTOWithPreload(srv store.Server, preload serverDTOPreload) serverDTO {
	ranges, err := shared.ParsePortRanges(srv.AllowedPorts)
	if err != nil {
		ranges = nil // 存储值损坏不阻断列表（异常留在 servers 表）
	}
	if ranges == nil {
		ranges = []shared.PortRange{}
	}
	var nicAddrs []string
	if srv.NICAddresses != "" {
		if err := json.Unmarshal([]byte(srv.NICAddresses), &nicAddrs); err != nil {
			nicAddrs = nil // 存储值损坏不阻断列表（异常留在 servers 表）
		}
	}
	if nicAddrs == nil {
		nicAddrs = []string{}
	}
	addresses := store.ParseServerAddresses(srv.Addresses)
	if addresses == nil {
		addresses = []string{}
	}
	desiredRevision := int64(0)
	if preload.agentSettingsOK {
		desiredRevision = preload.agentSettings.Revision
	}
	settingsStatus := settingsStatusPending
	if srv.AgentSettingsError != "" {
		settingsStatus = settingsStatusFailed
	} else if srv.AgentSettingsReportedAt != nil && srv.AgentSettingsRevision == desiredRevision {
		settingsStatus = settingsStatusSynced
	}
	connection := ws.ConnectionSnapshot{State: shared.ConnectionStateNeverConnected}
	if srv.LastConnectedAt != nil {
		connection.State = shared.ConnectionStateOffline
	}
	if srv.IsExternal() {
		// 未托管外部直链节点无 Agent：连接态恒为 external（前端据此隐藏 Agent 操作）。
		connection = ws.ConnectionSnapshot{State: shared.ConnectionStateExternal}
	} else if reader, ok := s.req.(interface {
		ConnectionState(int64, bool) ws.ConnectionSnapshot
	}); ok {
		connection = reader.ConnectionState(srv.ID, srv.LastConnectedAt != nil)
	} else if s.req != nil && s.req.IsOnline(srv.ID) {
		connection.State = shared.ConnectionStateOnline
	}
	kind := srv.Kind
	if kind == "" {
		kind = store.ServerKindManaged
	}
	return serverDTO{
		ID:                           srv.ID,
		Alias:                        srv.Alias,
		ConnectionState:              connection.State,
		SessionID:                    connection.SessionID,
		SessionKind:                  connection.SessionKind,
		LastConnectedAt:              srv.LastConnectedAt,
		LastDisconnectedAt:           srv.LastDisconnectedAt,
		LastReconnectedAt:            srv.LastReconnectedAt,
		ReconnectCount:               srv.ReconnectCount,
		LastDisconnectReason:         srv.LastDisconnectReason,
		LastSeenAt:                   srv.LastSeenAt,
		XrayVersion:                  srv.XrayVersion,
		AgentVersion:                 srv.AgentVersion,
		Address:                      srv.Address,
		Addresses:                    addresses,
		LearnedAddr:                  srv.LearnedAddr,
		NICAddresses:                 nicAddrs,
		ConfigDrift:                  srv.ConfigDrift,
		MachineType:                  srv.MachineType,
		AllowedPorts:                 ranges,
		Tags:                         decodeServerTags(srv.Tags),
		CountryCode:                  srv.CountryCode,
		Location:                     srv.Location,
		NonDirect:                    srv.NonDirect,
		Kind:                         kind,
		ExternalLink:                 srv.ExternalLink,
		ExternalExit:                 srv.ParseExternalExit(),
		PanelLatencyMS:               srv.PanelLatencyMS,
		PanelProbedAt:                srv.PanelProbedAt,
		EffectiveXrayVersion:         effectiveXrayVersionFrom(preload.defaultServerSettings, preload.defaultServerSettingsOK, srv.CustomSettings),
		CustomSettings:               customServerSettingsFromRow(srv),
		AgentSettingsStatus:          settingsStatus,
		AgentSettingsRevision:        srv.AgentSettingsRevision,
		AgentSettingsDesiredRevision: desiredRevision,
		AgentSettingsError:           srv.AgentSettingsError,
		AgentSettingsReportedAt:      srv.AgentSettingsReportedAt,
		SortOrder:                    srv.SortOrder,
		CreatedAt:                    srv.CreatedAt,
	}
}

// toServerDTO 组装单个服务器 DTO（非列表路径；上下文由调用方传入）。
func (s *Server) toServerDTO(ctx context.Context, srv store.Server) serverDTO {
	return s.toServerDTOWithPreload(srv, s.loadServerDTOPreload(ctx))
}

// normalizeExternalExit 归一外部出口规格：去空白、协议缺省 http，并按协议清理无关
// 字段，保证手动填写与链接解析保存出同一份规范 JSON（编辑冲突判定依赖它）。
func normalizeExternalExit(exit shared.ExternalExit) shared.ExternalExit {
	exit.Protocol = strings.TrimSpace(exit.Protocol)
	if exit.Protocol == "" {
		exit.Protocol = shared.ProtocolHTTP
	}
	exit.Address = strings.TrimSpace(exit.Address)
	fields := []*string{&exit.UUID, &exit.Username, &exit.Password, &exit.Method, &exit.Cipher,
		&exit.Flow, &exit.Encryption, &exit.Network, &exit.Security, &exit.SNI,
		&exit.Fingerprint, &exit.PublicKey, &exit.ShortID, &exit.Path, &exit.Host,
		&exit.ServiceName, &exit.Mode}
	for _, field := range fields {
		*field = strings.TrimSpace(*field)
	}
	clearTransport := func() {
		exit.Network, exit.Security, exit.SNI, exit.Fingerprint = "", "", "", ""
		exit.PublicKey, exit.ShortID, exit.Path, exit.Host, exit.ServiceName, exit.Mode = "", "", "", "", "", ""
	}
	switch exit.Protocol {
	case shared.ProtocolSocks, shared.ProtocolHTTP:
		clearTransport()
		exit.UUID, exit.Method, exit.Cipher, exit.Flow, exit.Encryption = "", "", "", "", ""
	case shared.ProtocolShadowsocks:
		clearTransport()
		exit.UUID, exit.Username, exit.Cipher, exit.Flow, exit.Encryption = "", "", "", "", ""
	case shared.ProtocolTrojan:
		exit.UUID, exit.Username, exit.Method, exit.Cipher, exit.Encryption = "", "", "", "", ""
	case shared.ProtocolVLESS:
		exit.Username, exit.Method, exit.Cipher = "", "", ""
	case shared.ProtocolVMess:
		exit.Username, exit.Method = "", ""
	}
	return exit
}

// externalExitAlias 派生外部节点的展示名（别名留空时）：host:port > host > 外部直链。
func externalExitAlias(exit shared.ExternalExit) string {
	if exit.Address != "" && exit.Port > 0 {
		return exit.HostPort()
	}
	if exit.Address != "" {
		return exit.Address
	}
	return "外部直链"
}

// redactExternalExit 打码外部出口规格中的凭据（列表/编辑预览用；实际拨号规格
// 只存在于服务器行与链路修订快照，不经列表 API 回传）。
func redactExternalExit(exit *shared.ExternalExit) *shared.ExternalExit {
	if exit == nil {
		return nil
	}
	masked := *exit
	if masked.UUID != "" {
		masked.UUID = maskCredential(masked.UUID)
	}
	if masked.Password != "" {
		masked.Password = maskCredential(masked.Password)
	}
	masked.Username = exit.Username // 用户名非敏感（SOCKS/HTTP 需回显给管理员辨识）
	return &masked
}

func maskCredential(value string) string {
	if len(value) <= 4 {
		return "****"
	}
	return value[:2] + "****" + value[len(value)-2:]
}

func (s *Server) toServerDTOWithPlans(ctx context.Context, srv store.Server) (serverDTO, error) {
	dto := s.toServerDTO(ctx, srv)
	billing, err := s.st.ServerBillingMap(ctx)
	if err != nil {
		return dto, err
	}
	plans, err := s.st.ServerTrafficPlanMap(ctx)
	if err != nil {
		return dto, err
	}
	providers, err := s.st.ListProviders(ctx)
	if err != nil {
		return dto, err
	}
	if err := s.enrichServerBilling(ctx, &dto, billing, plans, providerMap(providers)); err != nil {
		return dto, err
	}
	return dto, nil
}

// handleListServers 处理 GET /api/server/list：一次性批量加载全部关联数据，
// 循环内纯内存组装 DTO（不逐服务器查设置/汇率/用量）。
func (s *Server) handleListServers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	servers, err := s.st.ListServers(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	metrics, err := s.st.ServerMetricsMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	billing, err := s.st.ServerBillingMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	plans, err := s.st.ServerTrafficPlanMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	providerItems, err := s.st.ListProviders(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	providers := providerMap(providerItems)
	banWatches, err := s.st.ServerBanWatchMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	preload := s.loadServerDTOPreload(ctx)
	loc := s.inspectionLocation(ctx)
	today := time.Now().In(loc)
	var daily map[int64]map[string]store.NetworkUsageTotals
	if earliest := earliestTrafficPeriodStart(plans, loc, today); earliest != "" {
		daily, err = s.st.NetworkUsageDailyRange(ctx, earliest, today.Format("2006-01-02"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	planUsages := computeTrafficUsageBatch(plans, daily, loc, today)
	hasEnabledBilling := false
	for _, b := range billing {
		if b.Enabled {
			hasEnabledBilling = true
			break
		}
	}
	snapshot := &serverListSnapshot{
		preload: preload, billing: billing, plans: plans, planUsages: planUsages, providers: providers,
		reportingCurrency: s.getSetting(ctx, store.SettingReportingCurrency),
	}
	if hasEnabledBilling {
		snapshot.rates, snapshot.ratesErr = s.st.ExchangeRates(ctx)
		snapshot.customRates, snapshot.customRatesErr = s.st.ListCustomExchangeRates(ctx)
	}
	out := make([]serverDTO, 0, len(servers))
	for _, srv := range servers {
		dto := s.toServerDTOWithPreload(srv, preload)
		if m, ok := metrics[srv.ID]; ok {
			value := toMetricsDTO(m)
			dto.Metrics = &value
		}
		if watch, ok := banWatches[srv.ID]; ok {
			dto.BanWatch = &serverBanWatchDTO{State: watch.State, LossStreak: watch.LossStreak, BannedAt: watch.BannedAt}
		}
		if err := s.enrichServerBillingFromSnapshot(&dto, snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReorderServers 处理 POST /api/server/reorder：按给定 server_ids 持久化服务器卡片显示顺序。
func (s *Server) handleReorderServers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerIDs []int64 `json:"server_ids"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.st.ReorderServers(r.Context(), req.ServerIDs); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidServerOrder):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "包含不存在的服务器")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	s.audit(r, "server.reorder", nil, nil, map[string]any{"server_ids": req.ServerIDs})
	writeJSON(w, http.StatusOK, map[string]any{"server_ids": req.ServerIDs})
}

// requireManagedServer 加载服务器并拒绝针对未托管外部直链节点的 Agent 动作
// （外部节点没有 Agent，任何下发/安装/测试/升级动作都无意义）。
func (s *Server) requireManagedServer(w http.ResponseWriter, r *http.Request, id int64) (*store.Server, bool) {
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "服务器不存在")
			return nil, false
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if srv.IsExternal() {
		writeError(w, http.StatusBadRequest, "未托管外部直链节点没有 Agent，不支持该操作")
		return nil, false
	}
	return srv, true
}

// handleParseExternalLink 处理 POST /api/server/parse-link：把外部直链解析为
// 未托管节点预览（新增/编辑服务器对话框的解析器），不落库。
func (s *Server) handleParseExternalLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Link string `json:"link"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	exit, name, err := external.Parse(req.Link)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "protocol": exit.Protocol, "address": exit.Address, "port": exit.Port,
		"transport": external.TransportSummary(exit), "exit": exit,
	})
}

// handleCreateServer 处理 POST /api/servers：生成一次性 bootstrap token 与一行安装命令（§11）。
// 机器类型与 NAT 可用端口段为面板侧元数据（§21，不下发到 agent，引导流程不变）：
// NAT 类型 address 强制必填（共享 IP 由 IDC 提供，禁用自动学习）。
func (s *Server) handleCreateServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Alias        string               `json:"alias"`
		Address      string               `json:"address"`       // 公网地址，留空自动学习（§4；NAT 必填）
		XrayVersion  string               `json:"xray_version"`  // 兼容旧客户端（仅接受字段）；安装版本取服务器生效设置
		MachineType  string               `json:"machine_type"`  // direct（默认）| nat（§21）
		AllowedPorts []shared.PortRange   `json:"allowed_ports"` // NAT 可用端口段（§21），留空 = 仅出口档
		Tags         []string             `json:"tags"`
		CountryCode  string               `json:"country_code"`
		Location     string               `json:"location"`
		NonDirect    bool                 `json:"non_direct"`    // 非直连（大陆不可直连）：Ban 告警巡检跳过
		Kind         string               `json:"kind"`          // managed（默认）| external（未托管外部直链）
		ExternalLink string               `json:"external_link"` // 外部直链原文（kind=external，可选）
		ExternalExit *shared.ExternalExit `json:"external_exit"` // 手动填写的外部出口规格（优先于 external_link）
		Billing      *billingInput        `json:"billing"`
		TrafficPlan  *trafficPlanInput    `json:"traffic_plan"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Alias = strings.TrimSpace(req.Alias)
	req.Kind = strings.TrimSpace(req.Kind)
	if req.Kind == "" {
		req.Kind = store.ServerKindManaged
	}
	if req.Kind != store.ServerKindManaged && req.Kind != store.ServerKindExternal {
		writeError(w, http.StatusBadRequest, "kind 须为 managed 或 external")
		return
	}
	req.ExternalLink = strings.TrimSpace(req.ExternalLink)
	var externalExit *shared.ExternalExit
	externalConfig := ""
	if req.Kind == store.ServerKindExternal {
		// 未托管外部直链节点：协议细节可手动填写（external_exit），也可粘贴分享链接
		// 解析（external_link）；两者都为空时保存空占位配置——服务器表单没有必填项，
		// 完整规格由链路创建/编辑时校验。机器类型/端口段固定为仅出口档（NAT + 空段）。
		exit := shared.ExternalExit{Protocol: shared.ProtocolHTTP}
		parsedName := ""
		switch {
		case req.ExternalExit != nil:
			exit = normalizeExternalExit(*req.ExternalExit)
		case req.ExternalLink != "":
			parsed, name, err := external.Parse(req.ExternalLink)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			exit = normalizeExternalExit(parsed)
			parsedName = strings.TrimSpace(name)
		}
		if err := exit.ValidateForSave(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		externalExit = &exit
		if req.Alias == "" {
			if parsedName != "" {
				req.Alias = parsedName
			} else {
				req.Alias = externalExitAlias(exit)
			}
		}
		req.Address = exit.Address
		req.MachineType = store.MachineTypeNAT
		req.AllowedPorts = nil
		raw, err := json.Marshal(exit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		externalConfig = string(raw)
	} else if req.ExternalLink != "" || req.ExternalExit != nil {
		writeError(w, http.StatusBadRequest, "托管服务器不支持外部直链（请选择未托管类型）")
		return
	}
	if req.Alias == "" {
		writeError(w, http.StatusBadRequest, "alias 不能为空")
		return
	}
	var countryCode, location string
	var geoErr error
	if req.Kind == store.ServerKindExternal {
		countryCode, location, geoErr = normalizeServerGeographyOptional(req.CountryCode, req.Location)
	} else {
		countryCode, location, geoErr = normalizeServerGeography(req.CountryCode, req.Location)
	}
	if geoErr != nil {
		writeError(w, http.StatusBadRequest, geoErr.Error())
		return
	}
	if req.MachineType == "" {
		req.MachineType = store.MachineTypeDirect
	}
	if req.MachineType != store.MachineTypeDirect && req.MachineType != store.MachineTypeNAT {
		writeError(w, http.StatusBadRequest, "machine_type 须为 direct 或 nat")
		return
	}
	if err := shared.ValidatePortRanges(req.AllowedPorts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.MachineType == store.MachineTypeNAT && req.Address == "" && req.Kind != store.ServerKindExternal {
		writeError(w, http.StatusBadRequest, "NAT 服务器必须填写公网地址（共享 IP 由 IDC 提供）")
		return
	}
	today := s.billingDefaultDate(r.Context())
	var billing *store.ServerBilling
	if req.Billing != nil {
		validated, err := validateBillingInput(r.Context(), s.st, *req.Billing, today)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		billing = &validated
	}
	trafficInput := req.TrafficPlan
	if trafficInput == nil {
		trafficInput = &trafficPlanInput{AccountingMode: "outbound", ResetAnchorOn: today, ResetCount: 1, ResetUnit: "month"}
	}
	if err := validateTrafficInput(*trafficInput); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	traffic := store.ServerTrafficPlan{
		QuotaBytes: trafficInput.QuotaBytes, AccountingMode: trafficInput.AccountingMode,
		ResetAnchorOn: trafficInput.ResetAnchorOn, ResetCount: trafficInput.ResetCount,
		ResetUnit: trafficInput.ResetUnit, TrackingStartedOn: today,
	}
	allowedJSON, err := marshalPortRanges(req.AllowedPorts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tagsJSON, err := encodeServerTags(req.Tags)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	panelID, err := s.st.PanelInstanceID(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	bootstrap, err := shared.NewCredential(panelID, 1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	id, err := s.st.CreateServerWithPlans(r.Context(), store.ServerDraft{
		Alias: req.Alias, Address: req.Address, BootstrapToken: bootstrap, MachineType: req.MachineType,
		AllowedPorts: allowedJSON, Tags: tagsJSON, CountryCode: countryCode, Location: location,
		NonDirect: req.NonDirect, Kind: req.Kind, ExternalLink: req.ExternalLink, ExternalConfig: externalConfig,
	}, billing, traffic)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sid := srv.ID
	s.audit(r, "server.create", &sid, nil, map[string]any{
		"alias": req.Alias, "machine_type": req.MachineType, "address": req.Address, "tags": req.Tags,
		"country_code": countryCode, "location": location, "kind": req.Kind,
	})
	base := s.panelBase(r)
	createdDTO, err := s.toServerDTOWithPlans(r.Context(), *srv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if externalExit != nil {
		// 外部直链节点无 Agent：不返回安装命令（字段保留以维持响应形状）。
		writeJSON(w, http.StatusCreated, map[string]any{
			"server": createdDTO, "bootstrap_token": "", "install_command": "", "install_insecure": false,
		})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"server":           createdDTO,
		"bootstrap_token":  bootstrap,
		"install_command":  s.installCommand(base, bootstrap, createdDTO.EffectiveXrayVersion),
		"install_insecure": installInsecure(base),
	})
}

// handleRotateToken 处理 POST /api/servers/{id}/rotate-token：
// 换发新 bootstrap token 并重置回 bootstrap 状态（旧凭证含长期 token 立即失效），
// 返回一行安装命令（§10/§11）。
func (s *Server) handleRotateToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64 `json:"server_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "服务器不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if srv.IsExternal() {
		writeError(w, http.StatusBadRequest, "未托管外部直链节点没有 Agent，无需安装凭证")
		return
	}
	panelID, err := s.st.PanelInstanceID(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	bootstrap, err := shared.NewCredential(panelID, srv.CredentialEpoch+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.st.ResetServerBootstrap(r.Context(), srv.ID, bootstrap); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if closer, ok := s.req.(interface {
		CloseAgent(serverID int64, code int, reason string)
	}); ok {
		closer.CloseAgent(srv.ID, 4001, "credential revoked")
	}
	// 连接状态机：轮换后旧凭证重试将得到明确 403，面板侧标记 auth_rejected
	// （§graceful-shutdown-agent-settings-design §6），直到管理员重新绑定。
	if marker, ok := s.req.(interface {
		MarkAuthRejected(serverID int64)
	}); ok {
		marker.MarkAuthRejected(srv.ID)
	}
	sid := srv.ID
	s.audit(r, "server.rotate_token", &sid, nil, map[string]string{"alias": srv.Alias})
	base := s.panelBase(r)
	srv.Token = bootstrap
	srv.LastSeenAt = nil
	rotatedDTO, err := s.toServerDTOWithPlans(r.Context(), *srv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server":           rotatedDTO,
		"bootstrap_token":  bootstrap,
		"install_command":  s.installCommand(base, bootstrap, rotatedDTO.EffectiveXrayVersion),
		"install_insecure": installInsecure(base),
	})
}

type serverUpdateResponse struct {
	serverDTO
	BootstrapToken  string             `json:"bootstrap_token,omitempty"`
	InstallCommand  string             `json:"install_command,omitempty"`
	InstallInsecure bool               `json:"install_insecure,omitempty"`
	Exchange        *serverExchangeDTO `json:"exchange,omitempty"`
}

// handleUpdateServer 处理 POST /api/server/update：管理员修改服务器信息、公网地址（§4/§9）、
// NAT 可用端口段（§21）及服务器类型（direct/nat/external 互转）。
// 地址一经写入不再被 session.open 覆盖；置空则下次 session.open 按 RemoteAddr 重新自动学习（NAT 禁止置空）。
// 当类型或可用端口段变化时，对受影响链路自动执行 TryExchange，无法自动适配的链路标记为转换失败。
func (s *Server) handleUpdateServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID       int64                  `json:"server_id"`
		Alias          *string                `json:"alias"` // 省略 = 不变
		Address        string                 `json:"address"`
		Addresses      *[]string              `json:"addresses"`     // 省略 = 仅维护默认地址（旧语义）；数组 = 整体替换地址列表（§9）
		Kind           string                 `json:"kind"`          // 省略 = 不变；managed|external 互转
		MachineType    string                 `json:"machine_type"`  // 省略 = 不变（external→managed 默认 direct）；direct|nat 互转
		AllowedPorts   *[]shared.PortRange    `json:"allowed_ports"` // 省略 = 不变；显式 null/数组 = 整体替换
		Tags           *[]string              `json:"tags"`          // 省略 = 不变；数组 = 整体替换
		CountryCode    *string                `json:"country_code"`  // 省略 = 不变
		Location       *string                `json:"location"`      // 省略 = 不变
		NonDirect      *bool                  `json:"non_direct"`    // 省略 = 不变；非直连（大陆不可直连），Ban 告警巡检跳过
		ExternalLink   *string                `json:"external_link"` // 仅未托管节点：省略 = 不变；新链接须可解析
		ExternalExit   *shared.ExternalExit   `json:"external_exit"` // 仅未托管节点：省略 = 不变；手动协议参数（优先于 external_link）
		Billing        *billingInput          `json:"billing"`
		TrafficPlan    *trafficPlanInput      `json:"traffic_plan"`
		CustomSettings *shared.ServerSettings `json:"custom_settings"` // 省略 = 不变；{} 或 null = 清除覆盖；非空 = 覆盖
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "服务器不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	oldKind := srv.Kind
	if oldKind == "" {
		oldKind = store.ServerKindManaged
	}
	targetKind := strings.TrimSpace(req.Kind)
	if targetKind == "" {
		targetKind = oldKind
	}
	if targetKind != store.ServerKindManaged && targetKind != store.ServerKindExternal {
		writeError(w, http.StatusBadRequest, "kind 须为 managed 或 external")
		return
	}
	oldMachineType := srv.MachineType
	if oldMachineType == "" {
		oldMachineType = store.MachineTypeDirect
	}
	targetMachineType := strings.TrimSpace(req.MachineType)
	if targetKind == store.ServerKindExternal {
		targetMachineType = store.MachineTypeNAT
	} else {
		if targetMachineType == "" {
			if oldKind == store.ServerKindExternal {
				targetMachineType = store.MachineTypeDirect
			} else {
				targetMachineType = oldMachineType
			}
		}
		if targetMachineType != store.MachineTypeDirect && targetMachineType != store.MachineTypeNAT {
			writeError(w, http.StatusBadRequest, "machine_type 须为 direct 或 nat")
			return
		}
	}
	kindChanged := oldKind != targetKind
	machineTypeChanged := oldKind == store.ServerKindManaged && targetKind == store.ServerKindManaged && oldMachineType != targetMachineType

	if req.Billing != nil {
		if _, err := validateBillingInput(r.Context(), s.st, *req.Billing, s.billingDefaultDate(r.Context())); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.TrafficPlan != nil {
		if err := validateTrafficInput(*req.TrafficPlan); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.CustomSettings != nil && req.CustomSettings.XrayVersion != nil {
		if targetKind == store.ServerKindExternal {
			writeError(w, http.StatusBadRequest, "未托管外部直链节点不支持设置 xray 版本覆盖")
			return
		}
		if err := req.CustomSettings.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	beforeSrv := *srv
	beforeDTO := s.toServerDTO(r.Context(), *srv)
	alias := srv.Alias
	if req.Alias != nil {
		alias = strings.TrimSpace(*req.Alias)
		if alias == "" && targetKind != store.ServerKindExternal {
			writeError(w, http.StatusBadRequest, "alias 不能为空")
			return
		}
		if len([]rune(alias)) > 100 {
			writeError(w, http.StatusBadRequest, "alias 最多 100 个字符")
			return
		}
	}

	var externalLinkToSave, externalConfigToSave, externalAddressToSave string
	externalExitChanged := false
	if targetKind == store.ServerKindExternal {
		var newExit *shared.ExternalExit
		parsedName := ""
		switch {
		case req.ExternalExit != nil:
			exit := normalizeExternalExit(*req.ExternalExit)
			if err := exit.ValidateForSave(); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			newExit = &exit
		case req.ExternalLink != nil && strings.TrimSpace(*req.ExternalLink) != "":
			exit, name, parseErr := external.Parse(strings.TrimSpace(*req.ExternalLink))
			if parseErr != nil {
				writeError(w, http.StatusBadRequest, parseErr.Error())
				return
			}
			exit = normalizeExternalExit(exit)
			if err := exit.ValidateForSave(); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			newExit = &exit
			parsedName = strings.TrimSpace(name)
		case kindChanged:
			exit := shared.ExternalExit{Protocol: shared.ProtocolHTTP}
			newExit = &exit
		}
		if newExit != nil {
			raw, marshalErr := json.Marshal(*newExit)
			if marshalErr != nil {
				writeError(w, http.StatusInternalServerError, marshalErr.Error())
				return
			}
			if kindChanged || string(raw) != srv.ExternalConfig {
				if !kindChanged {
					chains, chainErr := s.st.ChainsReferencingServer(r.Context(), id)
					if chainErr != nil {
						writeError(w, http.StatusInternalServerError, chainErr.Error())
						return
					}
					if len(chains) > 0 {
						writeError(w, http.StatusConflict,
							fmt.Sprintf("该外部节点正被 %d 条链路引用，修改协议参数前请先调整或删除这些链路", len(chains)))
						return
					}
				}
				link := ""
				if req.ExternalLink != nil {
					link = strings.TrimSpace(*req.ExternalLink)
				}
				externalLinkToSave = link
				externalConfigToSave = string(raw)
				externalAddressToSave = newExit.Address
				externalExitChanged = true
			}
			if alias == "" {
				if parsedName != "" {
					alias = parsedName
				} else {
					alias = externalExitAlias(*newExit)
				}
			}
		} else if alias == "" {
			if current := srv.ParseExternalExit(); current != nil {
				alias = externalExitAlias(*current)
			} else {
				alias = "外部直链"
			}
		}
		if req.AllowedPorts != nil && len(*req.AllowedPorts) > 0 {
			writeError(w, http.StatusBadRequest, "未托管节点无入站能力，不能设置可用端口")
			return
		}
		req.Address = ""
	} else if (req.ExternalLink != nil && strings.TrimSpace(*req.ExternalLink) != "") || req.ExternalExit != nil {
		writeError(w, http.StatusBadRequest, "托管服务器不支持外部直链")
		return
	}

	if targetKind == store.ServerKindManaged && targetMachineType == store.MachineTypeNAT && req.Address == "" {
		writeError(w, http.StatusBadRequest, "NAT 服务器必须填写公网地址（共享 IP 由 IDC 提供）")
		return
	}

	countryCode, location := srv.CountryCode, srv.Location
	if req.CountryCode != nil || req.Location != nil {
		if req.CountryCode == nil || req.Location == nil {
			writeError(w, http.StatusBadRequest, "country_code 与 location 须同时提供")
			return
		}
		if targetKind == store.ServerKindExternal {
			countryCode, location, err = normalizeServerGeographyOptional(*req.CountryCode, *req.Location)
		} else {
			countryCode, location, err = normalizeServerGeography(*req.CountryCode, *req.Location)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if kindChanged && targetKind == store.ServerKindManaged {
		countryCode, location, err = normalizeServerGeography(countryCode, location)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	allowedJSON := ""
	portsChanged := false
	if targetKind == store.ServerKindManaged && targetMachineType == store.MachineTypeNAT {
		if kindChanged {
			allowedJSON = ""
		} else {
			allowedJSON = srv.AllowedPorts
		}
		if req.AllowedPorts != nil {
			if err := shared.ValidatePortRanges(*req.AllowedPorts); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			allowedJSON, err = marshalPortRanges(*req.AllowedPorts)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		portsChanged = allowedJSON != srv.AllowedPorts
	} else if targetKind == store.ServerKindManaged && targetMachineType == store.MachineTypeDirect {
		allowedJSON = ""
		portsChanged = srv.AllowedPorts != ""
	}

	var tagsJSON *string
	if req.Tags != nil {
		encoded, tagErr := encodeServerTags(*req.Tags)
		if tagErr != nil {
			writeError(w, http.StatusBadRequest, tagErr.Error())
			return
		}
		tagsJSON = &encoded
	}

	bootstrapToken := ""
	if kindChanged {
		panelID, pidErr := s.st.PanelInstanceID(r.Context())
		if pidErr != nil {
			writeError(w, http.StatusInternalServerError, pidErr.Error())
			return
		}
		cred, credErr := shared.NewCredential(panelID, srv.CredentialEpoch+1)
		if credErr != nil {
			writeError(w, http.StatusInternalServerError, credErr.Error())
			return
		}
		if targetKind == store.ServerKindExternal {
			if err := s.st.ConvertServerToExternal(r.Context(), id, cred, srv.CredentialEpoch+1,
				externalLinkToSave, externalConfigToSave, externalAddressToSave); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if forgetter, ok := s.req.(interface {
				ForgetAgent(int64, int, string)
			}); ok {
				forgetter.ForgetAgent(id, 4001, "server converted to external")
			}
		} else {
			if err := s.st.ConvertServerToManaged(r.Context(), id, cred, srv.CredentialEpoch+1,
				targetMachineType, allowedJSON); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			bootstrapToken = cred
		}
	} else {
		if targetKind == store.ServerKindExternal && externalExitChanged {
			if err := s.st.UpdateServerExternalLink(r.Context(), id, externalLinkToSave, externalConfigToSave, externalAddressToSave); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		if targetKind == store.ServerKindManaged && (machineTypeChanged || portsChanged) {
			if err := s.st.UpdateServerMachineType(r.Context(), id, targetMachineType, allowedJSON); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}

	if tagsJSON != nil {
		if err := s.st.UpdateServerTags(r.Context(), id, *tagsJSON); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := s.st.UpdateServerAlias(r.Context(), id, alias); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if targetKind == store.ServerKindManaged {
		if req.Addresses != nil {
			// 地址列表整体替换（§9）：默认地址须属于列表；旧调用（省略 addresses）保持原语义。
			if err := s.st.UpdateServerAddresses(r.Context(), id, *req.Addresses, req.Address); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		} else if err := s.st.UpdateServerAddress(r.Context(), id, req.Address); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := s.st.UpdateServerGeography(r.Context(), id, countryCode, location); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.NonDirect != nil {
		if err := s.st.UpdateServerNonDirect(r.Context(), id, *req.NonDirect); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	settingsChanged := false
	if targetKind == store.ServerKindManaged && req.CustomSettings != nil {
		var custom *shared.ServerSettings
		if req.CustomSettings.XrayVersion != nil {
			custom = req.CustomSettings
		}
		if err := s.st.UpdateServerCustomSettings(r.Context(), id, custom); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		settingsChanged = true
	}
	if err := s.saveServerPlans(r.Context(), id, req.Billing, req.TrafficPlan); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	srv, err = s.st.ServerByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if settingsChanged {
		if s.disp != nil {
			if _, revision, err := s.st.EffectiveServerSettings(r.Context(), id); err == nil {
				s.disp.NotifyServerSettingsChanged(r.Context(), id, revision)
			}
		}
		sid := id
		after := map[string]any{}
		if req.CustomSettings != nil && req.CustomSettings.XrayVersion != nil {
			after["custom_settings"] = map[string]any{"xray_version": *req.CustomSettings.XrayVersion}
		} else {
			after["custom_settings"] = "已清除"
		}
		s.audit(r, "server.settings.updated", &sid, nil, after)
	}

	var exchange *serverExchangeDTO
	if kindChanged || machineTypeChanged || portsChanged {
		ex := s.tryExchangeChainsForServer(r.Context(), &beforeSrv, srv)
		exchange = &ex
	}

	sid := id
	afterDTO, err := s.toServerDTOWithPlans(r.Context(), *srv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	changes := changedValues(
		map[string]any{
			"alias": beforeDTO.Alias, "kind": beforeDTO.Kind, "machine_type": beforeDTO.MachineType,
			"address": beforeDTO.Address, "allowed_ports": beforeDTO.AllowedPorts,
			"tags": beforeDTO.Tags, "country_code": beforeDTO.CountryCode, "location": beforeDTO.Location,
		},
		map[string]any{
			"alias": afterDTO.Alias, "kind": afterDTO.Kind, "machine_type": afterDTO.MachineType,
			"address": afterDTO.Address, "allowed_ports": afterDTO.AllowedPorts,
			"tags": afterDTO.Tags, "country_code": afterDTO.CountryCode, "location": afterDTO.Location,
		},
	)
	if exchange != nil {
		changes["exchange"] = exchange
	}
	if len(changes) > 0 {
		s.audit(r, "server.updated", &sid, nil, changes)
		if s.subscriptions != nil && subscriptionRelevantServerChange(changes) {
			if err := s.subscriptions.EnqueueUsersForServer(r.Context(), id, s.panelBase(r)); err != nil {
				log.Printf("panel: enqueue subscriptions for server %d: %v", id, err)
			}
		}
	}

	resp := serverUpdateResponse{
		serverDTO: afterDTO,
		Exchange:  exchange,
	}
	if bootstrapToken != "" {
		base := s.panelBase(r)
		resp.BootstrapToken = bootstrapToken
		resp.InstallCommand = s.installCommand(base, bootstrapToken, afterDTO.EffectiveXrayVersion)
		resp.InstallInsecure = installInsecure(base)
	}
	writeJSON(w, http.StatusOK, resp)
}

func subscriptionRelevantServerChange(changes map[string]any) bool {
	for _, key := range []string{"alias", "address", "tags", "country_code", "location", "kind", "machine_type", "allowed_ports"} {
		if _, ok := changes[key]; ok {
			return true
		}
	}
	return false
}

// checkPortsShrink 校验端口段收窄后存量使用不越界（§21）：
// 该 server 节点的指定/realized 端口、链跳 forward/portal 端口与共享端点端口
// （监听侧）须仍在新段内。
func (s *Server) checkPortsShrink(r *http.Request, serverID int64, ranges []shared.PortRange) error {
	nodes, err := s.st.ListNodes(r.Context())
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.ServerID != serverID {
			continue
		}
		if n.Port != nil && !shared.InListenRanges(ranges, *n.Port) {
			return fmt.Errorf("端口段收窄后节点 %d 指定端口 %d 越界", n.ID, *n.Port)
		}
		if len(n.RealizedConfig) > 0 {
			var rc shared.RealizedConfig
			if err := json.Unmarshal(n.RealizedConfig, &rc); err == nil && rc.Port != 0 &&
				!shared.InListenRanges(ranges, rc.Port) {
				return fmt.Errorf("端口段收窄后节点 %d realized 端口 %d 越界", n.ID, rc.Port)
			}
		}
	}
	hops, err := s.st.ChainHopsByServerID(r.Context(), serverID)
	if err != nil {
		return err
	}
	for _, h := range hops {
		if h.ForwardPort != 0 && !shared.InListenRanges(ranges, h.ForwardPort) {
			return fmt.Errorf("端口段收窄后链跳 %d forward 端口 %d 越界", h.ID, h.ForwardPort)
		}
		if h.PortalPort != 0 && !shared.InListenRanges(ranges, h.PortalPort) {
			return fmt.Errorf("端口段收窄后链跳 %d portal 端口 %d 越界", h.ID, h.PortalPort)
		}
	}
	endpoints, err := s.st.SharedEndpointsByServer(r.Context(), serverID)
	if err != nil {
		return err
	}
	for _, ep := range endpoints {
		if ep.Port != 0 && !shared.InListenRanges(ranges, ep.Port) {
			return fmt.Errorf("端口段收窄后共享端点 %d 端口 %d 越界", ep.ID, ep.Port)
		}
	}
	return nil
}

// marshalPortRanges 序列化端口段为存储值（空切片 → 空串）。
func marshalPortRanges(ranges []shared.PortRange) (string, error) {
	if len(ranges) == 0 {
		return "", nil
	}
	b, err := json.Marshal(ranges)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// handleUpgradeXray 处理 POST /api/servers/{id}/upgrade（§18 版本升级管理）：
// 下发 upgrade_xray 命令（离线服务器留队列补发），agent 完成后经 telemetry 刷新版本号。
func (s *Server) handleUpgradeXray(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64  `json:"server_id"`
		Version  string `json:"version"` // vX.Y.Z 或 latest（默认）
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	if _, ok := s.requireManagedServer(w, r, id); !ok {
		return
	}
	if req.Version == "" {
		req.Version = "latest"
	}
	if req.Version != "latest" && !strings.HasPrefix(req.Version, "v") {
		writeError(w, http.StatusBadRequest, "版本号须形如 vX.Y.Z 或 latest")
		return
	}
	cmdID, err := s.disp.Enqueue(r.Context(), id, shared.TypeUpgradeXray, shared.UpgradeXrayPayload{Version: req.Version})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sid := id
	s.audit(r, "server.upgrade_xray", &sid, nil, map[string]any{"version": req.Version, "command": cmdID})
	writeJSON(w, http.StatusOK, map[string]any{"command_id": cmdID, "version": req.Version})
}

// handleUpgradeAgent 处理 POST /api/servers/{id}/upgrade-agent（§18 版本升级管理）：
// 下发 upgrade_agent 命令，agent 从 GitHub release 下载对应版本二进制，
// 校验 checksums.txt 后原子自替换并退出（systemd 拉起即完成升级）。
func (s *Server) handleUpgradeAgent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64  `json:"server_id"`
		Version  string `json:"version"` // vX.Y.Z 或 latest（默认）
		Force    bool   `json:"force"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	if _, ok := s.requireManagedServer(w, r, id); !ok {
		return
	}
	if req.Version == "" {
		req.Version = "latest"
	}
	if req.Version != "latest" && !strings.HasPrefix(req.Version, "v") {
		writeError(w, http.StatusBadRequest, "版本号须形如 vX.Y.Z 或 latest")
		return
	}
	payload := shared.UpgradeAgentPayload{Version: req.Version, Force: req.Force}
	if s.cfg.GitHubRepo != "" {
		payload.ReleaseBase = "https://github.com/" + s.cfg.GitHubRepo + "/releases/download"
	}
	cmdID, err := s.disp.Enqueue(r.Context(), id, shared.TypeUpgradeAgent, payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sid := id
	s.audit(r, "server.upgrade_agent", &sid, nil, map[string]any{"version": req.Version, "force": req.Force, "command": cmdID})
	writeJSON(w, http.StatusOK, map[string]any{"command_id": cmdID, "version": req.Version, "force": req.Force})
}

// handleRepairServer 处理 POST /api/servers/{id}/repair（§17 配置漂移修复）：
// 重放该服务器全部 active 节点的 apply_node，agent 据此重建配置并清除漂移标志。
func (s *Server) handleRepairServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64 `json:"server_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	if _, ok := s.requireManagedServer(w, r, id); !ok {
		return
	}
	o := s.observeStart(r, "server.repair", "修复配置漂移", serverObserveStages)
	defer o.Close()
	nodes, err := s.st.ListNodes(r.Context())
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	o.Report("db", 100, "节点清单已就绪")
	// hy2 出口共享链（P4，评审 #2）：出口节点监听由共享端点承载，不属于 apply_node 重放范围。
	sharedExits, err := s.st.ServiceSharedExitNodeIDs(r.Context())
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	reapplied := 0
	for _, n := range nodes {
		if n.ServerID != id || n.Status != store.NodeStatusActive || sharedExits[n.ID] {
			continue
		}
		var vc shared.VirtualConfig
		if err := json.Unmarshal(n.ConfigTemplate, &vc); err != nil {
			continue // 模板损坏的节点跳过（异常留在 nodes 表）
		}
		if err := s.enqueueApply(r, id, n.ID, vc); err != nil {
			o.Fail(err)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		reapplied++
	}
	o.Report("dispatch", 100, "重放命令已下发")
	o.Report("ack", 0, "已下发，后台执行")
	sid := id
	s.audit(r, "server.repair", &sid, nil, map[string]int{"reapplied": reapplied})
	writeJSON(w, http.StatusOK, map[string]int{"reapplied": reapplied})
}

// handleCleanupXray 处理 POST /api/server/cleanup-xray（xray 缓存清理，
// §docs/xray-cleanup-design.md）：dry_run=true 预览差异、false 执行清理。
// 服务器须在线；期望集合由面板从 DB 计算，同步等待 agent 回执差异/结果。
func (s *Server) handleCleanupXray(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64 `json:"server_id"`
		DryRun   bool  `json:"dry_run"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	if _, ok := s.requireManagedServer(w, r, id); !ok {
		return
	}
	if !s.req.IsOnline(id) {
		writeError(w, http.StatusConflict, "服务器未连接，无法清理")
		return
	}
	o := s.observeStart(r, "server.cleanup_xray", "清理 xray 缓存", serverObserveStages)
	defer o.Close()
	tags, pieces, err := s.st.ExpectedXrayState(r.Context(), id)
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	o.Report("db", 100, "期望状态已就绪")
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	result, err := s.disp.CleanupXraySync(ctx, id, shared.CleanupXrayPayload{
		DryRun: req.DryRun, ExpectedInboundTags: tags, ExpectedPieces: pieces,
	})
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	o.Report("dispatch", 100, "清理命令已下发")
	o.Report("ack", 100, "agent 已回执")
	sid := id
	s.audit(r, "server.cleanup_xray", &sid, nil, map[string]any{
		"dry_run": req.DryRun, "removed_inbounds": len(result.RemovedInbounds), "removed_pieces": len(result.RemovedPieces),
	})
	writeJSON(w, http.StatusOK, result)
}

// handleRebuildXray 处理 POST /api/server/rebuild-xray（重建 xray 配置，
// §docs/rebuild-xray-config-design.md）：按当前生效配置（活跃节点 + 链路/共享端点）
// 重新生成 xray.json。服务器须在线；节点规格与期望集由面板从 DB 计算，
// 同步等待 agent 重建/回滚回执（180s 超时：dest 预检单节点最多 ~52s，多节点可能超 90s）。
func (s *Server) handleRebuildXray(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64 `json:"server_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "服务器不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if srv.IsExternal() {
		writeError(w, http.StatusBadRequest, "未托管外部直链节点没有 Agent，不支持该操作")
		return
	}
	if !s.req.IsOnline(id) {
		writeError(w, http.StatusConflict, "服务器未连接，无法重建")
		return
	}
	o := s.observeStart(r, "server.rebuild_xray", "重建 xray 配置", serverObserveStages)
	defer o.Close()
	nodes, err := s.st.ListNodes(r.Context())
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload := shared.RebuildXrayPayload{}
	// hy2 出口共享链（P4，评审 #2）：出口节点监听由共享端点承载（piece 重放恢复），
	// 不作为普通节点进重建清单，否则 agent 会建第二个 hy2 inbound 并重复建段 DNAT。
	sharedExits, err := s.st.ServiceSharedExitNodeIDs(r.Context())
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, n := range nodes {
		if n.ServerID != id || n.Status != store.NodeStatusActive || sharedExits[n.ID] {
			continue
		}
		var vc shared.VirtualConfig
		if err := json.Unmarshal(n.ConfigTemplate, &vc); err != nil {
			continue // 模板损坏的节点跳过（异常留在 nodes 表）
		}
		uuids, err := s.st.CatalogNodeUserUUIDs(r.Context(), n.ID, time.Now())
		if err != nil {
			o.Fail(err)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		spec := shared.ApplyNodePayload{
			NodeID: n.ID, Config: vc, UserUUIDs: uuids, DestCandidates: destCandidates,
		}
		if ranges, err := shared.ParsePortRanges(srv.AllowedPorts); err == nil && len(ranges) > 0 {
			spec.PortCandidates = shared.ListenCandidates(ranges)
		}
		payload.Nodes = append(payload.Nodes, spec)
	}
	tags, pieces, err := s.st.ExpectedXrayState(r.Context(), id)
	if err != nil {
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 期望 inbound 集合剔除本次未下发的节点 tag（非活跃或模板损坏），
	// 否则 agent 自检会因缺失而误判失败。
	dispatched := map[string]bool{}
	for _, spec := range payload.Nodes {
		dispatched[shared.NodeTag(spec.NodeID)] = true
	}
	for _, tag := range tags {
		if strings.HasPrefix(tag, "node_") && !dispatched[tag] {
			continue
		}
		payload.ExpectedInboundTags = append(payload.ExpectedInboundTags, tag)
	}
	payload.ExpectedPieces = pieces
	o.Report("db", 100, "节点规格与期望集已就绪")
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()
	result, err := s.disp.RebuildXraySync(ctx, id, payload)
	sid := id
	if err != nil {
		if result != nil {
			// agent 已回滚并回执结果（RolledBack=true）：下发与回执均已发生，
			// 先如实落阶段再 Fail；错误信封的 data 携带回滚结果（前端据此展示"已恢复原配置"明细）。
			o.Report("dispatch", 100, "重建命令已下发")
			o.Report("ack", 100, "agent 已回执并回滚")
			o.Fail(err)
			s.audit(r, "server.rebuild_xray", &sid, nil, map[string]any{
				"nodes": len(payload.Nodes), "inbounds": len(result.RebuiltInbounds),
				"pieces": len(result.RebuiltPieces), "rolled_back": result.RolledBack,
			})
			writeRPC(w, rpcCodeForLegacyStatus(http.StatusInternalServerError), err.Error(), result)
			return
		}
		o.Fail(err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	o.Report("dispatch", 100, "重建命令已下发")
	o.Report("ack", 100, "agent 已回执")
	if result != nil {
		s.audit(r, "server.rebuild_xray", &sid, nil, map[string]any{
			"nodes": len(payload.Nodes), "inbounds": len(result.RebuiltInbounds),
			"pieces": len(result.RebuiltPieces), "rolled_back": result.RolledBack,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

// installCommand 通过仓库根安装入口安装 Agent。Release 面板显式钉住自身版本；
// dev 构建省略版本，由入口解析 latest。xray 版本取服务器生效值（面板默认 + 单服务器
// 覆盖），在安装阶段即钉住，避免先装 latest 再由 Agent 设置同步二次对齐；latest/空
// 保持安装脚本默认解析行为。
func (s *Server) installCommand(base, token, xrayVersion string) string {
	versionArg := ""
	if s.cfg.Version != "" && s.cfg.Version != "dev" {
		versionArg = " --version " + s.cfg.Version
	}
	xrayArg := ""
	if xrayVersion != "" && xrayVersion != "latest" {
		xrayArg = " --xray-version " + xrayVersion
	}
	return fmt.Sprintf(
		"curl -fsSL https://raw.githubusercontent.com/%s/main/install.sh | bash -s -- agent%s --panel %s --token %s%s",
		s.cfg.GitHubRepo, versionArg, base, token, xrayArg)
}

// installInsecure 报告安装命令是否走明文公网链路（审查 H1）：base 为 http 且其
// host 非回环/私网地址时为 true（Agent 控制流量明文 ws，token 可嗅探、命令可伪造）。
// host 为域名时无法本地判定出口，保守按公网对待；https（含反代终止 TLS）不告警。
func installInsecure(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return true // 域名按公网保守告警
	}
	return !ip.IsLoopback() && !ip.IsPrivate()
}

// handleDeleteServer 处理 DELETE /api/servers/{id}：
// 在线则先下发 uninstall 命令（agent 自卸载），随后级联删除记录（§10）。
// 离线服务器仅删除记录（agent 需手动清理）。
func (s *Server) handleDeleteServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID int64  `json:"server_id"`
		Purge    string `json:"purge"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := req.ServerID
	if id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	if req.Purge == "" {
		req.Purge = "xray"
	}
	if req.Purge != "xray" && req.Purge != "agent" {
		writeError(w, http.StatusBadRequest, "purge 须为 xray 或 agent")
		return
	}
	srv, err := s.st.ServerByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "服务器不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	affected, err := s.st.ChainsReferencingServer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	currentChains, err := s.st.ChainsWithWorkingHopOnServer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	graphRefs, err := s.st.ChainsWithGraphNodeOnServer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	currentSet := make(map[int64]bool, len(currentChains))
	for _, chain := range currentChains {
		currentSet[chain.ID] = true
	}
	graphSet := make(map[int64]bool, len(graphRefs))
	for _, ref := range graphRefs {
		graphSet[ref.ChainID] = true
	}
	if s.orchestrator != nil {
		for _, chain := range affected {
			s.orchestrator.PauseChain(chain.ID)
			_ = s.orchestrator.WaitChainSettled(r.Context(), chain.ID, 2*time.Second)
		}
		for _, ref := range graphRefs {
			s.orchestrator.PauseChain(ref.ChainID)
			_ = s.orchestrator.WaitChainSettled(r.Context(), ref.ChainID, 2*time.Second)
		}
	}
	for _, chain := range affected {
		revisions, err := s.st.ChainDeploymentRevisions(r.Context(), chain.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if currentSet[chain.ID] {
			reason := fmt.Sprintf("服务器 %d（%s）已删除，链路失效", id, srv.Alias)
			if err := s.disp.ChainFSM().InvalidateForServerDeletion(r.Context(), chain.ID, id, reason); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		seen := map[string]bool{}
		for _, revision := range revisions {
			hops := revisionSnapshotHops(revision)
			for i, hop := range hops {
				if hop.ServerID == id {
					continue
				}
				for _, kind := range store.ChainHopPieces(hops, i) {
					key := fmt.Sprintf("%d/%d/%s", hop.ServerID, hop.ID, kind)
					if seen[key] {
						continue
					}
					seen[key] = true
					if _, err := s.disp.Enqueue(r.Context(), hop.ServerID, shared.TypeRemoveChainHop,
						shared.RemoveChainHopPayload{HopID: hop.ID, Kind: kind}); err != nil {
						writeError(w, http.StatusInternalServerError, err.Error())
						return
					}
				}
			}
			// 外部直链出口链没有出口业务节点（ServiceNodeID=0）：跳过 remove_node。
			if revision.Snapshot.ServiceServerID != id && revision.Snapshot.ServiceNodeID != 0 {
				key := fmt.Sprintf("node/%d/%d", revision.Snapshot.ServiceServerID, revision.Snapshot.ServiceNodeID)
				if !seen[key] {
					seen[key] = true
					if _, err := s.disp.Enqueue(r.Context(), revision.Snapshot.ServiceServerID, shared.TypeRemoveNode,
						shared.RemoveNodePayload{NodeID: revision.Snapshot.ServiceNodeID}); err != nil {
						writeError(w, http.StatusInternalServerError, err.Error())
						return
					}
				}
			}
		}
	}
	if _, err := s.st.ClearChainHopGraphsForServer(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.orchestrator != nil {
		for _, chain := range affected {
			if currentSet[chain.ID] {
				s.orchestrator.StopChain(chain.ID)
			} else if graphSet[chain.ID] {
				s.orchestrator.ResumeChain(chain.ID)
			}
		}
		for _, ref := range graphRefs {
			if !currentSet[ref.ChainID] {
				s.orchestrator.ResumeChain(ref.ChainID)
			}
		}
	}
	uninstallAcked := false
	uninstallAttempts := 0
	if s.req.IsOnline(id) {
		// purge 参数：xray = 连同 xray 卸载（默认），agent = 仅卸载 agent（§5/§10）。
		payload := shared.UninstallPayload{PurgeXray: req.Purge != "agent"}
		uninstallCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		uninstallAcked, uninstallAttempts, err = s.disp.UninstallWithRetry(uninstallCtx, id, payload)
		cancel()
		if err != nil {
			// Deletion remains authoritative when the delivery session disappears.
			log.Printf("panel: server %d uninstall delivery: %v", id, err)
		}
	}
	if err := s.st.DeleteServerCascade(context.Background(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 级联事务已废弃该服务器的未终结 revision 任务（旧 revision 清理任务等）；
	// 随后自愈受影响链，让 cleanup_pending 链按“无阻塞清理任务”回到 active。
	s.disp.ReconcileChainCleanups(r.Context())
	if forgetter, ok := s.req.(interface {
		ForgetAgent(int64, int, string)
	}); ok {
		forgetter.ForgetAgent(id, 1008, "credentials revoked")
	}
	// 级联删除后对象已不存在，审计行存 alias 快照留痕（§log）。
	sid := id
	s.audit(r, "server.delete", &sid, nil, map[string]any{
		"alias": srv.Alias, "purge": req.Purge,
		"uninstall_acked": uninstallAcked, "uninstall_attempts": uninstallAttempts,
	})
	writeJSON(w, http.StatusOK, nil)
}

func revisionSnapshotHops(revision store.ChainRevision) []store.ChainHop {
	hops := make([]store.ChainHop, 0, len(revision.Snapshot.Hops))
	for i, hop := range revision.Snapshot.Hops {
		nodeID := int64(0)
		if i == len(revision.Snapshot.Hops)-1 {
			nodeID = revision.Snapshot.ServiceNodeID
		}
		hops = append(hops, store.ChainHop{ID: hop.HopID, ChainID: revision.ChainID, Seq: i,
			ServerID: hop.ServerID, Role: hop.Role, NodeID: nodeID, TunnelUUID: hop.TunnelUUID})
	}
	return hops
}

type chainPieceRef struct {
	ServerID int64
	HopID    int64
	Kind     string
}

// chainDeploymentPieces 返回全部部署修订里出现过的跳配置件（去重），供删链清理覆盖历史切换。
func (s *Server) chainDeploymentPieces(ctx context.Context, chainID int64) ([]chainPieceRef, error) {
	revisions, err := s.st.ChainDeploymentRevisions(ctx, chainID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []chainPieceRef
	for _, revision := range revisions {
		hops := revisionSnapshotHops(revision)
		for i, hop := range hops {
			for _, kind := range store.ChainHopPieces(hops, i) {
				key := fmt.Sprintf("%d/%d/%s", hop.ServerID, hop.ID, kind)
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, chainPieceRef{ServerID: hop.ServerID, HopID: hop.ID, Kind: kind})
			}
		}
	}
	return out, nil
}
