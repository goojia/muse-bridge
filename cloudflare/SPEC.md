# muse-bridge Cloudflare 版规格

把 Go 版（../bridge）迁到 Cloudflare Workers + D1 + R2，免费额度内运行。
行为以 Go 版 v2.5.2 为准，差异只在平台限制处。

## 环境（src/env.ts 已定义，不要改签名）

```ts
export interface Env {
  DB: D1Database;
  MEDIA: R2Bucket;
  BRIDGE_SECRET: string;      // secret
  PUBLIC_URL: string;         // var，如 https://muse-bridge.urt.workers.dev
  CF_ZONE_ID?: string;        // 自定义域名后设置，pending 缓存 purge 用
  CF_PURGE_TOKEN?: string;    // secret，同上
}
```

## 共享模块（已写好，直接 import）

- `src/crypto.ts`：`encryptSecret(env, plain)`, `decryptSecret(env, enc)`,
  `sha256Hex(s)`, `randomHex(n)`, `hashPassword(pw)`, `verifyPassword(pw, hash)`
- `src/db.ts`：行类型 `BridgeRow/TokenRow/MessageRow/JobRow/AdminRow`，
  `getBridgeBySlug(env, slug)`, `getBridgeById(env, id)`,
  `authBridge(env, req)` → `{bridge} | Response`（Bearer 桥令牌校验，
  暂停返回 403，无效 401），`nowSec()`, `json(data, status?)`, `errJson(status, msg)`
- `src/telegram.ts`：`tgCall(env, bridge, method, params)`（自动解密 bot token），
  `tgSendMessage`, `tgEditMessage`, `tgSendChatAction`, `tgGetFile`, `tgDownloadFile`
- `src/mediainfo.ts`：`MediaInfo` 类型、`parseMedia(json)`、`mediaPublic(m, messageId)`、
  `detectKind(mime, filename)`、`sanitizeFileName`、`defaultFileName(m, id)`、
  `MAX_UPLOAD=50MB`、`MAX_PHOTO=10MB`、`TG_DOWNLOAD_MAX=20MB`

## 数据库

migrations/0001_init.sql 与 Go 版 schema 相同（bridges/bridge_tokens/
conversations/messages/jobs/admins/sessions/archive_state/settings/media_uploads）。
媒体文件本体在 R2，media_json.local_path 存 R2 key（字段名沿用）。

## 路由总表（src/index.ts 汇总，各模块导出 handler）

公开/Muse API（src/api.ts）：
- GET /health
- POST /tg/{slug}（webhook，X-Telegram-Bot-Api-Secret-Token 校验）
- GET /pending-count?bridge={slug}（无鉴权；响应带
  `Cache-Control: public, max-age=3600`，靠边缘缓存 + 入队时 purge；
  无 CF_ZONE_ID 时 max-age=5）
- GET /poll?limit&lease_seconds（Bearer）
- POST /reply {id, lease_id, text, mode, parse_mode, ack}
- POST /ack {ids, lease_id} / POST /fail {id, lease_id, error}
- POST /extend {id, lease_id, lease_seconds}
- GET /stats（Bearer）

媒体（src/media.ts）：
- GET /media/{id}（Bearer，按需从 Telegram 下载缓存到 R2）
- POST /reply-media（multipart，Bearer）
- POST /upload（multipart，Bearer）→ upload_id

MCP（src/mcp.ts）：
- POST /mcp（Bearer 桥令牌，Streamable HTTP 无状态，send_message/get_reply）

后台（src/admin.ts，cookie 会话 + CSRF）：
- GET/POST /login、/setup（首个管理员）、POST /logout
- GET /（总览）、GET /bridges/new、POST /bridges（建桥：填 bot token，
  getMe 验证，setWebhook 注册，生成 slug/webhook_secret/桥令牌）
- GET /bridges/{id}（详情：接入 Muse 卡、接入 MCP 卡、会话、死信、设置）
- POST /bridges/{id}/settings、/pause、/resume、/delete、/tokens/rotate
- GET /conversations/{id}、GET /admin-media/{id}
- POST /jobs/{id}/replay
- GET /export、GET /export/download（CSV/JSON）
- GET /backup、POST /backup/run、/backup/settings（R2 归档状态与手动触发）
- GET /account、POST /account/password

定时（src/cron.ts）：每天归档昨天消息到 R2（JSONL.gz 用 CompressionStream），
清理过期上传/会话，archive_state 记录；S3/WebDAV 外部备份暂不做，
设置页说明归档在 R2。

## 行为要点（与 Go 版一致）

- 允许名单空 = 谁都不收；群里 @/回复机器人触发，私聊直接触发；
  名单外触发消息记 blocked 提示（存 settings 表 blocked:{bridgeId}）。
- 租约队列：claim/extend/ack/fail 退避（10<<n 上限 600，5 次死信），
  Reap 过期租约（poll/pending/cron 时触发）。
- reply draft 占位编辑、final 分段（4096）、Markdown 解析失败退纯文本、
  自动 ack；source=mcp 回复写 jobs.mcp_reply 不发 Telegram。
- 接入提示词与 MCP 提示词文案从 Go 版 admin.go 的 onboardPrompt/mcpPrompt
  原样移植（{base}/{slug}/{hook} 替换），令牌不进提示词。
- typing：claim 后发一次 sendChatAction（不做保活循环，平台限制）。
- 长轮询、在线升级不做。

## 约定

- TypeScript strict，中文注释，文件头说明职责。
- 不引入第三方依赖，只用 Workers 内置 API。
- 每个模块只写自己的文件，不改共享模块签名；需要新共享函数在报告里说明。
