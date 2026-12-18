package sub

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"lattix/backend/internal/store"
)

const maxRuleBytes = 8 << 20

type parsedRule struct {
	Kind  string
	Value string
	Extra []string
}

func (s *Server) fetchTemplateRules(
	ctx context.Context, template store.SubscriptionTemplate, policy portablePolicy,
) ([]store.SubscriptionTemplateRule, error) {
	return s.fetchTemplateRulesCached(ctx, template, policy, nil)
}

func (s *Server) fetchTemplateRulesCached(
	ctx context.Context, template store.SubscriptionTemplate, policy portablePolicy, downloads map[string]string,
) ([]store.SubscriptionTemplateRule, error) {
	rules := make([]store.SubscriptionTemplateRule, 0, len(policy.RemoteRule))
	for _, remote := range policy.RemoteRule {
		sourceURL, err := normalizeTemplateRuleSourceURL(template, remote.URL)
		if err != nil {
			return nil, fmt.Errorf("rule %s: %w", remote.Name, err)
		}
		content, ok := downloads[sourceURL]
		if !ok {
			content, err = s.files.GetText(ctx, sourceURL, maxRuleBytes)
			if err != nil {
				return nil, fmt.Errorf("fetch rule %s: %w", remote.Name, err)
			}
			if downloads != nil {
				downloads[sourceURL] = content
			}
		}
		if _, err := parseRuleContent(content); err != nil {
			return nil, fmt.Errorf("rule %s: %w", remote.Name, err)
		}
		rules = append(rules, store.SubscriptionTemplateRule{
			TemplateID: template.ID, TemplateSHA256: template.ContentSHA256,
			Name: remote.Name, SourceURL: sourceURL, Content: []byte(content), ContentSHA256: contentSHA(content),
		})
	}
	return rules, nil
}

func (s *Server) cachedTemplateRules(
	ctx context.Context, template *store.SubscriptionTemplate, policy portablePolicy,
) ([]store.SubscriptionTemplateRule, error) {
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		return nil, err
	}
	return cachedTemplateRulesWithCatalog(template, policy, catalog)
}

func cachedTemplateRulesWithCatalog(
	template *store.SubscriptionTemplate, policy portablePolicy, catalog *catalogSnapshot,
) ([]store.SubscriptionTemplateRule, error) {
	if len(policy.RemoteRule) == 0 {
		return nil, nil
	}
	if template == nil {
		return nil, errors.New("remote rules require a cached template source")
	}
	cached := catalog.templateRules(template.ID, template.ContentSHA256)
	byName := make(map[string]store.SubscriptionTemplateRule, len(cached))
	for _, rule := range cached {
		byName[rule.Name] = rule
	}
	ordered := make([]store.SubscriptionTemplateRule, 0, len(policy.RemoteRule))
	for _, remote := range policy.RemoteRule {
		rule, ok := byName[remote.Name]
		if !ok {
			return nil, fmt.Errorf("template rule %s is not cached; refresh the template first", remote.Name)
		}
		normalized, err := normalizeTemplateRuleSourceURL(*template, remote.URL)
		if err != nil || normalized != rule.SourceURL {
			return nil, fmt.Errorf("template rule %s cache does not match its source", remote.Name)
		}
		ordered = append(ordered, rule)
	}
	return ordered, nil
}

func buildRuleArtifacts(cached []store.SubscriptionTemplateRule) ([]store.SubscriptionRuleFile, error) {
	files := make([]store.SubscriptionRuleFile, 0, len(cached)*3)
	for _, cachedRule := range cached {
		rules, err := parseRuleContent(string(cachedRule.Content))
		if err != nil {
			return nil, fmt.Errorf("parse cached rule %s: %w", cachedRule.Name, err)
		}
		mihomo, err := renderMihomoRuleSet(rules)
		if err != nil {
			return nil, err
		}
		singbox, err := renderSingboxRuleSet(rules)
		if err != nil {
			return nil, err
		}
		quanx := renderQuanXRuleSet(rules)
		files = append(files,
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "mihomo", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/yaml; charset=utf-8", Content: mihomo},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "singbox", SourceSHA256: cachedRule.ContentSHA256, ContentType: "application/json; charset=utf-8", Content: singbox},
			store.SubscriptionRuleFile{Name: cachedRule.Name, Format: "quanx", SourceSHA256: cachedRule.ContentSHA256, ContentType: "text/plain; charset=utf-8", Content: quanx},
		)
	}
	return files, nil
}

func rewriteRemoteRuleURLs(
	policy portablePolicy, cached []store.SubscriptionTemplateRule, format, baseURL, token string,
) (portablePolicy, error) {
	return rewriteRemoteRuleURLsWithPrefix(policy, cached, format, baseURL, token, "/sub/")
}

