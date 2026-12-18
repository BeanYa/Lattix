# 控制通道协议与节点落地

> 拆自[框架设计索引](../framework-design.md)，对应原 §5（控制通道协议）、§6（节点生命周期与 apply 流水线）、§7（虚拟配置与参数分工）。HTTP RPC 与 requester 约定见 [RPC API 设计](../rpc-api-design.md)。

## 控制通道协议

连接：Agent 携带服务器 token 拨出至 `Backend /api/agent/ws`。

信封：JSON，统一包含 `kind`、`type`、`request_id`、`trace_id` 和
`data`；响应另含 `code`、`message`。请求和响应使用相同 `type`，
`type` 采用 `domain.action`。完整结构见
[WS JSON Schema](../ws-protocol.schema.json)（部分参考，协议事实以 Go 序列化与契约测试为准）。

消息类型：

| type | 方向 | 说明 |
|---|---|---|
| `agent.session.open` | agent→panel | 每条已鉴权 WS 的会话初始化：agent/xray 版本、运行状态、网卡地址与上次生命周期观测；首次 bootstrap 在两阶段事务中换发长期凭据，普通重连不轮换 token |
| `agent.session.ready` | agent→panel | Agent 已应用生命周期快照且首次 liveness 成功，Panel 据此完成 connecting/reconnecting → online |
| `agent.credential.commit` | agent→panel | Agent 已原子保存首次换发的长期凭据，Panel 据此使 bootstrap 失效 |
| `panel.lifecycle.changed` | panel→agent | 带回执的 Panel 生命周期同步；更新开始前以有界 ACK 屏障确认 Agent 已暂停延迟探测 |
| `agent.settings.sync` | agent→panel | session ready 后、设置提示后及在线期间周期拉取全局 Agent 设置；请求携带已应用 revision，响应按需返回完整统一设置文档 |
| `agent.settings.changed` | panel→agent | 在线设置变更提示；仅触发 Agent 立即 pull，不承载配置本身 |
| `node.apply` | panel→agent | 下发节点：虚拟配置模板 + 分配到该节点的用户 UUID 列表（见[用户与分组](users-and-groups.md)） |
| `shared-endpoint.apply` | panel→agent | 完整替换服务器级共享入口：assignment clients + 按 chain 聚合的 routes；重发复用端口与 Reality 密钥 |
| `shared-endpoint.remove` | panel→agent | 显式删除共享入口配置件；当前常驻复用策略不自动触发 |
| `node.remove` | panel→agent | 删除节点 |
| `user.add` | panel→agent | 向载荷指定节点的 inbound 热加入一个用户（`nodes` 参数携带各节点协议参数；必填，缺省/为空回执错误） |
| `user.remove` | panel→agent | 从载荷指定节点的 inbound 热移除一个用户（`nodes` 必填，同 user.add） |
| 对应请求的 `response` | agent→panel | `code=OK` 时 data 可含 realized_config；失败由稳定 code 与安全 message 表达 |
| `agent.uninstall` | panel→agent | 卸载 agent：先回执再自毁。`purge_xray=true` 连同 xray/配置清除，`false` 仅移除 agent（xray 与节点继续运行）。识别 install.sh 安装树（`…/lattix-agent/bin/lattix-agent` 或 `…/.lattix-agent/bin/lattix-agent`）：系统路径经独立 systemd unit 跑清理（`systemd-run` → `/run` oneshot → setsid 三级回退，避免 `KillMode=control-group` 杀掉 cleaner；脚本先 `disable --now` 压制 `Restart=always`）；用户态 setsid 停 runner/crontab 后删文件。dev 非安装路径不触碰宿主机安装。清理清单与 `latx-ag uninstall` 双向对齐（含 connection/command-queue/lock/log/bak）。面板删服务器为 best-effort，不证明远端物理删除 |
| `xray.upgrade` | panel→agent | 升级 xray 到指定版本（见[服务器维护](server-maintenance.md)）：下载官方 release 校验 .dgst 后替换重启，失败回滚 |
| `agent.upgrade` | panel→agent | 下载、校验并原子替换当前 Agent，响应后退出并由 systemd 拉起 |
| `telemetry.report` | agent→panel | 周期遥测（见[遥测](telemetry.md)）：xray 版本/运行状态、主机指标、流量增量；无需回执 |
| `config.drift` | agent→panel | 配置漂移状态变化（见[服务器维护](server-maintenance.md)）：外部修改时 true，修复/恢复后 false |
| `server.settings.sync` | agent→panel | 服务器级设置（当前为 xray 版本锁定，面板默认 + 单服务器覆盖两级）按 revision 拉取同步，机制照抄 `agent.settings.sync`；面板默认或覆盖变更经 `server.settings.changed` 提示在线 Agent 立即 pull |
| `xray.cleanup` | panel→agent | 按期望 inbound tag / piece 集合清理 xray 受管配置件（支持 dry_run 预览），详见 [xray 清理设计](../xray-cleanup-design.md) |
| `xray.rebuild` | panel→agent | 重建服务器 xray 配置（期望状态全量重放，服务器页"重建 xray 配置"） |
| `server-test.run` / `server-test.progress` / `server-test.result` | panel→agent / agent→panel | 服务器测试原子任务下发、尽力进度上报与断线可恢复的权威最终报告，详见[服务器测试设计](../server-testing-design.md) |
| `latency.probe` / `latency.report` | panel→agent / agent→panel | 链路测速轮次下发与有向服务器对延迟回报（panel 调度、round_id 关联），详见[链路统计设计](../chain-link-stats-design.md)；三网目录测速目标并入同一轮次 |

