package sub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http/httptest"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"lattix/backend/internal/store"
)

// nativeTemplateOverride 是用户选用的原生格式模板覆盖（clash/singbox/quanx-config）。
type nativeTemplateOverride struct {
	format   string
	template store.SubscriptionTemplate
}

// userBundle 是单个用户从共享目录快照构建出的渲染输入（仅属该用户，不跨用户
// 共享可变状态）：正式发布与按需 -pre 渲染共用同一构建结果，保证内容等价。
type userBundle struct {
	user          *store.User
	profile       store.SubscriptionProfile
	policy        portablePolicy
	sourceLabel   string
	template      *store.SubscriptionTemplate
	items         []proxyItem
	nodes         []compiledNode
	warnings      []string
	panelShort    string
	baseURL       string
	cachedRules   []store.SubscriptionTemplateRule
	mihomoPolicy  portablePolicy
	singboxPolicy portablePolicy
	quanxPolicy   portablePolicy
	overrides     []nativeTemplateOverride
	sourceSHA     string
	linkFallback  string // links 渲染的兜底凭据（用户订阅=用户 UUID；设备订阅不允许回退，置空）
}

func isSubscriptionFormat(format string) bool {
	switch format {
	case "clash", "singbox", "quanx", "quanx-config", "links":
		return true
	}
	return false
}

func (b *userBundle) overrideFor(format string) (nativeTemplateOverride, bool) {
	for _, override := range b.overrides {
		if override.format == format {
			return override, true
		}
	}
	return nativeTemplateOverride{}, false
}

// buildUserBundle 使用共享只读目录快照完成单用户订阅的全部读取与策略编译：
// 目录/节点/链路/端点/模板/规则/全局设置均来自快照（零重复 SQL），仅用户行、
// profile、节点分配、链路分配与隐藏项按用户查询。
func (s *Server) buildUserBundle(ctx context.Context, userID int64, baseURL string, catalog *catalogSnapshot) (*userBundle, error) {
	user, err := s.st.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	profile, err := s.st.UserSubscriptionProfile(ctx, userID)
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
	nodes, compileWarnings, err := s.compileNodesWithCatalog(ctx, items, user.UUID, catalog)
	if err != nil {
		return nil, fmt.Errorf("编译订阅节点失败：%w", err)
	}
	panelShort := catalog.panelShort()
	warnings := append(append([]string{}, chainWarnings...), compileWarnings...)
	policyWarnings, err := expandPolicy(&policy, nodes, panelShort)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, policyWarnings...)
	if len(warnings) > 0 {
		log.Printf("sub: publish user %d (%s): %d item(s) skipped: %s",
			user.ID, user.Name, len(warnings), strings.Join(warnings, "; "))
	}
	cachedRules, err := cachedTemplateRulesWithCatalog(template, policy, catalog)
	if err != nil {
		return nil, err
	}
	mihomoPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "mihomo", baseURL, user.SubToken)
	if err != nil {
		return nil, err
	}
	singboxPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "singbox", baseURL, user.SubToken)
	if err != nil {
		return nil, err
	}
	quanxPolicy, err := rewriteRemoteRuleURLs(policy, cachedRules, "quanx", baseURL, user.SubToken)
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
		user.UUID, user.SubToken, baseURL, panelShort, sourceLabel, strings.Join(warnings, "\x00"))
	for _, override := range overrides {
		sourceSHA = contentSHA(sourceSHA + "\n" + override.format + ":" + override.template.ContentSHA256)
	}
	return &userBundle{
		user: user, profile: profile, policy: policy, sourceLabel: sourceLabel, template: template,
		items: items, nodes: nodes, warnings: warnings, panelShort: panelShort, baseURL: baseURL,
		cachedRules: cachedRules, mihomoPolicy: mihomoPolicy, singboxPolicy: singboxPolicy,
		quanxPolicy: quanxPolicy, overrides: overrides, sourceSHA: sourceSHA, linkFallback: user.UUID,
	}, nil
}

func resolvePolicyWithCatalog(profile store.SubscriptionProfile, catalog *catalogSnapshot) (portablePolicy, string, *store.SubscriptionTemplate, error) {
	if profile.Mode != store.SubscriptionModeTemplate {
		var selected []string
		if err := json.Unmarshal([]byte(profile.CategoriesJSON), &selected); err != nil {
			selected = append([]string(nil), presetCategories[profile.Preset]...)
		}
		policy, err := suggestedPolicy(sortedSelectedCategories(selected))
		return policy, "内置建议规则", nil, err
	}
	if profile.PortableTemplateID == "" {
		return portablePolicy{}, "", nil, errors.New("custom template mode requires a portable template")
	}
	template, err := catalog.templateByID(profile.PortableTemplateID)
	if err != nil {
		return portablePolicy{}, "", nil, fmt.Errorf("读取订阅模板 %q 失败：%w", profile.PortableTemplateID, err)
	}
	switch template.Kind {
	case "portable":
		policy, err := parsePortablePolicy(template.Content)
		if err != nil {
			return portablePolicy{}, "", nil, err
		}
		policy = selectTemplatePolicyGroups(policy, template.ID, profile.CategoriesJSON)
		return policy, template.Name, &template, nil
	case "acl4ssr":
		policy, err := parseACL4SSR(template.Content)
		if err != nil {
			return portablePolicy{}, "", nil, err
		}
		policy = selectTemplatePolicyGroups(policy, template.ID, profile.CategoriesJSON)
		return policy, template.Name, &template, nil
	default:
		return portablePolicy{}, "", nil, fmt.Errorf("template %s is not portable", template.Name)
	}
}

