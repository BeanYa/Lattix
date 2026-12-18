import type { components } from './api-contract.generated'

export interface DashboardStats {
  servers: number
  servers_online: number
  links: number
  links_active: number
  links_degraded: number
  users: number
}

export interface ServerMetrics {
  load1: number
  load5: number
  load15: number
  cpu_percent: number | null
  mem_total: number
  mem_used: number
  disk_total: number
  disk_used: number
  network_interface: string
  network_tx_bytes: number
  network_rx_bytes: number
  network_tx_bps: number | null
  network_rx_bps: number | null
  uptime_seconds: number
  latency_ms: number | null
  updated_at: string
}

export interface ServerMetricSeries {
  server_id: number
  samples: ServerMetrics[]
}

// NAT 可用端口段的一项（§21）：外部段 [pub_start,pub_end] 映射到内部监听段；
// listen_* 省略 = 1:1 映射。
export interface PortRange {
  pub_start: number
  pub_end: number
  listen_start?: number
  listen_end?: number
}

export type MachineType = 'direct' | 'nat'
// external：未托管外部直链节点（没有 Agent，不参与连接管理）。
export type ServerConnectionState =
  | 'never_connected'
  | 'connecting'
  | 'reconnecting'
  | 'online'
  | 'updating'
  | 'offline'
  | 'auth_rejected'
  | 'external'
export type AgentSessionKind = 'initial' | 'reconnect'

export interface Provider {
  id: number
  name: string
  website_url: string
}

export type BillingStatus = 'disabled' | 'active' | 'due_today' | 'assumed_valid' | 'expired'
export type IntervalUnit = 'day' | 'month' | 'year'
export type TrafficAccountingMode = 'outbound' | 'bidirectional' | 'max'

export interface ConvertedCost {
  amount_minor: number
  currency: string
  rate_date: string
  source: 'identity' | 'frankfurter' | 'custom_anchor'
  anchor_currency?: string
}

export interface BillingProfile {
  enabled: boolean
  provider: Provider | null
  amount_minor: number
  currency: string
  service_started_on: string
  interval_count: number
  interval_unit: IntervalUnit
  next_renewal_on: string
  status: BillingStatus
  assumed_valid_through: string
  status_changed_at: string
  public_converted?: ConvertedCost
  custom_converted?: ConvertedCost
}

export interface TrafficPlan {
  quota_bytes: number | null
  accounting_mode: TrafficAccountingMode
  reset_anchor_on: string
  reset_count: number
  reset_unit: IntervalUnit
  period_started_on: string
  next_reset_on: string
  tx_bytes: number
  rx_bytes: number
  used_bytes: number
  complete: boolean
}

export interface BillingInput {
  enabled: boolean
  provider_id: number
  amount_minor: number
  currency: string
  service_started_on: string
  interval_count: number
  interval_unit: IntervalUnit
  next_renewal_on: string
}

export type BillingStatsGranularity = 'day' | 'month' | 'year'
export type BillingStatsRateMode = 'public' | 'custom'

export interface BillingActualServerStats {
  server_id: number
  alias: string
  country_code: string
  location: string
  currency: string
  amount_minor: number
  interval_count: number
  interval_unit: IntervalUnit
  service_started_on: string
  status: BillingStatus
  days_active: number
  daily_minor: number
  daily_custom_minor?: number
  actual_costs_public: number[]
  actual_costs_custom?: number[]
}

export interface BillingActualStats {
  reporting_currency: string
  granularity: BillingStatsGranularity
  from: string
  to: string
  rate_mode: BillingStatsRateMode
  rate_date?: string
  custom_available: boolean
  periods: string[]
  servers: BillingActualServerStats[]
  actual_totals_public: number[]
  actual_totals_custom?: number[]
}

export interface BillingEstimatedServerStats {
  server_id: number
  alias: string
  country_code: string
  location: string
  currency: string
  amount_minor: number
  interval_count: number
  interval_unit: IntervalUnit
  service_started_on: string
  status: BillingStatus
  days_active: number
  daily_minor: number
  daily_custom_minor?: number
  monthly_minor: number
  annual_minor: number
  monthly_custom_minor?: number
  annual_custom_minor?: number
  estimated_costs_public: number[]
  estimated_costs_custom?: number[]
}

export interface BillingEstimatedStats {
  reporting_currency: string
  granularity: BillingStatsGranularity
  from: string
  to: string
  rate_mode: BillingStatsRateMode
  rate_date?: string
  custom_available: boolean
  periods: string[]
  servers: BillingEstimatedServerStats[]
  estimated_totals_public: number[]
  estimated_totals_custom?: number[]
}

export interface TrafficPlanInput {
  quota_bytes: number | null
  accounting_mode: TrafficAccountingMode
  reset_anchor_on: string
  reset_count: number
  reset_unit: IntervalUnit
}

export type ServerBanWatchState = 'normal' | 'suspected' | 'banned' | 'recovering'

// Ban 告警观察快照（§告警分类）：三网测速连续全丢包轮次与当前告警阶段
// （suspected ≥5 轮疑似被 Ban，banned ≥10 轮判定被 Ban，recovering 待取消告警）。
export interface ServerBanWatch {
  state: ServerBanWatchState
  loss_streak: number
  banned_at?: string | null
}

