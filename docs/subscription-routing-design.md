# 订阅分流与模板

本文描述 Lattix 的订阅策略、模板缓存、用户快照和公开读取协议。Lattix 不接收或转换外部节点订阅，也不实现 subconverter。模板只提供分组和分流策略，节点、用户凭据与链路端点始终来自 Lattix 自己的数据库和已发布链 revision。

## 1. 管理流程

1. 创建或编辑用户时，在“订阅设置”选择建议规则或自定义模板。
2. 建议规则可选 Minimal、Balanced、Comprehensive，并可继续勾选具体分类（按局域网/广告/网络检测/AI/油管/加密货币/媒体/Steam 下载直连/游戏/谷歌/微软/苹果/国内直连/非中国兜底的优先级编排，IP 类规则统一附带 `no-resolve` 防止 DNS 泄漏）。Balanced 是默认值。
3. 自定义模板选择一份 Lattix 中立 YAML 或 ACL4SSR INI，或直接选用内置只读模板 `Perfect-Rules 完美分流` / `Perfect-Rules 精简版`。Mihomo、sing-box、Quantumult X 原生模板可作为单客户端覆盖。订阅页选择自定义模板时同样展示「生效分组」，列出模板中被规则引用的分流组供用户勾选（final 组不可停用）；保存后发布时裁剪未勾选的分组定义、规则与远程规则，并清理组选项中的悬空引用；旧配置未保存分组选择时按全部启用兼容。
4. 保存设置后一次生成所有格式，写入不可变 snapshot，再原子切换该用户的 published 指针。
5. 用户访问订阅地址时只读取 published snapshot，不执行模板下载、规则下载或配置编译。

发布时收集已分配但未纳入订阅的链的原因（未发布有效修订 / 条目构造失败），随快照持久化
（`subscription_snapshots.warnings`，schema v10）。预览与"重新生成"API 返回 warnings，
用户页以"部分条目未纳入本次订阅"提示，不再静默丢弃已分配条目。

用户页“结果预览”读取的也是 published snapshot。模板页“模板预览”显示未填充的缓存原文。

### 模板配置的四级优先级

模板配置分四级，生效优先级为 **强制级 > 用户级 > 面板级 > 默认级**：

- **强制级**：管理员配置时勾选「强制覆盖」（批量指派 / 用户订阅设置表单）——覆盖用户的一切设置
  （指派槽位 + `assign_forced_*` 标记）；
- **用户级**：用户在订阅页 `/sub/{token}` 的「模板配置」卡自选并保存（`user_configured` 标记，
  schema v28）。**面板侧只读**：清除与修改只发生在订阅页（含「恢复默认」清除动作），
  管理员的任何面板侧保存都不触碰用户级；
- **面板级**：管理员不勾选覆盖的配置（批量指派不勾选 / 用户订阅设置表单不勾选）——写入指派槽位
  （非强制），用户级缺席时生效；
- **默认级**：全局初始默认值，模板指派页「默认级配置」卡维护（建议规则分组或中立模板二选一，
  含地区分组开关）。仅当面板未为该用户配置模板、用户也未自选时生效（地区分组开关随默认级
  一并生效）；未配置默认级时回落内置均衡规则。

主策略槽位按上述顺序逐级取值；客户端原生模板槽位保持兜底语义（用户未选「跟随主策略」时，
非强制指派仍生效）。用户订阅设置表单中建议规则分组留空（或模板模式不选模板）= 清除该级
主策略配置。删除被默认级引用的模板会被拒绝。

## 2. 公开订阅协议

