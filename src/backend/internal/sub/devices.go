package sub

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// buildDeviceBundle 为单台设备构建订阅渲染输入：沿用用户的可见性、模板、分流策略
// 与生命周期，但受管节点的凭据全部替换为设备专属派生凭据（ID 认证与 Xray 统计
// 身份分离），不含主订阅令牌/其他设备信息；服务器不支持设备凭据（旧 Agent）的
// 节点被明确跳过并记入 warnings，绝不静默生成不可用配置。
func (s *Server) buildDeviceBundle(ctx context.Context, device *store.UserDevice, baseURL string, catalog *catalogSnapshot) (*userBundle, error) {
	user, err := s.st.UserByID(ctx, device.UserID)
	if err != nil {
		return nil, err
	}
	profile, err := s.st.UserSubscriptionProfile(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	profile = store.EffectiveProfile(profile, catalog.defaultConfig())
	policy, sourceLabel, template, err := resolvePolicyWithCatalog(profile, catalog)
	if err != nil {
		return nil, err
	}
	policy.disableRegionGroups = profile.DisableRegionGroups
	items, chainWarnings, err := s.itemsForUserWithCatalog(ctx, user, catalog)
	if err != nil {
		return nil, fmt.Errorf("读取订阅节点失败：%w", err)
	}
	if user.Expired || user.Disabled || user.QuotaExhausted || user.NotYetEffective(time.Now()) {
		items = nil
	}
	warnings := append([]string{}, chainWarnings...)
	deviceItems := make([]proxyItem, 0, len(items))
	for _, item := range items {
		if item.external != nil {
			deviceItems = append(deviceItems, item)
			continue
		}
		if item.hostServerID != 0 {
			if server, serverErr := catalog.serverByID(item.hostServerID); serverErr != nil || !server.SupportsDeviceCredentials() {
				warnings = append(warnings, fmt.Sprintf("节点「%s」所在服务器不支持设备凭据（旧版 Agent），未纳入设备订阅", item.node.Name))
				continue
			}
		}
		scope := fmt.Sprintf("node:%d", item.node.ID)
		chainID := int64(0)
		if item.chainID != 0 && (item.sharedEntry || item.serviceEndpoint) {
			scope = fmt.Sprintf("chain:%d", item.chainID)
			chainID = item.chainID
		}
		credential := store.DeviceCredential(device.Secret, scope)
		if credential == "" {
			warnings = append(warnings, fmt.Sprintf("节点「%s」设备凭据派生失败，未纳入设备订阅", item.node.Name))
			continue
		}
		item.credential = credential
		// SOCKS/HTTP accounts 使用无冒号安全统计身份（HTTP Basic 用户名不可含冒号），
		// 其余协议保持 device:<public_id>[:<chain_id>]；客户端与服务端同源。
		item.credentialEmail = shared.FormatDeviceIdentityForProtocol(item.node.Protocol, device.PublicID, chainID)
		deviceItems = append(deviceItems, item)
	}
	nodes, compileWarnings, err := s.compileNodesWithCatalog(ctx, deviceItems, "", catalog)
	if err != nil {
		return nil, fmt.Errorf("编译设备订阅节点失败：%w", err)
	}
	panelShort := catalog.panelShort()
	warnings = append(warnings, compileWarnings...)
	policyWarnings, err := expandPolicy(&policy, nodes, panelShort)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, policyWarnings...)
	if len(warnings) > 0 {
		log.Printf("sub: publish device %d (%s): %d item(s) skipped: %s",
			device.ID, device.Name, len(warnings), strings.Join(warnings, "; "))
	}
	cachedRules, err := cachedTemplateRulesWithCatalog(template, policy, catalog)
	if err != nil {
		return nil, err
	}
	mihomoPolicy, err := rewriteRemoteRuleURLsWithPrefix(policy, cachedRules, "mihomo", baseURL, device.SubToken, "/d/")
	if err != nil {
		return nil, err
	}
	singboxPolicy, err := rewriteRemoteRuleURLsWithPrefix(policy, cachedRules, "singbox", baseURL, device.SubToken, "/d/")
	if err != nil {
		return nil, err
	}
	quanxPolicy, err := rewriteRemoteRuleURLsWithPrefix(policy, cachedRules, "quanx", baseURL, device.SubToken, "/d/")
	if err != nil {
		return nil, err
	}
	overrides := make([]nativeTemplateOverride, 0, 3)
	for _, override := range []struct{ format, templateID string }{
		{"clash", profile.MihomoTemplateID},
		{"singbox", profile.SingboxTemplateID},
		{"quanx-config", profile.QuanXTemplateID},
	} {
		if override.templateID == "" {
			continue
		}
		nativeTemplate, templateErr := catalog.templateByID(override.templateID)
		if templateErr != nil {
			return nil, fmt.Errorf("load native template %s: %w", override.templateID, templateErr)
		}
		overrides = append(overrides, nativeTemplateOverride{format: override.format, template: nativeTemplate})
	}
	sourceSHA := snapshotSourceSHA(policy, cachedRules, nodes,
		user.UUID, device.SubToken, device.PublicID, baseURL, panelShort, sourceLabel, strings.Join(warnings, "\x00"))
	for _, override := range overrides {
		sourceSHA = contentSHA(sourceSHA + "\n" + override.format + ":" + override.template.ContentSHA256)
	}
	return &userBundle{
		user: user, profile: profile, policy: policy, sourceLabel: sourceLabel, template: template,
		items: deviceItems, nodes: nodes, warnings: warnings, panelShort: panelShort, baseURL: baseURL,
		cachedRules: cachedRules, mihomoPolicy: mihomoPolicy, singboxPolicy: singboxPolicy,
		quanxPolicy: quanxPolicy, overrides: overrides, sourceSHA: sourceSHA, linkFallback: "",
	}, nil
}

