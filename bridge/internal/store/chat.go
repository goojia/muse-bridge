package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Conversation 是一段对话（私聊或群）。
type Conversation struct {
	ID            int64
	BridgeID      int64
	ChatID        int64
	ChatType      string
	Title         string
	LastMessageAt int64
	CreatedAt     int64
}

// Inbound 是一条待入库的入站消息。
type Inbound struct {
	BridgeID       int64
	ChatID         int64
	ChatType       string
	ChatTitle      string
	Direction      string // 固定 in
	Source         string // telegram（默认）或 mcp
	TgMessageID    int64
	ReplyToTgID    int64
	SenderID       int64
	SenderName     string
	SenderUsername string
	Text           string
	ContentKind    string
	ContentHint    string
	MediaJSON      string
	UpdateID       int64
	IsMention      bool
	IsReplyToBot   bool
	NeedsReply     bool
	ReplyReason    string
	RawJSON        string
	CreatedAt      int64
}

// IngestInbound 在一个事务里完成三件事：定位/创建会话、写入消息、按需建任务。
//
// 幂等：同一座桥的同一个 update_id 只会入队一次，靠部分唯一索引兜底，
// 而不是 v1 的 INSERT OR IGNORE——后者会把 NOT NULL 失败也一并吞掉，
// 表现为"消息被当成重复而静默丢失"。
func (s *Store) IngestInbound(ctx context.Context, in *Inbound, now int64) (messageID, jobID int64, created bool, err error) {
	if in.Source == "" {
		in.Source = "telegram"
	}
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		var convID int64
		err := tx.QueryRowContext(ctx,
			`INSERT INTO conversations (bridge_id, chat_id, chat_type, title, last_message_at, created_at)
			 VALUES (?,?,?,?,?,?)
			 ON CONFLICT(bridge_id, chat_id) DO UPDATE SET
			   last_message_at = excluded.last_message_at,
			   title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE conversations.title END,
			   chat_type = excluded.chat_type
			 RETURNING id`,
			in.BridgeID, in.ChatID, in.ChatType, in.ChatTitle, in.CreatedAt, now).Scan(&convID)
		if err != nil {
			return err
		}

		err = tx.QueryRowContext(ctx,
			`INSERT INTO messages (bridge_id, conversation_id, direction, source, tg_message_id, reply_to_tg_id,
			                       sender_id, sender_name, sender_username, text, content_kind, content_hint,
			                       media_json, update_id, is_mention, is_reply_to_bot, needs_reply,
			                       reply_reason, raw_json, created_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			 RETURNING id`,
			in.BridgeID, convID, "in", in.Source, in.TgMessageID, nullInt(in.ReplyToTgID),
			nullInt(in.SenderID), in.SenderName, in.SenderUsername, in.Text, in.ContentKind, in.ContentHint,
			nullStr(in.MediaJSON), nullInt(in.UpdateID), boolInt(in.IsMention), boolInt(in.IsReplyToBot),
			boolInt(in.NeedsReply), in.ReplyReason, nullStr(in.RawJSON), in.CreatedAt).Scan(&messageID)
		if err != nil {
			if isUniqueViolation(err) {
				// 重复投递：返回已存在的那条，调用方按"未新建"处理。
				created = false
				if err := tx.QueryRowContext(ctx,
					`SELECT id FROM messages WHERE bridge_id=? AND update_id=?`,
					in.BridgeID, in.UpdateID).Scan(&messageID); err != nil {
					return err
				}
				// 重复投递也要把已存在的 job id 带回去，调用方等回复靠它。
				err := tx.QueryRowContext(ctx,
					`SELECT id FROM jobs WHERE message_id=?`, messageID).Scan(&jobID)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			return err
		}
		created = true

		if in.NeedsReply {
			if err := tx.QueryRowContext(ctx,
				`INSERT INTO jobs (message_id, bridge_id, status, created_at, updated_at)
				 VALUES (?,?,'pending',?,?)
				 ON CONFLICT(message_id) DO UPDATE SET message_id=excluded.message_id
				 RETURNING id`,
				messageID, in.BridgeID, now, now).Scan(&jobID); err != nil {
				return err
			}
		}
		return nil
	})
	return messageID, jobID, created, err
}

