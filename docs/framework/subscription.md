# 订阅

> 拆自[框架设计索引](../framework-design.md)，对应原 §9。模板、规则缓存与原子发布契约见[订阅分流与模板](../subscription-routing-design.md)。

`GET /sub/{sub_token}` 按 User-Agent 或 `format` 返回 Mihomo、sing-box、Quantumult X 节点、Quantumult X 完整配置或 base64 分享链接。请求 `Accept` 含 `text/html`（浏览器）时返回订阅落地页。生成、模板缓存、规则制品和原子发布的完整约定见 [订阅分流与模板](../subscription-routing-design.md)。

### 设备专属订阅（事项 26）

- **入口**：`GET /d/{device_token}`（及 `GET /d/{device_token}/rules/{version}/{format}/{name}`）按同样 UA/`format` 语义交付设备专属订阅。`device_token` 是每台设备独立的随机令牌，只授予该设备的订阅内容，不能访问用户主订阅/管理 API，也不同于 Xray 协议凭据；设备配置中的远程规则地址使用 `/d/{device_token}/rules/...`，绝不出现用户主令牌；浏览器打开返回不含主链接/其他设备的最小落地页。
- **设备身份与凭据**：`user_devices` 为每台设备保存稳定公开 ID、随机密钥与专属令牌。凭据按 `HMAC/UUIDv5(secret, scope)` 确定性派生：节点 inbound 用 `node:<nodeID>` 作用域、Xray 统计身份为 `device:<public_id>`；共享入口端点与 hy2 出口共享监听按链路用 `chain:<chainID>` 作用域、统计身份为 `device:<public_id>:<chainID>`（socks/http 链为 `device_<public_id>_<chainID>`）。协议条目 ID 与 Xray email 分离；socks/http 使用协议安全统计身份 `device_<public_id>[_<chain_id>]`（不含冒号，HTTP Basic 可承载）作为 `user`，派生凭据 ID 作为 `pass`，不把凭据口令当公开统计身份；Clash/Singbox/links 客户端字段与服务端 accounts 精确一致（hy2/ss 2022 按协议派生口令）。主订阅仍保持旧认证（socks/http username=password=用户 UUID），不泄漏设备凭据。设备仅继承原账号授权与生命周期（禁用/未生效/到期/配额耗尽/删除/恢复/重置订阅/撤销设备均覆盖节点与共享端点凭据下发、移除与重连自愈）；撤销为软删除（保留归属记账、阻止恢复已撤销身份），并清空设备订阅快照与文件缓存。
- **发布与隔离**：设备专属订阅有独立快照表与发布指针（`device_subscription_snapshots` 等，内容寻址 blob 共享、引用独立），随用户快照在同一发布锁下原子更新，按设备独立缓存/ETag/304/gzip。仅包含已识别设备可用的受管节点/链（重写凭据）与外部订阅节点；凭据派生不创建伪用户，流量仍按原账户、链路与倍率归账一次（`device:*` 身份在流量快照中解析回原用户，撤销后残留连接仍记账但不计入在线设备）。
- **旧 Agent 与覆盖范围**：Agent 通过握手能力头声明 `device_credentials_v1` 后才接收设备凭据（`node.apply.clients` / `user.add.clients` / `user.remove.clients`）；未声明的旧 Agent 不下发设备字段、旧用户凭据与旧订阅继续工作，设备专属订阅跳过该服务器的节点并记录 warning；降级重连时队列中残留的设备/权威同步命令显式取消或剥离为旧 UUID 命令并记录命令错误，不向旧 Agent 发送设备字段或 `sync.chunk`；外部订阅节点与不支持设备凭据的连接在在线明细中如实标注为未识别/覆盖限制，不按 IP/UA/下载/心跳推断设备。

### 客户端握手、UA 与深链（桌面端）

