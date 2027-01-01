// 公开 API 与 Muse 接入 API：webhook 入队、租约队列、回复转发。
// 行为与 Go 版 v2.5.2 一致（classify/queue/service/public.go 移植），
// 平台差异：typing 只在 claim 后发一次，不做保活循环。
import type { Env } from "./env";
import {
  authBridge,
  errJson,
  getBridgeBySlug,
  json,
  nowSec,
  purgePending,
  setSetting,
  type BridgeRow,
} from "./db";
import { randomHex } from "./crypto";
import {
  displayName,
  tgEditMessage,
  tgSendChatAction,
  tgSendMessage,
  TgError,
  type TgMessage,
  type TgUpdate,
  type TgUser,
} from "./telegram";
import {
  contentOf,
  mediaFromTelegram,
  mediaHint,
  mediaPublic,
  parseMedia,
  type MediaInfo,
} from "./mediainfo";

const MAX_ATTEMPTS = 5;
const DEFAULT_LEASE = 180;

// JobContext 是回复/取回复所需的任务联合信息（job+message+conversation）。
export interface JobContext {
  job_id: number;
  message_id: number;
  bridge_id: number;
  conversation_id: number;
  status: string;
  attempts: number;
  lease_id: string;
  reply_tg_id: number;
  source: string;
  mcp_reply: string;
  mcp_reply_at: number;
  mcp_reply_media_id: number;
  media_json: string;
  last_error: string;
  chat_id: number;
  chat_type: string;
  chat_title: string;
  tg_message_id: number;
  reply_to_tg_id: number;
  text: string;
  content_kind: string;
  content_hint: string;
  sender_name: string;
  created_at: number;
}

export async function getJobContext(env: Env, jobId: number): Promise<JobContext | null> {
  return env.DB.prepare(
    `SELECT j.id AS job_id, j.message_id, j.bridge_id, m.conversation_id, j.status,
            j.attempts, COALESCE(j.lease_id,'') AS lease_id, j.reply_tg_id, m.source,
            COALESCE(j.mcp_reply,'') AS mcp_reply, j.mcp_reply_at, j.mcp_reply_media_id,
            COALESCE(m.media_json,'') AS media_json, COALESCE(j.last_error,'') AS last_error,
            c.chat_id, c.chat_type, COALESCE(c.title,'') AS chat_title,
            COALESCE(m.tg_message_id,0) AS tg_message_id,
            COALESCE(m.reply_to_tg_id,0) AS reply_to_tg_id,
            m.text, m.content_kind, COALESCE(m.content_hint,'') AS content_hint,
            COALESCE(m.sender_name,'') AS sender_name, m.created_at
       FROM jobs j
       JOIN messages m ON m.id=j.message_id
       JOIN conversations c ON c.id=m.conversation_id
      WHERE j.id=?`,
  )
    .bind(jobId)
    .first<JobContext>();
}

// reap 回收过期租约：attempts+1 放回队列，达到上限进死信。
export async function reap(env: Env): Promise<void> {
  const now = nowSec();
  // 先记下受影响的桥，回收后 purge 它们的 pending 缓存。
  const affected = await env.DB.prepare(
    `SELECT DISTINCT b.slug FROM jobs j JOIN bridges b ON b.id=j.bridge_id
      WHERE j.status='processing' AND j.claimed_at IS NOT NULL
        AND j.claimed_at + j.lease_seconds < ?`,
  )
    .bind(now)
    .all<{ slug: string }>();
  await env.DB.batch([
    env.DB.prepare(
      `UPDATE jobs SET status='pending', lease_id=NULL, claimed_at=NULL,
              attempts=attempts+1, updated_at=?,
              last_error=COALESCE(last_error,'lease expired')
        WHERE status='processing' AND claimed_at IS NOT NULL
          AND claimed_at + lease_seconds < ?`,
    ).bind(now, now),
    env.DB.prepare(
      `UPDATE jobs SET status='dead', lease_id=NULL, claimed_at=NULL, updated_at=?,
              last_error=COALESCE(last_error,'lease expired too many times')
        WHERE status='pending' AND attempts >= ?`,
    ).bind(now, MAX_ATTEMPTS),
  ]);
  for (const r of affected.results) await purgePending(env, r.slug);
}