func (s *Server) itemsForUserWithCatalog(ctx context.Context, user *store.User, catalog *catalogSnapshot) ([]proxyItem, []string, error) {
	r := httptest.NewRequest("GET", "http://lattix.invalid/sub/compile", nil).WithContext(ctx)
	nodes := catalog.nodes()
	assigned, err := s.st.UserNodeIDs(ctx, user.ID)
	if err != nil {
		return nil, nil, err
	}
	allowed := make(map[int64]bool, len(assigned))
	for _, id := range assigned {
		allowed[id] = true
	}
	active := make([]store.Node, 0, len(assigned))
	for _, node := range nodes {
		if allowed[node.ID] && node.Status == store.NodeStatusActive && len(node.RealizedConfig) > 0 {
			active = append(active, node)
		}
	}
	hidden, err := s.st.UserHiddenSubscriptionItems(ctx, user.ID)
	if err != nil {
		return nil, nil, err
	}
	return s.subscriptionItemsWithCatalog(r, user, active, hidden, catalog)
}

func (s *Server) compileNodesWithCatalog(ctx context.Context, items []proxyItem, uuid string, catalog *catalogSnapshot) ([]compiledNode, []string, error) {
	out := make([]compiledNode, 0, len(items))
	var warnings []string
	for _, item := range items {
		if item.external != nil {
			clash, err := buildExternalClash(*item.external)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			singbox, err := buildExternalSingbox(*item.external)
			if err != nil {
				warnings = append(warnings, err.Error())
			}
			out = append(out, compiledNode{
				Name: clash.Name, CountryCode: inferNodeCountry(clash.Name),
				Group: item.group,
				Clash: clash, Singbox: singbox,
				QuanX: buildExternalQuanX(*item.external),
			})
			continue
		}
		credential := item.credential
		if credential == "" {
			credential = uuid
		}
		identity := item.credentialEmail
		if identity == "" {
			identity = credential
		}
		clash, err := buildProxyWithIdentity(item.node, item.rc, credential, identity)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("节点「%s」构造 clash 代理失败：%v", item.node.Name, err))
			continue
		}
		singbox, err := buildSbOutboundWithIdentity(item.node, item.rc, credential, identity)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("节点「%s」构造 sing-box 出站失败：%v", item.node.Name, err))
			continue
		}
		country := ""
		if server, serverErr := catalog.serverByID(item.node.ServerID); serverErr == nil {
			country = strings.ToUpper(server.CountryCode)
		}
		out = append(out, compiledNode{
			Name: clash.Name, CountryCode: country, Clash: clash, Singbox: singbox,
			QuanX: buildQuanXLine(item.node, item.rc, credential),
		})
	}
	return out, warnings, nil
}