Panel 生命周期为 `startup|active|updating|faulted`；每个 Agent 的连接状态为 `never_connected|connecting|reconnecting|online|offline|auth_rejected`。HTTP Upgrade 使用 Bearer token，明确鉴权失败返回 HTTP 403 与结构化 RPC body，暂时不可用返回 503。liveness 与 latency probe 分离：liveness 维持连接，latency 只在 active 测量且失败不再断开 WS。完整语义见 [Panel 生命周期与 Agent 连接状态机](../panel-lifecycle-state-machine-design.md)。

读模型：每连接读循环只负责读取、续期与投递，业务信封由独立的 handlerPump goroutine 顺序消费（连接内保序，连接之间并发），回执落库等慢处理不阻塞读取与续期；上行处理队列 256 缓冲，写满按慢连接断开，未处理消息由 Agent 重连后补发。下行由每连接 writePump 串行写出：发送队列满时按背压返回可重试错误，Dispatcher 暂停本轮投递并在收到回执或短退避后继续，不再因瞬态背压踢断连接。业务命令门控在 dispatch 层统一下发入口执行（`src/backend/internal/dispatch` 的 `isBusinessCommand`）：面板处于 startup/faulted 时拒投 14 类业务命令，命令滞留 queued，待面板就绪后补发；握手、回执、上报等非业务信封不受影响。

### 能力协商（frame_chunk_v1 / device_credentials_v1）

除分片外，握手能力头还声明 `device_credentials_v1`：表示 Agent 支持按 node tag 分组的设备专属凭据字段（`node.apply.clients` / `user.add.clients` / `user.remove.clients`，协议凭据 ID 与 Xray 统计 email 分离）、`user.add.sync_clients=true` 的节点业务客户端权威同步（`users` 旧用户 UUID + `clients` 设备凭据，保留 `tunnel:*` 技术身份并清除未列出/已停用/已删除/已解除分配/已撤销的条目）并上报在线源 `last_seen`。Panel 记录各服务器最近一次握手能力（`servers.agent_capabilities`），仅向声明该能力的 Agent 下发设备凭据；旧 Agent 明确降级：设备专属订阅跳过其节点并在快照 warnings/明细覆盖范围说明，旧用户凭据与旧订阅继续工作。能力变化（升级/降级）时 Panel 重算相关共享端点并重发布订阅快照；新 Agent 每次重连都会下发节点 `sync_clients` 权威期望状态并重算全部已引用共享端点（配置未变时 Agent 幂等复用进程），覆盖离线/派发失败/命令丢失后的设备与旧用户凭据漏删。设备撤销接口在凭据移除与共享端点 reconcile 全部成功后才返回完成，失败返回错误并保留可重试状态（重复撤销会继续扇出/重算，绝不假报成功）。

