package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"lattix/shared"
)

// ErrNotFound 表示查询的行不存在。
var ErrNotFound = errors.New("store: not found")

// ErrStateTransition 表示状态写入被守卫拒绝（当前状态不在允许的前置状态集合内）。
// 所有带状态前置条件的 CAS 写入（节点/端点/跳/任务/链）共用该哨兵。
var ErrStateTransition = errors.New("store: state transition not allowed")

// ErrChainStatusChanged 表示链状态 CAS 写入失败：读取与写入之间链状态已被并发修改。
var ErrChainStatusChanged = errors.New("store: chain status changed concurrently")

// ErrInvalidServerOrder 表示服务器排序请求包含空列表、非法 ID 或重复 ID。
var ErrInvalidServerOrder = errors.New("store: invalid server order")

// 机器类型（§21 NAT 两档）：direct = 独立 IP；nat = NAT（allowed_ports 非空 = 受限直连，
// 留空 = 仅出口档）。
const (
	MachineTypeDirect = "direct"
	MachineTypeNAT    = "nat"
	AddressModeAuto   = "auto"
	AddressModeManual = "manual"
)

// 服务器类别：managed = 被控服务器（Agent 接入）；external = 未托管外部直链节点
// （仅作链路最后一跳，无 Agent、无入站能力，§未托管服务器与外部直链出口链路）。
const (
	ServerKindManaged  = "managed"
	ServerKindExternal = "external"
)

// Server 是 servers 表的一行（§4）。
type Server struct {
	ID                       int64
	Alias                    string
	Token                    string // 长期凭证；创建时先存 bootstrap token，session.open 后换发（§11）
	LastSeenAt               *time.Time
	XrayVersion              string
	AgentVersion             string     // session.open 上报的 agent 版本（§18 升级管理）
	AgentCapabilities        string     // 最近一次握手声明的能力（逗号分隔；旧 Agent 为空）
	Address                  string     // 默认公网地址（session.open 时按 WS RemoteAddr 记录，订阅用，§9）
	Addresses                string     // 公网地址列表 JSON 字符串数组（§9；含默认地址，访问流学习 + NIC 上报合并）
	AddressMode              string     // auto|manual；manual 地址不被后续 session.open 覆盖
	LearnedAddr              string     // 每次 session.open 学习的公网地址；容器网关对端回退到 agent 公网网卡（§9）
	NICAddresses             string     // agent 上报的网卡非回环地址 JSON 数组（§9 公网地址候选）；空串 = 无
	ConfigDrift              bool       // 配置漂移标志（§17，agent drift_report 驱动）
	MachineType              string     // direct|nat（§21）
	AllowedPorts             string     // NAT 可用端口段 JSON（shared.PortRange 数组，§21）；空串 = 无段
	Tags                     string     // 管理标签 JSON 数组；名称模板 {{TAG_n}} 的来源
	CountryCode              string     // ISO 3166-1 alpha-2；管理员在服务器资料中选择
	Location                 string     // 城市或机房位置；管理员填写
	NonDirect                bool       // 非直连（大陆不可直连）：Ban 告警巡检跳过该服务器（§告警分类）
	Kind                     string     // managed|external（未托管外部直链节点）
	ExternalLink             string     // 外部直链原文（kind=external）
	ExternalConfig           string     // 外部出口规格 JSON（shared.ExternalExit，kind=external）
	PanelLatencyMS           *int       // 面板到外部节点的 TCP 延迟（毫秒；nil = 未探测/超时）
	PanelProbedAt            *time.Time // 最近一次面板探测时间
	CredentialEpoch          int64
	CredentialCommitted      bool
	CredentialPendingToken   string
	CredentialExchangeID     string
	LastConnectedAt          *time.Time
	LastDisconnectedAt       *time.Time
	LastReconnectedAt        *time.Time
	ReconnectCount           int64
	LastDisconnectReason     string
	AgentSettingsRevision    int64
	AgentSettingsError       string
	AgentSettingsReportedAt  *time.Time
	CustomSettings           string // 服务器级覆盖 JSON（空串 = 无覆盖）
	ServerSettingsRevision   int64
	ServerSettingsError      string
	ServerSettingsReportedAt *time.Time
	SortOrder                int
	CreatedAt                time.Time
}

// serverCols 是 Server 各字段对应的列清单。
const serverCols = `id, alias, token, last_seen_at, xray_version, agent_version, agent_capabilities, address, addresses, address_mode, learned_addr, nic_addresses, config_drift, machine_type, allowed_ports, tags, country_code, location, non_direct, kind, external_link, external_config, panel_latency_ms, panel_probed_at, credential_epoch, credential_committed, credential_pending_token, credential_exchange_id, last_connected_at, last_disconnected_at, last_reconnected_at, reconnect_count, last_disconnect_reason, agent_settings_revision, agent_settings_error, agent_settings_reported_at, custom_settings, server_settings_revision, server_settings_error, server_settings_reported_at, sort_order, created_at`