统一地址是 `GET /sub/{token}`；每台设备的专属订阅使用 `GET /d/{device_token}`（令牌按设备独立、内容按设备凭据渲染且与用户订阅缓存/ETag 隔离，仅支持订阅读取与 `/d/{device_token}/rules/...` 规则制品，详见[订阅](framework/subscription.md#设备专属订阅事项-26)）：

| `format` | 内容 |
| --- | --- |
| `clash` | Mihomo YAML 完整配置 |
| `singbox` | sing-box JSON 完整配置 |
| `quanx` | Quantumult X 节点列表，保持原有 node-only 行为 |
| `quanx-config` | Quantumult X 完整分流配置 |
| `links` | Base64 分享链接集合 |

内容来源为受控链路节点与用户关联的外部订阅节点两类：外部节点经独立构建器输出
（mihomo YAML / sing-box JSON / Quantumult X / 分享链接，与解析器互逆），客户端格式
无法表达的协议跳过并记入快照 warning；详见 [框架设计·订阅](framework/subscription.md)。

`clash` 输出为开箱即用配置：内置 fake-ip DNS（`enhanced-mode: fake-ip`、198.18.0.1/16、本地域名
fake-ip-filter，默认/DoH nameserver；节点域名经 `proxy-server-nameserver` 用国内可达解析器直查，
不设境外回退，避免节点测速超时）；策略包含 GEOSITE/GEOIP 规则时另输出 `geodata-mode` +
`geo-auto-update` 与 `geox-url`（MetaCubeX/meta-rules-dat），保证规则在客户端直接生效。

未传 `format` 时按 User-Agent 识别 Mihomo、sing-box、Quantumult X 或分享链接客户端；`lattixd`、`lattixad`、`lattixd-admin` 与 `LattixRelay`（大小写不敏感）归入 `clash`。浏览器请求包含 `Accept: text/html` 时返回订阅落地页。桌面端客户端握手、能力协商与导入深链见 [框架设计·订阅](framework/subscription.md)。

远程规则不会直接指向 GitHub。配置引用：

```text
GET /sub/{token}/rules/{source_sha256}/{mihomo|singbox|quanx}/{rule_name}
```

规则地址同时受订阅 token 保护，并按源内容 SHA-256 固定版本。响应包含 ETag、Last-Modified 和 `X-Lattix-Subscription-Revision`，支持 `If-None-Match` → 304 与 gzip（弱 ETag）。

订阅页模板配置（仅凭 token 鉴权）：

```text
GET  /api/sub/{token}/template-config        用户级/生效配置、各级摘要（effective_source 标注当前生效级别）
POST /api/sub/{token}/template-config        保存用户级模板配置（含地区分组开关）并立即重生成订阅快照
POST /api/sub/{token}/template-config/reset  清除用户级配置（回落面板级 → 默认级）并立即重生成
```

面板侧默认级配置（管理员鉴权）：

```text
GET  /api/subscription/template/default      读取默认级配置
POST /api/subscription/template/default      保存默认级配置（含地区分组开关）并全量重发订阅快照
```

批量指派可带 `copy_to_user`（仅勾选覆盖时生效）：清空原用户自选，把指派内容写入用户级，
解除强制后用户仍沿用同一配置。

POST 只写用户级槽位：面板侧各级配置不受影响；错误返回 `{"error": "..."}`。强制级生效期间
页面显示锁定提示，用户配置仍可保存（待解除强制后即生效）。

订阅页模板配置卡的表单初值规则：主策略槽位（规则来源 / 预设 / 生效分组 / 中立模板）与
「开启地区分组」开关按**实际生效值**回显——用户级配置缺席（`user_configured=false`）时
回落面板级 → 默认级，保证页面展示与订阅文件一致；客户端原生模板槽位保持用户级原值
（空 = 「跟随主策略」，管理员指派由提示行/禁用态说明），避免把管理员默认固化成用户级。
此时订阅文件中实际使用的是管理员指派/强制指派的原生模板，页面显示「跟随主策略」，
二者语义等价。

「恢复默认」清除用户级主策略与客户端原生模板槽位，并把地区分组开关重置为内置默认
（开启）；默认级配置的开关仍由生效解析（`EffectiveProfile`）覆盖，不固化进共享列。
`disable_region_groups` 列由管理员指派与用户共用，reset 无法区分写入来源：存在面板级/
强制级指派时该列保留当前值不做回落；按钮在非强制状态下始终可见，无用户级配置时用于
把表单重置回当前生效配置。

## 3. 快照生命周期

下列动作重新生成受影响用户的订阅：

- 创建用户、修改订阅设置、修改节点分配；
- 用户在订阅页保存模板配置、管理员指派/取消指派/取消强制覆盖；
- 用户到期、恢复、停用或启用；
- 管理员手动重新生成；
- 修改模板或建议规则指派；
- 已分配节点收到生效 ACK，或节点/链被删除；
- 链 revision 正式发布；
- 链路因关联服务器删除而失效；
- 服务器别名、地址、标签、国家或位置变化。

节点遥测、延迟、流量变化和模板刷新不触发重新生成。后台队列按用户去重并合并短时间内的重复事件。

待更新任务保留版本与发布地址，后台取走批次后仍视为待更新。客户端在此期间请求订阅，会与后台共用用户发布锁，先完成当前版本再返回文件；发布中新增的变更继续生成，避免覆盖或遗漏。生成失败返回 503，可稍后重试。

用户页的“刷新订阅快照”按当前模板和地区分组设置重新编译全部格式。该操作等待原子发布完成才返回成功，失败直接报错并保留上一份已发布快照。

模板指派中的“开启地区分组”默认开启，关闭后不自动追加地区分组或无地区分组，节点和来源分组保留。该设置作用于用户的各配置格式，用户修改自选规则时保留管理员已保存的设置；模板手写分组仍按模板内容输出。

地区分组设置的数据库列由 schema v22 在启动时自动迁移，已有 v21 数据库也会补列，无需手工迁移。用户页区分“尚未生成”“生成中”和“订阅异常”，异常可展开查看具体原因；状态读取失败同样返回明确错误，不再以空状态掩盖。

每个 snapshot 同时保存 `clash`、`singbox`、`quanx`、`quanx-config`、`links` 和引用的客户端原生规则制品。任何文件生成或数据库写入失败时，事务回滚，published 指针仍指向上一 revision。停用或到期用户会发布节点为空的新 snapshot。

发布批次共享一次加载的只读目录快照（`catalogEpoch` 失效），快照文件与规则文件在新版以内容寻址 blob 存储（`subscription_content_blobs`，按 SHA-256 去重；旧内联行保持可读），每个用户保留最近两条快照并在事务内回收无引用 blob；规则制品按 `(source_sha256, render_version, format)` 缓存（内存 LRU + 数据库 + singleflight）。后台重生成使用有界 4-worker 队列和按用户分桶发布锁，内容未变的用户按 `source_sha256` 跳过（有待处理/强制任务除外）。读取路径对已发布文件使用带 generation 的有界 LRU，支持 ETag/304 与 gzip。完整契约见[框架设计·订阅](framework/subscription.md#生成规模缓存与按需预览)。

## 4. 模板来源与刷新

模板类型：

- `portable`：Lattix 中立策略 YAML；
- `acl4ssr`：ACL4SSR INI 的分流子集；
- `mihomo`：Mihomo 原生 YAML；
- `singbox`：sing-box 原生 JSON；
- `quanx`：Quantumult X 原生配置。

社区模板只接受公开 GitHub 具体文件的 HTTPS URL。`github.com/.../blob/...` 会规范化到 `raw.githubusercontent.com`。Aethersailor 模板中的 jsDelivr GitHub 镜像只用于识别作者仓库路径，实际抓取会改写到同一作者仓库的 raw GitHub 文本文件；`.mrs` 会选择作者仓库内对应的 `.yaml` 源文件，Lattix 不解析二进制规则。

新增或编辑 GitHub 模板时会立即下载并校验模板及所有引用规则，成功后才在一个事务中保存完整缓存；任一步失败都不会留下半成品或覆盖上一份可用缓存。启动时执行一次刷新，之后每 6 小时巡检，也可在面板手动刷新。后续刷新遵循相同的原子替换规则，失败只记录 `last_error`，继续使用上一份完整缓存。刷新模板缓存绝不修改已发布用户 snapshot。

内置规则模板（`origin = builtin`，如 `Perfect-Rules 完美分流`、`Perfect-Rules 精简版`）正文随面板代码内嵌并写入数据库，无需从 GitHub 下载即可立即指派生效；启动初始化时随版本更新同步。内置和社区来源模板只读。编辑前需克隆为本地模板。

## 5. 中立 YAML

```yaml
name: Example
groups:
  - name: Proxy
    type: select
    options: [__LATTIX_REGIONS__, __LATTIX_ALL__, DIRECT]
rules:
  - kind: DOMAIN-SUFFIX
    value: example.com
    outbound: Proxy
remote_rules:
  - name: example
    url: https://raw.githubusercontent.com/owner/repo/main/example.list
    behavior: classical
    outbound: Proxy
final: Proxy
```

分组类型支持 `select`、`url-test`、`fallback`、`load-balance`。规则必须引用已声明分组或 `DIRECT`、`REJECT`。远程规则名称只能包含字母、数字、点、下划线和连字符。

## 6. 原生模板占位符

Mihomo `proxy-groups[].proxies` 和 sing-box selector `outbounds` 支持：

- `__LATTIX_ALL__`：全部可用节点；
- `__LATTIX_REGIONS__`：动态叶子分组（来源分组 + 地区分组 + 无地区分组）；
- `__LATTIX_REGION_XX__`：ISO 3166-1 alpha-2 国家对应的节点，例如 `__LATTIX_REGION_US__`；
- `__LATTIX_REGION_NONE__`：无地区标识节点（「🌐 无地区」分组内部使用，模板亦可手写）。

上述选项级占位符在中间态保持原样，直到最终渲染（交付）阶段才展开为真实节点/分组名。

发布时另按节点来源自动生成分组（无节点的来源不生成，与既有组重名时跳过）：「<面板缩写> 分组」包含全部面板管理链路节点（面板缩写取设置 `panel_short`，默认 `Lattix`），每个外部订阅一组（组名 = 订阅名）包含其解析节点；外部订阅节点的地区归属由节点名称推断（旗帜 emoji 优先，其次地区关键词），无法推断的节点收进「🌐 无地区」分组。来源分组、地区分组与无地区分组合称叶子分组（只含节点、不引用其他组），三者同级，随 `__LATTIX_REGIONS__` 一同展开、一同剔除。

可达性增强：模板定义的分流组（地区组除外）在保留原有选项的基础上补充 DIRECT/REJECT 兜底并追加全部节点与「自动选择」「节点选择」（final）引用，使任何分流组既可指定固定节点也可回落自动选择、直连或拒绝；「自动选择」自身不补 DIRECT/REJECT（纯节点测速组，兜底出站会污染延迟测试结果），但会追加「节点选择」引用，使客户端可把自动选择手动固定到节点选择、进而强制全部分流走统一节点。节点池组（选项含 `__LATTIX_ALL__`，如自动选择/故障转移）与 final 组的选项仅保留节点与叶子分组（及 DIRECT/REJECT），剔除其他组引用——它们因此永不反向引用分流组；final 组同样被剔除组引用，故自动选择对 final 的引用不会成环，发布前另有引用环检测兜底。

Quantumult X 原生模板必须包含 `__LATTIX_SERVERS__`，发布时替换为 `[server_local]` 节点内容。Mihomo 的 `proxies` 和 sing-box 的节点 outbounds 始终由 Lattix 结构化注入，不使用字符串拼接。

链节点归属出口服务器国家，连接地址和端口仍取链入口。共享 Endpoint 链使用对应 assignment 的 `access_uuid`，独立节点继续使用用户 `uuid`。

## 6.1 预编译中间态

引入中间态的目的：保证**同类节点在订阅文件生成过程中始终作为整体处理**——面板管理链路节点、各外部订阅节点在处理管线中分别以整体占位符出现，分组/展开/剪枝等所有环节只见到「这一类节点」而非逐条节点载荷，直到最后的渲染（交付）阶段才把占位符替换回真实的节点属性与目标格式。这样节点与分组可以同级或整体地参与处理，个别节点的新增、失效或属性变化不会影响处理逻辑。

订阅文件生成分三层：先在**中立策略层**完成全部逻辑处理（分组生成/增强/剥离/剪枝/环检测——这些环节只操作名字，不需要节点载荷；选项级占位符 `__LATTIX_ALL__`/`__LATTIX_REGIONS__`/`__LATTIX_REGION_XX__`/`__LATTIX_REGION_NONE__` 在这一层同样不展开，剪枝与环检测按占位符的解析结果判定存活性，解析为空的占位符留待最终渲染时自然消失；来源分组在这一层保持具体节点名，否则剪枝会把无选项的占位符组误判为死组），再构建**格式中间态**（节点区与来源分组区以占位符标出位置，组选项中的选项级占位符原样保留，载荷随结构在构建期捕获），最终交付前解压为真实条目并把选项级占位符展开为真实节点/分组名（clash 为含 name/type/server/port 的完整 proxy map，sing-box 为 outbound 对象，QuanX 为 server 行 / policy 行，links 为分享链接）。条目级占位符：

- `__LATTIX-NODES__`：面板管理链路节点条目；
- `__OUTTER-SUBS-NODES__`：外部订阅节点条目（用户分配到的全部外部订阅节点）；
- `__LATTIX-GROUP__`：「<面板缩写> 分组」条目；
- `__OUTER-SUBS-GROUP__`：外部订阅分组条目，解压为每组一个（3 条外部订阅即 3 个分组）。

原生模板作者可手写上述占位符控制注入位置（例如让外部订阅节点排在面板节点之前）；未写时按默认规则注入，行为与此前一致。空来源（无面板节点/无外部订阅）的占位符条目在解压时删除，不产出空分组。交付内容不允许残留占位符，残留即发布失败。

预编译中间态不再随每次发布落盘：新版按需由共享目录快照与规则缓存实时渲染（历史快照中的 `<format>-pre` 行仍优先返回），复用快照保存的 `base_url` 并保持原 revision、生成时间与 warnings；面板用户订阅预览对话框可切换「正式交付 / 预编译中间态」查看（`GET /api/user/subscription-preview` 加 `stage=pre`），订阅端点 `?format=<base>-pre` 调试路径共用同一渲染器，ETag/304 语义与正式文件一致。

## 7. ACL4SSR 支持范围

支持 `[custom]` 中影响路由的：

- `custom_proxy_group`；
- `ruleset` 的 `[]FINAL`、`[]GEOSITE,<name>`、`[]GEOIP,<name>`；
- GitHub 文本规则 URL；
- Aethersailor 使用的 `clash-domain:`、`clash-classic:`、`clash-ipcidr:` GitHub 文件前缀；
- `rules/<owner-or-repo>/...` 相对路径，仅解析到模板自身的 GitHub 仓库与同一 ref；
- `enable_rule_generator` 与 `overwrite_original_rules`，二者在 Lattix 中无需额外动作。

普通 subconverter 输入、重命名和订阅合并参数不会影响 Lattix 路由，因而忽略。未知且名称包含 `rule` 或 `proxy_group` 的指令会带原始行号拒绝，防止静默漏掉路由语义。

规则制品与中立内联规则支持 DOMAIN、DOMAIN-SUFFIX、DOMAIN-KEYWORD、DOMAIN-REGEX、IP-CIDR、IP-CIDR6、SRC-IP-CIDR、GEOIP、GEOSITE、PROCESS-NAME、PROCESS-NAME-WILDCARD、PROCESS-PATH、USER-AGENT、URL-REGEX、DST-PORT、SRC-PORT 和 IP-ASN。sing-box 没有等价的 URL 层正则，`URL-REGEX` 会降级为 `domain_regex`，`PROCESS-NAME-WILDCARD` 转为大小写不敏感 `process_path_regex`；Quantumult X 不支持进程类规则，输出时自动跳过。

## 8. 安全限制

- 模板和规则下载使用项目统一 `requester`，限制响应体大小和请求超时；
- 不接受 HTTP、任意站点 URL、目录 URL 或非 GitHub 社区源；
- Mihomo 原生模板拒绝 external controller、secret、authentication 和 script；
- sing-box 原生模板拒绝对外监听的 Clash API 和 V2Ray API；
- Quantumult X 原生模板拒绝 `[http_backend]` 与 `resource_parser_url`；
- 只读模板不能通过直接 API 请求覆盖，正在被用户引用的模板不能删除。

## 9. 归属

内置社区源直接引用作者公开仓库，不包含或复制其项目代码；内置 `Perfect-Rules` 中立策略参考其规则分组与分流顺序编排：

- [ACL4SSR/ACL4SSR](https://github.com/ACL4SSR/ACL4SSR)，CC BY-SA 4.0；
- [Aethersailor/Custom_OpenClash_Rules](https://github.com/Aethersailor/Custom_OpenClash_Rules)，CC BY-SA 4.0；
- [n0de-sudo/Perfect-Rules](https://github.com/n0de-sudo/Perfect-Rules)（分流分组与规则优先级参考）。

面板记录每个模板的来源 URL、许可证、正文 SHA-256、抓取时间和最后错误。发布配置头部也标明由 Lattix 生成。
