package tg

import (
	"encoding/json"
	"strconv"
)

// Update 是 Telegram getUpdates / webhook 的最小载荷。
// 只保留桥会用到的字段，其余丢弃以节省带宽和内存。
type Update struct {
	UpdateID      int64    `json:"update_id"`
	Message       *Message `json:"message"`
	EditedMessage *Message `json:"edited_message"`
}

type Message struct {
	MessageID       int64       `json:"message_id"`
	From            *User       `json:"from"`
	Chat            Chat        `json:"chat"`
	Date            int64       `json:"date"`
	Text            string      `json:"text"`
	Caption         string      `json:"caption"`
	Entities        []Entity    `json:"entities"`
	CaptionEntities []Entity    `json:"caption_entities"`
	ReplyTo         *Message    `json:"reply_to_message"`
	Photo           []PhotoSize `json:"photo"`
	Voice           *Voice      `json:"voice"`
	Audio           *Audio      `json:"audio"`
	Video           *Video      `json:"video"`
	Document        *Document   `json:"document"`
	Sticker         *Sticker    `json:"sticker"`
}

type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// DisplayName 返回 "名 姓" 形式的展示名。
func (u *User) DisplayName() string {
	if u == nil {
		return ""
	}
	if u.FirstName == "" && u.LastName == "" {
		return u.Username
	}
	if u.LastName == "" {
		return u.FirstName
	}
	return u.FirstName + " " + u.LastName
}

type Chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

type Entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *User  `json:"user"`
}

type PhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type Voice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type Audio struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	Title    string `json:"title"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type Video struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type Sticker struct {
	FileID     string `json:"file_id"`
	Emoji      string `json:"emoji"`
	IsAnimated bool   `json:"is_animated"`
	FileSize   int64  `json:"file_size"`
}

// MediaItem 是归一后的媒体描述。一条 Telegram 消息一般只带一种媒体，
// 取最大的那张图 / 文件本体，供 /poll 的 media 字段与 /media/{id} 下载用。
type MediaItem struct {
	Type     string `json:"type"` // photo | video | document | voice | audio | sticker
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Duration int    `json:"duration,omitempty"`
}

// Media 返回这条消息携带的媒体（没有则 nil）。
func (m *Message) Media() *MediaItem {
	switch {
	case len(m.Photo) > 0:
		big := m.Photo[len(m.Photo)-1]
		return &MediaItem{Type: "photo", FileID: big.FileID,
			Width: big.Width, Height: big.Height, FileSize: big.FileSize}
	case m.Video != nil:
		return &MediaItem{Type: "video", FileID: m.Video.FileID,
			FileName: m.Video.FileName, MimeType: m.Video.MimeType, FileSize: m.Video.FileSize,
			Width: m.Video.Width, Height: m.Video.Height, Duration: m.Video.Duration}
	case m.Document != nil:
		return &MediaItem{Type: "document", FileID: m.Document.FileID,
			FileName: m.Document.FileName, MimeType: m.Document.MimeType, FileSize: m.Document.FileSize}
	case m.Voice != nil:
		return &MediaItem{Type: "voice", FileID: m.Voice.FileID,
			MimeType: m.Voice.MimeType, FileSize: m.Voice.FileSize, Duration: m.Voice.Duration}
	case m.Audio != nil:
		return &MediaItem{Type: "audio", FileID: m.Audio.FileID,
			FileName: m.Audio.FileName, MimeType: m.Audio.MimeType, FileSize: m.Audio.FileSize,
			Duration: m.Audio.Duration}
	case m.Sticker != nil:
		return &MediaItem{Type: "sticker", FileID: m.Sticker.FileID, FileSize: m.Sticker.FileSize}
	}
	return nil
}

// ParseMedia 把入库的 media_json 还原成 MediaItem。
// 兼容旧格式（{"photo":{"file_id":...}}）：老记录没有统一的 type 字段。
func ParseMedia(raw string) *MediaItem {
	if raw == "" {
		return nil
	}
	var item MediaItem
	if err := json.Unmarshal([]byte(raw), &item); err == nil && item.FileID != "" {
		return &item
	}
	var legacy map[string]struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MimeType string `json:"mime_type"`
		FileSize int64  `json:"file_size"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Duration int    `json:"duration"`
	}
	if err := json.Unmarshal([]byte(raw), &legacy); err != nil {
		return nil
	}
	for _, kind := range []string{"photo", "video", "document", "voice", "audio", "sticker"} {
		if v, ok := legacy[kind]; ok && v.FileID != "" {
			return &MediaItem{Type: kind, FileID: v.FileID, FileName: v.FileName,
				MimeType: v.MimeType, FileSize: v.FileSize,
				Width: v.Width, Height: v.Height, Duration: v.Duration}
		}
	}
	return nil
}

// Content 把消息归一成 "文本 + 类型 + 给模型看的可读描述"。
// 纯图片/语音这类没有文字的，描述里带占位说明，避免 agent 拿到空字符串发呆。
func (m *Message) Content() (text, kind, hint string) {
	text = m.Text
	kind = "text"
	if text == "" {
		text = m.Caption
	}
	if text != "" && m.Caption != "" {
		kind = "caption"
	}

	switch {
	case len(m.Photo) > 0:
		kind = "photo"
		w, h := 0, 0
		if n := len(m.Photo); n > 0 {
			w, h = m.Photo[n-1].Width, m.Photo[n-1].Height
		}
		hint = "[图片] " + strconv.Itoa(w) + "x" + strconv.Itoa(h)
		if text != "" {
			hint += "，配文：" + text
		}
		return text, kind, hint
	case m.Voice != nil:
		return text, "voice", "[语音] " + strconv.Itoa(m.Voice.Duration) + " 秒"
	case m.Audio != nil:
		return text, "audio", "[音频] " + m.Audio.Title
	case m.Video != nil:
		return text, "video", "[视频] " + strconv.Itoa(m.Video.Duration) + " 秒"
	case m.Document != nil:
		return text, "document", "[文件] " + m.Document.FileName
	case m.Sticker != nil:
		return text, "sticker", "[贴纸] " + m.Sticker.Emoji
	}
	hint = text
	return text, kind, hint
}
