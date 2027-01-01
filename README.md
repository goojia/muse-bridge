# Muse Bridge

Muse ↔ Telegram 的多租户通信中枢，跑在 Cloudflare 免费资源上
（Workers + D1 + R2 + Cron），不需要服务器。一座桥 = 一个 Telegram 机器人
+ 一枚 Muse 接入令牌，消息双向落库，管理后台可以查记录、导出、看队列、
重放死信。

```text
Telegram ──webhook（带 secret）──► ┌──────────────────────────────┐
                                   │  Muse Bridge (Worker)        │
Muse ──poll/reply（Bearer 令牌）──►│  D1：双向聊天流水 + 租约队列   │
MCP 客户端 ──/mcp（桥令牌）───────►│  R2：媒体文件 + 每日归档       │
浏览器 ──域名首页（登录后）────────►│  Cron：归档/清理              │
                                   └──────────────┬───────────────┘
                                                  └──► api.telegram.org（桥代发）
```

## 机制

- **收消息**：Telegram webhook → 桥入库 → hook 每 5 秒查 `/pending-count`
  唤醒 Muse（另有每 5 分钟的定时任务同内容兜底）→ Muse `/poll` 带租约认领。
  pending-count 走 Cloudflare 边缘缓存，状态变化时主动 purge，
  5 秒 hook 基本不唤醒 Worker，免费额度内可跑多座桥。
- **发消息**：Muse 不直连 Telegram，而是调桥的 `/reply` / `/reply-media`。
  机器人 token 只在桥里，Muse 永远看不到，出站消息也进了记录。
  认领即显示「输入中」、4096 字符分段、429 退避、Markdown 解析失败回退纯文本。
- **MCP 入口**：`POST /mcp`（Streamable HTTP，桥令牌鉴权），
  `send_message` 同步等 Muse 回复，回复直达 MCP 不经 Telegram；
  附件支持 url 代下载、先上传拿 upload_id、base64 三种给法。
- **媒体**：图片/视频/文件/音频/语音/动图/贴纸收发，文件本体在 R2，
  按需从 Telegram 下载缓存（20MB 上限），发送图片 10MB / 其他 50MB。
- **多租户**：每座桥独立机器人、独立令牌、独立记录，互不可见。
  允许名单为空 = 谁都不收，名单只能管理员在后台填。
- **归档**：Cron 每天把聊天记录按天归档到 R2（JSONL.gz），
  后台可导出 CSV/JSON。

## 部署

```bash
npm install
npx wrangler d1 create muse-bridge      # database_id 填进 wrangler.toml
npx wrangler r2 bucket create muse-bridge
npx wrangler d1 execute muse-bridge --remote --file migrations/0001_init.sql
npx wrangler secret put BRIDGE_SECRET   # 随机长字符串，务必备份，丢了令牌全废
npx wrangler deploy
```

首次访问域名会进入创建管理员页。建桥时填机器人 token 和允许的
Telegram 用户 ID，桥自动注册 webhook；桥详情页有「接入 Muse」和
「接入 MCP」两张卡，提示词与令牌分开复制。

绑自定义域名：控制台 Workers → muse-bridge → Settings → 域名和路由，
同时把 `wrangler.toml` 的 `PUBLIC_URL` 改成新域名重新部署。
pending 缓存方案还需要：给 `/pending-count*` 建 Cache Rule
（Cache Everything），并设置 `CF_ZONE_ID` 变量与 `CF_PURGE_TOKEN`
secret（Zone Cache Purge 权限的 API token）。
未配 purge token 时 pending 缓存 15 秒兜底。

## 结构

- `src/api.ts` webhook 入队、租约队列、Muse API、pending 缓存
- `src/admin.ts` 管理后台（登录/建桥/详情/导出/备份页）
- `src/mcp.ts` MCP 入口（send_message/get_reply）
- `src/media.ts` 媒体下载缓存（R2）、reply-media、upload
- `src/cron.ts` 每日归档到 R2、清理过期上传/会话
- `hooks/telegram-pending.sh` Muse 侧 5 秒 pending hook 参考实现
- `SPEC.md` 行为规格与约定

## 已知限制

- 纯 webhook，没有长轮询；域名必须能被 Telegram 解析（workers.dev 可能不行，
  建议绑自定义域名）。
- typing 只在认领时发一次，不做保活循环。
- MCP 同步等待靠轮询 D1，`wait_seconds` 最大 600，超时用 `get_reply` 继续等。