// 服务器类别：managed = 被控服务器（Agent 接入）；external = 未托管外部直链节点
// （仅作链路最后一跳，无 Agent、无入站能力）。
export type ServerKind = 'managed' | 'external'

// 外部直链节点规格（服务器 DTO 预览，凭据已打码）：链路创建/编辑与服务器页解析器共用。
export interface ExternalExit {
  protocol: 'vless' | 'vmess' | 'trojan' | 'shadowsocks' | 'socks' | 'http'
  address: string
  port: number
  uuid?: string
  username?: string
  password?: string
  method?: string
  cipher?: string
  flow?: string
  encryption?: string
  network?: string
  security?: string
  sni?: string
  fingerprint?: string
  public_key?: string
  short_id?: string
  path?: string
  host?: string
  service_name?: string
  mode?: string
}

// 外部直链解析预览（POST /api/server/parse-link）：不落库，仅用于新增/编辑服务器表单。
export interface ParseExternalLinkResponse {
  name: string
  protocol: ExternalExit['protocol']
  address: string
  port: number
  transport: string
  exit: ExternalExit
}

export interface Server {
  id: number
  alias: string
  kind: ServerKind
  external_link?: string
  external_exit?: ExternalExit
  connection_state: ServerConnectionState
  session_id?: string
  session_kind?: AgentSessionKind
  last_connected_at: string | null
  last_disconnected_at: string | null
  last_reconnected_at: string | null
  reconnect_count: number
  last_disconnect_reason: string
  last_seen_at: string | null
  xray_version: string | null
  agent_version: string | null
  address: string
  learned_addr: string
  nic_addresses: string[]
  addresses: string[] // 公网地址列表（§9）：首项通常是访问流学习地址；address 为默认地址
  config_drift: boolean
  machine_type: MachineType
  allowed_ports: PortRange[]
  tags: string[]
  country_code: string
  location: string
  non_direct: boolean // 非直连（大陆不可直连）：Ban 告警巡检跳过该服务器
  agent_settings_status: 'synced' | 'pending' | 'failed'
  agent_settings_revision: number
  agent_settings_desired_revision: number
  agent_settings_error: string
  agent_settings_reported_at: string | null
  custom_settings: ServerSettings | null
  effective_xray_version: string | null
  metrics: ServerMetrics | null
  panel_latency_ms?: number | null // 面板到外部节点的 TCP 延迟（毫秒；空 = 未探测/超时）
  panel_probed_at?: string | null // 最近一次面板探测时间
  billing: BillingProfile
  traffic_plan: TrafficPlan
  ban_watch?: ServerBanWatch | null // Ban 告警观察（§告警分类），null/缺省 = 从未进入观察
  sort_order?: number
  created_at: string
}

export type ServerTestCategory =
  | 'ip_quality'
  | 'tcp_ipv4'
  | 'tcp_ipv6'
  | 'large_packet_ipv4'
  | 'cernet_ipv4'
  | 'cernet2_ipv6'
  | 'return_route_ipv4'
  | 'return_route_ipv6'
  | 'connectivity'
  | 'speed'

export type ServerTestTaskStatus =
  'queued' | 'accepted' | 'running' | 'succeeded' | 'completed_with_errors' | 'failed'

export interface ServerTestCategoryProgress {
  category: ServerTestCategory
  status: string
  completed: number
  total: number
  message?: string
}

export interface ServerTestProgress {
  schema_version: number
  task_id: string
  generation: number
  sequence: number
  status: ServerTestTaskStatus
  phase: string
  completed: number
  total: number
  message?: string
  categories: ServerTestCategoryProgress[]
}

export interface ServerTestEnvironment {
  probe_method: string
  degraded: boolean
  degraded_reason?: string
  sandbox: string
  sandbox_reason?: string
  privileges: string
  ipv6_available?: boolean
}

export interface ServerTestCategoryResult {
  category: ServerTestCategory
  status: string
  summary?: Record<string, unknown>
  items?: Array<Record<string, unknown>>
  ip_quality?: IPQualityResult
  error_code?: string
  error_message?: string
}

export interface ServerTestReport {
  schema_version: number
  task_id: string
  generation: number
  status: ServerTestTaskStatus
  started_at: string
  completed_at: string
  agent_version: string
  catalog_version: string
  environment: ServerTestEnvironment
  categories: ServerTestCategoryResult[]
  error_code?: string
  error_message?: string
}

export interface ServerTestTask {
  server_id: number
  task_id: string
  generation: number
  source: 'manual' | 'inspection'
  status: ServerTestTaskStatus
  categories: ServerTestCategory[]
  catalog_version: string
  catalog_hashes: Record<string, string>
  progress?: ServerTestProgress
  result?: ServerTestReport
  error_code?: string
  error_message?: string
  agent_version?: string
  created_at: string
  accepted_at?: string
  started_at?: string
  completed_at?: string
  updated_at: string
}

export interface ServerTestCatalogStatus {
  available: boolean
  refreshing: boolean
  source_url: string
  fetched_at?: string
  catalog_sha256?: string
  last_attempt_at: string
  last_error?: string
  last_error_at?: string
  // 目录省市选项（§三网测速设置）：目录未就绪时省略。
  provinces?: string[]
  cities?: Record<string, string[]>
}

