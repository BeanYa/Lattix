package sub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"lattix/backend/internal/store"
)

// SubRoutingConfig 是订阅页模板配置的用户级视图（规则来源、预设、生效分组与模板槽位）。
type SubRoutingConfig struct {
	Mode               string   `json:"mode"`
	Preset             string   `json:"preset"`
	Categories         []string `json:"categories"`
	PortableTemplateID string   `json:"portable_template_id"`
	MihomoTemplateID   string   `json:"mihomo_template_id"`
	SingboxTemplateID  string   `json:"singbox_template_id"`
	QuanXTemplateID    string   `json:"quanx_template_id"`
}

// SubTemplateOption 是订阅页可选的模板项（仅含有缓存内容的模板）。
type SubTemplateOption struct {
	ID     string                   `json:"id"`
	Name   string                   `json:"name"`
	Kind   string                   `json:"kind"`
	Groups []SubTemplateGroupOption `json:"groups,omitempty"`
}

// SubTemplateGroupOption 是自定义模板中可通过「生效分组」勾选启用的分流组。
type SubTemplateGroupOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// SubTemplateConfigResponse 是 GET/POST /api/sub/{token}/template-config 的响应。
// User 是用户级原始配置（表单初值），Effective 是按 强制级 > 用户级 > 面板级 > 默认级
// 解析后的实际生效配置，EffectiveSource 标注主策略当前由哪一级决定。
type SubTemplateConfigResponse struct {
	UserConfigured bool `json:"user_configured"`
	// EffectiveSource：forced / user / panel / default / unset。
	EffectiveSource string `json:"effective_source"`
	// 地区分组开关（用户可在订阅页调整；面板各级配置保存不覆盖它，指派除外）。
	// 取四级解析后的实际生效值：用户级缺席时随面板级/默认级一并生效，订阅页据此
	// 展示表单初值，保证页面与订阅文件一致。
	RegionGroupsEnabled bool `json:"region_groups_enabled"`
	// 强制级（覆盖一切用户设置）。
	ForcedPortable bool   `json:"forced_portable"`
	ForcedMihomo   bool   `json:"forced_mihomo"`
	ForcedSingbox  bool   `json:"forced_singbox"`
	ForcedQuanX    bool   `json:"forced_quanx"`
	ForcedSummary  string `json:"forced_summary,omitempty"`
	// 面板级非强制指派（用户级优先；用户级缺席时生效）。
	PanelAssignedSummary string `json:"panel_assigned_summary,omitempty"`
	AssignedMihomoID     string `json:"assigned_mihomo_template_id,omitempty"`
	AssignedSingboxID    string `json:"assigned_singbox_template_id,omitempty"`
	AssignedQuanXID      string `json:"assigned_quanx_template_id,omitempty"`
	// 默认级（面板与用户均未配置时的全局兜底，模板指派页维护）。
	DefaultSummary string              `json:"default_summary,omitempty"`
	User           SubRoutingConfig    `json:"user"`
	Effective      SubRoutingConfig    `json:"effective"`
	Templates      []SubTemplateOption `json:"templates"`
	Categories     []CategoryDTO       `json:"categories"`
}

// subRoutingConfigOf 把 profile 的用户级字段折叠为订阅页配置视图。
func subRoutingConfigOf(p store.SubscriptionProfile) SubRoutingConfig {
	categories := []string{}
	_ = json.Unmarshal([]byte(p.CategoriesJSON), &categories)
	return SubRoutingConfig{
		Mode: p.Mode, Preset: p.Preset, Categories: categories,
		PortableTemplateID: p.PortableTemplateID, MihomoTemplateID: p.MihomoTemplateID,
		SingboxTemplateID: p.SingboxTemplateID, QuanXTemplateID: p.QuanXTemplateID,
	}
}

