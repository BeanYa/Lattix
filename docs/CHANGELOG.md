# Changelog

本项目所有显著变更记录于此。格式基于
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循
[Semantic Versioning](https://semver.org/lang/zh-CN/)。

## [Unreleased]

### Added

- 桌面端客户端握手与深链：新增 `POST /api/client/handshake`（Bearer `<sub_token>`，缺失时回退 JSON body `token`）与 `POST /api/sub/{token}/handshake`（路径令牌），请求体可选且上限 16 KiB（超限 413），返回协议版本 1、面板信息（`min_client_version` 为 `0.0.1`）、鉴权状态（active/expired/quota_exhausted/not_effective/disabled）、用户与合并流量、到期/生效时刻、订阅各端点与能力清单（`etag_304`、`link_status`、`visibility`、`template_config`、`traffic_history`、`custom_ua_lattixd`、`custom_ua_lattixad`、`custom_ua_lattixrelay`）；`GET /api/sub/{token}/clients` 首批新增 `lattixd`（macOS/Windows/Linux/Android）与 `LattixRelay`（macOS/Windows/Linux）导入项及 `lattixd://` / `lattixrelay://` 深链；订阅 UA 识别新增 `lattixd`/`lattixad`/`lattixd-admin`/`LattixRelay` 归入 `clash`；订阅落地页平台标签支持 Linux。
- 在线 IP 与在线设备（事项 26）：用户卡片并排展示「在线 IP」「在线设备」双读数并提供「在线明细」对话框（管理员打开时才请求，按用户/关闭清空旧响应；设备专属订阅复制/二维码/改名/撤销与失败重试，IP 后端脱敏且同 IP 跨设备共用明细内序号，未识别来源、最后活跃/最近上报、新鲜度与覆盖范围，空状态引导；真实 0 显示 0，无可信样本/旧后端显示 —，仅未识别显示「— 未识别」，混合显示数量并直标「另有未识别」）。页头「在线用户」仍按账号；命令面板/监控/Top 服务器明确标注 IP 与设备，集群按用户+IP、用户+设备分别去重（`online_devices`/`online_devices_by_server`），单机只在节点内去重且不将各节点数相加当全局数（schema v44：`servers.agent_capabilities`、`user_devices`（含 `sync_error`）、设备专属订阅快照表、`sync_generations`）。
- 设备专属订阅 `GET /d/{device_token}` 与 `/d/{device_token}/rules/...`：每台设备有稳定公开 ID、独立随机密钥/凭据与专属订阅令牌，凭据覆盖受管节点与共享端点（节点按 `node:<id>`、共享端点按 `chain:<id>` 派生，Xray 凭据 ID 与统计 email 分离；socks/http 使用无冒号协议安全统计身份/用户名 `device_<public_id>[_<chain_id>]` 与凭据密码，其余协议使用 `device:<public_id>[:<chain_id>]`），设备统计身份贯穿遥测在线与流量归账（原账户/链路/倍率只计一次，不创建伪用户）；设备专属快照与用户快照在同一发布锁下原子发布，独立缓存/ETag/304/gzip 与内容隔离，规则地址仅使用设备令牌，不泄露主链接/其他设备/管理能力。设备只继承原账号授权与生命周期（禁用/未生效/到期/配额耗尽/删除/恢复/重置订阅轮换设备令牌/撤销设备均同步凭据下发、移除与重连自愈），撤销立即清空设备快照并使链接 404，同时向在线节点/共享端点入队权威同步（离线节点等待重连同步）；已建立连接可能存活至节点应用或连接关闭，不承诺立即断连。
- Agent 能力协商 `device_credentials_v1`（WS 握手头）：仅向声明该能力的新 Agent 下发 `node.apply.clients`/`user.add.clients`/`user.remove.clients` 设备凭据并上报在线源 `last_seen`；旧 Agent 明确降级：不下发设备字段、旧用户凭据与旧订阅继续工作，设备专属订阅跳过其节点并在 warnings/覆盖范围说明；第三方外部订阅节点与不可归属连接如实标注为未识别/覆盖限制。面板 `POST /api/user/device/{create,rename,revoke,regenerate}`、`GET /api/user/online-detail` 与用户列表 `online_ip_count`/`online_device_count`/`online_unidentified`/`online_has_sample` 双读数；OpenAPI 与 WS schema 同步。
- 大载荷权威同步：`sync_clients`/`shared-endpoint.apply`/超大增量命令超过 16MiB 时按实际序列化信封拆为应用层 `sync.chunk`（原逻辑命令仍单行、状态机/重试不变）；Agent 有界暂存/校验摘要后原子执行，单调 `sync_generation` 防止旧同步覆盖新撤销，失败/乱序/重复不误删；能力降级时排队设备载荷显式剥离/取消。
- 在线读数样本与相关服务器新鲜度：`online_has_sample=false` 且零/空映射时监控 KPI、热点/倾斜、Top 服务器、提示与读屏不再显示真实 0（真实 0 保留、旧后端缺字段降级）；用户列表/在线明细只按该用户相关节点的样本判断新鲜度（批量查询无 N+1，无关节点新鲜不掩盖相关节点过期）；命令面板混合未识别提示与旧后端回退口径与卡片一致。
- SOCKS/HTTP 设备订阅真实隔离验收：订阅/Clash/Singbox/links 与服务端 accounts 字段一致性、协议安全统计身份、设备鉴权/在线归属/撤销拒绝与主订阅旧 UUID 认证回归；负向探针先验证临时客户端自检/存活/监听/本地 SOCKS 握手，注入探针启动失败会使验收非零退出；无业务账号的 socks/http 自动注入随机拒绝凭据避免开放代理。
- 本地隔离真实连接端到端验收脚本 `scripts/e2e/devices.sh`：从 API 建服/建节点/建用户与设备、专属订阅导入真实 Xray 客户端建立连接，验证面板在线 IP/设备双读数、脱敏明细、仅设备流量导致的账户流量增量、同 NAT 两台设备 1 IP/2 台、共享端点链路真实往返、撤销后原导入配置重建连接失败且其他设备/旧订阅仍可传输、Agent 重连不恢复撤销身份、离线/派发丢失下解除分配/停权/删除/恢复的权威同步收敛，以及解码订阅/响应/日志脱敏；trap 保留原始退出码（`LATX_DEVICES_E2E_FORCE_FAILURE=1` 回归非零退出）；并验证 SOCKS/HTTP 真实设备/旧订阅连接、撤销与负向探针启动故障注入（`LATX_DEVICES_E2E_FORCE_PROBE_START_FAILURE=1` 必须非零失败）。仅使用临时库与本机进程，不使用生产或真实用户数据。

### Fixed
- Agent 权威 `SyncClients` 路径与旧式增量路径分离：`ApplyUserMutations` 对 `SyncClients` 只计算一次 `syncNodeClients` 真实差异（不再先叠加对全部 `Clients` 的增量 mutate），并按身份索引避免新增设备逐项回扫全表；多设备已有 A 加 B、撤销 A 留 B、重复同步幂等均只热操作实际变更且 VLESS 不触发不必要重启（保留 tunnel/legacy 与 SOCKS/HTTP deny 占位语义）；新增 10,000 条正常长度合成凭据的同步增删/幂等耗时测量（非硬耗时断言）。发布 e2e 的 `xray.sh` 改为真实面板 API 创建/分配/解除分配用户与节点并校验权威同步、Xray PID 不变及节点热删除；`control-channel.sh` 的 sent 重发夹具改为不会被重连取代的合法 `node.remove` 并精确校验 request_id 的实际投递与终态。
- Agent 分段同步/代际协调器归属整个 Agent 生命周期并持久化到 `sync-state.json`：真实出队（`Submit`/`AttachBatch`/`executeQueuedCommand`）与跨 WS 重连共享同一协调状态，重启后持久化队列中的旧代际快照仍被拒绝；经真实队列/正常 handle 验证节点与共享端点 >16MiB 多片收齐、一次应用与原 logical request_id 回执，缺片/重试不误应用，普通与分片命令交错及旧式无代际增量不能恢复已撤销身份。
- 权威快照与代际一致：节点用户/设备集合与代际在同一 SQLite 写事务内按先代际后读取取得，读取失败回滚且不下发空集合；共享端点正常 reconcile 与回滚清理共用 `endpointApplyMu` 串行化（锁序 rollbackMu→endpointApplyMu，不持锁网络/Flush），并发撤销/解除分配/重连下最高有效代际快照不含已撤销身份并保留正常身份。支持设备凭据的节点仅由带代际的权威 SyncClients 修改凭据，重连会显式作废旧队列 user.add/remove，避免旧增量重试在新快照后恢复失效凭据。
- 在线明细切换会话的首个 commit 即按 session/owner 过滤旧明细、错误与操作状态，不再出现 B 标题配 A 内容；修复 React StrictMode 首次 open=true 时 cleanup 失效后二次 setup 无法加载/轮询的问题，保留既有迟到动作隔离。
- 设备令牌全量轮换改为单事务原子提交（失败不留下部分新令牌），重置主订阅令牌前读取旧设备令牌失败不再继续/不改用户令牌；设备凭据下发失败在设备 DTO/UI 以 `sync_error` 可见并可经重试清除（Agent 重连权威同步补偿下发），创建不假报全部下发完成。
- 在线明细会话隔离：加载、撤销、添加、改名、重试、复制、二维码与确认框均绑定当前打开会话与目标用户，切换/关闭/重开使旧异步回调失效，不再刷新旧用户、取消新请求、覆盖新会话状态或操作错设备；标题与内容随用户同步。

- 在线快照同帧多身份（如多个 `access:*`/`group:*` 或设备身份映射同一用户）由后者覆盖改为按来源 IP 集合并集，修复少计与逐帧跳动。
- 中继源地址过滤改为基于已发布链拓扑的逐服务器上游地址集合（地址列表/默认/学习/NIC + 域名解析）与回环，不再全局过滤所有面板服务器地址而误伤同网用户，也不按网段猜测未知出口；空快照清除但保留新鲜样本、缺帧保留至过期、过期不计入并标注数据新鲜度。
- 设备流量在遥测规范计数落入原用户账户与链路（含倍率/外部出口归属），撤销后残留连接仍准确记账一次但不计入在线设备。
- 在线连接汇总修复同机多来源 IP 直接相加：节点内按用户+IP 并集、按用户+设备去重，全局同样按用户+IP / 用户+设备去重；同 NAT 两设备+旧订阅共享 IP 为 1 IP/2 设备且保留未识别来源。用户列表由两次全量聚合合并为一次。
- 设备在线判定独立于客户端 IP：仅可信中继可见的真实设备连接保留在线设备证据、所见服务器与上报时间（可见 IP 0、设备 1，明细 `address_hidden` 解释地址不可见），但不把中继当客户端 IP；空 IP 列表、已撤销/未知身份、仅拉取订阅不计在线。前端用户卡/筛选/首页/集群/节点与在线明细保持一致。
- 中继过滤器刷新不再持全局锁执行慢 DNS/按链 N+1 查询：已发布链边单查询、域名并行且整体超时、单飞刷新、失败指数退避并沿用可用缓存，读取方不等待慢刷新。
- 节点业务客户端权威同步 `sync_clients`：Agent 重连时以当前有效旧用户 UUID 与未撤销设备凭据重建期望集合（保留 `tunnel:*`），清除撤销/停权/删除/解除分配后遗留的旧用户与设备身份；共享端点重连时全量 reconcile。设备撤销失败不再假报完成、重复撤销可重试，成功前不落「撤销完成」审计。

### Removed

- 移除「链路分组」前端页面、`/network/link-groups` 与旧 `/groups` 路由、网络导航/命令面板入口、前端 API 客户端/类型及专属样式。链路可见性已由独立的「可见性管理」与订阅隐藏名单承担，链路分组不再参与订阅派生、可见性或重发布；后端分组数据表、迁移、`/api/link-group/*` 接口与相关测试按 Owner 许可暂保留，前端已无调用。

## [0.2.0] - 2026-12-18

### Added

- 链路**跳位自动编排图**：每个跳位一张以「原服务器（根）」为起点的编排图，入口/中转/出口每跳独立配置。链路详情与编排器以堆叠卡片展示该跳全部服务器（前卡固定为原服务器，当前运行的替补标注「编排已触发」/「主选或备选·当前运行」，最多 4 张 + 剩余数）；黄点展开收起，点击堆叠打开编排器。
  编排器沿用链路画布交互（无入网/Internet 端点、固定根卡片、左侧「触发动作 / 服务器」两个 tab），服务器卡片带地址与端口并可写回链路；节点以 server→trigger→server 交替连线。
  触发器按「主体（本机 / 全局原节点恢复）× 条件」配置（具体类型见 Changed 的触发器改造），可填显式优先级（1..9999 小的优先；0 = 自动按类型序再按添加顺序）；同一服务器可被多个触发器指向（疑似与确认可同时指向同一台替补），唯一允许的环是经触发器回到根（回切）。
  保存时校验 DAG/环/度数/唯一性/优先级上限/当前运行服务器在图中/角色与地址端口合法，链路有在途修订时拒绝保存；保存把当前运行节点的地址/端口同步回链路工作拓扑。
  编排执行：仅为含编排图的链路创建 worker，每链一个 worker + 状态机（idle/evaluating/deploying/failed/paused/stopped），同一链同一时刻最多一个在途切换；按跳序 A→B→C 扫描，A 的修订发布完成后再评估 B；后续跳在新拓扑下失配或目标不可用即进入 failed：不回滚、不清图，写 orchestration_error（详情页红条提示）并发出 chain_orchestration_failed 告警，保存编排或编辑链路后恢复；替换图前取消已停止 worker。目标自身流量超阈值时视为不可用，防止切走→回切乒乓。
  删除：链路编辑器删除已启用编排的节点会提示「编排配置将一并删除」；删服务器时只有当前工作跳命中才失效链路，仅出现在编排图或历史修订时只清图；删链路清理覆盖全部历史修订的配置件。
  schema v34（chain_hop_graphs/nodes/edges、chain_orchestration_states）建立编排图存储（移除 v33 未发布的备选池/策略表）；v42 为触发器节点增加 trigger_config 并清理旧超时触发器。

- 服务器页新增一类**未托管服务器**（外部直链节点）：新增/编辑服务器对话框提供
  按协议切换的完整协议表单（vless/vmess/trojan/ss/socks/http：地址/端口/凭据/传输/
  安全层/Reality/证书），分享链接仅用于「解析 → 自动填写」，表单**没有必填项**。外部节点没有 Agent，只能作为链路的
  **最后一跳（出口）**，链路编辑器在构图校验/提交校验中拒绝其作入口或中间跳。
  链路形态为「托管入口 A → 中间跳 0-2 → 外部直链 → Internet」：入口 A 自动挂
  VLESS 共享端点（用户订阅看到的仍是 A 的入口，按 `access_uuid` 计流量），入口服务器
  与普通链路一样可配置完整协议细节（传输/安全层/证书/flow/encryption/Reality 参数），
  端点在 A 上按外部协议（vless/vmess/trojan/shadowsocks/socks/http）渲染出站，
  链跳以纯 TCP 管道转发至外部节点出网；外部出口规格随链路修订冻结。外部节点不
  参与安装/升级/遥测/体检/测速/Ban 巡检，被链路引用时链接不可修改（409），
  删除沿用链路级联失效。schema v31。

- 外部直链出口**流量归属**：终点为外部直链的链路，入口 A 的 `access:*` 权威流量
  除计入链路总量与入口/中间跳自身统计外，同一份增量另归属到外部出口——出口服务器的
  服务器流量统计（`traffic_stats.dim_type='external'`，`dim_id=chain_id`，原始字节）
  与外部出口跳的逐跳链路流量（同倍率）。服务器页外部直链卡片新增「流量统计」入口，
  下钻明细按链路展示归属来源；链路详情的逐跳流量/流量历史因此覆盖外部出口。A、B 等
  托管跳仍正常统计各自消耗，不因归属而改写或重复计算。

- 服务器页新增**外部直链板**（位于「服务器读数」上方）：外部节点没有 Agent，只展示
  协议/目标/标签与「面板 → 节点」TCP 延迟，取消三网测速与性能监控；面板每 2 分钟
  探测一次（`servers.panel_latency_ms/panel_probed_at`，schema v32）。链路画布对未补全
  地址/端口的外部节点禁用添加并提示补全。

- 链路编辑器支持**多节点连接（分叉/汇合/多入口）与结果预览**：画布允许一个节点多条
  出入边、流量入口连出多条边；点击「下一步」时枚举所有「流量入口 → … → Internet」
  的简单路径，每条路径生成一条链路，并预览将创建的链路与不会生成的空悬链路
  （入口不可达 / 未接到 Internet / 孤立节点）。有环、路径超过 4 跳、外部节点非末位、
  非末位跳无入站能力等仍为硬错误；有环检测先于路径枚举，路径内访问集剪枝避免重复与
  死循环。详情步骤的协议参数对该次生成的链路统一生效，名称按基准名加序号派生，
  提交时逐条调用既有建链 API。结果预览位于「协议与细节」步骤，完整沿用链路详情页的
  链路样式（逐跳卡片 + 跳间连线 + 右侧累计流量读数板）展示本次编辑将创建/更新的链路
  （名称、逐跳、外部出口、状态）；端口显示画布填写值，自动端口在部署后生成，
  未部署时流量读数显示 `--`。

- 订阅页自定义模板支持勾选「生效分组」：列出所选模板中由规则引用的分流组（排除 final 组），保存后发布时裁剪未勾选的模板分组及其规则/远程规则，并清理其余分组选项里的悬空引用；未保存分组选择或旧版分类 id 自动回退为启用全部分流组，兼容既有用户配置。

- 订阅页新增「链路可见性」，默认显示可用面板链路和外部订阅。用户可隐藏单条链路或整份外部订阅。面板的「可见性管理」接替用户分组入口，管理员可为每个用户编辑同一份隐藏名单。可见性和模板修改按用户依次发布，各请求显示排队及完成状态。

- 服务器周体检：直连机型首次接入/重连时立即、之后每 7 天自动复用 server-test，仅执行
  IP 质量、IPv4 TCP 与网络连通性；Agent 仍只保留最后一次完整报告，面板新增
  `server_inspection_runs` 保存最近 26 次紧凑摘要（含完成时刻三网测速快照），
  运行监控新增「服务器体检」Tab 汇总展示（`GET /api/server/inspections`）。

- 移动端 PWA：新增 `manifest.webmanifest`、192/512 普通与 maskable 图标、Service Worker
  （仅缓存静态壳与资源，绝不缓存 `/api/` 与 `/sub/`）与设置页「安装到桌面/APP」入口；
  应用可从主屏幕以独立窗口打开，manifest 提供控制台/服务器/链路三个快捷入口。

- 模板配置完善（四级模型补充）：默认级配置与订阅页模板配置卡补上「开启地区分组」开关
  （默认级随其一并生效，订阅页用户可自行调整）；批量指派弹窗勾选强制覆盖时新增
  「拷贝到用户配置」——清空原用户自选、把指派内容写入用户级（原生模板一并清空跟随主策略），
  解除强制后用户仍沿用同一配置（`copy_to_user` 参数）。

- 模板配置开放到订阅页（用户级自助）：`/sub/{token}` 新增「模板配置」卡，用户可自选
  建议规则（预设 + 生效分组）或自定义模板与客户端原生模板，保存即写入用户级并立即
  重生成订阅快照；新增 `GET/POST /api/sub/{token}/template-config`（仅凭 token 鉴权，
  POST 只写用户级槽位，管理员指派与地区分组开关不受影响）；管理员强制指派期间显示
  锁定提示，用户配置仍可保存、解除强制后即生效。

- 用户页模板指派组卡批量操作：已指派用户 chip 前新增勾选，组卡右上角出现
  「修改模板」（复用指派弹窗、预选勾选用户）与「取消覆盖」（新增
  `POST /api/subscription/template/unforce`）——仅清除对应槽位强制标记，指派保留为
  面板级兜底，用户级自选立即恢复生效；仅对实际解除强制的用户重发订阅快照。

- 运行监控 · 被控统计页新增「服务器流量额度」三卡：总可用流量（已设流量上限的
  服务器上限加总，无限/未设置上限的服务器不计入）、当前可用流量（总可用流量 −
  已用流量，可为负）与已用流量（全部被控服务器当前计费周期已用加总，按各服务器
  计费口径）；汇总随 `GET /api/stats/traffic/overview` 的 `traffic_quota` 字段返回。

- 服务器页外部直链卡片新增**复制直链**按钮：一键复制该节点的原始分享链接
  （`http://` / `vless://` / `vmess://` / `trojan://` / `ss://` / `socks://` 等，
  保留原始凭据与名称片段）；由手工协议参数创建、未保存原始链接的节点按钮禁用并
  提示原因。

- 链路延迟与负载统计（链路一览后端）：Agent 每个链跳对其出向段周期做 TCP 握手测速
  （forward 直连段拨下一跳监听端口、bridge 反向段拨上游 portal；经 reverse portal 的段
  与 hy2 段不探测），随遥测帧上报并落库（最新值 + 24 小时历史）；新增
  `GET /api/chain/get-stats` 一次返回全量链路的段延迟明细、链路总延迟（各段之和，
  任一段 10 分钟窗口内缺样本则为 null）与今日上/下行（含原始与折算字节）及合计。

- 链路页展示段延迟与今日负载：链路行内展示段延迟（状态点分级 <100/100–300/>300ms）与今日负载，工作台工具栏显示链路今日负载合计（不含独立节点）；链路卡跳间连线标注段延迟 RTT（失败样本显示「超时」），流量摘要展示今日负载；统计接口失败不阻断链路列表，统计位保持旧值。

- 链路页概览与详情合并为**统一可展开列表**：移除原概览/详情双 tab，每行紧凑展示名称、类型、状态、主/备跳、段延迟、今日负载与常用操作（重试/流量历史/编辑/重置流量/分享/删除）；点击展开逐跳卡片（主/备跳堆叠保留全部备选候选）、编排备份、容灾切换记录与任务队列；支持搜索、状态筛选、批量展开/收起、深链自动展开并定位，以及仅在浏览器刷新时恢复展开项与滚动位置（有界 sessionStorage、12 小时过期）。

- 测速架构重构（§链路统计）：延迟改按 **有向服务器对** 保存（panel 维护
  server_latency_probes，主键 from/to/来源/端口；数据体含延迟值与来源 TCP（含复用的
  链路监听端口）/ICMP）；目标按服务器维度从已发布拓扑推导并去重（A→B、B→C 共链只测
  一次），地址取目标服务器的设置公网地址；由 panel 下发 latency.probe 轮次、agent
  并行测速（TCP 5s/ICMP 3s 单目标超时，整轮 60s 截止）后经 latency.report 事件回报；
  5 分钟一轮 + 链路发布立即触发 + 同服务器轮次串行。旧按跳遥测探测
  （chain_probes 字段与 chain_hop_probes 表）移除，schema v24。

- 用户页新增「刷新全部快照」入口（`POST /api/user/regenerate-all-subscriptions`）：
  一键触发全部用户的订阅快照重发布。与批量模板指派同构：发布转异步，操作观察
  登记全部用户后入队，由 regenerator 完成回调推进百分比并收口；单个用户发布失败
  计入观察警告，不阻断其余用户。

- 试用用户与用户生命周期调度（§9）：创建用户支持 `is_trial`、`effective_at`
  （生效时刻，省略=立即，精确到秒）、`duration_days`（与 `expires_at` 二选一，
  自生效时刻起算）与 `user_group_id`（创建时直选用户分组）；生命周期扫描
  （`user.expiry` 任务扩展）处理生效到点激活（`user.add` 扇出+订阅重发布）、
  到期停权（`user.remove` 扇出+订阅清空）与流量配额停权三段。用户列表提供
  「重新激活」入口（到期用户弹窗重设流量与有效期，流量默认沿用原配额；订阅
  链接不变，客户端无感续用；试用用户恢复时流量清零重计）与「流量重置」入口
  （`POST /api/user/reset-traffic`：归档清零当期用量，配额停权立即恢复，普通/
  试用一致；未停权用户仅清零用量并更新订阅 userinfo 头）。订阅设置对话框支持
  编辑生效时刻（推迟即转未生效态，到点自动上线）。users 表新增 `effective_at`/
  `started_at`/`is_trial`/`quota_exhausted` 列（schema v21，存量库自动迁移）。

- 订阅文件生成引入预编译中间态：保证同类节点（面板管理链路节点 / 各外部订阅节点）在生成过程中始终作为整体参与分组处理，最后渲染阶段才替换回真实属性与格式。发布流程先生成节点区/来源分组区以占位符表示的中间文档（`__LATTIX-NODES__`/`__OUTTER-SUBS-NODES__` 节点条目，`__LATTIX-GROUP__`/`__OUTER-SUBS-GROUP__` 来源分组条目，后者解压为每个外部订阅一组），全部分组处理完成后在交付前解压替换为目标格式的真实节点/分组条目；空来源占位符条目解压时删除，交付内容残留占位符即发布失败。原生模板作者可手写这些占位符控制节点/分组注入位置（不写则保持既有默认注入行为）。预编译中间态通过用户订阅预览对话框「正式交付 / 预编译中间态」（`stage=pre`）或订阅端点 `?format=<base>-pre` 调试路径查看；新版改为按需渲染、不再随发布落盘（历史 `-pre` 行仍兼容，见订阅引擎规模化条目）。

- 新增面板缩写设置 `panel_short`（默认 `Lattix`，设置页「基本设置」可改）：链路命名
  模板新增 `{{PANEL_SHORT}}` 变量（前端预览/补全同步支持）；订阅发布按节点来源
  自动生成分组——「<面板缩写> 分组」包含全部面板管理链路节点，每个外部订阅
  一组（组名 = 订阅名）包含其解析节点；无节点的来源不生成分组，与既有策略组
  重名时跳过并告警；原生模板（Mihomo/sing-box）展开路径同步追加分组；
  `panel_short` 变更保存后全量用户订阅自动异步重发布，新组名即时生效。

- 旁路式操作进度观察系统（observe）：链路/节点增删改与重试、链路分组与用户分组
  操作、服务器修复/清理/重建、外部订阅与模板同步等长操作的响应信封可选携带
  `observe_id`，`GET /api/observe-task/get` 查询快照，前端弹窗展示阶段清单、进度、
  警告并自动收口（订阅重生成完成才关闭）；观察尽力而为，不影响业务操作。

- 订阅落地页客户端下载改为会话票据直链：面板代取 GitHub Release 客户端安装包并
  校验发布方 SHA-256（缓存 72 小时、上限 512 MiB），`/api/sub/{token}/client-download/*`
  四端点（start/status/ticket/file）配合浏览器原生下载，支持断点续传；票据 3 小时
  有效并与订阅 token、任务双向绑定。

- 服务器测试新增 speedtest.net 测速目标（Ookla CLI 执行）与 TCP 返回路径 traceroute
  回程探测。

- 服务器离线事件、告警与链路降级重估增加跨 WS 抖动消音：断连后经消音窗口（默认
  10s，`LATTIX_OFFLINE_DEBOUNCE` 可覆盖）仍离线才触发，窗口内重连全部取消。

- 新增 `GET /api/billing/stats/estimated`：对启用统计计费且未过期的服务器，按
  日成本 × 周期天数（日 1 / 月 30 / 年 365）估算每周期成本。

- 成本统计页新增「计算成本」tab：估算日/月/年成本汇总卡片、周期分布图与明细矩阵；
  原统计口径更名为「已生效成本」tab。

- 新增外部订阅管理页：导入第三方订阅 URL（base64 分享链接 / Clash-mihomo YAML /
  v2rayN 自定义格式），解析节点保存到外部链路表，订阅信息（流量/到期/节点数）保存到
  外部订阅表，支持手动与定时同步（每订阅可配间隔）。

- 用户可引入外部订阅并分配（叠加/并入/附加三种模式），订阅流量合并计入用户用量
  统计，新增外部订阅分配 RPC（设置/查询/关联用户级联清理）。

- 外部订阅节点字段保真：clash/mihomo YAML 输出覆盖完整 proxy schema（alpn、
  plugin-opts、smux、h2-opts、fragment、ipv6、anytls idle-session 系列等），
  `skip-cert-verify: false` 等 falsy 值按「字段存在」回填；schema 之外的未知/
  扩展字段（如第三方认证参数）原样透传；sing-box 出站补 alpn/idle-session/
  plugin/ipv6 映射；分享链接抑制已消费的 YAML 键（servername/client-fingerprint
  等）并透传未知标量参数。

- 服务器类型互转与链路 TryExchange：独立 IP / NAT / 外部直链（未托管）之间可互转（含 NAT 端口段扩容/收窄/清空），保留服务器 ID、节点/链路/账单/流量计划与公共资料。托管→外部直链会写入外部规格、吊销旧凭证/断开 WS、废弃未终结命令且不发送 uninstall；外部直链→托管清空外部字段并生成一次性 bootstrap token 与安装命令；外部直链被引用时修改规格仍返回 409。保存后对引用该服务器的链路执行 TryExchange 自动重排监听端口/传输/共享端点（必要时等待 Agent 上线），无法自动转换的链路置 `exchange_failed`（「转换失败」）并写明原因：退出订阅与延迟探测、跳过 Evaluate，但保留 chain_hops 与历史 published revision，管理员可编辑修复或删除；同时协调引用服务器的编排图节点或清理不兼容图。

- 服务器页服务器卡片支持拖拽排序：顺序经 `POST /api/server/reorder` 持久化到 `servers.sort_order`（schema v38；0 回退按 id 升序），拖拽网格带预览与稳定回调，卡片 memo 化避免无关重渲染。

- 共享编排模板（schema v36）：链路页下方新增「节点编排模板」库，支持命名、创建、编辑、另存为独立副本与复用一组服务器及触发动作；链路创建/编辑向导可将模板拖入/应用到跳位，实例可对 `address`/`listen_port` 做覆盖（显式空地址与端口 0 都是有效覆盖，缺省表示继承，可恢复继承）。共享模板更新按修订同步已物化运行图并复用修订部署流程（仅当影响当前生效节点的地址/端口时重新部署，仅候选或触发动作变化不部署）；同步等待期间普通链路编辑返回可操作 `CONFLICT`。已有模板保存/删除须携带 `revision` 与预览返回的 `preview_proof`（绑定身份、修订、完整图、操作及受影响跳位集合的确定性校验和），影响变化返回 `CONFLICT` 要求重新预览确认；删除模板只分离已物化图。新增 orchestration-template list/preview/save/delete RPC 与 `orchestration_templates`/`orchestration_bindings`/`orchestration_sync` 表。

- 订阅模板新增内置只读 `Perfect-Rules 完美分流` / `Perfect-Rules 精简版`（`origin=builtin`，正文随面板代码内嵌并随版本更新同步），无需从 GitHub 下载即可立即指派；规则渲染与路由规则制品处理同步优化（含远程规则按源内容 SHA-256 缓存/去重）。

- SSE 实时资源推送与条件缓存：登录后 `GET /api/events` 长连接立即发送 `snapshot`（servers/chains/users/groups/panel/stats 六个资源域版本号），写 RPC 成功及 Agent 上下线等状态变化推送精简 `version` 事件（仅 topic/version）；默认最多 32 个订阅者、25s keepalive 心跳、15s 滚动写期限，绕过 gzip 实时 flush。前端按 topic 200ms 防抖刷新并将轮询兜底放宽到 45s，SSE 断开自动回退原间隔，断线指数退避重连、会话失效探活停止重连、隐藏超 60s 关闭。高频只读列表 RPC 基于响应 data 计算弱 ETag，支持 `If-None-Match` → HTTP 304（空 body），前端 Requester 维护最多 128 条 ETag 缓存复用 304 数据并在登出/会话失效时清空；`/api` 下 JSON/文本 >2KB 启用 gzip，压缩响应使用一致弱 ETag。

- 遥测 group-commit 与大帧分片：Agent 按字节预算 O(n) 线性分批发送 telemetry（仅落批时一次 JSON 校验，极端边界二分切分，不丢计数器；host 仅首帧、online_users 全量快照仅一帧）；Panel 新增 TelemetryAggregator CQRS 写缓冲，按 200ms 周期或 64 台服务器高水位 group commit 以单事务批量落库，失败合并回缓冲重试，关停刷空；同计数器快照按首帧起点/计数器回退重置边界/可覆盖递增尾段保留原始 sampledAt，与逐帧落库等价。WS 握手 HTTP 头 `X-Lattix-Capabilities` 协商 `frame_chunk_v1`：>512KiB 消息拆为 256KiB 原始字节的 `frame.chunk`（base64），单条上限 16MiB、最多 128 片、8 并发重组、32MiB 缓冲、30s 组装超时并校验 SHA-256；接收端容忍反代剥离能力头，旧对端保持 1MiB 单帧兼容；Dispatcher/Agent 对已协商连接采用 16MiB 硬上限与自适应写超时。

- 订阅引擎规模化：发布批次共享只读目录快照（固定数量批量 SQL，与用户数无关，`catalogEpoch` 失效重载），每用户仅查询用户行/profile/分配/隐藏项；快照文件与规则文件改为内容寻址 blob（schema v41 `subscription_content_blobs` 按 SHA-256 去重，旧内联行保持可读，每用户保留最近两条快照并在事务内回收无引用 blob，另有孤儿 blob 安全清理）；规则制品按 `(source_sha256, render_version, format)` 缓存（内存有界 LRU + 数据库 + singleflight，generation/字节预算，渲染版本升级即失效）；已发布文件使用带每用户 generation 校验的有界 LRU，ETag 由内容 SHA-256 计算并支持 304 与 gzip；后台重生成使用有界 4-worker 队列、按用户分桶发布锁、`source_sha256` 跳过（pending/强制任务除外）。`<format>-pre` 改为按需实时渲染（共享目录快照 + 规则缓存，复用 snapshot `base_url`，历史 `-pre` 行仍优先返回，ETag/304 一致），预览 API 的 `stage=pre` 与订阅端点 `?format=<base>-pre` 共用该渲染器。

- 运行监控 · 被控统计新增集群连接负载与 Top 服务器图形化：`/api/stats/traffic/overview` 新增只读字段 `online_connections` 与 `online_connections_by_server`（`OnlineUsersTracker` 2 分钟新鲜快照按用户+IP 跨服务器去重总数、逐服务器计数）。前端以配额使用率、流量倾斜度、连接倾斜度取最高压力（木桶短板）计算 0–100 集群负载指数（<25 空闲、25–54 正常、55–79 偏高、≥80 过载），单节点流量或连接占比 >60% 识别为热点且状态至少「偏高」；Top 服务器使用纯 SVG/CSS 堆叠条形图与占比环图展示头部节点；复用既有 60s 流量统计轮询与 `/api/server/list`，无新增依赖、接口或数据库迁移。

- 控制面可靠性（Phase 3A）：新增发布副作用持久化 outbox（`publish_outbox`：chain/endpoint/node/cleanup 发布与端点 reconcile，正常路径同步执行后标记完成，崩溃或同步失败由启动拉起的有界 worker 以 5s 轮询、2s→5min 指数退避、最多 10 次幂等重试，关停等待退出）；新增 Last-Known-Good 自动回滚（`chain_revision_rollbacks`：失败时清理脏 piece、用旧 published revision 载荷恢复被覆盖 piece、回滚共享端点 staged 路由并清理新增端点、复位 realized，订阅保持旧 published revision，记录 `chain_rollback`/`chain_rollback_failed`）；普通命令 `sent` 超时 2 分钟重发、长耗时命令独立阈值与服务器级上调、10 次上限死信、每服务器 32 条在途窗口与陈旧槽位回收、SQLite BUSY 有界重试、后台循环 safeGo panic 恢复与端点自愈去重。

- Agent 运行可靠性（Phase 3）：xray 崩溃守护（确认非计划退出后按 1s→2s→5s→15s→30s 退避重启，稳定运行 30s 重置；探测未知/systemd activating 不误判；计划内 stop/restart/upgrade/uninstall 暂停或关闭守护）；命令队列/结果/测试 journal/state/settings 损坏时原子隔离为 `<file>.corrupt.<timestamp>`（最多保留 5 份）并以干净状态继续；解析后的 xray 配置与 `xray run -test` 结果按 mtime/size/hash 缓存并检测外部篡改，提交前刷新 `.prev`；连续用户增删在短窗口合并为一次校验/落盘并复用 HotClient；exec/HTTP/WS 显式超时、后台 panic 恢复、命令 payload 容忍未知字段；`xray.upgrade`/`agent.upgrade` 结果按 request_id 持久化并在重连后重放，升级/卸载前先同步刷命令队列。

### Changed

- 模板配置四级化（强制级 > 用户级 > 面板级 > 默认级，schema v28）：`user_subscription_profiles`
  新增 `user_configured` 标记用户级自选（仅在订阅页保存时置位，面板侧对用户级只读，新增
  `POST /api/sub/{token}/template-config/reset` 供用户清除）；管理员路由表单改写指派槽位——
  勾选「强制覆盖」写入强制级，不勾选写入面板级，主策略分组留空 = 清除该级配置；
  `EffectiveProfile` 按四级顺序解析主策略槽位；新增默认级（模板指派页「默认级配置」卡维护，
  `GET/POST /api/subscription/template/default`，保存后全量重发快照），仅当面板与用户均未
  配置时生效；删除被默认级引用的模板被拒绝。

- 事件告警合并发送：防抖动通过后的通知进入合并队列，5s 窗口内同一分类（运行警告/到期
  预警/Ban 告警）的多条告警合并为一条——单条保持原载荷；多条时 Webhook 收到一条
  `event=batch` 批次（`count` + `events` 原载荷数组），Telegram 收到一条摘要（超长截断
  并注明剩余条数）；不同分类各一条，避免批量巡检/断连时一次刷屏。窗口由
  `LATTIX_ALERT_MERGE_WINDOW` 覆盖（0 = 关闭）。

- 试用用户改为到期自动删除：生命周期扫描删除用户记录与订阅快照，并摘除节点/共享端点
  凭证（旧版本已置 `expired=1` 的存量试用用户一并清理）；流量用尽仍仅停用、不删除，
  可周期/手动流量重置恢复。用户页新增独立「创建试用用户」入口，试用创建必须设置有效期，
  创建弹窗内提示到期删除规则；普通「创建用户」弹窗不再提供试用开关。

- 用户流量配额（`traffic_limit`）从订阅展示升级为对所有用户强制执行：当期用量
  达到配额即置 `quota_exhausted` 停权——节点侧移除用户凭证（旧订阅配置无法直连）、
  订阅内容请求返回 403 `subscription quota exhausted`（无法再经旧链接更新）、
  客户端下载端点同样拒绝；恢复路径为周期流量重置（按 `traffic_reset_day` 边界
  归档清零后自动解除并扇出恢复）或新增手动重置端点。此前配额仅展示不执行。

- 用户订阅 `/sub/{token}` 对已到期或尚未生效的用户拒绝内容（403，到期判定为
  无状态、精确到秒，不依赖 sweeper 周期）：到期用户无法再经旧链接更新订阅，
  节点侧凭证同步移除使不更新的旧配置也无法直连；浏览器状态页与
  `/api/sub/{token}/info` 保持可见（新增 `effective_at`/`not_effective`/
  `quota_exhausted` 字段）。

- 前端统一为单一设计语言「液态玻璃」（Lattix Liquid Glass，权威定义见根 DESIGN.md）：默认深色（夜幕玻璃），浅色（暖纸晚霞玻璃）为同一令牌体系的日间版；移除历史主题系统与切换器（hig/cream/patchbay）。令牌层 `src/styles/tokens.css`、表面层 `src/styles/panel.css` 提供半透明玻璃表面、铜橙强调与状态色，字体为本地 Manrope/Geist + 系统 CJK 栈，首屏不再加载 Noto 字体；应用壳为顶栏 + 左导轨 + 底部 dock 五入口。路由、API 与数据契约不变。

- 订阅预编译中间态进一步推迟选项展开：组选项中的选项级占位符
  （`__LATTIX_ALL__`/`__LATTIX_REGIONS__`/`__LATTIX_REGION_XX__`，新增内部占位符
  `__LATTIX_REGION_NONE__` 表示无地区节点）在中间态保持原样，剪枝与引用环检测
  改为占位符感知，直到最终渲染（交付）阶段才统一展开为真实节点/分组名；
  交付内容对全部占位符（条目级 + 选项级）做残留扫描，残留即发布失败。
  最终交付文件行为不变，预编译预览（`stage=pre`）中组选项同样只显示占位符。

- 订阅策略分组可达性增强：模板定义的分流组（地区组除外）在保留原有选项
  （含地区/来源分组引用）的基础上，补充 DIRECT/REJECT 兜底并追加全部节点与
  「自动选择」「节点选择」引用，任何分流组的流量既可流向指定节点也可回落
  自动选择、直连或拒绝；「自动选择」自身不补 DIRECT/REJECT（纯节点测速组，
  兜底出站会污染延迟测试结果）。
  「故障转移」等节点池组（选项含 `__LATTIX_ALL__`）与「节点选择」（final）
  的选项仅保留节点与叶子分组（来源分组 + 地区分组 + 无地区分组，及
  DIRECT/REJECT），剔除其他组引用以杜绝引用环，另有发布前引用环检测兜底；
  来源分组（「<面板缩写> 分组」与各外部订阅分组）与地区分组同级，随
  `__LATTIX_REGIONS__` 一同展开、一同剔除（原生模板路径同步）。

- 用户与订阅模板指派的订阅发布由请求内同步改为异步：创建用户、停用/启用
  （停权跃迁）、分配/外部订阅变更、订阅设置保存、重新生成订阅、模板指派/取消
  指派不再阻塞请求，统一经 observe 弹窗跟踪至重发布完成（失败以警告呈现）。
  `POST /api/user/regenerate-subscription` 响应不再同步携带发布结果快照
  （`data` 为 null），结果经 `observe_id` 轮询获取；订阅 token 重置保持同步
  发布 + 失败回滚不变量，不受影响。

- CI/发版流程：release e2e job 以 matrix 纳入 18 个可运行脚本（当前为 panel、install-panel、install-agent、control-channel、xray、tls、settings、usernodes、links、alerts、event-log、reconcile、upgrade、agent-migrate、panel-update、protocols、chains、groups，含 chains.sh/groups.sh 回归，并注入 SSRF 私网出向测试钩子）；Release notes 改为提取 CHANGELOG 版本段（版本段优先、[Unreleased] 次之、皆空自动生成，提取失败兜底不阻断发布），新增 `scripts/dev/changelog-cut.sh` 将 [Unreleased] 固化为版本段；前端 CI 增加 prettier `format:check`；第三方 GitHub Actions 引用从浮动 tag 钉到 commit SHA。

- 自动编排触发器改造（schema v42）：移除上一跳/下一跳超时触发器及其孤儿备选节点（迁移同时清理存量编排图与编排模板），新增「Agent 离线」（默认 5 分钟，可配 10 秒～24 小时，离线起点跨重启持久跟踪）与「流量负载」（按服务器流量计划的当前计费周期用量判断：percent 默认 80%、须已配置 quota_bytes；或 GB/TB 正数绝对阈值；未配置流量计划不命中）触发器。优先级保留显式 1..9999 优先、0 自动按 `recovered > ban_suspected > ban_banned > agent_offline > traffic_load` 再按添加顺序；目标（含回切的根）自身流量超阈值时视为不可用以防乒乓；替换图前取消已停止 worker，流量触发/配置校验/worker 处理同步加固并与计费口径统一。

- 前端性能与韧性（Phase 2）：面板状态连续失败 3 次才进入 OFFLINE 的重连宽限（保留上次快照、显示重连过渡态），updating/startup/有界重连窗口内不误报 critical 告警；`usePolling` 支持页面可见性暂停与回前台补拉、失败指数退避（上限 60s）、内容等价/结构共享跳过无变化更新、SSE topic 防抖刷新与 45s 兜底间隔；RequestState 忽略静默轮询；卡片组件 memo 化与稳定拖拽回调；路由感知的 board 队列轮询（无关页面 60s 仅刷新 servers+chains）；懒加载 TrafficStatsDialog/QRDialog 并带局部 ErrorBoundary/重试/加载回退；`manualChunks` 隔离 ECharts/qrcode 等重块；首屏不再加载 1.1MB Noto 字体并移除未使用的 three/react-globe.gl/gsap/@turf/simplify 依赖。

- 后端性能与存储优化（Phase 2）：SQLite 启用 WAL 友好 PRAGMA 与显式 immediate 写事务，新增 v39 热点索引，月度流量查询改为可索引范围，低频设置/时区/汇率缓存带精确失效；操作日志切 WAL + synchronous=NORMAL + 有界异步批量写与延迟 trim，请求日志按轮转/字节/时间阈值节流；`/api/server/list`、`/api/chain/list`、`/api/user/list` 消除 N+1（批量加载 + 内存 DTO 组装），配额用量 GROUP BY 范围聚合，在线用户身份解析移出 tracker 锁并批量查询，遥测指标处理节流/单计划去重；订阅相关缓存与按需预览见「订阅引擎规模化」条目。

### Breaking changes

- `GET /api/billing/stats`（成本统计）响应字段改名：`costs_public` →
  `actual_costs_public`、`costs_custom` → `actual_costs_custom`、
  `totals_public` → `actual_totals_public`、`totals_custom` →
  `actual_totals_custom`。外部 API 消费者需同步更新。

### Fixed

- 修复 IPv6 入口链路经反向中转（NAT 仅出口档出口机）连接时连线「超时」、有上传无下载：
  反向段的 portal 监听族、bridge 拨入地址与链路段延迟探测目标此前都盲取入口跳所选地址，
  而反向段实际由出口机的 bridge 主动拨入口机的 portal；出口机仅 IPv4 时拨向入口机 IPv6
  地址永久不可达（tunnel 建不起来）。现在 `store.ResolveDialableAddress` 按执行 bridge 的
  下游机可用地址族选择上游机地址（仅 IPv4 出口 → 入口机 IPv4、portal 监听 `0.0.0.0`，
  下游含 IPv6 时保持入口跳所选 IPv6、portal 监听 `::`；对称覆盖仅 IPv6 出口），部署
  （portal/bridge，含回滚恢复）与段延迟测速目标同源跟随；入口共享端点与订阅仍按入口跳
  所选地址交付，客户端 IPv6 接入不受影响。

- **外部直链出口延迟与展示修正**：外部直链节点没有 Agent，链路详情不再把其显示为
  「Agent 在线/离线」，改标「未托管」；末段延迟不再依赖托管出口 realized 端口，
  改由上游托管跳（两跳链即入口）对 `service_external.address:port` 测 TCP 握手，
  并以同一地址 ICMP Ping。链路详情并列展示 Ping 与 TCP 两个来源（缺失显示待探测/
  超时），入口与中间跳的既有段延迟口径不变。

- 修复删除服务器后打开链路页崩溃、面板重启后无法进入的稳定性事故：删除服务器会保留链路的
  历史发布快照（revision）并清除工作行，测速边展开（`PublishedLatencyEdges`）遍历这些快照时
  对已删除服务器解引用空指针（`natPublicPort`）；该展开由面板启动即执行的测速任务调用，
  panic 直接终止进程，容器因此反复重启。现在测速边只展开生效中的已发布链路（排除
  invalid/deleted），跳过引用已删除服务器的悬空边，`natPublicPort` 对空服务器回退原端口；
  调度器任务 panic 就地恢复并记录堆栈，单个任务缺陷不再拖垮整个面板。

- 构建工具链升级到 Go 1.26.12（在 Go 1.26.11 修复标准库 `net/http` 漏洞 GO-2026-6859 基础上升级），同步升级 x/net v0.65.0 与 ws 8.23.2 通过 CI 安全门禁；WebSocket 帧掩码改用加密随机源。

- 修复点击顶栏头像打开账户菜单后整页空白、切换路由仍空白（刷新才恢复）：账户菜单里的
  `DropdownMenuLabel` 脱离 `DropdownMenuGroup`，Base UI 抛错导致 React 卸载整棵应用树；
  菜单改为在 `DropdownMenuGroup` 内渲染，并新增回归测试锁定「打开账户菜单不卸载壳层」。

- 修复 GitHub release 资产直链偶发 504 导致 Agent 安装/升级在“agent 包下载失败”处中止：
  安装器与 `latx`/`latx-ag` 更新在直链失败后先短暂重试，再回退到同一发布资产的 GitHub
  API 端点下载（仍按 `checksums.txt` 校验，供应链边界不变）；根安装器还会预取 agent
  包并以本地 `LATX_RELEASE_BASE` 交给已发布 tag 的子安装器，使钉版旧版本的安装命令
  同样绕开 release CDN 故障。

- 修复面板“xray 版本”设置在 Agent 引导安装阶段未生效：新建服务器与轮换凭证生成的
  安装命令现在按服务器生效设置（面板默认 + 单服务器覆盖）追加 `--xray-version`，
  安装即装指定版本，不再先装最新版等待首连后对齐；`latest`/未设置仍由安装脚本解析
  最新 release。

- 修复「链路长期显示等待清理（旧 revision 配置等待清理）且对应节点在 clash 侧 timeout」：
  清理命令丢失回执时可能一直等待，链路故障也可能被清理状态掩盖。
  - 回执竞态：`Flush` 先投递再标记 `sent`，回执若先到会被「仅 sent 可回执」的 CAS 静默
    丢弃，命令永久 `sent`、清理任务永久 `queued`、链永久 `cleanup_pending`（重连前不再补发）。
    存储层改为接受 `queued`/`sent` 回执落 `acked`/`failed`（终态到终态的迟到/重复回执仍拒绝），
    并补充「先投递后落库」的顺序语义注释。
  - 清理自愈补时间维度：`sent` 超过 2 分钟无回执的清理命令视为丢失，同一条命令复位
    `queued` 后立即重发（复用 `request_id`：Agent 命令队列按 `request_id` 去重，且
    `remove_*` 幂等）；重发计入 `attempts`，达到上限走既有死信 → 任务 `failed` 终态，
    链不再被阻塞。覆盖回执丢失且 Agent 连接未重建（`sent` 仅靠重连复位）的场景。
  - 同一服务器按顺序处理投递和死信收尾。收尾中触发的端点重试会请求下一轮投递，
    解除 `Flush` 重入自锁。若命令已进入终态而任务未回写，自愈沿用原命令的结果，
    保留原命令 ID 和投递次数。
  - 版本门控期间，业务命令保留在队列中，清理任务暂时退出等待状态的判定。
    `ReconcileAgentVersions` 每 60 秒检查在线且版本不一致的 Agent，尝试投递已排队的升级
    命令，并在 10 分钟无回执后重发原命令。新建升级命令按服务器和目标版本退避 10 分钟，
    目标版本变化时重新计时。
  - 状态可见性：`cleanup_pending` 只是清理展示态，刷新后统一经 `chainFSM.Evaluate` 评估
    跳在线性与共享端点就绪性，不满足时转 `degraded`（附原因 + chain_degraded 告警），
    `degraded` 优先于 `cleanup_pending`（仅 `active` 可进入，避免周期抖动），运行恢复后
    由 Evaluate 回 `active`。已有生效配置的端点在重新部署期间可以继续显示等待清理，
    部署失败回执会立即触发链路重新评估。
  - 测试：新增回执先于 MarkCommandSent、sent 超时重入队、版本门控不阻塞、周期升级补偿、
    cleanup_pending 跳离线/端点未就绪降级与防抖动回归；同步链路 revision 设计文档的
    状态定义/转换表/清理语义与框架设计「重发与死信」契约。

- 修复共享入口链（VLESS 出口 / 入口协议区块）订阅沿用服务器默认地址：入口跳在链路
  画布显式选中的公网地址（如 IPv6）此前不进入订阅输出，客户端仍连上一次的 IPv4
  域名/地址。订阅入口地址统一按发布修订里的跳地址引用实时解析
  （`ResolveServerAddress`，引用失效/为空时回退服务器默认地址，§9）；服务器默认
  地址为空但入口跳已选地址时不再把整条链排除出订阅（共享入口与非共享入口两条路径
  一致）。同时共享端点监听族随拨入方跳地址派生：入口跳（hy2 出口监听按出口跳/单跳
  推导）解析为 IPv6 时下发 `listen: "::"` 双栈监听，避免订阅按 IPv6 交付而端点只监听
  IPv4 导致连不上；未选 IPv6 的部署不注入 listen，行为不变。同一 server:端口 的共享
  入口只有一条监听，IPv4 与 IPv6 链可同时并入（任一条选 IPv6 → 双栈，两族均可连；
  各链订阅仍按自己的入口地址输出）；删除 IPv4 链后监听保持 `::`，IPv6 链照常工作。

- 修复订阅页「模板配置」卡与订阅文件不一致：主策略槽位（规则来源/预设/生效分组/中立
  模板）与「开启地区分组」开关改为回显实际生效值（用户级缺席时回落面板级 → 默认级），
  不再展示已清除的用户级残影；客户端原生模板槽位保持用户级原值（空 = 跟随主策略），
  避免保存时把管理员默认固化成用户级。「恢复默认」同时清除用户级地区分组开关（回到
  内置开启；默认级开关仍随生效解析生效、不固化进共享列；该列与管理员指派共用，存在
  面板级/强制级指派时保留当前值），
  且按钮在非强制状态下保持可见——无用户级配置时用于把表单重置回当前生效配置
  （此前重置后按钮消失、页面却停留在旧值上）。

- 修复链路画布（新建/编辑向导）三网测速行显示不全：目标标签不再截断成前 2 字（此前
  「广东电信」只显示「广东」，且 16px 标签列把中文挤成竖排），完整标签 + 最近 12 轮
  色块 + 最新延迟单行展示；宽度不足时优先压缩色块条，不产生 overflow（服务器卡、
  画布节点卡与拖拽预览一致）。

- 修复旧 revision 清理任务永久阻塞链路状态（链路一直显示「等待清理 / 旧 revision
  配置等待清理 / 1 个清理任务在队列中」，替换掉线的 Agent 后也不消失）：
  `cleanup_pending` 改由「目标服务器存在且在线」的未终结清理任务维持，目标离线/
  已删除或任务 failed/abandoned 时链回到 `active`，清理命令保留队列、Agent 重连后
  继续下发；新增启动、Agent 重连与 60s 周期的清理任务自愈（补入队、悬空/终态命令
  复位重入队、已删服务器任务废弃），删除服务器时级联事务同步废弃其未终结任务。

- 修复 RPC 响应在 payload 无法序列化（非法 `json.RawMessage`、NaN 等）时先写 200
  再截断 JSON 的问题：改为先整体序列化再写字头，失败返回合法的 HTTP_500 协议信封，
  前端不再收到「服务端返回了无效 JSON」。

- 前端请求层不再把超时/取消（AbortError）与反向代理 HTML 错误页误报为「服务端返回了
  无效 JSON」：超时/取消映射为 `REQUEST_TIMEOUT`/`REQUEST_CANCELLED`，非 JSON
  响应给出带 HTTP 状态的可读错误；链路页轮询恢复后自动清除错误横幅，`cleanup_pending`
  不再显示无限加载动画。

- 修复用户列表「在线 / ONLINE」计数虚高：直连多跳链路的客户端握手经 dokodemo 透传
  直达出口业务 inbound，出口侧 xray 把上一跳服务器的公网地址记为连接源地址并按用户
  计入在线 IP，导致在线连接数随链路数膨胀（如 28 条链路显示 ONLINE 28）。面板在
  在线快照落内存时按服务器地址集合（地址列表/默认地址/学习地址/NIC 地址，缓存 1 分钟）
  与回环地址剔除这类中继 IP（`serverRelayFilter`），IP 比较前经 `shared.NormalizeIP`
  归一化（IPv6 去方括号、IPv4-in-IPv6 解映射）。

- 修复用户订阅预览接口因 RPC 路由查询参数白名单未登记 `stage` 而拒绝请求
  （`unknown query parameter: stage`）的问题：`/api/user/subscription-preview`
  的 `AllowedQuery` 补上 `stage`。

- 反代终止 TLS 的 https 识别修复：`nettrust` 在回环之外内建信任内网/容器网段
  （RFC1918、169.254/16、CGNAT 100.64/10、IPv6 ULA/链路本地），1panel/OpenResty、
  docker compose、局域网 nginx 反代部署无需再手工配置 `trusted_proxies`，
  安装命令/订阅链接即正确推断 https、日志与 agent 地址学习取真实客户端 IP；
  `trusted_proxies` 语义改为在其上追加公网回源网段（如 CDN），公网对端直连的
  `X-Forwarded-*` 伪造声明仍不采信。

- 链状态机补 `applying`/`waiting_for_agent` → `active_failed` 转换边：已发布链编辑
  失败不再永久卡在 applying。

- 链路 revision 状态转换加 CAS 守卫：迟到失败回执不再覆盖已发布 revision；发布窗口
  竞态在链恢复 active 后自动补发发布；Agent 上线复位 `waiting_for_agent` revision。

- 修复用户到期停权后订阅不重发布的缺陷（sweeper 补 EnqueueUsers 触发异步发布队列）。

- Agent：状态落盘互斥修复；自升级基址强制 https 校验；命令 payload 严格解码。

- 计算成本（`GET /api/billing/stats/estimated`）折算模型改为「12 个月 × 30 天」口径：
  - 日成本按计费周期推导：年付 = 年付价 ÷ 周期年数 ÷ 12 ÷ 30，月付 = 月付价 ÷ 周期
    月数 ÷ 30，季付 = 季付价 ÷ 3 ÷ 30；月成本 = 日成本 × 30（年付 = 年付价 ÷ 12），
    年成本 = 日成本 × 360（月付 = 月付价 × 12、季付 = 季付价 × 4）
  - 自定义范围总成本 = 年成本 × 整年数 + 月成本 × 整月数 + 日成本 × 剩余天数
    （整月 30 天、整年 360 天），12 个月视图精确还原年价（如 99 CNY/年 12 个月
    合计 97.68 → 99.00）
  - 响应新增 `monthly_minor` / `annual_minor`（及 custom 变体），前端服务器汇总表
    标注折算公式、汇总卡片改为 ×360

- 计算成本页估算单位随粒度切换（日/月/年）：粒度与计费周期匹配时（如年付 + 年粒度）
  直接使用周期实价（`monthly_minor`/`annual_minor` 精确值），其余按「月成本为主」折算
  （日成本 = 月成本 ÷ 30、月成本 = 年成本 ÷ 12），原价/周期列的换算标注区分实价与估算。

- 外部订阅列表/节点列表为空时返回 `[]` 而非 `null`，修复外部订阅页与用户页打开
  新建/编辑弹窗时的 `Cannot read properties of null (reading 'length')` 崩溃。

- custom 换算模式下，无自定义锚点服务器的周期成本以 public 回退值计入 custom 合计，
  合计列 = 可见单元格之和。

- 外部订阅导入：默认 UA 改用 clash-meta 并支持 UA 预设，导入错误直接显示在对话框。

- 外部订阅节点数改为按实际解析内容统计。

- 外部订阅节点参与订阅策略的区域分组：编译时从节点名称推断国家/地区代码
  （旗帜 emoji 区域指示符优先，其次地区关键词），与面板管理节点同级进入
  `__LATTIX_REGION_XX__` 组及自动生成的地区分组，不再只出现在
  `__LATTIX_ALL__`（自动选择）中；无法推断地区的节点收进固定生成的
  「🌐 无地区」分组（排在地区分组最后，随 `__LATTIX_REGIONS__` 展开），
  保证所有节点在分组层都可达。

- 修复 socks/http 协议节点缺失 sing-box 出站构造、导致订阅编译时同批节点被
  连坐丢弃的问题：sing-box 出站补齐 socks/http 类型，用户名与密码均为用户
  UUID（与 xray 侧 accounts 一致）。

- 修复中转链 forward 跳流量未计入遥测统计的问题：agent 聚合 stats 时使用的
  前缀与实际 `chainfwd_<hop>` inbound tag 不符，现按实际 tag 前缀解析入账。

- `latx update` 覆盖面板二进制前自动备份 `.bak`；更新后版本探测、就绪探测
  或启动失败时自动回滚并重启旧版本。

- 面板 startup/faulted 状态门控补全：共享入口维护、xray 维护与服务器测试等
  业务命令在面板非 active 期间统一拒投，不再漏过门控下发。

- 「地区分组关闭」补齐模板自带地区分组的剔除：此前开关仅拦截自动生成的地区
  分组，模板内以 `__LATTIX_REGION*__` 占位符定义的地区组（portable/acl4ssr）
  与原生模板（Mihomo/sing-box）中纯地区节点池组在关闭后仍完整交付；现发布时
  移除这些组，引用与规则出口按优先级回落（原 final/首个非地区 selector，必要时
  新建常规节点选择组），路由规则目标同步改写。

- 面板启动对账订阅交付内容，消除「设置了地区分组关闭但订阅仍下发地区分组」
  这类交付永久滞后：重生成队列仅存于内存，进程重启即丢失（如升级重启清空了
  切换开关时入队的重发布），交付快照会一直停留在旧内容。现面板以新版本启动时
  全员重发布一次（settings 标记去重，同版本重启跳过），生成处于错误状态的用户
  每次启动无条件重试（底层故障修复后重启即自愈）；未配置对外地址时跳过且不记
  标记，避免把错误主机名烙进交付内容。

- 修复机场节点携带与类型化字段同名的 Extra 键（如 REALITY 下发的
  `fingerprint`）导致订阅发布时 yaml.v3 inline 编码冲突 panic、整个面板进程
  崩溃重启的问题：该类节点 10 月中旬起反复触发面板崩溃——任何发布触发（手动
  刷新、15 分钟外部订阅同步）都会重启面板，内存重发布队列随之丢失，交付快照
  永久停留在崩溃前。两层修复：clash 保留键列表改为从 clashProxy 结构体 yaml
  tag 反射派生（新增字段自动跟随，杜绝手工列表漂移）；发布全程 panic 兜底转
  为错误落库（生成状态显示异常原因），面板不再因单份坏数据崩溃。

- 修复面板/Agent 更新期间的重连风暴与假离线（Phase 1）：Hub.Send 发送队列满改为有界背压重试而非踢断连接，Dispatcher 限制每服务器 32 条在途窗口并在所有响应/跨重连路径按 request_id 释放槽位；两侧校验出站帧体积并按帧大小自适应写超时。并发握手时保留在线显示状态、失败恢复真实状态；Agent 写帧设显式期限、控制帧写不持 safeConn 锁、命令队列/观察结果落盘合并异步、升级/卸载先发 WS Close；面板排空走 1012 快速重试并区分 faulted 503 与 draining/代理 503；xray 升级/配置锁拆分、版本与 Stats 实例缓存、HotClient 单例惰性连接与失效重建、自动版本对齐异步化；`latx` 回滚按 SQLite user_version 守卫、就绪探测延长至 60s；Docker Compose 模板增加 `stop_grace_period: 20s`；文档补充 Nginx WebSocket 必填配置。

- 修复 Agent 重放或升级期间丢失存活 Xray 与进程身份误判：exec runner 重启保留健康 Xray；跨世代校验 Xray 进程身份并等待退出；按目标进程工作目录解析符号链接与相对配置路径，等待 Linux exec 身份稳定，避免把旧进程或临时状态当成本次配置生效。

- 修复降级链在共享入口已有生效配置时被订阅剔除：共享入口只要曾产生有效 `realized_config`（端口非 0）且状态不是 pending，在 applying/failed 期间继续沿用既有生效参数输出订阅，避免 Agent 离线/流量耗尽降级期间触发端点重同步、其他链路编辑或重部署失败时客户端刷新订阅丢失节点锚定；尚未实现或 pending 时仍跳过。

- 修复 SSE 长连接被面板全局 2 分钟 WriteTimeout 截断及慢客户端阻塞：建连后清除全局写期限，改为每帧 15s 滚动写期限并在写出 flush 后清除；会话失效时停止重连并触发统一未授权处理。

- 外部订阅更新加固：URL 已被其他订阅占用时返回可读错误而非原始 UNIQUE 约束；URL 变更立即重新同步并声明 fetch/parse/db 阶段，仅改名称/UA 不触发同步；解析失败自动用默认 clash UA 重试一次，最终错误附带 Content-Type、响应体大小与单行截断前缀；修复外部订阅页编辑入口不可见问题。

### Security

- release 构建拒绝以公开已知的默认密码 `lattix-admin` 启动，必须显式设置
  `-admin-pass`/`LATTIX_ADMIN_PASS`（dev 构建与 e2e 不受限）。

- 请求日志对 `/api/sub/{token}/...` 路径脱敏，订阅 token 不再明文落盘。

- 订阅落地页 subURL/linksURL 经 HTML 转义（防 Host 投毒 XSS）。

- 订阅 token 熵由 64 bit 提升到 128 bit。

- isSecure 与订阅 base 仅信任回环反代的 `X-Forwarded-Proto` 声明。

- 面板下载器新增流式大小上限（默认 512 MiB，超限中止并清理部分文件）。

- 安装链路完整性：Release 资产新增仓库原样的 `install-panel.sh` /
  `install-agent.sh` / `latx.sh` / `latx-ag.sh`，sha256 一并纳入
  `checksums.txt`；根 `install.sh` 加载子安装器改为优先取 Release 资产
  （回退 Git tag 原始文件），执行前按该版本 `checksums.txt` 校验 sha256，
  不匹配即中止；旧版本 Release 无脚本条目时打印明显警告后继续。

- 会话签名密钥改为独立随机生成并持久化（设置项 `session_secret`），不再
  派生自管理员密码哈希：**升级到本版本后现有登录会话失效一次**，需重新
  登录；此后改密经轮换该密钥使全部会话失效。

- 登录限流在 per-IP 桶之外增加 per-username 兜底桶，防止伪造
  `X-Forwarded-For` 绕过 per-IP 限流进行密码爆破。

- 面板出向 HTTP 新增 SSRF 拨号防护：外部订阅拉取、CDN 节点目录、告警
  webhook 与订阅模板刷新等生产客户端拒绝向回环/内网/保留地址段拨号
  （e2e 可经 `LATX_ALLOW_PRIVATE_OUTBOUND` 放行）。

- 新增全站安全响应头：`X-Content-Type-Options: nosniff`、
  `X-Frame-Options: DENY`、`Referrer-Policy: strict-origin-when-cross-origin`、
  CSP `frame-ancestors 'none'`。

- 订阅落地页客户端下载对新建任务按订阅 token 限流（每 token 每小时最多
  10 次），超限返回 HTTP 429 与 `Retry-After`；去重命中、票据签发与文件
  下载（含 Range 断点续传）不受限。

- 面板地址为明文 http 公网链路时，服务器创建/凭证轮换响应标记
  `install_insecure: true`，安装命令对话框同步展示明文传输警告（Agent
  控制流量可被窃听或篡改，跨公网部署建议改用 https 反向代理）。

- Agent bootstrap token 改经 `LATTIX_TOKEN` 环境变量注入，不再出现于进程
  命令行参数。

- 服务器测试的 ip.sh 脚本钉定版本，下载与缓存强制 SHA-256 校验。

- 匿名订阅端点（info/clients/status/history 等）内部错误回显收敛为通用
  文案，不再泄露内部错误细节。

- Agent 原子落盘/文件复制在写后补 `chmod`，收紧遗留临时文件权限。

- 前端升级 Vite ≥8.1.7 修复 GHSA-p4f5-76q4-ffq7；CI `bun audit --audit-level high` 对当前无修复版本的 picomatch 构建期通告 GHSA-fc5q-39xc-vjpf 显式忽略并在配置注释中记录原因与移除条件。

## [0.1.15] - 2026-10-26

### 修复

- **面板更新反馈**：将现有全局更新进度组件接回实际使用的 `AppShell`，恢复更新阶段展示、重启后目标版本确认和完成倒计时自动刷新，避免后台已升级而页面仍显示旧版本。
- **更新失败后重试**：关闭失败结果后恢复更新监听，下一次更新仍可展示进度与完成结果。
- **回归测试**：实际挂载页面壳及更新组件，通过现有 requester 模拟远端响应，覆盖进度展示、跨轮询重启、重启断网恢复、旧版本恢复判错和失败后重试。

> v0.1.14 及更早版本的已打开页面尚未加载本次前端修复，首次升级到本版后需手动刷新一次；加载本版后，后续更新会自动展示进度并刷新。

## [0.1.14] - 2026-10-26

### Fixed

- SQLite schema 升级至 v22，修复已有 v21 数据库跳过地区分组新增列迁移，导致用户订阅状态读取失败、手动刷新失败和客户端拉取 503 的问题；升级启动时自动迁移，保留已有配置与快照。
- 用户列表保留并显示订阅状态读取和生成失败的具体原因，新增“查看原因”入口及重试提示；“尚未生成”“生成中”不再误标为订阅异常。
- 节点读取失败记录到订阅生成错误，缺失模板错误包含模板标识，便于从用户页定位原因。
- 新增 v21 旧库升级、快照保留、重启幂等、手动刷新后 Clash 实际下载及异常原因展示回归测试。

## [0.1.13] - 2026-10-26

### Added

- 用户页模板指派新增“开启地区分组”开关，控制各订阅配置自动生成的地区分组和无地区分组。
- 用户列表直接提供“刷新订阅快照”按钮，根据当前用户组、链路组和模板设置重新生成全部格式。
- 收录 Node.js 安全公告影响评估与代码审计文档。

### Fixed

- 订阅有待更新任务时，客户端拉取先完成最新快照发布，避免去抖和后台生成期间继续交付旧文件；并发请求共用发布锁，发布中新增的变更不会遗漏。
- 手动刷新等待全部格式原子发布后才返回成功，失败直接报错并保留上一份快照。
- 链路因关联服务器删除而失效时，自动重新生成关联用户快照；分组与删除操作提前登记进度观察，避免错过完成通知。
- 发布任务保留最新对外地址，重启后也可从订阅请求恢复规则文件地址，避免生成旧域名或 localhost 链接。
- 订阅链路状态按用户当前生效分组分配展示，避免直接分配被分组遮蔽后仍展示旧链路。
- 新增订阅实际内容回归测试，覆盖模板重新指派、手动刷新后的五种格式、地区分组开关和并发生成。

### Compatibility

- 反向链路目前仍使用 legacy reverse，尚未适配 Xray v26.10.21 移除旧配置后的新反向协议。
  发布端到端测试固定 Xray v26.3.27（与安装器回退版本一致），不再跟随上游 `latest` 漂移。

## [0.1.1] - 2026-08-31

### Added

- 新增可切换的 Signal Rack 主题：仪表盘以已有链路为入口，展示所选链路的服务器拓扑。
- 链路列表新增名称、节点与地区搜索、需关注筛选，以及方向键和 Home/End 导航。
- 拓扑新增可见节点范围、前后节点与返回入口控件，适配窄屏横向浏览。

### Changed

- 节点卡片使用实色面板提高辨识度，节点通过 OUT → IN 插线板线缆连接；
  连通信号沿实际线缆运动，故障和待部署状态采用静态标识。
- 新增链路选中框过渡、节点切换提示和真实读数滚动反馈；信号支持暂停，
  动效遵循减少动态效果偏好，并在页面隐藏时停止。
- 修正导航栏账户区的布局溢出，并统一新增主题代码的格式检查。

### Fixed

- TLS 端到端测试等待异步订阅内容就绪，替代固定延迟；完整读取响应后断言，
  避免管道提前关闭导致误报，并在超时时输出诊断。