- **握手入口**：`POST /api/client/handshake`（优先 `Authorization: Bearer <sub_token>`，缺失时回退 JSON body `token`）与 `POST /api/sub/{token}/handshake`（路径令牌便捷入口，路径令牌优先于 body）。请求体字段均可选：`client_name` / `client_version` / `platform` / `arch` / `device_name` / `token`；空 body 视为空对象，未知字段忽略，上限 16 KiB（超限 413，非法/尾随 JSON 或类型不匹配 400）；缺少令牌返回 401 + `WWW-Authenticate: Bearer`，无效令牌返回 404 且不回显令牌。响应为 JSON：`protocol_version`（当前 1）、`panel`（`name` / `public_url` / `instance_id` / `min_client_version`）、`auth`（`mode=sub_token`、`token_valid`、`status` / `blocked_reason`）、`user`（名称、标题、公告、合并后的上下行与总额、`expires_at` / `effective_at`、节点数、更新间隔）、`endpoints`（订阅及 info/status/visibility/template-config/publication-jobs/history 地址）与 `capabilities`。`auth.status` 按 disabled / expired / quota_exhausted / not_effective / active 判定；`min_client_version` 当前为 `0.0.1`，客户端版本仅作上报、不强制拦截。
- **能力协商**：`capabilities` 固定返回 `etag_304`、`link_status`、`visibility`、`template_config`、`traffic_history`、`custom_ua_lattixd`、`custom_ua_lattixad`、`custom_ua_lattixrelay`；客户端应忽略不认识的额外能力。
- **UA 识别**：未指定 `format` 时，User-Agent 含 `lattixd`（覆盖 `lattixd-admin`）、`lattixad` 或 `lattixrelay`（均大小写不敏感）按 `clash` 格式交付。
- **客户端导入与深链**：`GET /api/sub/{token}/clients` 最前返回 `lattixd`（macos / windows / linux / android，深链 `lattixd://connect?url=<encoded subscription>&name=<encoded name>`）与 `LattixRelay`（macos / windows / linux，深链 `lattixrelay://connect?...`），`format` 均为 `clash`，无下载包变体；订阅落地页平台标签同步支持 Linux。

- 目标客户端：Mihomo 内核系、sing-box 和 Quantumult X。原版 Clash 不支持 VLESS+Reality，不在目标范围。
- 内容：Lattix 节点、用户凭据和链路端点填入用户选择的分流策略；共享 Endpoint 的连接地址取链**入口跳**所选公网地址引用（`chain_hops.address`，空 = 跟随服务器默认地址；消费时 `ResolveServerAddress` 实时解析、引用失效回退默认，§9），端口取入口，凭据取该链 assignment 的 `access_uuid`，地区归属取出口。Mihomo、sing-box 与 Quantumult X 使用各自结构化渲染器，不做订阅格式互转；独立节点仍使用 `users.uuid`。
- 链路命名在创建时解析并固化；服务器资料或自动端口后续变化不自动重命名。默认模板：
  直连 `{{COUNTRY_FLAG}}{{LOCATION}}-Direct`，中转 `{{EXIT.COUNTRY_FLAG}}-Out`。
- 全局变量 `ID/NAME/COUNTRY/COUNTRY_CODE/COUNTRY_FLAG/LOCATION/ADDRESS/TAG[n]` 取客户端实际连接的服务器：
  直连为唯一服务器，中转为入口；另有 `PROTOCOL/PORT/HOPS`。`PORT` 选择自动端口时解析为 `auto`。
  `PANEL_SHORT` 解析为面板缩写（设置页 `panel_short`，默认 `Lattix`），与服务器拓扑无关。
- 拓扑对象 `ENTRY/EXIT/HOP[n]` 代表服务器，支持属性
  `.ID/.NAME/.COUNTRY/.COUNTRY_CODE/.COUNTRY_FLAG/.LOCATION/.ADDRESS/.TAG[n]`；
  `HOP[0] == ENTRY`，`HOP[最后] == EXIT`，数组索引从 0 开始。直连中三者均指唯一服务器。
- 前端输入 `{{` 后提供光标感知的变量补全；前端即时预览，后端执行同一套最终校验。
  未知变量/属性、非法或越界索引、缺失服务器资料、空结果和超长结果均拒绝创建并定位变量。
  名称中使用自动 `PORT` 时仅提示其会解析为 `auto`，不阻止创建。
