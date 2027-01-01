package tg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIError 是 Telegram 返回的业务错误（HTTP 200 但 ok=false，或 4xx/5xx 带描述）。
type APIError struct {
	Method      string
	Code        int // Telegram 的 error_code
	Description string
	RetryAfter  int // 429 时的 retry_after
	HTTPStatus  int
}

func (e *APIError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("telegram %s: %d %s (retry_after=%ds)", e.Method, e.Code, e.Description, e.RetryAfter)
	}
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

// Permanent 表示不应重试的错误（比如 chat 不存在、bot 被踢）。
// 429 / 5xx / 网络错误可重试，其余按永久错误处理。
func (e *APIError) Permanent() bool {
	switch {
	case e.Code == 429:
		return false
	case e.Code >= 500:
		return false
	case e.HTTPStatus >= 500:
		return false
	default:
		return true
	}
}

// Factory 复用连接池，按 bot token 生成轻量客户端。
type Factory struct {
	http    *http.Client
	baseURL string
	mu      sync.Mutex
	cache   map[string]*Client
}

// NewFactory 构造工厂。proxy 为空表示直连（可用 http:// 或 socks5://）。
func NewFactory(proxy string, timeout time.Duration) (*Factory, error) {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        20,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("BRIDGE_TG_PROXY 不是合法 URL: %w", err)
		}
		switch u.Scheme {
		case "http", "https":
			transport.Proxy = http.ProxyURL(u)
		default:
			return nil, fmt.Errorf("BRIDGE_TG_PROXY 目前只支持 http/https 代理，当前 %q", u.Scheme)
		}
	}
	if timeout <= 0 {
		timeout = 35 * time.Second
	}
	return &Factory{
		http:    &http.Client{Transport: transport, Timeout: timeout},
		baseURL: "https://api.telegram.org",
		cache:   make(map[string]*Client),
	}, nil
}

// SetBaseURL 仅用于测试：把请求指到本地假 Telegram。
func (f *Factory) SetBaseURL(u string) { f.baseURL = strings.TrimRight(u, "/") }

// For 返回某个 bot token 对应的客户端。
func (f *Factory) For(token string) *Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.cache[token]; ok {
		return c
	}
	c := &Client{factory: f, token: token}
	f.cache[token] = c
	return c
}

// Client 绑定一个 bot token。
type Client struct {
	factory *Factory
	token   string
}

