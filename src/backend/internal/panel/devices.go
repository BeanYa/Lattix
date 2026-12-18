package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"lattix/backend/internal/store"
	"lattix/shared"
)

// nodeProtocolsByTag 返回节点 tag → 协议映射（用于按协议选择设备统计身份）。
func nodeProtocolsByTag(nodes []store.Node) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, n := range nodes {
		var vc shared.VirtualConfig
		if err := json.Unmarshal(n.ConfigTemplate, &vc); err == nil && vc.Protocol != "" {
			out[shared.NodeTag(n.ID)] = vc.Protocol
			continue
		}
		if n.Protocol != "" {
			out[shared.NodeTag(n.ID)] = n.Protocol
		}
	}
	return out
}

// fanoutDeviceDiff 在用户的节点授权差量上追加设备专属凭据下发/移除：
//   - added 节点：为全部未撤销设备下发按 node:<id> 派生的凭据（仅支持设备凭据
//     能力的服务器）；
//   - removed 节点：移除该用户全部设备身份（含已撤销设备，幂等）。
//
// 与旧用户 UUID 的 add_user/remove_user 并行；旧 Agent 不接收设备字段。
func (s *Server) fanoutDeviceDiff(ctx context.Context, userUUID string, nodes []store.Node, added, removed []int64) error {
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	if s.disp == nil {
		return errors.New("dispatcher unavailable")
	}
	user, err := s.st.UserByUUID(ctx, userUUID)
	if err != nil {
		return err
	}
	devices, err := s.st.ListUserDevices(ctx, user.ID, true)
	if err != nil {
		return fmt.Errorf("list devices for user %s: %w", userUUID, err)
	}
	if len(devices) == 0 {
		return nil
	}
	active := make([]store.UserDevice, 0, len(devices))
	for _, device := range devices {
		if !device.Revoked() {
			active = append(active, device)
		}
	}
	servers, err := s.st.ListServers(ctx)
	if err != nil {
		return fmt.Errorf("list servers for device fanout: %w", err)
	}
	support := make(map[int64]bool, len(servers))
	for i := range servers {
		support[servers[i].ID] = servers[i].SupportsDeviceCredentials()
	}
	inSet := func(id int64, set []int64) bool {
		for _, x := range set {
			if x == id {
				return true
			}
		}
		return false
	}
	type serverFanout struct {
		params  map[string]shared.UserNodeParams
		clients map[string][]shared.ClientCredential
	}
	addByServer := map[int64]*serverFanout{}
	removeByServer := map[int64]*serverFanout{}
	ensure := func(m map[int64]*serverFanout, serverID int64) *serverFanout {
		entry := m[serverID]
		if entry == nil {
			entry = &serverFanout{params: map[string]shared.UserNodeParams{}, clients: map[string][]shared.ClientCredential{}}
			m[serverID] = entry
		}
		return entry
	}
	for _, n := range nodes {
		addNode := inSet(n.ID, added)
		removeNode := inSet(n.ID, removed)
		if !addNode && !removeNode {
			continue
		}
		if !support[n.ServerID] {
			continue
		}
		var vc shared.VirtualConfig
		if err := json.Unmarshal(n.ConfigTemplate, &vc); err != nil || !shared.HasUserList(vc.Protocol) {
			continue
		}
		tag := shared.NodeTag(n.ID)
		param := shared.UserNodeParams{Protocol: vc.Protocol, Flow: vc.Flow, Method: vc.Method}
		if addNode && len(active) > 0 {
			entry := ensure(addByServer, n.ServerID)
			entry.params[tag] = param
			creds := make([]shared.ClientCredential, 0, len(active))
			for _, device := range active {
				creds = append(creds, shared.ClientCredential{
					ID:    store.NodeDeviceCredential(device, n.ID),
					Email: store.NodeDeviceStatIdentity(device, vc.Protocol),
				})
			}
			entry.clients[tag] = creds
		}
		if removeNode && len(devices) > 0 {
			entry := ensure(removeByServer, n.ServerID)
			entry.params[tag] = param
			creds := make([]shared.ClientCredential, 0, len(devices))
			for _, device := range devices {
				creds = append(creds, shared.ClientCredential{Email: store.NodeDeviceStatIdentity(device, vc.Protocol)})
			}
			entry.clients[tag] = creds
		}
	}
	var problems []error
	for serverID, entry := range addByServer {
		if _, err := s.disp.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
			Nodes: entry.params, Clients: entry.clients,
		}); err != nil {
			problems = append(problems, fmt.Errorf("fanout device add server %d: %w", serverID, err))
		}
	}
	for serverID, entry := range removeByServer {
		if _, err := s.disp.Enqueue(ctx, serverID, shared.TypeRemoveUser, shared.RemoveUserPayload{
			Nodes: entry.params, Clients: entry.clients,
		}); err != nil {
			problems = append(problems, fmt.Errorf("fanout device remove server %d: %w", serverID, err))
		}
	}
	return errors.Join(problems...)
}

