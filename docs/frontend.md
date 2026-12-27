# 前端开发

Lattix 前端位于 `src/frontend/`，使用 Vite、React、TypeScript 与 shadcn/ui，依赖由
Bun 管理。

```bash
cd src/frontend
bun install --frozen-lockfile
bun run dev           # 启动开发服务器
bun run build         # TypeScript 检查并生成生产构建
bun run test          # 运行 vitest 单元测试
bun run lint          # 运行 oxlint
bun run format        # Prettier 格式化
bun run format:check  # Prettier 校验（CI 强制执行）
bun run check:tokens  # 令牌深浅两套 WCAG 2.2 AA 对比度门禁
bun run check:budget  # 构建产物首屏体积预算检查（需先 build）
bun run generate:api  # 由 docs/openapi.yaml 生成 API 类型（src/lib/api-contract.generated.ts）
bun run check:api     # 校验生成的 API 类型与 OpenAPI 定义一致（build 前置步骤）
bun run preview       # 本地预览生产构建
```

生产构建产物位于 `src/frontend/dist/`。发布时，工作流会将其复制到
`src/backend/internal/web/dist/`，再嵌入 Go 面板二进制。

## 结构约定

- 登录后的实际页面壳为 `components/AppShell.tsx`；全局 `UpdateOverlay` 必须在此挂载，负责面板更新进度、重启恢复后的目标版本确认和倒计时整页刷新。关闭失败结果后会恢复监听，以便再次更新。
- `src/lib/` 为跨页共享设施：`use-polling.ts`（统一轮询 hook，支持 SSE topic、可见性、失败退避）、
  `realtime-events.ts`（SSE 单例客户端）、`requester.ts`（HTTP Requester 与 ETag 条件缓存）、
  `panel-lifecycle.ts`（面板状态轮询与重连宽限）、`equality.ts` / `use-content-state.ts`
  （结构共享/内容等价，避免无变化重渲染）、`status.ts`（状态枚举到展示样式/文案的映射）、
  `format.ts`（humanizeBytes/formatBytes/CURRENCIES 等格式化助手）。
- `src/pages/` 每页一个入口组件；较大页面的表单对话框、标签页与配套组件/hook
  拆入同名子目录（`chains/`、`runtime/`、`servers/`、`settings/`、
  `subscription/`、`users/`），入口文件只保留页面骨架。
- 订阅落地页 `pages/Subscription.tsx` 读取 `/api/sub/{token}/info|clients|status`；客户端平台
  标签由 `pages/subscription/client-platforms.ts` 按 iOS/Android/Windows/macOS/Linux/通用
  固定排序（忽略未知平台并去重），`lattixd`/`LattixRelay` 等自定义 scheme 客户端直接跳转
  深链，没有下载包变体的客户端不显示下载入口。

## 实时更新、轮询与性能

- 登录后 `auth-provider.tsx` 启动 `lib/realtime-events.ts`：连接 `GET /api/events`，接收 `snapshot`
  资源版本映射与 `version` 增量事件（仅 `topic`/`version`，无业务载荷）。断线按 1s 起步、上限
  30s 的指数退避重连；连续失败时用 `GET /api/auth/me` 探活，`AUTH_REQUIRED`/401 则停止重连并
  触发统一未授权处理；页面隐藏超过 60s 主动关闭，回到前台立即重连；面板重启导致版本号回退时
  视为新纪元并刷新全部 topic。
- `usePolling(load, requestRef, intervalMs, { topics })`：订阅对应 topic，SSE 健康时收到版本变更后
  200ms 防抖触发一次静默刷新，并把定时兜底间隔放宽到至少 45s（否则保持原间隔）；没有 topics 的
  轮询不受影响。SSE 不可用时无缝回退原轮询间隔；页面隐藏时暂停计时器，回到前台立即补拉；连续失败
  按指数退避（封顶 60s 或基础间隔 2 倍），成功恢复基础间隔。
- `lib/request-state-provider.tsx` 忽略 `display: 'silent'` 的请求事件，避免后台轮询造成全局 loading
  闪烁；`AppShell` 的面板状态使用 5s 轮询 + 连续失败 3 次才进入 OFFLINE 的重连宽限，宽限期内保留
  上次快照并显示重连过渡态，updating/startup/有界重连窗口内不误报 critical 告警。
- `requester.ts` 对标记 `etag: true` 的 GET（server/chain/user/provider/node/orchestration-template/
  subscription 目录与模板/external-subscription 列表等）自动发送 `If-None-Match`，命中 304 时复用
  本地缓存数据（最多 128 条，登出/会话失效清空），并使用 `cache: 'no-store'` 避免浏览器隐式缓存吞掉 304。
- 按需加载与分包：`TrafficStatsDialog`（ECharts）与 `QRDialog`（qrcode）懒加载并带局部 ErrorBoundary/
  重试/加载回退；Vite `manualChunks` 隔离重块；首屏不再加载 1.1 MB Noto 字体，中文使用系统 CJK 栈，
  同时移除未使用的 three/react-globe.gl/gsap/@turf/simplify 依赖。
