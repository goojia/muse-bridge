package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"muse-bridge/internal/store"
)

// ErrLeaseMismatch 表示租约不存在、已过期，或这条任务已被别人认领。
var ErrLeaseMismatch = errors.New("lease mismatch")

// ClaimedMessage 是认领成功的一条待办，附带回复所需的全部上下文。
type ClaimedMessage struct {
	JobID int64 `json:"job_id"`
	// Source 是 telegram 或 mcp。mcp 的回复不发 Telegram，直接回给 MCP 调用方。
	Source       string `json:"source"`
	MessageID    int64  `json:"message_id"`
	LeaseID      string `json:"lease_id"`
	ChatID       int64  `json:"chat_id"`
	ChatType     string `json:"chat_type"`
	ChatTitle    string `json:"chat_title"`
	TgMessageID  int64  `json:"tg_message_id"`
	FromID       int64  `json:"from_id"`
	FromUsername string `json:"from_username"`
	FromName     string `json:"from_name"`
	Text         string `json:"text"`
	ContentKind  string `json:"content_kind"`
	ContentHint  string `json:"content_hint"`
	ReplyToTgID  int64  `json:"reply_to_tg_id"`
	IsMention    bool   `json:"is_mention"`
	IsReplyToBot bool   `json:"is_reply_to_bot"`
	Attempts     int    `json:"attempts"`
	CreatedAt    int64  `json:"created_at"`
	// Media 是消息所带媒体的元数据，无媒体为 nil。
	Media *MediaInfo `json:"media,omitempty"`
}

// Queue 是任务队列的状态机。
//
// 全部租约逻辑只在这一个文件里实现，Webhook、长轮询、Muse API 和后台巡检
// 都调用同一份 Reap——v1 只有 /poll 会回收过期租约，而 /poll 又只在
// pending-count>0 时被调用，于是 agent 崩溃后消息永久卡在 processing。
type Queue struct {
	st        *store.Store
	leaseSecs int
}

// NewQueue 构造队列。leaseSecs 来自配置。
func NewQueue(st *store.Store, leaseSecs int) *Queue {
	if leaseSecs <= 0 {
		leaseSecs = 180
	}
	return &Queue{st: st, leaseSecs: leaseSecs}
}

// DefaultLeaseSeconds 返回配置的默认租约时长。
func (q *Queue) DefaultLeaseSeconds() int { return q.leaseSecs }

// Reap 清除已过期的租约与过期未取的 MCP 回复。
//
// 不保留聊天记录的代价：消息内容在认领时就已清除，租约过期无法重投，
// 只能把任务和文件一并删掉。Muse 认领后崩溃，这条消息就丢了——
// 这是"认领即清除"的明确取舍，靠租约时长和续租避免误杀。
func (q *Queue) Reap(ctx context.Context, now int64) (int, error) {
	var files []string
	var released int
	err := q.st.Tx(ctx, func(tx *sql.Tx) error {
		ids, err := queryIDs(ctx, tx,
			`SELECT id FROM jobs
			  WHERE (status='processing' AND claimed_at IS NOT NULL
			         AND claimed_at + lease_seconds < ?)
			     OR (mcp_reply_at > 0 AND mcp_reply_at < ?)`, now, now-3600)
		if err != nil {
			return err
		}
		for _, id := range ids {
			f, err := deleteJobTx(ctx, tx, id)
			if err != nil {
				return err
			}
			files = append(files, f...)
			released++
		}
		return nil
	})
	if err == nil {
		removeFiles(files)
	}
	return released, err
}

func queryIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteJobTx 删除任务及其消息行，返回待删的媒体文件路径。
func deleteJobTx(ctx context.Context, tx *sql.Tx, jobID int64) ([]string, error) {
	var messageID int64
	var mediaJSON, replyMediaJSON, msgMediaJSON string
	err := tx.QueryRowContext(ctx,
		`SELECT j.message_id, COALESCE(j.media_json,''), COALESCE(j.mcp_reply_media_json,''),
		        COALESCE(m.media_json,'')
		   FROM jobs j JOIN messages m ON m.id=j.message_id WHERE j.id=?`, jobID).
		Scan(&messageID, &mediaJSON, &replyMediaJSON, &msgMediaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, raw := range []string{mediaJSON, replyMediaJSON, msgMediaJSON} {
		if m := ParseMedia(raw); m != nil && m.LocalPath != "" {
			files = append(files, m.LocalPath)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id=?`, jobID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id=?`, messageID); err != nil {
		return nil, err
	}
	return files, nil
}

func removeFiles(files []string) {
	for _, f := range files {
		_ = os.Remove(f)
	}
}

// DeleteJob 删除任务、消息与媒体文件（MCP 回复交付后调用）。
func (q *Queue) DeleteJob(ctx context.Context, jobID int64) error {
	var files []string
	err := q.st.Tx(ctx, func(tx *sql.Tx) error {
		f, err := deleteJobTx(ctx, tx, jobID)
		files = f
		return err
	})
	if err == nil {
		removeFiles(files)
	}
	return err
}

// PendingCount 返回某座桥当前可认领的任务数。
func (q *Queue) PendingCount(ctx context.Context, bridgeID, now int64) (int, error) {
	var n int
	err := q.st.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE bridge_id=? AND status='pending' AND next_retry_at<=?`,
		bridgeID, now).Scan(&n)
	return n, err
}

// Claim 认领某座桥最早的一批待办，返回带租约的消息列表。
// 返回空列表表示没有可做的工作，不是错误。
func (q *Queue) Claim(ctx context.Context, bridgeID int64, limit, leaseSeconds, now int64) ([]ClaimedMessage, string, error) {
	if limit <= 0 {
		limit = 5
	}
	if limit > 50 {
		limit = 50
	}
	if leaseSeconds <= 0 {
		leaseSeconds = int64(q.leaseSecs)
	}
	if leaseSeconds < 30 {
		leaseSeconds = 30
	}
	if leaseSeconds > 900 {
		leaseSeconds = 900
	}
	leaseID := newLeaseID()

	var out []ClaimedMessage
	err := q.st.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM jobs
			  WHERE bridge_id=? AND status='pending' AND next_retry_at<=?
			  ORDER BY id LIMIT ?`, bridgeID, now, limit)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}

		// 逐条认领：带 status='pending' 守卫，避免与并发认领重复。
		for _, id := range ids {
			res, err := tx.ExecContext(ctx,
				`UPDATE jobs SET status='processing', lease_id=?, claimed_at=?,
				        lease_seconds=?, updated_at=?
				  WHERE id=? AND status='pending'`, leaseID, now, leaseSeconds, now, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			cm, err := loadClaimed(ctx, tx, id)
			if err != nil {
				return err
			}
			// 认领即清除：内容已经交给认领者，桥不再保留。
			// 只留下回复路由（chat/来源）和媒体引用（文件本体在 ack 前供下载，
			// ack 时删除）。认领者崩溃则消息丢失，不重投。
			if _, err := tx.ExecContext(ctx,
				`UPDATE jobs SET media_json=(SELECT media_json FROM messages WHERE id=?) WHERE id=?`,
				cm.MessageID, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE messages SET text='', content_kind='', content_hint=NULL,
				        sender_id=NULL, sender_name=NULL, sender_username=NULL,
				        media_json=NULL, tg_parts=NULL
				  WHERE id=?`, cm.MessageID); err != nil {
				return err
			}
			out = append(out, cm)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, leaseID, nil
}

func loadClaimed(ctx context.Context, tx *sql.Tx, jobID int64) (ClaimedMessage, error) {
	var cm ClaimedMessage
	var mediaJSON string
	err := tx.QueryRowContext(ctx,
		`SELECT j.id, j.message_id, j.attempts, j.lease_id, m.source,
		        m.tg_message_id, COALESCE(m.sender_id,0), COALESCE(m.sender_name,''),
		        m.text, m.content_kind, COALESCE(m.content_hint,''),
		        COALESCE(m.reply_to_tg_id,0), m.created_at, m.is_mention, m.is_reply_to_bot,
		        c.chat_id, c.chat_type, COALESCE(c.title,''), COALESCE(m.sender_username,''), COALESCE(m.media_json,'')
		   FROM jobs j
		   JOIN messages m ON m.id = j.message_id
		   JOIN conversations c ON c.id = m.conversation_id
		  WHERE j.id=?`, jobID).Scan(
		&cm.JobID, &cm.MessageID, &cm.Attempts, &cm.LeaseID, &cm.Source,
		&cm.TgMessageID, &cm.FromID, &cm.FromName,
		&cm.Text, &cm.ContentKind, &cm.ContentHint,
		&cm.ReplyToTgID, &cm.CreatedAt, &cm.IsMention, &cm.IsReplyToBot,
		&cm.ChatID, &cm.ChatType, &cm.ChatTitle, &cm.FromUsername, &mediaJSON)
	if err == nil {
		cm.Media = ParseMedia(mediaJSON)
	}
	return cm, err
}

// Extend 续租。返回 ErrLeaseMismatch 表示租约已失效。
func (q *Queue) Extend(ctx context.Context, jobID int64, leaseID string, leaseSeconds, now int64) error {
	if leaseSeconds < 30 {
		leaseSeconds = 30
	}
	if leaseSeconds > 900 {
		leaseSeconds = 900
	}
	res, err := q.st.DB().ExecContext(ctx,
		`UPDATE jobs SET claimed_at=?, lease_seconds=?, updated_at=?
		  WHERE id=? AND lease_id=? AND status='processing'`,
		now, leaseSeconds, now, jobID, leaseID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseMismatch
	}
	return nil
}

// Ack 标记完成并清除：任务、消息、媒体文件全部删除，不留记录。
//
// 例外是 MCP 来源且回复已定稿的任务：回复还要等调用方取走，
// 先标 done，交付后由 DeleteJob 清除（超时未取由 Reap 清除）。
func (q *Queue) Ack(ctx context.Context, jobID int64, leaseID string, now int64) error {
	var files []string
	err := q.st.Tx(ctx, func(tx *sql.Tx) error {
		var source string
		var mcpReplyAt int64
		err := tx.QueryRowContext(ctx,
			`SELECT m.source, j.mcp_reply_at FROM jobs j
			   JOIN messages m ON m.id=j.message_id
			  WHERE j.id=? AND j.lease_id=? AND j.status='processing'`,
			jobID, leaseID).Scan(&source, &mcpReplyAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseMismatch
		}
		if err != nil {
			return err
		}
		if source == "mcp" && mcpReplyAt > 0 {
			_, err := tx.ExecContext(ctx,
				`UPDATE jobs SET status='done', lease_id=NULL, claimed_at=NULL, updated_at=?
				  WHERE id=?`, now, jobID)
			return err
		}
		f, err := deleteJobTx(ctx, tx, jobID)
		files = f
		return err
	})
	if err == nil {
		removeFiles(files)
	}
	return err
}

// FailResult 描述一次失败的处置结果。
type FailResult struct {
	Status     string `json:"status"`
	Attempts   int    `json:"attempts"`
	RetryAfter int64  `json:"retry_in_sec"`
}

// Fail 记录失败并清除。内容认领时已清除，无法重试或进死信，
// 失败即丢弃：任务、消息、媒体文件全部删除。
func (q *Queue) Fail(ctx context.Context, jobID int64, leaseID, reason string, now int64) (FailResult, error) {
	var out FailResult
	var files []string
	err := q.st.Tx(ctx, func(tx *sql.Tx) error {
		var attempts int
		err := tx.QueryRowContext(ctx,
			`SELECT attempts FROM jobs WHERE id=? AND lease_id=? AND status='processing'`,
			jobID, leaseID).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseMismatch
		}
		if err != nil {
			return err
		}
		f, err := deleteJobTx(ctx, tx, jobID)
		if err != nil {
			return err
		}
		files = f
		out = FailResult{Status: "dead", Attempts: attempts + 1}
		return nil
	})
	if err == nil {
		removeFiles(files)
	}
	return out, err
}

func newLeaseID() string {
	return fmt.Sprintf("%x", time.Now().UnixNano()) + randomHex(16)
}