// fanoutDeviceCredential 为单台设备在所有已授权节点上下发或移除凭据，并重算全部
// 共享端点（端点路由/客户端为全量期望状态，设备变更会影响所有端点）。
func (s *Server) fanoutDeviceCredential(ctx context.Context, userID int64, device store.UserDevice, add bool) error {
	if s.disp == nil {
		return errors.New("dispatcher unavailable")
	}
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes for device fanout: %w", err)
	}
	assigned, err := s.st.CatalogUserNodeIDs(ctx, userID)
	if err != nil {
		return fmt.Errorf("list assigned nodes for user %d: %w", userID, err)
	}
	assignedSet := make(map[int64]bool, len(assigned))
	for _, id := range assigned {
		assignedSet[id] = true
	}
	servers, err := s.st.ListServers(ctx)
	if err != nil {
		return fmt.Errorf("list servers for device fanout: %w", err)
	}
	support := make(map[int64]bool, len(servers))
	for i := range servers {
		support[servers[i].ID] = servers[i].SupportsDeviceCredentials()
	}
	type serverFanout struct {
		params  map[string]shared.UserNodeParams
		clients map[string][]shared.ClientCredential
	}
	byServer := map[int64]*serverFanout{}
	for _, n := range nodes {
		if !assignedSet[n.ID] || !support[n.ServerID] {
			continue
		}
		var vc shared.VirtualConfig
		if err := json.Unmarshal(n.ConfigTemplate, &vc); err != nil || !shared.HasUserList(vc.Protocol) {
			continue
		}
		entry := byServer[n.ServerID]
		if entry == nil {
			entry = &serverFanout{params: map[string]shared.UserNodeParams{}, clients: map[string][]shared.ClientCredential{}}
			byServer[n.ServerID] = entry
		}
		tag := shared.NodeTag(n.ID)
		entry.params[tag] = shared.UserNodeParams{Protocol: vc.Protocol, Flow: vc.Flow, Method: vc.Method}
		if add {
			entry.clients[tag] = []shared.ClientCredential{{
				ID: store.NodeDeviceCredential(device, n.ID), Email: store.NodeDeviceStatIdentity(device, vc.Protocol),
			}}
		} else {
			entry.clients[tag] = []shared.ClientCredential{{Email: store.NodeDeviceStatIdentity(device, vc.Protocol)}}
		}
	}
	var problems []error
	for serverID, entry := range byServer {
		if add {
			if _, err := s.disp.Enqueue(ctx, serverID, shared.TypeAddUser, shared.AddUserPayload{
				Nodes: entry.params, Clients: entry.clients,
			}); err != nil {
				problems = append(problems, fmt.Errorf("device add fanout server %d: %w", serverID, err))
			}
		} else {
			if _, err := s.disp.Enqueue(ctx, serverID, shared.TypeRemoveUser, shared.RemoveUserPayload{
				Nodes: entry.params, Clients: entry.clients,
			}); err != nil {
				problems = append(problems, fmt.Errorf("device remove fanout server %d: %w", serverID, err))
			}
		}
	}
	if err := s.reconcileAllSharedEndpoints(ctx); err != nil {
		problems = append(problems, err)
	}
	// 为当前用户可访问节点下发更高 generation 的权威期望状态：设备增/撤销以全量
	// 期望集合收敛（含旧用户与设备），Agent 以 generation 拒绝旧同步覆盖本次变更。
	if err := s.disp.SyncNodeCredentials(ctx, assigned); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// reconcileAllSharedEndpoints 重算当前全部已发布链引用的共享端点（设备凭据变更
