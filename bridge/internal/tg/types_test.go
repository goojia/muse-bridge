package tg_test

import (
	"strings"
	"testing"

	"muse-bridge/internal/tg"
)

func TestMessageContentText(t *testing.T) {
	m := &tg.Message{Text: "你好"}
	text, kind, hint := m.Content()
	if text != "你好" || kind != "text" || hint != "你好" {
		t.Fatalf("纯文本归一不对: %q %q %q", text, kind, hint)
	}
}

func TestMessageContentPhotoWithCaption(t *testing.T) {
	m := &tg.Message{
		Caption: "看这张",
		Photo: []tg.PhotoSize{
			{FileID: "small", Width: 90, Height: 90},
			{FileID: "big", Width: 1280, Height: 720, FileSize: 5000},
		},
	}
	text, kind, hint := m.Content()
	if text != "看这张" || kind != "photo" || !strings.Contains(hint, "1280x720") {
		t.Fatalf("图片归一不对: %q %q %q", text, kind, hint)
	}
	media := m.Media()
	if media == nil || media.Type != "photo" || media.FileID != "big" {
		t.Fatalf("Media 应取最大的一张: %+v", media)
	}
}

func TestMessageContentVoiceAndDocument(t *testing.T) {
	voice := &tg.Message{Voice: &tg.Voice{FileID: "v1", Duration: 12}}
	if _, kind, hint := voice.Content(); kind != "voice" || !strings.Contains(hint, "12") {
		t.Fatalf("语音归一不对: %q %q", kind, hint)
	}
	doc := &tg.Message{Document: &tg.Document{FileID: "d1", FileName: "报告.pdf"}}
	if _, kind, hint := doc.Content(); kind != "document" || !strings.Contains(hint, "报告.pdf") {
		t.Fatalf("文件归一不对: %q %q", kind, hint)
	}
	if (&tg.Message{}).Media() != nil {
		t.Fatal("无媒体消息 Media 应为 nil")
	}
}

func TestParseMedia(t *testing.T) {
	if tg.ParseMedia("") != nil || tg.ParseMedia("not json") != nil {
		t.Fatal("空/坏 media_json 应返回 nil")
	}
	item := tg.ParseMedia(`{"type":"photo","file_id":"F1","width":800,"height":600}`)
	if item == nil || item.Type != "photo" || item.FileID != "F1" || item.Width != 800 {
		t.Fatalf("新格式解析不对: %+v", item)
	}
	legacy := tg.ParseMedia(`{"document":{"file_id":"D1","file_name":"a.txt"}}`)
	if legacy == nil || legacy.Type != "document" || legacy.FileName != "a.txt" {
		t.Fatalf("旧格式解析不对: %+v", legacy)
	}
}

func TestDisplayName(t *testing.T) {
	if (&tg.User{FirstName: "家", LastName: "陈"}).DisplayName() != "家 陈" {
		t.Fatal("姓名拼接不对")
	}
	if (&tg.User{Username: "goojia"}).DisplayName() != "goojia" {
		t.Fatal("只有用户名时应回退到用户名")
	}
	var nilUser *tg.User
	if nilUser.DisplayName() != "" {
		t.Fatal("nil 用户展示名应为空")
	}
}

func TestAPIErrorPermanentAndRetryAfter(t *testing.T) {
	if !tg.IsPermanent(&tg.APIError{Code: 403, Description: "bot was blocked"}) {
		t.Fatal("403 应视为永久错误")
	}
	if tg.IsPermanent(&tg.APIError{Code: 429, Description: "too many"}) {
		t.Fatal("429 不应视为永久错误")
	}
	if got := tg.RetryAfter(&tg.APIError{Code: 429, RetryAfter: 7}); got != 7 {
		t.Fatalf("RetryAfter 应透传 retry_after，实际 %d", got)
	}
}
