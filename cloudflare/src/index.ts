// muse-bridge Cloudflare 版入口：路由分发 + 定时任务。
import type { Env } from "./env";
import { errJson } from "./db";
import { handleApi } from "./api";
import { handleAdmin } from "./admin";
import { handleMedia } from "./media";
import { handleMcp } from "./mcp";
import { handleScheduled } from "./cron";

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);
    try {
      return (
        (await handleMcp(env, req, url)) ||
        (await handleMedia(env, req, url)) ||
        (await handleApi(env, req, url)) ||
        (await handleAdmin(env, req, url)) ||
        errJson(404, "not found")
      );
    } catch (e) {
      console.error("未处理错误", url.pathname, e);
      return errJson(500, e instanceof Error ? e.message : "internal error");
    }
  },

  async scheduled(_event: ScheduledEvent, env: Env, ctx: ExecutionContext): Promise<void> {
    ctx.waitUntil(handleScheduled(env));
  },
};