// categoryLabels 把分组 id 列表格式化为「图标 名称」串，供指派摘要文案使用。
func categoryLabels(ids []string) string {
	byID := make(map[string]CategoryDTO, len(ids))
	for _, category := range Categories() {
		byID[category.ID] = category
	}
	labels := make([]string, 0, len(ids))
	for _, id := range ids {
		if category, ok := byID[id]; ok {
			labels = append(labels, category.Icon+" "+category.Label)
			continue
		}
		labels = append(labels, id)
	}
	return strings.Join(labels, "、")
}

// jsonCategories 解码 JSON 分组数组（空串 → nil）。
func jsonCategories(raw string) []string {
	if raw == "" {
		return nil
	}
	ids := []string{}
	_ = json.Unmarshal([]byte(raw), &ids)
	return ids
}

// templateName 查模板名（查不到时回退 id），供指派摘要文案使用。
func (s *Server) templateName(ctx context.Context, id string) string {
	template, err := s.st.SubscriptionTemplateByID(ctx, id)
	if err != nil {
		return id
	}
	return template.Name
}

// templateConfigResponse 汇总用户订阅模板配置的四级状态与可选模板/分组目录。
func (s *Server) templateConfigResponse(r *http.Request, user *store.User) (SubTemplateConfigResponse, error) {
	profile, err := s.st.UserSubscriptionProfile(r.Context(), user.ID)
	if err != nil {
		return SubTemplateConfigResponse{}, err
	}
	defaultCfg, err := s.st.SubscriptionDefaultConfig(r.Context())
	if err != nil {
		return SubTemplateConfigResponse{}, err
	}
	effective := store.EffectiveProfile(profile, defaultCfg)
	resp := SubTemplateConfigResponse{
		UserConfigured: profile.UserConfigured,
		// 地区分组开关按实际生效值回显（用户级缺席时随面板级/默认级生效），
		// 否则订阅页显示与订阅文件会不一致。
		RegionGroupsEnabled: !effective.DisableRegionGroups,
		ForcedPortable:      profile.AssignForcedPortable,
		ForcedMihomo:        profile.AssignForcedMihomo,
		ForcedSingbox:       profile.AssignForcedSingbox,
		ForcedQuanX:         profile.AssignForcedQuanX,
		AssignedMihomoID:    profile.AssignedMihomoTemplateID,
		AssignedSingboxID:   profile.AssignedSingboxTemplateID,
		AssignedQuanXID:     profile.AssignedQuanXTemplateID,
		User:                subRoutingConfigOf(profile),
		Categories:          Categories(),
	}
	// 强制级摘要（主策略槽位）。
	if profile.AssignForcedPortable {
		resp.EffectiveSource = "forced"
		if profile.AssignedSuggestedCategories != "" {
			resp.ForcedSummary = "管理员已强制指派建议规则（" + categoryLabels(jsonCategories(profile.AssignedSuggestedCategories)) + "）"
		} else if profile.AssignedPortableTemplateID != "" {
			resp.ForcedSummary = "管理员已强制指派模板「" + s.templateName(r.Context(), profile.AssignedPortableTemplateID) + "」"
		}
	} else {
		if profile.UserConfigured {
			resp.EffectiveSource = "user"
		} else if profile.AssignedSuggestedCategories != "" || profile.AssignedPortableTemplateID != "" {
			resp.EffectiveSource = "panel"
			// 面板级非强制指派：用户级优先，缺席时生效。
			if profile.AssignedSuggestedCategories != "" {
				resp.PanelAssignedSummary = "管理员已设置默认建议规则（" + categoryLabels(jsonCategories(profile.AssignedSuggestedCategories)) + "），你的设置将优先生效"
			} else {
				resp.PanelAssignedSummary = "管理员已设置默认模板「" + s.templateName(r.Context(), profile.AssignedPortableTemplateID) + "」，你的设置将优先生效"
			}
		} else if !defaultCfg.Empty() {
			resp.EffectiveSource = "default"
			if defaultCfg.SuggestedCategories != "" {
				resp.DefaultSummary = "正在使用系统默认建议规则（" + categoryLabels(jsonCategories(defaultCfg.SuggestedCategories)) + "）"
			} else {
				resp.DefaultSummary = "正在使用系统默认模板「" + s.templateName(r.Context(), defaultCfg.PortableTemplateID) + "」"
			}
		} else {
			resp.EffectiveSource = "unset"
		}
	}
	// 实际生效配置（含四级解析结果）。
	resp.Effective = subRoutingConfigOf(effective)
	// 可选模板目录：仅含有缓存内容的模板可被选为生效配置。
	templates, err := s.st.ListSubscriptionTemplates(r.Context())
	if err != nil {
		return SubTemplateConfigResponse{}, err
	}
	resp.Templates = make([]SubTemplateOption, 0, len(templates))
	for _, template := range templates {
		if strings.TrimSpace(template.Content) == "" {
			continue
		}
		option := SubTemplateOption{ID: template.ID, Name: template.Name, Kind: template.Kind}
		if template.Kind == "portable" || template.Kind == "acl4ssr" {
			if policy, parseErr := routingPolicyForTemplate(template); parseErr == nil {
				option.Groups = templateGroupOptions(template.ID, policy)
			}
		}
		resp.Templates = append(resp.Templates, option)
	}
	return resp, nil
}