// 会影响所有端点路由的全量期望状态）。
func (s *Server) reconcileAllSharedEndpoints(ctx context.Context) error {
	if s.disp == nil {
		return errors.New("dispatcher unavailable")
	}
	chains, err := s.st.ListChains(ctx)
	if err != nil {
		return fmt.Errorf("list chains for endpoint reconcile: %w", err)
	}
	ids := map[int64]bool{}
	for _, chain := range chains {
		if chain.EndpointID != 0 {
			ids[chain.EndpointID] = true
		}
		if chain.ServiceEndpointID != 0 {
			ids[chain.ServiceEndpointID] = true
		}
		if chain.PublishedRevisionID != 0 {
			if revision, err := s.st.PublishedChainRevision(ctx, chain.ID); err == nil {
				if revision.Snapshot.EndpointID != 0 {
					ids[revision.Snapshot.EndpointID] = true
				}
				if revision.Snapshot.ServiceEndpointID != 0 {
					ids[revision.Snapshot.ServiceEndpointID] = true
				}
			}
		}
	}
	var problems []error
	for id := range ids {
		if err := s.disp.ReconcileSharedEndpoint(ctx, id); err != nil {
			problems = append(problems, fmt.Errorf("reconcile shared endpoint %d: %w", id, err))
		}
	}
	return errors.Join(problems...)
}

// deviceDTO 是管理员视图中的设备信息（不含设备密钥/节点派生凭据；订阅令牌仅用于
// 复制/二维码专属订阅，按管理员权限返回）。
type deviceDTO struct {
	ID               int64               `json:"id"`
	PublicID         string              `json:"public_id"`
	Name             string              `json:"name"`
	SubURL           string              `json:"sub_url"`
	SubLinksURL      string              `json:"sub_links_url"`
	GenerationStatus string              `json:"generation_status"`
	GenerationError  string              `json:"generation_error"`
	SyncError        string              `json:"sync_error"`
	Online           *bool               `json:"online"`
	IPCount          int                 `json:"ip_count"`
	LastActiveAt     *time.Time          `json:"last_active_at"`
	LastActiveKind   string              `json:"last_active_kind,omitempty"` // active|reported
	IPs              []deviceOnlineIPDTO `json:"ips"`
	CreatedAt        time.Time           `json:"created_at"`
}

type deviceOnlineIPDTO struct {
	Index          int        `json:"index"`
	Address        string     `json:"address"` // 后端脱敏（IPv4 末段 * / IPv6 省略尾部）
	Nodes          []string   `json:"nodes"`
	LastActiveAt   *time.Time `json:"last_active_at"`
	LastActiveKind string     `json:"last_active_kind,omitempty"`
}

func (s *Server) toDeviceDTO(r *http.Request, device store.UserDevice, base string) deviceDTO {
	return deviceDTO{
		ID: device.ID, PublicID: device.PublicID, Name: device.Name,
		SubURL:           base + "/d/" + device.SubToken,
		SubLinksURL:      base + "/d/" + device.SubToken + "?format=links",
		GenerationStatus: device.GenerationStatus, GenerationError: device.GenerationError,
		SyncError: device.SyncError,
		IPs:       []deviceOnlineIPDTO{}, CreatedAt: device.CreatedAt,
	}
}

// maskIPForDisplay 后端脱敏：IPv4 保留前三段，IPv6 保留前两组（RFC 5952 规范串），
// 非 IP 字面量返回固定占位符；绝不把明文来源 IP 返回给前端/日志/截图。
func maskIPForDisplay(normalized string) string {
	ip := net.ParseIP(normalized)
	if ip == nil {
		return "…"
	}
	if v4 := ip.To4(); v4 != nil {
		return fmt.Sprintf("%d.%d.%d.*", v4[0], v4[1], v4[2])
	}
	v6 := ip.To16()
	if len(v6) == 16 {
		g0 := int(v6[0])<<8 | int(v6[1])
		g1 := int(v6[2])<<8 | int(v6[3])
		return fmt.Sprintf("%x:%x:…", g0, g1)
	}
	return "…"
}

type onlineIPDetailDTO struct {
	Index          int        `json:"index"`
	Address        string     `json:"address"`
	Nodes          []string   `json:"nodes"`
	LastActiveAt   *time.Time `json:"last_active_at,omitempty"`
	LastActiveKind string     `json:"last_active_kind,omitempty"`
}

