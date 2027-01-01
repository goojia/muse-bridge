package domain

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"muse-bridge/internal/store"
	"muse-bridge/internal/tg"
)

// SaveMediaFile 把一份媒体文件落盘到 MediaDir/<bridgeID>/ 下，返回路径。
//
// 文件名用随机前缀 + 清洗过的原名：原名只作辨认，防重名覆盖和路径穿越。
func (s *Service) SaveMediaFile(bridgeID int64, filename string, data []byte) (string, error) {
	dir := s.MediaDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "muse-bridge-media")
	}
	dir = filepath.Join(dir, itoa(bridgeID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, randomHex(8)+"-"+SanitizeFileName(filename))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// MediaUpload 是一次媒体发送的输入。
type MediaUpload struct {
	Kind     string // 空 = 按 mime/文件名自动判断
	FileName string
	MimeType string
	Data     []byte
	Caption  string
}

// SendMediaReply 发送一份媒体：作为某条任务的回复（jobID>0，需租约），
// 或主动发到已有会话（jobID=0 且 chatID!=0）。
//
// 去向和文本回复一致：Telegram 任务经 sendPhoto/sendVideo/sendDocument 等
// 发出；MCP 任务不碰 Telegram，文件落盘后由 MCP 调用方取走（图片内联返回）。
// 媒体发送即定稿：成功后自动 ack（autoAck 只对 Telegram 任务有意义，
// MCP 任务和文本回复一样强制 ack）。
func (s *Service) SendMediaReply(ctx context.Context, b *store.Bridge,
	jobID int64, leaseID string, chatID int64, up MediaUpload, parseMode string, autoAck bool) (*ReplyResult, error) {
	if len(up.Data) == 0 {
		return nil, fmt.Errorf("文件为空")
	}
	kind := up.Kind
	if kind == "" {
		kind = DetectMediaKind(up.MimeType, up.FileName)
	}
	if !ValidMediaKind(kind) {
		return nil, fmt.Errorf("kind 只能是 photo/video/document/audio/voice/animation/video_note")
	}
	if kind == "photo" && int64(len(up.Data)) > MaxPhotoBytes {
		return nil, fmt.Errorf("图片超过 Telegram 的 10MB 上限，改用 kind=document 原样发送")
	}
	if int64(len(up.Data)) > MaxUploadBytes {
		return nil, fmt.Errorf("文件超过 Telegram 机器人发送的 50MB 上限")
	}
	filename := SanitizeFileName(up.FileName)
	if filename == "file" {
		filename = DefaultFileName(&MediaInfo{Kind: kind, MimeType: up.MimeType}, 0)
	}
	media := &MediaInfo{
		Kind: kind, FileName: filename, MimeType: up.MimeType,
		FileSize: int64(len(up.Data)),
	}
	now := s.Now()

	// 主动发送：没有任务上下文，只认已有会话，避免凭空给陌生 chat 发东西。
	if jobID == 0 {
		if chatID == 0 {
			return nil, fmt.Errorf("需要 id（任务）或 chat_id（主动发送）")
		}
		conv, err := s.Store.ConversationByChat(ctx, b.ID, chatID)
		if err != nil {
			return nil, store.ErrNotFound
		}
		return s.sendMediaTelegram(ctx, b, conv.ID, chatID, 0, media, up, parseMode, now)
	}

	job, err := s.Store.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if job.BridgeID != b.ID {
		return nil, store.ErrNotFound
	}
	if job.Status != "processing" || job.LeaseID != leaseID {
		return nil, ErrLeaseMismatch
	}

	if job.Source == "mcp" {
		path, err := s.SaveMediaFile(b.ID, filename, up.Data)
		if err != nil {
			return nil, err
		}
		media.LocalPath = path
		caption := up.Caption
		if strings.TrimSpace(caption) == "" {
			caption = mediaHint(media, "")
		}
		msgID, err := s.Store.InsertOutboundMedia(ctx, b.ID, job.ConversationID, 0, 0,
			caption, kind, media.Marshal(), "mcp", now)
		if err != nil {
			return nil, err
		}
		if err := s.Store.SetMcpReplyMedia(ctx, job.JobID, caption, msgID, now); err != nil {
			return nil, err
		}
		res := &ReplyResult{Source: "mcp", Parts: 1}
		if err := s.Queue.Ack(ctx, job.JobID, leaseID, now); err != nil {
			return res, err
		}
		return res, nil
	}

	res, err := s.sendMediaTelegram(ctx, b, job.ConversationID, job.ChatID,
		job.TgMessageID, media, up, parseMode, now)
	if err != nil {
		return nil, err
	}
	if autoAck {
		if err := s.Queue.Ack(ctx, job.JobID, leaseID, now); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (s *Service) sendMediaTelegram(ctx context.Context, b *store.Bridge,
	convID, chatID, replyTo int64, media *MediaInfo, up MediaUpload, parseMode string, now int64) (*ReplyResult, error) {
	client, err := s.Client(ctx, b)
	if err != nil {
		return nil, err
	}
	if parseMode == "Markdown" {
		up.Caption = normalizeLegacyMarkdown(up.Caption)
	}
	sent, err := callWithRetry(ctx, func() (*tg.SentMessage, error) {
		return client.SendMedia(ctx, chatID, media.Kind, media.FileName, up.MimeType,
			bytes.NewReader(up.Data), up.Caption, replyTo, parseMode)
	})
	if err != nil {
		// caption 解析失败退回纯文本，和文本回复同一策略。
		if parseMode != "" && isParseError(err) {
			sent, err = client.SendMedia(ctx, chatID, media.Kind, media.FileName, up.MimeType,
				bytes.NewReader(up.Data), up.Caption, replyTo, "")
		}
		if err != nil {
			return nil, err
		}
	}
	media.FileID = sent.MediaFileID
	if _, err := s.Store.InsertOutboundMedia(ctx, b.ID, convID, sent.MessageID, replyTo,
		up.Caption, media.Kind, media.Marshal(), "telegram", now); err != nil {
		return nil, err
	}
	return &ReplyResult{
		Source: "telegram", TgMessageID: sent.MessageID, Parts: 1,
		SentIDs: []int64{sent.MessageID},
	}, nil
}
