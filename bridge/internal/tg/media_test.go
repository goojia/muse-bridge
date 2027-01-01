package tg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "123456789:AAE-secret-token-value"

// fakeTelegram 记录请求并按方法回放响应，路径形如 /bot<token>/sendPhoto
// 和 /file/bot<token>/photos/x.jpg，和真 Telegram 一致。
type fakeTelegram struct {
	t       *testing.T
	lastReq *http.Request
	form    map[string]string
	file    []byte
	fileHdr map[string]string
}

func (f *fakeTelegram) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastReq = r
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/file/bot"):
			if r.URL.Path != "/file/bot"+testToken+"/photos/x.jpg" {
				http.Error(w, `{"ok":false,"error_code":404,"description":"file not found"}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg-bytes-here"))
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			var payload struct {
				FileID string `json:"file_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload.FileID != "fid-1" {
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"invalid file_id"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"fid-1","file_unique_id":"uniq-1","file_size":15,"file_path":"photos/x.jpg"}}`))
		case strings.Contains(r.URL.Path, "/send"):
			f.parseMultipart(r)
			// 按方法回带对应媒体字段，验证 MediaFileID 提取。
			media := map[string]string{
				"sendPhoto":     `"photo":[{"file_id":"small","width":10,"height":10},{"file_id":"big-photo","width":100,"height":100}]`,
				"sendVideo":     `"video":{"file_id":"vid-1"}`,
				"sendDocument":  `"document":{"file_id":"doc-1"}`,
				"sendAudio":     `"audio":{"file_id":"aud-1"}`,
				"sendVoice":     `"voice":{"file_id":"voi-1"}`,
				"sendAnimation": `"animation":{"file_id":"ani-1"}`,
				"sendVideoNote": `"video_note":{"file_id":"note-1"}`,
			}
			method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77,"chat":{"id":999,"type":"private"},"date":1,` + media[method] + `}}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func (f *fakeTelegram) parseMultipart(r *http.Request) {
	f.t.Helper()
	mr, err := r.MultipartReader()
	if err != nil {
		f.t.Fatalf("请求不是 multipart: %v", err)
	}
	f.form = map[string]string{}
	f.fileHdr = map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			f.t.Fatalf("读 multipart 失败: %v", err)
		}
		body, _ := io.ReadAll(part)
		if part.FileName() != "" {
			f.file = body
			f.fileHdr["field"] = part.FormName()
			f.fileHdr["filename"] = part.FileName()
			f.fileHdr["content_type"] = part.Header.Get("Content-Type")
		} else {
			f.form[part.FormName()] = string(body)
		}
	}
}

func newFakeClient(t *testing.T) (*Client, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{t: t}
	ts := httptest.NewServer(fake.handler())
	t.Cleanup(ts.Close)
	factory, err := NewFactory("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	factory.SetBaseURL(ts.URL)
	return factory.For(testToken), fake
}

func TestGetFile(t *testing.T) {
	client, _ := newFakeClient(t)
	info, err := client.GetFile(context.Background(), "fid-1")
	if err != nil {
		t.Fatal(err)
	}
	if info.FilePath != "photos/x.jpg" || info.FileUniqueID != "uniq-1" || info.FileSize != 15 {
		t.Fatalf("getFile 结果不对: %+v", info)
	}
	if _, err := client.GetFile(context.Background(), "nope"); err == nil {
		t.Fatal("无效 file_id 应报错")
	}
}

func TestDownloadFile(t *testing.T) {
	client, _ := newFakeClient(t)
	var buf bytes.Buffer
	n, err := client.DownloadFile(context.Background(), "photos/x.jpg", &buf, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != "jpeg-bytes-here" || n != int64(buf.Len()) {
		t.Fatalf("下载内容不对: %q n=%d", buf.String(), n)
	}
}

func TestDownloadFileOverLimit(t *testing.T) {
	client, _ := newFakeClient(t)
	var buf bytes.Buffer
	if _, err := client.DownloadFile(context.Background(), "photos/x.jpg", &buf, 4); err == nil {
		t.Fatal("超限应报错")
	}
}

func TestDownloadFileErrorNoToken(t *testing.T) {
	client, _ := newFakeClient(t)
	var buf bytes.Buffer
	_, err := client.DownloadFile(context.Background(), "photos/missing.jpg", &buf, 1024)
	if err == nil {
		t.Fatal("404 应报错")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("错误泄漏 token: %s", err)
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("错误应带状态码和描述: %s", err)
	}

	// 连接失败的 *url.Error 含完整 URL（含 token），同样要抹掉。
	factory, _ := NewFactory("", 5*time.Second)
	factory.SetBaseURL("http://127.0.0.1:1")
	_, err = factory.For(testToken).DownloadFile(context.Background(), "photos/x.jpg", &buf, 1024)
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("网络错误不应泄漏 token: %v", err)
	}
}

func TestSendMediaPhoto(t *testing.T) {
	client, fake := newFakeClient(t)
	sent, err := client.SendMedia(context.Background(), 999, "photo", "cat.jpg", "image/jpeg",
		strings.NewReader("fake-jpeg"), "看猫", 42, "Markdown")
	if err != nil {
		t.Fatal(err)
	}
	if sent.MessageID != 77 {
		t.Fatalf("message_id 不对: %+v", sent)
	}
	// photo 取最大尺寸那张的 file_id。
	if sent.MediaFileID != "big-photo" {
		t.Fatalf("MediaFileID 应为最大尺寸 photo，实际 %q", sent.MediaFileID)
	}
	if fake.form["chat_id"] != "999" || fake.form["caption"] != "看猫" || fake.form["parse_mode"] != "Markdown" {
		t.Fatalf("表单字段不对: %v", fake.form)
	}
	var reply struct {
		MessageID int64 `json:"message_id"`
	}
	if err := json.Unmarshal([]byte(fake.form["reply_parameters"]), &reply); err != nil || reply.MessageID != 42 {
		t.Fatalf("reply_parameters 不对: %q", fake.form["reply_parameters"])
	}
	if string(fake.file) != "fake-jpeg" || fake.fileHdr["field"] != "photo" ||
		fake.fileHdr["filename"] != "cat.jpg" || fake.fileHdr["content_type"] != "image/jpeg" {
		t.Fatalf("文件部分不对: %q %v", fake.file, fake.fileHdr)
	}
}

func TestSendMediaKindsAndFileID(t *testing.T) {
	client, fake := newFakeClient(t)
	for kind, wantID := range map[string]string{
		"video": "vid-1", "document": "doc-1", "audio": "aud-1",
		"voice": "voi-1", "animation": "ani-1", "video_note": "note-1",
	} {
		sent, err := client.SendMedia(context.Background(), 1, kind, "f.bin", "",
			strings.NewReader("x"), "", 0, "")
		if err != nil {
			t.Fatalf("%s 发送失败: %v", kind, err)
		}
		if sent.MediaFileID != wantID {
			t.Fatalf("%s MediaFileID 应为 %q，实际 %q", kind, wantID, sent.MediaFileID)
		}
		if fake.fileHdr["field"] != kind {
			t.Fatalf("%s 文件字段名应为 %q，实际 %q", kind, kind, fake.fileHdr["field"])
		}
		// mimeType 为空时默认 octet-stream。
		if fake.fileHdr["content_type"] != "application/octet-stream" {
			t.Fatalf("%s 默认 mime 不对: %q", kind, fake.fileHdr["content_type"])
		}
		if _, hasCaption := fake.form["caption"]; hasCaption {
			t.Fatalf("%s caption 为空时不该带字段", kind)
		}
	}
}

func TestSendMediaUnknownKind(t *testing.T) {
	client, _ := newFakeClient(t)
	if _, err := client.SendMedia(context.Background(), 1, "sticker", "f", "",
		strings.NewReader("x"), "", 0, ""); err == nil {
		t.Fatal("未知 kind 应报错")
	}
}

// 媒体消息的 Content 分支：动图、视频消息、带配文的文件。
func TestContentMediaKinds(t *testing.T) {
	anim := &Message{Animation: &Animation{Duration: 3}, Caption: "哈哈"}
	if _, kind, hint := anim.Content(); kind != "animation" || !strings.Contains(hint, "[动图]") {
		t.Fatalf("animation 内容不对: %s %s", kind, hint)
	}
	note := &Message{VideoNote: &VideoNote{Duration: 5}}
	if _, kind, hint := note.Content(); kind != "video_note" || !strings.Contains(hint, "[视频消息]") {
		t.Fatalf("video_note 内容不对: %s %s", kind, hint)
	}
	doc := &Message{Document: &Document{FileName: "报告.pdf"}, Caption: "看这个"}
	if _, kind, hint := doc.Content(); kind != "document" || !strings.Contains(hint, "报告.pdf") {
		t.Fatalf("document 内容不对: %s %s", kind, hint)
	}
}
