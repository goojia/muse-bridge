// D1 行类型与通用查询。表结构见 migrations/0001_init.sql，与 Go 版一致。
import type { Env } from "./env";
import { sha256Hex } from "./crypto";

export interface BridgeRow {
  id: number;
  slug: string;
  name: string;
  bot_token_enc: string;
  bot_id: number | null;
  bot_username: string | null;
  webhook_secret: string;
  allowed_user_ids: string | null;
  mode: string;
  last_update_id: number;
  status: string;
  created_at: number;
  updated_at: number;
}

export interface TokenRow {
  id: number;
  bridge_id: number;
  label: string | null;
  token_hash: string;
  token_prefix: string;
  token_enc: string | null;
  last_used_at: number | null;
  revoked_at: number | null;
  created_at: number;
}

export interface MessageRow {
  id: number;
  bridge_id: number;
  conversation_id: number;
  direction: string;
  source: string;
  tg_message_id: number | null;
  tg_parts: string | null;
  reply_to_tg_id: number | null;
  sender_id: number | null;
  sender_name: string | null;
  sender_username: string | null;
  text: string;
  content_kind: string;
  content_hint: string | null;
  media_json: string | null;
  update_id: number | null;
  is_mention: number;
  is_reply_to_bot: number;
  needs_reply: number;
  reply_reason: string | null;
  created_at: number;
}

export interface JobRow {
  id: number;
  message_id: number;
  bridge_id: number;
  status: string;
  attempts: number;
  lease_id: string | null;
  claimed_at: number | null;
  lease_seconds: number;
  next_retry_at: number;
  reply_tg_id: number;
  mcp_reply: string | null;
  mcp_reply_at: number;
  mcp_reply_media_id: number;
  last_error: string | null;
  created_at: number;
  updated_at: number;
}

export function nowSec(): number {
  return Math.floor(Date.now() / 1000);
}

export function json(data: unknown, status = 200, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "Content-Type": "application/json; charset=utf-8", ...headers },
  });
}

export function errJson(status: number, msg: string): Response {
  return json({ ok: false, error: msg }, status);
}

export async function getBridgeBySlug(env: Env, slug: string): Promise<BridgeRow | null> {
  return env.DB.prepare("SELECT * FROM bridges WHERE slug=?").bind(slug).first<BridgeRow>();
}

export async function getBridgeById(env: Env, id: number): Promise<BridgeRow | null> {
  return env.DB.prepare("SELECT * FROM bridges WHERE id=?").bind(id).first<BridgeRow>();
}

// authBridge 校验 Bearer 桥令牌。成功返回桥，失败返回可直接回的 Response。
export async function authBridge(
  env: Env,
  req: Request,
): Promise<{ bridge: BridgeRow } | { error: Response }> {
  const auth = req.headers.get("Authorization") || "";
  const token = auth.startsWith("Bearer ") ? auth.slice(7).trim() : "";
  if (!token) return { error: errJson(401, "缺少令牌") };
  const hash = await sha256Hex(token);
  const row = await env.DB.prepare(
    `SELECT b.* FROM bridge_tokens t JOIN bridges b ON b.id=t.bridge_id
      WHERE t.token_hash=? AND t.revoked_at IS NULL`,
  )
    .bind(hash)
    .first<BridgeRow>();
  if (!row) return { error: errJson(401, "令牌无效") };
  if (row.status !== "active") return { error: errJson(403, "桥已暂停") };
  return { bridge: row };
}

export async function getSetting(env: Env, key: string): Promise<string> {
  const r = await env.DB.prepare("SELECT value FROM settings WHERE key=?")
    .bind(key)
    .first<{ value: string }>();
  return r?.value ?? "";
}

export async function setSetting(env: Env, key: string, value: string): Promise<void> {
  await env.DB.prepare(
    `INSERT INTO settings(key,value,updated_at) VALUES(?,?,?)
       ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
  )
    .bind(key, value, nowSec())
    .run();
}

// purgePending 清掉某座桥 pending-count 的边缘缓存（方案1：hook 命中缓存
// 不唤醒 Worker，状态变化时主动 purge）。没配 zone/token 时是空操作，
// 靠短 max-age 兜底。
export async function purgePending(env: Env, slug: string): Promise<void> {
  if (!env.CF_ZONE_ID || !env.CF_PURGE_TOKEN) return;
  const url = `${env.PUBLIC_URL}/pending-count?bridge=${encodeURIComponent(slug)}`;
  try {
    await fetch(`https://api.cloudflare.com/client/v4/zones/${env.CF_ZONE_ID}/purge_cache`, {
      method: "POST",
      headers: {
        Authorization: `Bearer ${env.CF_PURGE_TOKEN}`,
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ files: [url] }),
    });
  } catch {
    // purge 失败不影响主流程，缓存到期自然刷新
  }
}
