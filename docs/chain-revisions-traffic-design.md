# 链路 Revision 与流量统计设计

## 目标与边界

Lattix 是控制面，用户流量不经过 Panel。所有代理入口统一建模为 `chain`：直连是 1 跳，
中转是 2～4 跳；客户端只连接入口服务器，出口和内部传输细节对客户端透明。

受控链路只支持安装了 Lattix Agent 的服务器；外部订阅节点独立存储于
`external_chains`，不参与链路状态机、Revision 与流量统计，仅作为订阅输出条目
（见 [框架设计·订阅](framework/subscription.md)）。
不引入动态路由、负载均衡或商业化用户分组。Panel 与 Agent 使用完全相同的发布版本，
不维护跨版本命令兼容层。

## 稳定身份与 Revision

- `chain_id` 是链路的稳定身份。
- 每条链拥有稳定的 `service_node_id` 和内部 `service_uuid`；它们只用于链内 transport，不是业务用户。
- 用户授权绑定 `user_chain_assignments`。每个用户/链 assignment 拥有独立 `access_uuid`，因此同一
  用户可以同时使用多个共享同一 `IP:port` 的链，并被入口准确分流。
- `shared_endpoints` 是服务器级 VLESS+REALITY 监听。兼容 profile 复用同一端口和 Reality 密钥；
  已被不兼容受管监听占用的端口返回冲突，未受管进程占用由 Agent bind probe 检出。
  Agent 侧占用探测区分端口归属：端口被自身受管 xray 持有的视为可复用，重发/自愈直接沿用已落地
  端口，不误判占用；其他服务占用的端口才报冲突。
- `chain_revisions` 保存包含有序 hop 的不可变目标快照；chain 分别引用当前发布 revision 和待部署 revision。
- revision 快照保存 1～4 个有序受控服务器。保留的 hop 沿用稳定 `hop_id`；删除后重加
  同一服务器视为新 hop。
- 删除的 hop、revision 和 chain 只做归档，不删除流量或任务审计历史。

直连和中转不再走两套产品模型或 API。新建 VLESS 链默认使用共享 Endpoint；历史 `user_nodes`
和独立节点订阅继续兼容，编辑历史链不会隐式迁移数据面。

## 共享入口与端口策略

- 独立 IP 服务器自动选端口时挑随机空闲端口（443 不再是默认首选）；管理员显式指定端口时，冲突必须
  报错，不静默改端口。
- NAT 服务器只从 `allowed_ports` 选择监听端口，不越过运营商映射范围；自动端口段内挑选，手动指定
  端口段内校验（面板校验 + Agent 载荷候选双保险）。多个兼容链复用一个 Endpoint，
  因而只消耗一个公网映射端口。
- 共享入口后，每条链原有的 entry forward 改为 `127.0.0.1` 内部监听，不再占用 NAT 公网端口。
- Endpoint routing 按 chain 聚合：一条 chain 一条路由规则，规则的 `user` 数组包含该链全部 active
  assignment identity；规则数量是 O(chains)，客户端条目数量是 O(assignments)。

## 编辑范围

编辑器与创建器使用同一份表单，支持：

- 修改名称；
- 对 1～4 台服务器进行添加、删除、替换和重排；
- 修改用户可见入口端口；
- 修改链级代理协议及完整协议参数；
- 修改流量倍率。

同一服务器不能在一条链内重复。服务器地址、NAT 端口范围和标签仍在服务器管理中修改；
服务器类型或端口段变更后，引用它的链路自动执行 TryExchange 重排，无法自动完成的置
`exchange_failed`（见[代理链与 NAT](framework/chain-nat.md)）。
内部 transport 由 planner 自动选择，不开放逐跳手工配置。

## 差分 Planner

Planner 从出口向入口构造规范化 spec，并对规范化 JSON 求 hash。只有自身 spec 及全部下游依赖
均相同的 piece 才可复用；无法证明等价、realized 数据缺失或配置漂移时，保守重建受影响范围。

部署遵循 make-before-break：

1. 持久化 desired revision 和幂等任务图；
2. 从出口向入口部署新增或变化的 service、portal、bridge、forward piece；
3. 入口内部 forward 最后切换；
4. 提升 published revision；
5. 以完整期望状态 reconcile 共享 Endpoint（clients + 按链聚合 routes；即使无用户也部署监听，
   端口与 Reality 密钥即刻生效）；