type deviceOnlineDetail struct {
	ID               int64               `json:"id"`
	PublicID         string              `json:"public_id"`
	Name             string              `json:"name"`
	SubURL           string              `json:"sub_url"`
	SubLinksURL      string              `json:"sub_links_url"`
	GenerationStatus string              `json:"generation_status"`
	GenerationError  string              `json:"generation_error"`
	SyncError        string              `json:"sync_error"`
	Online           *bool               `json:"online"`
	IPCount          int                 `json:"ip_count"`
	AddressHidden    bool                `json:"address_hidden"` // 仅可信中继可见：在线但客户端地址不可见
	Servers          []string            `json:"servers"`        // 看到该设备的服务器（含仅中继可见）
	LastActiveAt     *time.Time          `json:"last_active_at,omitempty"`
	LastActiveKind   string              `json:"last_active_kind,omitempty"`
	IPs              []onlineIPDetailDTO `json:"ips"`
	CreatedAt        time.Time           `json:"created_at"`
}

type onlineServerFreshnessDTO struct {
	ServerID  int64      `json:"server_id"`
	Alias     string     `json:"alias"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	Fresh     bool       `json:"fresh"`
}

type onlineUnsupportedServerDTO struct {
	ServerID int64  `json:"server_id"`
	Alias    string `json:"alias"`
	Reason   string `json:"reason"`
}

type onlineCoverageDTO struct {
	DeviceIdentifiable bool                         `json:"device_identifiable"`
	SupportedServers   int                          `json:"supported_servers"`
	UnsupportedServers []onlineUnsupportedServerDTO `json:"unsupported_servers"`
	ExternalSources    bool                         `json:"external_sources"`
	Notes              []string                     `json:"notes"`
}

type userOnlineDetailDTO struct {
	UserID                int64                      `json:"user_id"`
	GeneratedAt           time.Time                  `json:"generated_at"`
	FreshnessSeconds      int                        `json:"freshness_seconds"`
	OnlineHasSample       bool                       `json:"online_has_sample"`
	UpdatedAt             *time.Time                 `json:"updated_at,omitempty"`
	OnlineIPCount         *int                       `json:"online_ip_count"`
	OnlineDeviceCount     *int                       `json:"online_device_count"`
	OnlineUnidentified    bool                       `json:"online_unidentified"`
	OnlineUnidentifiedIPs int                        `json:"online_unidentified_ip_count"`
	Devices               []deviceOnlineDetail       `json:"devices"`
	UnidentifiedIPs       []onlineIPDetailDTO        `json:"unidentified_ips"`
	Servers               []onlineServerFreshnessDTO `json:"servers"`
	Coverage              onlineCoverageDTO          `json:"coverage"`
}

func onlineActiveTime(lastSeen int64, reported time.Time) (*time.Time, string) {
	if lastSeen > 0 {
		t := time.Unix(lastSeen, 0).UTC()
		return &t, "active"
	}
	if !reported.IsZero() {
		t := reported.UTC()
		return &t, "reported"
	}
	return nil, ""
}

func (s *Server) handleUserOnlineDetail(w http.ResponseWriter, r *http.Request) {
	userID, err := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
	if err != nil || userID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	user, err := s.st.UserByID(r.Context(), userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "用户不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	devices, err := s.st.ListUserDevices(r.Context(), user.ID, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	servers, err := s.st.ListServers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	relevantByID, err := s.st.CatalogUsersRelevantServers(r.Context(), []int64{user.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	relevant := relevantByID[user.ID]
	restrict := len(relevant) > 0
	var allowed map[int64]bool
	if restrict {
		allowed = relevant
	}
	observations := s.OnlineUsers().SnapshotForUserForServers(user.UUID, allowed, now)
	_, allSnapshots := s.OnlineUsers().Freshness(now)
	snapshots := make([]ServerOnlineSnapshot, 0, len(allSnapshots))
	for _, snap := range allSnapshots {
		if !restrict || relevant[snap.ServerID] {
			snapshots = append(snapshots, snap)
		}
	}
	hasSample := false
	for _, snap := range snapshots {
		if snap.Fresh {
			hasSample = true
			break
		}
	}
	serverAlias := make(map[int64]string, len(servers))
	for _, srv := range servers {
		serverAlias[srv.ID] = srv.Alias
	}
	aliasOf := func(id int64) string {
		if alias := strings.TrimSpace(serverAlias[id]); alias != "" {
			return alias
		}
		return "#" + strconv.FormatInt(id, 10)
	}
	// 明细内统一 IP 序号：同一原始 IP 跨设备/未识别来源共用序号与脱敏文本。
	rawIPs := map[string]bool{}
	for _, obs := range observations.Devices {
		for _, ip := range obs.IPs {
			rawIPs[ip.IP] = true
		}
	}
	for _, ip := range observations.Unidentified.IPs {
		rawIPs[ip.IP] = true
	}
	sortedIPs := make([]string, 0, len(rawIPs))
	for ip := range rawIPs {
		sortedIPs = append(sortedIPs, ip)
	}
	sort.Strings(sortedIPs)
	ipIndex := make(map[string]int, len(sortedIPs))
	for i, ip := range sortedIPs {
		ipIndex[ip] = i + 1
	}
	buildIPs := func(obs OnlineSourceObservations) []onlineIPDetailDTO {
		out := make([]onlineIPDetailDTO, 0, len(obs.IPs))
		for _, item := range obs.IPs {
			nodes := make([]string, 0, len(item.Servers))
			for _, id := range item.Servers {
				nodes = append(nodes, aliasOf(id))
			}
			at, kind := onlineActiveTime(item.LastSeen, item.LastReportedAt)
			out = append(out, onlineIPDetailDTO{
				Index: ipIndex[item.IP], Address: maskIPForDisplay(item.IP),
				Nodes: nodes, LastActiveAt: at, LastActiveKind: kind,
			})
		}
		return out
	}
	base := s.panelBase(r)
	deviceDetails := make([]deviceOnlineDetail, 0, len(devices))
	onlineDevices := 0
	for _, device := range devices {
		obs, ok := observations.Devices[device.PublicID]
		detail := deviceOnlineDetail{
			ID: device.ID, PublicID: device.PublicID, Name: device.Name,
			SubURL: base + "/d/" + device.SubToken, SubLinksURL: base + "/d/" + device.SubToken + "?format=links",
			GenerationStatus: device.GenerationStatus, GenerationError: device.GenerationError,
			SyncError: device.SyncError,
			IPs:       buildIPs(obs), Servers: []string{}, CreatedAt: device.CreatedAt,
		}
		detail.IPCount = len(detail.IPs)
		for _, id := range obs.Servers {
			detail.Servers = append(detail.Servers, aliasOf(id))
		}
		detail.AddressHidden = ok && obs.RelayOnly
		// 设备在线独立于客户端 IP：仅可信中继可见的真实连接仍计为在线设备，
		// 但中继地址不作为客户端 IP 展示。
		onlineEvidence := ok && (len(obs.IPs) > 0 || obs.RelayOnly)
		if hasSample {
			online := onlineEvidence
			detail.Online = &online
			if online {
				onlineDevices++
			}
		}
		if ok {
			detail.LastActiveAt, detail.LastActiveKind = onlineActiveTime(obs.LastSeen, obs.LastReportedAt)
		}
		deviceDetails = append(deviceDetails, detail)
	}
	unidentifiedIPs := buildIPs(observations.Unidentified)
	uniqueUnidentified := map[int]bool{}
	for _, item := range unidentifiedIPs {
		uniqueUnidentified[item.Index] = true
	}
	unidentifiedCount := len(uniqueUnidentified)
	var ipCountValue, deviceCountValue *int
	if hasSample {
		ips := len(sortedIPs)
		devicesCount := onlineDevices
		ipCountValue = &ips
		deviceCountValue = &devicesCount
	}
	var updatedAt *time.Time
	for _, snap := range snapshots {
		if snap.Fresh && (updatedAt == nil || snap.UpdatedAt.After(*updatedAt)) {
			t := snap.UpdatedAt
			updatedAt = &t
		}
	}
	serverFreshness := make([]onlineServerFreshnessDTO, 0, len(snapshots))
	for _, snap := range snapshots {
		entry := onlineServerFreshnessDTO{ServerID: snap.ServerID, Alias: aliasOf(snap.ServerID), Fresh: snap.Fresh}
		t := snap.UpdatedAt
		entry.UpdatedAt = &t
		serverFreshness = append(serverFreshness, entry)
	}
	coverage := s.onlineCoverage(r.Context(), user.ID, servers, hasSample, relevant)
	resp := userOnlineDetailDTO{
		UserID: user.ID, GeneratedAt: now, FreshnessSeconds: int(FreshnessWindow.Seconds()),
		OnlineHasSample: hasSample, UpdatedAt: updatedAt,
		OnlineIPCount: ipCountValue, OnlineDeviceCount: deviceCountValue,
		OnlineUnidentified: unidentifiedCount > 0, OnlineUnidentifiedIPs: unidentifiedCount,
		Devices: deviceDetails, UnidentifiedIPs: unidentifiedIPs,
		Servers: serverFreshness, Coverage: coverage,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) onlineCoverage(ctx context.Context, userID int64, servers []store.Server, hasSample bool, relevant map[int64]bool) onlineCoverageDTO {
	coverage := onlineCoverageDTO{
		UnsupportedServers: []onlineUnsupportedServerDTO{}, Notes: []string{},
	}
	if relevant == nil {
		relevant = map[int64]bool{}
		if relByID, err := s.st.CatalogUsersRelevantServers(ctx, []int64{userID}); err == nil {
			relevant = relByID[userID]
		}
	}
	for _, srv := range servers {
		if srv.IsExternal() || !relevant[srv.ID] {
			continue
		}
		if srv.SupportsDeviceCredentials() {
			coverage.SupportedServers++
			continue
		}
		coverage.UnsupportedServers = append(coverage.UnsupportedServers, onlineUnsupportedServerDTO{
			ServerID: srv.ID, Alias: srv.Alias, Reason: "旧版 Agent 不支持设备凭据",
		})
	}
	if sources, err := s.st.CatalogExternalSubscriptions(ctx, userID); err == nil && len(sources) > 0 {
		coverage.ExternalSources = true
		coverage.Notes = append(coverage.Notes, "外部订阅节点由第三方提供，其连接与流量无法归属到具体设备。")
	}
	if len(coverage.UnsupportedServers) > 0 {
		coverage.Notes = append(coverage.Notes, "部分受管节点仍运行旧版 Agent，不支持设备凭据；设备专属订阅会跳过这些节点，旧订阅连接将显示为未识别来源。")
	}
	if !hasSample {
		if len(relevant) > 0 {
			coverage.Notes = append(coverage.Notes, "该用户相关受管节点的在线遥测尚未上报或已过期，读数显示为 —。")
		} else {
			coverage.Notes = append(coverage.Notes, "尚未收到受管节点的在线遥测样本，读数显示为 —。")
		}
	}
	coverage.DeviceIdentifiable = coverage.SupportedServers > 0
	return coverage
}

func deviceNameValid(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("设备名称不能为空")
	}
	if len([]rune(name)) > 64 {
		return "", errors.New("设备名称不能超过 64 个字符")
	}
	return name, nil
}

func userIsActive(u *store.User, now time.Time) bool {
	if u.Disabled || u.Expired || u.QuotaExhausted || u.NotYetEffective(now) {
		return false
	}
	if u.ExpiresAt != nil && !u.ExpiresAt.After(now) {
		return false
	}
	return true
}

func (s *Server) handleCreateUserDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID int64  `json:"user_id"`
		Name   string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.UserID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	name, err := deviceNameValid(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	user, err := s.st.UserByID(r.Context(), req.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "用户不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	device, err := s.st.CreateUserDevice(r.Context(), user.ID, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now()
	if userIsActive(user, now) {
		if err := s.fanoutDeviceCredential(r.Context(), user.ID, *device, true); err != nil {
			// 设备已落库；凭据下发失败显式记录可重试状态（UI 展示 + 重试/重连补偿），
			// 不假报全部下发完成。
			log.Printf("panel: create device %d fanout: %v", device.ID, err)
			_ = s.st.SetUserDeviceSyncError(r.Context(), device.ID, "设备凭据下发失败，请重试或等待节点重连同步")
		} else {
			_ = s.st.SetUserDeviceSyncError(r.Context(), device.ID, "")
		}
	}
	base := s.panelBase(r)
	if s.subscriptions != nil {
		if err := s.subscriptions.PublishDeviceNow(r.Context(), device.ID, base); err != nil {
			log.Printf("panel: publish device %d on create: %v", device.ID, err)
		}
		s.subscriptions.EnqueueUsers([]int64{user.ID}, base)
	}
	if updated, err := s.st.UserDeviceByID(r.Context(), device.ID); err == nil {
		device = updated
	}
	s.audit(r, "user.device.create", nil, nil, map[string]any{
		"user_id": user.ID, "device_id": device.ID, "name": device.Name,
	})
	dto := s.toDeviceDTO(r, *device, base)
	writeJSON(w, http.StatusCreated, dto)
}

func (s *Server) handleRenameUserDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID int64  `json:"device_id"`
		Name     string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.DeviceID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid device id")
		return
	}
	name, err := deviceNameValid(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.st.UserDeviceByID(r.Context(), req.DeviceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "设备不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	device, err := s.st.RenameUserDevice(r.Context(), req.DeviceID, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, "设备已撤销")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "user.device.rename", nil, nil, map[string]any{
		"user_id": device.UserID, "device_id": device.ID, "name": device.Name,
	})
	writeJSON(w, http.StatusOK, s.toDeviceDTO(r, *device, s.panelBase(r)))
}

func (s *Server) handleRevokeUserDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID int64 `json:"device_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.DeviceID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid device id")
		return
	}
	if _, err := s.st.UserDeviceByID(r.Context(), req.DeviceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "设备不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	device, err := s.st.RevokeUserDevice(r.Context(), req.DeviceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var problems []error
	if err := s.st.DeleteDeviceSubscriptionSnapshots(r.Context(), device.ID); err != nil {
		problems = append(problems, fmt.Errorf("delete device snapshots: %w", err))
	}
	if s.subscriptions != nil {
		s.subscriptions.InvalidateDeviceFiles(device.ID)
	}
	// 每次撤销请求都重试凭据移除（含已撤销设备的重复撤销）：只有凭据清理与共享
	// 端点 reconcile 全部成功才返回撤销完成；失败由客户端重试或 Agent 重连时
	// 权威 SyncDevices/端点全量 reconcile 补偿，绝不假报成功。
	if err := s.fanoutDeviceCredential(r.Context(), device.UserID, *device, false); err != nil {
		problems = append(problems, err)
	}
	// 撤销后立即使设备从在线读数中消失，不等下一帧遥测（残留连接仍按原账户计费）。
	s.OnlineUsers().DropDevice(device.UserUUID, device.PublicID)
	if len(problems) > 0 {
		joined := errors.Join(problems...)
		log.Printf("panel: revoke device %d incomplete: %v", device.ID, joined)
		writeError(w, http.StatusInternalServerError, "撤销凭据清理未完成，请重试："+joined.Error())
		return
	}
	s.audit(r, "user.device.revoke", nil, nil, map[string]any{
		"user_id": device.UserID, "device_id": device.ID, "name": device.Name,
	})
	writeJSON(w, http.StatusOK, map[string]any{"device_id": device.ID, "revoked": true})
}