// publishDeviceLockedModeWithCatalog 在持有用户发布锁时发布单台设备快照。
func (s *Server) publishDeviceLockedModeWithCatalog(ctx context.Context, device *store.UserDevice, baseURL string, allowSkip bool, catalog *catalogSnapshot) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("subscription: publish device %d panic: %v\n%s", device.ID, r, debug.Stack())
			err = s.devicePublishFailure(ctx, device.ID, fmt.Errorf("发布渲染异常：%v", r))
		}
	}()
	if device.Revoked() {
		return nil
	}
	if catalog == nil {
		catalog, err = s.loadSubscriptionCatalog(ctx)
		if err != nil {
			return s.devicePublishFailure(ctx, device.ID, fmt.Errorf("读取订阅目录失败：%w", err))
		}
	} else if catalog.loadedEpoch < s.catalogEpoch.Load() {
		fresh, refreshErr := s.freshCatalog(ctx, catalog, 0)
		if refreshErr != nil {
			return s.devicePublishFailure(ctx, device.ID, fmt.Errorf("读取订阅目录失败：%w", refreshErr))
		}
		catalog = fresh
	}
	bundle, err := s.buildDeviceBundle(ctx, device, baseURL, catalog)
	if err != nil {
		return s.devicePublishFailure(ctx, device.ID, err)
	}
	if allowSkip && device.GenerationStatus == store.SubscriptionGenerationReady {
		if meta, ok, metaErr := s.st.DeviceSubscriptionMeta(ctx, device.ID); metaErr == nil && ok && meta.SourceSHA == bundle.sourceSHA {
			return nil
		}
	}
	ruleFiles, err := s.buildRuleArtifactsCachedContext(ctx, bundle.cachedRules)
	if err != nil {
		return s.devicePublishFailure(ctx, device.ID, err)
	}
	files, _, err := bundle.renderFinalFiles()
	if err != nil {
		return s.devicePublishFailure(ctx, device.ID, err)
	}
	if _, err := s.st.PublishDeviceSubscriptionSnapshot(ctx, device.ID, bundle.sourceLabel,
		bundle.sourceSHA, baseURL, files, ruleFiles, bundle.warnings); err != nil {
		return s.devicePublishFailure(ctx, device.ID, err)
	}
	s.invalidateDeviceFiles(device.ID)
	return nil
}

func (s *Server) devicePublishFailure(ctx context.Context, deviceID int64, err error) error {
	_ = s.st.SetUserDeviceGeneration(ctx, deviceID, store.SubscriptionGenerationError, err.Error())
	return err
}