const templateGroupIDPrefix = "group:"

func templateGroupOptionID(templateID, groupName string) string {
	return templateGroupIDPrefix + templateID + ":" + groupName
}

// routableGroupNames 返回模板中被规则引用的分流组名（按模板声明顺序），
// 排除 final 组与 DIRECT/REJECT：final 组是兜底出口，不应被当成可停用的分流组。
func routableGroupNames(policy portablePolicy) []string {
	referenced := map[string]bool{}
	for _, rule := range policy.Rules {
		referenced[rule.Outbound] = true
	}
	for _, rule := range policy.RemoteRule {
		referenced[rule.Outbound] = true
	}
	names := make([]string, 0)
	seen := map[string]bool{}
	for _, group := range policy.Groups {
		if !referenced[group.Name] || group.Name == policy.Final ||
			group.Name == "DIRECT" || group.Name == "REJECT" || seen[group.Name] {
			continue
		}
		seen[group.Name] = true
		names = append(names, group.Name)
	}
	return names
}

func templateGroupOptions(templateID string, policy portablePolicy) []SubTemplateGroupOption {
	names := routableGroupNames(policy)
	options := make([]SubTemplateGroupOption, 0, len(names))
	for _, name := range names {
		options = append(options, SubTemplateGroupOption{
			ID: templateGroupOptionID(templateID, name), Label: name,
		})
	}
	return options
}

// normalizeTemplateGroupSelection 把用户提交的分组选择收敛为该模板当前存在的分流组：
// 无匹配（含旧版建议规则分类 id 与空选择）时保存为空数组 = 启用全部分流组，
// 保证模板切换或历史数据回退时不会误删模板分组。
func (s *Server) normalizeTemplateGroupSelection(ctx context.Context, profile store.SubscriptionProfile) (store.SubscriptionProfile, error) {
	template, err := s.st.SubscriptionTemplateByID(ctx, profile.PortableTemplateID)
	if err != nil {
		return store.SubscriptionProfile{}, err
	}
	policy, err := routingPolicyForTemplate(template)
	if err != nil {
		return store.SubscriptionProfile{}, err
	}
	requested := map[string]bool{}
	for _, id := range jsonCategories(profile.CategoriesJSON) {
		requested[id] = true
	}
	ordered := make([]string, 0)
	for _, option := range templateGroupOptions(template.ID, policy) {
		if requested[option.ID] {
			ordered = append(ordered, option.ID)
		}
	}
	raw, err := json.Marshal(ordered)
	if err != nil {
		return store.SubscriptionProfile{}, err
	}
	profile.CategoriesJSON = string(raw)
	return profile, nil
}