// rewriteRemoteRuleURLsWithPrefix 同 rewriteRemoteRuleURLs，规则地址前缀可指定
// （用户订阅 /sub/，设备专属订阅 /d/ 以确保设备配置不泄露主订阅令牌）。
func rewriteRemoteRuleURLsWithPrefix(
	policy portablePolicy, cached []store.SubscriptionTemplateRule, format, baseURL, token, prefix string,
) (portablePolicy, error) {
	byName := make(map[string]store.SubscriptionTemplateRule, len(cached))
	for _, rule := range cached {
		byName[rule.Name] = rule
	}
	for index := range policy.RemoteRule {
		rule, ok := byName[policy.RemoteRule[index].Name]
		if !ok {
			return portablePolicy{}, fmt.Errorf("rule artifact %s is missing", policy.RemoteRule[index].Name)
		}
		policy.RemoteRule[index].URL = strings.TrimRight(baseURL, "/") + prefix + url.PathEscape(token) +
			"/rules/" + rule.ContentSHA256 + "/" + format + "/" + url.PathEscape(rule.Name)
	}
	return policy, nil
}

// subscriptionRenderVersion 是订阅渲染语义版本号：渲染器输出语义变化时递增，
// 保证后台 source_sha256 跳过逻辑不会复用按旧渲染逻辑生成的历史快照。
const subscriptionRenderVersion = "v2"

func snapshotSourceSHA(policy portablePolicy, rules []store.SubscriptionTemplateRule, nodes []compiledNode, extras ...string) string {
	hash := sha256.New()
	_, _ = hash.Write([]byte("lattix-subscription-render:" + subscriptionRenderVersion + "\n"))
	_, _ = hash.Write([]byte(policySHA(policy)))
	for _, rule := range rules {
		_, _ = hash.Write([]byte("\n" + rule.Name + ":" + rule.ContentSHA256))
	}
	// 编译后的完整节点连接参数（服务器地址/端口/协议参数、客户端凭据、外部节点配置等）
	// 全部纳入 source_sha256：任何会影响订阅内容的输入变化都不得被跳过逻辑误判为未变。
	nodesRaw, err := json.Marshal(nodes)
	if err != nil {
		nodesRaw = []byte(fmt.Sprintf("%#v", nodes))
	}
	_, _ = hash.Write([]byte("\nnodes:"))
	_, _ = hash.Write(nodesRaw)
	for _, extra := range extras {
		_, _ = hash.Write([]byte("\n" + extra))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func parseRuleContent(content string) ([]parsedRule, error) {
	var document struct {
		Payload []string `yaml:"payload"`
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(content, "\ufeff"))
	lines := []string(nil)
	if strings.Contains(trimmed, "payload:") {
		if err := yaml.Unmarshal([]byte(trimmed), &document); err != nil {
			return nil, fmt.Errorf("parse rule-provider YAML: %w", err)
		}
		if document.Payload != nil {
			lines = document.Payload
		}
	} else {
		scanner := bufio.NewScanner(strings.NewReader(trimmed))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			lines = append(lines, line)
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}
	if lines == nil {
		return nil, errors.New("rule-provider YAML contains no payload")
	}
	rules := make([]parsedRule, 0, len(lines))
	for index, line := range lines {
		parts := strings.Split(line, ",")
		if len(parts) < 2 {
			rule, err := inferProviderRule(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", index+1, err)
			}
			rules = append(rules, rule)
			continue
		}
		kind := strings.ToUpper(strings.TrimSpace(parts[0]))
		value := strings.TrimSpace(parts[1])
		if value == "" || !supportedRuleKind(kind) {
			return nil, fmt.Errorf("line %d: unsupported or empty rule type %q", index+1, kind)
		}
		extra := make([]string, 0, len(parts)-2)
		for _, item := range parts[2:] {
			item = strings.TrimSpace(item)
			if item != "" {
				extra = append(extra, item)
			}
		}
		rules = append(rules, parsedRule{Kind: kind, Value: value, Extra: extra})
	}
	return rules, nil
}

func inferProviderRule(value string) (parsedRule, error) {
	value = strings.TrimSpace(value)
	if _, _, err := net.ParseCIDR(value); err == nil {
		kind := "IP-CIDR"
		if strings.Contains(value, ":") {
			kind = "IP-CIDR6"
		}
		return parsedRule{Kind: kind, Value: value}, nil
	}
	if strings.HasPrefix(value, "+.") {
		return parsedRule{Kind: "DOMAIN-SUFFIX", Value: strings.TrimPrefix(value, "+.")}, nil
	}
	if strings.HasPrefix(value, "*.") && strings.Count(value, "*") == 1 {
		return parsedRule{Kind: "DOMAIN-SUFFIX", Value: strings.TrimPrefix(value, "*.")}, nil
	}
	if strings.HasPrefix(value, "*") && strings.HasSuffix(value, "*") && strings.Count(value, "*") == 2 {
		return parsedRule{Kind: "DOMAIN-KEYWORD", Value: strings.Trim(value, "*")}, nil
	}
	if strings.Contains(value, "*") {
		pattern := regexp.QuoteMeta(value)
		pattern = strings.ReplaceAll(pattern, `\*`, ".*")
		return parsedRule{Kind: "DOMAIN-REGEX", Value: "^" + pattern + "$"}, nil
	}
	if value != "" && !strings.ContainsAny(value, " \t/") {
		return parsedRule{Kind: "DOMAIN", Value: value}, nil
	}
	return parsedRule{}, fmt.Errorf("rule %q requires a supported type and value", value)
}

func supportedRuleKind(kind string) bool {
	switch kind {
	case "DOMAIN", "DOMAIN-SUFFIX", "DOMAIN-KEYWORD", "DOMAIN-REGEX",
		"IP-CIDR", "IP-CIDR6", "SRC-IP-CIDR", "GEOIP", "GEOSITE",
		"PROCESS-NAME", "PROCESS-NAME-WILDCARD", "PROCESS-PATH", "USER-AGENT", "URL-REGEX", "DST-PORT", "SRC-PORT", "IP-ASN":
		return true
	default:
		return false
	}
}

func renderMihomoRuleSet(rules []parsedRule) ([]byte, error) {
	payload := make([]string, 0, len(rules))
	for _, rule := range rules {
		line := rule.Kind + "," + rule.Value
		if len(rule.Extra) > 0 {
			line += "," + strings.Join(rule.Extra, ",")
		}
		payload = append(payload, line)
	}
	return yaml.Marshal(map[string]any{"payload": payload})
}

func wildcardToCaseInsensitiveRegex(pattern string) string {
	var b strings.Builder
	b.WriteString("(?i)^")
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteByte('$')
	return b.String()
}

func singboxRuleEntry(rule parsedRule) (map[string]any, bool, error) {
	entry := map[string]any{}
	switch rule.Kind {
	case "DOMAIN":
		entry["domain"] = []string{rule.Value}
	case "DOMAIN-SUFFIX":
		entry["domain_suffix"] = []string{rule.Value}
	case "DOMAIN-KEYWORD":
		entry["domain_keyword"] = []string{rule.Value}
	case "DOMAIN-REGEX", "URL-REGEX":
		entry["domain_regex"] = []string{rule.Value}
	case "IP-CIDR", "IP-CIDR6":
		entry["ip_cidr"] = []string{rule.Value}
	case "SRC-IP-CIDR":
		entry["source_ip_cidr"] = []string{rule.Value}
	case "GEOIP":
		entry["geoip"] = []string{strings.ToLower(rule.Value)}
	case "GEOSITE":
		entry["geosite"] = []string{rule.Value}
	case "PROCESS-NAME":
		entry["process_name"] = []string{rule.Value}
	case "PROCESS-NAME-WILDCARD":
		entry["process_path_regex"] = []string{wildcardToCaseInsensitiveRegex(rule.Value)}
	case "PROCESS-PATH":
		entry["process_path"] = []string{rule.Value}
	case "USER-AGENT":
		entry["user_agent"] = []string{rule.Value}
	case "IP-ASN":
		entry["ip_asn"] = []int{parseASN(rule.Value)}
	case "DST-PORT", "SRC-PORT":
		key := "port"
		if rule.Kind == "SRC-PORT" {
			key = "source_port"
		}
		if strings.Contains(rule.Value, "-") {
			entry[key+"_range"] = []string{rule.Value}
		} else if port, err := strconv.Atoi(rule.Value); err == nil {
			entry[key] = []int{port}
		} else {
			return nil, false, fmt.Errorf("invalid %s value %q", rule.Kind, rule.Value)
		}
	default:
		return nil, false, nil
	}
	return entry, true, nil
}

func renderSingboxRuleSet(rules []parsedRule) ([]byte, error) {
	entries := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		entry, ok, err := singboxRuleEntry(rule)
		if err != nil {
			return nil, err
		}
		if ok {
			entries = append(entries, entry)
		}
	}
	return json.MarshalIndent(map[string]any{"version": 3, "rules": entries}, "", "  ")
}

func parseASN(value string) int {
	value = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(value)), "AS")
	number, _ := strconv.Atoi(value)
	return number
}

