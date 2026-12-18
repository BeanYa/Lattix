package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"lattix/shared"
)

// UserDevice 是用户的独立设备身份（事项 26）：
//   - public_id 是稳定公开 ID，用于 Xray 统计身份 device:<public_id>[:<chain>]；
//   - secret 是设备密钥（仅存库，凭据按密钥与资源范围确定性派生，不进入日志/列表）；
//   - sub_token 是专属订阅令牌（/d/{token}），独立于用户主订阅令牌；
//   - revoked_at 非空即撤销（软删除，保留归属以准确记账并防止身份被恢复）。
type UserDevice struct {
	ID               int64
	UserID           int64
	UserUUID         string
	Name             string
	PublicID         string
	Secret           string
	SubToken         string
	GenerationStatus string
	GenerationError  string
	SyncError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	RevokedAt        *time.Time
}

func (d UserDevice) Revoked() bool { return d.RevokedAt != nil }

// DeviceIdentity 是设备公开 ID 解析结果（在线身份归属用）。
type DeviceIdentity struct {
	UserID   int64
	UserUUID string
	Revoked  bool
	UserName string
	PublicID string
}

var deviceCredentialNamespace = uuid.MustParse("6f2c8a4f-3b1e-4e7a-9b0d-2f5a7c9e1d33")

// DeviceCredential 按设备密钥与资源范围派生稳定的 Xray 协议凭据（UUID 形式）。
// scope 形如 node:<nodeID> 或 chain:<chainID>：同一设备在不同节点/链路上使用不同
// 凭据，单节点凭据泄露不会波及其他节点；设备密钥本身永不下发给客户端或节点。
func DeviceCredential(secret, scope string) string {
	if secret == "" || scope == "" {
		return ""
	}
	return uuid.NewSHA1(deviceCredentialNamespace, []byte("lattix-device:"+secret+":"+scope)).String()
}

// NodeDeviceCredential 返回设备在节点 inbound 上的认证凭据。
func NodeDeviceCredential(device UserDevice, nodeID int64) string {
	return DeviceCredential(device.Secret, fmt.Sprintf("node:%d", nodeID))
}

// ChainDeviceCredential 返回设备在共享端点/出口共享监听上按链路区分的认证凭据。
func ChainDeviceCredential(device UserDevice, chainID int64) string {
	return DeviceCredential(device.Secret, fmt.Sprintf("chain:%d", chainID))
}

// NodeDeviceEmail 返回设备在节点 inbound 上的标准 Xray 统计身份（可携带冒号的
// 协议使用；SOCKS/HTTP 请使用 NodeDeviceStatIdentity/FormatDeviceIdentityForProtocol）。
func NodeDeviceEmail(device UserDevice) string {
	return shared.FormatDeviceIdentity(device.PublicID, 0)
}

// NodeDeviceStatIdentity 返回设备在指定协议节点上的 Xray 统计身份：
// SOCKS/HTTP accounts 使用无冒号安全形式 device_<public_id>，其他协议保持
// device:<public_id>。
func NodeDeviceStatIdentity(device UserDevice, protocol string) string {
	return shared.FormatDeviceIdentityForProtocol(protocol, device.PublicID, 0)
}

// DeviceStatIdentity 返回设备在指定协议共享端点/链路上的 Xray 统计身份。
func DeviceStatIdentity(publicID, protocol string, chainID int64) string {
	return shared.FormatDeviceIdentityForProtocol(protocol, publicID, chainID)
}

// ChainDeviceEmail 返回设备在共享端点链路上的标准 Xray 统计身份。
func ChainDeviceEmail(device UserDevice, chainID int64) string {
	return shared.FormatDeviceIdentity(device.PublicID, chainID)
}