// renderFinalFiles 渲染五个正式交付格式（不再生成 -pre 调试中间态）。
func (b *userBundle) renderFinalFiles() (map[string]store.SubscriptionFile, map[string][]byte, error) {
	files := make(map[string]store.SubscriptionFile, len(subscriptionFormats))
	visible := make(map[string][]byte, len(subscriptionFormats))
	add := func(format, contentType string, content []byte, err error) error {
		if err != nil {
			return fmt.Errorf("generate %s: %w", format, err)
		}
		// 交付内容不得残留预编译占位符（残留 = 解压环节遗漏）。
		if err := assertNoPrecompiledPlaceholders(format, content); err != nil {
			return err
		}
		files[format] = store.SubscriptionFile{Format: format, ContentType: contentType, Content: content}
		visible[format] = content
		return nil
	}
	mihomoBody, renderErr := yaml.Marshal(renderMihomoPre(b.mihomoPolicy).expand(b.nodes))
	if renderErr == nil {
		renderErr = assertNoPrecompiledPlaceholders("clash", mihomoBody)
	}
	if renderErr == nil {
		mihomoBody = append([]byte("# Generated by Lattix. Template source and license are recorded in the panel.\n"), mihomoBody...)
	}
	if err := add("clash", "text/yaml; charset=utf-8", mihomoBody, renderErr); err != nil {
		return nil, nil, err
	}
	content, renderErr := json.MarshalIndent(renderSingboxPre(b.singboxPolicy).expand(b.nodes), "", "  ")
	if err := add("singbox", "application/json; charset=utf-8", content, renderErr); err != nil {
		return nil, nil, err
	}
	if err := add("quanx", "text/plain; charset=utf-8", []byte(renderQuanXNodes(b.nodes)), nil); err != nil {
		return nil, nil, err
	}
	if err := add("quanx-config", "text/plain; charset=utf-8", renderQuanXConfigPre(b.quanxPolicy).expand(b.nodes), nil); err != nil {
		return nil, nil, err
	}
	if err := add("links", "text/plain; charset=utf-8", renderLinksPre(b.items, b.linkFallback).expand(), nil); err != nil {
		return nil, nil, err
	}
	// Native templates replace only their matching renderer. Other formats keep
	// the portable policy output from the same snapshot.
	for _, override := range b.overrides {
		format, nativeTemplate := override.format, override.template
		nativePolicy := b.mihomoPolicy
		if format == "singbox" {
			nativePolicy = b.singboxPolicy
		} else if format == "quanx-config" {
			nativePolicy = b.quanxPolicy
		}
		_, finalContent, templateErr := applyNativeTemplateFull(format, nativeTemplate.Content, nativePolicy, b.nodes, b.panelShort)
		if templateErr != nil {
			return nil, nil, templateErr
		}
		if templateErr = assertNoPrecompiledPlaceholders(format, finalContent); templateErr != nil {
			return nil, nil, templateErr
		}
		file := files[format]
		file.Content = finalContent
		files[format] = file
		visible[format] = finalContent
	}
	return files, visible, nil
}

// renderPreFile 按需渲染单个格式的 -pre 调试中间态（占位符未解压），与改造前
// 发布阶段落盘的 <format>-pre 内容、Content-Type 完全一致。
func (b *userBundle) renderPreFile(format string) ([]byte, string, error) {
	switch format {
	case "clash":
		if override, ok := b.overrideFor("clash"); ok {
			pre, _, err := applyNativeTemplateFull("clash", override.template.Content, b.mihomoPolicy, b.nodes, b.panelShort)
			return pre, "text/yaml; charset=utf-8", err
		}
		pre, err := renderMihomoPre(b.mihomoPolicy).artifact()
		return pre, "text/yaml; charset=utf-8", err
	case "singbox":
		if override, ok := b.overrideFor("singbox"); ok {
			pre, _, err := applyNativeTemplateFull("singbox", override.template.Content, b.singboxPolicy, b.nodes, b.panelShort)
			return pre, "application/json; charset=utf-8", err
		}
		pre, err := renderSingboxPre(b.singboxPolicy).artifact()
		return pre, "application/json; charset=utf-8", err
	case "quanx":
		return []byte(renderQuanXNodesPre()), "text/plain; charset=utf-8", nil
	case "quanx-config":
		if override, ok := b.overrideFor("quanx-config"); ok {
			pre, _, err := applyNativeTemplateFull("quanx-config", override.template.Content, b.quanxPolicy, b.nodes, b.panelShort)
			return pre, "text/plain; charset=utf-8", err
		}
		return renderQuanXConfigPre(b.quanxPolicy).artifact(), "text/plain; charset=utf-8", nil
	case "links":
		return renderLinksPre(b.items, b.user.UUID).artifact(), "text/plain; charset=utf-8", nil
	default:
		return nil, "", fmt.Errorf("unsupported subscription format %q", format)
	}
}

// renderPreSubscriptionFile 是 store 的 -pre 按需渲染回调：当前快照无旧版落盘
// <format>-pre 行时，用共享目录快照与规则缓存实时渲染，返回原快照修订号/生成
// 时间/warnings，保证面板预览 API 与公共 -pre 路径的兼容。
func (s *Server) renderPreSubscriptionFile(ctx context.Context, userID int64, format string) (store.SubscriptionFile, error) {
	if !isSubscriptionFormat(format) {
		return store.SubscriptionFile{}, store.ErrNotFound
	}
	details, ok, err := s.st.PublishedSubscriptionDetails(ctx, userID)
	if err != nil {
		return store.SubscriptionFile{}, err
	}
	if !ok {
		return store.SubscriptionFile{}, store.ErrNotFound
	}
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		return store.SubscriptionFile{}, err
	}
	baseURL := details.BaseURL
	if baseURL == "" {
		baseURL = s.currentBaseURL()
	}
	bundle, err := s.buildUserBundle(ctx, userID, baseURL, catalog)
	if err != nil {
		return store.SubscriptionFile{}, err
	}
	content, contentType, err := bundle.renderPreFile(format)
	if err != nil {
		return store.SubscriptionFile{}, err
	}
	return store.SubscriptionFile{
		SnapshotID: details.SnapshotID, Revision: details.Revision,
		Format: format + "-pre", ContentType: contentType, Content: content,
		Warnings: details.Warnings, GeneratedAt: details.GeneratedAt,
	}, nil
}