type apiResp struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// Call 调用任意 Bot API 方法，把 result 解到 out（out 可为 nil）。
func (c *Client) Call(ctx context.Context, method string, payload any, out any) error {
	var body io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(buf)
	}
	endpoint := c.factory.baseURL + "/bot" + c.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return c.redactToken(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.factory.http.Do(req)
	if err != nil {
		// *url.Error 的字符串含完整 URL，而 token 就在 URL 路径里：
		// 不抹掉的话，上层一记日志就把 bot token 写进了日志文件。
		return fmt.Errorf("请求 telegram 失败: %w", c.redactToken(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return c.redactToken(err)
	}
	var ar apiResp
	if err := json.Unmarshal(raw, &ar); err != nil {
		return &APIError{Method: method, HTTPStatus: resp.StatusCode,
			Description: "响应不是 JSON: " + truncate(string(raw), 200)}
	}
	if !ar.OK {
		code := ar.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &APIError{Method: method, Code: code, HTTPStatus: resp.StatusCode,
			Description: ar.Description, RetryAfter: ar.Parameters.RetryAfter}
	}
	if out != nil && len(ar.Result) > 0 {
		if err := json.Unmarshal(ar.Result, out); err != nil {
			return fmt.Errorf("解析 %s 返回失败: %w", method, err)
		}
	}
	return nil
}

// BotInfo 是 getMe 的返回。
type BotInfo struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

// GetMe 校验 token 并取回 bot 身份。建桥时就靠它判断 token 是否有效。
func (c *Client) GetMe(ctx context.Context) (*BotInfo, error) {
	var info BotInfo
	if err := c.Call(ctx, "getMe", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// SetWebhook 把某座桥的 webhook 指向桥自己。
func (c *Client) SetWebhook(ctx context.Context, publicURL, secret string) error {
	payload := map[string]any{
		"url":                  publicURL,
		"secret_token":         secret,
		"allowed_updates":      []string{"message", "edited_message"},
		"drop_pending_updates": false,
		"max_connections":      40,
	}
	return c.Call(ctx, "setWebhook", payload, nil)
}

// DeleteWebhook 断开 webhook，切回长轮询时用。
func (c *Client) DeleteWebhook(ctx context.Context) error {
	return c.Call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
}

// WebhookInfo 是 getWebhookInfo 的返回。
//
// 排查"消息没进来"时最有用的是 PendingCount 和 LastErrorMessage：
// 前者说明 Telegram 打了但桥回了非 2xx，后者通常是证书或 404。
type WebhookInfo struct {
	URL              string `json:"url"`
	HasCustomCert    bool   `json:"has_custom_certificate"`
	PendingCount     int    `json:"pending_update_count"`
	LastErrorDate    int64  `json:"last_error_date"`
	LastErrorMessage string `json:"last_error_message"`
	MaxConnections   int    `json:"max_connections"`
	IPAddress        string `json:"ip_address"`
}

// GetWebhookInfo 查询 Telegram 侧记录的 webhook 状态。
func (c *Client) GetWebhookInfo(ctx context.Context) (*WebhookInfo, error) {
	var info WebhookInfo
	if err := c.Call(ctx, "getWebhookInfo", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// Update 是 getUpdates 的一页。
type UpdatesPage struct {
	Updates []Update
}

// GetUpdates 拉一页更新。offset=0 表示从服务端未确认的第一条开始。
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message", "edited_message"},
	}
	var ups []Update
	if err := c.Call(ctx, "getUpdates", payload, &ups); err != nil {
		return nil, err
	}
	return ups, nil
}

// SentMessage 是 sendMessage / editMessageText 等发送接口的返回里我们会用到的字段。
type SentMessage struct {
	MessageID int64 `json:"message_id"`
	Chat      Chat  `json:"chat"`
	Date      int64 `json:"date"`
	// MediaFileID 是这条消息里媒体的 file_id（sendPhoto 等返回时提取，
	// photo 取最大尺寸那张）。纯文本消息为空。以后想转发同一文件可直接用它。
	MediaFileID string `json:"-"`
}

// UnmarshalJSON 在解基础字段的同时把媒体 file_id 摘出来。
// 返回的 Message 结构字段很多，这里只借它的媒体部分，不整份存下来。
func (s *SentMessage) UnmarshalJSON(data []byte) error {
	type alias SentMessage
	var raw struct {
		alias
		Photo     []PhotoSize `json:"photo"`
		Video     *Video      `json:"video"`
		Document  *Document   `json:"document"`
		Audio     *Audio      `json:"audio"`
		Voice     *Voice      `json:"voice"`
		Animation *Animation  `json:"animation"`
		VideoNote *VideoNote  `json:"video_note"`
		Sticker   *Sticker    `json:"sticker"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = SentMessage(raw.alias)
	s.MediaFileID = mediaFileID(raw.Photo, raw.Video, raw.Document, raw.Audio,
		raw.Voice, raw.Animation, raw.VideoNote, raw.Sticker)
	return nil
}

// mediaFileID 从一条消息的媒体字段里取 file_id，任一非空即可。
// photo 是多尺寸数组，取最后一张（最大尺寸）。
func mediaFileID(photo []PhotoSize, video *Video, doc *Document, audio *Audio,
	voice *Voice, anim *Animation, note *VideoNote, sticker *Sticker) string {
	switch {
	case len(photo) > 0:
		return photo[len(photo)-1].FileID
	case video != nil:
		return video.FileID
	case doc != nil:
		return doc.FileID
	case audio != nil:
		return audio.FileID
	case voice != nil:
		return voice.FileID
	case anim != nil:
		return anim.FileID
	case note != nil:
		return note.FileID
	case sticker != nil:
		return sticker.FileID
	}
	return ""
}

// SendMessage 发文本。parseMode 为空表示纯文本。
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string, replyTo int64, parseMode string) (*SentMessage, error) {
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if replyTo > 0 {
		payload["reply_parameters"] = map[string]any{
			"message_id":                  replyTo,
			"allow_sending_without_reply": true,
		}
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
		payload["link_preview_options"] = map[string]any{"is_disabled": true}
	}
	var out SentMessage
	if err := c.Call(ctx, "sendMessage", payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EditMessageText 编辑已发送的文本。
func (c *Client) EditMessageText(ctx context.Context, chatID, messageID int64, text, parseMode string) error {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
		payload["link_preview_options"] = map[string]any{"is_disabled": true}
	}
	return c.Call(ctx, "editMessageText", payload, nil)
}

// SendChatAction 发 typing 等状态。失败不影响主流程，调用方可忽略错误。
func (c *Client) SendChatAction(ctx context.Context, chatID int64, action string) error {
	return c.Call(ctx, "sendChatAction", map[string]any{
		"chat_id": chatID,
		"action":  action,
	}, nil)
}

// AnswerCallbackQuery 留作后续按钮交互，当前未使用。
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	return c.Call(ctx, "answerCallbackQuery", map[string]any{
		"callback_query_id": id,
		"text":              text,
	}, nil)
}

// ---------- 媒体文件 ----------

// FileInfo 是 getFile 的返回。FilePath 是下载用的相对路径，
// 形如 "photos/file_1.jpg"，有效期至少 1 小时，过期重新 getFile 即可。
type FileInfo struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int64  `json:"file_size"`
	FilePath     string `json:"file_path"`
}

// GetFile 用 file_id 换下载路径。Bot API 只能下载 20MB 以内的文件。
func (c *Client) GetFile(ctx context.Context, fileID string) (*FileInfo, error) {
	var info FileInfo
	if err := c.Call(ctx, "getFile", map[string]any{"file_id": fileID}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// longHTTP 返回一个超时 5 分钟的 http.Client，复用工厂的连接池。
//
// factory.http 的超时是给普通 API 调用（35s，长轮询要等）准备的；
// 上传下载几十 MB 的文件在慢网络上远不止这个时间，
// 直接用它会在传到一半时被掐断。
func (c *Client) longHTTP() *http.Client {
	hc := *c.factory.http
	hc.Timeout = 5 * time.Minute
	return &hc
}

// DownloadFile 把 getFile 返回的 file_path 对应文件流式写到 w。
//
// limit > 0 时最多写 limit 字节，超限返回错误（已写入的部分由调用方丢弃）；
// limit <= 0 表示不限。返回实际写入的字节数。
// 下载地址里带 bot token，所有错误都过 redactToken，不能进日志。
func (c *Client) DownloadFile(ctx context.Context, filePath string, w io.Writer, limit int64) (int64, error) {
	endpoint := c.factory.baseURL + "/file/bot" + c.token + "/" + strings.TrimPrefix(filePath, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, c.redactToken(err)
	}
	resp, err := c.longHTTP().Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载 telegram 文件失败: %w", c.redactToken(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 错误时 Telegram 可能回 JSON 描述，也可能只回状态码，两种都带上。
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		desc := truncate(strings.TrimSpace(string(raw)), 200)
		var ar apiResp
		if json.Unmarshal(raw, &ar) == nil && ar.Description != "" {
			desc = ar.Description
		}
		code := ar.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return 0, &APIError{Method: "downloadFile", Code: code,
			HTTPStatus: resp.StatusCode, Description: desc,
			RetryAfter: ar.Parameters.RetryAfter}
	}
	if limit > 0 && resp.ContentLength > limit {
		return 0, fmt.Errorf("文件大小 %d 超过上限 %d", resp.ContentLength, limit)
	}
	src := io.Reader(resp.Body)
	if limit > 0 {
		// 多读 1 字节用来判断是否超限：正好 limit 字节是合法的。
		src = io.LimitReader(resp.Body, limit+1)
	}
	n, err := io.Copy(w, src)
	if err != nil {
		return n, c.redactToken(err)
	}
	if limit > 0 && n > limit {
		return n, fmt.Errorf("文件大小超过上限 %d", limit)
	}
	return n, nil
}

// mediaMethods 把媒体 kind 映射到 Bot API 方法名和 multipart 文件字段名。
var mediaMethods = map[string]struct{ method, field string }{
	"photo":      {"sendPhoto", "photo"},
	"video":      {"sendVideo", "video"},
	"document":   {"sendDocument", "document"},
	"audio":      {"sendAudio", "audio"},
	"voice":      {"sendVoice", "voice"},
	"animation":  {"sendAnimation", "animation"},
	"video_note": {"sendVideoNote", "video_note"},
}

// SendMedia 以 multipart 上传发送媒体。
//
// kind: photo|video|document|audio|voice|animation|video_note。
// caption 可空；replyTo>0 时带 reply_parameters；parseMode 非空时带
// parse_mode（作用于 caption）。video_note 不支持 caption，传了也忽略。
// 返回的 SentMessage.MediaFileID 尽量填 Telegram 返回消息里对应媒体的 file_id。
//
// 数据走 io.Pipe 流式上传，不整份读进内存：文件可能有几十 MB。
func (c *Client) SendMedia(ctx context.Context, chatID int64, kind, filename, mimeType string,
	data io.Reader, caption string, replyTo int64, parseMode string) (*SentMessage, error) {
	mm, ok := mediaMethods[kind]
	if !ok {
		return nil, fmt.Errorf("不支持的媒体类型 %q", kind)
	}
	if filename == "" {
		filename = "file"
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := writeMediaParts(mw, chatID, kind, mm.field, filename, mimeType,
			data, caption, replyTo, parseMode)
		if cerr := mw.Close(); err == nil {
			err = cerr
		}
		// 写入端出错时让读端（http transport）也拿到这个错误，
		// 否则请求会拿着半截 multipart 发出去，报错还对不上原因。
		_ = pw.CloseWithError(err)
	}()

	endpoint := c.factory.baseURL + "/bot" + c.token + "/" + mm.method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		_ = pr.Close()
		return nil, c.redactToken(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.longHTTP().Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 telegram 失败: %w", c.redactToken(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, c.redactToken(err)
	}
	var ar apiResp
	if err := json.Unmarshal(raw, &ar); err != nil {
		return nil, &APIError{Method: mm.method, HTTPStatus: resp.StatusCode,
			Description: "响应不是 JSON: " + truncate(string(raw), 200)}
	}
	if !ar.OK {
		code := ar.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &APIError{Method: mm.method, Code: code, HTTPStatus: resp.StatusCode,
			Description: ar.Description, RetryAfter: ar.Parameters.RetryAfter}
	}
	var out SentMessage
	if len(ar.Result) > 0 {
		if err := json.Unmarshal(ar.Result, &out); err != nil {
			return nil, fmt.Errorf("解析 %s 返回失败: %w", mm.method, err)
		}
	}
	return &out, nil
}

// writeMediaParts 把 SendMedia 的字段和文件写进 multipart。
// 文件部分最后写：前面的普通字段都很小，先写完服务器能更早知道参数。
func writeMediaParts(mw *multipart.Writer, chatID int64, kind, field, filename, mimeType string,
	data io.Reader, caption string, replyTo int64, parseMode string) error {
	if err := mw.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
		return err
	}
	// sendVideoNote 没有 caption 参数，带上只会被拒或忽略，干脆不发。
	if caption != "" && kind != "video_note" {
		if err := mw.WriteField("caption", caption); err != nil {
			return err
		}
		if parseMode != "" {
			if err := mw.WriteField("parse_mode", parseMode); err != nil {
				return err
			}
		}
	}
	if replyTo > 0 {
		reply, _ := json.Marshal(map[string]any{
			"message_id":                  replyTo,
			"allow_sending_without_reply": true,
		})
		if err := mw.WriteField("reply_parameters", string(reply)); err != nil {
			return err
		}
	}
	// 文件名里的引号和换行会破坏 multipart 头，换掉而不是报错：
	// 文件名是展示用的，不值得为它让整条消息发不出去。
	safeName := strings.NewReplacer(`"`, "'", "\r", "", "\n", "").Replace(filename)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name="%s"; filename="%s"`, field, safeName))
	header.Set("Content-Type", mimeType)
	part, err := mw.CreatePart(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(part, data)
	return err
}

// IsPermanent 判断错误是否不该重试。
func IsPermanent(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Permanent()
	}
	return false
}

// RetryAfter 返回 429 建议的等待秒数。
func RetryAfter(err error) int {
	var ae *APIError
	if errors.As(err, &ae) && ae.RetryAfter > 0 {
		return ae.RetryAfter
	}
	return 0
}

// redactedError 是抹掉 token 后的错误外壳。
//
// 只改 Error() 字符串、保留 Unwrap 链：上层还要靠 errors.Is 判断
// context 取消/超时，不能为了脱敏把错误链一起丢掉。
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactToken 把错误信息里的 bot token 替换为 ***。
//
// token 在请求 URL 的路径段里，*url.Error 会把整个 URL 拼进错误字符串；
// 代理错误等场景下还可能出现转义形式，一并抹掉。
func (c *Client) redactToken(err error) error {
	if err == nil || c.token == "" {
		return err
	}
	msg := err.Error()
	redacted := strings.ReplaceAll(msg, c.token, "***")
	if esc := url.PathEscape(c.token); esc != c.token {
		redacted = strings.ReplaceAll(redacted, esc, "***")
	}
	if redacted == msg {
		return err
	}
	return &redactedError{msg: redacted, err: err}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
