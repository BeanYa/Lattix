// Package sub 实现订阅端点（设计文档 §9）：
// GET /sub/{sub_token} → 按 UA / ?format= 返回多格式订阅内容；浏览器→ SPA 落地页。
package sub

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lattix/backend/internal/extsub"
	"lattix/backend/internal/nettrust"
	"lattix/backend/internal/progress"
	"lattix/backend/internal/store"
	"lattix/shared"
	external "lattix/shared/requester"
)

// Server 实现订阅端点。
type Server struct {
	st            *store.Store
	base          func(*http.Request) string // 面板对外地址（落地页绝对链接，同 panel.PanelBase 判定链）
	spaHTML       []byte                     // 内嵌前端 index.html（浏览器访问时返回 SPA 壳）
	files         external.FileRequester
	downloadFiles external.FileRequester
	cacheDir      string
	refresh       sync.Mutex
	// publishLocks 按用户分片的发布锁（64 桶条纹锁）：同一用户发布仍互斥
	// （防并发写同一用户快照），不同用户并行，节点 ACK 波及多用户时不再全局串行。
	publishLocks [publishLockBuckets]sync.Mutex

	queueMu  sync.Mutex
	queued   map[int64]string
	pending  map[int64]pendingPublication // 已取走但尚未发布的任务也保持版本和地址
	queueSeq uint64
	// catalogEpoch 是目录/入队变更代数：每次 EnqueueUsers / 入队变更递增；批次共享的
	// 只读目录快照记录加载时代数，worker 发布前发现代数落后必须重新加载最新快照。
	catalogEpoch atomic.Uint64
	queueWake    chan struct{}
	queueWG      sync.WaitGroup
	startOnce    sync.Once
	baseMu       sync.RWMutex
	lastBase     string

	downloadMu      sync.Mutex
	downloadTasks   map[string]*clientDownloadTask
	activeDownloads map[string]string
	downloadTickets map[string]*clientDownloadTicket
	downloadLimiter *clientDownloadLimiter

	observer *progress.Registry // 旁路观察（nil = 关闭，发布循环零开销）

	// 链路状态缓存（§订阅页链路状态）：入口三网目录延迟 + 链路内部延迟加总的
	// 全局快照，仅每 5 分钟（TTL）或订阅文件快照更新后重建，读请求只查缓存。
	linkMu      sync.Mutex
	linkData    *linkStatusData
	linkDirty   bool
	linkBuildMu sync.Mutex

	// 已发布订阅文件 BLOB 的有界 LRU 与规则产物内容哈希缓存（热请求免读 SQLite BLOB）。
	publishedFiles       publishedFileCache
	publishedDeviceFiles publishedFileCache
	ruleArtifactsCache   ruleArtifactsCache
	ruleArtifactsFlights ruleArtifactFlights
}

// SetObserver 注入旁路观察注册表（panel 初始化时调用；可多次调用，最后者生效）。
func (s *Server) SetObserver(r *progress.Registry) {
	s.observer = r
}

// New 创建订阅服务；base 返回请求对应的面板对外地址（可为 nil，落地页退回请求推断）。
// spaHTML 为前端构建产物的 index.html 内容（浏览器访问时返回 SPA 壳）。
func New(st *store.Store, base func(*http.Request) string, spaHTML []byte) *Server {
	return NewWithCacheDir(st, base, spaHTML, "")
}

// NewWithCacheDir creates the subscription service and stores downloaded client
// packages under cacheDir. An empty directory disables package persistence,
// which is useful for tests and embedded callers.
func NewWithCacheDir(st *store.Store, base func(*http.Request) string, spaHTML []byte, cacheDir string) *Server {
	if base == nil {
		base = func(r *http.Request) string {
			scheme := "http"
			if r.TLS != nil || trustedForwardedProto(r) {
				scheme = "https"
			}
			return fmt.Sprintf("%s://%s", scheme, r.Host)
		}
	}
	server := &Server{
		st: st, base: base, spaHTML: spaHTML, cacheDir: cacheDir,
		// 模板/规则与客户端安装包拉取均为外部 URL，接 SSRF 拨号防护（拒绝内网/保留段）。
		files:         external.ExternalFileRequester{Doer: external.NewExternalHTTPClient(30 * time.Second)},
		downloadFiles: external.ExternalFileRequester{Doer: external.NewExternalHTTPClient(30 * time.Minute)},
		queued:        make(map[int64]string), queueWake: make(chan struct{}, 1),
		pending:       make(map[int64]pendingPublication),
		downloadTasks: make(map[string]*clientDownloadTask), activeDownloads: make(map[string]string),
		downloadTickets: make(map[string]*clientDownloadTicket),
		downloadLimiter: newClientDownloadLimiter(),
	}
	server.ensureBuiltInTemplateSources(context.Background())
	if st != nil {
		// 新版发布不再落盘 <format>-pre；历史 <format>-pre 行仍由 store 优先返回，
		// 缺失时回调本服务按需实时渲染（面板预览 API 与公共 -pre 路径共享）。
		st.SetSubscriptionPreRenderer(server.renderPreSubscriptionFile)
	}
	return server
}

// publishLockBuckets 是发布锁的分桶数（条纹锁）。
const publishLockBuckets = 64

// publishLock 返回该用户的发布锁：userID 取模分桶，同一用户互斥，不同用户并行。
func (s *Server) publishLock(userID int64) *sync.Mutex {
	return &s.publishLocks[userID%publishLockBuckets]
}

// trustedForwardedProto 报告是否应采信 X-Forwarded-Proto: https 声明
// （与 panel.isSecure 同一信任策略，防直连场景伪造，评审 P2；统一在 nettrust）。
func trustedForwardedProto(r *http.Request) bool {
	return nettrust.Default.ForwardedHTTPS(r)
}