- **（链路场景，见[代理链与 NAT](chain-nat.md)）**：引入链后，proxies 条目的 `server`/端口取链**入口**的 address 与 public_port（非 1:1 映射时），public-key/short-id/UUID 取链**出口**；命名中的别名与端口取入口。链 degraded 不剔除入口条目，靠客户端测速规避。
- **跳过原因可见**：发布时收集可见链路未纳入订阅的原因（已发布条目构造失败），持久化在订阅快照 `warnings`（schema v10 新增列），经预览与"重新生成"API 返回，前端以"部分条目未纳入本次订阅"提示，不再静默丢弃。
- **mihomo 开箱即用**：`clash` 格式内置 fake-ip DNS（`enhanced-mode: fake-ip`、198.18.0.1/16、本地域名 filter 与默认/DoH nameserver；节点域名经 `proxy-server-nameserver` 用国内可达解析器直查，不设境外回退，避免节点测速超时）；策略含 GEOSITE/GEOIP 规则时另输出 `geodata-mode` + `geo-auto-update` 与 `geox-url`（MetaCubeX/meta-rules-dat），规则在客户端直接生效。
- **响应头与条件请求**：`/sub/{token}` 的所有文件格式返回 `subscription-userinfo`，包含 upload、download 以及可选 total、expire、reset_day、plan_name、app_url；同时返回 `profile-update-interval`、`ETag`、`Last-Modified` 与 `X-Lattix-Subscription-Revision`。`If-None-Match` 命中返回 304 空响应体；超过 2 KiB 的可压缩文本/JSON 响应在 `Accept-Encoding: gzip` 时压缩并改用弱 ETag（304 返回同一弱标识）。
- **用户有效期**：创建或更新用户可带 `expires_at`；过去时间返回 `HTTP 200 + INVALID_ARGUMENT`。`POST /api/user/update` 可修改或清除（null = 长期；省略字段保持不变）。列表 DTO 带 `expires_at`/`expired`/`disabled`。backend sweeper（1 分钟周期，`LATTIX_EXPIRY_SWEEP_INTERVAL` 可覆盖）：`expires_at` 已过且 `expired=0` → 置 1 → 对其已分配节点所在服务器扇出 `user.remove`（显式 nodes 载荷；已 disabled 的用户只补记标记不重复扇出）；管理员延长/清除有效期（expired 1→0）→ 扇出 `user.add` 恢复（disabled 用户除外，见[用户与分组](users-and-groups.md)有效停权态）。过期用户订阅内容请求返回 403（见下方订阅更新拦截），浏览器状态页与 info API 仍可见；`node.apply` 的 `NodeUserUUIDs` 不下发 expired/disabled/quota_exhausted 或未生效用户。
- **用户生命周期（试用/生效时刻/流量配额）**：`users` 另有 `effective_at`
  （NULL=创建即生效）、`started_at`、`is_trial` 与 `quota_exhausted`。生命周期扫描
  （同一 `user.expiry` 任务）按序处理四段：
  ① **试用到期删除**——`is_trial=1` 且 `expires_at <= now`（含旧版本已置 expired=1
  的存量行）：删除前重读用户避免与管理员延长有效期并发误删，随后扇出 remove_user、
  reconcile 共享端点凭据，并删除用户记录与订阅快照（`DeleteUser` 级联），写操作
  日志 `user.trial_expired_deleted`；② **激活**——`effective_at` 已越过后且 `started_at`
  为空：置位标记（幂等去重），未停权者扇出 `user.add` 并重发布订阅（已
  disabled/expired/quota_exhausted/同轮将到期者只补标记）；③ **普通用户到期停权**——
  置 expired 并按既有逻辑扇出 remove_user；④ **流量配额**——所有设置 `traffic_limit>0`
  的用户（试用与普通一致）当期用量（`traffic` 表 node_id=0 行，与订阅 userinfo 同口径）
  达到配额 → 置 `quota_exhausted=1` 停权（与 `expired` 正交：周期重置后可区分停权原因），
  扇出 remove_user + 重发布，与到期同一停权路径；**流量用尽只停用，不删除账号**。
  **未生效、到期与配额停权均为有效停权态**（见[用户与分组](users-and-groups.md)）：`NodeUserUUIDs`、共享端点用户查询
  （`CatalogEndpointAssignments` / `CatalogServiceEndpointUsers`）按
  `effective_at`/`quota_exhausted` 过滤——面板离线跨过边界后由 apply 全量下发自愈。
  **订阅更新拦截**：`/sub/{token}` 对已到期（含 `expires_at` 刚越过来不及等 sweeper，
  无状态判定，精确到秒）、配额停权或未生效用户拒绝内容（403 `subscription expired` /
  `subscription quota exhausted` / `subscription not yet effective`），客户端无法再经
  旧链接更新；浏览器状态页与 `/api/sub/{token}/info`（含 `effective_at`/`not_effective`/
  `quota_exhausted`）保持可见。client-download 端点同样拒绝。**创建用户**支持试用参数：
  `is_trial`、`effective_at`（RFC3339，省略=立即；过去时刻视作立即）、`duration_days`
  （与 `expires_at` 二选一，自生效时刻起算天数×24h）。`is_trial=true` 时**必须**用 `duration_days` 或 `expires_at`
  指定有效期（否则 INVALID_ARGUMENT），到期由生命周期扫描自动删除；未生效用户创建时
  的节点/链分配照常入库但不扇出。
  **配额恢复两条路**：① **周期自动恢复**——`traffic.reset` 任务按各用户
  `traffic_reset_day` 边界归档清零当期流量，配额停权随之解除并扇出 `user.add` 恢复
  （多重停权仅解除配额侧，到期/停用仍需管理员处理）；② **手动重置**——
  `POST /api/user/reset-traffic`（用户列表「流量重置」入口，确认弹窗）：归档清零当期
  用量（`traffic_history` 留痕），配额停权立即解除并恢复；未停权用户仅清零用量并重发布
  （userinfo 头更新）。
  **重新生效**：普通用户延长/清除有效期复位 `expired`（既有逻辑）；用户列表对到期
  普通用户提供「重新激活」入口——弹窗重设流量（默认沿用原配额）与有效期，走
  `/api/user/sub-settings` 触发恢复，订阅链接不变、客户端无感续用；普通用户仅复位
  `expired`、配额停权独立恢复。试用用户到期即删除、无法重新激活，如需续期必须在到期前
  于订阅设置延长有效期（扫描删除前被续期时仍归档清零当期流量并解除配额停权，即全新
  试用期，`ArchiveUserTraffic`）。生效时刻可在订阅设置中编辑（`effective_at` 省略=不变/
  null=立即），推迟即转未生效态并扇出摘除。