async function pendingCount(env: Env, bridgeId: number): Promise<number> {
  const r = await env.DB.prepare(
    "SELECT COUNT(*) AS n FROM jobs WHERE bridge_id=? AND status='pending' AND next_retry_at<=?",
  )
    .bind(bridgeId, nowSec())
    .first<{ n: number }>();
  return r?.n ?? 0;
}

// ---------- 入队 ----------

interface Inbound {
  platform: string; // telegram / mcp，未来 wechat/qq/feishu 等
  chatId: number;
  chatType: string;
  chatTitle: string;
  source: string;
  tgMessageId: number;
  replyToTgId: number;
  senderId: number;
  senderName: string;
  senderUsername: string;
  text: string;
  contentKind: string;
  contentHint: string;
  mediaJson: string;
  updateId: number;
  isMention: boolean;
  isReplyToBot: boolean;
  needsReply: boolean;
  replyReason: string;
  createdAt: number;
}

// ingestInbound 定位/创建会话、写消息、按需建任务。update_id 幂等去重。
async function ingestInbound(
  env: Env,
  bridgeId: number,
  inb: Inbound,
): Promise<{ messageId: number; jobId: number; created: boolean }> {
  const now = nowSec();
  if (inb.updateId) {
    const dup = await env.DB.prepare(
      "SELECT id FROM messages WHERE bridge_id=? AND update_id=?",
    )
      .bind(bridgeId, inb.updateId)
      .first<{ id: number }>();
    if (dup) {
      const job = await env.DB.prepare("SELECT id FROM jobs WHERE message_id=?")
        .bind(dup.id)
        .first<{ id: number }>();
      return { messageId: dup.id, jobId: job?.id ?? 0, created: false };
    }
  }
  const conv = await env.DB.prepare(
    `INSERT INTO conversations (bridge_id, platform, chat_id, chat_type, title, last_message_at, created_at)
     VALUES (?,?,?,?,?,?,?)
     ON CONFLICT(bridge_id, chat_id) DO UPDATE SET
       platform=excluded.platform,
       last_message_at=excluded.last_message_at,
       title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE conversations.title END,
       chat_type=excluded.chat_type
     RETURNING id`,
  )
    .bind(bridgeId, inb.platform, inb.chatId, inb.chatType, inb.chatTitle, inb.createdAt, now)
    .first<{ id: number }>();
  const convId = conv!.id;
  let msg: { id: number } | null;
  try {
    msg = await env.DB.prepare(
      `INSERT INTO messages (bridge_id, conversation_id, direction, source, tg_message_id,
                             reply_to_tg_id, sender_id, sender_name, sender_username, text,
                             content_kind, content_hint, media_json, update_id, is_mention,
                             is_reply_to_bot, needs_reply, reply_reason, created_at)
       VALUES (?,?, 'in', ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
       RETURNING id`,
    )
      .bind(
        bridgeId,
        convId,
        inb.source,
        inb.tgMessageId || null,
        inb.replyToTgId || null,
        inb.senderId || null,
        inb.senderName,
        inb.senderUsername,
        inb.text,
        inb.contentKind,
        inb.contentHint,
        inb.mediaJson || null,
        inb.updateId || null,
        inb.isMention ? 1 : 0,
        inb.isReplyToBot ? 1 : 0,
        inb.needsReply ? 1 : 0,
        inb.replyReason,
        inb.createdAt,
      )
      .first<{ id: number }>();
  } catch (e) {
    // 并发重投撞唯一索引：按重复处理。
    if (inb.updateId && String(e).includes("UNIQUE")) {
      const dup = await env.DB.prepare(
        "SELECT id FROM messages WHERE bridge_id=? AND update_id=?",
      )
        .bind(bridgeId, inb.updateId)
        .first<{ id: number }>();
      if (dup) return { messageId: dup.id, jobId: 0, created: false };
    }
    throw e;
  }
  const messageId = msg!.id;
  let jobId = 0;
  if (inb.needsReply) {
    const job = await env.DB.prepare(
      `INSERT INTO jobs (message_id, bridge_id, status, created_at, updated_at)
       VALUES (?,?,'pending',?,?) RETURNING id`,
    )
      .bind(messageId, bridgeId, now, now)
      .first<{ id: number }>();
    jobId = job!.id;
  }
  return { messageId, jobId, created: true };
}

