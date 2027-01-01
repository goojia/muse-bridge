// 媒体收发：
//   - 接收：Telegram 消息只存 file_id，Muse 在 /poll 里看到 media 元数据和
//     download_path，GET /media/{消息id} 时桥才去 Telegram 下载并缓存到 R2，
//     之后直接发缓存。webhook 入库不被下载拖慢，没人看的媒体也不占存储。
//   - 发送：POST /reply-media 以 multipart 上传文件，桥按类型调
//     sendPhoto / sendVideo / sendDocument 等发出，并记录出站流水；
//     MCP 来源任务不碰 Telegram，文件存 R2 由 MCP 调用方取走。
//   - POST /upload 先传文件拿 upload_id，供 MCP send_message 引用，免 base64。
//
// 媒体只能被所属桥的令牌取到；后台记录页走管理员会话，不限桥。
import type { Env } from "./env";
import { authBridge, errJson, getBridgeById, json, nowSec, purgePending } from "./db";
import type { BridgeRow } from "./db";
import { randomHex, sha256Hex } from "./crypto";
import { tgDownloadFile, tgGetFile, tgSendMedia } from "./telegram";
import type { TgMessage } from "./telegram";
import {
  MAX_PHOTO,
  MAX_UPLOAD,
  TG_DOWNLOAD_MAX,
  defaultFileName,
  detectKind,
  mediaFromTelegram,
  mediaHint,
  parseMedia,
  sanitizeFileName,
  validKind,
} from "./mediainfo";
import type { MediaInfo } from "./mediainfo";
import { getJobContext } from "./api";

const INLINE_KINDS = new Set(["photo", "video", "animation", "video_note", "voice", "audio", "sticker"]);

const MIME_BY_EXT: Record<string, string> = {
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".png": "image/png",
  ".gif": "image/gif",
  ".webp": "image/webp",
  ".mp4": "video/mp4",
  ".mov": "video/quicktime",
  ".webm": "video/webm",
  ".mp3": "audio/mpeg",
  ".m4a": "audio/mp4",
  ".ogg": "audio/ogg",
  ".opus": "audio/opus",
  ".wav": "audio/wav",
  ".pdf": "application/pdf",
};

export async function handleMedia(env: Env, req: Request, url: URL): Promise<Response | null> {
  const path = url.pathname;
  const mediaMatch = path.match(/^\/media\/(\d+)$/);
  if (mediaMatch && req.method === "GET") {
    const auth = await authBridge(env, req);
    if ("error" in auth) return auth.error;
    return serveMedia(env, req, parseInt(mediaMatch[1], 10), auth.bridge.id);
  }
  const adminMatch = path.match(/^\/admin-media\/(\d+)$/);
  if (adminMatch && req.method === "GET") {
    if (!(await checkAdminSession(env, req))) return errJson(401, "未登录");
    return serveMedia(env, req, parseInt(adminMatch[1], 10), 0);
  }
  if (path === "/reply-media" && req.method === "POST") {
    const auth = await authBridge(env, req);
    if ("error" in auth) return auth.error;
    return handleReplyMedia(env, req, auth.bridge);
  }
  if (path === "/upload" && req.method === "POST") {
    const auth = await authBridge(env, req);
    if ("error" in auth) return auth.error;
    return handleUpload(env, req, auth.bridge);
  }
  return null;
}

// checkAdminSession 校验后台会话 cookie（mb_admin，库里存 sha256 摘要）。
async function checkAdminSession(env: Env, req: Request): Promise<boolean> {
  const cookie = req.headers.get("Cookie") || "";
  const m = cookie.match(/(?:^|;\s*)mb_admin=([^;]+)/);
  if (!m) return false;
  const hash = await sha256Hex(decodeURIComponent(m[1]));
  const row = await env.DB.prepare(
    "SELECT id FROM sessions WHERE token_hash=? AND expires_at>?",
  )
    .bind(hash, nowSec())
    .first<{ id: number }>();
  return !!row;
}

