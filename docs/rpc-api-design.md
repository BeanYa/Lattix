# RPC API、Requester 与 Agent 通道设计

本文定义 Lattix 自有管理 HTTP API、Frontend Requester、Backend RPC
中间件以及 Panel ↔ Agent WebSocket 协议的最终契约。

当前项目处于全新开发阶段。本次协议为破坏性替换：不保留旧 RESTful
路由、旧响应结构或旧 WebSocket 信封。Panel、Frontend 和 Agent 应同步发布；
业务数据库由 Panel 启动时依据 `PRAGMA user_version` 自动执行事务化结构迁移，
无需随版本重新安装。

## 1. 协议边界

本设计只约束 Lattix 自有协议：

- Frontend → Panel 的管理 HTTP RPC；
- Panel ↔ Agent 的 WebSocket RPC；
- Panel 内部对 Agent 发起请求的 `AgentRequester`。

以下端点或调用遵循各自协议，不套用管理 RPC 的成功响应信封：

- `GET /sub/{token}`；
- `GET /sub/{token}/rules/{version}/{format}/{name}`；
- `GET /api/backup/download` 的成功文件响应；
- `GET /api/agent/ws` 的 HTTP Upgrade；
- 高频只读 RPC 的条件请求 304 响应（`If-None-Match` 命中时无信封、空 body）；
- `GET /api/events` 的 SSE 事件流（连接建立后为 `text/event-stream`，鉴权失败仍返回协议错误）；
- SPA 静态资源；
- `GET /healthz` 和 `GET /readyz`；
- GitHub Release、Webhook、Telegram、文件下载等第三方 HTTP。

第三方 HTTP 能力通过窄接口实现：`JSONRequester`、`FileRequester` 和
`WebhookRequester`，具体实现分别为 `ExternalJSONRequester`、
`ExternalFileRequester`、`ExternalWebhookRequester`。这些实现共同依赖：

```go
type HTTPDoer interface {
    Do(*http.Request) (*http.Response, error)
}
```

第三方 client 必须遵循对方的 HTTP 状态码和响应格式，不能套用 Lattix RPC
业务码。

## 2. HTTP 语义

### 2.1 方法与参数

- 明确的只读查询使用 GET；
- 除明确 GET 外，所有动作使用 POST；
- 不使用 PUT、PATCH、DELETE；
- 路由使用 `/api/{单数领域}/{kebab-case 动作}`；
- GET 参数只放 query string；
- POST 参数只放 JSON body；
- 目标 ID 使用 `server_id`、`node_id`、`chain_id`、`user_id` 等明确名称；
- 不使用 `{id}` 资源路径表达业务目标。

HTTP POST body 直接承载业务参数，不再包装请求信封。请求跟踪和幂等元数据
使用 HTTP header：

```http
X-Request-ID: 32 位小写十六进制随机值
X-Trace-ID: 32 位小写十六进制随机值
Idempotency-Key: 调用方生成的幂等键
X-CSRF-Token: 与管理员 session 绑定的 CSRF token
```

### 2.2 HTTP 状态与业务结果

HTTP 状态码只表达 HTTP、路由、协议解析和进程是否成功完成请求：

- 命中 RPC 并完成协议解析后，无论业务成功或失败均返回 HTTP 200；
- 路由不存在和方法不支持使用 404/405；
- JSON 语法损坏或信封结构错误使用 400；
- body 超限使用 413；
- Content-Type 不支持使用 415；
- 登录限流或登录、改密的认证工作负载达到上限时使用 429，并返回 `Retry-After`；
  body 为 `application/problem+json`，协议码为 `HTTP_429`；
- panic 表示 RPC 未能完成，使用 500；
- `/readyz` 未就绪使用 503。

面板进入优雅关停 drain 后，已经命中管理 RPC 的请求仍遵循上述规则：
`HTTP 200 + SERVICE_UNAVAILABLE`；WebSocket Upgrade 和 `/readyz` 使用 HTTP 503。

JSON 合法但字段缺失、值越界或业务约束不满足，返回
`HTTP 200 + INVALID_ARGUMENT`。