6. 立即清理旧 revision 不再引用的 piece。

不设客户端迁移宽限期。协议或端口无法并存时允许最终切换发生一次短暂 Xray reload。完整重建
也必须遵守上述顺序，不能先拆旧链。

每个任务使用稳定幂等键 `chain_id/revision_id/hop_id/piece/action`。编辑任务描述依赖和阶段；已有
Agent command 队列负责投递、重试与回执。Panel 重启后从数据库继续未完成任务，同一 chain 同时
只允许一个编辑。

## 状态与离线语义

Panel 的 Agent 在线状态只表示 Agent→Panel 控制通道可达，不代表服务器对客户端或相邻跳不可达。
已经落盘的 Xray 数据面在 Panel 或控制通道断开时继续工作。

### 链路状态机（chainFSM）

所有链状态变更统一经 `internal/dispatch/chain_fsm.go` 的状态机入口，不直接调用
`store.SetChainStatus`。状态机提供三个入口：

| 入口 | 用途 | 触发方 |
|------|------|--------|
| `Transition` | 显式状态变更（编排推进/重试/等待/恢复/删除） | advanceChain、RetryChain、failChain、StartChain、StartChainOrWait |
| `Evaluate` | 条件驱动评估（active ↔ degraded） | Agent 上/离线、端点 ack、发布后、周期自愈 |
| `InvalidateForServerDeletion` | 服务器删除级联失效 | panel.handleDeleteServer |
| `EditChainTopology` | 编辑：FSM 校验 + CAS 事务替换工作拓扑 | panel.handleEditChain |
| `StartChainOrWait` | 编辑后启动编排或进入 waiting_for_agent | panel.handleEditChain |
| `DeleteChain` | 删除：FSM 校验 + CAS 事务软删除 | panel.handleDeleteChain |

辅助入口 `ResumeChainsByServer`：Agent 重连后恢复该服务器上处于编排中的链
（applying/active_unconfirmed → advanceChain；waiting_for_agent → applying → advanceChain）。

设计原则：

- 转换表强制校验合法性，非法转换拒绝并记录日志（不 panic）；
- 相同状态幂等（from == to 直接返回，不触发副作用）；
- 副作用（告警、操作日志、端点 reconcile）声明式绑定到状态进入，与转换逻辑解耦；
- Evaluate 是幂等的：相同条件重复调用不产生多余转换或副作用。

### 状态定义

链路共有 12 个状态：

| 状态 | 含义 |
|------|------|
| `pending` | 已创建，未开始编排 |
| `applying` | 正在部署 revision piece |
| `active` | 目标配置均已确认，订阅可用 |
| `degraded` | 运行时推导：某跳离线或端点未就绪（订阅仍输出） |
| `failed` | 首次编排失败 |
| `waiting_for_agent` | 编辑所需的任一 Agent 不可达，编排暂停（revision 同步置 waiting_for_agent） |
| `active_unconfirmed` | 管理员强制发布了未确认配置 |
| `active_failed` | 已发布链的部署失败：强制发布后的任务失败，或已发布链编辑（applying/waiting_for_agent）期间的失败；随后触发 LKG 自动回滚 |
| `cleanup_pending` | 新 revision 已生效，旧配置仍在清理（仅由「目标在线、命令可投递且未终结」的清理任务维持；运行时不健康优先表现为 `degraded`，不掩盖降级） |
| `exchange_failed` | 服务器类型/端口段转换后该链路无法自动 TryExchange；保留拓扑与历史 published revision 供管理员修复，退出订阅与探测（见[代理链与 NAT](framework/chain-nat.md)） |
| `invalid` | 引用的服务器已被删除 |
| `deleted` | 链路已软删除（终态） |

### 转换表

