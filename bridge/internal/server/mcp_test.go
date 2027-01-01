package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// mcpCall 发一个 JSON-RPC 请求到 /mcp，返回解析后的响应。
func (f *fixture) mcpCall(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	w := f.do(t, "POST", "/mcp", body, f.auth())
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("MCP 响应不是 JSON: %d %s", w.Code, w.Body)
	}
	return w.Code, out
}

func rpcResult(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	if e, ok := out["error"]; ok {
		t.Fatalf("MCP 返回错误: %v", e)
	}
	res, _ := out["result"].(map[string]any)
	if res == nil {
		t.Fatalf("MCP 响应缺少 result: %v", out)
	}
	return res
}

func TestMCPInitializeAndToolsList(t *testing.T) {
	f := newFixture(t)

	_, out := f.mcpCall(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	res := rpcResult(t, out)
	if res["protocolVersion"] != "2025-03-26" {
		t.Fatalf("协议版本协商不对: %v", res)
	}
	if info, _ := res["serverInfo"].(map[string]any); info["name"] != "muse-bridge" {
		t.Fatalf("serverInfo 不对: %v", res)
	}

	_, out = f.mcpCall(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools, _ := rpcResult(t, out)["tools"].([]any)
	names := map[string]bool{}
	for _, tool := range tools {
		if m, ok := tool.(map[string]any); ok {
			names[fmt.Sprint(m["name"])] = true
		}
	}
	if !names["send_message"] || !names["get_reply"] {
		t.Fatalf("工具列表应含 send_message 与 get_reply，实际 %v", names)
	}

	// 没令牌不能用：MCP 鉴权就是桥令牌。
	w := f.do(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", w.Code)
	}
	// GET 不提供推送流。
	w = f.do(t, "GET", "/mcp", "", f.auth())
	if w.Code != http.StatusOK && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp 应明确拒绝，实际 %d", w.Code)
	}
}

// MCP 发来的消息进同一条队列，Muse 回复后直接回到 MCP 调用方，
// 全程不经过 Telegram（fakeTG 不应收到 sendMessage）。
func TestMCPSendMessageSyncReply(t *testing.T) {
	f := newFixture(t)

	type outcome struct {
		code int
		out  map[string]any
	}
	done := make(chan outcome, 1)
	go func() {
		w := f.do(t, "POST", "/mcp",
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"你好 Muse","wait_seconds":30}}}`,
			f.auth())
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		done <- outcome{w.Code, out}
	}()

	// 等消息入队，然后以 Muse 身份认领。
	var jobID int64
	var leaseID string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
		var poll struct {
			LeaseID  string `json:"lease_id"`
			Messages []struct {
				ID     int64  `json:"id"`
				Source string `json:"source"`
				Text   string `json:"text"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &poll)
		if len(poll.Messages) == 1 {
			if poll.Messages[0].Source != "mcp" {
				t.Fatalf("认领到的消息 source 应为 mcp，实际 %q", poll.Messages[0].Source)
			}
			if poll.Messages[0].Text != "你好 Muse" {
				t.Fatalf("消息文本不对: %q", poll.Messages[0].Text)
			}
			jobID = poll.Messages[0].ID
			leaseID = poll.LeaseID
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if jobID == 0 {
		t.Fatal("MCP 消息没有进入队列")
	}

	// draft 只更新中间稿，不该让 MCP 调用提前返回。
	reply := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"正在想…","mode":"draft"}`, jobID, leaseID)
	if w := f.do(t, "POST", "/reply", reply, f.auth()); w.Code != 200 {
		t.Fatalf("draft 回复失败 %d: %s", w.Code, w.Body)
	}
	select {
	case o := <-done:
		t.Fatalf("draft 后 MCP 调用不该返回: %v", o.out)
	case <-time.After(300 * time.Millisecond):
	}

	reply = fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"你好，我是 Muse","mode":"final"}`, jobID, leaseID)
	w := f.do(t, "POST", "/reply", reply, f.auth())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"source":"mcp"`) {
		t.Fatalf("final 回复应标明 source=mcp，实际 %d %s", w.Code, w.Body)
	}

	select {
	case o := <-done:
		res := rpcResult(t, o.out)
		content, _ := res["content"].([]any)
		if len(content) != 1 {
			t.Fatalf("MCP 结果 content 不对: %v", res)
		}
		if text := content[0].(map[string]any)["text"]; text != "你好，我是 Muse" {
			t.Fatalf("MCP 应收到回复原文，实际 %v", text)
		}
		if sc, _ := res["structuredContent"].(map[string]any); sc["status"] != "done" {
			t.Fatalf("structuredContent 状态应为 done: %v", sc)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("MCP 调用没有等到回复")
	}

	if n := f.tg.count("sendMessage"); n != 0 {
		t.Fatalf("MCP 回复不该发 Telegram，sendMessage 被调用 %d 次", n)
	}
	if n := f.tg.count("sendChatAction"); n != 0 {
		t.Fatalf("MCP 消息不该触发 typing，sendChatAction 被调用 %d 次", n)
	}
	// 不保存聊天记录：回复交付后任务与消息全部清除。
	var cnt int
	if err := f.st.DB().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("交付后消息应清除，cnt=%d err=%v", cnt, err)
	}
	if err := f.st.DB().QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("交付后任务应清除，cnt=%d err=%v", cnt, err)
	}
}

// wait_seconds=0 只入队；之后 get_reply 能取到回复，不存在的 job 报错。
func TestMCPGetReplyAfterTimeout(t *testing.T) {
	f := newFixture(t)

	_, out := f.mcpCall(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"text":"异步问题","wait_seconds":0}}}`)
	res := rpcResult(t, out)
	sc, _ := res["structuredContent"].(map[string]any)
	jobID := int64(sc["job_id"].(float64))
	if jobID == 0 || sc["status"] != "pending" {
		t.Fatalf("只入队时应返回 job_id 与 pending 状态: %v", sc)
	}

	// Muse 认领并回复。
	w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID string `json:"lease_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	reply := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"异步回复","mode":"final"}`, jobID, poll.LeaseID)
	if w := f.do(t, "POST", "/reply", reply, f.auth()); w.Code != 200 {
		t.Fatalf("回复失败 %d: %s", w.Code, w.Body)
	}

	_, out = f.mcpCall(t, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_reply","arguments":{"job_id":%d}}}`, jobID))
	res = rpcResult(t, out)
	content, _ := res["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "异步回复" {
		t.Fatalf("get_reply 应取到回复: %v", res)
	}

	_, out = f.mcpCall(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_reply","arguments":{"job_id":99999}}}`)
	res = rpcResult(t, out)
	if res["isError"] != true {
		t.Fatalf("不存在的 job 应 isError: %v", res)
	}
}

// 后台 POST 没有 CSRF token 必须 403，带上才放行。
func TestAdminPostRequiresCSRF(t *testing.T) {
	f := newFixture(t)

	// 只有会话 cookie、没有 CSRF：拒绝，且令牌不该被轮转。
	req := httptest.NewRequest("POST", "/bridges/1/tokens/rotate", nil)
	req.AddCookie(f.adminCookie(t))
	w := httptest.NewRecorder()
	f.public.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("无 CSRF token 应 403，实际 %d", w.Code)
	}

	// 表单字段带错 token：同样拒绝。
	req = httptest.NewRequest("POST", "/bridges/1/tokens/rotate",
		strings.NewReader("csrf_token=wrong"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.adminCookie(t))
	req.AddCookie(&http.Cookie{Name: "mb_csrf", Value: f.csrf})
	w = httptest.NewRecorder()
	f.public.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("CSRF token 不符应 403，实际 %d", w.Code)
	}

	// 正确 token（表单字段形式，模拟浏览器）：放行。
	// 先登录拿到本轮 csrf，再拼表单——登录会轮换 csrf，顺序反了就对不上。
	session := f.adminCookie(t)
	req = httptest.NewRequest("POST", "/bridges/1/tokens/rotate",
		strings.NewReader("csrf_token="+f.csrf))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(session)
	req.AddCookie(&http.Cookie{Name: "mb_csrf", Value: f.csrf})
	w = httptest.NewRecorder()
	f.public.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("带正确 CSRF token 应 303，实际 %d: %s", w.Code, w.Body)
	}
}