func (s *Server) handleRegenerateUserDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID int64 `json:"device_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.DeviceID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid device id")
		return
	}
	device, err := s.st.UserDeviceByID(r.Context(), req.DeviceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "设备不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if device.Revoked() {
		writeError(w, http.StatusConflict, "设备已撤销")
		return
	}
	if s.subscriptions == nil {
		writeError(w, http.StatusServiceUnavailable, "subscription service unavailable")
		return
	}
	if user, userErr := s.st.UserByID(r.Context(), device.UserID); userErr == nil && userIsActive(user, time.Now()) {
		if err := s.fanoutDeviceCredential(r.Context(), device.UserID, *device, true); err != nil {
			log.Printf("panel: regenerate device %d credential retry: %v", device.ID, err)
			_ = s.st.SetUserDeviceSyncError(r.Context(), device.ID, "设备凭据下发失败，请重试或等待节点重连同步")
			writeError(w, http.StatusInternalServerError, "设备凭据下发失败，请重试或等待节点重连同步")
			return
		}
		_ = s.st.SetUserDeviceSyncError(r.Context(), device.ID, "")
	}
	if err := s.subscriptions.PublishDeviceNow(r.Context(), device.ID, s.panelBase(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if updated, err := s.st.UserDeviceByID(r.Context(), device.ID); err == nil {
		device = updated
	}
	writeJSON(w, http.StatusOK, s.toDeviceDTO(r, *device, s.panelBase(r)))
}