### 2.4 缓存、压缩与 SSE

- **弱 ETag / 304**：高频只读列表路由（`/api/server/list`、`/api/chain/list`、`/api/user/list`、
  `/api/provider/list`、`/api/node/list`、`/api/chain/orchestration-template/list`、
  `/api/subscription/categories`、`/api/subscription/templates`、
  `/api/external-subscription/list`、`/api/link-group/list`）基于响应 `data` 计算弱 ETag
  （忽略每次变化的 `request_id`/`trace_id`/`observe_id`）；请求带匹配的 `If-None-Match`
  时返回 HTTP 304、空响应体，不再返回 RPC 信封。前端 Requester 对缓存命中直接复用上次 `data`。
- **gzip**：`/api` 下 JSON/文本响应大于 2 KiB 且请求 `Accept-Encoding: gzip` 时压缩；
  压缩后的响应按约定使用弱 ETag，304 返回同一弱标识。SSE 流路由绕过 gzip 缓冲以保证实时 flush。
- **SSE 事件流**：`GET /api/events` 需管理员 session 鉴权；建连立即返回 `event: snapshot`，
  `data` 为六个资源域（`servers`/`chains`/`users`/`groups`/`panel`/`stats`）的当前版本号映射；
  写 RPC 成功及 Agent 上下线等状态变化会递增对应 topic 版本并推送 `event: version`，
  `data` 仅 `{"topic":"...","version":N}`。每 25s 发送 `: keepalive` 注释心跳；响应头包含
  `Content-Type: text/event-stream`、`Cache-Control: no-cache, no-transform`、
  `Connection: keep-alive`、`X-Accel-Buffering: no`。默认最多 32 个并发订阅者，超出返回
  HTTP 503；慢客户端只保留每 topic 最新待发版本，版本事件不携带业务载荷，也不保证逐版本不丢失。
  面板重启后版本号从 0 重新递增，客户端检测到回退时按新纪元刷新全部 topic；会话失效时客户端
  通过 `/api/auth/me` 探活区分并停止重连。

### 2.3 统一响应信封

所有管理 JSON RPC 使用：

```json
{
  "code": "OK",
  "message": "",
  "data": {},
  "request_id": "0123456789abcdef0123456789abcdef",
  "trace_id": "0123456789abcdef0123456789abcdef"
}
```

无返回数据时 `data` 为 `null`，不返回 204。异步操作快速返回
`ACCEPTED`，随后通过 GET 查询状态。接入旁路式进度观察（observe）的长操作另在信封
携带可选 `observe_id`（32 hex），前端据此轮询 `GET /api/observe-task/get` 渲染进度
弹窗；无观察时字段缺省，不影响信封解析。
`POST /api/setting/update` 在期望设置及新 revision 已提交后返回 `OK`；Agent 的后续
pull/apply 不改变该调用的业务结果。`POST /api/panel/restart` 在同步登记重启意图后返回
`ACCEPTED`，并发请求返回 `OPERATION_LOCKED`。

稳定基础业务码：

```text
OK
ACCEPTED
AUTH_REQUIRED
AUTH_INVALID_CREDENTIALS
INVALID_ARGUMENT
NOT_FOUND
CONFLICT
OPERATION_LOCKED
UNSUPPORTED_ACTION
INTERNAL_ERROR
UPSTREAM_ERROR
SERVICE_UNAVAILABLE
```

只有前端确实需要不同处理分支时才增加领域码，例如
`SERVER_OFFLINE`、`PORT_OUT_OF_RANGE`、`UPDATE_IN_PROGRESS`。
程序只能判断 `code`，不能匹配 `message`。

字段错误使用：

```json
{
  "code": "INVALID_ARGUMENT",
  "message": "请求参数无效",
  "data": {
    "fields": {
      "expires_at": "不能是过去的时间"
    }
  },
  "request_id": "...",
  "trace_id": "..."
}
```

内部 cause 不返回客户端。响应只包含安全消息，完整 cause 写带 request/trace
ID 的进程诊断日志。

## 3. 路由

