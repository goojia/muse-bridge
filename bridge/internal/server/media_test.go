package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const mediaUpdate = `{
  "update_id": 2001,
  "message": {
    "message_id": 8,
    "from": {"id": 999, "is_bot": false, "first_name": "家"},
    "chat": {"id": 999, "type": "private"},
    "date": 1763700000,
    "caption": "看这张图",
    "photo": [
      {"file_id": "small", "width": 90, "height": 90, "file_size": 100},
      {"file_id": "BIGPHOTO", "width": 1280, "height": 720, "file_size": 5000}
    ]
  }
}`

// 收到带图片的消息：/poll 要带上 media 和 media_url，GET media_url 要能下载到内容。
func TestInboundMediaPollAndDownload(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "POST", "/tg/demo", mediaUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}

	w = f.do(t, "GET", "/poll?limit=5&lease_seconds=180", "", f.auth())
	var poll struct {
		OK       bool   `json:"ok"`
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID          int64  `json:"id"`
			Text        string `json:"text"`
			ContentKind string `json:"content_kind"`
			MediaURL    string `json:"media_url"`
			Media       struct {
				Type   string `json:"type"`
				FileID string `json:"file_id"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"media"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &poll); err != nil {
		t.Fatalf("解析 poll: %v", err)
	}
	if len(poll.Messages) != 1 {
		t.Fatalf("应认领 1 条: %s", w.Body)
	}
	m := poll.Messages[0]
	if m.Media.Type != "photo" || m.Media.FileID != "BIGPHOTO" || m.Media.Width != 1280 {
		t.Fatalf("media 应为最大的那张图: %+v", m.Media)
	}
	if m.MediaURL == "" {
		t.Fatal("带媒体的消息应有 media_url")
	}

	// 下载媒体内容
	w = f.do(t, "GET", m.MediaURL, "", f.auth())
	if w.Code != 200 {
		t.Fatalf("media 下载返回 %d: %s", w.Code, w.Body)
	}
	if w.Body.String() != "FAKEFILE" {
		t.Fatalf("媒体内容不对: %q", w.Body.String())
	}

	// 不带令牌不应能下载
	if w := f.do(t, "GET", m.MediaURL, "", nil); w.Code == 200 {
		t.Fatal("没有令牌不能下载媒体")
	}
}

// 回复时附带 media：走 sendPhoto / sendDocument，文字照常发。
func TestReplyWithMedia(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}
	w = f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	if len(poll.Messages) != 1 {
		t.Fatalf("应认领 1 条: %s", w.Body)
	}

	body := fmt.Sprintf(`{
      "id": %d, "lease_id": %q, "text": "图片来了",
      "media": [
        {"type": "photo", "url": "https://example.com/a.jpg"},
        {"type": "document", "data": "aGVsbG8=", "filename": "a.txt", "caption": "文件"}
      ]
    }`, poll.Messages[0].ID, poll.LeaseID)
	w = f.do(t, "POST", "/reply", body, f.auth())
	if w.Code != 200 {
		t.Fatalf("reply 返回 %d: %s", w.Code, w.Body)
	}
	if f.tg.count("sendPhoto") != 1 {
		t.Fatalf("应调用一次 sendPhoto，实际 calls=%v", f.tg.calls)
	}
	if f.tg.count("sendDocument") != 1 {
		t.Fatalf("应调用一次 sendDocument，实际 calls=%v", f.tg.calls)
	}
	if f.tg.count("sendMessage") != 1 {
		t.Fatalf("文字应照常发一次 sendMessage，实际 calls=%v", f.tg.calls)
	}
}

// 同一条 media 给了 url 又给 file_id：直接 400-ish 拒绝，避免歧义。
func TestReplyMediaRejectsAmbiguous(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	_ = w
	w = f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	body := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"x","media":[{"type":"photo","url":"https://e/a.jpg","file_id":"FFF"}]}`,
		poll.Messages[0].ID, poll.LeaseID)
	w = f.do(t, "POST", "/reply", body, f.auth())
	if w.Code == http.StatusOK {
		t.Fatalf("歧义 media 应被拒，实际 200: %s", w.Body)
	}
	if !strings.Contains(w.Body.String(), "media") {
		t.Fatalf("错误信息应提到 media: %s", w.Body)
	}
}

// base64 媒体超过 64KB 也要能发：以前 /reply 与其他端点共用 64KB 请求体
// 上限，约 48KB 以上的文件 base64 后就被截断，契约支持、实际不可用。
func TestReplyWithLargeBase64Media(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}
	w = f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	if len(poll.Messages) != 1 {
		t.Fatalf("应认领 1 条: %s", w.Body)
	}
	// 200KB 原始数据，base64 后约 267KB，远超旧的 64KB 上限。
	data := strings.Repeat("QUJD", 50_000) // "ABC" 的 base64 重复，合法编码
	body := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"","media":[{"type":"document","data":%q,"filename":"big.bin"}]}`,
		poll.Messages[0].ID, poll.LeaseID, data)
	w = f.do(t, "POST", "/reply", body, f.auth())
	if w.Code != 200 {
		t.Fatalf("大 base64 媒体 reply 返回 %d: %s", w.Code, w.Body)
	}
	if f.tg.count("sendDocument") != 1 {
		t.Fatalf("应调用一次 sendDocument，实际 calls=%v", f.tg.calls)
	}
}
