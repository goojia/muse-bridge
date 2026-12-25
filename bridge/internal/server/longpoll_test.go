package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 长轮询：pending-count 带 wait 时挂起，新消息一入队就立刻返回，
// 不必等满 wait，也不用等 hook 的下一个 5 秒周期。
func TestPendingCountLongPollWakesOnMessage(t *testing.T) {
	f := newFixture(t)

	type result struct {
		code    int
		pending int
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		req := httptest.NewRequest("GET", "/pending-count?bridge=demo&wait=10", nil)
		w := httptest.NewRecorder()
		f.public.ServeHTTP(w, req)
		var body struct {
			Pending int `json:"pending"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		done <- result{w.Code, body.Pending, time.Since(start)}
	}()

	// 给长轮询一点时间挂上，再投递一条消息。
	time.Sleep(150 * time.Millisecond)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}

	select {
	case res := <-done:
		if res.code != 200 || res.pending != 1 {
			t.Fatalf("长轮询应返回 pending=1，实际 %+v", res)
		}
		if res.elapsed > 3*time.Second {
			t.Fatalf("长轮询应在消息入队后立刻返回，实际等了 %v", res.elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("长轮询没有被新消息唤醒")
	}
}

// 长轮询超时：没有消息时等满 wait 后返回 0，不提前也不无限挂。
func TestPendingCountLongPollTimeout(t *testing.T) {
	f := newFixture(t)
	start := time.Now()
	w := f.do(t, "GET", "/pending-count?bridge=demo&wait=1", "", nil)
	elapsed := time.Since(start)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"pending":0`) {
		t.Fatalf("应返回 pending=0，实际 %d: %s", w.Code, w.Body)
	}
	if elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("应等约 1 秒，实际 %v", elapsed)
	}
}

// /poll 带 wait 时同样挂起，新消息入队后直接认领返回。
func TestPollLongPollWakesOnMessage(t *testing.T) {
	f := newFixture(t)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest("GET", "/poll?limit=5&wait=10", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		w := httptest.NewRecorder()
		f.public.ServeHTTP(w, req)
		done <- w
	}()

	time.Sleep(150 * time.Millisecond)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}

	select {
	case w := <-done:
		var poll struct {
			Messages []struct {
				Text string `json:"text"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &poll)
		if len(poll.Messages) != 1 || poll.Messages[0].Text != "你好，在吗" {
			t.Fatalf("长轮询 poll 应认领到新消息，实际 %s", w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("长轮询 poll 没有被新消息唤醒")
	}
}

// /health 是就绪探针：带版本与数据库状态，而不只是进程活着。
func TestHealthReportsVersionAndDB(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "GET", "/health", "", nil)
	if w.Code != 200 {
		t.Fatalf("/health 返回 %d: %s", w.Code, w.Body)
	}
	var body struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
		DB      string `json:"db"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.OK || body.Version == "" || body.DB != "ok" {
		t.Fatalf("/health 应报告 ok/version/db，实际 %+v", body)
	}
}

// 后台搜索页：登录后能按关键词搜到消息，未登录跳登录页。
func TestAdminSearchPage(t *testing.T) {
	f := newFixture(t)
	w := f.do(t, "POST", "/tg/demo", sampleUpdate,
		map[string]string{"X-Telegram-Bot-Api-Secret-Token": "hook-secret"})
	if w.Code != 200 {
		t.Fatalf("webhook 返回 %d: %s", w.Code, w.Body)
	}

	// 未登录应被挡。
	req := httptest.NewRequest("GET", "/search?q=你好", nil)
	rec := httptest.NewRecorder()
	f.public.ServeHTTP(rec, req)
	if rec.Code == 200 && strings.Contains(rec.Body.String(), "你好，在吗") {
		t.Fatal("未登录不应能看到搜索结果")
	}

	req = httptest.NewRequest("GET", "/search?q=在吗", nil)
	req.AddCookie(f.adminCookie(t))
	rec = httptest.NewRecorder()
	f.public.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好，在吗") {
		t.Fatalf("搜索页应显示命中消息，实际 %d: %s", rec.Code, rec.Body)
	}
}