```text
pending            → applying | exchange_failed | invalid | deleted
applying           → active | active_unconfirmed（强制发布）| failed | active_failed（已发布链编辑失败）| waiting_for_agent（编辑所需 Agent 离线）| exchange_failed | invalid | deleted
active             → degraded | active_failed | cleanup_pending | applying（编辑）| exchange_failed | invalid | deleted
degraded           → active | active_failed | applying（编辑）| exchange_failed | invalid | deleted
failed             → applying（重试）| active_unconfirmed（强制发布失败编辑）| exchange_failed | invalid | deleted
active_unconfirmed → active（agent 确认）| applying（重试）| failed | active_failed（强制发布后任务失败）| exchange_failed | invalid | deleted
active_failed      → applying（重试）| active（重新评估恢复）| active_unconfirmed（强制发布）| exchange_failed | invalid | deleted
waiting_for_agent  → applying（Agent 上线恢复编排）| active_unconfirmed（强制发布）| failed | active_failed（等待期间在途命令失败回执）| exchange_failed | invalid | deleted
cleanup_pending    → active（清理完成或无阻塞清理任务）| degraded（运行时不健康优先可见）| applying（编辑）| exchange_failed | deleted | invalid
exchange_failed    → applying（管理员编辑修复链路）| invalid（服务器删除）| deleted（管理员删除链路）
invalid            → applying（替换缺失 hop 重新发布）| deleted
deleted            →（终态，无出边）
```

转换表由 `chainFSM` 强制执行；涉及多表事务的链状态写入（编辑拓扑替换、发布、
删除、级联失效）经 FSM 前置校验后，在 store 事务内以 `WHERE status = <from>` 的
CAS 形式再次断言，并发修改返回 `ErrChainStatusChanged`（TOCTOU 防护）。

### 外部事件输入

| 事件 | 接线 | FSM 处理 |
|------|------|----------|
| Agent 上线/重连 | hub.OnConnect → OnAgentConnect | Evaluate（恢复 degraded→active）+ ResumeChainsByServer（续编排）+ ReconcileChainCleanups（清理队列自愈） |
| Agent 离线 | hub.OnDisconnect → RecomputeChainsByServer | Evaluate（active/cleanup_pending→degraded + 告警；清理不掩盖降级） |
| 共享端点 ack | handleCommandResponse | Evaluate（端点就绪 → degraded→active 恢复） |
| 编排推进 | advanceChain / handleChainHopResult | Transition（applying→active/failed 等） |
| 管理员操作 | RetryChain / 删链 | Transition（failed→applying / *→deleted） |
| 服务器删除 | panel.handleDeleteServer | InvalidateForServerDeletion（事务级联 → invalid） |
| 服务器类型/端口段变更 | panel.handleUpdateServer → TryExchange | 重排受影响链；无法自动完成时 MarkExchangeFailed（→ exchange_failed） |
| 周期自愈 | 60s ticker → ReconcileStaleEndpoints / ReconcileChainCleanups / ReconcileAgentVersions | 间接触发 Evaluate；清理任务补入队、悬空命令重新入队、终态结果补写、超时命令重发、已删服务器任务废弃；版本门控补偿升级 |

### 条件评估（Evaluate）

Evaluate 对 `active`、`degraded` 与 `cleanup_pending` 状态的链生效，按优先级检查：

1. **跳服务器在线性**：任一跳 server 离线 → active/cleanup_pending→degraded（附定位描述）+ chain_degraded 告警；
2. **共享端点就绪性**：端点未 active → active/cleanup_pending→degraded + 自动重试（服务器在线时立即 ReconcileSharedEndpoint）；`cleanup_pending` 下已有生效配置的端点在 `applying` 期间继续显示清理状态。首次部署未就绪或重新部署失败时会触发降级。
3. **恢复判定**：全部跳在线 + 端点 active + 全部跳 hop status 为 active → degraded→active + chain.recovered 日志。

`cleanup_pending` 不参与「恢复」判定（清理仍在进行时保持该展示态，清理完成由 refreshCleanupStatus 回 active）；
`degraded` 优先于 `cleanup_pending`，运行时不健康时清理进度让位于可操作原因与告警。

### 三层自愈保障

| 层级 | 触发 | 覆盖场景 |
|------|------|----------|
| 即时重试 | Evaluate 检测端点未 active 且服务器在线 | 命令丢失、首次 reconcile 失败 |
| 连接自愈 | OnAgentConnect → reconcile 该服务器全部未 active 端点 + 恢复编排 | 死信命令、Agent 重启、编排停滞 |
| 周期兜底 | 60s ReconcileStaleEndpoints 遍历所有在线服务器 | 上述两层未覆盖的边缘情况 |
| 清理任务自愈 | 启动 ResumeChains / Agent 重连 / 60s ticker → ReconcileChainCleanups（+ ReconcileAgentVersions 补偿升级） | 旧 revision 清理命令丢失/回执丢失/版本门控、目标服务器删除或离线、cleanup_pending 残留与降级不可见 |

### `exchange_failed` 语义

