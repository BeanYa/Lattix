package sub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"lattix/backend/internal/store"
)

const (
	handshakeProtocolVersion = 1
	handshakeMinClientVer    = "0.0.1"
	handshakeMaxBodyBytes    = 16 << 10
)

var handshakeCapabilities = []string{
	"etag_304",
	"link_status",
	"visibility",
	"template_config",
	"traffic_history",
	"custom_ua_lattixd",
	"custom_ua_lattixad",
	"custom_ua_lattixrelay",
}

// ClientHandshakeRequest 是 POST /api/client/handshake 与 POST /api/sub/{token}/handshake 的请求体。
// 所有字段均可选；空请求体会被视为空对象处理。
// Token 仅作为 /api/client/handshake 缺少 Authorization: Bearer 头时的回退来源。
type ClientHandshakeRequest struct {
	ClientName    string `json:"client_name,omitempty"`
	ClientVersion string `json:"client_version,omitempty"`
	Platform      string `json:"platform,omitempty"`
	Arch          string `json:"arch,omitempty"`
	DeviceName    string `json:"device_name,omitempty"`
	Token         string `json:"token,omitempty"`
}

// ClientHandshakeResponse 是客户端握手接口返回的结构化协议响应。
type ClientHandshakeResponse struct {
	ProtocolVersion int                `json:"protocol_version"`
	Panel           HandshakePanelInfo `json:"panel"`
	Auth            HandshakeAuthInfo  `json:"auth"`
	User            HandshakeUserInfo  `json:"user"`
	Endpoints       HandshakeEndpoints `json:"endpoints"`
	Capabilities    []string           `json:"capabilities"`
}

type HandshakePanelInfo struct {
	Name             string `json:"name"`
	PublicURL        string `json:"public_url"`
	InstanceID       string `json:"instance_id"`
	MinClientVersion string `json:"min_client_version"`
}

type HandshakeAuthInfo struct {
	Mode          string `json:"mode"`
	TokenValid    bool   `json:"token_valid"`
	Status        string `json:"status"`
	BlockedReason string `json:"blocked_reason"`
}

type HandshakeUserInfo struct {
	Name           string `json:"name"`
	Title          string `json:"title"`
	Announcement   string `json:"announcement"`
	UsedUp         int64  `json:"used_up"`
	UsedDown       int64  `json:"used_down"`
	TrafficLimit   int64  `json:"traffic_limit"`
	ExpiresAt      *int64 `json:"expires_at"`
	EffectiveAt    *int64 `json:"effective_at"`
	NodesCount     int    `json:"nodes_count"`
	UpdateInterval string `json:"update_interval"`
}

type HandshakeEndpoints struct {
	SubscriptionURL    string `json:"subscription_url"`
	SubscriptionFormat string `json:"subscription_format"`
	InfoURL            string `json:"info_url"`
	StatusURL          string `json:"status_url"`
	VisibilityURL      string `json:"visibility_url"`
	TemplateConfigURL  string `json:"template_config_url"`
	PublicationJobsURL string `json:"publication_jobs_url"`
	HistoryURL         string `json:"history_url"`
}

// HandleClientHandshake 处理 POST /api/client/handshake：
// 优先从 Authorization: Bearer <sub_token> 读取令牌，缺失时允许从 JSON body 的 token 字段回退。
func (s *Server) HandleClientHandshake(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	disableSharedCache(w)

	req, err := decodeHandshakeRequest(w, r)
	if err != nil {
		writeHandshakeDecodeError(w, err)
		return
	}

	token := bearerTokenFromHeader(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(req.Token)
	}
	if token == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeHandshakeJSONError(w, http.StatusUnauthorized, "missing subscription token")
		return
	}

	s.serveHandshake(w, r, token)
}

// HandleSubHandshake 处理 POST /api/sub/{token}/handshake（路径令牌便捷入口）。
func (s *Server) HandleSubHandshake(w http.ResponseWriter, r *http.Request) {
	w, finishGzip := WithGzipResponse(w, r)
	defer finishGzip()
	disableSharedCache(w)

	if _, err := decodeHandshakeRequest(w, r); err != nil {
		writeHandshakeDecodeError(w, err)
		return
	}

	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		writeHandshakeJSONError(w, http.StatusBadRequest, "missing subscription token")
		return
	}

	s.serveHandshake(w, r, token)
}