// 三网目录测速（§三网测速）：面板按测速省市设置推导目标并随 latency.probe 轮次
// 下发，agent 测速上报。latency_ms 为 null = 最近一轮失败/超时；loss_percent 为
// 统计窗口内失败占比（null = 窗口内无样本）；rounds 为最近约 1 小时内的逐轮结果
// （时间升序，末位即最新轮），供卡片色块条展示。
export interface CatalogProbeRound {
  latency_ms: number | null
  measured_at: string
}

export interface CatalogProbeRow {
  label: string
  carrier: 'telecom' | 'unicom' | 'mobile'
  latency_ms: number | null
  loss_percent: number | null
  samples: number
  rounds: CatalogProbeRound[]
  measured_at: string
}

export interface CatalogProbeStats {
  province: string
  city: string
  // 以服务器 ID（十进制字符串）为键；只含新鲜窗口内有样本的服务器。
  servers: Record<string, { rows: CatalogProbeRow[] }>
}

// 命令日志条目（GET /api/server/list-commands，§4）。
export type CommandStatus = components['schemas']['CommandStatus']

export interface CommandLog {
  id: number
  request_id: string
  trace_id: string
  type: string
  status: CommandStatus
  error?: string
  attempts: number
  created_at: string
  updated_at: string
}

export interface CreateServerResponse {
  server: Server
  bootstrap_token: string
  install_command: string
  install_insecure: boolean
}

export interface ServerExchangeFailure {
  chain_id: number
  name: string
  error: string
}

export interface ServerExchangeSummary {
  total: number
  exchanged: number
  waiting: number
  failed: number
  failed_chains: ServerExchangeFailure[]
}

export interface ServerUpdateRequest {
  server_id: number
  alias?: string
  kind?: ServerKind
  machine_type?: MachineType
  address?: string
  addresses?: string[]
  allowed_ports?: PortRange[] | null
  tags?: string[]
  country_code?: string
  location?: string
  non_direct?: boolean
  external_link?: string
  external_exit?: ExternalExit
  billing?: BillingInput
  traffic_plan?: TrafficPlanInput
  custom_settings?: ServerSettings
}

export interface UpdateServerResponse extends Server {
  bootstrap_token?: string
  install_command?: string
  install_insecure?: boolean
  exchange?: ServerExchangeSummary
}

export type NodeStatus = 'pending' | 'applying' | 'active' | 'failed'

export interface RealizedConfig {
  port: number
  public_key?: string
  short_id?: string
  server_name?: string
  flow?: string
  fingerprint?: string
  network?: string
  service_name?: string
  path?: string
  mode?: string
  host?: string
  method?: string
  encryption?: string
}

export interface Traffic {
  up: number
  down: number
}

export interface CleanupInbound {
  tag: string
  port: number
}

export interface CleanupXrayResult {
  removed_inbounds: CleanupInbound[]
  removed_pieces: string[]
}

export interface RebuiltInbound {
  tag: string
  port: number
  kind: string
}

export interface RebuildXrayResult {
  rebuilt_inbounds: RebuiltInbound[]
  rebuilt_pieces: string[]
  rolled_back: boolean
}

export type VirtualConfig = components['schemas']['VirtualConfig']

export interface XrayNode {
  id: number
  name: string
  server_id: number
  server_alias: string
  protocol: string
  port: number | null
  status: NodeStatus
  error: string | null
  traffic: Traffic | null
  config_template: VirtualConfig
  realized_config: RealizedConfig | null
  created_at: string
}

export interface CreateNodeRequest {
  name: string
  server_id: number
  protocol?: string
  port?: number
  short_id?: string
  dest?: string
  server_names?: string[]
  fingerprint?: string
  network?: string
  security?: string
  cert_mode?: string
  tls_domain?: string
  service_name?: string
  path?: string
  mode?: string
  host?: string
  flow?: string
  method?: string
  cipher?: string
  encryption?: string
  target_address?: string
  target_port?: number
  obfs_password?: string
  up_mbps?: number
  down_mbps?: number
  port_hop?: string
}

export type ChainStatus =
  | 'pending'
  | 'applying'
  | 'active'
  | 'degraded'
  | 'failed'
  | 'waiting_for_agent'
  | 'exchange_failed'
  | 'active_unconfirmed'
  | 'active_failed'
  | 'cleanup_pending'
  | 'invalid'
  | 'deleted'
export type ChainHopRole = 'entry' | 'middle' | 'exit'

export interface ChainFailoverEvent {
  id: number
  chain_id: number
  seq: number
  from_server_id: number
  from_server_alias?: string
  to_server_id: number
  to_server_alias?: string
  reason_code: string
  reason_detail: string
  revision_id: number
  created_at: string
}

export type TriggerTimeoutUnit = 'second' | 'minute' | 'hour'
export type TrafficThresholdUnit = 'percent' | 'GB' | 'TB'

export interface TriggerConfig {
  timeout_value?: number
  timeout_unit?: TriggerTimeoutUnit
  threshold_value?: number
  threshold_unit?: TrafficThresholdUnit
}