// selectTemplatePolicyGroups 按用户保存的模板分组勾选结果过滤策略：
// 未选择（空数组/无匹配的旧数据）= 保留模板全部分流组；否则删除未勾选分流组的
// 分组定义、规则与远程规则，并清理其余分组选项里对被删分组的引用。
func selectTemplatePolicyGroups(policy portablePolicy, templateID, categoriesJSON string) portablePolicy {
	options := templateGroupOptions(templateID, policy)
	if len(options) == 0 {
		return policy
	}
	byID := make(map[string]string, len(options))
	for _, option := range options {
		byID[option.ID] = option.Label
	}
	selected := map[string]bool{}
	for _, id := range jsonCategories(categoriesJSON) {
		if name, ok := byID[id]; ok {
			selected[name] = true
		}
	}
	if len(selected) == 0 {
		return policy
	}
	disabled := map[string]bool{}
	for _, option := range options {
		if !selected[option.Label] {
			disabled[option.Label] = true
		}
	}
	if len(disabled) == 0 {
		return policy
	}
	rules := policy.Rules[:0]
	for _, rule := range policy.Rules {
		if disabled[rule.Outbound] {
			continue
		}
		rules = append(rules, rule)
	}
	policy.Rules = rules
	remote := policy.RemoteRule[:0]
	for _, rule := range policy.RemoteRule {
		if disabled[rule.Outbound] {
			continue
		}
		remote = append(remote, rule)
	}
	policy.RemoteRule = remote
	groups := policy.Groups[:0]
	for _, group := range policy.Groups {
		if disabled[group.Name] {
			continue
		}
		if len(group.Options) > 0 {
			kept := group.Options[:0]
			for _, option := range group.Options {
				if !disabled[option] {
					kept = append(kept, option)
				}
			}
			group.Options = kept
		}
		groups = append(groups, group)
	}
	policy.Groups = groups
	return policy
}

// HandleSubTemplateConfig 处理 GET /api/sub/{token}/template-config（仅凭 token 鉴权）。
func (s *Server) HandleSubTemplateConfig(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	disableSharedCache(w)
	user, ok := s.userBySubToken(w, r)
	if !ok {
		return
	}
	s.writeTemplateConfig(w, r, user)
}

// userBySubToken 校验订阅 token 并返回用户；失败时已写好响应。
func (s *Server) userBySubToken(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	token := r.PathValue("token")
	user, err := s.st.UserBySubToken(r.Context(), token)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error()+"\n", http.StatusNotFound)
			return nil, false
		}
		writeInternalError(w, "resolve subscription token", err)
		return nil, false
	}
	return user, true
}

// writeSubError 输出订阅公开 API 的 JSON 错误体（{"error": "..."}），
// 供订阅页表单直接展示校验信息。
func writeSubError(w http.ResponseWriter, status int, message string) {
	writeSubJSON(w, status, map[string]string{"error": message})
}

