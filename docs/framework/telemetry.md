# 遥测

> 拆自[框架设计索引](../framework-design.md)，对应原 §13。主机指标探针细节见[服务器探针监控](../server-probe-monitoring-design.md)；链路/目录测速见[链路统计](../chain-link-stats-design.md)与[服务器测试](../server-testing-design.md)。大帧分片协议见[控制通道](control-channel.md)。

Agent 以 `telemetry.report` 消息周期上报（默认 60s，由面板 Agent 设置统一调整），上报内容：

- **xray 版本与运行状态**：升级管理（见[服务器维护](server-maintenance.md)）完成后据此刷新面板展示。
- **主机指标**：采集 CPU、1/5/15 分钟负载、内存、根文件系统、系统 uptime、默认路由出口网卡实时速率与开机累计量，以及 Agent→Panel WebSocket RTT。`server_metrics` 保存最新值，`server_metric_history` 保留最近 24 小时；服务器卡片展示核心摘要，详情抽屉展示完整信息和趋势。主机网卡流量与下述 Xray 业务流量完全独立。
- **流量统计**：骨架配置启用 xray stats（inbound 级 + 用户级 policy），用户条目带 `level: 0`；Agent 经 gRPC StatsService 拉取包含 `xray_instance_id` 的进程级绝对计数器，Backend 持久化游标并计算增量。相同实例重连可补齐丢帧和控制通道离线期间的累计量，重复快照增量为零；实例变化按新计数器起点处理。增量写入 `traffic`（节点与用户维度）以及链路/逐跳统计。Agent 启动时确保 config.json 含 stats/policy 配置（缺失则落盘重启）。socks/http 的 accounts 无 email，仅覆盖节点维度。出口 service inbound 是链路权威流量；入口和中间 hop 分别用于对账和展示。外部直链出口没有 Agent，其服务器维度流量由入口 `access:*` 计数归属写入（`dim_type=external`，`dim_id=chain_id`），并同步到外部出口跳的链路流量。离线补差的 Xray 重启丢失窗口、日桶归属及倍率边界见[链路 Revision 与流量统计设计](../chain-revisions-traffic-design.md#控制通道离线时的补报)。
  - 用户流量配额（`traffic_limit`）已强制执行：达到配额即 `quota_exhausted` 停权并摘除节点/共享端点凭据，见[订阅](subscription.md)；服务器流量计划额度用于服务器/监控展示与自动编排的 `traffic_load` 触发器。
- **在线用户/设备快照**：Agent 采集 xray 在线连接（`online_users`，全量覆盖语义），每个在线源附带 xray `OnlineMap` 的 `last_seen`（Unix 秒；旧 Agent 可为空，Panel 回退为快照上报时间并标注「最近上报」）。Panel 按帧替换该服务器记录并解析身份：`access:<assignment_id>`、`group:<uuid>:<chain_id>` 与旧用户 UUID 归属原用户（显示为未识别来源）；`device:<public_id>` / `device:<public_id>:<chain_id>` 归属用户下的具体设备（设备凭据由 `device:<public_id>` 的 Xray email 识别，凭据 ID 与该 email 分离；设备撤销/未知身份丢弃，不伪造设备）。同帧同用户多身份按来源取 IP 集合并集（不再覆盖）。中继过滤使用可信拓扑：仅过滤该服务器在已发布链修订中上游跳服务器的已知地址（服务器地址列表/默认/学习/NIC + 域名解析结果）与回环，绝不把所有面板服务器地址全局过滤或按网段猜测，避免误伤同网用户；无法识别的出口如实保留。拓扑刷新在独立快照上执行（状态锁不跨数据库/DNS 查询）：已发布链边一次查询而非按链 N+1，域名解析并行并受总体超时约束；单飞刷新，失败按指数退避并沿用上次可用缓存，首次失败不缓存空集，读取方不会等待在途慢刷新。空 IP 列表/已撤销/未知身份不算在线；确有效的设备连接若原始来源全部是可信中继，保留独立在线设备证据（`relay_only`，明细 `address_hidden` 与所见服务器/上报时间），不把中继地址当客户端 IP，旧订阅仅中继不产生未识别计数。空快照清除在线记录但保留新鲜样本（真实 0 与无可信样本区分），缺帧（`null`）保留旧快照至过期；新鲜度窗口 2 分钟，过期读数不计入。`OnlineUsersTracker` 汇总：单机内按「用户+IP」并集计数（同一用户多来源共享 IP 只计一次）、按「用户+设备」去重；全局同样按用户+IP / 用户+设备分别去重，未识别来源单列；集群/用户列表/明细/筛选/监控/节点读数一致，单机计数不跨节点相加。用户列表单次批量聚合（不同时调用连接汇总与统计聚合），只返回计数与是否混有未识别来源；来源 IP 仅在管理员打开的在线明细接口中按权限后端脱敏（IPv4 前三段 / IPv6 前两组）返回，不返回明文。[已知问题](../KNOWN_ISSUES.md) 记录的旧 Agent/第三方外部节点覆盖限制如实标注在明细 `coverage`。

## 分批发送与 group-commit

- **Agent 侧线性分批**：遥测载荷按字节预算拆为多条不超过 WS 单帧安全上限的 `telemetry.report` 帧：信封/主机/在线用户等固定开销只测量一次，每条 traffic 计数器按 O(1) 估算精确 JSON 字节数累加，仅落批时做一次 `json.Marshal` 校验，极端边界递归二分切分，保证不丢计数器。Host 只放在首帧，`online_users` 全量快照只放入其中一帧（保持替换语义）。若协商了 `frame_chunk_v1`，超过 512 KiB 的单帧由传输层继续分片（见[控制通道](control-channel.md)）。
- **Panel 侧聚合**：`TelemetryAggregator` 作为 CQRS 写缓冲，按 200ms 周期或 64 台服务器高水位触发一次 group commit，以单事务批量写入多台服务器的流量增量、主机指标与游标；写入失败把批次合并回缓冲重试；关停时先停止接收并循环同步刷空全部脏数据。同一计数器键的多个快照按「首帧起点 / 计数器回退产生的重置段 / 可覆盖递增尾段」保留（含原始 `sampled_at`），结算结果与逐帧落库等价。

在线/离线由 WS 连接推导，连接存亡由 Agent 主动心跳判定（30s Ping，90s 无流量判死，见[控制通道](control-channel.md)与[Panel 生命周期与 Agent 连接状态机](../panel-lifecycle-state-machine-design.md)）。