`TryExchange` 判定无法自动修复时（托管↔外部直链互转、失去入站能力却担任入口/中转/单跳、链路正在并发部署、端口/端点约束失败等）
不阻断服务器保存，而是把引用链路转入 `exchange_failed` 并记录原因：退出订阅目录与服务器对延迟探测，`Evaluate` 跳过该状态；
同时废弃在途 `commands`、`chain_revision_tasks` 与 `desired_revision_id`，但保留 `chain_hops` 与历史 `published_revision_id`，
使链路详情可读、管理员可编辑修复（`exchange_failed → applying`）或删除。详见[代理链与 NAT](framework/chain-nat.md)。

### 已发布链失败回滚（Last-Known-Good）

已发布链（`published_revision_id != 0`）编辑/升级在部分 piece 已成功下发后失败时，除将链置 `active_failed` 外还自动执行幂等 LKG 回滚：

- 识别新 revision 已确认（acked task/command）的 piece：不属于旧 published revision 的脏 piece 入队 `remove_*` 并复位 apply 任务；
  与旧 revision 重叠但被覆盖的 piece 用旧 revision 的已确认载荷重新下发恢复（旧快照重建兜底，兼容旧命令已过保留期）；
- 共享入口 staged 路由回滚到旧端点（排除带 rollback 的失败 revision），清理失败 revision 新增入口/hy2 端点并恢复旧 `ServiceEndpointID`；
- 复位受影响节点/跳的 realized 状态，使 `RetryChain` 幂等重新编排；订阅始终停留在旧 `published_revision_id`，不触发新 revision 发布；
- 回滚状态持久化在失败 revision 快照 `Rollback` 与 `chain_revision_rollbacks` 表，写操作日志并发出 `chain_rollback` 告警（失败发
  `chain_rollback_failed`）；启动 `ResumeChains` 与周期对账会补做崩溃窗口内未落地的回滚/补偿任务；
- `failChain`、回滚、`RetryChain`、强制发布、编辑与删除通过 `rollbackMu` 串行化；入队补偿命令后的 Flush/reconcile 在释放锁后执行，
  避免持锁触发 `failChain` 自死锁；回滚完成后重试幂等。强制发布仍是不可自动回滚的单向操作。

### 发布 outbox 与命令恢复

- **发布 outbox**：store 在同一发布写事务内写入后续副作用（`publish_outbox`：`chain_published`、`endpoint_published`、
  `node_published`、`endpoint_reconcile`、`cleanup_published`）。正常路径同步执行成功后标记完成；进程崩溃或同步失败留下的 pending 条目
  由启动拉起的有界 worker（每批 32 条、最多 4 批、5s 轮询、2s 起指数退避至 5 分钟、最多 10 次）幂等消费；等待在途端点 apply 的条目
  只顺延 `available_at` 不消耗重试次数。优雅关停时等待 worker 退出。
- **命令超时与死信**：普通命令 `sent` 超过 2 分钟无回执复位 `queued` 并复用 `request_id` 重发；长耗时命令（`xray.upgrade`、
  `agent.upgrade`、`server-test.run`、`xray.rebuild`）使用独立阈值，且同服务器存在在途长命令时其他命令有效超时同步上调。重发计入
  `attempts`，达到 10 次进入 `failed` 死信并驱动节点/链/端点状态机收敛。启动与 60s 周期自愈扫描长期 `sent` 命令；回执落库的
  SQLite BUSY 采用有界退避重试，重试耗尽保留 `sent` 交由超时恢复。
- **投递窗口**：每服务器最多 32 条在途命令，回执按 `request_id` 释放槽位；发送队列背压返回可重试错误并延后本轮投递，陈旧槽位
  按命令类型超时回收并触发重发/死信收敛，不再因瞬态背压断开 Agent 连接。

### 共享端点状态机（endpointFSM）

共享端点有独立的 4 状态机，与链路状态机同构（`internal/dispatch/endpoint_fsm.go`）：
所有端点状态变更经 `Transition` 入口，store 层 `WHERE status IN (...)` 守卫与转换表
双重断言；副作用（使用该端点的链重算 + 受影响用户订阅重建）声明式绑定到状态进入。

```text
pending   → applying | active | failed（active/failed 为测试夹具直通；生产必经 applying）
applying  → applying（幂等，重连自愈重复 reconcile 在途端点）| active | failed | pending（重置复用）
active    → applying（路由变化重部署）| failed（新一轮部署失败，旧 realized 保留）| pending（重置复用）
failed    → applying（重试）| pending（重置复用）
```