export interface OrchestrationNode {
  id: number
  kind: 'server' | 'trigger'
  server_id?: number
  address?: string
  listen_port?: number
  subject?: 'self' | 'root'
  action?: 'ban_suspected' | 'ban_banned' | 'agent_offline' | 'traffic_load' | 'recovered'
  priority: number
  config?: TriggerConfig
  is_root?: boolean
  active?: boolean
  owner_server_id?: number
  alias?: string
  country_code?: string
  location?: string
  kind_of_server?: 'managed' | 'external'
  online: boolean
  banned: boolean
}

export interface OrchestrationEdge {
  from: number
  to: number
}

export interface ChainOrchestration {
  template_id?: number
  template_name?: string
  template_revision?: number
  template_source_revision?: number
  overrides?: OrchestrationParamOverride[]
  template_sync_pending?: boolean
  root_server_id: number
  active_server_id: number
  triggered: boolean
  nodes: OrchestrationNode[]
  edges: OrchestrationEdge[]
}

export interface HopOrchestrationNodeInput {
  kind: 'server' | 'trigger'
  server_id?: number
  is_root?: boolean
  address?: string
  listen_port?: number
  subject?: 'self' | 'root'
  action?: 'ban_suspected' | 'ban_banned' | 'agent_offline' | 'traffic_load' | 'recovered'
  priority?: number
  config?: TriggerConfig
}

export interface OrchestrationGraph {
  nodes: HopOrchestrationNodeInput[]
  edges: OrchestrationEdge[]
}

export interface OrchestrationParamOverride {
  server_id: number
  address?: string
  listen_port?: number
}

export interface OrchestrationDraft extends OrchestrationGraph {
  template_id?: number
  template_revision?: number
  overrides?: OrchestrationParamOverride[]
}

export interface OrchestrationTemplate extends OrchestrationGraph {
  id: number
  name: string
  revision: number
  usage_count: number
  created_at: string
  updated_at: string
}

export interface OrchestrationTemplateImpact {
  chain_id: number
  chain_name: string
  seq: number
  redeploy: boolean
}

export interface OrchestrationTemplatePreview {
  revision: number
  preview_proof: string
  affected_chains: OrchestrationTemplateImpact[]
}

export interface OrchestrationTemplateDeleteRequest {
  id: number
  revision: number
  preview_proof: string
}

export interface OrchestrationTemplateSaveRequest extends OrchestrationGraph {
  id?: number
  name: string
  revision?: number
  preview_proof?: string
}

export interface HopOrchestrationSaveRequest {
  chain_id: number
  seq: number
  nodes: HopOrchestrationNodeInput[]
  edges: { from: number; to: number }[]
}

export interface ChainHop {
  id: number
  seq: number
  server_id: number
  server_alias: string
  role: ChainHopRole
  address: string // 该跳所选公网地址；空串 = 跟随服务器默认地址
  node_id: number
  status: NodeStatus
  error: string
  forward_port: number // entry 跳 = 订阅端口（监听侧）
  portal_port: number
  portal_public_key?: string
  tunnel_uuid?: string
  traffic?: ChainTraffic
  orchestration?: ChainOrchestration
}

export interface ChainTraffic {
  raw_up: number
  raw_down: number
  effective_up: number
  effective_down: number
}

export interface ChainTrafficBucket extends ChainTraffic {
  Date?: string
  date?: string
}

export interface ChainRevisionTask {
  key: string
  phase: 'apply' | 'cleanup'
  action: string
  kind: string
  hop_id: number
  server_id: number
  status: 'pending' | 'queued' | 'acked' | 'failed' | 'abandoned'
  error: string
}

export interface Chain {
  id: number
  name: string
  status: ChainStatus
  error: string // 失败时定位到跳
  created_at: string
  hops: ChainHop[] // 按 seq 升序：首位入口，末位出口
  service_node_id: number
  endpoint_id: number
  entry_port: number
  endpoint_status?: NodeStatus
  entry_shared?: boolean
  endpoint_error?: string
  traffic_multiplier: string
  traffic?: ChainTraffic
  published_revision_id: number
  desired_revision_id: number
  revision_status?: string
  revision_forced: boolean
  revision_tasks: ChainRevisionTask[]
  service_config?: VirtualConfig
  // 外部直链出口（未托管服务器）：非空时链路无出口业务节点，前端隐藏出口协议表单。
  service_external?: ExternalExit
  entry_config?: VirtualConfig | null
  failover_events?: ChainFailoverEvent[]
  orchestration_error?: string
}

// 管理端导出的分享链接：与订阅交付一致的协议 URI（凭据取所选用户）。
export interface ChainShareLink {
  protocol: string
  address: string
  port: number
  link: string
}

// 链路一览统计（§链路统计）：跳间段延迟（服务器对测速，tcp=复用链路监听端口 /
// icmp=回退来源）与今日负载。latency_ms 为 null = 最近一次该来源探测失败/超时。
export interface ChainSegmentStat {
  hop_id: number
  kind: 'tcp' | 'icmp'
  target_address: string
  target_port: number
  latency_ms: number | null
  sampled_at: string
}

export interface ChainStats {
  chain_id: number
  latency_ms: number | null
  segments: ChainSegmentStat[]
  today?: ChainTraffic
}

export interface ChainStatsResponse {
  chains: ChainStats[]
  today_up: number
  today_down: number
}

