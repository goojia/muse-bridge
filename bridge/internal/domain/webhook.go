package domain

import (
	"context"
	"log"
	"strings"
	"time"

	"muse-bridge/internal/tg"
)

// webhookClient 是启动自愈需要的最小 Telegram 接口，方便测试时替换。
type webhookClient interface {
	GetWebhookInfo(ctx context.Context) (*tg.WebhookInfo, error)
	SetWebhook(ctx context.Context, publicURL, secret string) error
}

// ensureWebhook 把 Telegram 侧记录的 webhook 地址对齐到 expected。
//
// 换域名、改 BRIDGE_PUBLIC_URL 后，Telegram 那边还记着旧地址，
// 更新会一直打到旧域名上被拒，桥这边 pending 永远是 0，看起来像
// "机器人没收到消息"。启动时逐桥核对一遍就能自愈。
//
// 先查后设：地址已经对了就不调用 setWebhook，避免无谓请求；
// 查询失败时仍然尝试设置——查不到不代表地址是对的。
// setWebhook 不带 drop_pending_updates，Telegram 积压的更新会保留并重投。
// 返回是否实际调用了 setWebhook。
func ensureWebhook(ctx context.Context, client webhookClient, expected, secret string) (bool, error) {
	if info, err := client.GetWebhookInfo(ctx); err == nil && info.URL == expected {
		return false, nil
	}
	if err := client.SetWebhook(ctx, expected, secret); err != nil {
		return true, err
	}
	return true, nil
}

// EnsureWebhooks 在启动时把所有 webhook 模式的活跃桥的 webhook 地址
// 对齐到当前 PublicURL。异步调用、每桥有界超时并有限重试，
// Telegram 不可达不能拖住启动，也不能让进程起不来。
func (s *Service) EnsureWebhooks(ctx context.Context) {
	public := strings.TrimRight(s.Public, "/")
	if public == "" {
		return
	}
	bridges, err := s.Store.ListBridges(ctx)
	if err != nil {
		log.Printf("启动核对 webhook 失败（列桥）: %v", err)
		return
	}
	for _, b := range bridges {
		if b.Mode != "webhook" || b.Status != "active" {
			continue
		}
		client, err := s.Client(ctx, b)
		if err != nil {
			log.Printf("桥 %s 启动核对 webhook 失败: %v", b.Slug, err)
			continue
		}
		expected := public + "/tg/" + b.Slug
		s.ensureOneWebhook(ctx, b.Slug, client, expected, b.WebhookSecret)
	}
}

// ensureOneWebhook 对一座桥做有限重试的核对，日志只带 slug 和地址，不带 secret。
func (s *Service) ensureOneWebhook(ctx context.Context, slug string, client webhookClient, expected, secret string) {
	for attempt := 1; attempt <= 3; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		changed, err := ensureWebhook(callCtx, client, expected, secret)
		cancel()
		if err == nil {
			if changed {
				log.Printf("桥 %s webhook 已重新注册到 %s", slug, expected)
			} else {
				log.Printf("桥 %s webhook 地址已是 %s，无需重注册", slug, expected)
			}
			return
		}
		log.Printf("桥 %s webhook 重注册失败（第 %d 次）: %v", slug, attempt, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}
