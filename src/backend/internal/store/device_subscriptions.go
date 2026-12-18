package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DeviceSubscriptionMeta 是设备专属订阅当前发布指针的元数据（跳过无变化发布用）。
type DeviceSubscriptionMeta struct {
	Revision    int64
	SourceSHA   string
	GeneratedAt time.Time
}

// PublishDeviceSubscriptionSnapshot 原子发布一台设备的完整订阅快照：文件与规则
// 在同一事务内写入并切换发布指针，任何失败回滚到上一修订。仅保留最近两条快照。
func (s *Store) PublishDeviceSubscriptionSnapshot(
	ctx context.Context,
	deviceID int64,
	sourceLabel, sourceSHA, baseURL string,
	files map[string]SubscriptionFile,
	rules []SubscriptionRuleFile,
	warnings []string,
) (SubscriptionSnapshotStatus, error) {
	if deviceID <= 0 {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("invalid device id")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	defer tx.Rollback()
	var revoked sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT revoked_at FROM user_devices WHERE id = ?`, deviceID).Scan(&revoked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SubscriptionSnapshotStatus{}, ErrNotFound
		}
		return SubscriptionSnapshotStatus{}, err
	}
	if revoked.Valid {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("%w: device revoked", ErrNotFound)
	}
	warningsJSON := ""
	if len(warnings) > 0 {
		encoded, err := json.Marshal(warnings)
		if err != nil {
			return SubscriptionSnapshotStatus{}, err
		}
		warningsJSON = string(encoded)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) + 1 FROM device_subscription_snapshots WHERE device_id = ?`,
		deviceID).Scan(&revision); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO device_subscription_snapshots
		(device_id, revision, source_label, source_sha256, warnings, base_url) VALUES (?, ?, ?, ?, ?, ?)`,
		deviceID, revision, sourceLabel, sourceSHA, warningsJSON, baseURL)
	if err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("insert device subscription snapshot: %w", err)
	}
	snapshotID, err := res.LastInsertId()
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	for format, file := range files {
		digest, err := insertSubscriptionContentBlobTx(ctx, tx, file.Content)
		if err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("store %s device subscription blob: %w", format, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO device_subscription_files
			(snapshot_id, format, content_type, content, content_sha256) VALUES (?, ?, ?, X'', ?)`,
			snapshotID, format, file.ContentType, digest); err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("insert %s device subscription file: %w", format, err)
		}
	}
	for _, rule := range rules {
		digest, err := insertSubscriptionContentBlobTx(ctx, tx, rule.Content)
		if err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("store %s/%s device subscription rule blob: %w", rule.Format, rule.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO device_subscription_rule_files
			(snapshot_id, name, format, source_sha256, content_type, content, content_sha256)
			VALUES (?, ?, ?, ?, ?, X'', ?)`,
			snapshotID, rule.Name, rule.Format, rule.SourceSHA256, rule.ContentType, digest); err != nil {
			return SubscriptionSnapshotStatus{}, fmt.Errorf("insert %s/%s device subscription rule: %w", rule.Format, rule.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO published_device_subscription_snapshots
		(device_id, snapshot_id, published_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(device_id) DO UPDATE SET snapshot_id=excluded.snapshot_id, published_at=CURRENT_TIMESTAMP`,
		deviceID, snapshotID); err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("publish device subscription snapshot: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE user_devices SET generation_status='ready', generation_error='',
		updated_at=CURRENT_TIMESTAMP WHERE id = ?`, deviceID); err != nil {
		return SubscriptionSnapshotStatus{}, fmt.Errorf("mark device subscription ready: %w", err)
	}
	candidates, err := deviceSubscriptionBlobCandidatesTx(ctx, tx, deviceID, snapshotID, revision-1)
	if err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_subscription_rule_files WHERE snapshot_id IN
		(SELECT id FROM device_subscription_snapshots WHERE device_id = ? AND id != ? AND revision < ?)`,
		deviceID, snapshotID, revision-1); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_subscription_files WHERE
		snapshot_id IN (SELECT id FROM device_subscription_snapshots WHERE device_id = ? AND id != ? AND revision < ?)`,
		deviceID, snapshotID, revision-1); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_subscription_snapshots
		WHERE device_id = ? AND id != ? AND revision < ?`, deviceID, snapshotID, revision-1); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if err := pruneCandidateSubscriptionBlobsTx(ctx, tx, candidates); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	if err := tx.Commit(); err != nil {
		return SubscriptionSnapshotStatus{}, err
	}
	now := time.Now().UTC()
	return SubscriptionSnapshotStatus{
		Status: SubscriptionGenerationReady, Revision: revision, SourceLabel: sourceLabel, GeneratedAt: &now,
	}, nil
}

