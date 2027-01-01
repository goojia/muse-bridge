package domain

import (
	"encoding/json"
	"mime"
	"path/filepath"
	"strconv"
	"strings"

	"muse-bridge/internal/tg"
)

// MediaInfo 是一条消息所带媒体的元数据，存 messages.media_json。
//
// 文件本体不进数据库：Telegram 来的只存 file_id，Muse 要看时经
// GET /media/{消息id} 按需下载并缓存到磁盘；MCP 上传或 Muse 发出的
// 文件直接落盘，LocalPath 指向它。LocalPath 是服务器内部路径，
// 对外（/poll、MCP）一律不暴露，只给 download_path。
type MediaInfo struct {
	Kind         string `json:"kind"` // photo|video|document|audio|voice|animation|video_note|sticker
	FileID       string `json:"file_id,omitempty"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileName     string `json:"file_name,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Duration     int    `json:"duration,omitempty"`
	MediaGroupID string `json:"media_group_id,omitempty"`
	LocalPath    string `json:"local_path,omitempty"`
}

// Telegram Bot API 的硬限制：getFile 下载最大 20MB，
// sendPhoto 上传最大 10MB，其余 send* 上传最大 50MB。
const (
	MaxDownloadBytes = 20 << 20
	MaxPhotoBytes    = 10 << 20
	MaxUploadBytes   = 50 << 20
)

// Downloadable 表示这份媒体能不能经桥取到文件本体。
func (m *MediaInfo) Downloadable() bool {
	if m == nil {
		return false
	}
	if m.LocalPath != "" {
		return true
	}
	return m.FileID != "" && (m.FileSize == 0 || m.FileSize <= MaxDownloadBytes)
}