// ingestMcp MCP 消息入队，与 Telegram 共用队列，回复写回任务本身。
export async function ingestMcp(
  env: Env,
  bridge: BridgeRow,
  text: string,
  media: MediaInfo | null,
): Promise<number> {
  const now = nowSec();
  const { jobId } = await ingestInbound(env, bridge.id, {
    platform: "mcp",
    chatId: 0,
    chatType: "mcp",
    chatTitle: "MCP",
    source: "mcp",
    tgMessageId: 0,
    replyToTgId: 0,
    senderId: 0,
    senderName: "mcp",
    senderUsername: "",
    text,
    contentKind: media ? media.kind : "text",
    contentHint: media ? mediaHint(media) + (text ? `，配文：${text}` : "") : "",
    mediaJson: media ? JSON.stringify(media) : "",
    updateId: 0,
    isMention: false,
    isReplyToBot: false,
    needsReply: true,
    replyReason: "mcp",
    createdAt: now,
  });
  await purgePending(env, bridge.slug);
  return jobId;
}

// ---------- 分类（classify.go 移植） ----------

interface Verdict {
  shouldReply: boolean;
  isMention: boolean;
  isReplyToBot: boolean;
  reason: string;
}

function isSelf(u: TgUser, botId: number | null, botUsername: string): boolean {
  if (botId && u.id === botId) return true;
  return !!botUsername && (u.username || "").toLowerCase() === botUsername.toLowerCase();
}

function containsMention(text: string, username: string): boolean {
  if (!username) return false;
  const lower = text.toLowerCase();
  const target = "@" + username.toLowerCase();
  for (let i = 0; ; ) {
    const j = lower.indexOf(target, i);
    if (j < 0) return false;
    const end = j + target.length;
    if (end >= lower.length) return true;
    const next = lower[end];
    if (!/[\p{L}\p{N}_]/u.test(next)) return true;
    i = end;
  }
}

function trigger(m: TgMessage, bridge: BridgeRow): Verdict {
  const botId = bridge.bot_id;
  const botUsername = bridge.bot_username || "";
  if (m.from?.is_bot && isSelf(m.from, botId, botUsername)) {
    return { shouldReply: false, isMention: false, isReplyToBot: false, reason: "self_message" };
  }
  const text = m.text || m.caption || "";
  const entities = [...(m.entities || []), ...(m.caption_entities || [])];
  let isMention = false;
  for (const e of entities) {
    if (e.type === "mention") {
      // entity offset/length 是 UTF-16 码元，JS 字符串下标正好一致。
      const name = text.slice(e.offset, e.offset + e.length).replace(/^@/, "");
      if (name.toLowerCase() === botUsername.toLowerCase() && botUsername) isMention = true;
    } else if (e.type === "text_mention" && e.user) {
      if (botId && e.user.id === botId) isMention = true;
      if (botUsername && (e.user.username || "").toLowerCase() === botUsername.toLowerCase()) {
        isMention = true;
      }
    }
  }
  if (!isMention && containsMention(text, botUsername)) isMention = true;
  const rt = m.reply_to_message;
  const isReplyToBot = !!(rt?.from?.is_bot && isSelf(rt.from, botId, botUsername));

  switch (m.chat.type) {
    case "private":
      return { shouldReply: true, isMention, isReplyToBot, reason: "private" };
    case "group":
    case "supergroup":
      if (isMention) return { shouldReply: true, isMention, isReplyToBot, reason: "mention" };
      if (isReplyToBot) {
        return { shouldReply: true, isMention, isReplyToBot, reason: "reply_to_bot" };
      }
      return { shouldReply: false, isMention, isReplyToBot, reason: "group_no_trigger" };
    default:
      return {
        shouldReply: false,
        isMention,
        isReplyToBot,
        reason: "unsupported_chat_" + m.chat.type,
      };
  }
}

function classify(m: TgMessage, bridge: BridgeRow, allowed: number[]): Verdict {
  const v = trigger(m, bridge);
  if (!v.shouldReply) return v;
  if (allowed.length === 0) return { ...v, shouldReply: false, reason: "no_allowed_users" };
  if (!m.from) return { ...v, shouldReply: false, reason: "no_sender" };
  if (!allowed.includes(m.from.id)) {
    return { ...v, shouldReply: false, reason: "user_not_allowed" };
  }
  return v;
}

function parseIDs(csv: string | null): number[] {
  if (!csv) return [];
  return csv
    .split(",")
    .map((s) => parseInt(s.trim(), 10))
    .filter((n) => Number.isFinite(n));
}

