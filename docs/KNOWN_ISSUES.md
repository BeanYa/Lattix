# 已知问题与部署边界

本文记录 Lattix 当前明确接受的限制。它们不是安装失败时的临时排障建议，而是部署模型本身的边界。

## Docker 页面更新与镜像版本可能短暂不一致

Docker 模式采用与原生二进制相同的自更新流程：面板从 GitHub Release 下载当前架构的面板二进制，校验 `checksums.txt` 后原子替换容器内程序；页面执行重启时，面板进程退出，由 Compose 的 `restart: unless-stopped` 拉起同一容器。

该流程不会调用 Docker API，也不会拉取或改写 GHCR 镜像。因此：

- 正常的容器停止/启动、进程重启和宿主机重启会保留更新后的程序；
- 删除容器、强制重建容器或迁移部署时，会重新使用 `config/.env` 中指定的镜像版本；
- 重建前如需保持页面更新后的版本，应先把 `LATTIX_VERSION` 改为目标版本，再执行 `docker compose --env-file config/.env pull && docker compose --env-file config/.env up -d`。

这是为了避免挂载 Docker Socket 或安装宿主机 updater 所做的明确取舍。

## Docker 模式不提供宿主机运维能力

Docker 安装只创建 Compose 配置、`config/.env` 和持久数据目录，不安装宿主机版 `latx`，不注册 Lattix systemd unit、cron 或其他服务。BBR、宿主机防火墙、Nginx、系统日志轮转等仍由宿主机管理员负责。

交互安装可以在 Docker 缺失时询问是否安装 Docker Engine 与 Compose 插件；这是唯一可能新增的宿主机服务，且必须由用户明确确认。非交互安装只有显式传入 `--install-docker` 才执行。

## 内置 ACME 需要公网 443 可达

面板内置 ACME 使用 TLS-ALPN-01。Docker 默认只把面板绑定到 `127.0.0.1:8080`，适合由宿主机 Nginx/OpenResty 终止 TLS。若改用面板内置 ACME，必须让公网 TCP 443 映射到容器内面板端口，并确保没有其他服务占用该端口。

使用宿主机 Nginx 反代时不需要启用面板自身 TLS；Nginx 必须转发 `Host`、`X-Forwarded-Proto`、`X-Forwarded-For` 和 WebSocket Upgrade 头。

## 证书路径在宿主机与容器内不同

Docker 部署的证书目录为：

- 宿主机：`/opt/lattix-panel/data/certs/`
- 容器内：`/data/certs/`

设置页和后端使用容器内路径 `/data/certs/<域名>/fullchain.pem` 与 `privkey.pem`。宿主机工具写入证书时必须使用对应的宿主机路径。ACME 缓存持久化在 `/opt/lattix-panel/data/acme-cache/`。

## Release 构建拒绝默认管理员密码

正式（release）构建的面板拒绝以公开已知的默认密码 `lattix-admin` 对外提供服务：未显式
设置 `-admin-pass` / `LATTIX_ADMIN_PASS`，且数据库中没有已落库的 bcrypt 密码（设置页改密
或 `-reset-admin` 产生）时，进程启动即退出并提示设置强密码。dev 构建与本地 e2e 不受限制。

因此仍在使用默认密码的旧安装，应先在设置页改密或运行 `latx reset-admin <新密码>`，否则
升级到带该守卫的 release 后面板将拒绝启动。

## GHCR 镜像必须保持公开

一键 Docker 安装不要求 GitHub Token，依赖 `ghcr.io/beanya/lattix` 可匿名拉取。如果 GitHub Container Package 被改为私有，即使 Release 正常发布，新的匿名 Docker 安装也会失败。

## 城市数据块体积较大

前端的离线国家/城市数据按需加载，但当前生成的数据块约 8 MB（gzip 约 2.3 MB）。
它不阻塞首屏，首次打开服务器国家/城市控件时会产生一次较大的下载。后续可按国家拆分，
源站已为带 hash 的 `/assets/*` 输出一年 immutable 缓存；CDN 或反向代理应遵循该响应头。

## 仅支持 Linux

面板原生包和 Docker 镜像支持 `linux/amd64`、`linux/arm64`。安装脚本不支持 macOS、Windows 或其他内核；Docker Desktop 也不属于正式支持的生产部署环境。

## Agent ≤0.1.22 的 server test journal 导致 ≥0.1.23 启动崩溃（已加迁移）

0.1.23 将服务器测试类别 `international` 更名为 `connectivity`（网络连通性并入国际连通目标），
但 schema_version 未变。≤0.1.22 Agent 执行过服务器测试后落盘的
`/opt/lattix-agent/data/server-test-task.json` 携带旧类别名，在 ≥0.1.23 的
`Payload.Validate()` 下不合法；而 Agent 启动时把 journal 加载失败视为致命错误，于是升级后
进程启动即退出，systemd 因 `StartLimitBurst` 很快放弃拉起（日志表现为
`load server test task: invalid server test journal: %!w(<nil>)`——`%w` 包住 nil 错误的
格式化缺陷掩盖了真实原因，属语义校验失败而非 JSON 损坏）。只升级了二进制、没跑过服务器
测试的节点不受影响；xray 独立运行，代理流量不中断。

注：该格式化缺陷已在当前代码修复（`src/agent/cmd/agent/main.go` 现为
`log.Fatalf("load server test task: %v", err)`），本条目保留作历史记录。

升级脚本已内置兼容性迁移框架（`latx-ag migrate`，注册表随新版 latx-ag 发布）：
`latx-ag update`、install.sh 重装、面板触发的 Agent 自升级三条路径都会在新版 Agent
首次启动前清掉旧格式 journal（未交付的测试结果一并丢弃，面板可重新派发任务）。

