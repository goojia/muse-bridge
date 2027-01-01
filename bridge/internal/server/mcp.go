package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"muse-bridge/internal/domain"
	"muse-bridge/internal/store"
	"muse-bridge/internal/version"
)

// MCP 入口：让外部 MCP 客户端（另一个 AI、脚本、自动化工具）
// 直接给这座桥背后的 Muse 发消息，并同步等它回复。
//
// 语义和 Telegram 那条路完全对称，只是回复的去向不同：
//   - 消息进同一条租约队列，Muse 照常 /poll 认领、/reply 回复，
//     hook 的 pending-count 也照常能把它叫醒；
//   - source=mcp 的任务回复不发 Telegram，而是写回任务本身，
//     MCP 的 send_message 工具调用就阻塞等着，回复一到立刻返回。
//
// 鉴权用桥令牌（Authorization: Bearer <桥令牌>），和 Muse 接入 API 同一枚：
// 谁持有令牌，谁就能以这座桥的身份给 Muse 发消息，所以令牌不要外泄。
//
// 传输是 Streamable HTTP 的无状态子集：只接受 POST 的 JSON-RPC，
// 不发 session id、不提供 GET 的 SSE 流（服务端没有主动推送的需要，
// 回复靠 send_message 阻塞等待或 get_reply 轮询）。

// mcpProtocolVersions 是支持的 MCP 协议版本，协商时优先用客户端报的那个。
var mcpProtocolVersions = map[string]bool{
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
}

const mcpDefaultWaitSeconds = 120
const mcpMaxWaitSeconds = 600

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rerr *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	body := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		body["error"] = rerr
	} else {
		body["result"] = result
	}
	writeJSON(w, http.StatusOK, body)
}

// handleMCP 是 POST /mcp 的入口，桥令牌鉴权在 withBridge 里完成。
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	// 防 DNS rebinding：浏览器跨源请求带 Origin 且与 Host 不符时拒绝。
	// 非浏览器客户端不带 Origin，不受影响。
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
			writeErr(w, http.StatusForbidden, "origin mismatch")
			return
		}
	}

	var req rpcRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 72<<20))
	if err := dec.Decode(&req); err != nil {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "parse error: " + err.Error()})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPC(w, req.ID, nil, &rpcError{Code: -32600, Message: "invalid request"})
		return
	}
	// 通知（无 id）不需要响应，202 收下即可。
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		s.mcpInitialize(w, &req)
	case "ping":
		writeRPC(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		writeRPC(w, req.ID, map[string]any{"tools": mcpTools()}, nil)
	case "tools/call":
		s.mcpCallTool(w, r, &req)
	default:
		writeRPC(w, req.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method})
	}
}

// handleMCPGet 明确拒绝 GET：本服务不提供服务端推送流。
func (s *Server) handleMCPGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	writeRPC(w, nil, nil, &rpcError{Code: -32000, Message: "this MCP server is stateless; use POST"})
}

func (s *Server) mcpInitialize(w http.ResponseWriter, req *rpcRequest) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &params)
	negotiated := "2025-03-26"
	if mcpProtocolVersions[params.ProtocolVersion] {
		negotiated = params.ProtocolVersion
	}
	writeRPC(w, req.ID, map[string]any{
		"protocolVersion": negotiated,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo": map[string]any{
			"name":    "muse-bridge",
			"version": version.Version,
		},
		"instructions": "用 send_message 给 Muse 发消息并同步等回复；" +
			"超时未回时用返回的 job_id 调 get_reply 继续等。回复只回给 MCP 调用方，不经过 Telegram。",
	}, nil)
}

