package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// 走一遍：第一条消息 → 认领 → 回复；再来一条，/poll 的 history 要带上前一轮的 in 和 out。
func TestPollIncludesHistory(t *testing.T) {
	f := newFixture(t)

	// 第一轮：进来的文本消息
	first := `{"update_id": 3001, "message": {"message_id": 101, "from": {"id": 999, "is_bot": false, "first_name": "家"}, "chat": {"id": 999, "type": "private"}, "date": 1763700100, "text": "我叫小明"}}`
	if w := f.do(t, "POST", "/tg/demo", first, map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"}); w.Code != 200 {
		t.Fatalf("webhook1 %d: %s", w.Code, w.Body)
	}
	w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
	var poll struct {
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID      int64            `json:"id"`
			History []map[string]any `json:"history"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &poll); err != nil || len(poll.Messages) != 1 {
		t.Fatalf("poll1: %v %s", err, w.Body)
	}
	if hs := poll.Messages[0].History; len(hs) != 0 {
		t.Fatalf("第一条消息不该有 history，得到 %v", hs)
	}
	reply := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":"你好小明"}`, poll.Messages[0].ID, poll.LeaseID)
	if w := f.do(t, "POST", "/reply", reply, f.auth()); w.Code != 200 {
		t.Fatalf("reply %d: %s", w.Code, w.Body)
	}

	// 第二轮：再发一条，history 应有 [in 我叫小明, out 你好小明]（旧→新）
	second := `{"update_id": 3002, "message": {"message_id": 102, "from": {"id": 999, "is_bot": false, "first_name": "家"}, "chat": {"id": 999, "type": "private"}, "date": 1763700200, "text": "我叫什么？"}}`
	if w := f.do(t, "POST", "/tg/demo", second, map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"}); w.Code != 200 {
		t.Fatalf("webhook2 %d: %s", w.Code, w.Body)
	}
	w = f.do(t, "GET", "/poll?limit=5", "", f.auth())
	poll = struct {
		LeaseID  string `json:"lease_id"`
		Messages []struct {
			ID      int64            `json:"id"`
			History []map[string]any `json:"history"`
		} `json:"messages"`
	}{}
	_ = json.Unmarshal(w.Body.Bytes(), &poll)
	if len(poll.Messages) != 1 {
		t.Fatalf("poll2 应 1 条: %s", w.Body)
	}
	hs := poll.Messages[0].History
	if len(hs) != 2 {
		t.Fatalf("history 应有 2 条，得到 %d: %v", len(hs), hs)
	}
	if hs[0]["direction"] != "in" || hs[0]["text"] != "我叫小明" {
		t.Fatalf("history[0] 不对: %v", hs[0])
	}
	if hs[1]["direction"] != "out" || hs[1]["text"] != "你好小明" {
		t.Fatalf("history[1] 不对: %v", hs[1])
	}

	// history=0 关闭：再发一条，用 history=0 认领，返回里不该有 history 字段
	third := `{"update_id": 3003, "message": {"message_id": 103, "from": {"id": 999, "is_bot": false, "first_name": "家"}, "chat": {"id": 999, "type": "private"}, "date": 1763700300, "text": "第三句"}}`
	if w := f.do(t, "POST", "/tg/demo", third, map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"}); w.Code != 200 {
		t.Fatalf("webhook3 %d: %s", w.Code, w.Body)
	}
	w = f.do(t, "GET", "/poll?limit=5&history=0", "", f.auth())
	var raw struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	if len(raw.Messages) != 1 {
		t.Fatalf("poll history=0 应 1 条: %s", w.Body)
	}
	if _, has := raw.Messages[0]["history"]; has {
		t.Fatalf("history=0 不该返回 history 字段: %s", w.Body)
	}
}

// GET /history: 新的在前 + before_id 翻页。
func TestHistoryEndpoint(t *testing.T) {
	f := newFixture(t)
	// 造 4 条消息（同一 chat 999）：两条 in + 两条 out（用 webhook 走两轮）
	send := func(upd int, mid int, text string) {
		body := fmt.Sprintf(`{"update_id": %d, "message": {"message_id": %d, "from": {"id": 999, "is_bot": false, "first_name": "家"}, "chat": {"id": 999, "type": "private"}, "date": 1763700300, "text": %q}}`, upd, mid, text)
		if w := f.do(t, "POST", "/tg/demo", body, map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"}); w.Code != 200 {
			t.Fatalf("webhook: %s", w.Body)
		}
	}
	var lease string
	var id int64
	poll := func() {
		w := f.do(t, "GET", "/poll?limit=5", "", f.auth())
		var p struct {
			LeaseID  string `json:"lease_id"`
			Messages []struct {
				ID int64 `json:"id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		lease = p.LeaseID
		if len(p.Messages) > 0 {
			id = p.Messages[0].ID
		}
	}
	reply := func(text string) {
		b := fmt.Sprintf(`{"id":%d,"lease_id":%q,"text":%q}`, id, lease, text)
		if w := f.do(t, "POST", "/reply", b, f.auth()); w.Code != 200 {
			t.Fatalf("reply: %s", w.Body)
		}
	}
	send(3101, 201, "第一句")
	poll()
	reply("回复一")
	send(3102, 202, "第二句")
	poll()
	reply("回复二")

	// 不带令牌 → 401
	if w := f.do(t, "GET", "/history?chat_id=999", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，得到 %d", w.Code)
	}
	// 没 chat_id → 400
	if w := f.do(t, "GET", "/history", "", f.auth()); w.Code != http.StatusBadRequest {
		t.Fatalf("缺 chat_id 应 400，得到 %d", w.Code)
	}
	// 未知 chat → 404
	if w := f.do(t, "GET", "/history?chat_id=123456", "", f.auth()); w.Code != http.StatusNotFound {
		t.Fatalf("未知会话应 404，得到 %d", w.Code)
	}

	w := f.do(t, "GET", "/history?chat_id=999&limit=2", "", f.auth())
	if w.Code != 200 {
		t.Fatalf("history %d: %s", w.Code, w.Body)
	}
	var hr struct {
		OK       bool             `json:"ok"`
		Messages []map[string]any `json:"messages"`
		Next     int64            `json:"next_before_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &hr)
	if len(hr.Messages) != 2 {
		t.Fatalf("limit=2 应返回 2 条: %s", w.Body)
	}
	if hr.Messages[0]["text"] != "回复二" || hr.Messages[1]["text"] != "第二句" {
		t.Fatalf("应新的在前: %v / %v", hr.Messages[0]["text"], hr.Messages[1]["text"])
	}
	if hr.Next == 0 {
		t.Fatal("还有更早的消息，next_before_id 不该为 0")
	}

	// 用 next_before_id 翻下一页
	w = f.do(t, "GET", fmt.Sprintf("/history?chat_id=999&limit=2&before_id=%d", hr.Next), "", f.auth())
	_ = json.Unmarshal(w.Body.Bytes(), &hr)
	if len(hr.Messages) != 2 || hr.Messages[0]["text"] != "回复一" || hr.Messages[1]["text"] != "第一句" {
		t.Fatalf("第二页不对: %s", w.Body)
	}
}