外部事件接线：`ReconcileSharedEndpoint`（建链/发布/用户分配/三层自愈）→ applying；
`apply_shared_endpoint` 回执 → active | failed；命令死信 → failed。

### 离线语义

普通创建或编辑遇到必须修改的离线 Agent 时不发布：链进入 `waiting_for_agent`（revision 同步
置 waiting_for_agent），编排暂停且不下发命令；任一相关 Agent 上线后由 `ResumeChainsByServer`
恢复为 `applying` 并续跑。完全未变化的已部署 hop 可以直接复用。管理员可以执行"强制发布"
（前置状态：applying/waiting_for_agent/active_unconfirmed/failed/active_failed）：立即更新订阅、
抛弃旧 revision 并开始 cleanup，未确认命令继续排队。强制发布是不可自动回滚的单向操作；失败后
只能重试或再次编辑，也可以再次强制发布（active_failed → active_unconfirmed）。

被目标拓扑删除的离线服务器不阻塞发布，其 cleanup 命令排队。若仍留在目标拓扑的前驱服务器需要
修改下一跳且当前离线，普通发布必须等待，除非管理员强制发布。

已发布的 `active` 链在任意入口、中间跳或出口 Agent 断开时由 Evaluate 推导为 `degraded`；这只
表示控制面无法确认该跳，不撤销订阅，也不推断数据面已经中断。全部 Agent 恢复在线且 hop 均为
`active` 后自动恢复为 `active`。Panel 重启时 `ResumeChains` 全量恢复编排中的链；运行时 Agent
重连由 `ResumeChainsByServer` 即时恢复。

### 清理阶段语义（cleanup_pending）

清理阶段只拆除旧 revision 不再引用的 piece，命令复用 `commands` 队列的离线排队语义：

- `cleanup_pending` 仅由「目标服务器存在、在线、业务命令未被版本门控、任务仍为 `pending`/`queued`」
  的清理任务维持；目标服务器离线（命令滞留队列）、已删除或 Agent 版本未同步（门控期间命令
  一律不投递、`attempts` 不增长、也不会死信）时不再阻塞链状态，链回到 `active`/`degraded`，
  滞留命令在 Agent 重连/版本同步后照常下发；
- `cleanup_pending` 只是清理展示态，不得掩盖运行时健康：刷新后统一经 `chainFSM.Evaluate`
  评估跳在线性与共享端点就绪性，不满足时转 `degraded`（带原因与告警）；`degraded` 优先于
  `cleanup_pending`（仅 `active` 可进入 `cleanup_pending`，避免两者周期抖动），运行恢复后由
  Evaluate 回到 `active`；
- `acked`、`failed`（死信或 Agent 报错）与 `abandoned` 均为终态，不阻塞链状态；清理残留
  由服务器页的「清理 Xray 缓存」兜底；
- 命令回执可落在 `queued`：`Flush` 的投递顺序是「先 send 再 MarkCommandSent」，回执可能
  先于状态落库到达；存储层接受 `queued`/`sent` 回执落终态（终态到终态的翻写仍被拒绝），
  避免命令永久停留 `sent`、任务永久 `queued`；
- `sent` 且超过 `cleanupCommandSentTimeout`（2 分钟）仍无回执的清理命令视为丢失：同一条
  命令复位为 `queued` 后立即重发（复用 `request_id`：Agent 命令队列按 `request_id` 去重，
  且 `remove_*` 幂等），重发计入 `attempts`，达到上限后走既有死信 → 任务 `failed` 终态、
  链不再被阻塞。超时重发要求投递次数与观察时一致，防止复位刚刚重连后发出的命令。
  同一服务器按队列顺序处理投递和死信收尾。收尾触发的 `Flush` 请求交给下一轮处理；
- 删除服务器时，级联事务把该服务器的 `pending`/`queued` revision 任务置 `abandoned`，
  删除后自愈受影响链；
- 自愈入口 `ReconcileChainCleanups` 在面板启动（`ResumeChains`）、Agent 重连
  （`OnAgentConnect`）与 60s ticker 运行：废弃目标服务器已删除的任务、补入 `pending`
  任务、对 `command_id` 悬空的任务复位后重新入队、对已终态的命令补写关联任务结果、
  补投递仍排队的命令并重发超时命令。最后按可达性重算链状态并 Evaluate 运行时健康。
  周期入口在下一轮处理这些任务，通常间隔 60 秒。