// serveMedia 发媒体本体。bridgeId=0 表示管理员，不限桥。
async function serveMedia(
  env: Env,
  req: Request,
  messageId: number,
  bridgeId: number,
): Promise<Response> {
  const mm = await env.DB.prepare(
    "SELECT id, bridge_id, media_json FROM messages WHERE id=?",
  )
    .bind(messageId)
    .first<{ id: number; bridge_id: number; media_json: string | null }>();
  if (!mm || (bridgeId !== 0 && mm.bridge_id !== bridgeId)) {
    // 跨桥和不存在不区分，避免拿 id 探测别的桥的媒体。
    return errJson(404, "媒体不存在");
  }
  const media = parseMedia(mm.media_json);
  if (!media) return errJson(404, "这条消息没有媒体");

  let obj: R2ObjectBody | null = null;
  if (media.local_path) {
    obj = await env.MEDIA.get(media.local_path);
  }
  if (!obj) {
    // 还没缓存（或缓存被清了）：去 Telegram 下载并缓存到 R2。
    const cached = await downloadMediaCache(env, mm.id, mm.bridge_id, media);
    if (cached instanceof Response) return cached;
    obj = cached;
  }

  const filename = defaultFileName(media, messageId);
  const disposition = INLINE_KINDS.has(media.kind) ? "inline" : "attachment";
  const headers = new Headers();
  headers.set(
    "Content-Disposition",
    `${disposition}; filename*=UTF-8''${encodeURIComponent(filename)}`,
  );
  const mime = media.mime_type || obj.httpMetadata?.contentType || "application/octet-stream";
  headers.set("Content-Type", mime);
  headers.set("Cache-Control", "private, max-age=86400");
  headers.set("Accept-Ranges", "bytes");

  // Range 请求：视频拖动进度条等场景。R2 get 带 range 直接取片段。
  const range = parseRange(req.headers.get("Range"), obj.size);
  if (range) {
    const part = await env.MEDIA.get(media.local_path as string, { range });
    if (part) {
      headers.set(
        "Content-Range",
        `bytes ${range.offset}-${range.offset + part.size - 1}/${obj.size}`,
      );
      headers.set("Content-Length", String(part.size));
      return new Response(part.body, { status: 206, headers });
    }
  }
  headers.set("Content-Length", String(obj.size));
  return new Response(obj.body, { status: 200, headers });
}

function parseRange(
  header: string | null,
  size: number,
): { offset: number; length: number } | null {
  if (!header) return null;
  const m = header.match(/^bytes=(\d*)-(\d*)$/);
  if (!m || (m[1] === "" && m[2] === "")) return null;
  if (m[1] === "") {
    // 后缀形式 bytes=-N：取最后 N 字节
    const n = parseInt(m[2], 10);
    if (!n) return null;
    const offset = Math.max(0, size - n);
    return { offset, length: size - offset };
  }
  const offset = parseInt(m[1], 10);
  if (offset >= size) return null;
  const end = m[2] === "" ? size - 1 : Math.min(parseInt(m[2], 10), size - 1);
  if (end < offset) return null;
  return { offset, length: end - offset + 1 };
}