// 链路构图提交（§21）：依次入口 / 中间跳（0-2）/ 出口，出口携带业务节点协议表单，
// 入口端口可空 = 自动。node.server_id 由后端按 exit.server_id 覆盖。
// hop 引用可携带 address：空/省略 = 跟随服务器默认地址。
export interface ChainHopInput {
  server_id: number
  address?: string
}

export interface CreateChainRequest {
  orchestrations?: (OrchestrationDraft & { seq: number })[]
  name: string
  hops?: ChainHopInput[]
  entry: ChainHopInput
  middle: ChainHopInput[]
  exit: ChainHopInput
  entry_port?: number
  node: Omit<CreateNodeRequest, 'server_id' | 'name'>
  entry_node?: Omit<CreateNodeRequest, 'server_id' | 'name'>
  traffic_multiplier?: string
}

export interface EditChainRequest {
  orchestrations?: (OrchestrationDraft & { seq: number })[]
  chain_id: number
  name: string
  hops: ChainHopInput[]
  entry_port?: number
  node: Omit<CreateNodeRequest, 'server_id' | 'name'>
  entry_node?: Omit<CreateNodeRequest, 'server_id' | 'name'>
  traffic_multiplier: string
}

export interface SubUser {
  id: number
  name: string
  uuid: string
  /** 兼容字段：跨节点去重后的在线 IP 数。 */
  online_connections: number
  /** 跨节点去重在线 IP 数；无可信样本时为 null。 */
  online_ip_count?: number | null
  /** 跨节点去重在线设备数（仅已识别设备）；无可信样本时为 null。 */
  online_device_count?: number | null
  online_unidentified?: boolean
  online_unidentified_ip_count?: number
  online_has_sample?: boolean
  online_updated_at?: string | null
  sub_token: string
  sub_url: string
  sub_links_url: string
  node_ids: number[]
  chain_ids: number[]
  effective_chain_ids: number[]
  chain_assignments: Array<{
    id: number
    chain_id: number
    endpoint_id: number
    access_uuid: string
  }>
  traffic: Traffic | null
  expires_at: string | null
  expired: boolean
  disabled: boolean
  effective_at: string | null
  is_trial: boolean
  quota_exhausted: boolean
  traffic_limit: number
  traffic_reset_day: number
  sub_title: string
  sub_announcement: string
  plan_name: string
  app_url: string
  routing: SubscriptionRoutingProfile
  subscription_snapshot: SubscriptionSnapshotStatus
  external_subscriptions: UserExternalSubscription[]
  merged_traffic?: MergedTraffic
  created_at: string
}

export interface SubscriptionRoutingProfile {
  region_groups_enabled: boolean
  mode: 'suggested' | 'template'
  preset: 'minimal' | 'balanced' | 'comprehensive'
  categories: string[]
  portable_template_id: string
  mihomo_template_id: string
  singbox_template_id: string
  quanx_template_id: string
  user_configured: boolean
  assigned_portable_template_id: string
  assign_forced_portable: boolean
  assigned_mihomo_template_id: string
  assign_forced_mihomo: boolean
  assigned_singbox_template_id: string
  assign_forced_singbox: boolean
  assigned_quanx_template_id: string
  assign_forced_quanx: boolean
  assigned_suggested_categories: string[]
  /** 表单字段：勾选覆盖 → 保存写入强制级，不勾选 → 面板级（仅路由表单提交时携带）。 */
  forced?: boolean
}

/** SubscriptionDefaultConfig 是默认级模板配置（全局一份，模板指派页维护）。 */
export interface SubscriptionDefaultConfig {
  suggested_categories: string[]
  portable_template_id: string
  region_groups_enabled: boolean
}

export interface SubscriptionSnapshotStatus {
  status: 'missing' | 'pending' | 'ready' | 'error'
  error?: string
  revision: number
  source_label?: string
  generated_at?: string
  warnings?: string[]
}

export type SubscriptionPreviewFormat = 'clash' | 'singbox' | 'quanx' | 'quanx-config' | 'links'

export type SubscriptionPreviewStage = 'final' | 'pre'

export interface SubscriptionPreview {
  format: SubscriptionPreviewFormat
  stage?: SubscriptionPreviewStage
  revision: number
  content_type: string
  content: string
  generated_at: string
  warnings?: string[]
}

export interface SubscriptionRuleCategory {
  id: string
  label: string
  icon: string
  default: string
  in_minimal: boolean
  in_balanced: boolean
}

export interface SubscriptionTemplate {
  id: string
  name: string
  kind: 'portable' | 'acl4ssr' | 'mihomo' | 'singbox' | 'quanx'
  origin: 'local' | 'github' | 'builtin'
  source_url: string
  content?: string
  content_sha256: string
  license: string
  readonly: boolean
  fetched_at?: string
  last_attempt_at?: string
  last_error?: string
  created_at: string
  updated_at: string
}

export type CertInfo = components['schemas']['CertInfo']

export type TLSMode = '' | 'off' | 'cert' | 'acme' | 'path'

export interface ServerSettings {
  xray_version?: string | null
}