// 群里陌生人的非 @ 闲聊不入库；名单内的人闲聊留记录但不建任务。
func TestGroupChatterStorageRules(t *testing.T) {
	f := newFixture(t)
	groupMsg := func(updateID, fromID int64, name string) string {
		return fmt.Sprintf(`{
  "update_id": %d,
  "message": {
    "message_id": %d,
    "from": {"id": %d, "is_bot": false, "first_name": %q},
    "chat": {"id": -1001, "type": "supergroup", "title": "群"},
    "date": 1763700000,
    "text": "闲聊一句"
  }
}`, updateID, updateID, fromID, name)
	}
	hook := map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"}

	w := f.do(t, "POST", "/tg/demo", groupMsg(3001, 4242, "路人"), hook)
	if !strings.Contains(w.Body.String(), `"reason":"group_no_trigger"`) {
		t.Fatalf("陌生人闲聊应 group_no_trigger，实际 %s", w.Body)
	}
	if _, err := f.st.ConversationByChat(t.Context(), f.bridge.ID, -100123); err == nil {
		t.Fatal("陌生人闲聊不该入库")
	}

	w = f.do(t, "POST", "/tg/demo", groupMsg(3002, 999, "主人"), hook)
	if !strings.Contains(w.Body.String(), `"queued":false`) {
		t.Fatalf("名单内闲聊不该排队，实际 %s", w.Body)
	}
	// 名单内闲聊也不留记录：不保存聊天记录。
	var cnt int
	if err := f.st.DB().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("闲聊不该入库，cnt=%d err=%v", cnt, err)
	}
}

// 桥详情页有独立的「接入 MCP」卡：提示词可复制且不含令牌，令牌单独一段。
func TestBridgeDetailMCPSection(t *testing.T) {
	f := newFixture(t)
	req := httptest.NewRequest("GET", "/bridges/1", nil)
	f.addAdminCookies(t, req)
	w := httptest.NewRecorder()
	f.admin.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("详情页应 200: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{
		"接入 MCP", "MCP 接入提示词", "MCP 令牌",
		`id="mcp-prompt"`, `data-copy="mcp-prompt"`, `data-copy="mcp-token"`,
		"https://bridge.test/mcp", "send_message", "get_reply", "upload_id",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("详情页缺少 %q", want)
		}
	}
	// MCP 提示词里不能有令牌明文（令牌在单独一段）。
	m := regexp.MustCompile(`(?s)<textarea[^>]*id="mcp-prompt"[^>]*>(.*?)</textarea>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("详情页应有 MCP 提示词 textarea")
	}
	if strings.Contains(m[1], f.token) {
		t.Fatal("MCP 提示词里不能出现令牌")
	}
	// 令牌在 MCP 令牌段能复制到。
	if !strings.Contains(body, `id="mcp-token">`+f.token) {
		t.Fatal("MCP 令牌段应显示桥令牌")
	}
}
