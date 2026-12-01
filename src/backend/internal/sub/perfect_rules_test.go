package sub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func TestBuiltInPerfectRulesLifecycleAndGuards(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 预先写入陈旧的 builtin 正文与已缓存的 github 正文，验证重启/初始化时
	// builtin 会同步更新正文，而 github 模板保留既有缓存正文。
	if err := st.EnsureSubscriptionTemplate(ctx, store.SubscriptionTemplate{
		ID: "perfect-rules-standard", Name: "Old", Kind: "portable", Origin: "builtin",
		SourceURL: "https://github.com/n0de-sudo/Perfect-Rules", Content: "stale", ContentSHA256: "stale", Readonly: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureSubscriptionTemplate(ctx, store.SubscriptionTemplate{
		ID: "acl4ssr-standard", Name: "ACL4SSR", Kind: "acl4ssr", Origin: "github",
		SourceURL: "https://raw.githubusercontent.com/ACL4SSR/ACL4SSR/master/Clash/config/ACL4SSR.ini",
		Content:   "cached-github-content", ContentSHA256: "cached-sha", Readonly: true,
	}); err != nil {
		t.Fatal(err)
	}

	server := New(st, nil, nil)
	server.files = &fakeFileRequester{content: map[string]string{}, errors: map[string]error{}}

	for _, id := range []string{"perfect-rules-standard", "perfect-rules-lite"} {
		tpl, err := st.SubscriptionTemplateByID(ctx, id)
		if err != nil {
			t.Fatalf("built-in template %s missing: %v", id, err)
		}
		if tpl.Origin != "builtin" || !tpl.Readonly || tpl.Kind != "portable" {
			t.Fatalf("built-in template %s metadata = %+v", id, tpl)
		}
		if strings.TrimSpace(tpl.Content) == "" || tpl.Content == "stale" || tpl.ContentSHA256 == "" || tpl.ContentSHA256 == "stale" {
			t.Fatalf("built-in template %s content not initialized/updated", id)
		}
		if _, err := parsePortablePolicy(tpl.Content); err != nil {
			t.Fatalf("built-in template %s invalid portable policy: %v", id, err)
		}
		if _, err := server.SaveTemplate(ctx, store.SubscriptionTemplate{
			ID: id, Name: "override", Kind: "portable", Content: tpl.Content,
		}); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("overwrite built-in template %s error = %v", id, err)
		}
		if err := server.DeleteTemplate(ctx, id); err == nil {
			t.Fatalf("delete built-in template %s unexpectedly succeeded", id)
		}
		cloned, err := server.CloneTemplate(ctx, id, "")
		if err != nil {
			t.Fatalf("clone built-in template %s failed: %v", id, err)
		}
		if cloned.Readonly || cloned.Origin != "local" {
			t.Fatalf("cloned template metadata = %+v", cloned)
		}
		// RefreshTemplates(id) 必须跳过 builtin，不发起任何外部请求。
		if err := server.RefreshTemplates(ctx, id); err != nil {
			t.Fatalf("refresh built-in template %s failed: %v", id, err)
		}
	}

	githubTpl, err := st.SubscriptionTemplateByID(ctx, "acl4ssr-standard")
	if err != nil {
		t.Fatal(err)
	}
	if githubTpl.Content != "cached-github-content" || githubTpl.ContentSHA256 != "cached-sha" {
		t.Fatalf("EnsureSubscriptionTemplate overwrote github cache: %+v", githubTpl)
	}
}

func TestPublishBuiltInPerfectRulesAcrossFormatsAndRegionConfigs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var nodeIDs []int64
	for _, region := range []struct {
		alias, country string
		port           int
	}{
		{"hk-1", "HK", 443},
		{"jp-1", "JP", 444},
		{"us-1", "US", 445},
		{"de-1", "DE", 446},
	} {
		srvID, err := st.CreateServer(ctx, store.ServerDraft{
			Alias: region.alias, Address: region.alias + ".example.com",
			BootstrapToken: "tok-" + region.alias, MachineType: store.MachineTypeDirect, CountryCode: region.country,
		})
		if err != nil {
			t.Fatal(err)
		}
		virtual, _ := json.Marshal(shared.VirtualConfig{Protocol: shared.ProtocolVLESS, Network: shared.NetworkTCP, Template: json.RawMessage(`{}`)})
		nodeID, err := st.InsertNode(ctx, region.alias+" node", srvID, shared.ProtocolVLESS, nil, virtual)
		if err != nil {
			t.Fatal(err)
		}
		realized, _ := json.Marshal(shared.RealizedConfig{
			Port: region.port, Network: shared.NetworkTCP, PublicKey: "pk", ShortID: "abcd", ServerName: "example.com",
		})
		if err := st.SetNodeActive(ctx, nodeID, realized); err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, nodeID)
	}

	server := New(st, nil, nil)

	// 1. 多地区节点 + Perfect-Rules 完美分流 + 地区分组开启
	userID, err := st.InsertUser(ctx, "pr-user", "00000000-0000-0000-0000-000000000101", "pr-tok-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetUserNodes(ctx, userID, nodeIDs); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveUserSubscriptionProfile(ctx, store.SubscriptionProfile{
		UserID: userID, Mode: store.SubscriptionModeTemplate, Preset: "balanced",
		CategoriesJSON: `[]`, PortableTemplateID: "perfect-rules-standard",
		GenerationStatus: store.SubscriptionGenerationMissing,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatal(err)
	}
	clashText := string(res.Files["clash"])
	var clashDoc struct {
		GeodataMode bool     `yaml:"geodata-mode"`
		Rules       []string `yaml:"rules"`
	}
	if err := yaml.Unmarshal(res.Files["clash"], &clashDoc); err != nil {
		t.Fatalf("parse clash YAML: %v\n%s", err, clashText)
	}
	if !clashDoc.GeodataMode {
		t.Fatalf("expected geodata-mode: true in clash output")
	}
	assertRuleOrder(t, clashDoc.Rules, []string{
		"GEOSITE,private,DIRECT",
		"GEOSITE,category-ads-all,🛑 广告拦截",
		"DOMAIN,ipinfo.io,🔬 网络检测",
		"GEOSITE,category-ai-!cn,🤖 AI 服务",
		"GEOSITE,youtube,📺 油管视频",
		"GEOSITE,category-cryptocurrency,🪙 币圈专用",
		"DOMAIN-SUFFIX,steamcontent.com,🇨🇳 国内直连",
		"GEOSITE,steam,🎮 游戏平台",
		"GEOSITE,google,🔍 谷歌服务",
		"GEOSITE,cn,🇨🇳 国内直连",
		"GEOIP,cn,🇨🇳 国内直连,no-resolve",
		"MATCH,🚀 默认代理",
	})
	for _, wantIPRule := range []string{
		"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
		"GEOIP,private,DIRECT,no-resolve",
		"GEOIP,telegram,💬 电报消息,no-resolve",
		"GEOIP,google,🔍 谷歌服务,no-resolve",
	} {
		if !containsString(clashDoc.Rules, wantIPRule) {
			t.Fatalf("clash rules missing %q:\n%v", wantIPRule, clashDoc.Rules)
		}
	}

	// 验证 sing-box 规则均含具体匹配键（不能退化为空兜底规则）
	var sbDoc struct {
		Route struct {
			Rules []map[string]any `json:"rules"`
			Final string           `json:"final"`
		} `json:"route"`
	}
	if err := json.Unmarshal(res.Files["singbox"], &sbDoc); err != nil {
		t.Fatalf("parse singbox JSON: %v", err)
	}
	if sbDoc.Route.Final != "🚀 默认代理" {
		t.Fatalf("singbox final = %q", sbDoc.Route.Final)
	}
	var hasDomain, hasSuffix, hasIPCIDR, hasGeosite, hasGeoip bool
	for i, rule := range sbDoc.Route.Rules {
		if len(rule) <= 1 {
			t.Fatalf("singbox rule #%d has no matcher (only %+v)", i, rule)
		}
		if _, ok := rule["domain"]; ok {
			hasDomain = true
		}
		if _, ok := rule["domain_suffix"]; ok {
			hasSuffix = true
		}
		if _, ok := rule["ip_cidr"]; ok {
			hasIPCIDR = true
		}
		if _, ok := rule["geosite"]; ok {
			hasGeosite = true
		}
		if _, ok := rule["geoip"]; ok {
			hasGeoip = true
		}
	}
	if !hasDomain || !hasSuffix || !hasIPCIDR || !hasGeosite || !hasGeoip {
		t.Fatalf("singbox rules missing matcher kinds: domain=%v suffix=%v cidr=%v geosite=%v geoip=%v",
			hasDomain, hasSuffix, hasIPCIDR, hasGeosite, hasGeoip)
	}

	// 验证 quanx-config 规则转换及 no-resolve
	quanxText := string(res.Files["quanx-config"])
	for _, want := range []string{
		"HOST,ipinfo.io,🔬 网络检测",
		"HOST-SUFFIX,steamcontent.com,🇨🇳 国内直连",
		"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
		"GEOIP,cn,🇨🇳 国内直连,no-resolve",
		"FINAL,🚀 默认代理",
	} {
		if !strings.Contains(quanxText, want) {
			t.Fatalf("quanx-config missing %q:\n%s", want, quanxText)
		}
	}

	// 2. 仅保留 DE 节点（模板 6 个内置地区组全部剪枝），验证服务组和 final 仍能正常发布
	if _, _, err := st.SetUserNodes(ctx, userID, []int64{nodeIDs[3]}); err != nil {
		t.Fatal(err)
	}
	deOnly, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatalf("publish with DE-only node failed: %v", err)
	}
	if strings.Contains(string(deOnly.Files["clash"]), "🇭🇰 香港节点") {
		t.Fatalf("empty HK group not pruned in DE-only snapshot")
	}
	if !strings.Contains(string(deOnly.Files["clash"]), "de-1 node") {
		t.Fatalf("DE node missing in DE-only snapshot")
	}

	// 3. 关闭地区分组（DisableRegionGroups: true）+ Perfect-Rules 精简版
	if err := st.SaveUserSubscriptionProfile(ctx, store.SubscriptionProfile{
		UserID: userID, Mode: store.SubscriptionModeTemplate, Preset: "balanced",
		CategoriesJSON: `[]`, PortableTemplateID: "perfect-rules-lite",
		DisableRegionGroups: true, GenerationStatus: store.SubscriptionGenerationMissing,
	}); err != nil {
		t.Fatal(err)
	}
	liteRes, err := server.PublishUser(ctx, userID, "https://panel.example")
	if err != nil {
		t.Fatalf("publish perfect-rules-lite failed: %v", err)
	}
	for _, format := range []string{"clash", "singbox", "quanx-config"} {
		body := string(liteRes.Files[format])
		if strings.Contains(body, "🇩🇪 DE") || strings.Contains(body, `\U0001F1E9\U0001F1EA DE`) {
			t.Fatalf("disabled region group leaked into %s:\n%s", format, body)
		}
		if !strings.Contains(body, "AI 服务") {
			t.Fatalf("lite template missing AI group in %s:\n%s", format, body)
		}
	}
}