// publishDevicesForUserLocked 重新发布用户全部未撤销设备的专属订阅（调用方持有
// 用户发布锁，与用户快照发布共用同一锁保证顺序与一致性）。单台失败只记录错误，
// 不阻断用户订阅与其他设备。
func (s *Server) publishDevicesForUserLocked(ctx context.Context, userID int64, baseURL string, allowSkip bool, catalog *catalogSnapshot) {
	devices, err := s.st.ListUserDevices(ctx, userID, false)
	if err != nil {
		log.Printf("subscription: list devices for user %d: %v", userID, err)
		return
	}
	for i := range devices {
		device := devices[i]
		if err := s.publishDeviceLockedModeWithCatalog(ctx, &device, baseURL, allowSkip, catalog); err != nil {
			log.Printf("subscription: publish device %d for user %d: %v", device.ID, userID, err)
		}
	}
}

// PublishDeviceNow 显式重新发布某台设备（管理员重试/设备创建后立即就绪）；返回时
// 全部格式已原子发布，失败直接返回。
func (s *Server) PublishDeviceNow(ctx context.Context, deviceID int64, baseURL string) error {
	device, err := s.st.UserDeviceByID(ctx, deviceID)
	if err != nil {
		return err
	}
	if baseURL == "" {
		baseURL = s.currentBaseURL()
	}
	lock := s.publishLock(device.UserID)
	lock.Lock()
	defer lock.Unlock()
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		return s.devicePublishFailure(ctx, deviceID, fmt.Errorf("读取订阅目录失败：%w", err))
	}
	return s.publishDeviceLockedModeWithCatalog(ctx, device, baseURL, false, catalog)
}

func (s *Server) ensureDeviceSnapshot(ctx context.Context, device *store.UserDevice, baseURL string) error {
	if _, _, err := s.loadDeviceSubscriptionFile(ctx, device.ID, "links"); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return s.PublishDeviceNow(ctx, device.ID, baseURL)
}

// ServeDeviceHTTP 处理 GET /d/{token}：设备专属订阅端点。设备令牌只授予该设备的
// 订阅内容（设备凭据），不泄露主订阅链接/其他设备/管理能力；缓存、ETag 与内容
// 均按设备隔离；撤销设备后链接立即 404。
func (s *Server) ServeDeviceHTTP(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	device, err := s.st.UserDeviceBySubToken(r.Context(), r.PathValue("token"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve device subscription", err)
		return
	}
	if device.Revoked() {
		http.Error(w, "subscription not found\n", http.StatusNotFound)
		return
	}
	user, err := s.st.UserByID(r.Context(), device.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "subscription not found\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve device subscription", err)
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = detectFormat(r)
	}
	if format == "browser" {
		s.serveDeviceLanding(w, r, device, user)
		return
	}
	if blocked, reason := subscriptionBlocked(user, time.Now()); blocked {
		http.Error(w, reason+"\n", http.StatusForbidden)
		return
	}
	s.setSubHeaders(w, r, user)
	lookupFormat := "links"
	if isSubscriptionFormat(format) {
		lookupFormat = format
	} else if base, pre := strings.CutSuffix(format, "-pre"); pre && isSubscriptionFormat(base) {
		// 设备专属快照只发布最终格式（不含 -pre 调试预览）；明确返回 400，避免客户端
		// 误以为 503 是暂时性发布延迟而无限重试。
		w.Header().Set("Retry-After", "")
		http.Error(w, "device subscription does not support -pre preview format; use a final format\n", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Disposition", s.subContentDisposition(r, user))
	s.rememberBaseURL(s.base(r))
	if err := s.publishPendingUser(r.Context(), user.ID); err != nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "subscription snapshot refresh failed; please retry\n", http.StatusServiceUnavailable)
		return
	}
	// 设备快照需就绪（ready）才可信：生成失败/未生成时主动重试一次，仍失败返回 503
	// 让客户端稍后重试，绝不返回携带旧令牌/旧凭据的过期内容。
	if latest, latestErr := s.st.UserDeviceByID(r.Context(), device.ID); latestErr == nil {
		device = latest
	}
	snapshotReady := device.GenerationStatus == store.SubscriptionGenerationReady
	if !snapshotReady {
		if pubErr := s.PublishDeviceNow(r.Context(), device.ID, s.rememberedBaseURL(r)); pubErr != nil {
			log.Printf("sub: device %d snapshot ensure: %v", device.ID, pubErr)
			w.Header().Set("Retry-After", "5")
			http.Error(w, "device subscription snapshot is not ready; please retry\n", http.StatusServiceUnavailable)
			return
		}
	}
	file, etag, err := s.loadDeviceSubscriptionFile(r.Context(), device.ID, lookupFormat)
	if errors.Is(err, store.ErrNotFound) {
		if pubErr := s.ensureDeviceSnapshot(r.Context(), device, s.rememberedBaseURL(r)); pubErr != nil {
			log.Printf("sub: device %d snapshot ensure: %v", device.ID, pubErr)
			w.Header().Set("Retry-After", "5")
			http.Error(w, "device subscription snapshot is not ready; please retry\n", http.StatusServiceUnavailable)
			return
		}
		file, etag, err = s.loadDeviceSubscriptionFile(r.Context(), device.ID, lookupFormat)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "device subscription snapshot has not been published\n", http.StatusServiceUnavailable)
			return
		}
		writeInternalError(w, "serve device subscription", err)
		return
	}
	w.Header().Set("Content-Type", file.ContentType)
	w.Header().Set("X-Lattix-Subscription-Revision", strconv.FormatInt(file.Revision, 10))
	w.Header().Set("Last-Modified", file.GeneratedAt.UTC().Format(http.TimeFormat))
	etagHeader := etag
	if r.Method != http.MethodHead && requestAcceptsGzip(r) && !isUpgradeRequest(r) &&
		len(file.Content) > gzipMinSize && compressibleContentType(file.ContentType) &&
		w.Header().Get("Content-Encoding") == "" {
		etagHeader = weakenETag(etag)
	}
	w.Header().Set("ETag", etagHeader)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(file.Content)
}