- 分享链接集合通过 `GET /sub/{token}?format=links` 交付用户可见条目。
- **落地页客户端下载**：面板代取 GitHub Release 客户端安装包并校验发布方 SHA-256
  （缓存 72 小时、流式上限 512 MiB，校验失败即失败并删件）；落地页经
  `/api/sub/{token}/client-download/{start,status,ticket,file}` 四端点获取 3 小时
  会话票据直链，交给浏览器原生下载（`http.ServeFile` 天然支持 Range 断点续传）。
  票据与订阅 token、任务双向绑定，过期或跨订阅使用返回 403；状态端点回显校验值
  与来源供用户独立核验。新建下载任务按订阅 token 滑动窗口限流（每 token 10 次/小时，
  超限 429 + Retry-After；去重命中、票据签发与 Range 续传不计数，见[安全](security.md)）。
- **外部订阅（导入 + 用户关联）**：管理页导入第三方订阅 URL，节点与订阅信息独立落库
  （`external_chains` / `external_subscriptions`，不进入 `chains` 状态机与流量统计），
  用户以「一个外部订阅」为单位引入订阅输出。详见下方小节。

## 外部订阅导入与用户关联

- **导入**：支持三种格式（base64 分享链接、Clash/mihomo YAML `proxies:`、v2rayN 自定义
  base64 JSON 条目）与 12 种协议（vless/vmess/ss/ssr/trojan/hysteria2/tuic/wireguard/
  anytls/snell/socks/http），统一解析为标准化 JSON 存入 `external_chains`
  （`config_sha256` 去重）；订阅记录 `external_subscriptions` 保存
  `subscription-userinfo` 流量（upload/download/total/expire，浮点取整、expire=0 忽略）、
  节点数、识别到的格式与最近同步状态。
- **拉取安全**：URL 仅允许 https，拒绝 localhost / 内网 / CGNAT（100.64/10）/
  TEST-NET 等保留段地址（防 SSRF）；每订阅可配自定义 UA（默认 clash-meta/2.4.0，
  未拿到流量头时自动以 clash UA 重试一次）与跳过证书校验开关；30s 超时、2 MiB 上限。
- **同步**：创建即同步、手动按钮与定时任务三入口；每订阅可配自动同步开关与更新间隔
  （`UpdateIntervalHours`，最小 1 小时、默认 24 小时），调度任务
  `external_subscriptions.sync` 每 15 分钟扫描到期订阅；重同步为事务内全量替换节点
  （事务内校验订阅仍存在，防删除竞态）；失败保留记录并写 `last_error`，可重试。
  同步成功后自动重发布用户订阅快照。前端外部订阅页提供列表、增删改、同步与节点查看。
