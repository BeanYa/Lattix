package sub

// 内置优化分流模板，参考 https://github.com/n0de-sudo/Perfect-Rules。
// 采用 Lattix 中立 YAML（portable）格式并由后端直接内置正文，无需联网拉取
// GitHub 缓存即可立即指派生效，并跨 Mihomo / sing-box / Quantumult X 统一交付。

const perfectRulesStandardYAML = `name: Perfect-Rules 完美分流
groups:
  - name: 🚀 默认代理
    type: select
    options:
      - ♻️ 自动选择
      - 🇭🇰 香港节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇺🇸 美国节点
      - 🇹🇼 台湾节点
      - 🇰🇷 韩国节点
      - __LATTIX_REGIONS__
      - __LATTIX_ALL__
  - name: ♻️ 自动选择
    type: url-test
    options:
      - __LATTIX_ALL__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🔬 网络检测
    type: select
    options:
      - 🚀 默认代理
      - ♻️ 自动选择
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🤖 AI 服务
    type: select
    options:
      - 🇺🇸 美国节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇹🇼 台湾节点
      - 🇰🇷 韩国节点
      - 🇭🇰 香港节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 📺 油管视频
    type: select
    options:
      - 🇭🇰 香港节点
      - 🇺🇸 美国节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇹🇼 台湾节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🎬 流媒体
    type: select
    options:
      - 🇺🇸 美国节点
      - 🇯🇵 日本节点
      - 🇭🇰 香港节点
      - 🇸🇬 新加坡节点
      - 🇹🇼 台湾节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🪙 币圈专用
    type: select
    options:
      - 🇸🇬 新加坡节点
      - 🇯🇵 日本节点
      - 🇭🇰 香港节点
      - 🇹🇼 台湾节点
      - 🇺🇸 美国节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 💬 电报消息
    type: select
    options:
      - 🇭🇰 香港节点
      - 🇸🇬 新加坡节点
      - 🇯🇵 日本节点
      - 🇺🇸 美国节点
      - 🇹🇼 台湾节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🐱 GitHub
    type: select
    options:
      - 🚀 默认代理
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇺🇸 美国节点
      - 🇭🇰 香港节点
      - 🇹🇼 台湾节点
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🎮 游戏平台
    type: select
    options:
      - 🚀 默认代理
      - 🇭🇰 香港节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇹🇼 台湾节点
      - 🇺🇸 美国节点
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🔍 谷歌服务
    type: select
    options:
      - 🇺🇸 美国节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇭🇰 香港节点
      - 🇹🇼 台湾节点
      - 🚀 默认代理
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🍎 苹果服务
    type: select
    options:
      - DIRECT
      - 🚀 默认代理
      - 🇭🇰 香港节点
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇺🇸 美国节点
      - 🇹🇼 台湾节点
      - __LATTIX_REGIONS__
  - name: Ⓜ️ 微软服务
    type: select
    options:
      - DIRECT
      - 🚀 默认代理
      - 🇯🇵 日本节点
      - 🇸🇬 新加坡节点
      - 🇺🇸 美国节点
      - 🇭🇰 香港节点
      - 🇹🇼 台湾节点
      - __LATTIX_REGIONS__
  - name: 🛑 广告拦截
    type: select
    options:
      - REJECT
      - DIRECT
  - name: 🇨🇳 国内直连
    type: select
    options:
      - DIRECT
      - 🚀 默认代理
  - name: 🇭🇰 香港节点
    type: url-test
    options:
      - __LATTIX_REGION_HK__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🇯🇵 日本节点
    type: url-test
    options:
      - __LATTIX_REGION_JP__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🇸🇬 新加坡节点
    type: url-test
    options:
      - __LATTIX_REGION_SG__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🇺🇸 美国节点
    type: url-test
    options:
      - __LATTIX_REGION_US__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🇹🇼 台湾节点
    type: url-test
    options:
      - __LATTIX_REGION_TW__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🇰🇷 韩国节点
    type: url-test
    options:
      - __LATTIX_REGION_KR__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
rules:
  # 1. 私有地址与局域网
  - kind: DOMAIN-SUFFIX
    value: lan
    outbound: DIRECT
  - kind: DOMAIN-SUFFIX
    value: local
    outbound: DIRECT
  - kind: DOMAIN-SUFFIX
    value: localhost
    outbound: DIRECT
  - kind: GEOSITE
    value: private
    outbound: DIRECT
  - kind: IP-CIDR
    value: 127.0.0.0/8
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 10.0.0.0/8
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 172.16.0.0/12
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 192.168.0.0/16
    outbound: DIRECT
    no_resolve: true
  - kind: GEOIP
    value: private
    outbound: DIRECT
    no_resolve: true
  # 2. 广告拦截
  - kind: GEOSITE
    value: category-ads-all
    outbound: 🛑 广告拦截
  # 3. IP 与 DNS 泄漏检测
  - kind: DOMAIN
    value: ipinfo.io
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: api.ipify.org
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: api64.ipify.org
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: ifconfig.me
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: icanhazip.com
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: dnsleaktest.com
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: www.dnsleaktest.com
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: ipleak.net
    outbound: 🔬 网络检测
  - kind: DOMAIN
    value: www.ipleak.net
    outbound: 🔬 网络检测
  - kind: DOMAIN-SUFFIX
    value: browserleaks.com
    outbound: 🔬 网络检测
  # 4. AI 服务
  - kind: GEOSITE
    value: category-ai-!cn
    outbound: 🤖 AI 服务
  # 5. YouTube（必须在谷歌服务之前）
  - kind: GEOSITE
    value: youtube
    outbound: 📺 油管视频
  # 6. 加密货币
  - kind: GEOSITE
    value: category-cryptocurrency
    outbound: 🪙 币圈专用
  - kind: DOMAIN-SUFFIX
    value: long.xyz
    outbound: 🪙 币圈专用
  - kind: DOMAIN-SUFFIX
    value: aicoin.com
    outbound: 🪙 币圈专用
  - kind: DOMAIN-SUFFIX
    value: aicoinstorge.com
    outbound: 🪙 币圈专用
  # 7. 流媒体
  - kind: GEOSITE
    value: netflix
    outbound: 🎬 流媒体
  - kind: GEOSITE
    value: disney
    outbound: 🎬 流媒体
  - kind: GEOSITE
    value: spotify
    outbound: 🎬 流媒体
  - kind: GEOSITE
    value: tiktok
    outbound: 🎬 流媒体
  # 8. GitHub
  - kind: GEOSITE
    value: github
    outbound: 🐱 GitHub
  - kind: DOMAIN-SUFFIX
    value: github.com
    outbound: 🐱 GitHub
  - kind: DOMAIN-SUFFIX
    value: githubusercontent.com
    outbound: 🐱 GitHub
  - kind: DOMAIN-SUFFIX
    value: githubassets.com
    outbound: 🐱 GitHub
  # 9. Steam 下载 CDN 直连（必须在 Steam 游戏平台之前）
  - kind: DOMAIN
    value: steamcdn-a.akamaihd.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steamcontent.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steamserver.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steampipe.akamaized.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steampipe-kr.akamaized.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steampipe-partner.akamaized.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.cdn.on.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.apac.qtlglb.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.eca.qtlglb.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.naeu.qtlglb.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.ru.qtlglb.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.cdn.webra.ru
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.cdn.orcon.net.nz
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: steam.cdn.slingshot.co.nz
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: dl.steam.clngaa.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: st.dl.bscstorage.net
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: st.dl.eccdnx.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: st.dl.pinyuncloud.com
    outbound: 🇨🇳 国内直连
  - kind: DOMAIN-SUFFIX
    value: alibaba.cdn.steampipe.steamcontent.com
    outbound: 🇨🇳 国内直连
  - kind: GEOSITE
    value: steam
    outbound: 🎮 游戏平台
  # 10. Telegram
  - kind: GEOSITE
    value: telegram
    outbound: 💬 电报消息
  - kind: GEOIP
    value: telegram
    outbound: 💬 电报消息
    no_resolve: true
  # 11. 谷歌服务
  - kind: GEOSITE
    value: google
    outbound: 🔍 谷歌服务
  - kind: GEOIP
    value: google
    outbound: 🔍 谷歌服务
    no_resolve: true
  # 12. 苹果与微软
  - kind: GEOSITE
    value: apple
    outbound: 🍎 苹果服务
  - kind: GEOSITE
    value: microsoft
    outbound: Ⓜ️ 微软服务
  # 13. 中国大陆直连
  - kind: GEOSITE
    value: cn
    outbound: 🇨🇳 国内直连
  - kind: GEOIP
    value: cn
    outbound: 🇨🇳 国内直连
    no_resolve: true
final: 🚀 默认代理
`

