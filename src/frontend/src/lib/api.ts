import { requester, RequestError, type RequestOptions, type TrackedResult } from './requester'
import type { RequestWindow } from './log-preferences'
import type { Observation } from './operation-progress'
import type {
  AlertTestResult,
  BillingActualStats,
  BillingEstimatedStats,
  BillingInput,
  BillingStatsGranularity,
  BillingStatsRateMode,
  Chain,
  ChainShareLink,
  ChainStatsResponse,
  CatalogProbeStats,
  CleanupXrayResult,
  CommandLog,
  RebuildXrayResult,
  CreateChainRequest,
  EditChainRequest,
  HopOrchestrationSaveRequest,
  OrchestrationTemplate,
  OrchestrationTemplatePreview,
  OrchestrationTemplateDeleteRequest,
  OrchestrationTemplateSaveRequest,
  ExternalChain,
  ExternalExit,
  ExternalSubscription,
  ChainTrafficBucket,
  CreateNodeRequest,
  CreateServerResponse,
  DashboardStats,
  LogSeverity,
  MachineType,
  Provider,
  OperationCategory,
  OperationLogPage,
  PanelSettings,
  PanelLifecycleSnapshot,
  PanelRuntimeSnapshot,
  PanelUpdateStatus,
  PanelVersionInfo,
  ParseExternalLinkResponse,
  PortRange,
  RequestLogPage,
  ReleaseVersions,
  Server,
  ServerKind,
  ServerMetrics,
  ServerMetricSeries,
  ServerInspectionsResponse,
  ServerSettings,
  ServerTestCatalogStatus,
  ServerTestCategory,
  ServerTestTask,
  ServerUpdateRequest,
  SubSettings,
  UpdateServerResponse,
  SubscriptionDefaultConfig,
  SubscriptionRoutingProfile,
  SubscriptionPreview,
  SubscriptionPreviewFormat,
  SubscriptionPreviewStage,
  SubscriptionRuleCategory,
  SubscriptionTemplate,
  TrafficPlanInput,
  TrafficStatBreakdownRow,
  TrafficStatGranularity,
  TrafficStatPoint,
  TrafficStatsOverview,
  CustomExchangeRate,
  ExchangeRateSettings,
  SubUser,
  UpdateSettingsRequest,
  UserDeviceDetail,
  UserOnlineDetail,
  XrayNode,
} from './types'

export { RequestError as ApiError }
export type { TrackedResult }

export function setOnUnauthorized(fn: (() => void) | null) {
  requester.setUnauthorizedHandler(
    fn
      ? () => {
          requester.setCSRFToken(null)
          requester.clearETagCache()
          fn()
        }
      : null,
  )
}

export function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : '操作失败，请重试'
}

interface AuthSession {
  username: string
  csrf_token: string
}

