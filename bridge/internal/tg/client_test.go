package tg

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 网络错误不能把 bot token 带进错误字符串：token 在 URL 路径里，
// *url.Error 会拼出完整 URL，上层记日志就会把 token 写进日志。
func TestCallErrorDoesNotLeakToken(t *testing.T) {
	factory, err := NewFactory("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 指向一个必然连接失败的地址，触发 *url.Error。
	factory.SetBaseURL("http://127.0.0.1:1")

	const token = "123456789:AAE-secret-token-value"
	client := factory.For(token)
	_, err = client.GetMe(context.Background())
	if err == nil {
		t.Fatal("连接失败应返回错误")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("错误信息泄漏了 bot token: %s", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Fatalf("错误信息应把 token 抹成 ***，保留可读性: %s", err)
	}
	// 脱敏不能丢错误链：上层靠 errors.Is 判断 context 取消/超时。
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("错误链应保留 *url.Error: %v", err)
	}
}