export interface AgentSettings {
  revision: number
  reconnect: {
    mode: 'infinite' | 'limited'
    max_retries: number
  }
  telemetry: {
    interval_seconds: number
  }
  drift_detection: {
    interval_seconds: number
  }
}

export type InspectionUnit = 'minute' | 'hour' | 'day' | 'month' | 'year'

export interface InspectionSchedule {
  every: number
  unit: InspectionUnit
  at?: string
}

export interface ReleaseInspectionSettings {
  agent: InspectionSchedule
  xray: InspectionSchedule
}

export interface ExchangeRate {
  base_currency: string
  quote_currency: string
  rate: string
  rate_date: string
  source: string
  fetched_at: string
}

export interface CustomExchangeRate {
  id: number
  source_currency: string
  source_amount: string
  target_currency: string
  target_amount: string
  enabled: boolean
  updated_at: string
}

export interface ExchangeRateSettings {
  reporting_currency: string
  rates: ExchangeRate[]
  custom_rates: CustomExchangeRate[]
}

export interface ReleaseVersions {
  kind: 'agent' | 'xray'
  versions: string[]
  fetched_at: string
  stale: boolean
  message?: string
}

export interface PanelSettings {
  timezone: string
  traffic_timezone: string
  traffic_stats_retention_days: number
  public_url: string
  panel_short: string
  trusted_proxies: string
  tls_mode: TLSMode
  tls_cert: CertInfo | null
  tls_key_set: boolean
  tls_domain: string
  tls_dir: string
  acme_domain: string
  acme_email: string
  running_tls_mode: 'off' | 'cert' | 'acme' | 'path'
  restart_required: boolean
  admin_user: string
  panel_version: string
  password_override: boolean
  alert_webhook_url: string
  alert_telegram_bot_token_set: boolean
  alert_telegram_chat_id: string
  operation_log_limit: number
  request_log_max_mb: number
  request_log_level: LogSeverity
  log_dir: string
  request_log_usage_bytes: number
  request_log_dropped: number
  backup_includes_logs: boolean
  agent: AgentSettings
  server_settings: ServerSettings
  server_settings_revision: number
  release_inspection: ReleaseInspectionSettings
  billing_inspection: InspectionSchedule
  exchange_rate_inspection: InspectionSchedule
  reporting_currency: string
  catalog_probe_region: CatalogProbeRegion
}

// 三网测速目标省市（§三网测速）：city 非空测该市城市节点，否则测省份节点。
export interface CatalogProbeRegion {
  province: string
  city: string
}

export interface UpdateSettingsRequest {
  timezone: string
  traffic_timezone: string
  traffic_stats_retention_days: number
  public_url: string
  panel_short: string
  trusted_proxies: string
  tls_mode: TLSMode
  tls_cert_pem?: string
  tls_key_pem?: string
  tls_domain?: string
  acme_domain: string
  acme_email: string
  alert_webhook_url: string
  alert_telegram_bot_token?: string
  alert_telegram_chat_id: string
  operation_log_limit: number
  request_log_max_mb: number
  request_log_level: LogSeverity
  agent: AgentSettings
  server_settings?: ServerSettings
  release_inspection: ReleaseInspectionSettings
  billing_inspection: InspectionSchedule
  exchange_rate_inspection: InspectionSchedule
  reporting_currency: string
  catalog_probe_region?: CatalogProbeRegion
}

export interface SubSettings {
  title: string
  announcement: string
  custom_css: string
  update_interval: number
  traffic_history_keep: number
  plan_name: string
  app_url: string
  client_cache_ttl_hours: number
}

export interface AlertChannelResult {
  configured: boolean
  ok: boolean
  error?: string
}

export interface AlertTestResult {
  webhook: AlertChannelResult
  telegram: AlertChannelResult
}

// 面板自更新（GitHub release 钉版）：版本检测结果与更新进度快照。
export interface PanelVersionInfo {
  current: string
  latest: string
  update_available: boolean
  can_update: boolean
  message?: string
}

export type PanelUpdateStage =
  '' | 'check' | 'download' | 'verify' | 'extract' | 'apply' | 'restart' | 'done' | 'failed'

export interface PanelUpdateStatus {
  running: boolean
  stage: PanelUpdateStage
  percent: number
  message: string
  error?: string
  current_version: string
  target_version: string
}

export type PanelLifecycleState = 'startup' | 'active' | 'updating' | 'faulted'

export interface PanelLifecycleSnapshot {
  panel_instance_id: string
  state: PanelLifecycleState
  epoch: string
  revision: number
  entered_at: string
  fault?: string
  retry_policy: {
    min_ms: number
    max_ms: number
  }
  latency_resume_window_ms: number
}

export interface ScheduledTaskRuntime {
  name: string
  running: boolean
  runs: number
  last_started_at?: string
  last_finished_at?: string
  last_duration_ms: number
  last_error?: string
  next_run_at?: string
}

