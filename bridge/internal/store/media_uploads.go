package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
)

// CreateMediaUpload 登记一份先上传的媒体，返回它的 media_json 原样保存。
func (s *Store) CreateMediaUpload(ctx context.Context, id string, bridgeID int64, mediaJSON string, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO media_uploads (id, bridge_id, media_json, created_at) VALUES (?,?,?,?)`,
		id, bridgeID, mediaJSON, now)
	return err
}

// ClaimMediaUpload 取走一份上传的媒体（一次性）：校验归属桥、未用过、未过期，
// 成功后置 used_at。文件本体留在原地，由引用它的消息接管。
func (s *Store) ClaimMediaUpload(ctx context.Context, id string, bridgeID, now, maxAgeSeconds int64) (string, error) {
	var mediaJSON string
	var createdAt, usedAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT media_json, created_at, used_at FROM media_uploads WHERE id=? AND bridge_id=?`,
		id, bridgeID).Scan(&mediaJSON, &createdAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if usedAt > 0 || now-createdAt > maxAgeSeconds {
		return "", ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE media_uploads SET used_at=? WHERE id=? AND used_at=0`, now, id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return mediaJSON, nil
}

// CleanupMediaUploads 删除过期且未被引用的上传及其文件，返回清理数。
func (s *Store) CleanupMediaUploads(ctx context.Context, now, maxAgeSeconds int64) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, media_json FROM media_uploads WHERE used_at=0 AND created_at<?`,
		now-maxAgeSeconds)
	if err != nil {
		return 0, err
	}
	type item struct{ id, mediaJSON string }
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.mediaJSON); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, it := range items {
		var mj struct {
			LocalPath string `json:"local_path"`
		}
		if json.Unmarshal([]byte(it.mediaJSON), &mj) == nil && mj.LocalPath != "" {
			_ = os.Remove(mj.LocalPath)
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM media_uploads WHERE id=?`, it.id)
	}
	return len(items), nil
}