// ---------- webhook 入队（IngestUpdate 移植） ----------

async function ingestUpdate(
  env: Env,
  bridge: BridgeRow,
  up: TgUpdate,
): Promise<{ message_id: number; queued: boolean; reason: string }> {
  const m = up.message || up.edited_message;
  if (!m) return { message_id: 0, queued: false, reason: "no_message" };
  const allowed = parseIDs(bridge.allowed_user_ids);
  const verdict = classify(m, bridge, allowed);
  if (
    verdict.reason === "no_allowed_users" ||
    verdict.reason === "no_sender" ||
    verdict.reason === "user_not_allowed"
  ) {
    // 被挡下的触发消息记 blocked 提示，后台详情页显示发送者 ID 方便照填。
    await setSetting(
      env,
      `blocked:${bridge.id}`,
      JSON.stringify({
        sender_id: m.from?.id ?? 0,
        sender_name: displayName(m.from),
        at: nowSec(),
      }),
    );
    return { message_id: 0, queued: false, reason: verdict.reason };
  }
  if (verdict.reason === "self_message" || verdict.reason.startsWith("unsupported_chat_")) {
    return { message_id: 0, queued: false, reason: verdict.reason };
  }
  if (!verdict.shouldReply) {
    // 群闲聊：名单内留记录，陌生人丢弃。
    if (!m.from || !allowed.includes(m.from.id)) {
      return { message_id: 0, queued: false, reason: verdict.reason };
    }
  }
  const { text, kind, hint } = contentOf(m);
  const media = mediaFromTelegram(m);
  const { messageId, created } = await ingestInbound(env, bridge.id, {
    platform: "telegram",
    chatId: m.chat.id,
    chatType: m.chat.type,
    chatTitle: m.chat.title || displayName(m.from),
    source: "telegram",
    tgMessageId: m.message_id,
    replyToTgId: m.reply_to_message?.message_id ?? 0,
    senderId: m.from?.id ?? 0,
    senderName: displayName(m.from),
    senderUsername: m.from?.username || "",
    text,
    contentKind: kind,
    contentHint: hint,
    mediaJson: media ? JSON.stringify(media) : "",
    updateId: up.update_id,
    isMention: verdict.isMention,
    isReplyToBot: verdict.isReplyToBot,
    needsReply: verdict.shouldReply,
    replyReason: verdict.reason,
    createdAt: m.date || nowSec(),
  });
  if (created && verdict.shouldReply) await purgePending(env, bridge.slug);
  return { message_id: messageId, queued: created && verdict.shouldReply, reason: verdict.reason };
}

// ---------- 回复（SendReply 移植） ----------

function normalizeLegacyMarkdown(s: string): string {
  return s.replace(/([*_])\1+/g, "$1");
}