func scanServer(row interface{ Scan(...any) error }) (*Server, error) {
	var srv Server
	var lastSeen, lastConnected, lastDisconnected, lastReconnected, settingsReported, serverSettingsReported, panelProbed sql.NullTime
	var panelLatency sql.NullInt64
	var xrayVer, agentVer sql.NullString
	err := row.Scan(&srv.ID, &srv.Alias, &srv.Token, &lastSeen, &xrayVer, &agentVer, &srv.AgentCapabilities, &srv.Address, &srv.Addresses, &srv.AddressMode, &srv.LearnedAddr, &srv.NICAddresses, &srv.ConfigDrift, &srv.MachineType, &srv.AllowedPorts, &srv.Tags, &srv.CountryCode, &srv.Location, &srv.NonDirect, &srv.Kind, &srv.ExternalLink, &srv.ExternalConfig, &panelLatency, &panelProbed, &srv.CredentialEpoch, &srv.CredentialCommitted, &srv.CredentialPendingToken, &srv.CredentialExchangeID, &lastConnected, &lastDisconnected, &lastReconnected, &srv.ReconnectCount, &srv.LastDisconnectReason, &srv.AgentSettingsRevision, &srv.AgentSettingsError, &settingsReported, &srv.CustomSettings, &srv.ServerSettingsRevision, &srv.ServerSettingsError, &serverSettingsReported, &srv.SortOrder, &srv.CreatedAt)
	if err != nil {
		return nil, err
	}
	if lastSeen.Valid {
		t := lastSeen.Time
		srv.LastSeenAt = &t
	}
	if panelLatency.Valid {
		value := int(panelLatency.Int64)
		srv.PanelLatencyMS = &value
	}
	if panelProbed.Valid {
		t := panelProbed.Time
		srv.PanelProbedAt = &t
	}
	if lastConnected.Valid {
		t := lastConnected.Time
		srv.LastConnectedAt = &t
	}
	if lastDisconnected.Valid {
		t := lastDisconnected.Time
		srv.LastDisconnectedAt = &t
	}
	if lastReconnected.Valid {
		t := lastReconnected.Time
		srv.LastReconnectedAt = &t
	}
	srv.XrayVersion = xrayVer.String
	srv.AgentVersion = agentVer.String
	if settingsReported.Valid {
		t := settingsReported.Time
		srv.AgentSettingsReportedAt = &t
	}
	if serverSettingsReported.Valid {
		t := serverSettingsReported.Time
		srv.ServerSettingsReportedAt = &t
	}
	return &srv, nil
}

// ServerDraft 打包 CreateServer 的入参（连续字符串参数较多，避免位置参数错序）：
// BootstrapToken 为一次性 bootstrap token（§11）；Address 为管理员指定的公网地址（§4），
// 空串表示留待 session.open 时按 RemoteAddr 自动学习（NAT 类型强制必填，由 panel 校验）；
// MachineType/AllowedPorts 为 NAT 元数据（§21，面板侧，不下发 agent）。
type ServerDraft struct {
	Alias          string
	Address        string
	BootstrapToken string
	MachineType    string
	AllowedPorts   string
	Tags           string
	CountryCode    string
	Location       string
	NonDirect      bool   // 非直连（大陆不可直连）：Ban 告警巡检跳过（§告警分类）
	Kind           string // managed（空值等价）| external：未托管外部直链节点
	ExternalLink   string // 外部直链原文（kind=external）
	ExternalConfig string // 外部出口规格 JSON（kind=external）
}

// IsExternal 报告服务器是否为未托管外部直链节点（无 Agent，仅作链路最后一跳）。
func (srv *Server) IsExternal() bool { return srv.Kind == ServerKindExternal }

// ParseExternalExit 解析外部出口规格（非外部服务器/解析失败返回 nil）。
func (srv *Server) ParseExternalExit() *shared.ExternalExit {
	if !srv.IsExternal() || srv.ExternalConfig == "" {
		return nil
	}
	var exit shared.ExternalExit
	if err := json.Unmarshal([]byte(srv.ExternalConfig), &exit); err != nil {
		return nil
	}
	return &exit
}

// DefaultTrafficPlan 与启动回填一致，默认从指定日期起按月统计出站流量，不限额。
func DefaultTrafficPlan(date string) ServerTrafficPlan {
	return ServerTrafficPlan{AccountingMode: "outbound", ResetAnchorOn: date,
		ResetCount: 1, ResetUnit: "month", TrackingStartedOn: date}
}

// CreateServer 与面板创建一样，原子写入默认流量计划，避免重启时才确定计费周期。
func (s *Store) CreateServer(ctx context.Context, draft ServerDraft) (int64, error) {
	today := time.Now().In(s.TimezoneLocation(ctx)).Format("2006-01-02")
	return s.CreateServerWithPlans(ctx, draft, nil, DefaultTrafficPlan(today))
}