```text
POST /api/auth/login
POST /api/auth/logout
GET  /api/auth/me

GET  /api/dashboard/get
GET  /api/events  # SSE 资源域版本事件流

GET  /api/server/list
GET  /api/server/list-metric-samples?limit=
GET  /api/server/get-metric-history?server_id=&hours=
GET  /api/server/list-commands?server_id=&limit=
GET  /api/server/get-test?server_id=
GET  /api/server/inspections
POST /api/server/run-test
GET  /api/server/catalog-probes
GET  /api/server-test/catalog-status
POST /api/server-test/refresh-catalog
POST /api/server/parse-link
POST /api/server/create
POST /api/server/update
POST /api/server/reorder
POST /api/server/delete
POST /api/server/rotate-token
POST /api/server/repair
POST /api/server/cleanup-xray
POST /api/server/rebuild-xray
POST /api/server/upgrade-xray
POST /api/server/upgrade-agent
POST /api/server/confirm-renewal
GET  /api/server/list-release-versions?kind=

GET  /api/billing/stats?from=&to=&granularity=&rate_mode=
GET  /api/billing/stats/estimated?from=&to=&granularity=&rate_mode=

GET  /api/provider/list
POST /api/provider/create
POST /api/provider/update
POST /api/provider/delete

GET  /api/exchange-rate/list
POST /api/exchange-rate/refresh
POST /api/exchange-rate/save-custom
POST /api/exchange-rate/delete-custom

GET  /api/node/list
POST /api/node/create
POST /api/node/retry
POST /api/node/delete
GET  /api/node/share-link?node_id={id}&user_id={id}

GET  /api/chain/list
POST /api/chain/create
POST /api/chain/edit
POST /api/chain/force-publish
POST /api/chain/retry
POST /api/chain/delete
POST /api/chain/set-traffic-multiplier
POST /api/chain/reset-traffic
GET  /api/chain/get-traffic-history?chain_id={id}&hop_id={id|0}&days={1..730}
GET  /api/chain/get-stats
GET  /api/chain/share-link?chain_id={id}&user_id={id}
POST /api/chain/switch-hop
POST /api/chain/hop-orchestration/save
GET  /api/chain/orchestration-template/list
POST /api/chain/orchestration-template/preview
POST /api/chain/orchestration-template/save
POST /api/chain/orchestration-template/delete

GET  /api/user/list
POST /api/user/create
POST /api/user/update
POST /api/user/set-nodes
POST /api/user/set-external-subscriptions
POST /api/user/delete
POST /api/user/sub-settings
GET  /api/user/sub-visibility?user_id={id}
POST /api/user/sub-visibility
GET  /api/user/sub-publication-jobs?user_id={id}
GET  /api/user/traffic-history?user_id={id}
POST /api/user/regenerate-subscription
POST /api/user/regenerate-all-subscriptions
POST /api/user/reset-subscription-token
POST /api/user/reset-traffic
GET  /api/user/subscription-preview?user_id={id}&format={format}
GET  /api/user/online-detail?user_id={id}
POST /api/user/device/create
POST /api/user/device/rename
POST /api/user/device/revoke
POST /api/user/device/regenerate

GET  /api/subscription/categories
GET  /api/subscription/templates
POST /api/subscription/template/save
POST /api/subscription/template/clone
POST /api/subscription/template/delete
POST /api/subscription/template/refresh
POST /api/subscription/template/assign
POST /api/subscription/template/unassign
POST /api/subscription/template/unforce
GET  /api/subscription/template/default
POST /api/subscription/template/default

GET  /api/external-subscription/list
POST /api/external-subscription/create
POST /api/external-subscription/update
POST /api/external-subscription/delete
POST /api/external-subscription/sync
GET  /api/external-subscription/chains?id={id}

GET  /api/link-group/list
POST /api/link-group/create
POST /api/link-group/update
POST /api/link-group/delete

> 链路分组前端页面已移除；上述 `/api/link-group/*` 后端接口与数据表按 Owner 许可暂保留，
> 前端无调用方（见[用户与分组](framework/users-and-groups.md)）。

GET  /api/setting/get
POST /api/setting/update
POST /api/setting/change-password
POST /api/setting/test-alerts
GET  /api/setting/sub
POST /api/setting/sub

POST /api/panel/restart
GET  /api/panel/state
GET  /api/panel/runtime
GET  /api/panel/get-version
POST /api/panel/start-update
GET  /api/panel/get-update-status

GET  /api/observe-task/get?observe_id={id}

GET  /api/backup/download

GET  /api/log/list-operations?severity=&category=&server_id=&operator=&q=&from=&to=&limit=&offset=
POST /api/log/clear-operations
GET  /api/log/list-requests?limit=
POST /api/log/clear-requests

GET  /api/stats/traffic/overview
GET  /api/stats/traffic/series?dim=&server_id=&user_uuid=&granularity=&from=&to=
GET  /api/stats/traffic/breakdown?server_id=&user_uuid=&from=&to=
GET  /api/stats/traffic/server-history?server_id=&hours=
GET  /api/stats/errors/summary
```

其中 `catalog-probes` 返回三网目录测速统计（各服务器到目录目标的 RTT 与丢包率）；
`server/inspections` 返回直连机周体检摘要；`server/parse-link` 解析外部直链为服务器表单；
`server/reorder` 持久化服务器卡片顺序；`chain/get-stats` 返回链路聚合统计；
`chain/switch-hop` 手动切换跳位、`chain/hop-orchestration/save` 保存跳位编排图，
`chain/orchestration-template/*` 管理共享编排模板（预览/保存/删除要求 `revision` 与
`preview_proof`，见 §12）；`user/reset-traffic` 清零指定用户流量计数；
`subscription/template/unforce` 取消订阅模板的强制指派；`subscription/template/default`
读写默认订阅模板；`stats/traffic` 四端点分别返回被控流量的总量概览、时间序列、维度拆分与
单服务器历史；`stats/errors/summary` 汇总请求侧错误。`stats/traffic/overview` 额外提供
被控服务器流量额度汇总 `traffic_quota` 与在线只读字段 `online_connections` /
`online_connections_by_server`（用户+IP 去重总数/节点内计数）及 `online_devices` /
`online_devices_by_server`（用户+设备去重总数/节点内计数）、`online_has_sample`（供运行监控集群连接负载与 Top 服务器使用，节点数不可相加作为全局数）。用户列表返回 `online_ip_count`/`online_device_count`（无可信样本为 null）、`online_unidentified`/`online_unidentified_ip_count`/`online_has_sample` 与兼容字段 `online_connections`；**列表不返回来源 IP/设备明细**。管理员 `GET /api/user/online-detail` 返回按权限后端脱敏的设备/IP 序号/节点/最后活跃（`active` 来自 xray last_seen，`reported` 为快照上报时间）、未识别来源、数据新鲜度与覆盖范围（旧 Agent/外部订阅说明）；`POST /api/user/device/*` 管理命名设备、专属订阅地址、重命名、撤销与生成重试。

端点以 `docs/openapi.yaml` 为权威（`panel/contract_test.go` 强制两者一致），本节仅作速览；query 参数为路由白名单，非全部可选组合。

协议例外：

```text
GET /api/agent/ws
GET /api/events
GET /sub/{token}
GET /sub/{token}/rules/{version}/{format}/{name}
GET /d/{token}
GET /d/{token}/rules/{version}/{format}/{name}
POST /api/client/handshake
POST /api/sub/{token}/handshake
GET /api/sub/{token}/info
GET /api/sub/{token}/clients
GET /api/sub/{token}/status
GET /api/sub/{token}/visibility
POST /api/sub/{token}/visibility
GET /api/sub/{token}/publication-jobs
GET /api/sub/{token}/template-config
POST /api/sub/{token}/template-config
POST /api/sub/{token}/template-config/reset
GET /api/sub/{token}/history
GET /api/sub/{token}/client-download/start?variant=
GET /api/sub/{token}/client-download/status?task=
GET /api/sub/{token}/client-download/ticket?task=
GET /api/sub/{token}/client-download/file?task=&ticket=
GET /healthz
GET /readyz
```

其中 `client-download/start` 对新建下载任务按订阅 token 滑动窗口限流（每 token 每小时
最多 10 次）：超限返回 429 与 `Retry-After` 头（窗口滑到可用的秒数，向上取整，至少 1），
body 为 text/plain 错误信息。命中活跃任务的去重请求直接返回任务状态（不计数）；
status/ticket/file 与 Range 断点续传不经过此限流入口。

客户端握手 `POST /api/client/handshake`（`Authorization: Bearer <sub_token>`，缺失时回退
JSON body `token`）与 `POST /api/sub/{token}/handshake`（路径令牌）返回协议版本、面板信息、
鉴权状态（active/expired/quota_exhausted/not_effective/disabled）、用户与合并流量、各订阅端点
和能力清单（`capabilities`），供桌面端客户端 `LattixRelay` / `lattixd` / `lattixad` 协商；请求体上限
16 KiB（超限 413），空 body 视为 `{}`，未知字段忽略，错误以 JSON `{"error": ...}` 返回且
不回显令牌。详见[框架设计·订阅](framework/subscription.md)。

## 4. 严格解析

管理 RPC 使用严格请求解析：

- POST 必须为 `application/json`；
- 无参数动作发送 `{}`，不发送空 body；
- 默认 body 上限 1 MiB，大载荷动作单独声明上限；
- 拒绝未知字段；
- 拒绝类型不匹配、多个连续 JSON 值和尾随垃圾；
- GET 拒绝未知 query 参数和重复的单值参数。

公开订阅、文件、WebSocket Upgrade、健康检查和静态资源使用自身解析规则，
不套用管理 RPC 严格解析器。

## 5. Requester

### 5.1 Frontend Requester

Frontend `Requester` 与 React UI 状态分离。Requester 只负责：

- 构造 GET、POST 和文件下载请求；
- cookie、CSRF、request/trace ID 和幂等键；
- 超时、取消和仅限 GET 的安全自动重试；
- 对标记 `etag: true` 的 GET 发送 `If-None-Match`、缓存响应 ETag 与 `data`（最多 128 条，
  登出/会话失效清空），304 命中时复用缓存数据且不视为错误；
- 严格解析统一响应信封；
- 转换业务错误、传输错误和协议错误（超时/取消映射为 `REQUEST_TIMEOUT`/`REQUEST_CANCELLED`，
  非 JSON 反代错误页给出带 HTTP 状态的可读错误）；
- 发出请求开始/结束生命周期事件（`display: 'silent'` 的轮询不触发全局 loading）；
- `probeSession()` 以 5s 超时轻量调用 `/api/auth/me`，供 SSE 断线时区分会话失效与临时网络异常。

React `requestState` 适配层可订阅生命周期事件并维护 pending 计数。loading
只影响显示，不改变请求是否发送、取消、重试或成功。

`AUTH_REQUIRED` 由统一适配层清理登录态。其他业务错误交给调用页面处理。
文件下载使用独立 `download()`，根据 Content-Type 区分文件与业务错误信封。

### 5.2 AgentRequester

Backend 当前含义模糊的 `ws.Requester` 重命名为 `AgentRequester`。它只描述
Panel 通过 WS 向 Agent 发起 RPC 的能力，不与 Frontend Requester 或第三方
HTTP client 共用接口。

## 6. 会话与 CSRF

- 登录成功和 `/api/auth/me` 返回与当前 session 绑定的 CSRF token；
- Frontend Requester 对所有已登录 POST 自动添加 `X-CSRF-Token`；
- 改密、登出或 session 到期后 token 自动失效；
- 登录尚无 session，必须验证同源 Origin/Referer；
- 管理 API 不开放跨域 CORS；
- GET、公开订阅和 Agent token 鉴权的 WS 不使用 CSRF。

## 7. 幂等

- GET 可以按策略自动重试；
- POST 默认不自动重试；
- 创建、升级、修复、重启等副作用动作使用 `Idempotency-Key`；
- Backend 按“管理员 + RPC 路由 + Idempotency-Key”持久化首次响应；
- 同 key 重复请求返回首次业务信封，不重复执行；
- 只有预留、没有结果的记录是面板中断遗留的悬空预留：同 key 再次请求时直接接管并重新执行，不返回 "outcome unknown" 类错误（单实例面板持锁期间不存在在途同键请求）；
- 幂等状态的释放与持久化不依赖请求 context（客户端断开取消后仍必须落库）；
- 幂等记录存入业务 SQLite 并定期清理。

`request_id` 表示单次传输，`trace_id` 表示完整业务链，
`Idempotency-Key` 表示业务去重，三者不能混用。

## 8. Request ID 与 Trace ID

- ID 格式为 `[0-9a-f]{32}`；
- Frontend 为每次 HTTP 尝试生成 request ID；
- 首次业务操作生成 trace ID；
- 同一操作重试沿用 trace ID、生成新 request ID；
- Backend 校验调用方 ID，缺失或无效时自行生成；
- Backend 通过响应 header 和信封回传最终采用的 ID；
- HTTP 触发的每条 WS 命令生成独立 request ID并继承 trace ID；
- Agent 响应原样回显 request/trace ID；
- 后台任务没有上游请求时自行创建 trace ID。

## 9. WebSocket RPC

WebSocket 请求：

```json
{
  "kind": "request",
  "type": "node.apply",
  "request_id": "...",
  "trace_id": "...",
  "data": {}
}
```

响应：

```json
{
  "kind": "response",
  "type": "node.apply",
  "request_id": "...",
  "trace_id": "...",
  "code": "OK",
  "message": "",
  "data": {}
}
```

Agent 主动事件：

```json
{
  "kind": "event",
  "type": "telemetry.report",
  "request_id": "...",
  "trace_id": "...",
  "data": {}
}
```

规则：

- `kind` 只能为 `request`、`response`、`event`；
- `type` 使用 `domain.action`；
- response 回显 request 的 type/request/trace ID；
- response 必须包含 code/message/data；
- request 和 event 不带无意义的 code；
- 未知 type 返回 `UNSUPPORTED_ACTION`，不直接断开连接；
- JSON 损坏或缺少关键协议字段才关闭连接；
- 心跳继续使用 WS ping/pong 控制帧。

### 9.1 大帧分片（frame_chunk_v1）

双方在 WS 握手 HTTP 头 `X-Lattix-Capabilities: frame_chunk_v1` 协商能力（未知头被旧对端忽略，
未协商保持 1 MiB 单帧）。协商后超过 512 KiB 的业务信封由发送端拆成 `frame.chunk` 传输帧
（`{type:"frame.chunk", chunk_id, index, total, total_bytes, sha256, data}`，data 为 256 KiB
原始字节的 base64 分片），接收端按 `chunk_id` 重组并校验长度与 SHA-256 后交回原信封解码路径；
单条消息硬上限 16 MiB、最多 128 片、单连接最多 8 条并发重组、未完成缓冲总量 32 MiB、30s 组装超时。
接收端不依赖对端能力头（容忍反代剥离），发送端严格按协商能力启用。详见[控制通道](framework/control-channel.md)。

初始动作包括：

```text
agent.session.open
agent.session.ready
agent.credential.commit
panel.lifecycle.changed
node.apply
node.remove
user.add
user.remove
chain-hop.apply
chain-hop.remove
shared-endpoint.apply
shared-endpoint.remove
xray.upgrade
xray.cleanup
xray.rebuild
agent.upgrade
agent.uninstall
agent.settings.sync
agent.settings.changed
server.settings.sync
server.settings.changed
server-test.run
server-test.progress
server-test.result
latency.probe
latency.report
telemetry.report
config.drift
```

## 10. 健康检查

- 后缀 `z` 是基础设施中常见的约定写法，用来降低与业务路由或资源名冲突的概率，
  本身没有额外协议语义；
- `/healthz` 只报告进程可响应 HTTP；
- `/readyz` 检查 Backend 初始化与业务 SQLite 可用性；进入 drain 后立即返回 503；
- 健康检查不依赖 Agent 在线、GitHub 或其他外部服务；
- 部署、安装和反向代理使用 `/readyz`；
- 成功健康轮询不写请求日志，ready 状态变化写操作日志。

## 11. 请求日志

请求日志、操作日志、WS RPC 记录范围、严重程度、脱敏、容量与路由级
`LogPolicy` 的唯一设计来源是 [日志系统设计](logging-design.md)。本文不复制
日志字段或持久化规则，避免两份契约漂移。

## 12. 契约与验证

- 管理 HTTP RPC 使用 [OpenAPI 3.1 契约](openapi.yaml) 作为协议事实来源；
- Frontend 类型从 OpenAPI 生成，Requester 和语义化 API 方法保持手写；
- Backend 使用明确 Go struct，不生成业务 handler；
- WS 使用独立 [JSON Schema](ws-protocol.schema.json) 和 Go 序列化契约测试；schema 为
  部分参考（仅建模部分消息类型，如 `latency.probe` / `latency.report`），协议事实以
  Go 序列化与契约测试为准；
- CI 校验生成类型无未提交差异；
- Backend、Frontend、Agent、脚本、README 和设计文档必须在同一改动中更新。


### 编排模板预览与并发确认

`POST /api/chain/orchestration-template/preview` 接收保存草稿，或删除预览 `{id, operation:"delete"}`，返回 `{revision, preview_proof, affected_chains}`。删除预览只列出现有绑定，不运行模板更新校验，部署中链路及无效模板仍可分离。每项影响包含 `chain_id`、`chain_name`、`seq`、`redeploy`；删除预览中的项均表示分离，`redeploy=false`。

已有模板保存必须携带编辑开始时的 `revision` 及保存预览返回的 `preview_proof`；删除必须携带删除预览返回的 `{id, revision, preview_proof}`。证明绑定模板身份、修订、名称、完整提交图、操作种类及按链路/跳位排序的影响集合（包括重新部署标志与显示名称）。证明是确定性 SHA-256 并发校验和，不是授权凭据，不能替代现有鉴权、CSRF 或幂等控制。客户端按不透明字符串处理；证明不带时效，内容未变可重试，任何相关变化均要求重新预览并再次明确确认。添加绑定、移除/移动绑定、重新部署操作变化及模板版本变化都不能借旧确认写入。保存与删除在现有模板互斥区内重新计算影响，存储事务再检查绑定身份/数量及修订；保存继续检查链路发布修订与部署就绪状态。冲突不写模板、图、绑定或部署任务。

RPC 使用 `CONFLICT` 信封。客户端在影响变化后重新请求预览，在已有确认框显示更新的影响并等待再次确认；结构编辑的图、名称和乐观并发修订始终一起冻结。若原修订已过期导致重新预览失败，保留编辑内容并提示重新打开或另存为新模板，不把旧图自动提升至新修订。

绑定 hop DTO 的 `template_revision` 表示已确认版本；新增 `template_source_revision` 表示当前物化图的来源版本（待同步时取持久 `target_revision`，否则取已确认版本）。向导从后者建立草稿并提交为草稿的 `template_revision`，防止旧目录响应覆盖较新的图。目录尚未达到来源版本时可保留参数及分离完整物化图，恢复继承须等到该版本默认值可用；显式空地址和端口 0 的覆盖不丢失。兼容旧 hop DTO 时可回退到 `template_revision`，但本次前后端须一起部署以保证待同步情况的完整语义。

链路尚有模板同步记录时，普通链路编辑返回可操作的 `CONFLICT`，要求等待 Agent 恢复或重试原部署并确认成功后再编辑。不会清空原同步基线/目标、端口预留或共享入口确认门槛；只有原部署的匹配成功回执才推进确认版本。

模板、参数绑定与待同步状态持久化在 schema v36 新增的 `orchestration_templates`、`orchestration_bindings`、
`orchestration_sync` 表；`preview_proof` 不落库，每次按当前状态重新计算并校验。模板 RPC 随该表结构同版本发布，
不接受缺少预览证明的旧式已有模板保存或仅按 ID 删除。新建模板无需证明；原链路请求省略编排字段的行为不变
（待同步时受上述编辑保护）。公开 RPC 始终要求证明，删除存储事务还要求显式提供期望修订与绑定集合。
