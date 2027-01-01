package server_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const photoUpdate = `{
  "update_id": 5001,
  "message": {
    "message_id": 21,
    "from": {"id": 999, "is_bot": false, "first_name": "家"},
    "chat": {"id": 999, "type": "private"},
    "date": 1763700000,
    "caption": "看看这张图",
    "photo": [
      {"file_id": "photo-small", "file_unique_id": "u1", "width": 90, "height": 90, "file_size": 100},
      {"file_id": "photo-big", "file_unique_id": "u2", "width": 1280, "height": 960, "file_size": 11}
    ]
  }
}`

func (f *fixture) pollOne(t *testing.T) (jobID int64, leaseID string, msg map[string]any) {
	t.Helper()
	w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID  string           `json:"lease_id"`
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &poll); err != nil || len(poll.Messages) != 1 {
		t.Fatalf("poll 应有 1 条: %s", w.Body)
	}
	return int64(poll.Messages[0]["id"].(float64)), poll.LeaseID, poll.Messages[0]
}

// 接收图片：poll 带 media 元数据与下载路径，下载走缓存。
func TestReceivePhotoAndDownload(t *testing.T) {
	f := newFixture(t)
	f.tg.files = map[string][]byte{"photos/photo-big.jpg": []byte("fake-jpeg!!")}

	w := f.do(t, "POST", "/tg/demo", photoUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"queued":true`) {
		t.Fatalf("图片消息应排队: %d %s", w.Code, w.Body)
	}

	_, _, msg := f.pollOne(t)
	if msg["content_kind"] != "photo" || msg["text"] != "看看这张图" {
		t.Fatalf("poll 内容不对: %v", msg)
	}
	media, _ := msg["media"].(map[string]any)
	if media == nil || media["kind"] != "photo" || media["downloadable"] != true {
		t.Fatalf("poll 应带 media: %v", msg)
	}
	if media["width"].(float64) != 1280 {
		t.Fatalf("应取最大尺寸图片: %v", media)
	}
	downloadPath, _ := media["download_path"].(string)
	if !strings.HasPrefix(downloadPath, "/media/") {
		t.Fatalf("download_path 不对: %v", media)
	}
	if _, leaked := media["local_path"]; leaked {
		t.Fatal("poll 不该暴露服务器内部路径")
	}

	// 无令牌不能下载。
	if w := f.do(t, "GET", downloadPath, "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌下载应 401，实际 %d", w.Code)
	}
	w = f.do(t, "GET", downloadPath, "", f.auth())
	if w.Code != 200 || w.Body.String() != "fake-jpeg!!" {
		t.Fatalf("下载内容不对: %d %q", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type 应为 image/jpeg，实际 %q", ct)
	}
	// 第二次走缓存，不再打 Telegram。
	w = f.do(t, "GET", downloadPath, "", f.auth())
	if w.Code != 200 || f.tg.count("downloadFile") != 1 {
		t.Fatalf("第二次下载应走缓存: %d, downloadFile %d 次", w.Code, f.tg.count("downloadFile"))
	}
}

// 接收视频与文件：元数据进 poll，文件名保留。
func TestReceiveVideoAndDocument(t *testing.T) {
	f := newFixture(t)
	video := `{"update_id":5002,"message":{"message_id":22,"from":{"id":999,"is_bot":false,"first_name":"家"},"chat":{"id":999,"type":"private"},"date":1763700000,"caption":"视频","video":{"file_id":"vid1","file_unique_id":"uv","width":640,"height":360,"duration":12,"file_name":"clip.mp4","mime_type":"video/mp4","file_size":12345}}}`
	doc := `{"update_id":5003,"message":{"message_id":23,"from":{"id":999,"is_bot":false,"first_name":"家"},"chat":{"id":999,"type":"private"},"date":1763700000,"document":{"file_id":"doc1","file_unique_id":"ud","file_name":"报告.pdf","mime_type":"application/pdf","file_size":999}}}`

	for _, up := range []string{video, doc} {
		w := f.do(t, "POST", "/tg/demo", up,
			map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
		if !strings.Contains(w.Body.String(), `"queued":true`) {
			t.Fatalf("媒体消息应排队: %s", w.Body)
		}
	}
	w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	if len(poll.Messages) != 2 {
		t.Fatalf("应认领 2 条: %s", w.Body)
	}
	v := poll.Messages[0]["media"].(map[string]any)
	if v["kind"] != "video" || v["file_name"] != "clip.mp4" || v["duration"].(float64) != 12 {
		t.Fatalf("视频元数据不对: %v", v)
	}
	d := poll.Messages[1]["media"].(map[string]any)
	if d["kind"] != "document" || d["file_name"] != "报告.pdf" || d["mime_type"] != "application/pdf" {
		t.Fatalf("文件元数据不对: %v", d)
	}
}

func (f *fixture) uploadMedia(t *testing.T, fields map[string]string, filename, mimeType string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	hdr := make(map[string][]string)
	hdr["Content-Disposition"] = []string{fmt.Sprintf(`form-data; name="file"; filename=%q`, filename)}
	hdr["Content-Type"] = []string{mimeType}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(data)
	_ = mw.Close()

	req := httptest.NewRequest("POST", "/reply-media", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+f.token)
	w := httptest.NewRecorder()
	f.public.ServeHTTP(w, req)
	return w
}

// 发送图片回复：走 sendPhoto，任务自动完成，出站有记录。
func TestSendPhotoReply(t *testing.T) {
	f := newFixture(t)
	f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	jobID, leaseID, _ := f.pollOne(t)

	w := f.uploadMedia(t, map[string]string{
		"id": fmt.Sprint(jobID), "lease_id": leaseID, "caption": "给你图",
	}, "cat.png", "image/png", []byte("png-bytes"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"source":"telegram"`) {
		t.Fatalf("发图应成功: %d %s", w.Code, w.Body)
	}
	if len(f.tg.mediaSent) != 1 || f.tg.mediaSent[0] != "sendPhoto:cat.png:给你图" {
		t.Fatalf("Telegram 应收到 sendPhoto: %v", f.tg.mediaSent)
	}
	// 任务已 ack，队列清空。
	w = f.do(t, "GET", "/pending-count?bridge=demo", "", nil)
	if !strings.Contains(w.Body.String(), `"pending":0`) {
		t.Fatalf("发图后任务应完成: %s", w.Body)
	}
	// 出站记录带媒体，后台能下载（file_id 已存）。
	convs, _ := f.st.ListConversations(t.Context(), f.bridge.ID, 10)
	msgs, _ := f.st.ListMessages(t.Context(), convs[0].ID, 0, 10)
	found := false
	for _, m := range msgs {
		if m.Direction == "out" && m.ContentKind == "photo" && strings.Contains(m.MediaJSON, "sent-photo") {
			found = true
		}
	}
	if !found {
		t.Fatalf("出站媒体记录缺失: %+v", msgs)
	}
}