func (s *Store) createServer(ctx context.Context, exec contextExecer, draft ServerDraft) (int64, error) {
	epoch := int64(1)
	if credential, err := shared.ParseCredential(draft.BootstrapToken); err == nil {
		epoch = credential.Epoch
	}
	addressMode := AddressModeAuto
	addresses := ""
	if draft.Address != "" {
		addressMode = AddressModeManual
		if raw, err := json.Marshal([]string{draft.Address}); err == nil {
			addresses = string(raw)
		}
	}
	kind := draft.Kind
	if kind == "" {
		kind = ServerKindManaged
	}
	machineType := draft.MachineType
	allowedPorts := draft.AllowedPorts
	if kind == ServerKindExternal {
		// 外部节点无 Agent、无入站能力：强制仅出口档 NAT 语义（既有入站能力校验天然拒绝
		// 其作入口/中间跳），端口段恒为空。
		machineType = MachineTypeNAT
		allowedPorts = ""
	}
	res, err := exec.ExecContext(ctx,
		`INSERT INTO servers (alias, address, addresses, address_mode, token, machine_type, allowed_ports, tags, country_code, location, non_direct, kind, external_link, external_config, credential_epoch, sort_order) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE((SELECT MAX(sort_order) FROM servers), 0) + 1)`,
		draft.Alias, draft.Address, addresses, addressMode, draft.BootstrapToken, machineType, allowedPorts, draft.Tags, draft.CountryCode, draft.Location, draft.NonDirect, kind, draft.ExternalLink, draft.ExternalConfig, epoch)
	if err != nil {
		return 0, fmt.Errorf("insert server: %w", err)
	}
	return res.LastInsertId()
}

// CreateServerWithPlans makes the server and its initial accounting policies
// visible together. Callers never observe a server missing its default plan.
func (s *Store) CreateServerWithPlans(
	ctx context.Context,
	draft ServerDraft,
	billing *ServerBilling,
	traffic ServerTrafficPlan,
) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin server creation: %w", err)
	}
	defer tx.Rollback()
	id, err := s.createServer(ctx, tx, draft)
	if err != nil {
		return 0, err
	}
	if billing != nil {
		billing.ServerID = id
		if err := upsertServerBilling(ctx, tx, *billing); err != nil {
			return 0, fmt.Errorf("save initial server billing: %w", err)
		}
	}
	traffic.ServerID = id
	if err := upsertServerTrafficPlan(ctx, tx, traffic); err != nil {
		return 0, fmt.Errorf("save initial server traffic plan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit server creation: %w", err)
	}
	return id, nil
}