// HandleSubUpdateTemplateConfig 处理 POST /api/sub/{token}/template-config：
// 用户在订阅页保存自己的模板配置（写入用户级，优先于面板级与默认级），
// 保存后立即排队重生成订阅快照。面板侧各级配置不受影响。
func (s *Server) HandleSubUpdateTemplateConfig(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	disableSharedCache(w)
	user, ok := s.activeUserBySubToken(w, r)
	if !ok {
		return
	}
	var input struct {
		Mode                string   `json:"mode"`
		Preset              string   `json:"preset"`
		Categories          []string `json:"categories"`
		PortableTemplateID  string   `json:"portable_template_id"`
		MihomoTemplateID    string   `json:"mihomo_template_id"`
		SingboxTemplateID   string   `json:"singbox_template_id"`
		QuanXTemplateID     string   `json:"quanx_template_id"`
		RegionGroupsEnabled *bool    `json:"region_groups_enabled"`
	}
	if err := decodeSubscriptionRequest(w, r, &input); err != nil {
		writeSubError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	profile, err := NormalizeRouting(store.SubscriptionProfile{
		UserID:             user.ID,
		Mode:               strings.TrimSpace(input.Mode),
		Preset:             strings.TrimSpace(input.Preset),
		PortableTemplateID: strings.TrimSpace(input.PortableTemplateID),
		MihomoTemplateID:   strings.TrimSpace(input.MihomoTemplateID),
		SingboxTemplateID:  strings.TrimSpace(input.SingboxTemplateID),
		QuanXTemplateID:    strings.TrimSpace(input.QuanXTemplateID),
	}, input.Categories)
	if err != nil {
		writeSubError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.st.ValidateSubscriptionProfileTemplates(r.Context(), profile); err != nil {
		writeSubError(w, http.StatusBadRequest, err.Error())
		return
	}
	if profile.Mode == store.SubscriptionModeTemplate {
		profile, err = s.normalizeTemplateGroupSelection(r.Context(), profile)
		if err != nil {
			writeSubError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	baseURL := s.base(r)
	s.catalogEpoch.Add(1)
	job, err := s.st.EnqueueSubscriptionTemplate(r.Context(), profile, input.RegionGroupsEnabled, baseURL)
	s.respondToTemplatePublication(w, r, user, baseURL, job, err)
}

// HandleSubResetTemplateConfig 处理 POST /api/sub/{token}/template-config/reset：
// 用户清除自己的用户级配置（清除与修改只发生在订阅页，面板侧只读），
// 回落到面板级 → 默认级；清除后立即重生成订阅快照。
func (s *Server) HandleSubResetTemplateConfig(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	disableSharedCache(w)
	user, ok := s.activeUserBySubToken(w, r)
	if !ok {
		return
	}
	baseURL := s.base(r)
	s.catalogEpoch.Add(1)
	job, err := s.st.EnqueueSubscriptionTemplateReset(r.Context(), user.ID, baseURL)
	s.respondToTemplatePublication(w, r, user, baseURL, job, err)
}

func (s *Server) respondToTemplatePublication(w http.ResponseWriter, r *http.Request, user *store.User, baseURL string, job store.SubscriptionPublicationJob, err error) {
	if err != nil {
		writePublicationEnqueueError(w, err)
		return
	}
	s.rememberBaseURL(baseURL)
	s.wakeRegenerator()
	if prefersAsyncPublication(r) {
		w.Header().Set("Preference-Applied", "respond-async")
		writeSubJSON(w, http.StatusAccepted, job)
		return
	}
	response, err := s.waitForTemplatePublication(r, user, job.ID)
	if err != nil {
		writeInternalError(w, "publish subscription template configuration", err)
		return
	}
	writeSubJSON(w, http.StatusOK, response)
}

func prefersAsyncPublication(r *http.Request) bool {
	for _, header := range r.Header.Values("Prefer") {
		for preference := range strings.SplitSeq(header, ",") {
			name, _, _ := strings.Cut(preference, ";")
			if strings.EqualFold(strings.TrimSpace(name), "respond-async") {
				return true
			}
		}
	}
	return false
}

func (s *Server) waitForTemplatePublication(r *http.Request, user *store.User, jobID string) (SubTemplateConfigResponse, error) {
	lock := s.publishLock(user.ID)
	lock.Lock()
	defer lock.Unlock()
	for {
		job, err := s.st.SubscriptionPublicationJob(r.Context(), user.ID, jobID)
		if err != nil {
			return SubTemplateConfigResponse{}, err
		}
		switch job.Status {
		case store.PublicationCompleted:
			return s.templateConfigResponse(r, user)
		case store.PublicationFailed:
			return SubTemplateConfigResponse{}, errors.New(job.Error)
		}
		if err := s.processNextSubscriptionJobLocked(r.Context(), user.ID); err != nil {
			return SubTemplateConfigResponse{}, err
		}
	}
}

// writeTemplateConfig 以 JSON 输出当前模板配置响应。
func (s *Server) writeTemplateConfig(w http.ResponseWriter, r *http.Request, user *store.User) {
	resp, err := s.templateConfigResponse(r, user)
	if err != nil {
		writeInternalError(w, "serve sub template config", err)
		return
	}
	writeSubJSON(w, http.StatusOK, resp)
}