// 主动发送文件到已有会话；未知会话拒绝。
func TestSendDocumentProactive(t *testing.T) {
	f := newFixture(t)
	f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})

	w := f.uploadMedia(t, map[string]string{"chat_id": "999"},
		"report.pdf", "application/pdf", []byte("pdf-bytes"))
	if w.Code != 200 {
		t.Fatalf("主动发文件应成功: %d %s", w.Code, w.Body)
	}
	if len(f.tg.mediaSent) != 1 || !strings.HasPrefix(f.tg.mediaSent[0], "sendDocument:report.pdf") {
		t.Fatalf("应走 sendDocument: %v", f.tg.mediaSent)
	}

	w = f.uploadMedia(t, map[string]string{"chat_id": "424242"},
		"x.txt", "text/plain", []byte("hi"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("未知会话应 404，实际 %d %s", w.Code, w.Body)
	}
}

// MCP 带媒体发送 + Muse 用图片回复，MCP 调用方内联收到图片。
func TestMCPMediaRoundTrip(t *testing.T) {
	f := newFixture(t)
	img := base64.StdEncoding.EncodeToString([]byte("mcp-in-image"))

	type outcome struct{ out map[string]any }
	done := make(chan outcome, 1)
	go func() {
		_, out := f.mcpCall(t, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"看图","wait_seconds":30,"media":{"data":%q,"mime_type":"image/png","filename":"in.png"}}}}`, img))
		done <- outcome{out}
	}()

	// Muse 认领：应看到 media，并能下载到本体。
	var jobID int64
	var leaseID string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
		var poll struct {
			LeaseID  string           `json:"lease_id"`
			Messages []map[string]any `json:"messages"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &poll)
		if len(poll.Messages) == 1 {
			jobID = int64(poll.Messages[0]["id"].(float64))
			leaseID = poll.LeaseID
			media := poll.Messages[0]["media"].(map[string]any)
			if media["kind"] != "photo" || media["file_name"] != "in.png" {
				t.Fatalf("MCP 媒体元数据不对: %v", media)
			}
			dl := f.do(t, "GET", media["download_path"].(string), "", f.auth())
			if dl.Body.String() != "mcp-in-image" {
				t.Fatalf("MCP 媒体下载内容不对: %q", dl.Body)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if jobID == 0 {
		t.Fatal("MCP 媒体消息没入队")
	}

	// Muse 用图片回复（reply-media），不经 Telegram。
	w := f.uploadMedia(t, map[string]string{
		"id": fmt.Sprint(jobID), "lease_id": leaseID, "caption": "回图",
	}, "out.png", "image/png", []byte("mcp-out-image"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"source":"mcp"`) {
		t.Fatalf("MCP 图片回复应成功: %d %s", w.Code, w.Body)
	}
	if len(f.tg.mediaSent) != 0 {
		t.Fatalf("MCP 回复不该发 Telegram: %v", f.tg.mediaSent)
	}

	select {
	case o := <-done:
		res := rpcResult(t, o.out)
		content, _ := res["content"].([]any)
		var sawImage bool
		for _, c := range content {
			m := c.(map[string]any)
			if m["type"] == "image" {
				decoded, _ := base64.StdEncoding.DecodeString(m["data"].(string))
				if string(decoded) == "mcp-out-image" && m["mimeType"] == "image/png" {
					sawImage = true
				}
			}
		}
		if !sawImage {
			t.Fatalf("MCP 应内联收到回复图片: %v", content)
		}
		sc, _ := res["structuredContent"].(map[string]any)
		if sc["media"] == nil {
			t.Fatalf("structuredContent 应带 media: %v", sc)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("MCP 调用没等到回复")
	}
}

// 先 /upload 传文件拿 upload_id，MCP 里引用，不用 base64；用过即失效。
func TestMCPMediaUploadID(t *testing.T) {
	f := newFixture(t)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "photo.png")
	_, _ = part.Write([]byte("uploaded-bytes"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+f.token)
	w := httptest.NewRecorder()
	f.public.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("upload 应成功: %d %s", w.Code, w.Body)
	}
	var up struct {
		UploadID string `json:"upload_id"`
		Kind     string `json:"kind"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &up)
	if up.UploadID == "" || up.Kind != "photo" {
		t.Fatalf("upload 返回不对: %s", w.Body)
	}

	// MCP 引用 upload_id 发消息（wait 0 只入队），poll 应带媒体且可下载。
	_, out := f.mcpCall(t, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"看上传的图","wait_seconds":0,"media":{"upload_id":%q}}}}`, up.UploadID))
	res := rpcResult(t, out)
	if res["isError"] == true {
		t.Fatalf("upload_id 发送不应报错: %v", res)
	}
	_, _, msg := f.pollOne(t)
	media := msg["media"].(map[string]any)
	dl := f.do(t, "GET", media["download_path"].(string), "", f.auth())
	if dl.Body.String() != "uploaded-bytes" {
		t.Fatalf("上传媒体内容不对: %q", dl.Body)
	}

	// 同一个 upload_id 不能用第二次。
	_, out = f.mcpCall(t, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"再用一次","wait_seconds":0,"media":{"upload_id":%q}}}}`, up.UploadID))
	if out["error"] == nil {
		t.Fatalf("upload_id 重用应报错: %v", out)
	}
}

// media.url 指向内网地址必须被拒（SSRF）。
func TestMCPMediaURLBlocksPrivate(t *testing.T) {
	f := newFixture(t)
	for _, u := range []string{
		"http://127.0.0.1:8080/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/x.png",
		"file:///etc/passwd",
	} {
		_, out := f.mcpCall(t, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"x","wait_seconds":0,"media":{"url":%q}}}}`, u))
		if out["error"] == nil {
			t.Fatalf("url %s 应被拒绝: %v", u, out)
		}
	}
}
