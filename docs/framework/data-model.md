# 数据模型（SQLite）

> 拆自[框架设计索引](../framework-design.md)，对应原 §4。各表完整契约以所属专题设计文档为准，本表是全库清单与索引。当前 schema 为 **v43**；面板启动时在事务内按 `PRAGMA user_version` 自动迁移，迁移失败回滚并阻止启动，无需随版本重装。

| 表 | 字段（要点） |
|---|---|
| `sync_generations` | server_id, scope(node:<id>/endpoint:<id>), generation(单调自增，节点/共享端点权威同步代际；Agent 拒绝旧代际覆盖新撤销；随 schema v44 幂等建表) |
| `servers` | id, alias, kind(managed 被控服务器 / external 未托管外部直链节点，见[代理链与 NAT](chain-nat.md#未托管服务器外部直链出口)), agent_capabilities(最近一次握手声明的能力，旧 Agent 为空；`device_credentials_v1` 门控设备凭据下发，`sync_chunks_v1` 门控应用层分段同步), machine_type(direct/nat), allowed_ports(NAT 端口映射 JSON), external_link(外部直链原文), external_config(外部出口规格 JSON：协议表单/链接解析结果), panel_latency_ms(面板到外部节点的 TCP 延迟), panel_probed_at(最近一次面板探测时间), country_code(ISO 3166-1 alpha-2), location(城市/机房位置), address(默认公网地址；外部节点为链接 host), addresses(地址列表 JSON，多公网地址), address_mode(auto/manual), learned_addr(拨入学习地址), nic_addresses(agent 上报网卡地址 JSON), tags(有序标签 JSON，名称模板 `TAG[n]` 来源), non_direct(非直连：Ban 巡检跳过), token(长期凭证), credential_epoch/credential_committed/credential_pending_token/credential_exchange_id(凭证换发), sort_order(服务器卡片排序，0 回退按 id), last_seen_at, xray_version, config_drift(见[服务器维护](server-maintenance.md)), server_settings_revision/error/reported_at(见[控制通道](control-channel.md) server settings 同步链), created_at |
| `users` | id, name, uuid, sub_token, expires_at(可空，unix 秒，NULL=长期), expired(0/1 到期停权标记，见[订阅](subscription.md)), disabled(0/1 显式停用标记，见[用户与分组](users-and-groups.md)), effective_at(可空，unix 秒，NULL=创建即生效), started_at(可空，unix 秒，激活扇出标记：sweeper 越过生效时刻后置位), is_trial(0/1 试用标记), quota_exhausted(0/1 流量配额停权标记，见[订阅](subscription.md)), created_at |
| `user_devices` | id, user_id, public_id(稳定公开 ID，Xray 身份 `device:<public_id>[:<chain_id>]`), name, secret(设备密钥，仅存库、不返回/不记日志), sub_token(专属订阅令牌 `/d/{token}`), generation_status/generation_error(设备快照状态), sync_error(设备凭据下发失败的非敏感可重试错误), created_at, updated_at, revoked_at(软撤销；保留归属以准确记账并防止身份恢复) |
| `nodes` | id, name(解析后的管理/订阅名称), server_id, protocol, port, config_template(JSON), realized_config(JSON), status, error, created_at |
| `commands` | id, request_id, trace_id, server_id, type, data(JSON), status(queued/sent/acked/failed/abandoned), error, attempts, created_at, updated_at |
| `user_nodes` | user_id, node_id（[逐链路用户分配](users-and-groups.md)，默认全关） |
| `shared_endpoints` | server_id, protocol, port, profile_hash, config_template/realized_config, last_apply_result_id, status, error；兼容链共享一个 VLESS+REALITY 监听 |
| `user_chain_assignments` | user_id, chain_id, access_uuid；真实用户与链的直接多对多分配 |
| `server_metrics` | server_id, load1/load5/load15, cpu_percent, mem/disk 用量、默认出口网卡速率/累计量、uptime、latency_ms、updated_at（[遥测](telemetry.md)主机遥测最新值） |
| `server_metric_history` | 与 `server_metrics` 同口径的 24 小时时序样本；按服务器与采样时间索引（[服务器探针监控](../server-probe-monitoring-design.md)） |
| `providers` | id, name（大小写不敏感唯一）, website_url, created_at, updated_at |
| `server_billing` | server_id, enabled, provider_id, amount_minor（原币种最小单位整数）, currency（ISO 4217）, service_started_on, interval_count + interval_unit, next_renewal_on, status, assumed_valid_through, last_inspected_on |
| `server_traffic_plans` | server_id, quota_bytes（NULL=无限）, accounting_mode（outbound/bidirectional/max）, reset_anchor_on, reset_count + reset_unit, tracking_started_on |
| `server_network_usage_daily` | server_id, usage_date, tx_bytes, rx_bytes（主机网卡累计计数器按日增量） |
| `exchange_rates` | base_currency, quote_currency, rate（十进制字符串）, rate_date, source, fetched_at（Frankfurter 持久化缓存） |
| `custom_exchange_rates` | source_currency（唯一）+ source_amount, target_currency（保存时的展示币种）+ target_amount, enabled；至少一侧金额为 1，每个目标币种仅一个启用锚点 |
| `traffic` | node_id, user_uuid, up, down, updated_at（[遥测](telemetry.md)流量累计：节点维度 user_uuid=''，用户维度 node_id=0） |
| `traffic_history` | 用户流量周期归档（流量重置/配额恢复留痕，见[订阅](subscription.md)） |
| `traffic_stats_bucket` / `traffic_stats_daily` | 流量统计时序桶（控制台/运行监控流量图表，`/api/stats/traffic/*`，契约见 [OpenAPI](../openapi.yaml)）。维度 `user/node/endpoint/chain_hop` 来自 Agent 计数；`external` 为外部直链出口归属（`server_id`=外部服务器，`dim_id`=chain_id，入口 `access:*` 计数写入） |
| `chains` | 稳定 chain/service/endpoint identity、published/desired revision、倍率、发布状态与软删除时间；外部直链出口链的 `service_node_id`=0（无出口业务节点，外部规格冻结在修订快照 `service_external`） |
| `chain_hops` / `chain_hop_identities` | 当前期望工作拓扑（含逐跳所选公网地址引用 `address`）与不会复用的稳定 hop identity |
| `chain_revisions` / `chain_revision_tasks` | 不可变拓扑快照及 apply/cleanup 任务状态机；任务关联离线命令队列 |
| `chain_revision_rollbacks` | 已发布链失败后的 Last-Known-Good 回滚状态（脏/已恢复/已复位 piece、端点回滚与清理记录、错误与更新时间，见[链路 Revision 与流量统计](../chain-revisions-traffic-design.md)） |
| `publish_outbox` | 发布副作用持久化 outbox：event_key 唯一、kind(chain_published/endpoint_published/node_published/endpoint_reconcile/cleanup_published)、target_id、payload、status、attempts、available_at、last_error 与时间戳 |
| `chain_hop_graphs` / `chain_hop_graph_nodes` / `chain_hop_graph_edges` | 跳位自动编排图：每跳冷却与最近切换时间；节点 kind(server/trigger)、根标记、地址/端口、trigger_subject(self/root)、trigger_action(ban_suspected/ban_banned/agent_offline/traffic_load/recovered)、priority、ordinal 与 v42 `trigger_config` JSON；边以节点 ID 表示交替连接 |
| `chain_orchestration_states` | 链级自动编排失败现场（chain_id 主键、error、updated_at；API DTO 以 `orchestration_error` 字段透出） |
| `orchestration_templates` / `orchestration_bindings` / `orchestration_sync` | 共享编排模板（名称、乐观并发 revision、graph_json）；链+跳位到模板的绑定（已确认模板 revision、参数覆盖 JSON）；待同步记录（目标 revision、部署 ID、同步基线 address/port，见[代理链与 NAT](chain-nat.md)） |
| `server_pair_watch` / `chain_failover_events` | 服务器对段间探测连续不可达计数；自动/手动跳位切换审计事件 |
| `server_ban_watch` | Ban 观察状态机快照（normal/suspected/banned/recovering），见[服务器维护](server-maintenance.md) |
| `traffic_cursors` | Agent Xray 实例绝对计数器游标，用于幂等补差 |
| `chain_traffic_totals` / `chain_traffic_daily` | 链与逐跳 raw/effective 累计、倍率余数及按 revision/统计时区的日桶；外部直链出口跳由入口 `access:*` 计数归属（与链总量同倍率） |
| `chain_traffic_baselines` / `chain_multiplier_events` | 流量重置 checkpoint 与倍率分段审计 |
| `endpoint_traffic_totals` | 共享入口 inbound 的运维流量累计；用户/链权威流量另按 assignment identity 入账 |
| `server_latency_probes` / `server_latency_history` | 链路测速有向服务器对延迟（panel 调度 latency.probe 轮次）与历史，见[链路统计设计](../chain-link-stats-design.md) |
| `server_catalog_probes` / `server_catalog_probe_history` | 三网目录测速（省市 × 电信/联通/移动 TCP 握手 RTT），见[服务器测试设计](../server-testing-design.md) |
| `server_test_tasks` / `server_test_result_chunks` | 服务器测试原子任务与分块结果，见[服务器测试设计](../server-testing-design.md) |
| `server_inspection_runs` | 直连机周体检的面板侧紧凑摘要历史（每台最近 26 次），见[服务器测试设计](../server-testing-design.md#13-自动周体检直连机型) |
| `link_groups` / `link_group_chains` / `link_group_external_subscriptions` | 链路分组及其成员（历史数据结构；前端页面已移除，仅保留后端接口、存储与迁移读取，见[用户与分组](users-and-groups.md)） |
| `user_groups` / `user_group_members` / `user_group_links` | 用户分组、成员及「用户组 × 链路分组」关联（历史数据结构；管理 API 已移除，仅保留表与迁移读取） |
| `external_chains` / `external_subscriptions` | 外部订阅导入的节点与订阅记录（不进入 chains 状态机与流量统计，见[订阅](subscription.md) 外部订阅一节） |
| `user_external_subscriptions` | 用户 × 外部订阅关联与合并模式（stack/merge/nodes） |
| `subscription_templates` / `subscription_template_rules` | 订阅模板与远程/内置规则缓存（正文及其 content_sha256），见[订阅分流与模板](../subscription-routing-design.md) |
| `subscription_files` / `subscription_rule_files` | 每快照各格式交付文件与规则制品；v41 起 `content` 可为空并以下述 `content_sha256` 引用 blob（旧内联行保持可读） |
| `subscription_content_blobs` | 内容寻址存储：sha256 主键、content BLOB、size_bytes、created_at；相同内容仅存一份，删除旧快照/缓存后回收无引用 blob |
| `subscription_rule_artifact_cache` | 规则编译产物缓存：主键 (source_sha256, render_version, format)，指向 content_sha256 与 content_type |
| `subscription_snapshots` / `published_subscription_snapshots` / `user_subscription_profiles` | 订阅快照（含 source_sha256、warnings、base_url、generated_at）、已发布指针与用户级模板配置，见[订阅分流与模板](../subscription-routing-design.md) |
| `device_subscription_snapshots` / `device_subscription_files` / `device_subscription_rule_files` / `published_device_subscription_snapshots` | 设备专属订阅快照（按设备独立修订/发布指针/文件与规则制品，复用内容寻址 blob；与用户订阅缓存、ETag、内容隔离，撤销时清空） |
| `user_subscription_visibility` | 用户订阅隐藏名单（user_id 主键 + hidden_ids JSON，`chain:`/`node:`/`external:` 稳定来源 ID） |
| `subscription_publication_jobs` | 按用户排序的持久发布任务（visibility/template/template_reset、queued/running/completed/failed、queued_behind、base_url、payload、error） |
| `subscription_group_credentials` | 历史用户组 × 链路分组在升级迁移时冻结的用户-链凭据记录（user_id, chain_id） |
| `rpc_idempotency` | 面板写 RPC 幂等预留；同键重试时悬空预留被接管自愈（v0.1.17） |
| `settings` | 面板设置键值（告警通道、TLS、会话密钥等，见[安全](security.md)与[服务器维护](server-maintenance.md)） |

说明：

- `commands` 表充当**离线命令队列**并保留命令生命周期（终态命令按保留窗口分批清理；在途投递窗口、超时重发/死信与回执语义见[控制通道](control-channel.md)）；面板操作日志与 API 请求日志
  使用独立存储、容量和查询接口，详见 [日志系统设计](../logging-design.md)。
- 结构迁移全部在启动事务内完成：新增列/索引先在旧库补齐再建依赖索引，未发布迁移中的表不提前写入基线 Schema；`publish_outbox`、`chain_revision_rollbacks`、内容寻址表与订阅目录凭据表由幂等迁移函数建表。
- `nodes.config_template` 是面板侧虚拟配置（含占位符）；`nodes.realized_config` 是 Agent 上报的实际生效值（端口、public_key、short_id 等）。
- `servers.country_code` 与 `servers.location` 在创建/编辑服务器时必填；国家通过选择器写入标准两位代码，`COUNTRY` 与 `COUNTRY_FLAG` 由代码派生。Location 提供按国家过滤的本地城市建议，同时允许管理员填写机房区域等自由文本。
- `servers.address` / `servers.addresses` 是多公网地址事实来源（见[订阅](subscription.md)）：**创建服务器时由管理员填写默认公网地址，agent 不校验**；`address_mode=manual` 时默认地址不被自动覆盖（地址变更由管理员通过 `POST /api/server/update` 修改），`auto` 时留空并按 agent WS 拨入的对端 IP 学习（可信反代——回环、内建内网/容器网段或 `trusted_proxies` 追加网段——时从 `X-Forwarded-For` 右向左取第一个非可信 IP，公网对端直连不信任该头以防伪造）。`addresses` 是地址列表 JSON：每次 `agent.session.open` 上报网卡地址时按「访问流学习地址居首 + NIC 上报公网地址 + 保留管理员手工条目」合并去重（同族不覆盖，采不到的族自然缺失）；`learned_addr` 记录最近一次拨入学习地址、`nic_addresses` 记录 agent 上报的网卡非回环地址，二者既参与地址列表学习，也作面板「编辑地址」的内置候选。独立节点订阅取服务器默认地址；链订阅取链**入口跳**所选地址引用（`chain_hops.address` / 修订快照 hop `address`，空 = 跟随服务器默认地址），消费时 `ResolveServerAddress` 实时解析，引用已不属于服务器当前地址集合（地址列表 ∪ 默认地址 ∪ 学习地址）时回退默认地址，不做快照冻结；共享端点监听族同样按拨入方跳引用派生（IPv6 字面量 → 监听 `::` 双栈），保证订阅交付的地址可连；反向/加密段的 bridge 拨入地址与 portal 监听族（及对应段测速目标）则按执行 bridge 的下游机可用地址族解析（`ResolveDialableAddress`：下游仅 IPv4 时取上游机 IPv4、下游含 IPv6 时保持上游跳引用），与入口订阅地址族解耦。`servers` 同时保存机器类型与 NAT 可用端口段元数据（含非 1:1 映射的 public_port），NAT 类型 address 强制必填、禁用自动学习。
- 用户-节点关联：全新数据库中的新建用户和节点默认不关联，由管理员显式分配；结构迁移不会隐式补全或改变现有关联。
- 服务器费用、生命周期状态机、流量额度、汇率换算及后端公共定时任务器的完整契约见[后端调度与服务器计费设计](../billing-scheduler-design.md)。费用原价和币种分列保存；关闭“统计计费”仅排除费用逻辑和状态展示，不删除资料。流量计划始终独立生效，默认无限额度。