- **用户关联**：`user_external_subscriptions` 表（user × subscription + 模式），三模式：
  **叠加（stack）** total/used 都并入面板池、**并入（merge）** 仅 used 并入（total 不变）、
  **附加（nodes）** 仅引入节点（流量单独展示）；`total=0` 视为额度未知不参与合并。
  合并为读取时实时计算（`extsub.MergeUserTraffic`，纯函数），不物化缓存表；
  `subscription-userinfo` 头与 `/api/sub/{token}/info` 均按合并值发出（头不封底，
  仅前端剩余显示 0 封底；`reset_day` 不合并）。
- **渲染**：订阅快照管线扩展 `proxyItem.external`，为外部节点走独立构建器
  （mihomo YAML / sing-box JSON / Quantumult X / base64 分享链接，与解析器互逆）；
  客户端格式无法表达的协议跳过并记入快照 warning。外部订阅同步成功后自动重发布
  用户订阅快照（通过异步重生成队列）。

## 生成规模、缓存与按需预览

- **共享目录快照**：每次发布批次只加载一次只读 `SubscriptionCatalog`（固定数量批量 SQL，与用户数无关），包含已发布节点、服务器、链/修订、共享端点、外部订阅/节点、模板/规则、默认配置与面板缩写等目录数据；批次内并发 worker 共享该快照，用户行、profile、分配与隐藏名单按用户查询。目录变更通过 `catalogEpoch` 使旧快照失效，`source_sha256` 计算与 `allowSkip` 判定必须使用不落后于最新 epoch 的目录。
- **内容寻址存储（schema v41）**：`subscription_content_blobs` 以 SHA-256 为主键保存文件内容，`subscription_files` / `subscription_rule_files` 以 `content_sha256` 引用 blob（旧的内联 `content` 行继续可读），相同内容在库中只保留一份。每个用户只保留最近两条快照；发布事务在删除旧快照/旧内联 `-pre` 行后回收不再被任何快照文件、规则文件或规则缓存引用的 blob，另有孤儿 blob 安全清理入口。
- **规则制品缓存**：规则按 `(source_sha256, render_version, format)` 缓存编译产物（`subscription_rule_artifact_cache` 指向内容 blob）；内存层使用有界 LRU（条目与字节预算）并带 generation 校验，数据库层作为冷启动回退；同一规则输入的并发编译通过 singleflight 合并，leader panic 转为错误，避免批量发布重复编译大规则集。`render_version` 在规则渲染语义变化时递增，旧版本产物不复用。
- **发布读路径缓存**：已发布订阅文件使用每用户 generation 校验的有界内存 LRU（条目与字节上限）；读穿开始后若发生发布失效，不允许把旧快照/旧 ETag 写回缓存。ETag 由文件内容 SHA-256 计算；规则制品响应同样带 ETag/Last-Modified。
- **重生成并发控制**：后台重生成使用有界 4-worker 队列，按用户分桶的发布锁保证同一用户串行、不同用户并行；以 `source_sha256` 跳过内容未变的用户（有待处理/强制任务时不得跳过）。手动/强制重生成与 `regenerate-all` 通过显式 pending force 标记覆盖跳过逻辑。
- **按需 `-pre` 预览**：新版发布不再落盘 `<format>-pre` 中间态文件；已存在的历史 `-pre` 行仍优先返回。当前快照没有 `-pre` 行时，从共享目录快照与规则缓存按需实时渲染（复用快照保存的 `base_url`，返回原 revision、生成时间与 warnings），内容与改动前的落盘产物一致，同样支持 ETag/304。`GET /api/user/subscription-preview?stage=pre` 与订阅端点 `?format=<base>-pre` 调试路径共用该渲染器；公共读取仍受订阅 token 保护。

## 链路可见性与发布任务

订阅页在「模板配置」前提供「链路可见性」。打开页面可读取目录、隐藏名单和近期任务。
`POST /api/sub/{token}/visibility` 接收 `hidden_ids` 并返回 HTTP 202 与任务 ID。
模板保存和恢复默认在带 `Prefer: respond-async` 时使用相同的任务响应。
`GET /api/sub/{token}/publication-jobs` 返回该 token 对应用户的排队、处理和完成状态。
面板的可见性管理复用同一份名单和同一条队列。