// downloadMediaCache 从 Telegram 下载媒体缓存到 R2 并回写 media_json。
// 失败返回可直接回的 Response（超限 413，其余 502）。
async function downloadMediaCache(
  env: Env,
  messageId: number,
  bridgeId: number,
  media: MediaInfo,
): Promise<R2ObjectBody | Response> {
  if (!media.file_id) return errJson(404, "媒体文件已不在服务器上");
  if ((media.file_size || 0) > TG_DOWNLOAD_MAX) return tooBig(media.file_size || 0);
  const bridge = await getBridgeById(env, bridgeId);
  if (!bridge) return errJson(404, "媒体不存在");
  try {
    const info = await tgGetFile(env, bridge, media.file_id);
    if ((info.file_size || 0) > TG_DOWNLOAD_MAX) return tooBig(info.file_size || 0);
    if (!info.file_path) return errJson(502, "从 Telegram 下载媒体失败: Telegram 没返回文件路径");
    const data = await tgDownloadFile(env, bridge, info.file_path);
    if (data.byteLength > TG_DOWNLOAD_MAX) return tooBig(data.byteLength);

    // 扩展名优先用 Telegram 给的 file_path，其次按元数据推。
    let ext = (info.file_path.match(/\.[a-z0-9]+$/i)?.[0] || "").toLowerCase();
    if (!ext || ext.length > 10) {
      const name = defaultFileName(media, messageId);
      ext = name.match(/\.[a-z0-9]+$/i)?.[0]?.toLowerCase() || "";
    }
    const key = `media/${bridgeId}/cache-${messageId}${ext}`;
    const mime = media.mime_type || MIME_BY_EXT[ext] || "application/octet-stream";
    await env.MEDIA.put(key, data, { httpMetadata: { contentType: mime } });

    media.local_path = key;
    media.file_size = data.byteLength;
    if (!media.mime_type) media.mime_type = mime;
    await env.DB.prepare("UPDATE messages SET media_json=? WHERE id=?")
      .bind(JSON.stringify(media), messageId)
      .run();

    const obj = await env.MEDIA.get(key);
    if (!obj) return errJson(502, "媒体缓存写入失败");
    return obj;
  } catch (e) {
    return errJson(502, "从 Telegram 下载媒体失败: " + (e instanceof Error ? e.message : String(e)));
  }
}

function tooBig(size: number): Response {
  return errJson(
    413,
    `文件 ${(size / (1 << 20)).toFixed(1)}MB 超过 Telegram 机器人下载的 20MB 上限，桥取不到本体`,
  );
}