// setSubHeaders 写订阅通用响应头（§9）：
// subscription-userinfo（upload/download/total/expire/reset_day/plan_name/app_url）与 profile-update-interval。
func (s *Server) setSubHeaders(w http.ResponseWriter, r *http.Request, user *store.User) {
	t, err := s.st.UserTraffic(r.Context(), user.UUID)
	if err != nil {
		t = store.TrafficTotals{} // 统计查询失败不阻断订阅
	}
	merged := s.mergedUserTraffic(r.Context(), user, t)
	v := fmt.Sprintf("upload=%d; download=%d", merged.Upload, merged.Download)
	if merged.Total > 0 {
		v += fmt.Sprintf("; total=%d", merged.Total)
		v += fmt.Sprintf("; reset_day=%d", daysUntilReset(user, time.Now()))
	}
	if merged.Expire != nil {
		v += fmt.Sprintf("; expire=%d", *merged.Expire)
	}
	// 套餐名：用户级 > 全局设置。
	if planName := s.effectivePlanName(r, user); planName != "" {
		v += "; plan_name=" + planName
	}
	// 客户端跳转链接：用户级 > 全局设置。
	appURL := user.AppURL
	if appURL == "" {
		appURL, _ = s.st.GetSetting(r.Context(), store.SettingSubAppURL)
	}
	if appURL != "" {
		v += "; app_url=" + appURL
	}
	w.Header().Set("Subscription-Userinfo", v)
	// 更新间隔：优先用户级，否则全局设置，默认 24h。
	interval := "24"
	if global, _ := s.st.GetSetting(r.Context(), store.SettingSubUpdateInterval); global != "" {
		interval = global
	}
	w.Header().Set("Profile-Update-Interval", interval)
}

// mergedUserTraffic 合并面板实时流量与用户引入的外部订阅流量（叠加/并入）。
func (s *Server) mergedUserTraffic(ctx context.Context, user *store.User, t store.TrafficTotals) extsub.Traffic {
	var panelExpire *int64
	if user.ExpiresAt != nil {
		v := user.ExpiresAt.Unix()
		panelExpire = &v
	}
	attached, err := s.st.CatalogExternalSubscriptions(ctx, user.ID)
	if err != nil {
		attached = nil
	}
	return extsub.MergeUserTraffic(time.Now(), extsub.Traffic{
		Upload: t.Up, Download: t.Down, Total: user.TrafficLimit, Expire: panelExpire,
	}, attached)
}

// effectivePlanName 返回生效套餐名：用户级 > 全局设置。
func (s *Server) effectivePlanName(r *http.Request, user *store.User) string {
	if user.PlanName != "" {
		return user.PlanName
	}
	planName, _ := s.st.GetSetting(r.Context(), store.SettingSubPlanName)
	return planName
}

// subContentDisposition 生成订阅下载文件名（Content-Disposition 头），形如
// {套餐名|Lattix}：Clash Party 等客户端按该文件名命名保存订阅，从而在界面上
// 展示套餐别名；不附加用户名与格式扩展名，保证客户端显示的订阅名与套餐名一致。
func (s *Server) subContentDisposition(r *http.Request, user *store.User) string {
	label := sanitizeSubName(s.effectivePlanName(r, user))
	if label == "" {
		label = "Lattix"
	}
	plain := strings.ReplaceAll(asciiOnly(label), `"`, "")
	v := "attachment; filename*=UTF-8''" + rfc5987Encode(label)
	if plain != "" {
		v = `attachment; filename="` + plain + `"; filename*=UTF-8''` + rfc5987Encode(label)
	}
	return v
}

// sanitizeSubName 清洗订阅显示名：移除控制字符（防响应头注入），并按字符截断。
func sanitizeSubName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	runes := []rune(s)
	const maxNameRunes = 40
	if len(runes) > maxNameRunes {
		s = string(runes[:maxNameRunes])
	}
	return s
}

// asciiOnly 保留 ASCII 字符（Content-Disposition filename= 参数的兼容回退值）。
func asciiOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x80 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// rfc5987Encode 按 RFC 5987 对 header 参数值做百分号编码（`filename*=UTF-8%27%27...`），
// 支持中文等非 ASCII 字符；Clash Party 等客户端用 decodeURIComponent 解码。
func rfc5987Encode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