func randomTokenHex(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

const deviceCols = `d.id, d.user_id, u.uuid, d.public_id, d.name, d.secret, d.sub_token,
	d.generation_status, d.generation_error, d.sync_error, d.created_at, d.updated_at, d.revoked_at`

func scanUserDevice(row interface{ Scan(...any) error }) (*UserDevice, error) {
	var d UserDevice
	var revoked sql.NullTime
	if err := row.Scan(&d.ID, &d.UserID, &d.UserUUID, &d.PublicID, &d.Name, &d.Secret, &d.SubToken,
		&d.GenerationStatus, &d.GenerationError, &d.SyncError, &d.CreatedAt, &d.UpdatedAt, &revoked); err != nil {
		return nil, err
	}
	if revoked.Valid {
		t := revoked.Time
		d.RevokedAt = &t
	}
	return &d, nil
}

// CreateUserDevice 为用户新增一台设备（随机公开 ID、密钥与专属订阅令牌；无设备数限制）。
func (s *Store) CreateUserDevice(ctx context.Context, userID int64, name string) (*UserDevice, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("invalid user id")
	}
	if _, err := s.UserByID(ctx, userID); err != nil {
		return nil, err
	}
	publicID, err := randomTokenHex(12)
	if err != nil {
		return nil, err
	}
	secret, err := randomTokenHex(32)
	if err != nil {
		return nil, err
	}
	subToken, err := randomTokenHex(16)
	if err != nil {
		return nil, err
	}
	res, err := s.conn.ExecContext(ctx, `INSERT INTO user_devices
		(user_id, public_id, name, secret, sub_token) VALUES (?, ?, ?, ?, ?)`,
		userID, publicID, name, secret, subToken)
	if err != nil {
		return nil, fmt.Errorf("insert user device: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.UserDeviceByID(ctx, id)
}

// UserDeviceByID 按内部 id 读取设备（含所属用户 UUID）。
func (s *Store) UserDeviceByID(ctx context.Context, id int64) (*UserDevice, error) {
	device, err := scanUserDevice(s.conn.QueryRowContext(ctx, `SELECT `+deviceCols+`
		FROM user_devices d JOIN users u ON u.id = d.user_id WHERE d.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return device, err
}

// UserDeviceBySubToken 按专属订阅令牌读取设备（/d/{token} 鉴权；撤销后仍返回以便上层判 404）。
func (s *Store) UserDeviceBySubToken(ctx context.Context, token string) (*UserDevice, error) {
	if token == "" {
		return nil, ErrNotFound
	}
	device, err := scanUserDevice(s.conn.QueryRowContext(ctx, `SELECT `+deviceCols+`
		FROM user_devices d JOIN users u ON u.id = d.user_id WHERE d.sub_token = ?`, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return device, err
}

// ListUserDevices 列出用户设备（默认只返回未撤销设备，按 id 升序保持稳定行顺序）。
func (s *Store) ListUserDevices(ctx context.Context, userID int64, includeRevoked bool) ([]UserDevice, error) {
	query := `SELECT ` + deviceCols + ` FROM user_devices d JOIN users u ON u.id = d.user_id WHERE d.user_id = ?`
	if !includeRevoked {
		query += ` AND d.revoked_at IS NULL`
	}
	query += ` ORDER BY d.id`
	rows, err := s.conn.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list user devices: %w", err)
	}
	defer rows.Close()
	out := []UserDevice{}
	for rows.Next() {
		device, err := scanUserDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *device)
	}
	return out, rows.Err()
}

// RenameUserDevice 修改设备显示名（仅未撤销设备；不改身份/凭据/订阅令牌）。
func (s *Store) RenameUserDevice(ctx context.Context, deviceID int64, name string) (*UserDevice, error) {
	res, err := s.conn.ExecContext(ctx, `UPDATE user_devices SET name = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND revoked_at IS NULL`, name, deviceID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.UserDeviceByID(ctx, deviceID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: device revoked", ErrNotFound)
	}
	return s.UserDeviceByID(ctx, deviceID)
}

// RevokeUserDevice 撤销设备（幂等，软删除保留归属）。返回撤销后的设备记录。
func (s *Store) RevokeUserDevice(ctx context.Context, deviceID int64) (*UserDevice, error) {
	if _, err := s.conn.ExecContext(ctx, `UPDATE user_devices SET revoked_at = CURRENT_TIMESTAMP,
		updated_at = CURRENT_TIMESTAMP WHERE id = ? AND revoked_at IS NULL`, deviceID); err != nil {
		return nil, err
	}
	return s.UserDeviceByID(ctx, deviceID)
}

// RotateUserDeviceTokens 为用户全部未撤销设备轮换专属订阅令牌（重置主订阅时调用），
// 返回更新后的设备列表；旧设备链接立即失效。
func (s *Store) RotateUserDeviceTokens(ctx context.Context, userID int64) ([]UserDevice, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+deviceCols+`
		FROM user_devices d JOIN users u ON u.id = d.user_id
		WHERE d.user_id = ? AND d.revoked_at IS NULL ORDER BY d.id`, userID)
	if err != nil {
		return nil, err
	}
	devices := []UserDevice{}
	for rows.Next() {
		device, scanErr := scanUserDevice(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		devices = append(devices, *device)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i := range devices {
		token, err := randomTokenHex(16)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_devices SET sub_token = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND revoked_at IS NULL`, token, devices[i].ID); err != nil {
			return nil, err
		}
		devices[i].SubToken = token
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return devices, nil
}

// SetUserDeviceSyncError 记录/清除设备凭据下发失败状态（非敏感错误；供 UI 可见并重试）。
func (s *Store) SetUserDeviceSyncError(ctx context.Context, deviceID int64, errMessage string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE user_devices SET sync_error = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, errMessage, deviceID)
	return err
}

// SetUserDeviceGeneration 更新设备订阅生成状态/错误（供面板 DTO 与重试入口展示）。
func (s *Store) SetUserDeviceGeneration(ctx context.Context, deviceID int64, status, errMessage string) error {
	_, err := s.conn.ExecContext(ctx, `UPDATE user_devices SET generation_status = ?, generation_error = ?,
		updated_at = CURRENT_TIMESTAMP WHERE id = ?`, status, errMessage, deviceID)
	return err
}

// DeviceIdentitiesByPublicIDs 批量解析设备公开 ID → 归属用户与撤销状态。
func (s *Store) DeviceIdentitiesByPublicIDs(ctx context.Context, publicIDs []string) map[string]DeviceIdentity {
	out := map[string]DeviceIdentity{}
	if len(publicIDs) == 0 {
		return out
	}
	for start := 0; start < len(publicIDs); start += 400 {
		end := start + 400
		if end > len(publicIDs) {
			end = len(publicIDs)
		}
		chunk := publicIDs[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, id)
		}
		rows, err := s.conn.QueryContext(ctx, `SELECT d.public_id, d.user_id, u.uuid, u.name,
			CASE WHEN d.revoked_at IS NULL THEN 0 ELSE 1 END
			FROM user_devices d JOIN users u ON u.id = d.user_id
			WHERE d.public_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var identity DeviceIdentity
			var revoked int
			if err := rows.Scan(&identity.PublicID, &identity.UserID, &identity.UserUUID, &identity.UserName, &revoked); err != nil {
				continue
			}
			identity.Revoked = revoked != 0
			out[identity.PublicID] = identity
		}
		rows.Close()
	}
	return out
}

// CatalogNodeDeviceClients 返回节点 inbound 应安装的设备凭据集合：归属用户
// 与该节点授权关系与 CatalogNodeUserUUIDs 一致，仅包含未撤销设备与有效用户。
// 凭据按 node:<id> 派生，统计身份为 device:<public_id>。
func (s *Store) CatalogNodeDeviceClients(ctx context.Context, nodeID int64, now time.Time) ([]shared.ClientCredential, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT n.protocol, d.id, d.secret, d.public_id FROM nodes n
		JOIN users u ON `+activeCatalogUser+`
		JOIN user_devices d ON d.user_id = u.id
		WHERE n.id = ? AND d.revoked_at IS NULL
		AND (EXISTS (SELECT 1 FROM user_nodes a WHERE a.node_id = n.id AND a.user_id = u.id)
			OR EXISTS (SELECT 1 FROM chains c WHERE `+catalogNodePredicate+`))
		ORDER BY d.id`, now.Unix(), now.Unix(), nodeID)
	if err != nil {
		return nil, fmt.Errorf("list node device clients: %w", err)
	}
	defer rows.Close()
	out := []shared.ClientCredential{}
	for rows.Next() {
		var id int64
		var protocol, secret, publicID string
		if err := rows.Scan(&protocol, &id, &secret, &publicID); err != nil {
			return nil, err
		}
		out = append(out, shared.ClientCredential{
			ID:    DeviceCredential(secret, fmt.Sprintf("node:%d", nodeID)),
			Email: shared.FormatDeviceIdentityForProtocol(protocol, publicID, 0),
		})
	}
	return out, rows.Err()
}

// DeviceChain 是共享端点设备凭据的构造输入（链路 + 设备）。
type DeviceChain struct {
	ChainID  int64
	Device   UserDevice
	DeviceID int64
	UserID   int64
	UserUUID string
	PublicID string
	Secret   string
}

// CatalogEndpointDeviceRoutes 返回入口共享端点各链路路由应携带的设备身份：
// 与 CatalogEndpointAssignments 同口径（所有有效用户均可用已发布链），
// 仅包含未撤销设备；按链路分组，供配置客户端与路由 users 列表。
func (s *Store) CatalogEndpointDeviceRoutes(ctx context.Context, endpointID int64, now time.Time, stagedChainIDs ...int64) (map[int64][]DeviceChain, error) {
	predicate := ` AND (json_extract(r.snapshot,'$.endpoint_id')=?`
	args := []any{now.Unix(), now.Unix(), endpointID}
	if len(stagedChainIDs) > 0 {
		predicate += ` OR c.id IN (?` + strings.Repeat(",?", len(stagedChainIDs)-1) + `)`
		for _, id := range stagedChainIDs {
			args = append(args, id)
		}
	}
	query := `SELECT c.id, d.id, d.user_id, u.uuid, d.public_id, d.secret FROM chains c
		JOIN chain_revisions r ON r.id = c.published_revision_id
		JOIN users u ON ` + activeCatalogUser + `
		JOIN user_devices d ON d.user_id = u.id AND d.revoked_at IS NULL
		WHERE ` + catalogChain + predicate + `)
		ORDER BY c.id, d.id`
	rows, err := s.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list endpoint device routes: %w", err)
	}
	defer rows.Close()
	out := map[int64][]DeviceChain{}
	for rows.Next() {
		var item DeviceChain
		if err := rows.Scan(&item.ChainID, &item.DeviceID, &item.UserID, &item.UserUUID, &item.PublicID, &item.Secret); err != nil {
			return nil, err
		}
		item.Device = UserDevice{ID: item.DeviceID, UserID: item.UserID, UserUUID: item.UserUUID,
			PublicID: item.PublicID, Secret: item.Secret}
		out[item.ChainID] = append(out[item.ChainID], item)
	}
	return out, rows.Err()
}

// CatalogServiceEndpointDeviceChains 返回 hy2 出口共享监听各链路的设备凭据输入：
// 与 CatalogServiceEndpointUsers 同口径（端到端 hy2 链的出口监听需按链路区分设备身份）。
func (s *Store) CatalogServiceEndpointDeviceChains(ctx context.Context, endpointID int64, now time.Time) ([]DeviceChain, error) {
	rows, err := s.conn.QueryContext(ctx, `SELECT DISTINCT c.id, d.id, d.user_id, u.uuid, d.public_id, d.secret
		FROM chains c
		JOIN users u ON `+activeCatalogUser+`
		JOIN user_devices d ON d.user_id = u.id AND d.revoked_at IS NULL
		WHERE `+catalogChain+` AND (
			(c.service_endpoint_id=? AND c.endpoint_id=0)
			OR EXISTS (SELECT 1 FROM chain_revisions r WHERE r.id=c.published_revision_id
				AND json_extract(r.snapshot,'$.service_endpoint_id')=?
				AND COALESCE(json_extract(r.snapshot,'$.endpoint_id'),0)=0)
		) ORDER BY c.id, d.id`, now.Unix(), now.Unix(), endpointID, endpointID)
	if err != nil {
		return nil, fmt.Errorf("list service endpoint device chains: %w", err)
	}
	defer rows.Close()
	out := []DeviceChain{}
	for rows.Next() {
		var item DeviceChain
		if err := rows.Scan(&item.ChainID, &item.DeviceID, &item.UserID, &item.UserUUID, &item.PublicID, &item.Secret); err != nil {
			return nil, err
		}
		item.Device = UserDevice{ID: item.DeviceID, UserID: item.UserID, UserUUID: item.UserUUID,
			PublicID: item.PublicID, Secret: item.Secret}
		out = append(out, item)
	}
	return out, rows.Err()
}