export interface PanelRuntimeSnapshot {
  sampled_at: string
  panel: {
    version: string
    state: PanelLifecycleState
    started_at: string
    uptime_seconds: number
    pid: number
  }
  host: {
    hostname: string
    os: string
    arch: string
    cpu_cores: number
    cpu_percent: number | null
    load1: number
    load5: number
    load15: number
    memory_total: number
    memory_active: number
  }
  process: {
    go_version: string
    goroutines: number
    rss_bytes: number
    virtual_bytes: number
    heap_alloc: number
    heap_sys: number
    heap_inuse: number
    stack_inuse: number
    gc_cycles: number
    last_gc_at?: string
  }
  services: {
    database_healthy: boolean
    database_latency_ms: number
    agents_online: number
    agents_total: number
    request_log_usage: number
    request_log_limit: number
    request_log_dropped: number
  }
  tasks: ScheduledTaskRuntime[]
}

export type LogSeverity = 'debug' | 'info' | 'warning' | 'error'
export type OperationCategory =
  'server' | 'chain' | 'user' | 'settings' | 'panel' | 'agent' | 'command' | 'auth' | 'log'

export interface OperationLogEntry {
  id: number
  event_id: string
  timestamp: string
  severity: LogSeverity
  category: OperationCategory
  action: string
  server_id?: number
  server?: string
  node_id?: number
  detail: string
  operator?: string
  ip?: string
  request_id?: string
  trace_id?: string
}

export interface OperationLogPage {
  items: OperationLogEntry[]
  total: number
}

export interface RequestLogEntry {
  timestamp: string
  request_id: string
  trace_id: string
  severity: LogSeverity
  transport: 'http' | 'websocket'
  method?: string
  path?: string
  route?: string
  rpc_type?: string
  attributes?: Record<string, string>
  http_status?: number
  rpc_code?: string
  duration_ms: number
  response_bytes: number
  operator?: string
  ip?: string
  user_agent?: string
  error_summary?: string
  idempotency_replayed?: boolean
}

export interface RequestLogStatus {
  usage_bytes: number
  max_bytes: number
  dropped: number
  directory: string
  segment_count: number
}

export interface RequestLogPage {
  items: RequestLogEntry[]
  status: RequestLogStatus
}

export interface IPQualityResult {
  schema_version: number
  script_version: string
  script_stale?: boolean
  families: IPQualityFamily[]
}

export interface IPQualityFamily {
  family: 'ipv4' | 'ipv6' | 'dualstack'
  Head: IPQualityHead
  Info: IPQualityInfo
  Type: IPQualityType
  Score?: Record<string, string>
  Factor: IPQualityFactor
  Media?: Record<string, IPQualityMediaStatus>
  Mail: IPQualityMail
  raw?: string
}

export interface IPQualityHead {
  IP: string
  Command?: string
  GitHub?: string
  Time?: string
  Version?: string
}

export interface IPQualityInfo {
  ASN?: string
  Organization?: string
  Latitude?: string
  Longitude?: string
  DMS?: string
  Map?: string
  TimeZone?: string
  City?: IPQualityCity
  Region?: IPQualityRegion
  Continent?: IPQualityRegion
  RegisteredRegion?: IPQualityRegion
  Type?: string
}

export interface IPQualityCity {
  Name?: string
  PostalCode?: string
  SubCode?: string
  Subdivisions?: string
}

export interface IPQualityRegion {
  Code?: string
  Name?: string
}

export interface IPQualityType {
  Usage?: Record<string, string>
  Company?: Record<string, string>
}

export interface IPQualityFactor {
  CountryCode?: Record<string, string>
  Proxy?: Record<string, boolean | null>
  Tor?: Record<string, boolean | null>
  VPN?: Record<string, boolean | null>
  Server?: Record<string, boolean | null>
  Abuser?: Record<string, boolean | null>
  Robot?: Record<string, boolean | null>
}

export interface IPQualityMediaStatus {
  Status?: string
  Region?: string
  Type?: string
}

export interface IPQualityMail {
  Port25?: boolean | null
  Providers?: Record<string, boolean | null>
  DNSBlacklist: IPQualityDNSBlacklist
}

export interface IPQualityDNSBlacklist {
  Total: number
  Clean: number
  Marked: number
  Blacklisted: number
}

export type ExternalSubscriptionMode = 'stack' | 'merge' | 'nodes'

export interface UserExternalSubscription {
  subscription_id: number
  name: string
  mode: ExternalSubscriptionMode
  upload: number
  download: number
  total: number
  expire?: number | null
  remaining: number | null
  node_count: number
}

export interface MergedTraffic {
  upload: number
  download: number
  total: number
  expire?: number | null
}

export interface ExternalSubscription {
  id: number
  name: string
  url: string
  user_agent: string
  skip_cert_verify: boolean
  auto_update: boolean
  update_interval_hours: number
  format: string
  node_count: number
  upload: number
  download: number
  total: number
  expire?: number | null
  last_sync_at?: string | null
  last_attempt_at?: string | null
  last_error?: string
  created_at: string
  updated_at: string
}

export interface ExternalChain {
  id: number
  subscription_id: number
  name: string
  protocol: string
  server: string
  port: number
  config: unknown
  config_sha256: string
  created_at: string
}

// 流量统计（/api/stats/traffic/*）：纵览、时序与维度分解。
export interface TrafficVolume {
  up: number
  down: number
}

export interface TrafficStatPoint {
  ts: number
  up: number
  down: number
}

export type TrafficStatGranularity = '5m' | '15m' | '1h' | 'day' | 'month'

export interface TrafficStatTopItem {
  server_id: number
  user_uuid: string
  label: string
  up: number
  down: number
}