- 服务器卡片支持拖拽排序（`use-sortable-grid.ts`、`server-card-order.ts`），排序通过
  `POST /api/server/reorder` 持久化到 `servers.sort_order`（0 回退按 id）；卡片组件使用稳定回调与
  memo，拖拽不触发无意义重渲染。
- 链路页 `pages/Chains.tsx` 已合并原概览/详情为统一列表：`chains/ChainRow.tsx` 负责可展开行、
  `HopBackups.tsx` 展示主/备跳堆叠与编排入口，`chains/chain-entries.ts` 聚合链路/独立节点与深链解析，
  `chain-view-session.ts` 仅在浏览器刷新时恢复展开项与滚动位置，`chain-stats.ts` 计算段延迟/今日负载。
- 运行监控 `/run/console` 三个 Tab：Panel 运行、被控统计、服务器体检。被控统计在既有流量概览/趋势/
  配额卡之上新增：
  - **集群连接负载**（`runtime/cluster-load.ts` + `ClusterLoadPanel.tsx`）：数据全部来自现有接口
    （`/api/stats/traffic/overview` 新增只读 `online_connections` / `online_connections_by_server` 与
    `online_devices` / `online_devices_by_server`、`/api/stats/traffic/series`、`/api/server/list`），
    不新增轮询。KPI 明确标注「在线 IP」「在线设备」「单节点 IP」，集群分别按用户+IP、用户+设备去重
    （节点内计数单列，不相加当全局数）；综合负载指数取可用维度中的最高压力（配额使用率、流量倾斜度、
    在线 IP 倾斜度），阈值 `<25` 空闲、`25–54` 正常、`55–79` 偏高、`≥80` 过载；单节点流量或在线 IP
    占比超过 60% 识别为热点；缺失维度不参与，输入做非负/有限值清洗。
  - **Top 服务器图形化**（`runtime/top-servers.ts` + `TopServersPanel.tsx`）：纯 SVG/CSS 堆叠条形图与
    占比环图，展示流量/连接头部节点；tooltip/aria 同时标注单节点「在线 IP」「在线设备」及节点内去重
    口径（不可相加当全局数）；无新增依赖或数据库迁移。
- 用户页（`pages/Users.tsx`、`pages/users/UserCard.tsx`、`pages/users/OnlineDetailDialog.tsx`）：
  卡片并排展示「在线 IP」「在线设备」双读数（真实 0 显示 0；无样本/旧后端显示 —；仅未识别显示
  「— 未识别」，混合显示已识别数量并直标「另有未识别」）并提供在线明细入口；页头仍按账号统计在线用户。
  在线明细仅在管理员打开时请求并按用户/开关清空旧响应（轮询静默、不抢焦点、不反复播报），复用
  对话框：设备按专属订阅识别（复制专属订阅/二维码/改名/撤销默认聚焦取消/生成失败重试）、IP 脱敏
  展示与序号对应、未识别来源、最后活跃/最近上报、新鲜度与覆盖范围说明、空状态引导添加设备；窄屏
  上下布局但双读数仍并排，触控目标 ≥44px、键盘可达、Esc 关闭并回焦；命令面板/看板同步标注 IP 与设备。

## 设计系统与外观

前端只有一套设计语言「液态玻璃」（权威定义见根 `DESIGN.md`，Lattix Liquid
Glass），不再提供设计主题切换；外观模式是唯一可切换维度：

- **深色（默认，夜幕玻璃）** / **浅色（暖纸晚霞玻璃）**：`<html>` 上的 `dark` class，
  `lib/theme.tsx` 持久化到 localStorage（`lattix-theme`），`index.html` 的首屏脚本在渲染
  前应用，避免闪白。
- 令牌层：`src/styles/tokens.css` 定义深浅两套语义令牌（`--panel-ground`、
  `--panel-surface`（半透明玻璃）、`--panel-edge`（卡描边）、`--panel-rule`（内容分隔）、
  `--panel-signal`（铜橙强调）、状态色、字体与圆角阶梯），并新增 `--panel-backdrop`
  （`blur(28px) saturate(140%)`）与 `--panel-popover`（弹层实色）；旧页面的 `--cg-*`
  名称在 `src/styles/panel.css` 中保留为同一套令牌的别名。
- 表面层：`src/styles/panel.css` 提供玻璃原语（`.cg-panel`、`.cg-card`、`.cg-button`、
  `.cg-status` 等共享组件类）与壳层晚霞渐变背景；卡面为半透明表面 + 背景 blur +
  edge 描边 + 20px 圆角。
- 组件层：`src/index.css` 提供页面原语（`.page-shell`、`.page-header`、`.page-title`、
  `.surface-frame`、`.notice`、`.empty-state` 等）与 shadcn 组件的统一外观。
- 新页面必须使用令牌，不得硬编码颜色、圆角或阴影；铜橙只用于当前项、主操作、选中与
  进行中，状态由状态色 + 状态词双表达；深浅两套外观都要检查（`bun run check:tokens`
  为对比度门禁）。