## 删除语义

删除服务器时先找出引用它的 active/desired revision：

1. 相关链路立即标记 `invalid` 并从订阅移除；
2. 取消未发布 revision；
3. 向其余服务器发送相关 cleanup；
4. 发给被删除服务器的 queued 命令标记 `abandoned`，迟到回执忽略；
5. 撤销 Agent 凭证并删除服务器。

失效链路保留，可通过替换缺失 hop 重新发布。删除 chain 时立即退出订阅并清理配置，但 chain、
revision、流量和任务历史均软删除保留。

## 内部传输

- 用户 VLESS+REALITY 在共享入口终止；多跳链由入口使用内部 `service_uuid` 重新建立到出口 service 的
  VLESS+REALITY 连接，已有 forward/portal/bridge 仅承载该内部连接；
- SOCKS/HTTP 等明文协议用于多跳时，内部段自动加密；
- 下游无入站能力时使用 Reality reverse portal/bridge；
- 链路详情展示 planner 选择的 `direct`、`encrypted` 或 `reverse`，但用户不能逐跳修改。

## 流量口径

Agent 上报 Xray 计数器绝对快照，而不是未确认的区间增量。每帧携带 `xray_instance_id` 和绝对值；
Backend 持久化每个实例/计数器的最后值并在事务内计算增量。重复快照增量为零，丢帧由下一帧补差，
Xray 重启通过新 instance 区分。

- 共享 Endpoint 的 `access:<assignment_id>` 用户计数器是用户流量和链路总流量的唯一权威来源；
- 用户总量按 assignment 反查真实 `user_id` 后累计；链路总量按 assignment 的 `chain_id` 累计；
- `tunnel:<service_uuid>` 永不进入用户配额，出口 service 与 hop 计数只用于服务器/链路运维对账；
- 历史非共享链仍以出口 service inbound 为链路总量权威；
- 中间 hop 只用于展示，不作计费准确性承诺；
- portal、bridge 和内部 outbound 不计入 hop 业务流量；
- 上下行始终以客户端视角定义，各 hop 流量不得相加。

### 外部直链出口的流量归属

未托管外部直链节点（`servers.kind='external'`）没有 Agent，无法自采流量；其统计完全依赖
链路入口服务器，按已发布修订快照的 `service_external` 归属：

- 入口 A 的 `access:*` 计数仍是用户与链路的权威总量，A、B 等托管跳的 node/hop/endpoint
  实体统计照常累计（两条链 A→B→外部 与 A→B 在 A/B 上的消耗都各自计入 A/B）；
- 写入链路总量（`hop_id=0`）的同一份增量，另记一份到外部出口：
  - `traffic_stats_bucket/daily`：`server_id=外部服务器`，`dim_type='external'`，
    `dim_id=chain_id`，原始字节（不乘倍率），供外部服务器的流量统计/下钻与 Top 服务器；
  - `chain_traffic_totals/daily`：外部出口跳（末位 hop）记同一份链路流量，倍率与链路
    总量一致，供链路逐跳流量、流量历史与重置；
- 归属只发生在入口 `access:*` 路径（每 assignment 一次，合计即链路总量），不额外读取
  中间 hop 计数，避免重复；外部出口协议均为 TCP，不引入 UDP 口径；
- 托管出口不写 `external` 维度；出口修订变化（替换外部服务器）后新流量按新修订归属，
  历史日桶保留在旧服务器/旧 hop 上，与 revision 冻结语义一致。

### 控制通道离线时的补报

Agent→Panel 控制通道断开不会停止 Xray 绝对计数器。只要 Xray 实例未重启，Agent 重连后的首帧
与 Backend 持久化游标补差，可以一次性补齐断线期间的累计量：

- 共享入口 Agent 离线时，用户/链路权威总量暂停，重连后由入口绝对计数器补差；
- 中间或出口 Agent 离线时，用户/链路权威总量仍由入口补差，相关 hop/server 运维展示暂停；
- 所有 Agent 离线时所有展示暂停，以各自重连后的绝对计数器补差。

当前实现不是计费级离线流水，存在以下明确边界：

- 离线期间 Xray 重启会改变 `xray_instance_id`；新实例从零累计，旧实例最后一次上报之后的流量
  无法恢复，因为 Agent 不持久化带序号的本地流量流水；