// ServerByToken 按 token（bootstrap 或长期）查找服务器。
func (s *Store) ServerByToken(ctx context.Context, token string) (*Server, error) {
	srv, err := scanServer(s.conn.QueryRowContext(ctx,
		`SELECT `+serverCols+` FROM servers WHERE token = ? OR credential_pending_token = ?`, token, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query server by token: %w", err)
	}
	return srv, nil
}

// 凭证换发小状态机（§graceful-shutdown-agent-settings-design §6）：
//
//	bootstrap → pending（session.open 换发长期凭证，未提交）
//	pending  → committed（agent.credential.commit 后 bootstrap 失效）
//	committed → bootstrap（rotate-token 递增 epoch 并重置，旧凭证立即失效）
//
// 守卫：SetPendingCredential 仅在 committed=0 且无 pending 时写入（重复换发幂等返回
// 同一 pending）；CommitPendingCredential 校验 exchange_id 且要求存在 pending，
// 杜绝迟到 commit 与跨会话串线。
func (s *Store) SetPendingCredential(ctx context.Context, id int64, token, exchangeID string) (bool, error) {
	res, err := s.conn.ExecContext(ctx, `UPDATE servers
		SET credential_pending_token = ?, credential_exchange_id = ?
		WHERE id = ? AND credential_committed = 0 AND credential_pending_token = ''`,
		token, exchangeID, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) CommitPendingCredential(ctx context.Context, id int64, exchangeID string) (bool, error) {
	res, err := s.conn.ExecContext(ctx, `UPDATE servers
		SET token = credential_pending_token, credential_pending_token = '',
			credential_exchange_id = '', credential_committed = 1
		WHERE id = ? AND credential_committed = 0 AND credential_exchange_id = ?
			AND credential_pending_token != ''`, id, exchangeID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) RecordServerConnected(ctx context.Context, id int64, reconnect bool) error {
	if reconnect {
		_, err := s.conn.ExecContext(ctx, `UPDATE servers SET
			last_connected_at = CURRENT_TIMESTAMP,
			last_disconnected_at = NULL,
			last_reconnected_at = CURRENT_TIMESTAMP,
			reconnect_count = reconnect_count + 1 WHERE id = ?`, id)
		return err
	}
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET last_connected_at = CURRENT_TIMESTAMP, last_disconnected_at = NULL WHERE id = ?`, id)
	return err
}

func (s *Store) RecordServerDisconnected(ctx context.Context, id int64, reason string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET
		last_disconnected_at = CURRENT_TIMESTAMP, last_disconnect_reason = ? WHERE id = ?`, reason, id)
	return err
}

// ServerByID 按 id 查找服务器。
func (s *Store) ServerByID(ctx context.Context, id int64) (*Server, error) {
	srv, err := scanServer(s.conn.QueryRowContext(ctx,
		`SELECT `+serverCols+` FROM servers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query server by id: %w", err)
	}
	return srv, nil
}

// ListServers 列出全部服务器（按 sort_order 升序、id 升序回退）。
func (s *Store) ListServers(ctx context.Context) ([]Server, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT `+serverCols+` FROM servers ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list servers: %w", err)
	}
	defer rows.Close()
	var out []Server
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, fmt.Errorf("scan server: %w", err)
		}
		out = append(out, *srv)
	}
	return out, rows.Err()
}

// ReorderServers 按给定 server_ids 顺序持久化服务器卡片显示顺序：
// 仅重排 orderedIDs 所占据的原槽位，未出现在 orderedIDs 中的服务器（例如另一面板分组、
// 筛选态下隐藏项或并发新建服务器）保持原有相对位置不变，随后统一重编号为 1..N。
func (s *Store) ReorderServers(ctx context.Context, orderedIDs []int64) error {
	if len(orderedIDs) == 0 {
		return fmt.Errorf("%w: server_ids 不能为空", ErrInvalidServerOrder)
	}
	seen := make(map[int64]bool, len(orderedIDs))
	for _, id := range orderedIDs {
		if id <= 0 {
			return fmt.Errorf("%w: invalid server id %d", ErrInvalidServerOrder, id)
		}
		if seen[id] {
			return fmt.Errorf("%w: duplicate server id %d", ErrInvalidServerOrder, id)
		}
		seen[id] = true
	}

	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return fmt.Errorf("begin reorder servers: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM servers ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return fmt.Errorf("query existing server order: %w", err)
	}
	var existing []int64
	existingSet := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scan server id: %w", err)
		}
		existing = append(existing, id)
		existingSet[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate server ids: %w", err)
	}
	rows.Close()

	for _, id := range orderedIDs {
		if !existingSet[id] {
			return fmt.Errorf("%w: server %d", ErrNotFound, id)
		}
	}

	merged := make([]int64, len(existing))
	cursor := 0
	for i, id := range existing {
		if seen[id] {
			merged[i] = orderedIDs[cursor]
			cursor++
		} else {
			merged[i] = id
		}
	}

	stmt, err := tx.PrepareContext(ctx, `UPDATE servers SET sort_order = ? WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("prepare update server sort_order: %w", err)
	}
	defer stmt.Close()

	for i, id := range merged {
		if _, err := stmt.ExecContext(ctx, i+1, id); err != nil {
			return fmt.Errorf("update sort_order for server %d: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reorder servers: %w", err)
	}
	return nil
}

// RotateServerToken 重写服务器 token：session.open 成功后 bootstrap token 换发为长期凭证（§11）。
func (s *Store) RotateServerToken(ctx context.Context, id int64, newToken string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET token = ?, credential_committed = 0,
			credential_pending_token = '', credential_exchange_id = '' WHERE id = ?`, newToken, id)
	return err
}

// UpdateServerAddress 由管理员修改服务器公网地址（§4"地址变更由管理员修改"）；
// 非空切换为手工模式，置空切换为自动模式并在下次 session.open 重新学习
// （NAT 类型禁止置空，由 panel 校验）。地址同时并入地址列表（不存在时）。
func (s *Store) UpdateServerAddress(ctx context.Context, id int64, address string) error {
	mode := AddressModeManual
	if address == "" {
		mode = AddressModeAuto
	}
	if address != "" {
		// addresses 为 '' 时 json_each 报 malformed JSON，用 COALESCE 归一为 '[]'。
		if _, err := s.conn.ExecContext(ctx,
			`UPDATE servers SET address = ?, address_mode = ?,
				addresses = CASE
					WHEN EXISTS (SELECT 1 FROM json_each(COALESCE(NULLIF(addresses, ''), '[]')) WHERE value = ?) THEN addresses
					WHEN addresses = '' THEN json_array(?)
					ELSE json_insert(addresses, '$[#]', ?) END
			WHERE id = ?`, address, mode, address, address, address, id); err != nil {
			return err
		}
		return nil
	}
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET address = ?, address_mode = ? WHERE id = ?`, address, mode, id)
	return err
}

// ParseServerAddresses 容错解析地址列表 JSON（空串/非法 JSON = 空列表）。
func ParseServerAddresses(raw string) []string {
	if raw == "" {
		return nil
	}
	var addrs []string
	if err := json.Unmarshal([]byte(raw), &addrs); err != nil {
		return nil
	}
	return addrs
}

// ServerAddressSet 返回服务器当前可用公网地址集合：地址列表 ∪ 默认地址 ∪ 学习地址。
func ServerAddressSet(srv *Server) map[string]bool {
	set := map[string]bool{}
	for _, a := range ParseServerAddresses(srv.Addresses) {
		if a != "" {
			set[a] = true
		}
	}
	if srv.Address != "" {
		set[srv.Address] = true
	}
	if srv.LearnedAddr != "" {
		set[srv.LearnedAddr] = true
	}
	return set
}

// ResolveServerAddress 解析链路 hop 的地址引用：selected 非空且仍 ∈ 服务器当前地址
// 集合时返回 selected，否则回退服务器默认地址（地址列表化后引用可能失效，§9）。
func ResolveServerAddress(srv *Server, selected string) string {
	if selected != "" && ServerAddressSet(srv)[selected] {
		return selected
	}
	return srv.Address
}

// ResolveDialableAddress 解析「dialer 服务器拨向 target 服务器」时应使用的公网地址（§9）。
// 首选 target 跳的地址引用（ResolveServerAddress）；若该地址族不在 dialer 自身的公网
// 地址族内（例如仅 IPv4 的出口机执行反向链 bridge 拨 IPv6 入口机的 portal），则从
// target 地址集合（默认地址优先，随后地址列表/学习地址）中挑选 dialer 可用族的地址。
// dialer 无字面量地址（为空或仅域名）时无法静态判定可用族，保持首选地址不变。
func ResolveDialableAddress(target, dialer *Server, selected string) string {
	if target == nil {
		return ""
	}
	preferred := ResolveServerAddress(target, selected)
	if dialer == nil {
		return preferred
	}
	families := dialerAddressFamilies(dialer)
	if families == nil || dialerReachable(preferred, families) {
		return preferred
	}
	candidates := make([]string, 0, len(ParseServerAddresses(target.Addresses))+2)
	candidates = append(candidates, target.Address)
	candidates = append(candidates, ParseServerAddresses(target.Addresses)...)
	candidates = append(candidates, target.LearnedAddr)
	for _, candidate := range shared.DedupeAddresses(candidates) {
		if dialerReachable(candidate, families) {
			return candidate
		}
	}
	return preferred
}

// dialerAddressFamilies 返回服务器公网地址集合中字面量地址覆盖的地址族（ipv4/ipv6）。
// 域名条目 DNS 记录族未知，不参与约束；完全没有字面量地址（无地址或仅域名）时返回
// nil，表示不做地址族约束。
func dialerAddressFamilies(srv *Server) map[string]bool {
	families := map[string]bool{}
	addrs := append([]string{srv.Address, srv.LearnedAddr}, ParseServerAddresses(srv.Addresses)...)
	for _, addr := range addrs {
		if addr == "" {
			continue
		}
		family := shared.AddressFamily(addr)
		if family == shared.AddressFamilyDomain {
			continue
		}
		families[family] = true
	}
	if len(families) == 0 {
		return nil
	}
	return families
}

// dialerReachable 报告拨号目标地址是否落在 dialer 可用族内；域名族未知，不因族约束改写。
func dialerReachable(addr string, families map[string]bool) bool {
	family := shared.AddressFamily(addr)
	if family == shared.AddressFamilyDomain {
		return true
	}
	return families[family]
}

// UpdateServerAddresses 由管理员整体更新地址列表与默认地址（§9）：
// defaultAddr 必须 ∈ addrs（或 addrs 为空时 defaultAddr 亦为空）；
// 默认地址非空切换 manual，空切换 auto（NAT 禁止置空由 panel 校验）。
func (s *Store) UpdateServerAddresses(ctx context.Context, id int64, addrs []string, defaultAddr string) error {
	addrs = shared.DedupeAddresses(addrs)
	found := false
	for _, a := range addrs {
		if a == defaultAddr {
			found = true
			break
		}
	}
	if defaultAddr != "" && !found {
		return fmt.Errorf("默认地址须属于地址列表")
	}
	if defaultAddr != "" && len(addrs) == 0 {
		addrs = []string{defaultAddr}
	}
	mode := AddressModeManual
	if defaultAddr == "" {
		mode = AddressModeAuto
	}
	raw, err := json.Marshal(addrs)
	if err != nil {
		return err
	}
	_, err = s.conn.ExecContext(ctx,
		`UPDATE servers SET address = ?, addresses = ?, address_mode = ? WHERE id = ?`,
		defaultAddr, string(raw), mode, id)
	return err
}

// RefreshServerAddresses 按 session.open 学习结果合并刷新地址列表（§9）：
// 访问流学到的 learned 居首（auto 模式下即默认地址，与 address 列一致），随后为
// NIC 上报的公网地址，最后保留管理员手工条目（旧列表 − 旧自动来源集合还原）。
// 全部合并去重，不做同族覆盖；采不到公网地址的族在列表中自然缺失。
func (s *Store) RefreshServerAddresses(ctx context.Context, srv *Server, learned string, nicPublic []string) error {
	prevAuto := map[string]bool{}
	if srv.LearnedAddr != "" {
		prevAuto[srv.LearnedAddr] = true
	}
	for _, a := range ParseServerAddresses(srv.NICAddresses) {
		prevAuto[a] = true
	}
	auto := []string{}
	if learned != "" {
		auto = append(auto, learned)
	}
	auto = append(auto, nicPublic...)
	manual := []string{}
	for _, a := range ParseServerAddresses(srv.Addresses) {
		if !prevAuto[a] {
			manual = append(manual, a)
		}
	}
	merged := shared.DedupeAddresses(append(auto, manual...))
	// 默认地址（address 列）须始终在列表中：manual 模式下管理员指定的地址
	// 可能恰与旧自动来源同名而被误归为 prevAuto，这里兜底补回。
	// auto 模式下 address 列即上次 learnedAddr（已含于 prevAuto），不兜底，避免旧学习地址滞留。
	if srv.Address != "" && srv.AddressMode == AddressModeManual {
		found := false
		for _, a := range merged {
			if a == srv.Address {
				found = true
				break
			}
		}
		if !found {
			merged = append(merged, srv.Address)
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	_, err = s.conn.ExecContext(ctx, `UPDATE servers SET addresses = ? WHERE id = ?`, string(raw), srv.ID)
	return err
}

// UpdateServerAlias modifies the administrator-facing server name.
func (s *Store) UpdateServerAlias(ctx context.Context, id int64, alias string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET alias = ? WHERE id = ?`, alias, id)
	return err
}

// UpdateServerAllowedPorts 修改 NAT 可用端口段（§21，JSON 串；收窄校验由 panel 负责）。
func (s *Store) UpdateServerAllowedPorts(ctx context.Context, id int64, allowedPorts string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET allowed_ports = ? WHERE id = ?`, allowedPorts, id)
	return err
}

// UpdateServerMachineType 更新托管服务器的机器类型（direct|nat）与可用端口段。
func (s *Store) UpdateServerMachineType(ctx context.Context, id int64, machineType, allowedPorts string) error {
	if machineType == MachineTypeDirect {
		allowedPorts = ""
	}
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET machine_type = ?, allowed_ports = ? WHERE id = ?`, machineType, allowedPorts, id)
	return err
}

// ConvertServerToExternal 将托管服务器转换为未托管外部直链节点：
// 吊销并轮换凭证 epoch、清空托管运行时状态与 Ban 观察、废弃在途/排队命令。
func (s *Store) ConvertServerToExternal(ctx context.Context, id int64, newToken string, epoch int64, externalLink, externalConfig, address string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	addresses := ""
	addressMode := AddressModeManual
	if address != "" {
		if raw, mErr := json.Marshal([]string{address}); mErr == nil {
			addresses = string(raw)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE servers SET
		kind = ?, machine_type = ?, allowed_ports = '',
		external_link = ?, external_config = ?,
		address = ?, addresses = ?, address_mode = ?,
		token = ?, credential_epoch = ?, credential_committed = 0,
		credential_pending_token = '', credential_exchange_id = '',
		config_drift = 0, last_seen_at = NULL,
		last_connected_at = NULL, last_disconnected_at = NULL, last_reconnected_at = NULL,
		reconnect_count = 0, last_disconnect_reason = '',
		xray_version = NULL, agent_version = NULL,
		learned_addr = '', nic_addresses = '',
		panel_latency_ms = NULL, panel_probed_at = NULL,
		custom_settings = '',
		agent_settings_revision = 0, agent_settings_error = '', agent_settings_reported_at = NULL,
		server_settings_revision = 0, server_settings_error = '', server_settings_reported_at = NULL
		WHERE id = ?`,
		ServerKindExternal, MachineTypeNAT, externalLink, externalConfig,
		address, addresses, addressMode, newToken, epoch, id); err != nil {
		return fmt.Errorf("convert server to external: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM server_ban_watch WHERE server_id = ?`, id); err != nil {
		return fmt.Errorf("clear server ban watch: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, error = ?, updated_at = CURRENT_TIMESTAMP
		WHERE server_id = ? AND status IN (?, ?)`,
		CommandStatusAbandoned, "服务器已转为外部直链节点", id, CommandStatusQueued, CommandStatusSent); err != nil {
		return fmt.Errorf("abandon pending commands on server conversion: %w", err)
	}
	return tx.Commit()
}

// ConvertServerToManaged 将未托管外部直链节点转换为托管服务器（direct 或 nat）：
// 清空外部配置与面板探测延迟，并写入新的 bootstrap 凭证等待安装接入。
func (s *Store) ConvertServerToManaged(ctx context.Context, id int64, newBootstrapToken string, epoch int64, machineType, allowedPorts string) error {
	if machineType == MachineTypeDirect {
		allowedPorts = ""
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE servers SET
		kind = ?, machine_type = ?, allowed_ports = ?,
		external_link = '', external_config = '',
		panel_latency_ms = NULL, panel_probed_at = NULL,
		token = ?, credential_epoch = ?, credential_committed = 0,
		credential_pending_token = '', credential_exchange_id = '',
		last_seen_at = NULL,
		last_connected_at = NULL, last_disconnected_at = NULL, last_reconnected_at = NULL,
		reconnect_count = 0, last_disconnect_reason = '',
		config_drift = 0, xray_version = NULL, agent_version = NULL,
		agent_settings_revision = 0, agent_settings_error = '', agent_settings_reported_at = NULL,
		server_settings_revision = 0, server_settings_error = '', server_settings_reported_at = NULL
		WHERE id = ?`,
		ServerKindManaged, machineType, allowedPorts, newBootstrapToken, epoch, id); err != nil {
		return fmt.Errorf("convert server to managed: %w", err)
	}
	return tx.Commit()
}

// UpdateServerPeerProbe 记录面板到该服务器的 TCP 连通延迟（外部直链节点用：
// 无 Agent 时以面板侧拨号替代三网测速；latencyMS 为 nil 表示失败/超时，仍更新时间戳）。
func (s *Store) UpdateServerPeerProbe(ctx context.Context, id int64, latencyMS *int, at time.Time) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET panel_latency_ms = ?, panel_probed_at = ? WHERE id = ?`,
		latencyMS, at.UTC(), id)
	return err
}

// UpdateServerExternalLink 更新未托管服务器的外部直链与解析规格（仅 kind=external）。
func (s *Store) UpdateServerExternalLink(ctx context.Context, id int64, link, config, address string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET external_link = ?, external_config = ?, address = ?, address_mode = ? WHERE id = ?`,
		link, config, address, AddressModeManual, id)
	return err
}

// UpdateServerTags 整体替换服务器管理标签（JSON 字符串数组）。
func (s *Store) UpdateServerTags(ctx context.Context, id int64, tags string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET tags = ? WHERE id = ?`, tags, id)
	return err
}

// UpdateServerGeography 修改名称模板使用的国家与位置元数据。
func (s *Store) UpdateServerGeography(ctx context.Context, id int64, countryCode, location string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET country_code = ?, location = ? WHERE id = ?`, countryCode, location, id)
	return err
}

// UpdateServerNonDirect 更新「非直连」属性（大陆不可直连）：启用后 Ban 告警巡检
// 跳过该服务器（§告警分类）；既有观察状态由巡检下一轮清除。
func (s *Store) UpdateServerNonDirect(ctx context.Context, id int64, nonDirect bool) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET non_direct = ? WHERE id = ?`, nonDirect, id)
	if err != nil {
		return fmt.Errorf("update server non_direct: %w", err)
	}
	return nil
}

// TouchServer 更新 last_seen_at、xray 版本与 agent 版本（session.open 携带，§13）及公网地址（§9）：
// address 为生效公网地址（管理员已指定时与库中一致），learnedAddr 为本次拨入学习的地址，
// nicAddrs 为 agent 上报的网卡非回环地址 JSON 数组（空串 = 本次未上报，保留旧值）。
func (s *Store) TouchServer(ctx context.Context, id int64, xrayVersion, agentVersion, address, learnedAddr, nicAddrs string) error {
	if nicAddrs == "" {
		_, err := s.conn.ExecContext(ctx,
			`UPDATE servers SET last_seen_at = CURRENT_TIMESTAMP, xray_version = ?, agent_version = ?, address = ?, learned_addr = ? WHERE id = ?`,
			xrayVersion, agentVersion, address, learnedAddr, id)
		return err
	}
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET last_seen_at = CURRENT_TIMESTAMP, xray_version = ?, agent_version = ?, address = ?, learned_addr = ?, nic_addresses = ? WHERE id = ?`,
		xrayVersion, agentVersion, address, learnedAddr, nicAddrs, id)
	return err
}