### 能力协商（sync_chunks_v1 / 权威同步代际）

在 `device_credentials_v1` 基础上，新 Agent 另声明 `sync_chunks_v1`，用于单节点或单共享端点自身期望状态超过 16MiB 协议硬上限时的应用层分段同步：

- Panel 在 `Dispatcher.send` 按**实际序列化信封字节量**判定；超过 16MiB 时，若服务器最近握手声明 `sync_chunks_v1`，把单条逻辑命令的完整 `Data` 按 240KiB 原始分片（base64 后序列化信封约 328KiB，仍低于 frame_chunk 512KiB 阈值）拆成独立控制的 `sync.chunk` 信封（`transfer_id=原 request_id`、`original_type/request_id/trace_id`、目标 `target_kind/id`、`generation`、分片序号/总数/总字节/sha256 摘要）。原逻辑命令在 `commands` 表仍为单行，状态机/重试/回执匹配语义不变；分片信封不入库。
- Agent 侧 `sync.chunk` 为瞬态队列项（不写盘）；协调器归属整个 Agent 生命周期（出队值拷贝共享同一指针），已应用目标的代际/摘要/回执缓存持久化到 state 同目录 `sync-state.json`（有界 4096 目标），即使进程重启后执行持久化旧队列命令仍拒绝旧代际；分段写入临时目录并按单传输 512MiB、4096 片、活跃传输 16 个、总暂存 576MiB、10 分钟过期等上限有界暂存；收齐后校验总字节与 sha256，再以原 `type/request_id` 原子执行正常命令并回传捕获的回执；校验/元数据/资源超限显式按原命令回执错误，绝不截断、把部分集合当全量或静默丢弃。旧 Agent 未声明能力时超大命令显式失败（frame too large），不会切分发送。
- 每个节点 `user.add sync_clients=true` 与每个共享端点 `shared-endpoint.apply` 均携带由 `sync_generations(server_id, scope)` 原子自增的单调 `sync_generation`。节点快照在单个 SQLite 写事务内先自增代际再读取用户/设备清单（读取失败回滚、不下发空集合）；共享端点正常 reconcile 与 rollback cleanup 共用 `endpointApplyMu` 串行化（锁序 `rollbackMu → endpointApplyMu`，Flush/网络在锁外）。支持设备凭据的节点只使用权威 `sync_clients`（不再并排增量 `add_user/remove_user`），能力可用的 Agent 重连前会把队列中残留的旧 user 命令显式标记 superseded。Agent 以 `(target_kind,target_id)` 记住已应用代际与载荷摘要：低于已应用代际（含旧的无代际全量同步）返回 `CONFLICT` 拒绝；同代同摘要幂等重放缓存回执不重复应用；同代不同摘要返回 `CONFLICT`；成功应用后缓存回执支持回执丢失重试。节点/共享端点按目标独立成命令并各自带代际，孤儿节点或单端点超大不会阻塞其他目标。设备/用户生命周期变更（增删设备、撤销、停权/恢复、解除分配、删除）会为受影响节点生成新代际权威同步屏障，节点应用/共享端点/新增队列不再依赖易丢失的增量命令。
- 能力降级（Agent 重连声明不含 `device_credentials_v1`）时，Panel 在 Flush 前处理排队命令：权威 `sync_clients`/纯设备命令显式失败并写入 `commands.error`；旧 `add/remove_user` 剥离 `clients/users/sync_clients/sync_generation` 后仅保留旧 UUID 作用；`apply_node` 剥离 `clients`；含设备身份或设备路由的 `shared-endpoint.apply` 取消并由能力变更分支以旧格式重建（不向旧 Agent 发送不可识别字段）。升级/新版重连先取消旧端点快照命令，再用新代际重算全部已引用端点。

### 大帧分片（frame_chunk_v1）