const perfectRulesLiteYAML = `name: Perfect-Rules 精简版
groups:
  - name: 🚀 默认代理
    type: select
    options:
      - ♻️ 自动选择
      - __LATTIX_REGIONS__
      - __LATTIX_ALL__
  - name: ♻️ 自动选择
    type: url-test
    options:
      - __LATTIX_ALL__
    url: https://cp.cloudflare.com/generate_204
    interval: 300
    tolerance: 50
  - name: 🤖 AI 服务
    type: select
    options:
      - 🚀 默认代理
      - ♻️ 自动选择
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 📺 油管视频
    type: select
    options:
      - 🚀 默认代理
      - ♻️ 自动选择
      - __LATTIX_REGIONS__
      - DIRECT
  - name: 🛑 广告拦截
    type: select
    options:
      - REJECT
      - DIRECT
  - name: 🇨🇳 国内直连
    type: select
    options:
      - DIRECT
      - 🚀 默认代理
rules:
  - kind: DOMAIN-SUFFIX
    value: lan
    outbound: DIRECT
  - kind: DOMAIN-SUFFIX
    value: local
    outbound: DIRECT
  - kind: DOMAIN-SUFFIX
    value: localhost
    outbound: DIRECT
  - kind: GEOSITE
    value: private
    outbound: DIRECT
  - kind: IP-CIDR
    value: 127.0.0.0/8
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 10.0.0.0/8
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 172.16.0.0/12
    outbound: DIRECT
    no_resolve: true
  - kind: IP-CIDR
    value: 192.168.0.0/16
    outbound: DIRECT
    no_resolve: true
  - kind: GEOIP
    value: private
    outbound: DIRECT
    no_resolve: true
  - kind: GEOSITE
    value: category-ads-all
    outbound: 🛑 广告拦截
  - kind: GEOSITE
    value: category-ai-!cn
    outbound: 🤖 AI 服务
  - kind: GEOSITE
    value: youtube
    outbound: 📺 油管视频
  - kind: GEOSITE
    value: cn
    outbound: 🇨🇳 国内直连
  - kind: GEOIP
    value: cn
    outbound: 🇨🇳 国内直连
    no_resolve: true
final: 🚀 默认代理
`