// SetServerCapabilities 记录 Agent 握手声明的能力集合（逗号分隔），
// 旧 Agent 未声明时写入空串；用于设备凭据能力门控（旧 Agent 明确降级）。
func (s *Store) SetServerCapabilities(ctx context.Context, id int64, abilities string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE servers SET agent_capabilities = ? WHERE id = ?`, abilities, id)
	return err
}

// HasCapability 报告服务器最近一次握手的 Agent 是否声明指定能力。
func (srv Server) HasCapability(name string) bool {
	if srv.IsExternal() {
		return false
	}
	for _, item := range strings.Split(srv.AgentCapabilities, ",") {
		if strings.TrimSpace(item) == name {
			return true
		}
	}
	return false
}

// SupportsDeviceCredentials 报告服务器最近一次握手的 Agent 是否声明设备凭据能力。
func (srv Server) SupportsDeviceCredentials() bool {
	return srv.HasCapability(shared.CapabilityDeviceCredentialsV1)
}

// SupportsSyncChunks 报告服务器最近一次握手的 Agent 是否支持应用层分段同步。
func (srv Server) SupportsSyncChunks() bool {
	return srv.HasCapability(shared.CapabilitySyncChunksV1)
}

// UpdateServerVersion 仅更新 xray 版本（telemetry 周期携带，升级后据此刷新展示，§13）。
func (s *Store) UpdateServerVersion(ctx context.Context, id int64, xrayVersion string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET xray_version = ? WHERE id = ?`, xrayVersion, id)
	return err
}