func (s *Server) serveHandshake(w http.ResponseWriter, r *http.Request, token string) {
	ctx := r.Context()
	user, err := s.st.UserBySubToken(ctx, token)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeHandshakeJSONError(w, http.StatusNotFound, "subscription not found")
			return
		}
		writeInternalError(w, "serve client handshake", err)
		return
	}

	t, err := s.st.UserTraffic(ctx, user.UUID)
	if err != nil {
		t = store.TrafficTotals{}
	}
	items, _, err := s.itemsForUser(ctx, user)
	if err != nil {
		writeInternalError(w, "serve client handshake", err)
		return
	}
	merged := s.mergedUserTraffic(ctx, user, t)

	panelName, _ := s.st.GetSetting(ctx, store.SettingPanelShort)
	panelName = strings.TrimSpace(panelName)
	if panelName == "" {
		panelName, _ = s.st.GetSetting(ctx, store.SettingSubTitle)
		panelName = strings.TrimSpace(panelName)
	}
	if panelName == "" {
		panelName = store.DefaultPanelShort
	}

	instanceID, err := s.st.PanelInstanceID(ctx)
	if err != nil {
		instanceID = ""
	}

	title := user.SubTitle
	if title == "" {
		title, _ = s.st.GetSetting(ctx, store.SettingSubTitle)
	}
	if title == "" {
		title = "Lattix 订阅"
	}
	announcement := user.SubAnnouncement
	if announcement == "" {
		announcement, _ = s.st.GetSetting(ctx, store.SettingSubAnnouncement)
	}
	interval := "24"
	if global, _ := s.st.GetSetting(ctx, store.SettingSubUpdateInterval); global != "" {
		interval = global
	}

	status, blockedReason := handshakeAuthStatus(user, time.Now())

	var expiresAt *int64
	if merged.Expire != nil {
		v := *merged.Expire
		expiresAt = &v
	}
	var effectiveAt *int64
	if user.EffectiveAt != nil {
		v := user.EffectiveAt.Unix()
		effectiveAt = &v
	}

	base := strings.TrimRight(s.base(r), "/")
	escToken := url.PathEscape(user.SubToken)
	caps := make([]string, len(handshakeCapabilities))
	copy(caps, handshakeCapabilities)

	resp := ClientHandshakeResponse{
		ProtocolVersion: handshakeProtocolVersion,
		Panel: HandshakePanelInfo{
			Name:             panelName,
			PublicURL:        base,
			InstanceID:       instanceID,
			MinClientVersion: handshakeMinClientVer,
		},
		Auth: HandshakeAuthInfo{
			Mode:          "sub_token",
			TokenValid:    true,
			Status:        status,
			BlockedReason: blockedReason,
		},
		User: HandshakeUserInfo{
			Name:           user.Name,
			Title:          title,
			Announcement:   announcement,
			UsedUp:         merged.Upload,
			UsedDown:       merged.Download,
			TrafficLimit:   merged.Total,
			ExpiresAt:      expiresAt,
			EffectiveAt:    effectiveAt,
			NodesCount:     len(items),
			UpdateInterval: interval,
		},
		Endpoints: HandshakeEndpoints{
			SubscriptionURL:    fmt.Sprintf("%s/sub/%s", base, escToken),
			SubscriptionFormat: "clash",
			InfoURL:            fmt.Sprintf("%s/api/sub/%s/info", base, escToken),
			StatusURL:          fmt.Sprintf("%s/api/sub/%s/status", base, escToken),
			VisibilityURL:      fmt.Sprintf("%s/api/sub/%s/visibility", base, escToken),
			TemplateConfigURL:  fmt.Sprintf("%s/api/sub/%s/template-config", base, escToken),
			PublicationJobsURL: fmt.Sprintf("%s/api/sub/%s/publication-jobs", base, escToken),
			HistoryURL:         fmt.Sprintf("%s/api/sub/%s/history", base, escToken),
		},
		Capabilities: caps,
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

func handshakeAuthStatus(user *store.User, now time.Time) (status, blockedReason string) {
	if user.Disabled {
		return "disabled", "subscription disabled"
	}
	if blocked, reason := subscriptionBlocked(user, now); blocked {
		switch {
		case user.Expired || (user.ExpiresAt != nil && !user.ExpiresAt.After(now)):
			return "expired", reason
		case user.QuotaExhausted:
			return "quota_exhausted", reason
		case user.NotYetEffective(now):
			return "not_effective", reason
		default:
			return "expired", reason
		}
	}
	return "active", ""
}

func decodeHandshakeRequest(w http.ResponseWriter, r *http.Request) (ClientHandshakeRequest, error) {
	var req ClientHandshakeRequest
	if r.Body == nil {
		return req, nil
	}
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, handshakeMaxBodyBytes))
	if err != nil {
		return req, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return req, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&req); err != nil {
		return req, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return req, errors.New("trailing data")
	}
	return req, nil
}

func bearerTokenFromHeader(header string) string {
	header = strings.TrimSpace(header)
	if len(header) < len("bearer ") {
		return ""
	}
	if !strings.EqualFold(header[:len("bearer ")], "bearer ") {
		return ""
	}
	return strings.TrimSpace(header[len("bearer "):])
}

func writeHandshakeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeHandshakeJSONError(w, http.StatusRequestEntityTooLarge, "handshake request body too large")
		return
	}
	writeHandshakeJSONError(w, http.StatusBadRequest, "invalid handshake request body")
}

func writeHandshakeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