func formatQuanXRuleLine(kind, value string, extra []string, outbound string) (string, bool) {
	upper := strings.ToUpper(strings.TrimSpace(kind))
	switch upper {
	case "PROCESS-NAME", "PROCESS-NAME-WILDCARD", "PROCESS-PATH":
		return "", false
	case "DOMAIN":
		kind = "HOST"
	case "DOMAIN-SUFFIX":
		kind = "HOST-SUFFIX"
	case "DOMAIN-KEYWORD":
		kind = "HOST-KEYWORD"
	case "IP-CIDR6":
		kind = "IP6-CIDR"
	default:
		kind = upper
	}
	line := kind + "," + value
	if outbound != "" {
		line += "," + outbound
	}
	hasNoResolve := false
	for _, item := range extra {
		if strings.EqualFold(item, "no-resolve") {
			hasNoResolve = true
			break
		}
	}
	if hasNoResolve && (outbound == "" || kind == "IP-CIDR" || kind == "IP6-CIDR" || kind == "GEOIP") {
		line += ",no-resolve"
	}
	return line, true
}

func renderQuanXRuleSet(rules []parsedRule) []byte {
	var body strings.Builder
	for _, rule := range rules {
		line, ok := formatQuanXRuleLine(rule.Kind, rule.Value, rule.Extra, "")
		if !ok {
			continue
		}
		body.WriteString(line)
		body.WriteByte('\n')
	}
	return []byte(body.String())
}