func TestSuggestedPolicyOptimizedOrderAndCategories(t *testing.T) {
	policy, err := suggestedPolicy(sortedSelectedCategories(categoryIDs()))
	if err != nil {
		t.Fatal(err)
	}
	if err := validatePolicy(policy); err != nil {
		t.Fatal(err)
	}
	var rendered []string
	for _, r := range policy.Rules {
		rendered = append(rendered, r.Kind+","+r.Value+","+r.Outbound)
	}
	assertRuleOrder(t, rendered, []string{
		"DOMAIN-SUFFIX,lan,🏠 私有网络",
		"GEOSITE,private,🏠 私有网络",
		"IP-CIDR,192.168.0.0/16,🏠 私有网络",
		"GEOIP,private,🏠 私有网络",
		"GEOSITE,category-ads-all,🛑 广告拦截",
		"DOMAIN,ipinfo.io,🔬 网络检测",
		"GEOSITE,category-ai-!cn,💬 AI 服务",
		"GEOSITE,youtube,📹 油管视频",
		"GEOSITE,category-cryptocurrency,🪙 加密货币",
		"GEOSITE,spotify,🎬 流媒体",
		"GEOSITE,telegram,📲 电报消息",
		"GEOIP,telegram,📲 电报消息",
		"DOMAIN-SUFFIX,steamcontent.com,⬇️ Steam 下载直连",
		"GEOSITE,steam,🎮 游戏平台",
		"GEOSITE,google,🔍 谷歌服务",
		"GEOIP,cn,🔒 国内服务",
		"GEOSITE,geolocation-!cn,🌐 非中国",
	})
}

