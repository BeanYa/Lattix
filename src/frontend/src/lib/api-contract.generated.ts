export interface paths {
    "/api/auth/login": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description Browser login requires a same-origin `Origin` header, or a same-origin
         *     `Referer` when `Origin` is absent. The source host must match the HTTP
         *     `Host`; requests received over HTTPS must also use an HTTPS source URL.
         */
        post: operations["authLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/auth/logout": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["authLogout"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/auth/me": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["authMe"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/dashboard/get": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["dashboardGet"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/events": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 服务端事件流（SSE，text/event-stream）：登录后建立长连接，连接建立立即发送
         *     当前资源版本快照事件 `snapshot`（data 为各资源域版本号映射），随后资源域
         *     变更时推送精简 `version` 事件（data 仅 {"topic": "...", "version": N}），
         *     每 25 秒发送 `: keepalive` 注释心跳防反代断连；绕过 gzip 压缩实时 flush。
         */
        get: operations["eventsStream"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 高频只读列表：响应携带基于 data 计算的弱 ETag；请求头 If-None-Match 命中时
         *     返回 304 Not Modified 空响应体（与 gzip 压缩兼容）。
         */
        get: operations["serverList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/list-metric-samples": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverListMetricSamples"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/get-metric-history": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverGetMetricHistory"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/list-commands": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverListCommands"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/get-test": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverGetTest"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/catalog-probes": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 三网目录测速统计（§三网测速，服务器卡片轮询）：面板按「测速省市」设置从
         *     CDN 目录推导目标并随 latency.probe 轮次下发；此处返回各服务器到目录目标
         *     （省市 × 电信/联通/移动）的最新 TCP 握手 RTT（失败样本 latency_ms 为 null）、
         *     统计窗口内丢包率（失败样本占比；无样本为 null）与样本数，以及最近约 1 小时
         *     内至多 12 轮结果 rounds（时间升序，末位即最新轮；latency_ms 为 null 表示该轮
         *     失败/超时），供卡片色块条展示多次测速结果。servers 只含新鲜窗口内有样本的
         *     服务器（键为服务器 ID 十进制字符串）。
         */
        get: operations["serverCatalogProbes"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/inspections": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 服务器周体检汇总（§server-testing，运行监控页轮询）：仅直连机型参与。
         *     面板复用 server-test 原子任务，每周（或首次连上/重连且超过 7 天）自动执行
         *     ip_quality、tcp_ipv4、connectivity 三类并保存紧凑摘要；latest 为最近一次
         *     体检尝试（含失败/在途），history 为最近 8 次。summary 内另含完成时刻的
         *     三网测速快照（catalog_probes）。NAT 机型不出现在 items 中。
         */
        get: operations["serverInspections"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/run-test": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverRunTest"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server-test/catalog-status": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverTestCatalogStatus"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server-test/refresh-catalog": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverTestRefreshCatalog"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/parse-link": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 解析外部直链（vless://、vmess://、trojan://、ss://、socks://、http://）为服务器
         *     协议表单字段（新增/编辑服务器对话框：点击「解析」自动填写），不落库。响应 data
         *     含 name、protocol、address、port、transport 摘要与 exit（完整外部出口规格，含凭据，
         *     用于表单回填）；不可解析或协议不支持时返回 400。
         */
        post: operations["serverParseLink"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 响应 data 含 server、bootstrap_token、install_command 与 install_insecure（boolean）；
         *     install_insecure 为 true 表示安装命令走明文公网链路（面板地址为 http 且 host 非回环/私网，
         *     域名按公网保守处理），Agent 控制流量明文传输，token 可嗅探、命令可伪造。
         *     kind=external（未托管外部直链节点）时不返回安装命令：bootstrap_token 与
         *     install_command 为空串，机器类型固定为仅出口档 NAT。外部节点的协议参数由
         *     external_exit（协议表单，优先）或 external_link（分享链接解析）提供；两者都可
         *     为空（服务器表单没有必填项），别名留空按 host:port 派生，国家/地区可空。
         */
        post: operations["serverCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 更新服务器信息与公网地址，并支持 direct / nat / external 三种服务器类型及 NAT 可用端口段的互相转换。
         *     当 kind=external→managed 时返回 bootstrap_token、install_command 与 install_insecure。
         *     当类型或可用端口段变化时，对受影响链路自动执行 TryExchange，并在响应中返回 exchange 汇总；
         *     无法自动适配的链路会转换到 exchange_failed（「转换失败」）。
         */
        post: operations["serverUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/reorder": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description 按给定 server_ids 持久化服务器卡片显示顺序；仅重排传入 ID 占据的槽位，未包含的服务器保持原有相对顺序。 */
        post: operations["serverReorder"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/confirm-renewal": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverConfirmRenewal"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/billing/stats": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["billingStats"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/billing/stats/estimated": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["billingStatsEstimated"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/rotate-token": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description 响应 data 字段同 serverCreate（server、bootstrap_token、install_command、install_insecure）。 */
        post: operations["serverRotateToken"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/repair": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverRepair"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/cleanup-xray": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverCleanupXray"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/rebuild-xray": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverRebuildXray"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/upgrade-xray": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverUpgradeXray"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/upgrade-agent": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["serverUpgradeAgent"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/server/list-release-versions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["serverListReleaseVersions"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/provider/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["providerList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/provider/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["providerCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/provider/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["providerUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/provider/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["providerDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/exchange-rate/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["exchangeRateList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/exchange-rate/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["exchangeRateRefresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/exchange-rate/save-custom": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["exchangeRateSaveCustom"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/exchange-rate/delete-custom": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["exchangeRateDeleteCustom"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/node/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["nodeList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/node/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["nodeCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/node/retry": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["nodeRetry"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/node/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["nodeDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/node/share-link": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 导出指定用户视角下单机节点的分享链接（与订阅交付一致的协议 URI）；
         *     链路出口节点只能经链路消费，不单独导出。
         */
        get: operations["nodeShareLink"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["chainList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["chainCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/edit": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Creates a desired revision for ordered 1-4 hop topology and deploys changed pieces exit-to-entry. */
        post: operations["chainEdit"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/force-publish": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Immediately promotes the desired revision as unconfirmed; queued Agent tasks continue without rollback. */
        post: operations["chainForcePublish"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/set-traffic-multiplier": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["chainSetTrafficMultiplier"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/reset-traffic": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["chainResetTraffic"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/get-traffic-history": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["chainGetTrafficHistory"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/get-stats": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 链路一览统计（全量链路一次取齐）：每链段探测明细（跳间 TCP 握手 RTT，
         *     失败样本 latency_ms 为 null）、链路总延迟（各段之和；任一段缺新鲜样本时为 null）
         *     与今日流量（流量统计时区口径，含原始与折算字节）；今日合计为各链折算口径之和。
         */
        get: operations["chainGetStats"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/share-link": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 导出指定用户视角下链路的分享链接：以已发布修订快照为准，入口地址/端口 +
         *     出口业务协议参数 + 用户订阅凭据，与订阅交付一致。
         */
        get: operations["chainShareLink"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/retry": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["chainRetry"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["chainDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/switch-hop": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 切换链路指定跳位（seq，0 基）至目标候选服务器（server_id），复用差分 Revision Planner
         *     执行 Make-Before-Break 编排并记录 manual_switch 审计事件与告警。
         */
        post: operations["chainSwitchHop"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/hop-orchestration/save": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 保存一个跳位的自动编排图（整图替换；空节点=删除该跳编排）。服务端校验
         *     DAG/回切环/触发唯一性/优先级/当前服务器在图中；链路有在途修订时拒绝。
         */
        post: operations["chainHopOrchestrationSave"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/orchestration-template/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["orchestrationTemplateList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/orchestration-template/preview": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Preview a save, or pass operation=delete and id to preview detach without update validation. Returns a proof of the revision and affected hop operations. */
        post: operations["orchestrationTemplatePreview"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/orchestration-template/save": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Existing templates require revision and preview_proof from a successful save preview. Missing or changed proof returns CONFLICT before mutation; re-preview and explicitly confirm again. */
        post: operations["orchestrationTemplateSave"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/chain/orchestration-template/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Requires the revision and preview_proof from a delete preview. Detaches materialized graphs even if linked chains are applying or the source graph is invalid. A changed revision or affected hop set returns CONFLICT before mutation. */
        post: operations["orchestrationTemplateDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["userList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 创建真实用户；chain_ids 为直接链路分配，每项生成独立 access_uuid。
         *     试用用户：is_trial=true 时必须设置有效期（duration_days 自生效时刻起算的天数，
         *     精确到秒；或 expires_at，二者二选一），到期后由生命周期扫描自动删除；
         *     traffic_limit 强制执行，用尽只停用（quota_exhausted）不删除，可流量重置恢复；
         *     effective_at（RFC3339，省略=立即生效）。
         */
        post: operations["userCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["userUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/set-nodes": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 完整替换期望分配。node_ids 保留独立节点兼容；chain_ids 是用户与链的直接多对多分配。
         *     未变化的链分配保留 access_uuid，新增分配生成新凭证并重算共享入口。
         */
        post: operations["userSetNodes"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/set-external-subscriptions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 整表替换用户引入的外部订阅及其模式（叠加 stack / 并入 merge / 附加 nodes）。
         *     保存后重发布该用户的订阅快照。
         */
        post: operations["userSetExternalSubscriptions"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["userDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/sub-settings": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 更新用户级订阅设置。expires_at / effective_at 均可省略（不变）或传 null
         *     （expires_at=清除为长期；effective_at=立即生效）；推迟 effective_at 到未来
         *     即转未生效态并扇出摘除，到点由生命周期扫描激活。
         */
        post: operations["userSubSettings"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/sub-visibility": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** @description 读取用户可选的订阅内容与已隐藏项。 */
        get: operations["userSubscriptionVisibility"];
        put?: never;
        /** @description 提交用户的完整隐藏项列表（user_id、hidden_ids），并进入该用户的订阅发布队列。 */
        post: operations["userUpdateSubscriptionVisibility"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/sub-publication-jobs": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["userSubscriptionPublicationJobs"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/traffic-history": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["userTrafficHistory"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/regenerate-subscription": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["userRegenerateSubscription"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/regenerate-all-subscriptions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 触发全部用户的订阅快照重发布。与批量模板指派同构：发布转异步，观察先登记
         *     全部用户再入队，由 regenerator 完成回调推进百分比并收口；单个用户发布失败
         *     计入观察警告，不阻断其余用户。data.user_count 为登记的用户数。
         */
        post: operations["userRegenerateAllSubscriptions"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/reset-subscription-token": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["userResetSubscriptionToken"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/reset-traffic": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 手动重置用户当期流量（§9）：归档并清零用量（traffic_history 留痕）；
         *     因流量配额停权（quota_exhausted）的用户立即恢复——扇出 add_user 并重发布订阅
         *     （多重停权时仅解除配额侧）；未停权用户仅清零用量并重发布（userinfo 头更新）。
         */
        post: operations["userResetTraffic"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/subscription-preview": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["userSubscriptionPreview"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/online-detail": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * @description 读取用户在线明细（管理员权限）：设备及其脱敏 IP/节点/最后活跃时间、未识别来源、
         *     数据新鲜度与覆盖范围。来源 IP 仅在后端脱敏后返回，不返回明文；列表接口不返回来源明细。
         */
        get: operations["userOnlineDetail"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/device/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 为用户新增命名设备，返回专属订阅地址（独立令牌）与设备公开信息；不下发无设备凭据能力的旧 Agent。
         *     凭据下发/命令入队失败时设备仍落库（201），DTO 的 `sync_error` 显式记录可重试状态，成功重试后清除（Agent 重连会执行权威同步补偿下发）。
         */
        post: operations["userDeviceCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/device/rename": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description 修改设备显示名（不改身份/凭据/订阅令牌）。 */
        post: operations["userDeviceRename"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/device/revoke": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * @description 撤销设备：清空专属订阅快照并使设备链接立即失效（404）；节点与共享端点凭据下发是异步命令，
         *     在线 Agent 逐节点/端点应用（带单调代际拒绝旧同步），离线节点等待重连权威同步后摘除。
         *     接口可靠返回失败并保留可重试状态；已建立的残留连接最长存活到 Xray 关闭（不承诺立即断连），
         *     期间仍按原账户计费但不再计为在线设备。
         */
        post: operations["userDeviceRevoke"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/user/device/regenerate": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description 重试设备专属订阅快照生成，并重试设备凭据权威下发（失败时保留 `sync_error` 并返回错误）。 */
        post: operations["userDeviceRegenerate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/categories": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["subscriptionCategoryList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/templates": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["subscriptionTemplateList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/save": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateSave"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/clone": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateClone"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateRefresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/assign": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateAssign"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/unassign": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateUnassign"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/unforce": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["subscriptionTemplateUnforce"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/subscription/template/default": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["subscriptionTemplateDefaultGet"];
        put?: never;
        post: operations["subscriptionTemplateDefaultSave"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["externalSubscriptionList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["externalSubscriptionCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["externalSubscriptionUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["externalSubscriptionDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/sync": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["externalSubscriptionSync"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/external-subscription/chains": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["externalSubscriptionChains"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/link-group/list": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["linkGroupList"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/link-group/create": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["linkGroupCreate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/link-group/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["linkGroupUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/link-group/delete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["linkGroupDelete"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/setting/get": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["settingGet"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/setting/sub": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["settingSubGet"];
        put?: never;
        post: operations["settingSubUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/setting/update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["settingUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/setting/change-password": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["settingChangePassword"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/setting/test-alerts": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["settingTestAlerts"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/restart": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["panelRestart"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/state": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["panelState"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/runtime": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["panelRuntime"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/get-version": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["panelGetVersion"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/start-update": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["panelStartUpdate"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/panel/get-update-status": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["panelGetUpdateStatus"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/observe-task/get": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** 查询旁路观察进度 */
        get: operations["observeTaskGet"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/backup/download": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["backupDownload"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/log/list-operations": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["logListOperations"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/log/clear-operations": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["logClearOperations"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/log/list-requests": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["logListRequests"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/log/clear-requests": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["logClearRequests"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/stats/traffic/overview": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["statsTrafficOverview"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/stats/traffic/series": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["statsTrafficSeries"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/stats/traffic/breakdown": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["statsTrafficBreakdown"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/stats/traffic/server-history": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["statsTrafficServerHistory"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/api/stats/errors/summary": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["statsErrorsSummary"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
}
export type webhooks = Record<string, never>;
export interface components {
    schemas: {
        MessageID: string;
        CertInfo: {
            common_name: string;
            /** @default [] */
            dns_names: string[];
            /** Format: date-time */
            not_after: string;
            expired: boolean;
        };
        VirtualConfig: {
            protocol: string;
            port?: number;
            flow?: string;
            network?: string;
            security?: string;
            service_name?: string;
            path?: string;
            mode?: string;
            host?: string;
            method?: string;
            fingerprint?: string;
            encryption?: string;
            cipher?: string;
            cert_mode?: string;
            tls_domain?: string;
            obfs_password?: string;
            up_mbps?: number;
            down_mbps?: number;
            port_hop?: string;
            template: {
                [key: string]: unknown;
            };
        };
        /** @enum {string} */
        CommandStatus: "queued" | "sent" | "acked" | "failed" | "abandoned";
        AgentSettings: {
            /** @description Read-only to clients; panel increments it when saving. */
            revision: number;
            reconnect: {
                /**
                 * @default infinite
                 * @enum {string}
                 */
                mode: "infinite" | "limited";
                /** @default 10 */
                max_retries: number;
            };
            telemetry: {
                /** @default 60 */
                interval_seconds: number;
            };
            drift_detection: {
                /** @default 15 */
                interval_seconds: number;
            };
        };
        /** @description Existing panel fields plus the complete global Agent settings object. */
        SettingUpdateRequest: {
            /**
             * @description IANA timezone used for chain traffic day/month bucket boundaries.
             * @default Asia/Shanghai
             */
            traffic_timezone: string;
            server_settings?: {
                /**
                 * @description 面板级默认 xray 版本（latest 或 vX.Y.Z）；服务器可单独覆盖。
                 * @default latest
                 */
                xray_version: string | null;
            };
            agent?: components["schemas"]["AgentSettings"];
            release_inspection?: components["schemas"]["ReleaseInspectionSettings"];
            billing_inspection?: components["schemas"]["InspectionSchedule"];
            exchange_rate_inspection?: components["schemas"]["InspectionSchedule"];
            reporting_currency?: components["schemas"]["Currency"];
        } & {
            [key: string]: unknown;
        };
        /**
         * @description Supported ISO 4217 currency code.
         * @enum {string}
         */
        Currency: "AUD" | "BRL" | "CAD" | "CHF" | "CNY" | "CZK" | "DKK" | "EUR" | "GBP" | "HKD" | "HUF" | "IDR" | "ILS" | "INR" | "ISK" | "JPY" | "KRW" | "MXN" | "MYR" | "NOK" | "NZD" | "PHP" | "PLN" | "RON" | "SEK" | "SGD" | "THB" | "TRY" | "USD" | "ZAR";
        BillingInput: {
            /** @default false */
            enabled: boolean;
            provider_id?: number;
            /** @description Original price in the currency's minor unit. */
            amount_minor?: number;
            currency?: components["schemas"]["Currency"];
            /** Format: date */
            service_started_on?: string;
            interval_count?: number;
            /** @enum {string} */
            interval_unit?: "day" | "month" | "year";
            /** Format: date */
            next_renewal_on?: string;
        };
        ConvertedCost: {
            /** @description Converted value in the reporting currency's minor unit. */
            amount_minor: number;
            currency: components["schemas"]["Currency"];
            /** @description Public cache date; empty for an identity conversion. */
            rate_date: string;
            /** @enum {string} */
            source: "identity" | "frankfurter" | "custom_anchor";
            /** @description Present for custom_anchor results. */
            anchor_currency?: string;
        };
        /** @description Server billing data. Public conversion is always attempted; custom conversion is present only when an enabled anchor target matches the reporting currency. */
        BillingProfile: {
            enabled?: boolean;
            amount_minor?: number;
            currency?: components["schemas"]["Currency"];
            public_converted?: components["schemas"]["ConvertedCost"];
            custom_converted?: components["schemas"]["ConvertedCost"];
        };
        /** @enum {string} */
        BillingStatsGranularity: "day" | "month" | "year";
        /**
         * @default custom
         * @enum {string}
         */
        BillingStatsRateMode: "public" | "custom";
        /** @description Per-server cost series aligned with BillingActualStats.periods. Day granularity labels are YYYY-MM-DD, month YYYY-MM, year YYYY. Costs are in the reporting currency minor unit, rounded per cell; custom arrays are present when custom_available and rate_mode=custom. */
        BillingActualServerStats: {
            server_id: number;
            alias: string;
            /** @description ISO 3166-1 alpha-2. */
            country_code: string;
            location: string;
            currency: components["schemas"]["Currency"];
            /** @description Original price in the server currency minor unit. */
            amount_minor: number;
            interval_count: number;
            /** @enum {string} */
            interval_unit: "day" | "month" | "year";
            /** Format: date */
            service_started_on: string;
            /** @description Billing lifecycle status. */
            status: string;
            /** @description Days of service inside the requested range. */
            days_active: number;
            /** @description Public daily cost in reporting minor unit. */
            daily_minor: number;
            /** @description Custom daily cost; present when the server has a custom conversion. */
            daily_custom_minor?: number;
            actual_costs_public: number[];
            /** @description Present for every server when custom_available and rate_mode=custom; equals actual_costs_public for servers without a custom conversion. */
            actual_costs_custom?: number[];
        };
        /** @description Cost statistics for servers with statistical billing enabled, prorated per day over the requested range and converted to the reporting currency. */
        BillingActualStats: {
            reporting_currency: components["schemas"]["Currency"];
            granularity: components["schemas"]["BillingStatsGranularity"];
            /** Format: date */
            from: string;
            /** Format: date */
            to: string;
            rate_mode: components["schemas"]["BillingStatsRateMode"];
            /** @description Public exchange rate cache date; empty when no conversion was needed. */
            rate_date?: string;
            /** @description True when at least one server's custom conversion differs from its public conversion; independent of rate_mode. */
            custom_available: boolean;
            /** @description Every calendar period covering from/to. */
            periods: string[];
            /** @description Servers with billing enabled */
            servers: components["schemas"]["BillingActualServerStats"][];
            /** @description Per-period sum of actual_costs_public. */
            actual_totals_public: number[];
            /** @description Present when custom_available and rate_mode=custom. */
            actual_totals_custom?: number[];
        };
        /** @description Per-server estimated cost series aligned with BillingEstimatedStats.periods, computed in the 12-month/30-day convention (daily cost = price per interval days, month = daily x 30, year = daily x 360; a period cell is daily cost times its in-range days, with full months at 30 and full years at 360) regardless of service dates. Costs are in the reporting currency minor unit, rounded per cell; custom arrays are present when custom_available and rate_mode=custom. */
        BillingEstimatedServerStats: {
            server_id: number;
            alias: string;
            /** @description ISO 3166-1 alpha-2. */
            country_code: string;
            location: string;
            currency: components["schemas"]["Currency"];
            /** @description Original price in the server currency minor unit. */
            amount_minor: number;
            interval_count: number;
            /** @enum {string} */
            interval_unit: "day" | "month" | "year";
            /** Format: date */
            service_started_on: string;
            /** @description Billing lifecycle status. */
            status: string;
            /** @description Days in the requested range (constant for every server). */
            days_active: number;
            /** @description Public daily cost in reporting minor unit (year-paid = price/360 */
            daily_minor: number;
            /** @description Custom daily cost; present when the server has a custom conversion. */
            daily_custom_minor?: number;
            /** @description Public monthly cost in reporting minor unit (= daily x 30). */
            monthly_minor: number;
            /** @description Public annual cost in reporting minor unit (= daily x 360). */
            annual_minor: number;
            /** @description Custom monthly cost; present when the server has a custom conversion. */
            monthly_custom_minor?: number;
            /** @description Custom annual cost; present when the server has a custom conversion. */
            annual_custom_minor?: number;
            estimated_costs_public: number[];
            /** @description Present for every server when custom_available and rate_mode=custom; equals estimated_costs_public for servers without a custom conversion. */
            estimated_costs_custom?: number[];
        };
        /** @description Projected cost statistics for non-expired servers with statistical billing enabled, estimated as daily cost times in-range days per period (12-month/30-day convention; range cost = annual x full years + monthly x full months + daily x remaining days) and converted to the reporting currency. */
        BillingEstimatedStats: {
            reporting_currency: components["schemas"]["Currency"];
            granularity: components["schemas"]["BillingStatsGranularity"];
            /** Format: date */
            from: string;
            /** Format: date */
            to: string;
            rate_mode: components["schemas"]["BillingStatsRateMode"];
            /** @description Public exchange rate cache date; empty when no conversion was needed. */
            rate_date?: string;
            /** @description True when at least one server's custom conversion differs from its public conversion; independent of rate_mode. */
            custom_available: boolean;
            /** @description Every calendar period covering from/to. */
            periods: string[];
            /** @description Non-expired servers with billing enabled */
            servers: components["schemas"]["BillingEstimatedServerStats"][];
            /** @description Per-period sum of estimated_costs_public. */
            estimated_totals_public: number[];
            /** @description Present when custom_available and rate_mode=custom. */
            estimated_totals_custom?: number[];
        };
        TrafficPlanInput: {
            /** @description Decimal bytes; null means unlimited. */
            quota_bytes: number | null;
            /** @enum {string} */
            accounting_mode: "outbound" | "bidirectional" | "max";
            /** Format: date */
            reset_anchor_on: string;
            reset_count: number;
            /** @enum {string} */
            reset_unit: "day" | "month" | "year";
        };
        ConfirmRenewalRequest: {
            server_id: number;
            /**
             * Format: date
             * @description Must be later than today in the panel timezone.
             */
            next_renewal_on: string;
        };
        PortRange: {
            pub_start: number;
            pub_end: number;
            listen_start?: number;
            listen_end?: number;
        };
        /** @description Panel-editable server fields. Only the declared fields are validated here; extra fields follow existing RPC semantics. */
        ServerUpdateRequest: {
            server_id: number;
            /** @description Managed servers require a non-empty alias; external servers derive one from host:port when empty. */
            alias?: string;
            /** @description Default public address. Must be a member of addresses when addresses is provided; required non-empty for NAT machines. */
            address?: string;
            /** @description Optional full replacement of the public address list. Omitted keeps legacy semantics (only address is maintained). When provided, address must be a member. */
            addresses?: string[];
            /**
             * @description Switch between managed Agent server and unmanaged external exit.
             * @enum {string}
             */
            kind?: "managed" | "external";
            /**
             * @description Switch between direct IP and NAT (only applicable when kind resolves to managed).
             * @enum {string}
             */
            machine_type?: "direct" | "nat";
            /** @description Optional full replacement of NAT available port ranges (omitted keeps existing ranges; empty/null converts NAT to exit-only or direct). */
            allowed_ports?: components["schemas"]["PortRange"][] | null;
            tags?: string[];
            country_code?: string;
            location?: string;
            billing?: components["schemas"]["BillingInput"];
            traffic_plan?: components["schemas"]["TrafficPlanInput"];
            /** @description Only for kind=external servers; optional share link used to parse (and store) the external exit spec. Ignored when external_exit is provided. */
            external_link?: string;
            /** @description Only for kind=external servers; manual protocol form (protocol/address/port/credentials/transport/security). Changing it while a chain references the server is rejected with CONFLICT. */
            external_exit?: {
                [key: string]: unknown;
            };
            /** @description 非直连（大陆不可直连），Ban 告警巡检跳过。 */
            non_direct?: boolean;
            custom_settings?: {
                [key: string]: unknown;
            };
        } & {
            [key: string]: unknown;
        };
        ServerReorderRequest: {
            /** @description Ordered list of server IDs whose display positions should be updated. */
            server_ids: number[];
        };
        /** @description Reference to one chain hop server. Response-side chain hops carry the same address field (empty string means following the server default address). */
        ChainHopRef: {
            server_id: number;
            /** @description Optional selected public address for this hop. Empty or omitted follows the server default address; a non-empty value must be one of the server's addresses ∪ {address, learned_addr}, otherwise the request is rejected with 400. */
            address?: string;
        };
        /** @description Ordered hop topology (entry / 0-2 middle / exit) plus the exit-side service node form. Only hop references are validated here; the node form follows the existing RPC semantics. */
        ChainCreateRequest: {
            /** @description Optional per-hop writes. An empty list clears all graphs. An empty graph clears its hop. */
            orchestrations?: components["schemas"]["OrchestrationDraft"][];
            name: string;
            hops?: components["schemas"]["ChainHopRef"][];
            entry?: components["schemas"]["ChainHopRef"];
            middle?: components["schemas"]["ChainHopRef"][];
            exit?: components["schemas"]["ChainHopRef"];
            entry_port?: number;
            node?: {
                [key: string]: unknown;
            };
            /** @description Optional entry protocol block (P4). When present, the entry hop terminates a vless+reality shared endpoint independent of the exit protocol; v1 only supports vless entry with hysteria/vless exits on multi-hop chains. */
            entry_node?: {
                [key: string]: unknown;
            };
            traffic_multiplier?: string;
        } & {
            [key: string]: unknown;
        };
        /** @description Same hop semantics as ChainCreateRequest; creates a desired revision for the target chain. */
        ChainEditRequest: {
            /** @description Optional per-hop writes. An empty list clears all graphs. An empty graph clears its hop. */
            orchestrations?: components["schemas"]["OrchestrationDraft"][];
            chain_id: number;
            name: string;
            hops: components["schemas"]["ChainHopRef"][];
            entry_port?: number;
            node?: {
                [key: string]: unknown;
            };
            /** @description Optional entry protocol block (P4). Same semantics as ChainCreateRequest.entry_node; omitted keeps the end-to-end topology. */
            entry_node?: {
                [key: string]: unknown;
            };
            traffic_multiplier?: string;
        } & {
            [key: string]: unknown;
        };
        OrchestrationGraph: {
            nodes: components["schemas"]["HopOrchestrationNodeInput"][];
            edges: {
                from: number;
                to: number;
            }[];
        };
        OrchestrationParamOverride: {
            server_id: number;
            /** @description Omit to inherit. An empty string selects the default server address. */
            address?: string;
            /** @description Omit to inherit. Zero explicitly selects automatic allocation. */
            listen_port?: number;
        };
        OrchestrationDraft: components["schemas"]["OrchestrationGraph"] & {
            seq: number;
            template_id?: number;
            /** @description Source revision of the submitted graph. For hop DTOs use template_source_revision rather than the last acknowledged template_revision. */
            template_revision?: number;
            overrides?: components["schemas"]["OrchestrationParamOverride"][];
        };
        /** @description Flattened into each linked hop orchestration DTO. Source and acknowledged revisions differ while synchronization is pending. */
        OrchestrationBinding: {
            template_id: number;
            template_name: string;
            /** @description Last acknowledged template revision. */
            template_revision: number;
            /** @description Revision of the materialized graph; pending target revision or acknowledged revision when settled. */
            template_source_revision: number;
            overrides: components["schemas"]["OrchestrationParamOverride"][];
            template_sync_pending?: boolean;
        };
        OrchestrationTemplatePreviewRequest: components["schemas"]["OrchestrationTemplateSaveRequest"] | {
            id: number;
            /** @enum {string} */
            operation: "delete";
        };
        OrchestrationTemplatePreview: {
            revision: number;
            /** @description Opaque concurrency checksum of the requested operation and current impacts. Not an authorization token. */
            preview_proof: string;
            affected_chains: components["schemas"]["OrchestrationTemplateImpact"][];
        };
        OrchestrationTemplateSaveRequest: components["schemas"]["OrchestrationGraph"] & {
            id?: number;
            name: string;
            /** @description Required when editing an existing template. */
            revision?: number;
            /** @description Required for existing-template save; obtain from save preview. Omit for create and preview. */
            preview_proof?: string;
        };
        OrchestrationTemplate: components["schemas"]["OrchestrationTemplateSaveRequest"] & {
            id: number;
            revision: number;
            /** @description Number of distinct linked chains. */
            usage_count: number;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            updated_at: string;
        };
        OrchestrationTemplateDeleteRequest: {
            id: number;
            revision: number;
            preview_proof: string;
        };
        OrchestrationTemplateImpact: {
            chain_id: number;
            chain_name: string;
            seq: number;
            redeploy: boolean;
        };
        /**
         * @description 编排图节点。kind=server 需 server_id（可选 address/listen_port 覆盖）；
         *     kind=trigger 需 subject/action（0-9999 的 priority，0=自动；自动类型序
         *     root < ban_suspected < ban_banned < agent_offline < traffic_load）。
         *     agent_offline 触发器需 config.timeout_value/timeout_unit（默认 5 minute，
         *     换算后总时长 10 秒~24 小时）；traffic_load 触发器需 config.threshold_value/
         *     threshold_unit（percent 默认 80%，(0,100]；GB/TB 为正数，<=1000000）。
         *     percent 阈值需服务器流量计划已设置 quota_bytes，未设置时运行期不触发。
         *     节点以 server→trigger→server 交替连线，唯一允许的环是经触发器回到根。
         */
        HopOrchestrationNodeInput: {
            /** @enum {string} */
            kind: "server" | "trigger";
            server_id?: number;
            is_root?: boolean;
            address?: string;
            listen_port?: number;
            /** @enum {string} */
            subject?: "self" | "root";
            /** @enum {string} */
            action?: "ban_suspected" | "ban_banned" | "agent_offline" | "traffic_load" | "recovered";
            priority?: number;
            config?: components["schemas"]["HopOrchestrationTriggerConfig"];
        };
        /**
         * @description 触发器配置 JSON（持久化于 chain_hop_graph_nodes.trigger_config）。仅
         *     agent_offline 使用 timeout_* 字段（默认 5 minute，总时长 10s~24h）；仅
         *     traffic_load 使用 threshold_* 字段（默认 80 percent）。ban/recovered 触发器
         *     不接受配置字段。
         */
        HopOrchestrationTriggerConfig: {
            /** @description Agent 离线超时数值，默认 5。 */
            timeout_value?: number;
            /**
             * @description Agent 离线超时单位，默认 minute。
             * @enum {string}
             */
            timeout_unit?: "second" | "minute" | "hour";
            /** @description 流量负载阈值；percent 时须在 (0,100]，GB/TB 时须 <=1000000；默认 80。 */
            threshold_value?: number;
            /**
             * @description 流量负载阈值单位，默认 percent。
             * @enum {string}
             */
            threshold_unit?: "percent" | "GB" | "TB";
        };
        /** @description 整图替换某跳的编排图；nodes/edges 为空表示删除该跳编排。边用 nodes 下标。 */
        HopOrchestrationSaveRequest: {
            chain_id: number;
            seq: number;
            nodes?: components["schemas"]["HopOrchestrationNodeInput"][];
            edges?: {
                from: number;
                to: number;
            }[];
        };
        /** @description Manual hop switch. Reuses the differential revision planner (make-before-break) and records a manual_switch failover audit event. */
        ChainSwitchHopRequest: {
            chain_id: number;
            /** @description Zero-based hop index (0 = entry, 1 = first middle hop, and so on). */
            seq: number;
            /** @description Target server id; normally a member of the hop's candidate pool. */
            server_id: number;
            /** @description Optional operator note stored in the failover audit event detail. */
            reason?: string;
        };
        /** @description Source currency is unique. On create, target_currency is overwritten with the panel reporting currency. At least one amount must equal 1. A rate is applied only while enabled and its target matches the current reporting currency. */
        CustomExchangeRate: {
            /** @description Zero creates a new rate; a positive ID updates it. */
            id: number;
            source_currency: components["schemas"]["Currency"];
            /** @description Source-side major-unit amount; this or target_amount must equal 1. */
            source_amount: string;
            target_currency: components["schemas"]["Currency"];
            /** @description Reporting-currency major-unit amount; this or source_amount must equal 1. */
            target_amount: string;
            enabled: boolean;
        };
        InspectionSchedule: {
            every: number;
            /** @enum {string} */
            unit: "minute" | "hour" | "day" | "month" | "year";
            at?: string;
        };
        ReleaseInspectionSettings: {
            agent: components["schemas"]["InspectionSchedule"];
            xray: components["schemas"]["InspectionSchedule"];
        };
        /** @enum {string} */
        RPCCode: "OK" | "ACCEPTED" | "AUTH_REQUIRED" | "AUTH_INVALID_CREDENTIALS" | "INVALID_ARGUMENT" | "NOT_FOUND" | "CONFLICT" | "OPERATION_LOCKED" | "UNSUPPORTED_ACTION" | "INTERNAL_ERROR" | "UPSTREAM_ERROR" | "SERVICE_UNAVAILABLE" | "SERVER_OFFLINE" | "PORT_OUT_OF_RANGE" | "UPDATE_IN_PROGRESS";
        ProtocolCode: string;
        ProtocolError: {
            /** @enum {string} */
            code: "HTTP_400" | "HTTP_404" | "HTTP_405" | "HTTP_413" | "HTTP_415" | "HTTP_429";
            message: string;
            data: null;
            request_id: components["schemas"]["MessageID"];
            trace_id: components["schemas"]["MessageID"];
            observe_id?: components["schemas"]["MessageID"];
        };
        RPCEnvelope: {
            code: components["schemas"]["RPCCode"] | components["schemas"]["ProtocolCode"];
            message: string;
            data: unknown;
            request_id: components["schemas"]["MessageID"];
            trace_id: components["schemas"]["MessageID"];
            observe_id?: components["schemas"]["MessageID"];
        };
        /** @description 旁路操作进度快照（GET /api/observe-task/get）。 */
        Observation: {
            id: string;
            kind: string;
            title: string;
            stages: {
                key: string;
                label: string;
            }[];
            stage: string;
            percent: number;
            message: string;
            /** @enum {string} */
            status: "running" | "done" | "failed";
            warnings?: string[];
            error?: string;
            /** Format: date-time */
            started_at?: string;
            /** Format: date-time */
            finished_at?: string;
        };
    };
    responses: {
        /** @description Completed Lattix RPC; inspect body code for business outcome. */
        RPCResponse: {
            headers: {
                "X-Request-ID"?: components["schemas"]["MessageID"];
                "X-Trace-ID"?: components["schemas"]["MessageID"];
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RPCEnvelope"];
            };
        };
        /** @description Protocol-layer HTTP 400, 404, 405, 413, 415, or 429 response. */
        ProtocolErrorResponse: {
            headers: {
                "X-Request-ID"?: components["schemas"]["MessageID"];
                "X-Trace-ID"?: components["schemas"]["MessageID"];
                [name: string]: unknown;
            };
            content: {
                "application/problem+json": components["schemas"]["ProtocolError"];
            };
        };
        /** @description Request rejected by a bounded authentication workload or login rate limiter. */
        RateLimitErrorResponse: {
            headers: {
                /** @description Whole seconds before the client should retry. */
                "Retry-After"?: number;
                "X-Request-ID"?: components["schemas"]["MessageID"];
                "X-Trace-ID"?: components["schemas"]["MessageID"];
                [name: string]: unknown;
            };
            content: {
                "application/problem+json": components["schemas"]["ProtocolError"];
            };
        };
    };
    parameters: {
        ServerID: number;
        /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
        CSRFToken: string;
        /** @description Client-generated key scoped to the authenticated operator and RPC route. */
        IdempotencyKey: string;
    };
    requestBodies: {
        RPCBody: {
            content: {
                "application/json": {
                    [key: string]: unknown;
                };
            };
        };
    };
    headers: never;
    pathItems: never;
}
export type $defs = Record<string, never>;
export interface operations {
    authLogin: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            429: components["responses"]["RateLimitErrorResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    authLogout: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    authMe: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    dashboardGet: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    eventsStream: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description SSE stream of resource version events */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "text/event-stream": string;
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            /** @description Not Modified */
            304: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverListMetricSamples: {
        parameters: {
            query?: {
                limit?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverGetMetricHistory: {
        parameters: {
            query: {
                server_id: components["parameters"]["ServerID"];
                hours?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverListCommands: {
        parameters: {
            query: {
                server_id: components["parameters"]["ServerID"];
                limit?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverGetTest: {
        parameters: {
            query: {
                server_id: components["parameters"]["ServerID"];
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverCatalogProbes: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverInspections: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverRunTest: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverTestCatalogStatus: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverTestRefreshCatalog: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverParseLink: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ServerUpdateRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverReorder: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ServerReorderRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverConfirmRenewal: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ConfirmRenewalRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    billingStats: {
        parameters: {
            query: {
                from: string;
                to: string;
                granularity: components["schemas"]["BillingStatsGranularity"];
                rate_mode?: components["schemas"]["BillingStatsRateMode"];
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    billingStatsEstimated: {
        parameters: {
            query: {
                from: string;
                to: string;
                granularity: components["schemas"]["BillingStatsGranularity"];
                rate_mode?: components["schemas"]["BillingStatsRateMode"];
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverRotateToken: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverRepair: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverCleanupXray: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverRebuildXray: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverUpgradeXray: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverUpgradeAgent: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    serverListReleaseVersions: {
        parameters: {
            query: {
                kind: "agent" | "xray";
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    providerList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    providerCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    providerUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    providerDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    exchangeRateList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    exchangeRateRefresh: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    exchangeRateSaveCustom: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CustomExchangeRate"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    exchangeRateDeleteCustom: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    nodeList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    nodeCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    nodeRetry: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    nodeDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    nodeShareLink: {
        parameters: {
            query: {
                node_id: number;
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ChainCreateRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainEdit: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ChainEditRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainForcePublish: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainSetTrafficMultiplier: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainResetTraffic: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainGetTrafficHistory: {
        parameters: {
            query: {
                chain_id: number;
                hop_id?: number;
                days?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainGetStats: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainShareLink: {
        parameters: {
            query: {
                chain_id: number;
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainRetry: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainSwitchHop: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ChainSwitchHopRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    chainHopOrchestrationSave: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["HopOrchestrationSaveRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    orchestrationTemplateList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description RPC result */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RPCEnvelope"] & {
                        data?: components["schemas"]["OrchestrationTemplate"][];
                    };
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    orchestrationTemplatePreview: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OrchestrationTemplatePreviewRequest"];
            };
        };
        responses: {
            /** @description RPC result */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RPCEnvelope"] & {
                        data?: components["schemas"]["OrchestrationTemplatePreview"];
                    };
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    orchestrationTemplateSave: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OrchestrationTemplateSaveRequest"];
            };
        };
        responses: {
            /** @description RPC result */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RPCEnvelope"] & {
                        data?: components["schemas"]["OrchestrationTemplate"];
                    };
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    orchestrationTemplateDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OrchestrationTemplateDeleteRequest"];
            };
        };
        responses: {
            /** @description RPC result */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RPCEnvelope"] & {
                        data?: null;
                    };
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSetNodes: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSetExternalSubscriptions: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSubSettings: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSubscriptionVisibility: {
        parameters: {
            query: {
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userUpdateSubscriptionVisibility: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSubscriptionPublicationJobs: {
        parameters: {
            query: {
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userTrafficHistory: {
        parameters: {
            query: {
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userRegenerateSubscription: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userRegenerateAllSubscriptions: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userResetSubscriptionToken: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userResetTraffic: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userSubscriptionPreview: {
        parameters: {
            query: {
                user_id: number;
                format: "clash" | "singbox" | "quanx" | "quanx-config" | "links";
                /** @description 预览阶段：final（默认，正式交付内容）或 pre（预编译中间态，占位符未解压） */
                stage?: "final" | "pre";
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userOnlineDetail: {
        parameters: {
            query: {
                user_id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userDeviceCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userDeviceRename: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userDeviceRevoke: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    userDeviceRegenerate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionCategoryList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateSave: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateClone: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateRefresh: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateAssign: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateUnassign: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateUnforce: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateDefaultGet: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    subscriptionTemplateDefaultSave: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionSync: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    externalSubscriptionChains: {
        parameters: {
            query: {
                id: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    linkGroupList: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    linkGroupCreate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    linkGroupUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    linkGroupDelete: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingGet: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingSubGet: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingSubUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["SettingUpdateRequest"];
            };
        };
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingChangePassword: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            429: components["responses"]["RateLimitErrorResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    settingTestAlerts: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelRestart: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelState: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelRuntime: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelGetVersion: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelStartUpdate: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    panelGetUpdateStatus: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    observeTaskGet: {
        parameters: {
            query: {
                observe_id: string;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description 观察快照 */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": {
                        code: components["schemas"]["RPCCode"] | components["schemas"]["ProtocolCode"];
                        message: string;
                        data: components["schemas"]["Observation"];
                        request_id: components["schemas"]["MessageID"];
                        trace_id: components["schemas"]["MessageID"];
                        observe_id?: components["schemas"]["MessageID"];
                    };
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    backupDownload: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description SQLite attachment or RPC error envelope */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/octet-stream": string;
                    "application/json": components["schemas"]["RPCEnvelope"];
                };
            };
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    logListOperations: {
        parameters: {
            query?: {
                severity?: string;
                category?: string;
                server_id?: number;
                operator?: string;
                q?: string;
                from?: string;
                to?: string;
                limit?: number;
                offset?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    logClearOperations: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    logListRequests: {
        parameters: {
            query?: {
                limit?: 10 | 30 | 50 | 100;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    logClearRequests: {
        parameters: {
            query?: never;
            header: {
                /** @description Session-bound token returned by `/api/auth/login` and `/api/auth/me`. */
                "X-CSRF-Token": components["parameters"]["CSRFToken"];
                /** @description Client-generated key scoped to the authenticated operator and RPC route. */
                "Idempotency-Key": components["parameters"]["IdempotencyKey"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody: components["requestBodies"]["RPCBody"];
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    statsTrafficOverview: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    statsTrafficSeries: {
        parameters: {
            query: {
                dim: "fleet" | "server" | "user";
                /** @description Required when dim is server. */
                server_id?: number;
                /** @description Required when dim is user. */
                user_uuid?: string;
                granularity: "5m" | "15m" | "1h" | "day" | "month";
                /** @description Unix seconds; omitted from/to default per granularity (5m/15m→6h, 1h→24h, day→30d, month→12m, to=now). */
                from?: number;
                /** @description Unix seconds; must be greater than from. */
                to?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    statsTrafficBreakdown: {
        parameters: {
            query?: {
                /** @description Drill into one server; takes precedence over user_uuid. */
                server_id?: number;
                /** @description Drill into one user across servers. */
                user_uuid?: string;
                /** @description Unix seconds; omitted from/to default to the last 24 hours. */
                from?: number;
                /** @description Unix seconds; must be greater than from. */
                to?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    statsTrafficServerHistory: {
        parameters: {
            query: {
                server_id: number;
                hours?: number;
            };
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
    statsErrorsSummary: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            200: components["responses"]["RPCResponse"];
            default: components["responses"]["ProtocolErrorResponse"];
        };
    };
}

export type RPCCode = components['schemas']['RPCCode']
export type ProtocolCode = `HTTP_${number}`

export const rpcCodes = ["OK","ACCEPTED","AUTH_REQUIRED","AUTH_INVALID_CREDENTIALS","INVALID_ARGUMENT","NOT_FOUND","CONFLICT","OPERATION_LOCKED","UNSUPPORTED_ACTION","INTERNAL_ERROR","UPSTREAM_ERROR","SERVICE_UNAVAILABLE","SERVER_OFFLINE","PORT_OUT_OF_RANGE","UPDATE_IN_PROGRESS"] as const
const rpcCodeSet = new Set<string>(rpcCodes)

export function isRPCCode(value: unknown): value is RPCCode {
  return typeof value === 'string' && rpcCodeSet.has(value)
}

export interface RPCEnvelope<T = unknown> {
  code: RPCCode | ProtocolCode
  message: string
  data: T
  request_id: string
  trace_id: string
}

export const rpcOperations = {
  authLogin: { method: 'POST', path: '/api/auth/login' },
  authLogout: { method: 'POST', path: '/api/auth/logout' },
  authMe: { method: 'GET', path: '/api/auth/me' },
  dashboardGet: { method: 'GET', path: '/api/dashboard/get' },
  eventsStream: { method: 'GET', path: '/api/events' },
  serverList: { method: 'GET', path: '/api/server/list' },
  serverListMetricSamples: { method: 'GET', path: '/api/server/list-metric-samples' },
  serverGetMetricHistory: { method: 'GET', path: '/api/server/get-metric-history' },
  serverListCommands: { method: 'GET', path: '/api/server/list-commands' },
  serverGetTest: { method: 'GET', path: '/api/server/get-test' },
  serverCatalogProbes: { method: 'GET', path: '/api/server/catalog-probes' },
  serverInspections: { method: 'GET', path: '/api/server/inspections' },
  serverRunTest: { method: 'POST', path: '/api/server/run-test' },
  serverTestCatalogStatus: { method: 'GET', path: '/api/server-test/catalog-status' },
  serverTestRefreshCatalog: { method: 'POST', path: '/api/server-test/refresh-catalog' },
  serverParseLink: { method: 'POST', path: '/api/server/parse-link' },
  serverCreate: { method: 'POST', path: '/api/server/create' },
  serverUpdate: { method: 'POST', path: '/api/server/update' },
  serverReorder: { method: 'POST', path: '/api/server/reorder' },
  serverConfirmRenewal: { method: 'POST', path: '/api/server/confirm-renewal' },
  billingStats: { method: 'GET', path: '/api/billing/stats' },
  billingStatsEstimated: { method: 'GET', path: '/api/billing/stats/estimated' },
  serverDelete: { method: 'POST', path: '/api/server/delete' },
  serverRotateToken: { method: 'POST', path: '/api/server/rotate-token' },
  serverRepair: { method: 'POST', path: '/api/server/repair' },
  serverCleanupXray: { method: 'POST', path: '/api/server/cleanup-xray' },
  serverRebuildXray: { method: 'POST', path: '/api/server/rebuild-xray' },
  serverUpgradeXray: { method: 'POST', path: '/api/server/upgrade-xray' },
  serverUpgradeAgent: { method: 'POST', path: '/api/server/upgrade-agent' },
  serverListReleaseVersions: { method: 'GET', path: '/api/server/list-release-versions' },
  providerList: { method: 'GET', path: '/api/provider/list' },
  providerCreate: { method: 'POST', path: '/api/provider/create' },
  providerUpdate: { method: 'POST', path: '/api/provider/update' },
  providerDelete: { method: 'POST', path: '/api/provider/delete' },
  exchangeRateList: { method: 'GET', path: '/api/exchange-rate/list' },
  exchangeRateRefresh: { method: 'POST', path: '/api/exchange-rate/refresh' },
  exchangeRateSaveCustom: { method: 'POST', path: '/api/exchange-rate/save-custom' },
  exchangeRateDeleteCustom: { method: 'POST', path: '/api/exchange-rate/delete-custom' },
  nodeList: { method: 'GET', path: '/api/node/list' },
  nodeCreate: { method: 'POST', path: '/api/node/create' },
  nodeRetry: { method: 'POST', path: '/api/node/retry' },
  nodeDelete: { method: 'POST', path: '/api/node/delete' },
  nodeShareLink: { method: 'GET', path: '/api/node/share-link' },
  chainList: { method: 'GET', path: '/api/chain/list' },
  chainCreate: { method: 'POST', path: '/api/chain/create' },
  chainEdit: { method: 'POST', path: '/api/chain/edit' },
  chainForcePublish: { method: 'POST', path: '/api/chain/force-publish' },
  chainSetTrafficMultiplier: { method: 'POST', path: '/api/chain/set-traffic-multiplier' },
  chainResetTraffic: { method: 'POST', path: '/api/chain/reset-traffic' },
  chainGetTrafficHistory: { method: 'GET', path: '/api/chain/get-traffic-history' },
  chainGetStats: { method: 'GET', path: '/api/chain/get-stats' },
  chainShareLink: { method: 'GET', path: '/api/chain/share-link' },
  chainRetry: { method: 'POST', path: '/api/chain/retry' },
  chainDelete: { method: 'POST', path: '/api/chain/delete' },
  chainSwitchHop: { method: 'POST', path: '/api/chain/switch-hop' },
  chainHopOrchestrationSave: { method: 'POST', path: '/api/chain/hop-orchestration/save' },
  orchestrationTemplateList: { method: 'GET', path: '/api/chain/orchestration-template/list' },
  orchestrationTemplatePreview: { method: 'POST', path: '/api/chain/orchestration-template/preview' },
  orchestrationTemplateSave: { method: 'POST', path: '/api/chain/orchestration-template/save' },
  orchestrationTemplateDelete: { method: 'POST', path: '/api/chain/orchestration-template/delete' },
  userList: { method: 'GET', path: '/api/user/list' },
  userCreate: { method: 'POST', path: '/api/user/create' },
  userUpdate: { method: 'POST', path: '/api/user/update' },
  userSetNodes: { method: 'POST', path: '/api/user/set-nodes' },
  userSetExternalSubscriptions: { method: 'POST', path: '/api/user/set-external-subscriptions' },
  userDelete: { method: 'POST', path: '/api/user/delete' },
  userSubSettings: { method: 'POST', path: '/api/user/sub-settings' },
  userSubscriptionVisibility: { method: 'GET', path: '/api/user/sub-visibility' },
  userUpdateSubscriptionVisibility: { method: 'POST', path: '/api/user/sub-visibility' },
  userSubscriptionPublicationJobs: { method: 'GET', path: '/api/user/sub-publication-jobs' },
  userTrafficHistory: { method: 'GET', path: '/api/user/traffic-history' },
  userRegenerateSubscription: { method: 'POST', path: '/api/user/regenerate-subscription' },
  userRegenerateAllSubscriptions: { method: 'POST', path: '/api/user/regenerate-all-subscriptions' },
  userResetSubscriptionToken: { method: 'POST', path: '/api/user/reset-subscription-token' },
  userResetTraffic: { method: 'POST', path: '/api/user/reset-traffic' },
  userSubscriptionPreview: { method: 'GET', path: '/api/user/subscription-preview' },
  userOnlineDetail: { method: 'GET', path: '/api/user/online-detail' },
  userDeviceCreate: { method: 'POST', path: '/api/user/device/create' },
  userDeviceRename: { method: 'POST', path: '/api/user/device/rename' },
  userDeviceRevoke: { method: 'POST', path: '/api/user/device/revoke' },
  userDeviceRegenerate: { method: 'POST', path: '/api/user/device/regenerate' },
  subscriptionCategoryList: { method: 'GET', path: '/api/subscription/categories' },
  subscriptionTemplateList: { method: 'GET', path: '/api/subscription/templates' },
  subscriptionTemplateSave: { method: 'POST', path: '/api/subscription/template/save' },
  subscriptionTemplateClone: { method: 'POST', path: '/api/subscription/template/clone' },
  subscriptionTemplateDelete: { method: 'POST', path: '/api/subscription/template/delete' },
  subscriptionTemplateRefresh: { method: 'POST', path: '/api/subscription/template/refresh' },
  subscriptionTemplateAssign: { method: 'POST', path: '/api/subscription/template/assign' },
  subscriptionTemplateUnassign: { method: 'POST', path: '/api/subscription/template/unassign' },
  subscriptionTemplateUnforce: { method: 'POST', path: '/api/subscription/template/unforce' },
  subscriptionTemplateDefaultGet: { method: 'GET', path: '/api/subscription/template/default' },
  subscriptionTemplateDefaultSave: { method: 'POST', path: '/api/subscription/template/default' },
  externalSubscriptionList: { method: 'GET', path: '/api/external-subscription/list' },
  externalSubscriptionCreate: { method: 'POST', path: '/api/external-subscription/create' },
  externalSubscriptionUpdate: { method: 'POST', path: '/api/external-subscription/update' },
  externalSubscriptionDelete: { method: 'POST', path: '/api/external-subscription/delete' },
  externalSubscriptionSync: { method: 'POST', path: '/api/external-subscription/sync' },
  externalSubscriptionChains: { method: 'GET', path: '/api/external-subscription/chains' },
  linkGroupList: { method: 'GET', path: '/api/link-group/list' },
  linkGroupCreate: { method: 'POST', path: '/api/link-group/create' },
  linkGroupUpdate: { method: 'POST', path: '/api/link-group/update' },
  linkGroupDelete: { method: 'POST', path: '/api/link-group/delete' },
  settingGet: { method: 'GET', path: '/api/setting/get' },
  settingSubGet: { method: 'GET', path: '/api/setting/sub' },
  settingSubUpdate: { method: 'POST', path: '/api/setting/sub' },
  settingUpdate: { method: 'POST', path: '/api/setting/update' },
  settingChangePassword: { method: 'POST', path: '/api/setting/change-password' },
  settingTestAlerts: { method: 'POST', path: '/api/setting/test-alerts' },
  panelRestart: { method: 'POST', path: '/api/panel/restart' },
  panelState: { method: 'GET', path: '/api/panel/state' },
  panelRuntime: { method: 'GET', path: '/api/panel/runtime' },
  panelGetVersion: { method: 'GET', path: '/api/panel/get-version' },
  panelStartUpdate: { method: 'POST', path: '/api/panel/start-update' },
  panelGetUpdateStatus: { method: 'GET', path: '/api/panel/get-update-status' },
  observeTaskGet: { method: 'GET', path: '/api/observe-task/get' },
  backupDownload: { method: 'GET', path: '/api/backup/download' },
  logListOperations: { method: 'GET', path: '/api/log/list-operations' },
  logClearOperations: { method: 'POST', path: '/api/log/clear-operations' },
  logListRequests: { method: 'GET', path: '/api/log/list-requests' },
  logClearRequests: { method: 'POST', path: '/api/log/clear-requests' },
  statsTrafficOverview: { method: 'GET', path: '/api/stats/traffic/overview' },
  statsTrafficSeries: { method: 'GET', path: '/api/stats/traffic/series' },
  statsTrafficBreakdown: { method: 'GET', path: '/api/stats/traffic/breakdown' },
  statsTrafficServerHistory: { method: 'GET', path: '/api/stats/traffic/server-history' },
  statsErrorsSummary: { method: 'GET', path: '/api/stats/errors/summary' },
} as const

type RPCOperation = (typeof rpcOperations)[keyof typeof rpcOperations]
export type RPCMethod = RPCOperation['method']
export type RPCPathByMethod<M extends RPCMethod> = Extract<RPCOperation, { method: M }>['path']