WS 握手时双方通过 HTTP 头 `X-Lattix-Capabilities: frame_chunk_v1` 声明能力（Agent 在请求头声明，Panel 在响应头声明）；旧对端会自然忽略未知头，握手后仍按 1 MiB 单帧语义运行。协商成功时：

- 序列化后超过 512 KiB 的消息拆成 256 KiB 原始字节的 `frame.chunk` 传输帧（标准 base64 编码，最多 128 片）；单条消息硬上限 16 MiB，由 `shared.ChunkAssembler` 按 `chunk_id`/`index`/`total`/`total_bytes` 重组并校验 `sha256`。
- 安全护栏：单连接最多 8 条并行重组、全部未完成消息声明总字节不超过 32 MiB、单条 30s 组装超时、5s 周期清理；重复/乱序/元数据不一致/哈希或长度不符直接拒绝。
- 发送端严格按协商能力启用分片；接收端只要分片结构合法即交由重组器处理（不依赖对端能力头，兼容反代剥离响应头），上层业务信封无感知。Dispatcher 对已协商连接允许 16 MiB 硬上限，未协商连接仍拒绝超过 1 MiB 的出站消息；分片写出期间每片独立设置写期限并检查连接关闭信号。

### 命令生命周期与可靠性（Phase 3A）

- **在途窗口**：每服务器最多 32 条已投递未回执命令；窗口满时暂缓后续投递并安排宽限期重查，回执按 `request_id` 释放槽位（覆盖跨重连回执、早退与未知命令路径）。陈旧槽位按命令类型超时回收，避免窗口永久耗尽。
- **sent 超时收敛**：普通命令 `sent` 超过 2 分钟无回执视为丢失，复位 `queued` 并复用 `request_id` 重发（Agent 命令队列按 `request_id` 幂等去重）；`xray.upgrade`、`agent.upgrade`、`server-test.run`、`xray.rebuild` 等长耗时命令使用独立阈值，且同服务器存在在途长命令时其他命令的有效超时同步上调，避免排队等待被误判。重发计入 `attempts`，达到上限（10 次）进入 `failed` 死信并驱动节点/链/端点状态机收敛；启动与 60s 周期自愈扫描长期 `sent` 的命令。
- **回执落库**：SQLite BUSY/锁竞争采用有界退避重试；重试耗尽仍保留 `sent` 交由超时恢复，绝不静默丢回执。
- **发布 outbox**：发布写事务同时写入 `publish_outbox`（chain/endpoint/node/cleanup 发布与端点 reconcile 等副作用）。正常路径同步执行成功后标记完成；进程在提交后崩溃或同步副作用失败时，由启动拉起的有界 worker 幂等重试（5s 轮询、2s 起指数退避至 5 分钟、最多 10 次），优雅关停时等待 worker 停止。
- **LKG 自动回滚**：已发布链编辑/升级在部分 piece 已下发后失败时，除置 `active_failed` 外自动将脏 piece 清理或用旧 published revision 的已确认载荷恢复、回滚共享端点路由、复位节点/跳 realized 并持久化回滚状态；订阅始终停留在旧 published revision。详见[链路 Revision 与流量统计设计](../chain-revisions-traffic-design.md)。
- **优雅断开**：面板排空/更新使用 WS 1012（Service Restart）关闭连接，Agent 走快速重试路径；冲突的旧连接被新握手顶替时不翻转在线显示状态。Agent 对 upgrade/uninstall 先发送 Close 帧再退出，并持久化升级结果供重连后按 `request_id` 重放。

## 节点生命周期与 apply 流水线

节点状态机：`pending → applying → active | failed`。`failed` 携带错误详情，面板提供重试按钮。（链场景的跨机编排、链级状态机与逐跳重试见[代理链与 NAT](chain-nat.md)；本节流水线对链中每一跳仍然适用。）

Agent 收到 `node.apply` 后的落地流水线（顺序固定）：