// SetServerDrift 设置配置漂移标志（§17，agent drift_report 驱动）。
func (s *Store) SetServerDrift(ctx context.Context, id int64, drifted bool) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers SET config_drift = ? WHERE id = ?`, drifted, id)
	return err
}

// ResetServerBootstrap 换发 bootstrap token 并将服务器重置回 bootstrap 状态
// （last_seen_at 置空，下次 session.open 重新换发长期凭证，§5/§11）。
func (s *Store) ResetServerBootstrap(ctx context.Context, id int64, newBootstrapToken string) error {
	credential, err := shared.ParseCredential(newBootstrapToken)
	if err != nil {
		return err
	}
	_, err = s.conn.ExecContext(ctx,
		`UPDATE servers SET token = ?, credential_epoch = ?, last_seen_at = NULL,
			credential_committed = 0, credential_pending_token = '', credential_exchange_id = '' WHERE id = ?`,
		newBootstrapToken, credential.Epoch, id)
	return err
}

// ReportAgentSettings records the last revision the Agent says it has applied.
// Synchronization status is derived by comparing this value to global desired.
func (s *Store) ReportAgentSettings(ctx context.Context, id, revision int64, applyError string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers
		 SET agent_settings_revision = ?, agent_settings_error = ?, agent_settings_reported_at = CURRENT_TIMESTAMP
		 WHERE id = ?`, revision, applyError, id)
	return err
}