func deviceSubscriptionBlobCandidatesTx(ctx context.Context, tx sqlTx, deviceID, snapshotID, staleBefore int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT content_sha256 FROM (
		SELECT content_sha256 FROM device_subscription_files
			WHERE content_sha256 != '' AND snapshot_id IN
				(SELECT id FROM device_subscription_snapshots WHERE device_id = ? AND id != ? AND revision < ?)
		UNION
		SELECT content_sha256 FROM device_subscription_rule_files
			WHERE content_sha256 != '' AND snapshot_id IN
				(SELECT id FROM device_subscription_snapshots WHERE device_id = ? AND id != ? AND revision < ?)
	)`, deviceID, snapshotID, staleBefore, deviceID, snapshotID, staleBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, err
		}
		candidates = append(candidates, digest)
	}
	return candidates, rows.Err()
}

// DeviceSubscriptionMeta 读取设备当前发布指针元数据；未发布返回 ok=false。
func (s *Store) DeviceSubscriptionMeta(ctx context.Context, deviceID int64) (DeviceSubscriptionMeta, bool, error) {
	var meta DeviceSubscriptionMeta
	err := s.conn.QueryRowContext(ctx, `SELECT sn.revision, sn.source_sha256, sn.generated_at
		FROM published_device_subscription_snapshots p
		JOIN device_subscription_snapshots sn ON sn.id = p.snapshot_id WHERE p.device_id = ?`, deviceID).
		Scan(&meta.Revision, &meta.SourceSHA, &meta.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceSubscriptionMeta{}, false, nil
	}
	if err != nil {
		return DeviceSubscriptionMeta{}, false, fmt.Errorf("query device subscription meta: %w", err)
	}
	return meta, true, nil
}

// PublishedDeviceSubscriptionFile 读取设备当前发布快照中指定格式的文件。
func (s *Store) PublishedDeviceSubscriptionFile(ctx context.Context, deviceID int64, format string) (SubscriptionFile, error) {
	var file SubscriptionFile
	var warningsJSON string
	var contentSHA string
	var blobSHA sql.NullString
	err := s.conn.QueryRowContext(ctx, `SELECT f.snapshot_id, sn.revision, f.format, f.content_type,
		CASE WHEN f.content_sha256 != '' THEN b.content ELSE f.content END,
		f.content_sha256, b.sha256, COALESCE(sn.warnings, ''), sn.generated_at
		FROM published_device_subscription_snapshots p
		JOIN device_subscription_snapshots sn ON sn.id = p.snapshot_id
		JOIN device_subscription_files f ON f.snapshot_id = sn.id
		LEFT JOIN subscription_content_blobs b ON b.sha256 = f.content_sha256
		WHERE p.device_id = ? AND f.format = ?`, deviceID, format).Scan(
		&file.SnapshotID, &file.Revision, &file.Format, &file.ContentType, &file.Content,
		&contentSHA, &blobSHA, &warningsJSON, &file.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriptionFile{}, ErrNotFound
	}
	if err != nil {
		return SubscriptionFile{}, fmt.Errorf("query published device subscription file: %w", err)
	}
	if contentSHA != "" && !blobSHA.Valid {
		return SubscriptionFile{}, fmt.Errorf("device subscription content blob %s is missing", contentSHA)
	}
	if warningsJSON != "" {
		_ = json.Unmarshal([]byte(warningsJSON), &file.Warnings)
	}
	return file, nil
}

// PublishedDeviceSubscriptionRuleFile 读取设备当前发布快照的规则制品文件。
func (s *Store) PublishedDeviceSubscriptionRuleFile(
	ctx context.Context, deviceID int64, version, format, name string,
) (SubscriptionRuleFile, error) {
	var file SubscriptionRuleFile
	var contentSHA string
	var blobSHA sql.NullString
	err := s.conn.QueryRowContext(ctx, `SELECT rf.snapshot_id, sn.revision, rf.name, rf.format,
		rf.source_sha256, rf.content_type,
		CASE WHEN rf.content_sha256 != '' THEN b.content ELSE rf.content END,
		rf.content_sha256, b.sha256, sn.generated_at FROM published_device_subscription_snapshots p
		JOIN device_subscription_snapshots sn ON sn.id = p.snapshot_id
		JOIN device_subscription_rule_files rf ON rf.snapshot_id = sn.id
		LEFT JOIN subscription_content_blobs b ON b.sha256 = rf.content_sha256
		WHERE p.device_id = ? AND rf.source_sha256 = ? AND rf.format = ? AND rf.name = ?`, deviceID, version, format, name).
		Scan(&file.SnapshotID, &file.Revision, &file.Name, &file.Format, &file.SourceSHA256,
			&file.ContentType, &file.Content, &contentSHA, &blobSHA, &file.GeneratedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriptionRuleFile{}, ErrNotFound
	}
	if err != nil {
		return SubscriptionRuleFile{}, fmt.Errorf("query device subscription rule file: %w", err)
	}
	if contentSHA != "" && !blobSHA.Valid {
		return SubscriptionRuleFile{}, fmt.Errorf("device subscription rule content blob %s is missing", contentSHA)
	}
	return file, nil
}

// DeleteDeviceSubscriptionSnapshots 清空某设备的全部订阅快照与发布指针（撤销设备时
// 调用，避免已下发的密码学内容残留）；候选 blob 引用计数归零后回收。
func (s *Store) DeleteDeviceSubscriptionSnapshots(ctx context.Context, deviceID int64) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT content_sha256 FROM device_subscription_files
		WHERE content_sha256 != '' AND snapshot_id IN
			(SELECT id FROM device_subscription_snapshots WHERE device_id = ?)
		UNION SELECT content_sha256 FROM device_subscription_rule_files
		WHERE content_sha256 != '' AND snapshot_id IN
			(SELECT id FROM device_subscription_snapshots WHERE device_id = ?)`, deviceID, deviceID)
	if err != nil {
		return err
	}
	var candidates []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, digest)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, q := range []string{
		`DELETE FROM device_subscription_rule_files WHERE snapshot_id IN
			(SELECT id FROM device_subscription_snapshots WHERE device_id = ?)`,
		`DELETE FROM device_subscription_files WHERE snapshot_id IN
			(SELECT id FROM device_subscription_snapshots WHERE device_id = ?)`,
		`DELETE FROM published_device_subscription_snapshots WHERE device_id = ?`,
		`DELETE FROM device_subscription_snapshots WHERE device_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, deviceID); err != nil {
			return err
		}
	}
	if err := pruneCandidateSubscriptionBlobsTx(ctx, tx, candidates); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateDeviceSubscriptionTokens 更新设备订阅令牌（用户主令牌重置时轮换）。
func (s *Store) UpdateDeviceSubscriptionTokens(ctx context.Context, updates map[int64]string) error {
	if len(updates) == 0 {
		return nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for deviceID, token := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE user_devices SET sub_token = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND revoked_at IS NULL`, token, deviceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// pruneDeviceSubscriptionCandidates lists blob digests referenced by device snapshot
// rows being deleted for a user (used by DeleteUser cleanup).
func userDeviceBlobCandidatesTx(ctx context.Context, tx sqlTx, userID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT content_sha256 FROM device_subscription_files
		WHERE content_sha256 != '' AND snapshot_id IN
			(SELECT ds.id FROM device_subscription_snapshots ds
				JOIN user_devices d ON d.id = ds.device_id WHERE d.user_id = ?)
		UNION SELECT content_sha256 FROM device_subscription_rule_files
		WHERE content_sha256 != '' AND snapshot_id IN
			(SELECT ds.id FROM device_subscription_snapshots ds
				JOIN user_devices d ON d.id = ds.device_id WHERE d.user_id = ?)`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, err
		}
		candidates = append(candidates, digest)
	}
	return candidates, rows.Err()
}

// Ensure unused import guard for strings (kept for future query building).
var _ = strings.TrimSpace