已停在崩溃循环的节点（Agent 已是 0.1.23、迁移窗口已错过）二选一手动恢复：

```bash
rm /opt/lattix-agent/data/server-test-task.json && systemctl restart lattix-agent
# 或发布 ≥0.1.24 后：latx-ag update v0.1.24（更新流程自动执行迁移）
```


## 设备识别覆盖范围（事项 26）

- **旧版 Agent**：未在 WS 握手声明 `device_credentials_v1` 的 Agent 不会收到设备专属凭据，其节点也不会出现在设备专属订阅中（快照 warnings 与在线明细覆盖范围会列出），旧用户凭据与旧订阅继续工作；升级 Agent 重连后 Panel 自动重算共享端点并重发布订阅。生产发布同版本分发 Panel/Agent，此状态主要出现在混合升级窗口或开发环境；版本门控下旧 Agent 在升级完成前业务命令本就不投递。
- **第三方外部订阅节点与外部直链出口**：外部订阅节点由第三方提供，无法归属到具体设备或设备凭据；设备身份只在其入口受管凭据处识别，外部节点上的连接/流量仍按原账户记账并如实标注覆盖限制，不按 IP/UA/下载/心跳猜测设备。
- **仅可信中继可见的设备**：当设备真实在线但唯一来源地址是该服务器上游中继（已发布链拓扑）时，客户端地址不可见；系统保留独立设备在线证据并在在线明细解释「连接来自可信中继，客户端地址不可见」，此时可见在线 IP 为 0、在线设备为 1，不把中继地址当客户端 IP，也不猜测其地址。中继拓扑刷新失败时沿用上次可用缓存并退避重试，首次失败仅过滤回环；已发布链拓扑变更需等缓存刷新后生效。
- **SOCKS/HTTP 认证与统计身份**：Xray HTTP Basic 用户名不能含冒号，因此 socks/http 节点与共享链路的设备统计身份/用户名使用 `device_<public_id>[_<chain_id>]`（无冒号、可由共享解析器还原设备/链路），凭据 ID（UUIDv5 派生）单独作为密码；其他协议仍用 `device:<public_id>[:<chain_id>]`。主旧订阅的 socks/http 保持 username=password=用户 UUID（既有行为），设备专属订阅不含主 UUID/令牌/密钥。Xray HTTP inbound 在 `accounts` 为空时会跳过鉴权成为开放代理，Agent 对无业务账号的 socks/http 自动保留/生成一个随机不可猜测的拒绝凭据并在出现真实账号时移除。
- **撤销语义与异步节点应用**：撤销接口成功返回表示设备链接/快照立即失效（404）、在线明细不再展示且撤销已入队权威同步；节点/共享端点凭据由在线 Agent 按单调代际异步应用，离线节点需等重连权威同步后摘除，不承诺立即断开已建立连接。残留连接最长存活到 Xray 关闭，期间按原账户计费但不再计在线设备；失败可重试且命令日志保留错误原因。
- **Agent 重启与旧队列快照**：Agent 在 state 同目录持久化 `sync-state.json`（已应用目标最高代际/摘要/回执缓存，最多 4096 目标）；正常组件生命周期内协调器跨 WS 重连共享，进程重启后持久化队列中的旧代际快照仍被拒绝。无持久化文件（旧状态/首次升级）时按首次应用处理，由随后重连的更高代际权威快照收敛；旧式无代际增量 user.add/remove 在节点已有权威代际后被显式拒绝，面板升级后支持设备凭据的节点只下发权威快照。
- **权威同步代际与容量边界**：节点/共享端点全量期望状态按节点/端点独立成命令并带 `sync_generation`；Agent 拒绝旧代际/同代不同摘要覆盖新撤销，同代同摘要幂等重放。应用层分段同步（`sync_chunks_v1`）资源上限：单载荷 512MiB、单传输 4096 分片、活跃传输 16 个、总暂存 576MiB、暂存 TTL 10 分钟；超过上限显式失败（不截断、不把部分集合当全量）。无该能力的旧 Agent 收到 >16MiB 命令显式 frame-too-large 失败；不会静默丢弃或降级成部分同步。
- **旧 Agent 能力降级队列兼容**：降级重连时，未投递的 `sync_clients`/纯设备命令会显式失败并记录原因，旧 `add/remove_user` 与 `apply_node` 剥离设备字段后保留旧 UUID 语义，含设备身份/路由的共享端点快照取消后以旧格式重建；旧 Agent 不接收设备字段或 `sync.chunk`。升级窗口内请同版本分发 Panel/Agent，并关注命令日志中的 superseded 错误。
- **无法映射的旧连接**：旧主订阅直接建立的连接没有设备身份，在明细中显示为「未识别来源」并计入在线 IP/未识别 IP 数，不按台数推测设备数；切换为设备专属订阅后才会计入对应设备。撤销设备后残留的既有连接可能存活至在线节点应用新权威同步（离线节点需重连）或连接关闭；凭据从节点/共享端点摘除后重连会被拒绝，在线明细立即不再将其计为在线设备但残留连接在线期间仍按原账户计费。
- **仅回环地址的客户端**：Xray OnlineMap 本身忽略 `127.0.0.1`/`::1`（沿用上游语义）且本地面板测试需通过非回环本机地址验证在线；无法识别的 NAT/多宿主出口不会被猜测为已知中继，必要时仍可能使 IP 读数短时偏多，明细会显示真实来源。