// ServerCustomSettings 读取服务器覆盖；无覆盖返回 (nil, nil)。
func (s *Store) ServerCustomSettings(ctx context.Context, id int64) (*serverSettingsValue, error) {
	var raw string
	err := s.conn.QueryRowContext(ctx, `SELECT custom_settings FROM servers WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get server custom settings: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var value serverSettingsValue
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, fmt.Errorf("decode server custom settings: %w", err)
	}
	return &value, nil
}

// UpdateServerCustomSettings 写入服务器覆盖；settings 为 nil 时写入 tombstone
// （XrayVersion=nil）清除覆盖。每次写入（含清除）revision+1，保证 effective revision 单调递增。
func (s *Store) UpdateServerCustomSettings(ctx context.Context, id int64, settings *shared.ServerSettings) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT custom_settings FROM servers WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("get server custom settings: %w", err)
	}
	revision := int64(0)
	if strings.TrimSpace(raw) != "" {
		var current serverSettingsValue
		if err := json.Unmarshal([]byte(raw), &current); err != nil {
			return fmt.Errorf("decode server custom settings: %w", err)
		}
		revision = current.Revision
	}
	if settings == nil {
		value := serverSettingsValue{Revision: revision + 1}
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE servers SET custom_settings = ? WHERE id = ?`, string(encoded), id); err != nil {
			return fmt.Errorf("clear server custom settings: %w", err)
		}
		return tx.Commit()
	}
	if err := settings.Validate(); err != nil {
		return err
	}
	value := serverSettingsValue{Revision: revision + 1, XrayVersion: settings.XrayVersion}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE servers SET custom_settings = ? WHERE id = ?`, string(encoded), id); err != nil {
		return fmt.Errorf("save server custom settings: %w", err)
	}
	return tx.Commit()
}

// EffectiveServerSettings 返回服务器生效设置 = 面板默认 + 字段级覆盖；
// effective revision = default.revision + custom.revision（单调递增）。
func (s *Store) EffectiveServerSettings(ctx context.Context, id int64) (shared.ServerSettings, int64, error) {
	settings, revision, err := s.DefaultServerSettings(ctx)
	if err != nil {
		return shared.ServerSettings{}, 0, err
	}
	custom, err := s.ServerCustomSettings(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return shared.ServerSettings{}, 0, err
	}
	if err != nil {
		return shared.ServerSettings{}, 0, err
	}
	if custom != nil {
		if custom.XrayVersion != nil {
			settings.XrayVersion = custom.XrayVersion
		}
		revision += custom.Revision
	}
	return settings, revision, nil
}

// ReportServerSettings records the last effective revision the Agent applied.
func (s *Store) ReportServerSettings(ctx context.Context, id, revision int64, applyError string) error {
	_, err := s.conn.ExecContext(ctx,
		`UPDATE servers
		 SET server_settings_revision = ?, server_settings_error = ?, server_settings_reported_at = CURRENT_TIMESTAMP
		 WHERE id = ?`, revision, applyError, id)
	return err
}

// DeleteServerCascade 删除服务器及其节点与命令记录（§10 删除服务器）。
func (s *Store) DeleteServerCascade(ctx context.Context, id int64) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 先废弃该服务器上未终结的 revision 任务（旧 revision 清理任务等），
	// 与命令删除同一事务：避免删除后遗留 queued 任务与悬空 command_id 永久阻塞链状态。
	if _, err := tx.ExecContext(ctx, `UPDATE chain_revision_tasks SET status=?, error=?, updated_at=CURRENT_TIMESTAMP
		WHERE server_id=? AND status IN (?, ?)`,
		RevisionTaskAbandoned, "服务器已删除", id, RevisionTaskPending, RevisionTaskQueued); err != nil {
		return fmt.Errorf("delete server cascade: abandon revision tasks: %w", err)
	}
	// 服务器间延迟（§链路统计）：本机发起与对端（其他服务器测本机）的双向样本一并清除。
	for _, q := range []string{
		`DELETE FROM server_latency_probes WHERE from_server = ? OR to_server = ?`,
		`DELETE FROM server_latency_history WHERE from_server = ? OR to_server = ?`,
		`DELETE FROM server_pair_watch WHERE from_server = ? OR to_server = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id, id); err != nil {
			return fmt.Errorf("delete server cascade: %w", err)
		}
	}
	if _, err := clearChainHopGraphsForServerTx(tx, id); err != nil {
		return fmt.Errorf("delete server cascade: %w", err)
	}
	for _, q := range []string{
		`DELETE FROM user_nodes WHERE node_id IN (SELECT id FROM nodes WHERE server_id = ?
			AND id NOT IN (SELECT service_node_id FROM chains WHERE deleted_at IS NULL))`,
		`DELETE FROM server_test_result_chunks WHERE server_id = ?`,
		`DELETE FROM server_inspection_runs WHERE server_id = ?`,
		`DELETE FROM server_test_tasks WHERE server_id = ?`,
		`DELETE FROM commands WHERE server_id = ?`,
		`DELETE FROM nodes WHERE server_id = ?
			AND id NOT IN (SELECT service_node_id FROM chains WHERE deleted_at IS NULL)`,
		// 受影响链已先标记 invalid；这里只清除残余工作引用，revision 快照保留历史。
		`DELETE FROM chain_hops WHERE server_id = ?`,
		`DELETE FROM traffic_cursors WHERE server_id = ?`,
		`DELETE FROM server_metric_history WHERE server_id = ?`,
		`DELETE FROM server_metrics WHERE server_id = ?`,
		`DELETE FROM server_network_usage_daily WHERE server_id = ?`,
		`DELETE FROM server_traffic_plans WHERE server_id = ?`,
		`DELETE FROM server_billing WHERE server_id = ?`,
		`DELETE FROM server_ban_watch WHERE server_id = ?`,
		`DELETE FROM servers WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return fmt.Errorf("delete server cascade: %w", err)
		}
	}
	return tx.Commit()
}