func mcpTools() []map[string]any {
	return []map[string]any{
		{
			"name": "send_message",
			"description": "给 Muse 发送一条消息并等待回复。消息进入桥的任务队列，" +
				"Muse 处理后回复直接返回给本次调用，不会发到 Telegram。" +
				"可附带一份媒体（图片/视频/文件）：给 url 由桥下载、先 POST /upload 拿 upload_id 引用，或 base64。" +
				"wait_seconds 内没等到回复时返回 job_id，可用 get_reply 继续等。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{
						"type":        "string",
						"description": "要发给 Muse 的消息文本",
					},
					"wait_seconds": map[string]any{
						"type":        "integer",
						"description": fmt.Sprintf("最长等待秒数，默认 %d，最大 %d；0 表示只入队不等回复", mcpDefaultWaitSeconds, mcpMaxWaitSeconds),
						"minimum":     0,
						"maximum":     mcpMaxWaitSeconds,
					},
					"media": map[string]any{
						"type":        "object",
						"description": "可选附件：图片/视频/文件，最大 50MB。data / url / upload_id 三选一",
						"properties": map[string]any{
							"url":       map[string]any{"type": "string", "description": "媒体的 http/https 地址，桥代为下载（仅公网地址）"},
							"upload_id": map[string]any{"type": "string", "description": "先 POST /upload（multipart，桥令牌）上传文件拿到的 id，一次性，24 小时内有效"},
							"data":      map[string]any{"type": "string", "description": "文件内容的 base64"},
							"mime_type": map[string]any{"type": "string", "description": "如 image/png、video/mp4、application/pdf"},
							"filename":  map[string]any{"type": "string", "description": "文件名"},
							"kind":      map[string]any{"type": "string", "description": "photo/video/document/audio/voice/animation，可空自动判断"},
						},
					},
				},
			},
		},
		{
			"name":        "get_reply",
			"description": "按 job_id 查询一条 MCP 消息的处理状态与回复，可阻塞等待。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id": map[string]any{
						"type":        "integer",
						"description": "send_message 返回的 job_id",
					},
					"wait_seconds": map[string]any{
						"type":        "integer",
						"description": fmt.Sprintf("最长等待秒数，默认 0（立即返回），最大 %d", mcpMaxWaitSeconds),
						"minimum":     0,
						"maximum":     mcpMaxWaitSeconds,
					},
				},
				"required": []string{"job_id"},
			},
		},
	}
}

func (s *Server) mcpCallTool(w http.ResponseWriter, r *http.Request, req *rpcRequest) {
	b := bridgeFrom(r.Context())
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "invalid params"})
		return
	}

	switch params.Name {
	case "send_message":
		var args struct {
			Text        string        `json:"text"`
			WaitSeconds *int          `json:"wait_seconds"`
			Media       *mcpMediaArgs `json:"media"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil ||
			(strings.TrimSpace(args.Text) == "" && args.Media == nil) {
			writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "send_message 需要 text 或 media"})
			return
		}
		wait := mcpDefaultWaitSeconds
		if args.WaitSeconds != nil {
			wait = *args.WaitSeconds
		}
		var media *domain.MediaInfo
		if args.Media != nil {
			m, err := s.resolveMCPMedia(r.Context(), b, args.Media)
			if err != nil {
				writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
				return
			}
			media = m
		}
		jobID, _, err := s.svc.IngestMCPMedia(r.Context(), b, args.Text, media, s.svc.Now())
		if err != nil {
			s.mcpToolError(w, req, "消息入队失败: "+err.Error())
			return
		}
		s.mcpWaitReply(w, r, req, b, jobID, wait)

	case "get_reply":
		var args struct {
			JobID       int64 `json:"job_id"`
			WaitSeconds int   `json:"wait_seconds"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args.JobID <= 0 {
			writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "get_reply 需要 job_id"})
			return
		}
		s.mcpWaitReply(w, r, req, b, args.JobID, args.WaitSeconds)

	default:
		writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "unknown tool: " + params.Name})
	}
}

func (s *Server) mcpToolError(w http.ResponseWriter, req *rpcRequest, msg string) {
	writeRPC(w, req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}, nil)
}