// daysUntilReset 计算距下次流量重置的天数（与 sweeper 重置语义一致：
// reset_day=0 取创建日，月份缺少配置日期时取月末；当天已过重置时刻则计入下月）。
func daysUntilReset(user *store.User, now time.Time) int {
	next := user.TrafficResetAt(now.Year(), now.Month(), now.Location())
	if !next.After(now) {
		year, month := now.Year(), now.Month()+1
		if month > time.December {
			year++
			month = time.January
		}
		next = user.TrafficResetAt(year, month, now.Location())
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return int(next.Sub(today).Hours() / 24)
}

type clashRealityOpts struct {
	PublicKey string `yaml:"public-key"`
	ShortID   string `yaml:"short-id,omitempty"`
}

type clashGrpcOpts struct {
	ServiceName string `yaml:"grpc-service-name"`
	GrpcMode    string `yaml:"grpc-mode,omitempty"`
}

type clashXHTTPOpts struct {
	Path string `yaml:"path,omitempty"`
	Mode string `yaml:"mode,omitempty"`
	Host string `yaml:"host,omitempty"`
}

type clashH2Opts struct {
	Path string   `yaml:"path,omitempty"`
	Host []string `yaml:"host,omitempty"`
}

// clashProxy 是 mihomo 代理项并集结构：覆盖完整 proxy schema，
// 按协议填充相关字段（omitempty 裁剪）；Raw 透传未被类型化字段消费的
// Extra 键（yaml:",inline" 直接并入生成的 YAML 映射）。
type clashProxy struct {
	Name   string `yaml:"name"`
	Type   string `yaml:"type"`
	Server string `yaml:"server"`
	Port   int    `yaml:"port"`

	UUID           string   `yaml:"uuid,omitempty"`     // vless / vmess
	AlterID        *int     `yaml:"alterId,omitempty"`  // vmess
	Cipher         string   `yaml:"cipher,omitempty"`   // vmess=auto / ss=method
	Password       string   `yaml:"password,omitempty"` // trojan / ss / socks / http / anytls
	Username       string   `yaml:"username,omitempty"` // socks / http
	Network        string   `yaml:"network,omitempty"`
	PacketEncoding string   `yaml:"packet-encoding,omitempty"` // vless
	TLS            bool     `yaml:"tls,omitempty"`
	Servername     string   `yaml:"servername,omitempty"` // vless / vmess
	SNI            string   `yaml:"sni,omitempty"`        // trojan / anytls / hysteria2 / tuic / http(tls)
	Flow           string   `yaml:"flow,omitempty"`       // vless
	Encryption     string   `yaml:"encryption,omitempty"` // vless
	ALPN           []string `yaml:"alpn,omitempty"`
	UDP            bool     `yaml:"udp"`

	RealityOpts       *clashRealityOpts `yaml:"reality-opts,omitempty"`
	ClientFingerprint string            `yaml:"client-fingerprint,omitempty"`
	Fingerprint       string            `yaml:"fingerprint,omitempty"` // 证书 sha256 pin（自签 tls）
	GrpcOpts          *clashGrpcOpts    `yaml:"grpc-opts,omitempty"`
	XhttpOpts         *clashXHTTPOpts   `yaml:"xhttp-opts,omitempty"`
	H2Opts            *clashH2Opts      `yaml:"h2-opts,omitempty"`
	HTTPOpts          *clashHTTPOpts    `yaml:"http-opts,omitempty"`
	WsOpts            *clashWsOpts      `yaml:"ws-opts,omitempty"`
	Plugin            string            `yaml:"plugin,omitempty"`      // ss
	PluginOpts        map[string]any    `yaml:"plugin-opts,omitempty"` // ss
	Smux              map[string]any    `yaml:"smux,omitempty"`
	ObfsOpts          map[string]any    `yaml:"obfs-opts,omitempty"` // snell
	Fragment          map[string]any    `yaml:"fragment,omitempty"`
	DialerProxy       string            `yaml:"dialer-proxy,omitempty"`
	IPVersion         string            `yaml:"ip-version,omitempty"`

	Ports                    string `yaml:"ports,omitempty"` // hysteria2 多端口
	SkipCertVerify           *bool  `yaml:"skip-cert-verify,omitempty"`
	Obfs                     string `yaml:"obfs,omitempty"` // hysteria2 / snell
	ObfsPassword             string `yaml:"obfs-password,omitempty"`
	Up                       string `yaml:"up,omitempty"`       // hysteria2
	Down                     string `yaml:"down,omitempty"`     // hysteria2
	Protocol                 string `yaml:"protocol,omitempty"` // ssr
	ProtocolParam            string `yaml:"protocol-param,omitempty"`
	ObfsParam                string `yaml:"obfs-param,omitempty"`
	PSK                      string `yaml:"psk,omitempty"`      // snell
	Version                  *int   `yaml:"version,omitempty"`  // snell
	IP                       string `yaml:"ip,omitempty"`       // wireguard
	IPv6                     string `yaml:"ipv6,omitempty"`     // wireguard
	Reserved                 string `yaml:"reserved,omitempty"` // wireguard
	PrivateKey               string `yaml:"private-key,omitempty"`
	PublicKey                string `yaml:"public-key,omitempty"`
	PresharedKey             string `yaml:"preshared-key,omitempty"`
	MTU                      *int   `yaml:"mtu,omitempty"`
	CongestionController     string `yaml:"congestion-controller,omitempty"`       // tuic
	UDPRelayMode             string `yaml:"udp-relay-mode,omitempty"`              // tuic
	ReduceRTT                *bool  `yaml:"reduce-rtt,omitempty"`                  // tuic
	IdleSessionCheckInterval int    `yaml:"idle-session-check-interval,omitempty"` // anytls
	IdleSessionTimeout       int    `yaml:"idle-session-timeout,omitempty"`        // anytls
	MinIdleSession           int    `yaml:"min-idle-session,omitempty"`            // anytls

	Raw map[string]any `yaml:",inline"` // 未消费的 Extra 键原样回填
}

type clashWsOpts struct {
	Path                 string            `yaml:"path,omitempty"`
	Headers              map[string]string `yaml:"headers,omitempty"`
	MaxEarlyData         int               `yaml:"max-early-data,omitempty"`
	EarlyDataHeaderName  string            `yaml:"early-data-header-name,omitempty"`
	V2rayHTTPUpgrade     bool              `yaml:"v2ray-http-upgrade,omitempty"`
	V2rayHTTPUpgradeHost string            `yaml:"v2ray-http-upgrade-host,omitempty"`
	V2rayHTTPUpgradePath string            `yaml:"v2ray-http-upgrade-path,omitempty"`
}

type clashHTTPOpts struct {
	Method  string            `yaml:"method,omitempty"`
	Path    []string          `yaml:"path,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty"`
}

type clashProxyGroup struct {
	Name      string   `yaml:"name"`
	Type      string   `yaml:"type"`
	Proxies   []string `yaml:"proxies"`
	URL       string   `yaml:"url,omitempty"`
	Interval  int      `yaml:"interval,omitempty"`
	Tolerance int      `yaml:"tolerance,omitempty"`
}

type clashRuleProvider struct {
	Type     string `yaml:"type"`
	Behavior string `yaml:"behavior"`
	URL      string `yaml:"url"`
	Path     string `yaml:"path"`
	Interval int    `yaml:"interval"`
}

// clashDNS 是订阅内置的 fake-ip DNS 配置，使订阅在客户端开箱即用。
// 有意不输出 fallback/fallback-filter：fake-ip 模式下客户端查询不返回真实 IP，
// geoip 回退过滤失效；境外 DoH（dns.google/8.8.4.4 等）在国内不可达，回退查询
// 只会拖垮节点域名解析。节点域名经 proxy-server-nameserver 用国内可达解析器直查。
type clashDNS struct {
	Enable                bool     `yaml:"enable"`
	IPv6                  bool     `yaml:"ipv6"`
	EnhancedMode          string   `yaml:"enhanced-mode"`
	FakeIPRange           string   `yaml:"fake-ip-range,omitempty"`
	FakeIPFilter          []string `yaml:"fake-ip-filter,omitempty"`
	DefaultNameserver     []string `yaml:"default-nameserver,omitempty"`
	Nameserver            []string `yaml:"nameserver,omitempty"`
	ProxyServerNameserver []string `yaml:"proxy-server-nameserver,omitempty"`
}

// clashGeoxURL 指向 MetaCubeX/meta-rules-dat 的地理数据源，
// 配合 geodata-mode 使 GEOSITE/GEOIP 规则生效。
type clashGeoxURL struct {
	Geoip   string `yaml:"geoip,omitempty"`
	Geosite string `yaml:"geosite,omitempty"`
	MMDB    string `yaml:"mmdb,omitempty"`
	ASN     string `yaml:"asn,omitempty"`
}

type clashConfig struct {
	DNS               *clashDNS                    `yaml:"dns,omitempty"`
	GeodataMode       bool                         `yaml:"geodata-mode,omitempty"`
	GeoAutoUpdate     bool                         `yaml:"geo-auto-update,omitempty"`
	GeodataLoader     string                       `yaml:"geodata-loader,omitempty"`
	GeoUpdateInterval int                          `yaml:"geo-update-interval,omitempty"`
	GeoXURL           *clashGeoxURL                `yaml:"geox-url,omitempty"`
	Proxies           []clashProxy                 `yaml:"proxies"`
	ProxyGroups       []clashProxyGroup            `yaml:"proxy-groups"`
	RuleProviders     map[string]clashRuleProvider `yaml:"rule-providers,omitempty"`
	Rules             []string                     `yaml:"rules"`
}

// ServeHTTP 处理 GET /sub/{token}：按 UA / ?format= 返回对应格式订阅内容；
// 浏览器（Accept 含 text/html 且无 ?format=）返回 SPA 壳（index.html）。
// 已到期（含试用流量用尽）或尚未生效（§9）的用户拒绝订阅内容（403）：
// 客户端无法再经旧链接更新订阅，浏览器仍可打开状态页查看；停用（disabled）维持
// 既有语义：订阅照常返回但节点为空。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	user, err := s.st.UserBySubToken(r.Context(), r.PathValue("token"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve subscription", err)
		return
	}

	format := r.URL.Query().Get("format")
	if format == "" {
		format = detectFormat(r)
	}
	if format == "browser" {
		s.setSubHeaders(w, r, user)
		s.serveSPA(w)
		return
	}
	if blocked, reason := subscriptionBlocked(user, time.Now()); blocked {
		http.Error(w, reason+"\n", http.StatusForbidden)
		return
	}
	s.setSubHeaders(w, r, user)
	// 订阅端点支持 ?format=<base>-pre 调试预览路径：不再落盘，按共享目录快照 +
	// 规则缓存按需实时渲染（内容、Content-Type 与 ETag/304 语义与旧落盘产物一致）。
	lookupFormat := "links"
	if isSubscriptionFormat(format) {
		lookupFormat = format
	} else if base, pre := strings.CutSuffix(format, "-pre"); pre && isSubscriptionFormat(base) {
		lookupFormat = base + "-pre"
	}
	// 下载文件名（Content-Disposition）：{套餐名|Lattix}，Clash Party 等客户端按该
	// 文件名命名订阅并展示套餐别名；面板侧缓存按 user_id 隔离，不依赖此名。
	w.Header().Set("Content-Disposition", s.subContentDisposition(r, user))
	s.rememberBaseURL(s.base(r))
	if err := s.publishPendingUser(r.Context(), user.ID); err != nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "subscription snapshot refresh failed; please retry\n", http.StatusServiceUnavailable)
		return
	}
	file, etag, err := s.loadPublishedSubscriptionFile(r.Context(), user.ID, lookupFormat)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "subscription snapshot has not been published\n", http.StatusServiceUnavailable)
			return
		}
		writeInternalError(w, "serve subscription", err)
		return
	}
	w.Header().Set("Content-Type", file.ContentType)
	w.Header().Set("X-Lattix-Subscription-Revision", strconv.FormatInt(file.Revision, 10))
	w.Header().Set("Last-Modified", file.GeneratedAt.UTC().Format(http.TimeFormat))
	etagHeader := etag
	if r.Method != http.MethodHead && requestAcceptsGzip(r) && !isUpgradeRequest(r) &&
		len(file.Content) > gzipMinSize && compressibleContentType(file.ContentType) &&
		w.Header().Get("Content-Encoding") == "" {
		// gzip 压缩响应对应弱 ETag；304 也返回同一弱标识，保持一致。
		etagHeader = weakenETag(etag)
	}
	w.Header().Set("ETag", etagHeader)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(file.Content)
}