1. 填充模板占位符（见下节）；
2. **dest 预检**：对模板 dest 做 TCP+TLS 可达性检查；不可达则按 `node.apply` 携带的白名单候选（`dest_candidates`，面板内置并随版本更新，尽量丰富）逐个尝试，全部失败则上报 error；
3. 写入临时配置文件；
4. `xray run -test -config <file>` 校验，失败则丢弃并上报 error；
5. 落盘正式配置（Agent **独占管理** `/opt/lattix-agent/config/xray.json`；
   用户模式对应 `~/.lattix-agent/config/xray.json`）；
6. 调 xray gRPC API 热操作（`AddInbound` / `AlterInbound` / `RemoveInbound`）；
7. 热操作失败才 `systemctl restart xray`；
8. 重启失败则恢复上一份可用配置、再次重启，并上报 failed。

参考依据：3x-ui/x-ui 系通过 xray gRPC API 的 `AlterInbound`（AddUser/RemoveUserOperation）实现增删用户零重启；XrayR/V2bX 类商业化节点侧通过进程内重载 xray-core 达成同等效果。MVP 采用前者为主路径、重启为兜底。

### Agent 运行时可靠性与恢复（Phase 3）

- **xray 崩溃守护**：受管 xray 预期运行期间由 guardian 周期探测进程状态；确认非计划退出时使 HotClient 失效并按 1s → 2s → 5s → 15s → 30s 退避重启，连续稳定运行 30s 后重置退避。探测超时/未知状态、systemd `activating`/自动重启不误判为崩溃；计划内 stop/restart/upgrade/uninstall 暂停或关闭守护，避免与运维操作竞争。
- **损坏文件隔离自愈**：命令队列、命令结果、服务器测试 journal、state 与 settings 文件解析失败或截断时，原子改名为 `<file>.corrupt.<timestamp>`（最多保留 5 份最旧备份）并以干净状态继续启动，不再因半写文件 fatal 循环；控制面重连后会重新下发/对账。
- **配置与校验缓存**：按 mtime/size/hash 缓存解析后的 xray 配置与 `xray run -test` 结果（校验命中需缓存有效且配置元数据/inode 未变）；落盘提交前刷新 `.prev` 回滚基线；连续的用户增删命令在短窗口内合并为一次配置校验与落盘（共享 HotClient 复用）。
- **边界与恢复**：exec/HTTP/WS 路径均设显式超时（业务写帧 15–30s、连接拨号与心跳有界）；后台 goroutine/handler panic 就地恢复并记录；命令 payload 容忍未知的未来字段，单条命令 panic 以 `internal_error` 回执呈现；命令队列写盘异步合并、关键/退出类命令同步 flush，SIGTERM/SIGINT 与升级/卸载退出路径先刷队列再退出。
- **Xray 进程身份与路径**：跨世代校验运行中的 Xray 进程身份（启动/退出等待、exec runner 重启不误杀存活实例）；按目标进程工作目录解析符号链接与相对配置路径，等待 Linux exec 身份稳定，避免重放/升级期间丢失活配置。相关命令回执与重试语义不变。

## 虚拟配置与参数分工

虚拟配置 = **xray inbound JSON 模板 + 占位符**，Agent 填值后**原样写入**，不存在任何"翻译层"。

| 参数 | 生成方 | 说明 |
|---|---|---|
| 独立节点用户 UUID | 面板 | 历史/独立节点继续使用 `users.uuid` |
| 链路访问 UUID | 面板 | 每个 user-chain assignment 独立 `access_uuid`；Xray email 为 `access:<assignment_id>` |
| 内部隧道 UUID | 面板 | `service_uuid` 只认证入口到出口的内部连接；Xray email 为 `tunnel:<service_uuid>` |
| Reality 密钥对 | **Agent** | 执行 `xray x25519` 生成，私钥不出服务器，public_key 随 `RPC response` 上报 |
| short_id | 面板 | 随模板下发 |
| 端口 | 两者皆可 | 向导中可指定（Agent 检查占用，冲突报错）或留空（Agent 挑空闲端口上报） |
| dest / serverNames | 面板 | 向导表单（带默认值）；留空时由 Agent 按白名单预检自动选择（见上节），选定值随 `RPC response` 上报 |