/** TrafficQuotaSummary 是被控服务器流量额度汇总（被控统计页「服务器流量额度」三卡）。 */
export interface TrafficQuotaSummary {
  /** 总可用流量：已设流量上限服务器的上限加总（无限/未设置上限的服务器不计入）。 */
  total_available_bytes: number
  /** 当前可用流量：总可用流量 − 已用流量（可为负，表示已用超出总上限）。 */
  current_available_bytes: number
  /** 已用流量：全部被控服务器当前计费周期已用字节加总（按各服务器计费口径）。 */
  used_bytes: number
  /** 计入总可用流量的服务器数（已设流量上限）。 */
  limited_servers: number
}

export interface TrafficStatsOverview {
  today: TrafficVolume
  today_prev: TrafficVolume
  month: TrafficVolume
  month_prev: TrafficVolume
  agents_online: number
  agents_total: number
  top_servers: TrafficStatTopItem[]
  top_users: TrafficStatTopItem[]
  traffic_quota: TrafficQuotaSummary
  online_connections?: number | null
  online_connections_by_server?: Record<string, number> | null
  online_devices?: number | null
  online_devices_by_server?: Record<string, number> | null
  online_has_sample?: boolean
}

export interface UserDeviceIPDetail {
  index: number
  address: string
  nodes: string[]
  last_active_at?: string | null
  last_active_kind?: 'active' | 'reported' | ''
}

export interface UserDeviceDetail {
  id: number
  public_id: string
  name: string
  sub_url: string
  sub_links_url: string
  generation_status: 'pending' | 'ready' | 'error' | string
  generation_error?: string
  sync_error?: string
  online: boolean | null
  ip_count: number
  address_hidden?: boolean
  servers?: string[]
  last_active_at?: string | null
  last_active_kind?: 'active' | 'reported' | ''
  ips: UserDeviceIPDetail[]
  created_at: string
}

export interface UserOnlineServerFreshness {
  server_id: number
  alias: string
  updated_at?: string | null
  fresh: boolean
}

export interface UserOnlineCoverage {
  device_identifiable: boolean
  supported_servers: number
  unsupported_servers: Array<{ server_id: number; alias: string; reason: string }>
  external_sources: boolean
  notes: string[]
}

export interface UserOnlineDetail {
  user_id: number
  generated_at: string
  freshness_seconds: number
  online_has_sample: boolean
  updated_at?: string | null
  online_ip_count: number | null
  online_device_count: number | null
  online_unidentified: boolean
  online_unidentified_ip_count: number
  devices: UserDeviceDetail[]
  unidentified_ips: UserDeviceIPDetail[]
  servers: UserOnlineServerFreshness[]
  coverage: UserOnlineCoverage
}

export interface TrafficStatBreakdownRow {
  // external 为外部直链出口归属行（dim_id 为链路 id）：外部节点没有 Agent，
  // 其服务器流量由入口 access 计数归属。
  dim_type: 'user' | 'node' | 'chain_hop' | 'endpoint' | 'external' | 'server'
  dim_id: string
  label: string
  up: number
  down: number
}

export type ServerInspectionStatus =
  | 'queued'
  | 'accepted'
  | 'running'
  | 'succeeded'
  | 'completed_with_errors'
  | 'failed'
  | 'superseded'

export interface ServerInspectionIPQualityFamily {
  family: string
  ip?: string
  type?: string
  asn?: string
  organization?: string
  country_code?: string
  dnsbl_total: number
  dnsbl_clean: number
  dnsbl_marked: number
  dnsbl_blacklisted: number
  media_unlocked: number
  media_total: number
  risk_flags: number
}

export interface ServerInspectionIPQuality {
  status: string
  script_version?: string
  script_stale?: boolean
  families?: ServerInspectionIPQualityFamily[]
}

export interface ServerInspectionTCPIPv4 {
  status: string
  targets: number
  failed: number
  avg_rtt_ms?: number
  max_loss_percent?: number
  worst_target?: string
}

export interface ServerInspectionConnectivity {
  status: string
  targets: number
  failed: number
  avg_rtt_ms?: number
}

export interface ServerInspectionCatalogProbe {
  label: string
  carrier: string
  latency_ms?: number | null
  loss_percent?: number | null
  measured_at?: string
}

export interface ServerInspectionCatalogProbes {
  province: string
  city?: string
  rows: ServerInspectionCatalogProbe[]
}

export interface ServerInspectionSummary {
  status: ServerTestTaskStatus
  ip_quality?: ServerInspectionIPQuality
  tcp_ipv4?: ServerInspectionTCPIPv4
  connectivity?: ServerInspectionConnectivity
  warnings?: string[]
  catalog_probes?: ServerInspectionCatalogProbes
}

export interface ServerInspectionRun {
  task_id: string
  status: ServerInspectionStatus
  started_at: string
  completed_at?: string
  error_code?: string
  error_message?: string
  summary?: ServerInspectionSummary
}

export interface ServerInspectionItem {
  server_id: number
  server_alias: string
  machine_type: MachineType
  latest?: ServerInspectionRun
  history: ServerInspectionRun[]
}

export interface ServerInspectionsResponse {
  generated_at: string
  items: ServerInspectionItem[]
}