// etagMatches 解析 If-None-Match（支持 "*"、逗号分隔与强弱 ETag 兼容比较）。
func etagMatches(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	current := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == current {
			return true
		}
	}
	return false
}

// ServeRuleHTTP serves an immutable, client-native rule artifact pinned by its
// source hash. Access is scoped by the same subscription token as the config.
func (s *Server) ServeRuleHTTP(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	user, err := s.st.UserBySubToken(r.Context(), r.PathValue("token"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve rule artifact", err)
		return
	}
	version := r.PathValue("version")
	format := r.PathValue("format")
	name := r.PathValue("name")
	if len(version) != 64 || !validHex(version) ||
		(format != "mihomo" && format != "singbox" && format != "quanx") || !safeTemplateID.MatchString(name) {
		http.Error(w, "invalid rule artifact path\n", http.StatusBadRequest)
		return
	}
	file, err := s.st.SubscriptionRuleFile(r.Context(), user.ID, version, format, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve rule artifact", err)
		return
	}
	w.Header().Set("Content-Type", file.ContentType)
	w.Header().Set("X-Lattix-Subscription-Revision", strconv.FormatInt(file.Revision, 10))
	w.Header().Set("Last-Modified", file.GeneratedAt.UTC().Format(http.TimeFormat))
	w.Header().Set("ETag", `"`+version+`-`+format+`"`)
	w.Header().Set("Cache-Control", "private, max-age=21600, immutable")
	_, _ = w.Write(file.Content)
}

// writeInternalError 把内部错误（DB 失败等 500 类）记入日志，并向匿名订阅客户端
// 返回通用文案：响应体不回显原始错误，避免泄露内部细节（安全评审 L3）。
func writeInternalError(w http.ResponseWriter, op string, err error) {
	log.Printf("sub: %s: %v", op, err)
	http.Error(w, "internal error\n", http.StatusInternalServerError)
}

// subscriptionBlocked 报告给定时刻是否必须拒绝该用户的订阅内容（§9）：
// 已到期（expired 标记，或 expires_at 已越过来不及等 sweeper —— 精确到秒立即拦截）、
// 流量配额停权（quota_exhausted，试用与普通用户一致）或尚未生效（effective_at 在未来）。
// 文案面向客户端展示，不回显内部细节。
func subscriptionBlocked(u *store.User, now time.Time) (bool, string) {
	if u.Expired || (u.ExpiresAt != nil && !u.ExpiresAt.After(now)) {
		return true, "subscription expired"
	}
	if u.QuotaExhausted {
		return true, "subscription quota exhausted"
	}
	if u.NotYetEffective(now) {
		return true, "subscription not yet effective"
	}
	return false, ""
}

func validHex(value string) bool {
	_, err := hex.DecodeString(value)
	return err == nil
}

// serveSPA 返回内嵌的 index.html（SPA 壳），前端 React Router 匹配 /sub/:token 渲染落地页。
func (s *Server) serveSPA(w http.ResponseWriter) {
	if len(s.spaHTML) == 0 {
		http.Error(w, "frontend not embedded\n", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(s.spaHTML)
}

// detectFormat 根据 User-Agent 识别客户端类型，返回格式标识。
// 浏览器（Accept 含 text/html）返回 "browser"；未识别返回 "links"。
func detectFormat(r *http.Request) string {
	ua := r.UserAgent()
	// 浏览器检测：Accept 含 text/html 且 UA 含 Mozilla。
	if strings.Contains(r.Header.Get("Accept"), "text/html") && strings.Contains(ua, "Mozilla") {
		return "browser"
	}
	uaLower := strings.ToLower(ua)
	switch {
	// sing-box 系
	case strings.Contains(uaLower, "sing-box"), strings.Contains(uaLower, "sfi"),
		strings.Contains(uaLower, "sfa"), strings.Contains(uaLower, "sfm"):
		return "singbox"
	// Quantumult X
	case strings.Contains(uaLower, "quantumult"):
		return "quanx"
	// Clash 系（lattixd / lattixad / lattixd-admin / LattixRelay / Clash Verge / mihomo / Stash / Surfboard / Loon / Egern / FlClash）
	case strings.Contains(uaLower, "lattixd"), strings.Contains(uaLower, "lattixad"),
		strings.Contains(uaLower, "lattixrelay"),
		strings.Contains(uaLower, "clash"), strings.Contains(uaLower, "mihomo"),
		strings.Contains(uaLower, "stash"), strings.Contains(uaLower, "surfboard"),
		strings.Contains(uaLower, "loon"), strings.Contains(uaLower, "egern"),
		strings.Contains(uaLower, "flclash"):
		return "clash"
	// Shadowrocket / v2rayNG / NekoBox → links
	case strings.Contains(uaLower, "shadowrocket"), strings.Contains(uaLower, "v2ray"),
		strings.Contains(uaLower, "nekobox"), strings.Contains(uaLower, "v2box"):
		return "links"
	default:
		return "links"
	}
}

// nodeName 返回节点显示名（管理员设置名称 > 回退 {ServerAlias}-{Protocol}-{Port}）。
func nodeName(n store.Node, rc shared.RealizedConfig) string {
	if n.Name != "" {
		return n.Name
	}
	return fmt.Sprintf("%s-%s-%d", n.ServerAlias, n.Protocol, rc.Port)
}

// proxyItem 是一个订阅条目的来源：节点行 + 生效值
// （链条目已把别名/地址/端口替换为入口侧，§21；其余字段取出口 realized_config）。
// external 非空时表示该条目来自外部订阅节点（凭据取自 config，不派生用户 UUID）。
// group 为来源分组名：面板管理节点为空，外部订阅节点为其外部订阅名称。
type proxyItem struct {
	node            store.Node
	rc              shared.RealizedConfig
	credential      string // 协议认证凭据（UUID/派生凭据）
	credentialEmail string // SOCKS/HTTP 统计身份（无冒号安全形式；空则回退 credential）
	external        *extsub.Node
	group           string
	// 设备专属订阅所需的资源元数据：
	chainID         int64 // 链条目所属链路；单机节点为 0
	hostServerID    int64 // 认证该条目凭据的服务器（节点/入口端点/出口共享监听）
	sharedEntry     bool  // 共享入口端点链（按 chain:<id> 派生设备凭据）
	serviceEndpoint bool  // hy2 出口共享监听链（按 chain:<id> 派生设备凭据）
}

// subscriptionItems assembles one entry per visible panel item, and all
// children of every visible external source. Visibility never changes credentials.
// 兼容入口：单次加载目录快照后复用统一的快照构建路径。
func (s *Server) subscriptionItems(r *http.Request, user *store.User, nodes []store.Node, hidden map[string]bool) ([]proxyItem, []string, error) {
	catalog, err := s.loadSubscriptionCatalog(r.Context())
	if err != nil {
		return nil, nil, err
	}
	return s.subscriptionItemsWithCatalog(r, user, nodes, hidden, catalog)
}

func (s *Server) subscriptionItemsWithCatalog(r *http.Request, user *store.User, nodes []store.Node, hidden map[string]bool, catalog *catalogSnapshot) ([]proxyItem, []string, error) {
	if blocked, _ := subscriptionBlocked(user, time.Now()); blocked || user.Disabled {
		return nil, nil, nil
	}
	ctx := r.Context()
	exitIDs := catalog.chainExitNodeIDs()
	items := []proxyItem{}
	for _, n := range nodes {
		id := subscriptionItemID("node", n.ID)
		if exitIDs[n.ID] || hidden[id] {
			continue
		}
		var rc shared.RealizedConfig
		if err := json.Unmarshal(n.RealizedConfig, &rc); err != nil {
			continue
		}
		items = append(items, proxyItem{node: n, rc: rc, hostServerID: n.ServerID})
	}
	allowed, assignments, err := s.userAccess(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	assignmentByChain := make(map[int64]store.UserChainAssignment, len(assignments))
	for _, assignment := range assignments {
		assignmentByChain[assignment.ChainID] = assignment
	}
	chains := catalog.chains()
	var warnings []string
	lookup := catalog.chainItemLookup()
	for _, chain := range chains {
		id := subscriptionItemID("chain", chain.ID)
		assignment, available := assignmentByChain[chain.ID]
		if !available || hidden[id] {
			continue
		}
		revision, revErr := catalog.chainRevision(chain.ID)
		if revErr != nil {
			warnings = append(warnings, fmt.Sprintf("链路「%s」未纳入订阅：%v", chainDisplayName(chain), revErr))
			continue
		}
		item, err := s.chainSubscriptionItemWithRevisionLookup(chain, allowed, assignment, &revision, lookup)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("链路「%s」未纳入订阅：%v", chainDisplayName(chain), err))
			continue
		}
		items = append(items, *item)
	}
	sources := catalog.externalSubscriptions()
	for _, source := range sources {
		id := subscriptionItemID("external", source.ID)
		if hidden[id] {
			continue
		}
		for _, chain := range catalog.externalChains(source.ID) {
			var ext extsub.Node
			if err := json.Unmarshal(chain.Config, &ext); err != nil {
				continue
			}
			items = append(items, proxyItem{external: &ext, group: source.Name})
		}
	}
	return items, warnings, nil
}

func subscriptionItemID(kind string, id int64) string {
	return kind + ":" + strconv.FormatInt(id, 10)
}

// chainDisplayName 返回链路显示名（名称为空时回退到 ID）。
func chainDisplayName(c store.Chain) string {
	if c.Name != "" {
		return c.Name
	}
	return fmt.Sprintf("#%d", c.ID)
}

// chainSubscriptionItem 构造单条链的订阅条目；不满足输出条件返回错误（调用方跳过）。
func (s *Server) chainSubscriptionItem(ctx context.Context, chain store.Chain, allowed map[int64]bool,
	assignments ...store.UserChainAssignment) (*proxyItem, error) {
	assignment := store.UserChainAssignment{}
	if len(assignments) > 0 {
		assignment = assignments[0]
	}
	revision, err := s.st.PublishedChainRevision(ctx, chain.ID)
	if err != nil {
		return nil, err
	}
	return s.chainSubscriptionItemWithRevisionLookup(chain, allowed, assignment, revision, s.storeChainItemLookup(ctx))
}

// chainSubscriptionItemWithRevision 复用已加载的修订快照（避免同一链重复解析）。
func (s *Server) chainSubscriptionItemWithRevision(ctx context.Context, chain store.Chain, allowed map[int64]bool,
	assignment store.UserChainAssignment, revision *store.ChainRevision) (*proxyItem, error) {
	return s.chainSubscriptionItemWithRevisionLookup(chain, allowed, assignment, revision, s.storeChainItemLookup(ctx))
}

// chainSubscriptionItemWithRevisionLookup 通过目录查询抽象构造链条目：普通路径
// 逐项查 store，发布批次路径从只读共享目录快照零 SQL 取数。
func (s *Server) chainSubscriptionItemWithRevisionLookup(chain store.Chain, allowed map[int64]bool,
	assignment store.UserChainAssignment, revision *store.ChainRevision, lookup chainItemLookup) (*proxyItem, error) {
	chainID := chain.ID
	if revision == nil {
		return nil, fmt.Errorf("链 %d 已发布修订缺失", chainID)
	}
	snapshot := revision.Snapshot
	if len(snapshot.Hops) < 1 {
		return nil, fmt.Errorf("链 %d 跳数不足", chainID)
	}
	entry := snapshot.Hops[0]
	if snapshot.EndpointID != 0 {
		endpoint, err := lookup.endpoint(snapshot.EndpointID)
		if err != nil {
			return nil, fmt.Errorf("链 %d 共享入口不存在", chainID)
		}
		// 已生效过的共享入口（realized_config 非空且端口有效）在 applying/failed
		// 期间仍沿用既有生效参数输出订阅（如服务器因流量耗尽离线导致链降级期间触发
		// 端点重同步、其他链路编辑/删链或用户变更，或新一轮重部署失败），避免客户端
		// 订阅更新时丢失节点锚定；仅尚未产生有效 realized_config 或处于 pending 时跳过。
		if endpoint.Status == store.EndpointStatusPending || len(endpoint.RealizedConfig) == 0 {
			if endpoint.Status == store.EndpointStatusFailed {
				return nil, fmt.Errorf("链 %d 共享入口部署失败: %s", chainID, endpoint.Error)
			}
			return nil, fmt.Errorf("链 %d 共享入口部署中，尚未生效", chainID)
		}
		var rc shared.RealizedConfig
		if err := json.Unmarshal(endpoint.RealizedConfig, &rc); err != nil || rc.Port == 0 {
			if endpoint.Status == store.EndpointStatusFailed {
				return nil, fmt.Errorf("链 %d 共享入口部署失败: %s", chainID, endpoint.Error)
			}
			return nil, fmt.Errorf("链 %d 共享入口 realized_config 不可用", chainID)
		}
		entrySrv, err := lookup.server(endpoint.ServerID)
		if err != nil {
			return nil, fmt.Errorf("链 %d 入口地址不可用", chainID)
		}
		// 入口地址实时解析（§9）：共享入口链的客户端同样连接入口跳，地址按入口跳
		// 所选引用解析（失效/空回退服务器默认地址），不做快照冻结。
		entryAddr := store.ResolveServerAddress(&entrySrv, entry.Address)
		if entryAddr == "" {
			return nil, fmt.Errorf("链 %d 入口地址不可用", chainID)
		}
		port := rc.Port
		if ranges, err := shared.ParsePortRanges(entrySrv.AllowedPorts); err == nil && len(ranges) > 0 {
			if public, ok := shared.PublicPort(ranges, port); ok {
				port = public
			}
		}
		rc.Port = port
		entryNode := store.Node{ID: snapshot.ServiceNodeID, Name: snapshot.Name,
			ServerID: snapshot.ServiceServerID, ServerAlias: entrySrv.Alias, ServerAddress: entryAddr,
			Protocol: shared.ProtocolVLESS, ConfigTemplate: endpoint.ConfigTemplate,
			RealizedConfig: endpoint.RealizedConfig, Status: store.NodeStatusActive}
		return &proxyItem{node: entryNode, rc: rc, credential: assignment.AccessUUID,
			chainID: chainID, hostServerID: endpoint.ServerID, sharedEntry: true}, nil
	}
	if !allowed[snapshot.ServiceNodeID] && snapshot.ServiceEndpointID == 0 {
		return nil, fmt.Errorf("链 %d 出口节点未分配给该用户", chainID)
	}
	node, err := lookup.node(snapshot.ServiceNodeID)
	if err != nil {
		return nil, err
	}
	var virtual shared.VirtualConfig
	if err := json.Unmarshal(snapshot.ServiceConfig, &virtual); err != nil || virtual.Protocol == "" {
		return nil, fmt.Errorf("链 %d 已发布协议配置不可用", chainID)
	}
	var rc shared.RealizedConfig
	if err := json.Unmarshal(snapshot.ServiceRealized, &rc); err != nil || rc.Port == 0 {
		return nil, fmt.Errorf("链 %d 出口 realized_config 不可用", chainID)
	}
	entrySrv, err := lookup.server(entry.ServerID)
	if err != nil {
		return nil, err
	}
	// 入口地址实时解析（§9）：hop 存的是对服务器地址列表的引用（随修订快照携带），
	// 引用失效/空时回退服务器当前默认地址——管理员改服务器地址立即生效，不做快照冻结。
	entryAddr := store.ResolveServerAddress(&entrySrv, entry.Address)
	if entryAddr == "" || entry.ForwardPort == 0 {
		return nil, fmt.Errorf("链 %d 入口地址/端口未就绪", chainID)
	}
	// 订阅端口取入口公网侧（非 1:1 映射时经端口段助手换算，§21）。
	port := entry.ForwardPort
	if ranges, err := shared.ParsePortRanges(entrySrv.AllowedPorts); err == nil && len(ranges) > 0 {
		if pub, ok := shared.PublicPort(ranges, port); ok {
			port = pub
		}
	}
	entryNode := node
	entryNode.Name = snapshot.Name
	entryNode.Protocol = virtual.Protocol
	entryNode.ConfigTemplate = append(json.RawMessage(nil), snapshot.ServiceConfig...)
	entryNode.RealizedConfig = append(json.RawMessage(nil), snapshot.ServiceRealized...)
	entryNode.ServerAlias = entrySrv.Alias
	entryNode.ServerAddress = entryAddr
	rc.Port = port
	return &proxyItem{node: entryNode, rc: rc, chainID: chainID,
		hostServerID: entryNode.ServerID, serviceEndpoint: snapshot.ServiceEndpointID != 0 && snapshot.EndpointID == 0}, nil
}

// buildProxy 按节点协议构造 mihomo 代理项；uuid 为该订阅用户自己的 UUID（§8/§9）。
// 节点命名优先使用管理员设置名称；名称为空时回退到 {服务器别名}-{协议}-{端口}。
func buildProxy(n store.Node, rc shared.RealizedConfig, uuid string) (clashProxy, error) {
	return buildProxyWithIdentity(n, rc, uuid, uuid)
}

// buildProxyWithIdentity 与 buildProxy 相同，但允许为 SOCKS/HTTP 指定独立于
// 凭据密码的协议安全统计身份（username），同时密码使用凭据 ID。
func buildProxyWithIdentity(n store.Node, rc shared.RealizedConfig, credentialID, identity string) (clashProxy, error) {
	if rc.Port == 0 {
		return clashProxy{}, fmt.Errorf("节点 %d 缺少生效端口", n.ID)
	}
	// 对当前协议允许省略的默认字段做归一化。
	if rc.Network == "" {
		rc.Network = shared.NetworkTCP
	}
	if rc.Fingerprint == "" {
		rc.Fingerprint = shared.FingerprintChrome
	}
	name := nodeName(n, rc)
	p := clashProxy{
		Name:   name,
		Type:   n.Protocol,
		Server: n.ServerAddress,
		Port:   rc.Port,
		UDP:    true,
	}
	switch n.Protocol {
	case shared.ProtocolVLESS:
		p.UUID = credentialID
		p.Network = rc.Network
		p.Flow = rc.Flow
		p.Encryption = rc.Encryption
		switch rc.EffectiveSecurity() {
		case shared.SecurityReality:
			p.TLS = true
			p.Servername = rc.ServerName
			applyReality(&p, rc)
		case shared.SecurityTLS:
			applyTLS(&p, rc)
		default:
			applyPlainTransport(&p, rc)
		}
	case shared.ProtocolVMess:
		zero := 0
		p.UUID = credentialID
		p.AlterID = &zero
		p.Cipher = vmessCipher(n.ConfigTemplate)
		p.Network = rc.Network
		switch rc.EffectiveSecurity() {
		case shared.SecurityReality:
			p.TLS = true
			p.Servername = rc.ServerName
			applyReality(&p, rc)
		case shared.SecurityTLS:
			applyTLS(&p, rc)
		default:
			applyPlainTransport(&p, rc)
		}
	case shared.ProtocolTrojan:
		p.Password = credentialID
		p.Network = rc.Network
		if rc.EffectiveSecurity() == shared.SecurityReality {
			p.SNI = rc.ServerName
			applyReality(&p, rc)
		} else {
			// tls（矩阵不允许 trojan×none）：普通 TLS 输出（清理 #2：不再无条件 applyReality）。
			applyTLS(&p, rc)
		}
	case shared.ProtocolShadowsocks:
		p.Type = "ss" // mihomo 类型名
		p.Cipher = rc.Method
		if shared.Is2022Method(rc.Method) {
			// 2022-blake3 多用户：客户端密码为 "节点PSK:用户密钥"。
			p.Password = rc.PSK + ":" + shared.SSUserPassword(credentialID, rc.Method)
		} else {
			p.Password = shared.SSUserPassword(credentialID, rc.Method)
		}
	case shared.ProtocolSocks:
		p.Type = "socks5"
		p.Username = identity
		p.Password = credentialID
	case shared.ProtocolHTTP:
		p.Username = identity
		p.Password = credentialID
		p.UDP = false
	case shared.ProtocolHysteria2:
		p.Type = "hysteria2" // mihomo 类型名
		p.Password = shared.Hy2UserPassword(credentialID)
		p.SNI = rc.SNI
		if rc.CertSHA256 != "" {
			p.Fingerprint = rc.CertSHA256 // 自签：证书 sha256 pin（mihomo fingerprint）
		}
		if rc.ObfsPassword != "" {
			p.Obfs = "salamander"
			p.ObfsPassword = rc.ObfsPassword
		}
		if rc.UpMbps > 0 {
			p.Up = fmt.Sprintf("%d Mbps", rc.UpMbps)
		}
		if rc.DownMbps > 0 {
			p.Down = fmt.Sprintf("%d Mbps", rc.DownMbps)
		}
		if rc.PortHop != "" {
			p.Ports = rc.PortHop // mihomo ports 多端口段
		}
	default:
		return clashProxy{}, fmt.Errorf("未知协议: %s", n.Protocol)
	}
	return p, nil
}

// applyReality 填充 reality 系协议共用的 TLS 指纹、reality-opts 与传输选项。
func applyReality(p *clashProxy, rc shared.RealizedConfig) {
	p.ClientFingerprint = rc.Fingerprint
	p.RealityOpts = &clashRealityOpts{PublicKey: rc.PublicKey, ShortID: rc.ShortID}
	switch rc.Network {
	case shared.NetworkGRPC:
		p.GrpcOpts = &clashGrpcOpts{ServiceName: rc.ServiceName}
	case shared.NetworkXHTTP:
		p.XhttpOpts = &clashXHTTPOpts{Path: rc.Path, Mode: rc.Mode, Host: rc.Host}
	}
}

// applyPlainTransport 填充 security=none 节点的传输选项（ws/httpupgrade/grpc/xhttp；tcp 无选项）。
// mihomo 无独立 httpupgrade network：映射为 network=ws + ws-opts.v2ray-http-upgrade。
func applyPlainTransport(p *clashProxy, rc shared.RealizedConfig) {
	switch rc.Network {
	case shared.NetworkGRPC:
		p.GrpcOpts = &clashGrpcOpts{ServiceName: rc.ServiceName}
	case shared.NetworkXHTTP:
		p.XhttpOpts = &clashXHTTPOpts{Path: rc.Path, Mode: rc.Mode, Host: rc.Host}
	case shared.NetworkWS:
		opts := clashWsOpts{Path: rc.Path}
		if rc.Host != "" {
			opts.Headers = map[string]string{"Host": rc.Host}
		}
		p.WsOpts = &opts
	case shared.NetworkHTTPUpgrade:
		p.Network = "ws"
		opts := clashWsOpts{Path: rc.Path, V2rayHTTPUpgrade: true}
		if rc.Host != "" {
			opts.Headers = map[string]string{"Host": rc.Host}
		}
		p.WsOpts = &opts
	}
}

// applyTLS 填充普通 tls（非 reality）安全层：servername/sni=SNI + uTLS 指纹 + 传输选项；
// 自签（CertSHA256 非空）输出证书 pin（mihomo fingerprint），ACME 走系统根验证（§3.4）。
func applyTLS(p *clashProxy, rc shared.RealizedConfig) {
	p.TLS = true
	if p.Type == shared.ProtocolTrojan {
		p.SNI = rc.SNI // mihomo trojan 的 SNI 字段名为 sni
	} else {
		p.Servername = rc.SNI
	}
	p.ClientFingerprint = rc.Fingerprint
	if rc.CertSHA256 != "" {
		p.Fingerprint = rc.CertSHA256
	}
	applyPlainTransport(p, rc)
}