- 补差只有 Backend 接收时间，没有离线期间的分段采样时间，整段增量归入重连当天的日桶；累计
  总量可补齐，但跨日/月曲线无法还原真实日期分布；
- 若离线期间链路倍率改变，补报增量按重连时匹配到的当前 published revision 与倍率入账，不能按
  离线期间的历史倍率拆分。

若后续需要计费级准确性，Agent 必须持久化包含实例、计数器、采样区间、revision/倍率和单调序号的
增量流水，Backend 按序号幂等回放；本阶段保持绝对计数器补差，不引入该复杂度。

流量倍率属于 chain，默认 `1.000`，范围 `0.001～1000.000`，最多三位小数。API 和数据库使用十进制
字符串/千分整数，不使用二进制浮点累计。倍率从修改时刻起作用于新增流量，不追溯历史；后端同时
保留 raw 与倍率后流量，跨 telemetry 保存取整余数。

## 日/月统计与重置

- 原始采样时间使用 UTC；新增独立 `traffic_timezone`，默认 `Asia/Shanghai`；
- 只持久化每日桶，包含 raw/effective 上下行、chain、hop、revision 和统计时区；
- 月统计由每日桶动态汇总；日桶长期保留；
- 链路详情提供按日 30/90/365 天和按月 12/24 月视图；
- 删除 hop 的数据只在历史 revision 中展示。

“重置流量”创建 checkpoint：链路和当前各 hop 的累计展示从该时刻归零，但不删除 Xray 计数器、
每日桶或自然日/月历史。支持单链和全部链路重置，不支持单 hop 重置。

## 订阅发布

订阅只输出 published revision。普通编辑在新入口得到确认前继续输出最后一个 confirmed revision；
全新 chain 在确认前不进入默认订阅。强制发布会立即改为输出 unconfirmed revision。内部 hop 变化且
入口参数不变时，用户链接保持不变；入口服务器、端口或协议变化后，客户端需刷新稳定的订阅 URL。
同一真实用户在每条链的订阅 UUID 都来自对应 assignment，而不是全局 `users.uuid`。

发布时收集已分配但未纳入订阅的链的原因（未发布有效修订 / 条目构造失败），持久化到快照 `warnings`
（schema v10）并经预览/"重新生成"API 返回，前端提示"部分条目未纳入本次订阅"。`clash` 格式内置
fake-ip DNS，策略含 GEOSITE/GEOIP 规则时另输出 geodata-mode + geox-url，规则在客户端直接生效。

## Panel / Agent 版本同步

Panel 更新后向所有在线 Agent 下发同步到相同版本的更新命令；离线 Agent 重连后立即同步。版本不一致
期间已有数据面继续运行，revision 命令可以入队但不得投递。强制发布不能绕过版本不一致。更新失败
显示 `version_sync_failed` 并允许重试；Panel 更新不等待永久离线 Agent。

版本门控是「命令不可投递」的权威判定（`commandGateBlocked`，`Flush` 与清理任务可达性共用）：
门控期间清理任务不阻塞链状态。`ReconcileAgentVersions` 每 60 秒检查在线且版本不一致的
服务器，尝试投递已排队的目标版本升级命令。已投递的命令超过 10 分钟仍无回执时，复用原命令
重发。没有在途升级命令时，按服务器和目标版本至少间隔 10 分钟补建命令，面板版本变化时重新计时。

## 验收测试

- Planner：增删、替换、重排、协议变化、正向/反向变化、完整重建回退；
- 状态机：正常编辑、离线等待、重启续跑、强制发布、迟到回执、失败、cleanup、服务器删除、
  非法转换拒绝、Agent 重连恢复编排、端点自愈三层保障、degraded↔active 往返、exchange_failed 进出；
- 可靠性：LKG 自动回滚（脏 piece/重叠 piece/共享端点/订阅不切换）、发布 outbox 崩溃补做、sent 超时重发与死信、
  在途窗口满/陈旧槽位回收与背压续投；
- Agent：revision piece 共存、幂等、入口最后切换、清理与 Xray 回滚；
- 流量：绝对值去重、丢帧补差、实例切换、倍率分段、跨日/月、时区和 reset；
- API/前端：预览、提交、强制发布、重试、删除、流量查询、类型检查和生产构建；
- CI 使用 fake Agent 完成编排集成测试，真实多机网络/Xray 保留手工验收脚本。
