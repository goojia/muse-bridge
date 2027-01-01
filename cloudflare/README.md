# muse-bridge Cloudflare 版

Go 版的 Cloudflare Workers 移植：Workers + D1（队列/记录）+ R2（媒体/归档）
+ Cron（每日归档），免费额度内运行。行为与 Go 版 v2.5.2 一致，
差异：纯 webhook（无长轮询）、无在线升级（wrangler 部署）、
typing 不做保活循环、外部 S3/WebDAV 备份改为 R2 归档。

## pending-count 缓存（方案1）

hook 每 5 秒查 pending。响应带 `Cache-Control: public, max-age=3600`，
绑自定义域名后在 Cloudflare 控制台给 `/pending-count*` 建 Cache Rule
（Cache Everything），hook 命中边缘缓存不唤醒 Worker；
入队/认领/完成时 Worker 用 CF_ZONE_ID + CF_PURGE_TOKEN 主动 purge。
未绑域名时 max-age=5 兜底。

## 部署

```bash
npm install
npx wrangler d1 create muse-bridge      # 把 database_id 填进 wrangler.toml
npx wrangler r2 bucket create muse-bridge
npx wrangler d1 execute muse-bridge --remote --file migrations/0001_init.sql
npx wrangler secret put BRIDGE_SECRET   # 随机长字符串，务必备份，丢了令牌全废
npx wrangler deploy
```

绑自定义域名：wrangler.toml 加 routes，或控制台 Workers → 设置 → 域名和路由；
同时把 PUBLIC_URL 改成新域名，并设置 CF_ZONE_ID 变量与 CF_PURGE_TOKEN secret
（Zone Cache Purge 权限），再建上面的 Cache Rule。
切换域名后到后台保存一次桥设置会重注册 Telegram webhook。

## 结构

- `src/api.ts` webhook 入队、租约队列、Muse API、pending 缓存
- `src/admin.ts` 管理后台（登录/建桥/详情/导出/备份页）
- `src/mcp.ts` MCP 入口（send_message/get_reply）
- `src/media.ts` 媒体下载缓存（R2）、reply-media、upload
- `src/cron.ts` 每日归档到 R2、清理过期上传/会话
- `SPEC.md` 移植规格与行为要点