// MessageMedia 是一条消息的媒体信息（下载接口用）。
type MessageMedia struct {
	MessageID int64
	BridgeID  int64
	Direction string
	Source    string
	Kind      string
	MediaJSON string
}

// GetMessageMedia 按消息 id 取媒体信息。
func (s *Store) GetMessageMedia(ctx context.Context, messageID int64) (*MessageMedia, error) {
	var m MessageMedia
	// 认领后 media_json 转移到 jobs 上（消息内容已清除），两处都查。
	err := s.db.QueryRowContext(ctx,
		`SELECT m.id, m.bridge_id, m.direction, m.source, m.content_kind,
		        COALESCE(j.media_json, m.media_json, '')
		   FROM messages m LEFT JOIN jobs j ON j.message_id=m.id
		  WHERE m.id=?`, messageID).Scan(
		&m.MessageID, &m.BridgeID, &m.Direction, &m.Source, &m.Kind, &m.MediaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// UpdateMessageMedia 回写 media_json（下载缓存落盘后记 local_path 用）。
// 认领后媒体引用在 jobs 上，优先写那里，ack 删除任务时才能带走缓存文件。
func (s *Store) UpdateMessageMedia(ctx context.Context, messageID int64, mediaJSON string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET media_json=? WHERE message_id=?`, mediaJSON, messageID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE messages SET media_json=? WHERE id=?`, mediaJSON, messageID)
	return err
}

func (s *Store) insertOutbound(ctx context.Context, bridgeID, convID, tgMessageID, replyTo int64,
	text, kind, partsJSON, idempotencyKey, source, senderName string, now int64) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (bridge_id, conversation_id, direction, source, tg_message_id, reply_to_tg_id,
		                       sender_name, text, content_kind, tg_parts, idempotency_key, created_at)
		 VALUES (?,?,'out',?,?,?,?,?,?,?,?,?)`,
		bridgeID, convID, source, nullInt(tgMessageID), nullInt(replyTo),
		senderName, text, kind, nullStr(partsJSON), nullStr(idempotencyKey), now)
	if err != nil {
		return 0, err
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE conversations SET last_message_at=? WHERE id=?`, now, convID)
	return res.LastInsertId()
}

// ConversationByChat 找某座桥下某个 chat 的会话。
func (s *Store) ConversationByChat(ctx context.Context, bridgeID, chatID int64) (*Conversation, error) {
	var c Conversation
	err := s.db.QueryRowContext(ctx,
		`SELECT id, bridge_id, chat_id, chat_type, COALESCE(title,''), last_message_at, created_at
		   FROM conversations WHERE bridge_id=? AND chat_id=?`, bridgeID, chatID).Scan(
		&c.ID, &c.BridgeID, &c.ChatID, &c.ChatType, &c.Title, &c.LastMessageAt, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// StatusCounts 返回某座桥的任务状态分布。
func (s *Store) StatusCounts(ctx context.Context, bridgeID int64) (map[string]int, error) {
	q := `SELECT status, COUNT(*) FROM jobs`
	args := []any{}
	if bridgeID > 0 {
		q += ` WHERE bridge_id=?`
		args = append(args, bridgeID)
	}
	q += ` GROUP BY status`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ReferencedMediaPaths 返回所有仍被引用的媒体文件本地路径
// （待处理消息、处理中任务、MCP 回复、未用上传），启动清理孤儿文件用。
func (s *Store) ReferencedMediaPaths(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	for _, q := range []string{
		`SELECT COALESCE(media_json,'') FROM messages WHERE media_json IS NOT NULL`,
		`SELECT COALESCE(media_json,'') FROM jobs WHERE media_json IS NOT NULL`,
		`SELECT COALESCE(mcp_reply_media_json,'') FROM jobs WHERE mcp_reply_media_json IS NOT NULL`,
		`SELECT COALESCE(media_json,'') FROM media_uploads`,
	} {
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			var m struct {
				LocalPath string `json:"local_path"`
			}
			if json.Unmarshal([]byte(raw), &m) == nil && m.LocalPath != "" {
				out[m.LocalPath] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