// mcpWaitReply 等一条 MCP 任务的回复，waitSeconds 内轮询任务状态。
//
// 轮询而不是长连接推送：回复写在 jobs 表里，进程重启、升级 exec 都不丢，
// 调用方断线后还能用 get_reply 接着等。等待期间顺手回收过期租约，
// 免得 Muse 认领后崩溃时任务卡在 processing 里等满租约没人回收。
func (s *Server) mcpWaitReply(w http.ResponseWriter, r *http.Request, req *rpcRequest,
	b *store.Bridge, jobID int64, waitSeconds int) {
	if waitSeconds < 0 {
		waitSeconds = 0
	}
	if waitSeconds > mcpMaxWaitSeconds {
		waitSeconds = mcpMaxWaitSeconds
	}
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	lastReap := time.Time{}

	for {
		job, err := s.st.GetJob(r.Context(), jobID)
		if err != nil || job.BridgeID != b.ID || job.Source != "mcp" {
			// 跨桥和不存在不区分，避免拿 job_id 探测别的桥。
			s.mcpToolError(w, req, fmt.Sprintf("任务 %d 不存在", jobID))
			return
		}

		if job.McpReplyAt > 0 {
			content := []map[string]any{{"type": "text", "text": job.McpReply}}
			structured := map[string]any{
				"job_id": jobID, "status": "done", "reply": job.McpReply,
			}
			keepForDownload := false
			if job.McpReplyMediaJSON != "" {
				if extra, pub := s.mcpReplyMediaContent(job); pub != nil {
					structured["media"] = pub
					content = append(content, extra...)
					// 没内联的媒体（视频/文件）还要靠 download_path 取，
					// 任务保留到下载完成或 1 小时过期，其余交付即清除。
					keepForDownload = len(extra) == 0
				}
			}
			writeRPC(w, req.ID, map[string]any{
				"content":           content,
				"structuredContent": structured,
				"isError":           false,
			}, nil)
			if !keepForDownload {
				// 回复已交付：任务、消息、文件全部清除，不留记录。
				_ = s.svc.Queue.DeleteJob(r.Context(), jobID)
			}
			return
		}
		if job.Status == "dead" {
			msg := fmt.Sprintf("任务 %d 已进死信（尝试 %d 次）", jobID, job.Attempts)
			if job.LastError != "" {
				msg += "：" + job.LastError
			}
			s.mcpToolError(w, req, msg)
			return
		}
		if !time.Now().Before(deadline) {
			text := fmt.Sprintf("消息已入队（job_id=%d，状态 %s），Muse 还没回复；用 get_reply 继续等。", jobID, job.Status)
			if job.McpReply != "" {
				text += "\n中间稿：" + job.McpReply
			}
			writeRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
				"structuredContent": map[string]any{
					"job_id": jobID, "status": job.Status, "reply": job.McpReply,
				},
				"isError": false,
			}, nil)
			return
		}

		if time.Since(lastReap) > 10*time.Second {
			_, _ = s.svc.Queue.Reap(r.Context(), s.svc.Now())
			lastReap = time.Now()
		}
		select {
		case <-r.Context().Done():
			// 调用方断开：消息已经入队，回复之后可用 get_reply 取，不丢。
			return
		case <-time.After(400 * time.Millisecond):
		}
	}
}

// mcpMediaArgs 是 send_message 的媒体附件参数，data/url/upload_id 三选一。
type mcpMediaArgs struct {
	Data     string `json:"data"`
	URL      string `json:"url"`
	UploadID string `json:"upload_id"`
	MimeType string `json:"mime_type"`
	Filename string `json:"filename"`
	Kind     string `json:"kind"`
}

const mediaUploadMaxAgeSeconds = 24 * 3600