function isParseError(e: unknown): boolean {
  const d = (e instanceof Error ? e.message : "").toLowerCase();
  return (
    d.includes("parse entities") ||
    d.includes("can't find end") ||
    d.includes("unsupported start tag") ||
    d.includes("unmatched")
  );
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

// 429 按 retry_after 重试，最多 3 次；其余错误直接抛。
async function withRetry<T>(fn: () => Promise<T>): Promise<T> {
  let last: unknown;
  for (let i = 0; i < 3; i++) {
    try {
      return await fn();
    } catch (e) {
      last = e;
      const retryAfter = e instanceof TgError ? e.retryAfter : 0;
      if (!retryAfter) throw e;
      await sleep(Math.min(retryAfter, 30) * 1000);
    }
  }
  throw last;
}

// splitText 按 4096 切分，优先段落/换行边界，尽量不切坏代码块。
function splitText(text: string, limit = 4096): string[] {
  text = text.replace(/\r\n/g, "\n");
  const chars = Array.from(text);
  if (chars.length <= limit) return [text];
  const parts: string[] = [];
  let rest = text;
  let openFence = "";
  while (Array.from(rest).length > limit) {
    const head = Array.from(rest).slice(0, limit).join("");
    let cut = head.length;
    const para = head.lastIndexOf("\n\n");
    const nl = head.lastIndexOf("\n");
    if (para > limit / 2) cut = para;
    else if (nl > limit / 2) cut = nl;
    let chunk = rest.slice(0, cut);
    rest = rest.slice(cut).replace(/^\n+/, "");
    if ((chunk.match(/```/g) || []).length % 2 === 1) {
      chunk += "\n```";
      openFence = "```\n";
    }
    if (openFence) {
      chunk = openFence + chunk;
      openFence = (chunk.match(/```/g) || []).length % 2 === 1 ? "```\n" : "";
    }
    parts.push(chunk);
  }
  if (openFence) rest = openFence + rest;
  if (rest.trim()) parts.push(rest);
  return parts;
}

async function ackJob(env: Env, jobId: number, leaseId: string): Promise<boolean> {
  const r = await env.DB.prepare(
    `UPDATE jobs SET status='done', lease_id=NULL, claimed_at=NULL, updated_at=?
      WHERE id=? AND lease_id=? AND status='processing'`,
  )
    .bind(nowSec(), jobId, leaseId)
    .run();
  return (r.meta.changes ?? 0) > 0;
}

async function insertOutbound(
  env: Env,
  bridgeId: number,
  convId: number,
  tgMessageId: number,
  replyTo: number,
  text: string,
  kind: string,
  partsJson: string,
  source: string,
  senderName: string,
): Promise<void> {
  const now = nowSec();
  await env.DB.batch([
    env.DB.prepare(
      `INSERT INTO messages (bridge_id, conversation_id, direction, source, tg_message_id,
                             reply_to_tg_id, sender_name, text, content_kind, tg_parts, created_at)
       VALUES (?,?,'out',?,?,?,?,?,?,?,?)`,
    ).bind(
      bridgeId,
      convId,
      source,
      tgMessageId || null,
      replyTo || null,
      senderName,
      text,
      kind,
      partsJson || null,
      now,
    ),
    env.DB.prepare("UPDATE conversations SET last_message_at=? WHERE id=?").bind(now, convId),
  ]);
}

export interface ReplyResult {
  source: string;
  tg_message_id?: number;
  parts: number;
  draft?: boolean;
  sent_ids?: number[];
}

// sendReply 把回复发回 Telegram 或写回 MCP 任务。租约不符抛 lease_mismatch。
export async function sendReply(
  env: Env,
  bridge: BridgeRow,
  jobId: number,
  leaseId: string,
  text: string,
  mode: string,
  parseMode: string,
  autoAck: boolean,
): Promise<ReplyResult> {
  if (!mode) mode = "final";
  if (mode !== "draft" && mode !== "final") throw new Error("mode 只能是 draft 或 final");
  const job = await getJobContext(env, jobId);
  if (!job || job.bridge_id !== bridge.id) throw new Error("not_found");
  if (job.status !== "processing" || job.lease_id !== leaseId) {
    throw new Error("lease_mismatch");
  }
  if (!text.trim()) text = "…";

  if (job.source === "mcp") {
    const now = nowSec();
    if (mode === "draft") {
      await env.DB.prepare("UPDATE jobs SET mcp_reply=?, updated_at=? WHERE id=?")
        .bind(text, now, jobId)
        .run();
      return { source: "mcp", parts: 1, draft: true, sent_ids: [] };
    }
    await insertOutbound(
      env, bridge.id, job.conversation_id, 0, 0, text, "text", "", "mcp", "muse",
    );
    await env.DB.prepare(
      "UPDATE jobs SET mcp_reply=?, mcp_reply_at=?, updated_at=? WHERE id=?",
    )
      .bind(text, now, now, jobId)
      .run();
    // MCP final 强制 ack，调用方等的是回复本身。
    if (!(await ackJob(env, jobId, leaseId))) throw new Error("lease_mismatch");
    await purgePending(env, bridge.slug);
    return { source: "mcp", parts: 1, draft: false, sent_ids: [] };
  }

  if (parseMode === "Markdown") text = normalizeLegacyMarkdown(text);
  const parts = splitText(text);
  const sentIds: number[] = [];

  const send = async (body: string, replyTo: number): Promise<number> => {
    try {
      return await withRetry(() =>
        tgSendMessage(env, bridge, job.chat_id, body, replyTo, parseMode),
      );
    } catch (e) {
      if (parseMode && isParseError(e)) {
        return tgSendMessage(env, bridge, job.chat_id, body, replyTo, "");
      }
      throw e;
    }
  };
  const edit = async (msgId: number, body: string): Promise<void> => {
    try {
      await withRetry(() => tgEditMessage(env, bridge, job.chat_id, msgId, body, parseMode));
    } catch (e) {
      if (parseMode && isParseError(e)) {
        return tgEditMessage(env, bridge, job.chat_id, msgId, body, "");
      }
      throw e;
    }
  };

  let replyTgId = job.reply_tg_id;
  if (!replyTgId) {
    replyTgId = await send(parts[0], job.reply_to_tg_id);
    await env.DB.prepare("UPDATE jobs SET reply_tg_id=?, updated_at=? WHERE id=?")
      .bind(replyTgId, nowSec(), jobId)
      .run();
  } else {
    await edit(replyTgId, parts[0]);
  }
  sentIds.push(replyTgId);
  if (mode === "draft") {
    return { source: "telegram", tg_message_id: replyTgId, parts: parts.length, draft: true, sent_ids: sentIds };
  }
  const partsJson: { index: number; message_id: number; text: string }[] = [];
  for (let i = 0; i < parts.length; i++) {
    let msgId = replyTgId;
    if (i > 0) {
      msgId = await send(parts[i], 0);
      sentIds.push(msgId);
    }
    partsJson.push({ index: i, message_id: msgId, text: parts[i] });
  }
  await insertOutbound(
    env, bridge.id, job.conversation_id, replyTgId, job.tg_message_id,
    text, "text", JSON.stringify(partsJson), "telegram", "bot",
  );
  if (autoAck) {
    if (!(await ackJob(env, jobId, leaseId))) throw new Error("lease_mismatch");
    await purgePending(env, bridge.slug);
  }
  return {
    source: "telegram",
    tg_message_id: replyTgId,
    parts: parts.length,
    draft: false,
    sent_ids: sentIds,
  };
}

// ---------- 路由 ----------

async function readBody(req: Request): Promise<Record<string, unknown> | null> {
  try {
    const v = (await req.json()) as unknown;
    return v && typeof v === "object" ? (v as Record<string, unknown>) : null;
  } catch {
    return null;
  }
}

function intParam(s: string | null, def: number): number {
  if (!s) return def;
  const n = parseInt(s.trim(), 10);
  return Number.isFinite(n) ? n : def;
}

export async function handleApi(env: Env, req: Request, url: URL): Promise<Response | null> {
  const path = url.pathname;
  const method = req.method;

  if (method === "GET" && path === "/health") {
    return json({ ok: true, service: "muse-bridge" });
  }

  // Telegram webhook：slug 定位桥，secret 请求头校验。
  const tgMatch = path.match(/^\/tg\/([^/]+)$/);
  if (method === "POST" && tgMatch) {
    const bridge = await getBridgeBySlug(env, decodeURIComponent(tgMatch[1]));
    if (!bridge) return errJson(404, "bridge not found");
    if (req.headers.get("X-Telegram-Bot-Api-Secret-Token") !== bridge.webhook_secret) {
      return errJson(403, "secret mismatch");
    }
    if (bridge.status !== "active") return json({ ok: true, skipped: "paused" });
    const up = (await req.json().catch(() => null)) as TgUpdate | null;
    if (!up || typeof up.update_id !== "number") return errJson(400, "invalid update");
    const res = await ingestUpdate(env, bridge, up);
    return json({ ok: true, ...res });
  }

  // pending-count：无鉴权只读一个数字，响应走边缘缓存（方案1），
  // 状态变化时 purgePending 主动清缓存；没配 zone 时短缓存兜底。
  if (method === "GET" && path === "/pending-count") {
    await reap(env);
    const slug = url.searchParams.get("bridge") || "";
    const hasToken = (req.headers.get("Authorization") || "").startsWith("Bearer ");
    if (hasToken) {
      const auth = await authBridge(env, req);
      if ("error" in auth) return auth.error;
      return json({ ok: true, pending: await pendingCount(env, auth.bridge.id) });
    }
    if (!slug) {
      return errJson(400, "必须指定桥：加 ?bridge=<桥标识> 参数，或带上 Bearer 令牌");
    }
    const bridge = await getBridgeBySlug(env, slug);
    if (!bridge) return errJson(404, "bridge not found");
    const pending = bridge.status === "active" ? await pendingCount(env, bridge.id) : 0;
    const maxAge = env.CF_ZONE_ID && env.CF_PURGE_TOKEN ? 3600 : 15;
    return json({ ok: true, pending }, 200, {
      "Cache-Control": `public, max-age=${maxAge}`,
    });
  }

  const isApi =
    (method === "GET" && (path === "/poll" || path === "/stats")) ||
    (method === "POST" && ["/reply", "/ack", "/fail", "/extend"].includes(path));
  if (!isApi) return null;

  const auth = await authBridge(env, req);
  if ("error" in auth) return auth.error;
  const bridge = auth.bridge;
  const now = nowSec();

  if (method === "GET" && path === "/poll") {
    await reap(env);
    let limit = intParam(url.searchParams.get("limit"), 5);
    if (limit <= 0) limit = 5;
    if (limit > 50) limit = 50;
    let lease = intParam(url.searchParams.get("lease_seconds"), DEFAULT_LEASE);
    if (lease < 30) lease = 30;
    if (lease > 900) lease = 900;
    const leaseId = randomHex(16);
    const rows = await env.DB.prepare(
      `SELECT id FROM jobs WHERE bridge_id=? AND status='pending' AND next_retry_at<=?
        ORDER BY id LIMIT ?`,
    )
      .bind(bridge.id, now, limit)
      .all<{ id: number }>();
    const claimed: Record<string, unknown>[] = [];
    const typingChats = new Set<number>();
    for (const { id } of rows.results) {
      const r = await env.DB.prepare(
        `UPDATE jobs SET status='processing', lease_id=?, claimed_at=?, lease_seconds=?, updated_at=?
          WHERE id=? AND status='pending'`,
      )
        .bind(leaseId, now, lease, now, id)
        .run();
      if (!r.meta.changes) continue; // 并发认领抢先了
      const row = await env.DB.prepare(
        `SELECT j.id, j.message_id, j.attempts, m.source,
                COALESCE(m.tg_message_id,0) AS tg_message_id,
                COALESCE(m.sender_id,0) AS sender_id, COALESCE(m.sender_name,'') AS sender_name,
                COALESCE(m.sender_username,'') AS sender_username,
                m.text, m.content_kind, COALESCE(m.content_hint,'') AS content_hint,
                COALESCE(m.reply_to_tg_id,0) AS reply_to_tg_id, m.created_at,
                m.is_mention, m.is_reply_to_bot, COALESCE(m.media_json,'') AS media_json,
                c.chat_id, c.chat_type, COALESCE(c.title,'') AS chat_title
           FROM jobs j
           JOIN messages m ON m.id=j.message_id
           JOIN conversations c ON c.id=m.conversation_id
          WHERE j.id=?`,
      )
        .bind(id)
        .first<Record<string, unknown>>();
      if (!row) continue;
      const msg: Record<string, unknown> = {
        id: row.id,
        source: row.source,
        message_id: row.tg_message_id,
        chat_id: row.chat_id,
        chat_type: row.chat_type,
        chat_title: row.chat_title,
        from_id: row.sender_id,
        from_username: row.sender_username,
        from_name: row.sender_name,
        text: row.text,
        content_kind: row.content_kind,
        content_hint: row.content_hint,
        reply_to_message_id: row.reply_to_tg_id,
        is_mention: !!row.is_mention,
        is_reply_to_bot: !!row.is_reply_to_bot,
        attempts: row.attempts,
        created_at: row.created_at,
        lease_id: leaseId,
      };
      const media = parseMedia(row.media_json as string);
      if (media) msg.media = mediaPublic(media, row.message_id as number);
      claimed.push(msg);
      if (row.source !== "mcp") typingChats.add(row.chat_id as number);
    }
    if (claimed.length) await purgePending(env, bridge.slug);
    // claim 后发一次 typing（不做保活），失败忽略。
    for (const chatId of typingChats) {
      try {
        await tgSendChatAction(env, bridge, chatId);
      } catch {
        /* 忽略 */
      }
    }
    return json({ ok: true, lease_id: leaseId, messages: claimed });
  }

  if (method === "GET" && path === "/stats") {
    await reap(env);
    const countsRows = await env.DB.prepare(
      "SELECT status, COUNT(*) AS n FROM jobs WHERE bridge_id=? GROUP BY status",
    )
      .bind(bridge.id)
      .all<{ status: string; n: number }>();
    const counts: Record<string, number> = {};
    for (const r of countsRows.results) counts[r.status] = r.n;
    const dead = await env.DB.prepare(
      `SELECT j.id, c.chat_id, m.text, j.attempts,
              COALESCE(j.last_error,'') AS last_error, j.updated_at
         FROM jobs j
         JOIN messages m ON m.id=j.message_id
         JOIN conversations c ON c.id=m.conversation_id
        WHERE j.status='dead' AND j.bridge_id=?
        ORDER BY j.updated_at DESC LIMIT 10`,
    )
      .bind(bridge.id)
      .all<{ id: number; chat_id: number; text: string; attempts: number; last_error: string; updated_at: number }>();
    return json({
      ok: true,
      counts,
      recent_dead: dead.results.map((d) => ({
        id: d.id,
        chat_id: d.chat_id,
        text: d.text.length > 200 ? d.text.slice(0, 200) + "…" : d.text,
        attempts: d.attempts,
        error: d.last_error,
        updated_at: d.updated_at,
      })),
    });
  }

  const body = await readBody(req);
  if (!body) return errJson(400, "请求体必须是 JSON");

  if (path === "/reply") {
    const autoAck = body.ack === undefined ? true : !!body.ack;
    try {
      const res = await sendReply(
        env,
        bridge,
        Number(body.id) || 0,
        String(body.lease_id || ""),
        String(body.text || ""),
        String(body.mode || ""),
        String(body.parse_mode || ""),
        autoAck,
      );
      return json({
        ok: true,
        source: res.source,
        tg_message_id: res.tg_message_id ?? 0,
        parts: res.parts,
        draft: !!res.draft,
        sent_ids: res.sent_ids ?? [],
      });
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      if (msg === "lease_mismatch") {
        return errJson(409, "lease_mismatch：租约已过期或消息已被重新认领");
      }
      if (msg === "not_found") return errJson(404, "任务不存在");
      return errJson(502, msg);
    }
  }

  if (path === "/ack") {
    const ids = Array.isArray(body.ids) ? body.ids.map(Number) : [];
    const leaseId = String(body.lease_id || "");
    let acked = 0;
    for (const id of ids) {
      const job = await getJobContext(env, id);
      if (!job || job.bridge_id !== bridge.id) continue;
      if (await ackJob(env, id, leaseId)) acked++;
    }
    if (acked) await purgePending(env, bridge.slug);
    return json({ ok: true, acked });
  }

  if (path === "/fail") {
    const id = Number(body.id) || 0;
    const leaseId = String(body.lease_id || "");
    const job = await getJobContext(env, id);
    if (!job || job.bridge_id !== bridge.id) return errJson(404, "任务不存在");
    if (job.status !== "processing" || job.lease_id !== leaseId) {
      return errJson(409, "lease_mismatch");
    }
    const attempts = job.attempts + 1;
    const reason = String(body.error || "").slice(0, 500);
    let status: string;
    let retryAfter = 0;
    if (attempts >= MAX_ATTEMPTS) {
      status = "dead";
      await env.DB.prepare(
        `UPDATE jobs SET status='dead', attempts=?, last_error=?, lease_id=NULL,
                claimed_at=NULL, updated_at=? WHERE id=?`,
      )
        .bind(attempts, reason, now, id)
        .run();
    } else {
      status = "pending";
      retryAfter = Math.min(10 << (attempts - 1), 600);
      await env.DB.prepare(
        `UPDATE jobs SET status='pending', attempts=?, last_error=?, next_retry_at=?,
                lease_id=NULL, claimed_at=NULL, updated_at=? WHERE id=?`,
      )
        .bind(attempts, reason, now + retryAfter, now, id)
        .run();
    }
    await purgePending(env, bridge.slug);
    return json({ ok: true, status, attempts, retry_in_sec: retryAfter });
  }

  // /extend
  const id = Number(body.id) || 0;
  const leaseId = String(body.lease_id || "");
  let leaseSeconds = Number(body.lease_seconds) || 0;
  if (leaseSeconds < 30) leaseSeconds = 30;
  if (leaseSeconds > 900) leaseSeconds = 900;
  const job = await getJobContext(env, id);
  if (!job || job.bridge_id !== bridge.id) return errJson(404, "任务不存在");
  const r = await env.DB.prepare(
    `UPDATE jobs SET claimed_at=?, lease_seconds=?, updated_at=?
      WHERE id=? AND lease_id=? AND status='processing'`,
  )
    .bind(now, leaseSeconds, now, id, leaseId)
    .run();
  if (!r.meta.changes) return errJson(409, "lease_mismatch");
  return json({ ok: true, lease_id: leaseId, expires_at: now + leaseSeconds });
}