// insertOutboundMedia 记录一条带媒体的出站消息，返回消息 id。
async function insertOutboundMedia(
  env: Env,
  bridgeId: number,
  convId: number,
  tgMessageId: number,
  replyTo: number,
  caption: string,
  kind: string,
  media: MediaInfo,
  source: string,
): Promise<number> {
  const now = nowSec();
  const r = await env.DB.prepare(
    `INSERT INTO messages(bridge_id, conversation_id, direction, source, tg_message_id,
       reply_to_tg_id, text, content_kind, media_json, created_at)
     VALUES(?,?, 'out', ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
  )
    .bind(
      bridgeId,
      convId,
      source,
      tgMessageId || null,
      replyTo || null,
      caption,
      kind,
      JSON.stringify(media),
      now,
    )
    .first<{ id: number }>();
  await env.DB.prepare("UPDATE conversations SET last_message_at=? WHERE id=?")
    .bind(now, convId)
    .run();
  return r?.id ?? 0;
}

// extractSentMedia 从 Telegram 发送结果里提取媒体 file_id 等信息。
function extractSentMedia(sent: TgMessage, media: MediaInfo): void {
  const got = mediaFromTelegram(sent);
  if (got?.file_id) {
    media.file_id = got.file_id;
    media.file_unique_id = got.file_unique_id;
  }
}

// handleReplyMedia 是 POST /reply-media（multipart/form-data）。
//
// 字段：file（文件本体，必填）、id+lease_id（回复某条任务）或
// chat_id（主动发到已有会话）、caption（或 text）、kind（可空自动判断，
// document 表示原样发文件）、parse_mode、ack（默认 true）。
// 媒体发送即定稿：成功后自动 ack（MCP 任务强制 ack）。
async function handleReplyMedia(env: Env, req: Request, bridge: BridgeRow): Promise<Response> {
  let form: FormData;
  try {
    form = await req.formData();
  } catch {
    return errJson(400, "需要 multipart/form-data");
  }
  const file = form.get("file");
  if (!(file instanceof File)) return errJson(400, "缺少 file 文件字段");
  const data = await file.arrayBuffer();
  if (data.byteLength === 0) return errJson(400, "文件为空");
  if (data.byteLength > MAX_UPLOAD) {
    return errJson(413, "文件超过 Telegram 机器人发送的 50MB 上限");
  }

  const jobId = parseInt(String(form.get("id") || "0"), 10) || 0;
  const chatId = parseInt(String(form.get("chat_id") || "0"), 10) || 0;
  const leaseId = String(form.get("lease_id") || "");
  const caption = String(form.get("caption") || form.get("text") || "");
  const parseMode = String(form.get("parse_mode") || "");
  const autoAck = String(form.get("ack") || "") !== "false";
  const mimeType = file.type || "";
  let kind = String(form.get("kind") || "").trim();
  if (!kind) kind = detectKind(mimeType, file.name);
  if (!validKind(kind)) {
    return errJson(400, "kind 只能是 photo/video/document/audio/voice/animation/video_note");
  }
  if (kind === "photo" && data.byteLength > MAX_PHOTO) {
    return errJson(413, "图片超过 Telegram 的 10MB 上限，改用 kind=document 原样发送");
  }
  let filename = sanitizeFileName(file.name);
  if (filename === "file") filename = defaultFileName({ kind, mime_type: mimeType }, 0);
  const media: MediaInfo = {
    kind,
    file_name: filename,
    mime_type: mimeType,
    file_size: data.byteLength,
  };

  // 主动发送：没有任务上下文，只认已有会话，避免凭空给陌生 chat 发东西。
  if (!jobId) {
    if (!chatId) return errJson(400, "需要 id（任务）或 chat_id（主动发送）");
    const conv = await env.DB.prepare(
      "SELECT id FROM conversations WHERE bridge_id=? AND chat_id=?",
    )
      .bind(bridge.id, chatId)
      .first<{ id: number }>();
    if (!conv) return errJson(404, "任务或会话不存在");
    const sent = await sendTelegramMedia(env, bridge, chatId, 0, media, data, caption, parseMode);
    if (sent instanceof Response) return sent;
    await insertOutboundMedia(env, bridge.id, conv.id, sent.message_id, 0, caption, kind, media, "telegram");
    return json({ ok: true, source: "telegram", tg_message_id: sent.message_id, parts: 1, sent_ids: [sent.message_id] });
  }

  const job = await getJobContext(env, jobId);
  if (!job || job.bridge_id !== bridge.id) return errJson(404, "任务或会话不存在");
  if (job.status !== "processing" || job.lease_id !== leaseId) {
    return errJson(409, "lease_mismatch：租约已过期或消息已被重新认领");
  }

  if (job.source === "mcp") {
    // MCP 任务：文件存 R2，回复写回任务，调用方取走（图片内联返回）。
    const key = `media/${bridge.id}/${randomHex(8)}-${filename}`;
    await env.MEDIA.put(key, data, {
      httpMetadata: { contentType: mimeType || "application/octet-stream" },
    });
    media.local_path = key;
    const text = caption.trim() ? caption : mediaHint(media);
    const msgId = await insertOutboundMedia(
      env, bridge.id, job.conversation_id, 0, 0, text, kind, media, "mcp",
    );
    const now = nowSec();
    await env.DB.prepare(
      `UPDATE jobs SET mcp_reply=?, mcp_reply_at=?, mcp_reply_media_id=?,
         status='done', lease_id=NULL, claimed_at=NULL, updated_at=?
       WHERE id=?`,
    )
      .bind(text, now, msgId, now, jobId)
      .run();
    await purgePending(env, bridge.slug);
    return json({ ok: true, source: "mcp", tg_message_id: 0, parts: 1, sent_ids: [] });
  }

  const sent = await sendTelegramMedia(
    env, bridge, job.chat_id, job.tg_message_id || 0, media, data, caption, parseMode,
  );
  if (sent instanceof Response) return sent;
  await insertOutboundMedia(
    env, bridge.id, job.conversation_id, sent.message_id, job.tg_message_id || 0,
    caption, kind, media, "telegram",
  );
  if (autoAck) {
    await env.DB.prepare(
      `UPDATE jobs SET status='done', lease_id=NULL, claimed_at=NULL, updated_at=?
       WHERE id=? AND lease_id=? AND status='processing'`,
    )
      .bind(nowSec(), jobId, leaseId)
      .run();
    await purgePending(env, bridge.slug);
  }
  return json({ ok: true, source: "telegram", tg_message_id: sent.message_id, parts: 1, sent_ids: [sent.message_id] });
}

// sendTelegramMedia 经 Telegram 发媒体；Markdown caption 解析失败退纯文本。
async function sendTelegramMedia(
  env: Env,
  bridge: BridgeRow,
  chatId: number,
  replyTo: number,
  media: MediaInfo,
  data: ArrayBuffer,
  caption: string,
  parseMode: string,
): Promise<TgMessage | Response> {
  try {
    const sent = await tgSendMedia(
      env, bridge, chatId, media.kind, media.file_name || "file",
      media.mime_type || "", data, caption, replyTo, parseMode,
    );
    extractSentMedia(sent, media);
    return sent;
  } catch (e) {
    const msg = e instanceof Error ? e.message : String(e);
    if (parseMode && /parse|entities/i.test(msg)) {
      try {
        const sent = await tgSendMedia(
          env, bridge, chatId, media.kind, media.file_name || "file",
          media.mime_type || "", data, caption, replyTo, "",
        );
        extractSentMedia(sent, media);
        return sent;
      } catch (e2) {
        return errJson(502, e2 instanceof Error ? e2.message : String(e2));
      }
    }
    return errJson(502, msg);
  }
}

export const UPLOAD_MAX_AGE = 24 * 3600;

// cleanupUploads 清理 24 小时未用的上传（删 R2 对象与登记行）。
export async function cleanupUploads(env: Env): Promise<void> {
  const cutoff = nowSec() - UPLOAD_MAX_AGE;
  const rows = await env.DB.prepare(
    "SELECT id, media_json FROM media_uploads WHERE used_at=0 AND created_at<?",
  )
    .bind(cutoff)
    .all<{ id: string; media_json: string }>();
  for (const r of rows.results) {
    const m = parseMedia(r.media_json);
    if (m?.local_path) await env.MEDIA.delete(m.local_path).catch(() => {});
  }
  if (rows.results.length) {
    await env.DB.prepare("DELETE FROM media_uploads WHERE used_at=0 AND created_at<?")
      .bind(cutoff)
      .run();
  }
}

// handleUpload 是 POST /upload（multipart）：先把文件传上来拿 upload_id，
// 再在 MCP send_message 里用 media.upload_id 引用，免得把文件塞成 base64。
// upload_id 一次性、24 小时有效，只属于上传它的那座桥。
async function handleUpload(env: Env, req: Request, bridge: BridgeRow): Promise<Response> {
  let form: FormData;
  try {
    form = await req.formData();
  } catch {
    return errJson(400, "需要 multipart/form-data");
  }
  const file = form.get("file");
  if (!(file instanceof File)) return errJson(400, "缺少 file 文件字段");
  const data = await file.arrayBuffer();
  if (data.byteLength === 0) return errJson(400, "文件为空");
  if (data.byteLength > MAX_UPLOAD) return errJson(413, "文件超过 50MB 上限");

  const mimeType = file.type || "";
  let kind = String(form.get("kind") || "").trim();
  if (!kind) kind = detectKind(mimeType, file.name);
  if (!validKind(kind)) {
    return errJson(400, "kind 只能是 photo/video/document/audio/voice/animation/video_note");
  }
  let filename = sanitizeFileName(file.name);
  if (filename === "file") filename = defaultFileName({ kind, mime_type: mimeType }, 0);

  await cleanupUploads(env).catch(() => {});
  const uploadId = "up_" + randomHex(16);
  const key = `uploads/${bridge.id}/${uploadId}`;
  await env.MEDIA.put(key, data, {
    httpMetadata: { contentType: mimeType || "application/octet-stream" },
  });
  const media: MediaInfo = {
    kind,
    file_name: filename,
    mime_type: mimeType,
    file_size: data.byteLength,
    local_path: key,
  };
  await env.DB.prepare(
    "INSERT INTO media_uploads(id, bridge_id, media_json, created_at) VALUES(?,?,?,?)",
  )
    .bind(uploadId, bridge.id, JSON.stringify(media), nowSec())
    .run();
  return json({
    ok: true,
    upload_id: uploadId,
    kind,
    file_name: filename,
    mime_type: mimeType,
    file_size: data.byteLength,
    expires_in_seconds: UPLOAD_MAX_AGE,
  });
}