// Public 返回对外展示的媒体信息：去掉内部路径，换成下载路径。
func (m *MediaInfo) Public(messageID int64) map[string]any {
	if m == nil {
		return nil
	}
	out := map[string]any{
		"kind":         m.Kind,
		"downloadable": m.Downloadable(),
	}
	if m.FileName != "" {
		out["file_name"] = m.FileName
	}
	if m.MimeType != "" {
		out["mime_type"] = m.MimeType
	}
	if m.FileSize > 0 {
		out["file_size"] = m.FileSize
	}
	if m.Width > 0 {
		out["width"] = m.Width
	}
	if m.Height > 0 {
		out["height"] = m.Height
	}
	if m.Duration > 0 {
		out["duration"] = m.Duration
	}
	if m.MediaGroupID != "" {
		out["media_group_id"] = m.MediaGroupID
	}
	if m.Downloadable() {
		out["download_path"] = "/media/" + itoa(messageID)
	}
	return out
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// Marshal 序列化存库。
func (m *MediaInfo) Marshal() string {
	if m == nil {
		return ""
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// ParseMedia 解析 media_json，兼容 v2.4 及以前的嵌套格式
// （{"photo":{"file_id":...}}），老消息也能下载。
func ParseMedia(raw string) *MediaInfo {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var flat MediaInfo
	if err := json.Unmarshal([]byte(raw), &flat); err == nil && flat.Kind != "" {
		return &flat
	}
	var nested map[string]struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Duration int    `json:"duration"`
		Emoji    string `json:"emoji"`
	}
	if err := json.Unmarshal([]byte(raw), &nested); err != nil {
		return nil
	}
	for kind, v := range nested {
		if v.FileID == "" {
			continue
		}
		return &MediaInfo{
			Kind: kind, FileID: v.FileID, FileName: v.FileName,
			Width: v.Width, Height: v.Height, Duration: v.Duration,
		}
	}
	return nil
}

// mediaFromTelegram 从一条 Telegram 消息提取媒体元数据，没有媒体返回 nil。
func mediaFromTelegram(m *tg.Message) *MediaInfo {
	switch {
	case len(m.Photo) > 0:
		big := m.Photo[len(m.Photo)-1]
		return &MediaInfo{
			Kind: "photo", FileID: big.FileID, FileUniqueID: big.FileUniqueID,
			MimeType: "image/jpeg", FileSize: big.FileSize,
			Width: big.Width, Height: big.Height, MediaGroupID: m.MediaGroupID,
		}
	case m.Video != nil:
		return &MediaInfo{
			Kind: "video", FileID: m.Video.FileID, FileUniqueID: m.Video.FileUniqueID,
			FileName: m.Video.FileName, MimeType: m.Video.MimeType, FileSize: m.Video.FileSize,
			Width: m.Video.Width, Height: m.Video.Height, Duration: m.Video.Duration,
			MediaGroupID: m.MediaGroupID,
		}
	case m.Animation != nil:
		return &MediaInfo{
			Kind: "animation", FileID: m.Animation.FileID, FileUniqueID: m.Animation.FileUniqueID,
			FileName: m.Animation.FileName, MimeType: m.Animation.MimeType, FileSize: m.Animation.FileSize,
			Width: m.Animation.Width, Height: m.Animation.Height, Duration: m.Animation.Duration,
			MediaGroupID: m.MediaGroupID,
		}
	case m.VideoNote != nil:
		return &MediaInfo{
			Kind: "video_note", FileID: m.VideoNote.FileID, FileUniqueID: m.VideoNote.FileUniqueID,
			MimeType: "video/mp4", FileSize: m.VideoNote.FileSize,
			Width: m.VideoNote.Length, Height: m.VideoNote.Length, Duration: m.VideoNote.Duration,
		}
	case m.Document != nil:
		return &MediaInfo{
			Kind: "document", FileID: m.Document.FileID, FileUniqueID: m.Document.FileUniqueID,
			FileName: m.Document.FileName, MimeType: m.Document.MimeType, FileSize: m.Document.FileSize,
			MediaGroupID: m.MediaGroupID,
		}
	case m.Audio != nil:
		return &MediaInfo{
			Kind: "audio", FileID: m.Audio.FileID, FileUniqueID: m.Audio.FileUniqueID,
			MimeType: m.Audio.MimeType, FileSize: m.Audio.FileSize, Duration: m.Audio.Duration,
		}
	case m.Voice != nil:
		return &MediaInfo{
			Kind: "voice", FileID: m.Voice.FileID, FileUniqueID: m.Voice.FileUniqueID,
			MimeType: m.Voice.MimeType, FileSize: m.Voice.FileSize, Duration: m.Voice.Duration,
		}
	case m.Sticker != nil:
		return &MediaInfo{
			Kind: "sticker", FileID: m.Sticker.FileID, FileUniqueID: m.Sticker.FileUniqueID,
			FileSize: m.Sticker.FileSize, Width: m.Sticker.Width, Height: m.Sticker.Height,
		}
	}
	return nil
}

// DetectMediaKind 按 mime / 文件名判断发送时用哪种 send*。
// 想原样发文件（不压缩）时调用方显式传 kind=document 覆盖。
func DetectMediaKind(mimeType, filename string) string {
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	if mt == "" || mt == "application/octet-stream" {
		if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); byExt != "" {
			mt = byExt
		}
	}
	switch {
	case mt == "image/gif":
		return "animation"
	case strings.HasPrefix(mt, "image/"):
		return "photo"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case mt == "audio/ogg" || mt == "audio/opus":
		return "voice"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	default:
		return "document"
	}
}

// ValidMediaKind 判断 kind 是否为可发送的媒体类型。
func ValidMediaKind(kind string) bool {
	switch kind {
	case "photo", "video", "document", "audio", "voice", "animation", "video_note":
		return true
	}
	return false
}

// MediaExt 给缓存文件挑扩展名：优先原文件名，其次 mime。
func MediaExt(m *MediaInfo) string {
	if m == nil {
		return ""
	}
	if ext := strings.ToLower(filepath.Ext(m.FileName)); ext != "" && len(ext) <= 10 {
		return ext
	}
	switch m.MimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "application/pdf":
		return ".pdf"
	}
	if exts, err := mime.ExtensionsByType(m.MimeType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	switch m.Kind {
	case "photo":
		return ".jpg"
	case "video", "animation", "video_note":
		return ".mp4"
	case "voice":
		return ".ogg"
	case "sticker":
		return ".webp"
	}
	return ""
}

// DefaultFileName 给没有文件名的媒体起一个下载文件名。
func DefaultFileName(m *MediaInfo, messageID int64) string {
	if m != nil && m.FileName != "" {
		return SanitizeFileName(m.FileName)
	}
	kind := "file"
	if m != nil && m.Kind != "" {
		kind = m.Kind
	}
	return kind + "-" + itoa(messageID) + MediaExt(m)
}

// SanitizeFileName 去掉路径分隔符等危险字符，文件名只作展示/下载名。
func SanitizeFileName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	replacer := strings.NewReplacer("/", "_", "\\", "_", "\x00", "", "\"", "_", "\r", "_", "\n", "_")
	name = replacer.Replace(name)
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	if r := []rune(name); len(r) > 120 {
		name = string(r[:120])
	}
	return name
}
