package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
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
				},
				"required": []string{"text"},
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
			Text        string `json:"text"`
			WaitSeconds *int   `json:"wait_seconds"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || strings.TrimSpace(args.Text) == "" {
			writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "send_message 需要非空 text"})
			return
		}
		wait := mcpDefaultWaitSeconds
		if args.WaitSeconds != nil {
			wait = *args.WaitSeconds
		}
		jobID, _, err := s.svc.IngestMCP(r.Context(), b, args.Text, s.svc.Now())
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
			writeRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": job.McpReply}},
				"structuredContent": map[string]any{
					"job_id": jobID, "status": "done", "reply": job.McpReply,
				},
				"isError": false,
			}, nil)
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