func (s *Server) rememberedBaseURL(r *http.Request) string {
	if base := s.base(r); base != "" {
		return base
	}
	return s.currentBaseURL()
}

// ServeDeviceRuleHTTP 提供设备专属订阅引用的规则制品（/d/{token}/rules/...），
// 与用户规则端点相同的内容寻址/ETag 语义，但按设备令牌鉴权与快照隔离。
func (s *Server) ServeDeviceRuleHTTP(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	device, err := s.st.UserDeviceBySubToken(r.Context(), r.PathValue("token"))
	if err != nil || device.Revoked() {
		http.Error(w, "not found\n", http.StatusNotFound)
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
	file, err := s.st.PublishedDeviceSubscriptionRuleFile(r.Context(), device.ID, version, format, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return
		}
		writeInternalError(w, "serve device rule artifact", err)
		return
	}
	w.Header().Set("Content-Type", file.ContentType)
	w.Header().Set("X-Lattix-Subscription-Revision", strconv.FormatInt(file.Revision, 10))
	w.Header().Set("Last-Modified", file.GeneratedAt.UTC().Format(http.TimeFormat))
	w.Header().Set("ETag", `"`+version+"-"+format+`"`)
	w.Header().Set("Cache-Control", "private, max-age=21600, immutable")
	_, _ = w.Write(file.Content)
}

func (s *Server) serveDeviceLanding(w http.ResponseWriter, r *http.Request, device *store.UserDevice, user *store.User) {
	status := "请在代理客户端中导入本专属订阅链接。"
	if blocked, reason := subscriptionBlocked(user, time.Now()); blocked {
		status = "当前订阅不可用：" + reason
	} else if user.Disabled {
		status = "订阅已停用。"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Lattix 设备订阅</title><body style="margin:0;padding:32px;background:#14100d;color:#f2eae0;font-family:system-ui,sans-serif"><main style="max-width:520px;margin:0 auto;padding:24px;border:1px solid rgba(255,255,255,.12);border-radius:20px;background:#171210"><h1 style="font-size:20px;margin:0 0 8px">Lattix 设备订阅</h1><p style="color:#bcada0;margin:0 0 12px">设备：%s</p><p style="line-height:1.6;margin:0">%s</p><p style="color:#bcada0;font-size:12px;line-height:1.6;margin-top:16px">专属订阅仅用于该设备；请勿分享。设备凭据与主订阅隔离，撤销后本链接立即失效。</p></main></body></html>`,
		html.EscapeString(device.Name), html.EscapeString(status))
}