export const api = {
  login: async (username: string, password: string) => {
    const result = await requester.post<AuthSession>('/api/auth/login', { username, password })
    requester.clearETagCache()
    requester.setCSRFToken(result.csrf_token)
    return result
  },
  logout: async () => {
    const result = await requester.post<void>('/api/auth/logout', {})
    requester.setCSRFToken(null)
    requester.clearETagCache()
    return result
  },
  me: async () => {
    const result = await requester.get<AuthSession>('/api/auth/me')
    requester.setCSRFToken(result.csrf_token)
    return result
  },

  dashboard: (options?: RequestOptions) =>
    requester.get<DashboardStats>('/api/dashboard/get', undefined, options),

  servers: (options?: RequestOptions) =>
    requester.get<Server[]>('/api/server/list', undefined, { etag: true, ...options }),
  serverMetricSamples: (limit = 30) =>
    requester.get<ServerMetricSeries[]>(
      '/api/server/list-metric-samples',
      { limit },
      {
        display: 'silent',
      },
    ),
  serverMetricHistory: (serverId: number, hours = 24) =>
    requester.get<ServerMetrics[]>(
      '/api/server/get-metric-history',
      {
        server_id: serverId,
        hours,
      },
      {
        display: 'silent',
      },
    ),
  serverTest: (serverId: number, options?: RequestOptions) =>
    requester.get<ServerTestTask | null>('/api/server/get-test', { server_id: serverId }, options),
  runServerTest: (serverId: number, categories: ServerTestCategory[]) =>
    requester.post<ServerTestTask>('/api/server/run-test', { server_id: serverId, categories }),
  serverTestCatalogStatus: (options?: RequestOptions) =>
    requester.get<ServerTestCatalogStatus>('/api/server-test/catalog-status', undefined, options),
  refreshServerTestCatalog: () =>
    requester.post<ServerTestCatalogStatus>('/api/server-test/refresh-catalog', {}),
  catalogProbes: (options?: RequestOptions) =>
    requester.get<CatalogProbeStats>('/api/server/catalog-probes', undefined, {
      display: 'silent',
      ...options,
    }),
  serverInspections: (options?: RequestOptions) =>
    requester.get<ServerInspectionsResponse>('/api/server/inspections', undefined, {
      display: 'silent',
      ...options,
    }),
  createServer: (body: {
    alias?: string
    address?: string
    machine_type?: MachineType
    allowed_ports?: PortRange[]
    tags?: string[]
    country_code?: string
    location?: string
    non_direct?: boolean
    kind?: ServerKind
    external_link?: string
    external_exit?: ExternalExit
    billing?: BillingInput
    traffic_plan?: TrafficPlanInput
  }) => requester.post<CreateServerResponse>('/api/server/create', body),
  // 未托管外部直链节点：创建/编辑前的链接解析预览（不落库）。
  parseExternalLink: (link: string) =>
    requester.post<ParseExternalLinkResponse>('/api/server/parse-link', { link }),
  updateServer: (body: ServerUpdateRequest) =>
    requester.post<UpdateServerResponse>('/api/server/update', body),
  // 未托管外部直链节点的编辑提交：协议参数为提交来源（external_exit），分享链接可选
  //（用于溯源/再次解析）；地址由规格派生，其余资料与托管服务器共用。
  updateServerExternal: (
    serverId: number,
    alias: string,
    tags: string[],
    countryCode: string,
    location: string,
    billing: BillingInput | undefined,
    trafficPlan: TrafficPlanInput | undefined,
    nonDirect: boolean,
    externalExit: ExternalExit,
    externalLink?: string,
  ) =>
    requester.post<UpdateServerResponse>('/api/server/update', {
      server_id: serverId,
      alias: alias.trim(),
      external_exit: externalExit,
      ...(externalLink ? { external_link: externalLink } : {}),
      tags,
      country_code: countryCode,
      location,
      billing,
      traffic_plan: trafficPlan,
      non_direct: nonDirect,
    }),
  rotateServerToken: (serverId: number) =>
    requester.post<CreateServerResponse>('/api/server/rotate-token', { server_id: serverId }),
  upgradeServer: (serverId: number, version: string) =>
    requester.post<{ command_id: number; version: string }>('/api/server/upgrade-xray', {
      server_id: serverId,
      version,
    }),
  upgradeAgent: (serverId: number, version: string) =>
    requester.post<{ command_id: number; version: string }>('/api/server/upgrade-agent', {
      server_id: serverId,
      version,
    }),
  releaseVersions: (kind: 'agent' | 'xray') =>
    requester.get<ReleaseVersions>('/api/server/list-release-versions', { kind }),
  serverCommands: (serverId: number, limit = 50, options?: RequestOptions) =>
    requester.get<CommandLog[]>(
      '/api/server/list-commands',
      {
        server_id: serverId,
        limit,
      },
      options,
    ),
  repairServer: (serverId: number) =>
    requester.postObserved<{ reapplied: number }>('/api/server/repair', { server_id: serverId }),
  cleanupXray: (serverId: number, dryRun: boolean) =>
    requester.postObserved<CleanupXrayResult>('/api/server/cleanup-xray', {
      server_id: serverId,
      dry_run: dryRun,
    }),
  rebuildXray: (serverId: number) =>
    requester.postObserved<RebuildXrayResult>('/api/server/rebuild-xray', {
      server_id: serverId,
    }),
  updateServerAddress: (
    serverId: number,
    alias: string,
    address: string,
    tags: string[],
    countryCode: string,
    location: string,
    billing?: BillingInput,
    trafficPlan?: TrafficPlanInput,
    customSettings?: ServerSettings,
    addresses?: string[],
    nonDirect?: boolean,
  ) =>
    requester.post<UpdateServerResponse>('/api/server/update', {
      server_id: serverId,
      alias: alias.trim(),
      address: address.trim(),
      tags,
      country_code: countryCode,
      location,
      billing,
      traffic_plan: trafficPlan,
      ...(customSettings !== undefined ? { custom_settings: customSettings } : {}),
      ...(addresses !== undefined ? { addresses } : {}),
      ...(nonDirect !== undefined ? { non_direct: nonDirect } : {}),
    }),
  updateServerPorts: (
    serverId: number,
    alias: string,
    address: string,
    allowedPorts: PortRange[],
    tags: string[],
    countryCode: string,
    location: string,
    billing?: BillingInput,
    trafficPlan?: TrafficPlanInput,
    customSettings?: ServerSettings,
    addresses?: string[],
    nonDirect?: boolean,
  ) =>
    requester.post<UpdateServerResponse>('/api/server/update', {
      server_id: serverId,
      alias: alias.trim(),
      address: address.trim(),
      allowed_ports: allowedPorts,
      tags,
      country_code: countryCode,
      location,
      billing,
      traffic_plan: trafficPlan,
      ...(customSettings !== undefined ? { custom_settings: customSettings } : {}),
      ...(addresses !== undefined ? { addresses } : {}),
      ...(nonDirect !== undefined ? { non_direct: nonDirect } : {}),
    }),
  deleteServer: (serverId: number, purge: 'xray' | 'agent') =>
    requester.post<void>('/api/server/delete', { server_id: serverId, purge }),
  reorderServers: (serverIds: number[], options?: RequestOptions) =>
    requester.post<{ server_ids: number[] }>(
      '/api/server/reorder',
      { server_ids: serverIds },
      options,
    ),
  confirmServerRenewal: (serverId: number, nextRenewalOn: string) =>
    requester.post<{ status: string; next_renewal_on: string }>('/api/server/confirm-renewal', {
      server_id: serverId,
      next_renewal_on: nextRenewalOn,
    }),
  providers: (options?: RequestOptions) =>
    requester.get<Provider[]>('/api/provider/list', undefined, { etag: true, ...options }),
  createProvider: (name: string, websiteUrl: string) =>
    requester.post<Provider>('/api/provider/create', { name, website_url: websiteUrl }),
  updateProvider: (id: number, name: string, websiteUrl: string) =>
    requester.post<Provider>('/api/provider/update', { id, name, website_url: websiteUrl }),
  deleteProvider: (id: number) => requester.post<void>('/api/provider/delete', { id }),
  exchangeRates: () => requester.get<ExchangeRateSettings>('/api/exchange-rate/list'),
  refreshExchangeRates: () =>
    requester.post<ExchangeRateSettings>('/api/exchange-rate/refresh', {}),
  saveCustomExchangeRate: (rate: Omit<CustomExchangeRate, 'updated_at'>) =>
    requester.post<CustomExchangeRate>('/api/exchange-rate/save-custom', rate),
  deleteCustomExchangeRate: (id: number) =>
    requester.post<void>('/api/exchange-rate/delete-custom', { id }),

  chains: (options?: RequestOptions) =>
    requester.get<Chain[]>('/api/chain/list', undefined, { etag: true, ...options }),
  orchestrationTemplates: (options?: RequestOptions) =>
    requester.get<OrchestrationTemplate[]>(
      '/api/chain/orchestration-template/list',
      undefined,
      options,
    ),
  previewOrchestrationTemplate: (
    body: OrchestrationTemplateSaveRequest | { id: number; operation: 'delete' },
  ) =>
    requester.post<OrchestrationTemplatePreview>('/api/chain/orchestration-template/preview', body),
  saveOrchestrationTemplate: (body: OrchestrationTemplateSaveRequest) =>
    requester.post<OrchestrationTemplate>('/api/chain/orchestration-template/save', body),
  deleteOrchestrationTemplate: (body: OrchestrationTemplateDeleteRequest) =>
    requester.post<void>('/api/chain/orchestration-template/delete', body),
  createChain: (body: CreateChainRequest) =>
    requester.postObserved<Chain>('/api/chain/create', body),
  editChain: (body: EditChainRequest) => requester.postObserved<Chain>('/api/chain/edit', body),
  switchChainHop: (body: { chain_id: number; seq: number; server_id: number; reason?: string }) =>
    requester.postObserved<Chain>('/api/chain/switch-hop', body),
  saveHopOrchestration: (body: HopOrchestrationSaveRequest) =>
    requester.postObserved<Chain>('/api/chain/hop-orchestration/save', body),
  forcePublishChain: (chainId: number) =>
    requester.postObserved<Chain>('/api/chain/force-publish', { chain_id: chainId }),
  resetChainTraffic: (chainId: number) =>
    requester.post<void>('/api/chain/reset-traffic', { chain_id: chainId }),
  chainTrafficHistory: (chainId: number, hopId = 0, days = 30) =>
    requester.get<ChainTrafficBucket[]>('/api/chain/get-traffic-history', {
      chain_id: chainId,
      hop_id: hopId,
      days,
    }),
  chainStats: (options?: RequestOptions) =>
    requester.get<ChainStatsResponse>('/api/chain/get-stats', undefined, options),
  chainShareLink: (chainId: number, userId: number) =>
    requester.get<ChainShareLink>('/api/chain/share-link', { chain_id: chainId, user_id: userId }),
  retryChain: (chainId: number) =>
    requester.postObserved<Chain>('/api/chain/retry', { chain_id: chainId }),
  deleteChain: (chainId: number) =>
    requester.postObserved<void>('/api/chain/delete', { chain_id: chainId }),

  nodes: (options?: RequestOptions) =>
    requester.get<XrayNode[]>('/api/node/list', undefined, { etag: true, ...options }),
  createNode: (body: CreateNodeRequest) =>
    requester.postObserved<XrayNode>('/api/node/create', body),
  retryNode: (nodeId: number) =>
    requester.postObserved<XrayNode>('/api/node/retry', { node_id: nodeId }),
  deleteNode: (nodeId: number) =>
    requester.postObserved<void>('/api/node/delete', { node_id: nodeId }),
  nodeShareLink: (nodeId: number, userId: number) =>
    requester.get<ChainShareLink>('/api/node/share-link', { node_id: nodeId, user_id: userId }),

  users: (options?: RequestOptions) =>
    requester.get<SubUser[]>('/api/user/list', undefined, { etag: true, ...options }),
  createUser: (
    name: string,
    expiresAt?: string | null,
    sub?: {
      traffic_limit?: number
      traffic_reset_day?: number
      plan_name?: string
      app_url?: string
      routing?: SubscriptionRoutingProfile
      is_trial?: boolean
      effective_at?: string | null
      duration_days?: number
    },
  ) =>
    requester.postObserved<SubUser>('/api/user/create', {
      name,
      ...(expiresAt ? { expires_at: expiresAt } : {}),
      ...(sub ?? {}),
    }),
  setUserDisabled: (userId: number, disabled: boolean) =>
    requester.postObserved<SubUser>('/api/user/update', { user_id: userId, disabled }),
  deleteUser: (userId: number) => requester.post<void>('/api/user/delete', { user_id: userId }),
  resetUserTraffic: (userId: number) =>
    requester.postObserved<void>('/api/user/reset-traffic', { user_id: userId }),
  updateUserSubSettings: (body: {
    user_id: number
    traffic_limit: number
    traffic_reset_day: number
    sub_title: string
    sub_announcement: string
    plan_name: string
    app_url: string
    routing: SubscriptionRoutingProfile
    expires_at: string | null
    effective_at: string | null
  }) => requester.postObserved<void>('/api/user/sub-settings', body),
  regenerateUserSubscription: (userId: number) =>
    requester.postObserved<void>('/api/user/regenerate-subscription', { user_id: userId }),
  regenerateAllUserSubscriptions: () =>
    requester.postObserved<{ user_count: number }>('/api/user/regenerate-all-subscriptions', {}),
  resetUserSubscriptionToken: (userId: number) =>
    requester.post<{ sub_token: string; sub_url: string; sub_links_url: string }>(
      '/api/user/reset-subscription-token',
      { user_id: userId },
    ),
  userOnlineDetail: (userId: number, options?: RequestOptions) =>
    requester.get<UserOnlineDetail>('/api/user/online-detail', { user_id: userId }, options),
  createUserDevice: (userId: number, name: string) =>
    requester.post<UserDeviceDetail>('/api/user/device/create', { user_id: userId, name }),
  renameUserDevice: (deviceId: number, name: string) =>
    requester.post<UserDeviceDetail>('/api/user/device/rename', { device_id: deviceId, name }),
  revokeUserDevice: (deviceId: number) =>
    requester.post<{ device_id: number; revoked: boolean }>('/api/user/device/revoke', {
      device_id: deviceId,
    }),
  regenerateUserDevice: (deviceId: number) =>
    requester.post<UserDeviceDetail>('/api/user/device/regenerate', { device_id: deviceId }),
  userSubscriptionPreview: (
    userId: number,
    format: SubscriptionPreviewFormat,
    stage?: SubscriptionPreviewStage,
  ) =>
    requester.get<SubscriptionPreview>('/api/user/subscription-preview', {
      user_id: userId,
      format,
      stage,
    }),
  subscriptionCategories: (options?: RequestOptions) =>
    requester.get<SubscriptionRuleCategory[]>('/api/subscription/categories', undefined, {
      etag: true,
      ...options,
    }),
  subscriptionTemplates: (options?: RequestOptions) =>
    requester.get<SubscriptionTemplate[]>('/api/subscription/templates', undefined, {
      etag: true,
      ...options,
    }),
  saveSubscriptionTemplate: (body: {
    id?: string
    name: string
    kind: SubscriptionTemplate['kind']
    source_url?: string
    content?: string
    license?: string
  }) => requester.post<SubscriptionTemplate>('/api/subscription/template/save', body),
  cloneSubscriptionTemplate: (id: string, name?: string) =>
    requester.post<SubscriptionTemplate>('/api/subscription/template/clone', {
      id,
      name: name ?? '',
    }),
  deleteSubscriptionTemplate: (id: string) =>
    requester.post<void>('/api/subscription/template/delete', { id }),
  refreshSubscriptionTemplates: (id = '') =>
    requester.postObserved<SubscriptionTemplate[]>('/api/subscription/template/refresh', { id }),
  assignSubscriptionTemplate: (
    userIds: number[],
    target: { template_id?: string; suggested_categories?: string[] },
    forced: boolean,
    regionGroupsEnabled = true,
    copyToUser = false,
  ) =>
    requester.postObserved<{
      user_ids: number[]
      template_id?: string
      suggested_categories?: string[]
      forced: boolean
      copy_to_user: boolean
    }>('/api/subscription/template/assign', {
      user_ids: userIds,
      ...target,
      forced,
      copy_to_user: copyToUser,
      region_groups_enabled: regionGroupsEnabled,
    }),
  unassignSubscriptionTemplate: (
    userIds: number[],
    target: { template_id?: string; suggested_categories?: string[] },
  ) =>
    requester.postObserved<{
      user_ids: number[]
      template_id?: string
      suggested_categories?: string[]
    }>('/api/subscription/template/unassign', { user_ids: userIds, ...target }),
  unforceSubscriptionTemplate: (
    userIds: number[],
    target: { template_id?: string; suggested_categories?: string[] },
  ) =>
    requester.postObserved<{
      user_ids: number[]
      template_id?: string
      suggested_categories?: string[]
    }>('/api/subscription/template/unforce', { user_ids: userIds, ...target }),
  subscriptionTemplateDefault: (options?: RequestOptions) =>
    requester.get<SubscriptionDefaultConfig>(
      '/api/subscription/template/default',
      undefined,
      options,
    ),
  saveSubscriptionTemplateDefault: (input: SubscriptionDefaultConfig) =>
    requester.postObserved<SubscriptionDefaultConfig>('/api/subscription/template/default', input),
  externalSubscriptions: (options?: RequestOptions) =>
    requester.get<ExternalSubscription[]>('/api/external-subscription/list', undefined, {
      etag: true,
      ...options,
    }),
  externalSubscriptionChains: (id: number, options?: RequestOptions) =>
    requester.get<ExternalChain[]>('/api/external-subscription/chains', { id }, options),
  createExternalSubscription: (body: {
    name: string
    url: string
    user_agent?: string
    skip_cert_verify?: boolean
    auto_update?: boolean
    update_interval_hours?: number
  }) => requester.postObserved<ExternalSubscription>('/api/external-subscription/create', body),
  updateExternalSubscription: (body: {
    id: number
    name: string
    url: string
    user_agent?: string
    skip_cert_verify?: boolean
    auto_update?: boolean
    update_interval_hours?: number
  }) => requester.postObserved<ExternalSubscription>('/api/external-subscription/update', body),
  deleteExternalSubscription: (id: number) =>
    requester.postObserved<void>('/api/external-subscription/delete', { id }),
  syncExternalSubscription: (id: number) =>
    requester.postObserved<ExternalSubscription>('/api/external-subscription/sync', { id }),
  userTrafficHistory: (userId: number) =>
    requester.get<Array<{ period_start: string; up: number; down: number }>>(
      '/api/user/traffic-history',
      { user_id: userId },
    ),

  settings: () => requester.get<PanelSettings>('/api/setting/get'),
  updateSettings: (body: UpdateSettingsRequest) =>
    requester.post<PanelSettings>('/api/setting/update', body),
  changePassword: async (currentPassword: string, newPassword: string) => {
    const result = await requester.post<void>('/api/setting/change-password', {
      current_password: currentPassword,
      new_password: newPassword,
    })
    requester.setCSRFToken(null)
    return result
  },
  restartPanel: () => requester.post<{ status: string }>('/api/panel/restart', {}),
  panelState: (options?: RequestOptions) =>
    requester.get<PanelLifecycleSnapshot>('/api/panel/state', undefined, {
      display: 'silent',
      ...options,
    }),
  panelRuntime: (options?: RequestOptions) =>
    requester.get<PanelRuntimeSnapshot>('/api/panel/runtime', undefined, options),
  testAlerts: () => requester.post<AlertTestResult>('/api/setting/test-alerts', {}),
  subSettings: () => requester.get<SubSettings>('/api/setting/sub'),
  updateSubSettings: (body: SubSettings) => requester.post<SubSettings>('/api/setting/sub', body),

  billingStats: (
    params: {
      from: string
      to: string
      granularity: BillingStatsGranularity
      rate_mode?: BillingStatsRateMode
    },
    options?: RequestOptions,
  ) =>
    requester.get<BillingActualStats>('/api/billing/stats', params, {
      display: 'silent',
      ...options,
    }),

  billingStatsEstimated: (
    params: {
      from: string
      to: string
      granularity: BillingStatsGranularity
      rate_mode?: BillingStatsRateMode
    },
    options?: RequestOptions,
  ) =>
    requester.get<BillingEstimatedStats>('/api/billing/stats/estimated', params, {
      display: 'silent',
      ...options,
    }),

  statsTrafficOverview: (options?: RequestOptions) =>
    requester.get<TrafficStatsOverview>('/api/stats/traffic/overview', undefined, {
      display: 'silent',
      ...options,
    }),
  statsTrafficSeries: (p: {
    dim: 'fleet' | 'server' | 'user'
    server_id?: number
    user_uuid?: string
    granularity: TrafficStatGranularity
    from?: number
    to?: number
  }) =>
    requester.get<TrafficStatPoint[]>('/api/stats/traffic/series', { ...p }, { display: 'silent' }),
  statsTrafficBreakdown: (p: {
    server_id?: number
    user_uuid?: string
    from?: number
    to?: number
  }) =>
    requester.get<TrafficStatBreakdownRow[]>(
      '/api/stats/traffic/breakdown',
      { ...p },
      { display: 'silent' },
    ),
  statsServerTrafficHistory: (serverId: number, hours = 24) =>
    requester.get<TrafficStatPoint[]>(
      '/api/stats/traffic/server-history',
      {
        server_id: serverId,
        hours,
      },
      {
        display: 'silent',
      },
    ),
  statsErrorsSummary: (options?: RequestOptions) =>
    requester.get<{ today_error_count: number }>('/api/stats/errors/summary', undefined, {
      display: 'silent',
      ...options,
    }),

  panelVersion: () => requester.get<PanelVersionInfo>('/api/panel/get-version'),
  startPanelUpdate: (version?: string, force?: boolean) =>
    requester.post<PanelUpdateStatus>('/api/panel/start-update', {
      ...(version ? { version } : {}),
      ...(force ? { force: true } : {}),
    }),
  panelUpdateStatus: () =>
    requester.get<PanelUpdateStatus>('/api/panel/get-update-status', undefined, {
      display: 'silent',
    }),
  observeTask: (observeId: string) =>
    requester.get<Observation>(
      '/api/observe-task/get',
      { observe_id: observeId },
      {
        display: 'silent',
      },
    ),

  operationLogs: (params: {
    severity?: LogSeverity | ''
    category?: OperationCategory | ''
    server_id?: number
    operator?: string
    q?: string
    from?: string
    to?: string
    limit?: number
    offset?: number
  }) =>
    requester.get<OperationLogPage>(
      '/api/log/list-operations',
      {
        severity: params.severity || undefined,
        category: params.category || undefined,
        server_id: params.server_id,
        operator: params.operator || undefined,
        q: params.q || undefined,
        from: params.from || undefined,
        to: params.to || undefined,
        limit: params.limit,
        offset: params.offset,
      },
      { display: 'silent' },
    ),
  clearOperationLogs: () => requester.post<void>('/api/log/clear-operations', {}),
  requestLogs: (limit: RequestWindow) =>
    requester.get<RequestLogPage>('/api/log/list-requests', { limit }, { display: 'silent' }),
  clearRequestLogs: () => requester.post<void>('/api/log/clear-requests', {}),
  downloadBackup: () => requester.download('/api/backup/download'),
}

export function isRequestError(error: unknown): error is RequestError {
  return error instanceof RequestError
}