// resolveMCPMedia 把三种附件来源统一成落盘的媒体。
//
// base64 是 MCP 协议内唯一能带二进制的方式，但对调用方很不方便，
// 所以另外两条路绕开它：url 由桥代下载（防 SSRF 见 media_fetch.go），
// upload_id 是先用普通 HTTP multipart 传文件、再在 MCP 里引用。
func (s *Server) resolveMCPMedia(ctx context.Context, b *store.Bridge, args *mcpMediaArgs) (*domain.MediaInfo, error) {
	sources := 0
	for _, v := range []string{args.Data, args.URL, args.UploadID} {
		if strings.TrimSpace(v) != "" {
			sources++
		}
	}
	if sources != 1 {
		return nil, fmt.Errorf("media 的 data / url / upload_id 必须三选一")
	}

	switch {
	case args.UploadID != "":
		raw, err := s.st.ClaimMediaUpload(ctx, strings.TrimSpace(args.UploadID), b.ID,
			s.svc.Now(), mediaUploadMaxAgeSeconds)
		if err != nil {
			return nil, fmt.Errorf("upload_id 不存在、已用过或已过期")
		}
		media := domain.ParseMedia(raw)
		if media == nil || media.LocalPath == "" {
			return nil, fmt.Errorf("upload_id 对应的文件已不在")
		}
		if args.Kind != "" && domain.ValidMediaKind(args.Kind) {
			media.Kind = args.Kind
		}
		return media, nil

	case args.URL != "":
		data, mimeType, filename, err := fetchMediaURL(ctx, args.URL, false)
		if err != nil {
			return nil, err
		}
		if args.MimeType != "" {
			mimeType = args.MimeType
		}
		if args.Filename != "" {
			filename = args.Filename
		}
		return s.saveMediaBytes(b, data, mimeType, filename, args.Kind)

	default:
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(args.Data))
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(args.Data))
			if err != nil {
				return nil, fmt.Errorf("media.data 不是合法 base64")
			}
		}
		return s.saveMediaBytes(b, data, args.MimeType, args.Filename, args.Kind)
	}
}

// saveMediaBytes 校验并落盘一份媒体字节。
func (s *Server) saveMediaBytes(b *store.Bridge, data []byte, mimeType, filename, kind string) (*domain.MediaInfo, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("媒体文件为空")
	}
	if int64(len(data)) > domain.MaxUploadBytes {
		return nil, fmt.Errorf("媒体超过 50MB 上限")
	}
	if kind == "" {
		kind = domain.DetectMediaKind(mimeType, filename)
	}
	if !domain.ValidMediaKind(kind) {
		return nil, fmt.Errorf("media.kind 只能是 photo/video/document/audio/voice/animation/video_note")
	}
	filename = domain.SanitizeFileName(filename)
	if filename == "file" {
		filename = domain.DefaultFileName(&domain.MediaInfo{Kind: kind, MimeType: mimeType}, 0)
	}
	path, err := s.svc.SaveMediaFile(b.ID, filename, data)
	if err != nil {
		return nil, err
	}
	return &domain.MediaInfo{
		Kind: kind, FileName: filename, MimeType: mimeType,
		FileSize: int64(len(data)), LocalPath: path,
	}, nil
}

// mcpReplyMediaContent 把回复媒体做成 MCP content：图片/音频内联 base64，
// 视频和文件给下载路径（structuredContent.media.download_path，带桥令牌取，
// 下载后任务与文件清除）。
func (s *Server) mcpReplyMediaContent(job *store.JobContext) ([]map[string]any, map[string]any) {
	media := domain.ParseMedia(job.McpReplyMediaJSON)
	if media == nil {
		return nil, nil
	}
	pub := media.Public(job.JobID)
	pub["download_path"] = "/media-job/" + fmt.Sprint(job.JobID)
	if media.LocalPath == "" || media.FileSize > 10<<20 {
		return nil, pub
	}
	data, err := os.ReadFile(media.LocalPath)
	if err != nil {
		return nil, pub
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	switch {
	case strings.HasPrefix(media.MimeType, "image/"):
		return []map[string]any{{"type": "image", "data": encoded, "mimeType": media.MimeType}}, pub
	case strings.HasPrefix(media.MimeType, "audio/"):
		return []map[string]any{{"type": "audio", "data": encoded, "mimeType": media.MimeType}}, pub
	}
	return nil, pub
}
