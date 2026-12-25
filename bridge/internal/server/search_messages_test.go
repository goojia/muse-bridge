package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"muse-bridge/internal/store"
)

// GET /search-messages：Bearer 鉴权、只搜令牌所属桥、chat_id 过滤、翻页、短词。
func TestSearchMessagesEndpoint(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	seed := func(bridgeID, chatID, upd int64, text string) {
		t.Helper()
		if _, _, err := f.st.IngestInbound(ctx, &store.Inbound{
			BridgeID: bridgeID, ChatID: chatID, ChatType: "private",
			TgMessageID: upd, SenderName: "家", Text: text,
			ContentKind: "text", UpdateID: upd, CreatedAt: 1763700000 + upd,
		}, 1763700000+upd); err != nil {
			t.Fatal(err)
		}
	}
	seed(f.bridge.ID, 999, 4001, "我们去公园看樱花吧")
	seed(f.bridge.ID, 999, 4002, "樱花开了，公园很热闹")
	seed(f.bridge.ID, 888, 4003, "另一个会话也聊樱花")

	// 另一座桥有同样的词，绝不能被 demo 的令牌搜到。
	otherID, err := f.st.CreateBridge(ctx, &store.Bridge{
		Slug: "other", Name: "别的桥", BotTokenEnc: "x", WebhookSecret: "s",
		Mode: "webhook", Status: "active", CreatedAt: 1, UpdatedAt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	seed(otherID, 999, 4004, "别的桥也在说樱花开了")

	search := func(path string, headers map[string]string) (int, struct {
		OK       bool             `json:"ok"`
		Messages []map[string]any `json:"messages"`
		Next     int64            `json:"next_before_id"`
	}) {
		t.Helper()
		w := f.do(t, "GET", path, "", headers)
		var out struct {
			OK       bool             `json:"ok"`
			Messages []map[string]any `json:"messages"`
			Next     int64            `json:"next_before_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	q := url.QueryEscape("樱花")

	// 不带令牌 → 401
	if code, _ := search("/search-messages?q="+q, nil); code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，得到 %d", code)
	}
	// 空关键词 → 400
	if code, _ := search("/search-messages", f.auth()); code != http.StatusBadRequest {
		t.Fatalf("缺 q 应 400，得到 %d", code)
	}
	if code, _ := search("/search-messages?q=%20", f.auth()); code != http.StatusBadRequest {
		t.Fatalf("空白 q 应 400，得到 %d", code)
	}
	// chat_id 写错 → 400
	if code, _ := search("/search-messages?q="+q+"&chat_id=abc", f.auth()); code != http.StatusBadRequest {
		t.Fatalf("无效 chat_id 应 400，得到 %d", code)
	}

	// 短词（2 字）走 LIKE 回退，也能查；只回本桥 3 条，新的在前。
	code, res := search("/search-messages?q="+q, f.auth())
	if code != 200 || !res.OK || len(res.Messages) != 3 {
		t.Fatalf("搜樱花应 3 条本桥消息，得到 %d %+v", code, res)
	}
	if res.Messages[0]["chat_id"] != float64(888) {
		t.Fatalf("应新的在前，第一条 chat_id 应 888: %v", res.Messages[0])
	}
	for _, m := range res.Messages {
		if m["text"] == "别的桥也在说樱花开了" {
			t.Fatal("不能跨桥搜到别的桥的消息")
		}
	}

	// chat_id 过滤
	_, res = search("/search-messages?q="+q+"&chat_id=999", f.auth())
	if len(res.Messages) != 2 {
		t.Fatalf("chat_id=999 应 2 条，得到 %d", len(res.Messages))
	}

	// limit + before_id 翻页
	_, page1 := search("/search-messages?q="+q+"&limit=2", f.auth())
	if len(page1.Messages) != 2 || page1.Next == 0 {
		t.Fatalf("第一页应 2 条且有 next_before_id: %+v", page1)
	}
	_, page2 := search(fmt.Sprintf("/search-messages?q=%s&limit=2&before_id=%d", q, page1.Next), f.auth())
	if len(page2.Messages) != 1 || page2.Next != 0 {
		t.Fatalf("第二页应 1 条且无下一页: %+v", page2)
	}
	if page2.Messages[0]["id"] == page1.Messages[0]["id"] || page2.Messages[0]["id"] == page1.Messages[1]["id"] {
		t.Fatal("翻页不能重复上一页的消息")
	}

	// >=3 字走 FTS
	_, res = search("/search-messages?q="+url.QueryEscape("樱花开了"), f.auth())
	if len(res.Messages) != 1 || res.Messages[0]["text"] != "樱花开了，公园很热闹" {
		t.Fatalf("FTS 搜「樱花开了」应只回本桥 1 条: %+v", res.Messages)
	}
}
