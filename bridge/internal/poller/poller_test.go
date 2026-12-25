package poller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"muse-bridge/internal/domain"
	"muse-bridge/internal/poller"
	"muse-bridge/internal/secret"
	"muse-bridge/internal/store"
	"muse-bridge/internal/tg"
)

// 长轮询模式的桥：Manager 应自动拉 getUpdates 并把消息入队，
// offset 推进后不重复投递。
func TestManagerPollsAndIngests(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 假 Telegram：offset <= 1001 时给一条更新，之后给空页。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Offset int64 `json:"offset"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		if payload.Offset <= 1001 {
			fmt.Fprint(w, `{"ok":true,"result":[{"update_id":1001,"message":{
				"message_id":7,"from":{"id":999,"is_bot":false,"first_name":"家"},
				"chat":{"id":999,"type":"private"},"date":1763700000,"text":"长轮询来的"}}]}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":[]}`)
	}))
	defer ts.Close()

	key := make([]byte, 32)
	box, _ := secret.NewBox(key)
	enc, _ := box.Seal("123:AA-test")
	now := time.Now().Unix()
	bridgeID, err := st.CreateBridge(t.Context(), &store.Bridge{
		Slug: "polldemo", Name: "轮询桥", BotTokenEnc: enc, BotID: 42,
		BotUsername: "musebot", WebhookSecret: "s", AllowedUserIDs: "999",
		Mode: "poll", Status: "active", CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	factory, err := tg.NewFactory("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	factory.SetBaseURL(ts.URL)
	queue := domain.NewQueue(st, 180, 3)
	svc := domain.NewService(st, queue, box, factory, "https://bridge.test")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go poller.New(st, svc).Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := queue.PendingCount(t.Context(), bridgeID, time.Now().Unix())
		if err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("长轮询应在 5 秒内把消息入队，pending=%d err=%v", n, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// offset 已推进到 1001，重复拉取不会再入队第二条。
	b, err := st.GetBridgeByID(t.Context(), bridgeID)
	if err != nil || b.LastUpdateID != 1001 {
		t.Fatalf("LastUpdateID 应推进到 1001，实际 %+v, %v", b, err)
	}
}