func TestProcessNameWildcardRuleArtifacts(t *testing.T) {
	files, err := buildRuleArtifacts([]store.SubscriptionTemplateRule{{
		Name:          "software",
		ContentSHA256: strings.Repeat("c", 64),
		Content:       []byte("payload:\n  - PROCESS-NAME-WILDCARD,*Discord*\n  - DOMAIN,example.com\n"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	byFormat := map[string]string{}
	for _, file := range files {
		byFormat[file.Format] = string(file.Content)
	}
	if !strings.Contains(byFormat["mihomo"], "PROCESS-NAME-WILDCARD,*Discord*") {
		t.Fatalf("mihomo rule missing PROCESS-NAME-WILDCARD: %s", byFormat["mihomo"])
	}
	var sbRuleSet struct {
		Version int              `json:"version"`
		Rules   []map[string]any `json:"rules"`
	}
	if err := json.Unmarshal([]byte(byFormat["singbox"]), &sbRuleSet); err != nil {
		t.Fatalf("parse singbox rule-set: %v", err)
	}
	if !strings.Contains(byFormat["singbox"], "process_path_regex") || !strings.Contains(byFormat["singbox"], "(?i)^.*Discord.*$") {
		t.Fatalf("singbox rule-set missing wildcard regex: %s", byFormat["singbox"])
	}
	if strings.Contains(byFormat["quanx"], "Discord") {
		t.Fatalf("quanx rule-set should skip process rules: %s", byFormat["quanx"])
	}
	if !strings.Contains(byFormat["quanx"], "HOST,example.com") {
		t.Fatalf("quanx rule-set missing HOST rule: %s", byFormat["quanx"])
	}
}

func TestDefaultClashDNSIncludesAntiLeakFilters(t *testing.T) {
	dnsCfg := defaultClashDNS()
	joined := strings.Join(dnsCfg.FakeIPFilter, "\n")
	for _, want := range []string{"+.push.apple.com", "captive.apple.com", "connectivitycheck.gstatic.com", "www.msftconnecttest.com"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("FakeIPFilter missing %q: %v", want, dnsCfg.FakeIPFilter)
		}
	}
	for _, blocked := range []string{"dns.google", "8.8.4.4", "dns.cloudflare.com"} {
		for _, ns := range append(append([]string{}, dnsCfg.Nameserver...), dnsCfg.ProxyServerNameserver...) {
			if strings.Contains(ns, blocked) {
				t.Fatalf("unexpected unreachable resolver %q", ns)
			}
		}
	}
}

func TestRuleArtifactsIgnoreUnknownOrEmptyInSingbox(t *testing.T) {
	if _, _, err := singboxRuleEntry(parsedRule{Kind: "UNKNOWN-KIND", Value: "x"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok, _ := singboxRuleEntry(parsedRule{Kind: "UNKNOWN-KIND", Value: "x"}); ok {
		t.Fatalf("unknown kind should return ok=false")
	}
	if err := validatePolicy(portablePolicy{
		Name:   "invalid",
		Groups: []policyGroup{{Name: "Proxy", Type: "select", Options: []string{"DIRECT"}}},
		Rules:  []policyRule{{Kind: "BOGUS", Value: "example.com", Outbound: "Proxy"}},
		Final:  "Proxy",
	}); err == nil {
		t.Fatalf("expected invalid rule kind error")
	}
	// Ensure error returned from singboxRuleEntry on bad port surfaces.
	if _, _, err := singboxRuleEntry(parsedRule{Kind: "DST-PORT", Value: "notaport"}); err == nil {
		t.Fatalf("expected port parse error")
	}
}

func assertRuleOrder(t *testing.T, rules []string, expectedSequence []string) {
	t.Helper()
	last := -1
	for _, want := range expectedSequence {
		idx := -1
		for i, rule := range rules {
			if rule == want {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("rule %q not found in:\n%s", want, strings.Join(rules, "\n"))
		}
		if idx <= last {
			t.Fatalf("rule %q appeared at index %d, expected after %d:\n%s", want, idx, last, strings.Join(rules, "\n"))
		}
		last = idx
	}
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