- 字体与图标全部本地打包（`@fontsource-variable/manrope`、`@fontsource-variable/geist`、
  `flag-icons`、`lucide-react`），不依赖外部字体或资源 CDN。
- 应用壳（`components/AppShell.tsx`）：顶部命令栏与左导轨玻璃化外，底部另有玻璃
  停靠栏（dock），承载五个一级入口的图标快捷切换，当前入口有铜橙圆点。

## CDN 与缓存

生产环境可以把面板域名开启 Cloudflare Proxy（橙云），回源到 Lattix 面板。不要把
React 等依赖改成多个公共包 CDN URL：完整 Vite 构建产物版本一致、可回滚，
也不会因某个公共镜像不可用导致页面白屏。

Cloudflare 标准网络覆盖全球，但中国大陆访问属于尽力而为，不承诺境内节点与稳定时延。
如果大陆加速是强 SLA，需使用 Cloudflare China Network（企业方案，按要求完成备案），
或另设境内 CDN。以下源站缓存策略对 Cloudflare 标准网络与 China Network 都适用。

源站已经输出以下缓存语义，CDN 应选择“遵循源站 Cache-Control”：

| 路径 | CDN 行为 | 源站缓存头 |
| --- | --- | --- |
| `/assets/*` | 缓存并启用 Brotli/Gzip、HTTP/2/3 | `public, max-age=31536000, immutable` |
| `/`, SPA 路由及 `index.html` | 每次重新验证 | `no-cache` |
| `/api/*`、`/sub/*` | 不做公共缓存，直接回源；高频只读列表支持 ETag/304 与 gzip | 订阅公开 API 为 `private, no-store`；列表响应可带弱 ETag |
| `/api/events` | SSE 透传，关闭代理缓冲并放宽读超时 | `text/event-stream`、`no-cache, no-transform`、`X-Accel-Buffering: no` |
| `/api/agent/ws` | WebSocket 透传 | 不缓存 |

Cloudflare Dashboard 建议配置：

1. DNS 中为面板域名开启 Proxy status。
2. 新建最高优先级 Cache Rule：URI Path starts with `/assets/`，Cache eligibility 设为
   Eligible for cache，Edge TTL 使用源站 Cache-Control；开启 Tiered Cache、Brotli 与 HTTP/3。
3. 新建 Bypass Cache Rule：URI Path starts with `/api/` OR `/sub/`。不要对这两个路径
   使用 Cache Everything。
4. 其他路径保持默认缓存行为；HTML 的 `no-cache` 会保证面板升级后及时获取新入口文件。
5. Network 中启用 WebSockets，确保 `/api/agent/ws` 正常透传；`/api/events` 为长连接 SSE，
   反代/CDN 需关闭响应缓冲并允许长读超时（源站已发送 `X-Accel-Buffering: no`，Nginx 仍建议
   显式 `proxy_buffering off` 并将 `proxy_read_timeout` 设为 ≥ 1h 或 0）。

不要为 `/sub/*` 配置“忽略源站强制缓存”。订阅地址本身是凭证，公开边缘缓存会造成
用户数据泄露。城市数据、字体、3D 与图表依赖都位于带内容哈希的 `/assets/*` 下，首次
下载后可长期复用；新版本文件名变化时会自然换新，无需清理旧缓存。

## PWA（安装到桌面）

- `public/manifest.webmanifest`：Lattix 身份、`start_url=/board`、`scope=/`、standalone、
  深浅色主题色、192/512 普通与 maskable PNG 图标，以及控制台/服务器/链路三个快捷入口。
- `public/sw.js`：无依赖 Service Worker。只预缓存静态壳、`/assets/*` 与图标；明确
  绕过 `/api/*` 和 `/sub/*`（含订阅落地页与客户端下载），导航 network-first、静态
  cache-first，activate 删除旧 `lattix-pwa-*` cache。预缓存资源变化时手动递增
  `CACHE_VERSION`；当前不 `skipWaiting`，新 Worker 在旧客户端关闭后生效。
- `src/lib/pwa.ts`：`beforeinstallprompt` 全局捕获、iOS/iPadOS 识别、四种安装引导状态与
  生产环境 Service Worker 注册；`src/pages/settings/SystemMaintenancePanel.tsx` 的
  “安装到桌面/APP”卡复用该 hook。
- 仅生产构建注册 Service Worker；开发服务器（Vite）不注册，避免缓存未哈希模块。
- 后端 `spaHandler` 为 `/manifest.webmanifest` 输出 `application/manifest+json`，为
  `/sw.js` 输出 `text/javascript` 与 `Service-Worker-Allowed: /`；二者沿用 `no-cache`。
- 安装入口不是安装本身：浏览器不支持 `beforeinstallprompt`（Safari/Firefox）时卡片只显示
  分享菜单/浏览器菜单指引；PWA 壳可离线加载，但面板数据仍需联网。
