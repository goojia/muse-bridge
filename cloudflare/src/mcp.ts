// MCP 入口：让外部 MCP 客户端（另一个 AI、脚本、自动化工具）
// 直接给这座桥背后的 Muse 发消息，并同步等它回复。
//
// 语义和 Telegram 那条路完全对称，只是回复的去向不同：
//   - 消息进同一条租约队列，Muse 照常 /poll 认领、/reply 回复，
//     hook 的 pending-count 也照常能把它叫醒；
//   - source=mcp 的任务回复不发 Telegram，而是写回任务本身，
//     MCP 的 send_message 工具调用就阻塞等着，回复一到立刻返回。
//
// 鉴权用桥令牌（Authorization: Bearer <桥令牌>），和 Muse 接入 API 同一枚：
// 谁持有令牌，谁就能以这座桥的身份给 Muse 发消息，所以令牌不要外泄。
//
// 传输是 Streamable HTTP 的无状态子集：只接受 POST 的 JSON-RPC，
// 不发 session id、不提供 GET 的 SSE 流（服务端没有主动推送的需要，
// 回复靠 send_message 阻塞等待或 get_reply 轮询）。
//
// 免费版约束：单次调用 subrequest 上限低，等待回复的轮询间隔递增、
// 总次数控制在 40 次内；等太久就返回 job_id 让调用方 get_reply 继续等。
import type { Env } from "./env";
import { authBridge, errJson, json, nowSec } from "./db";
import type { BridgeRow } from "./db";
import { randomHex } from "./crypto";
import {
  MAX_UPLOAD,
  defaultFileName,
  detectKind,
  mediaPublic,
  parseMedia,
  sanitizeFileName,
  validKind,
} from "./mediainfo";
import type { MediaInfo } from "./mediainfo";
import { UPLOAD_MAX_AGE } from "./media";
import { getJobContext, ingestMcp, reap } from "./api";

const PROTOCOL_VERSIONS = new Set(["2025-06-18", "2025-03-26", "2024-11-05"]);
const DEFAULT_WAIT = 120;
const MAX_WAIT = 600;
const MAX_POLLS = 40;

interface RpcRequest {
  jsonrpc?: string;
  id?: unknown;
  method?: string;
  params?: Record<string, unknown>;
}

function rpcResult(id: unknown, result: unknown): Response {
  return json({ jsonrpc: "2.0", id: id ?? null, result });
}

function rpcError(id: unknown, code: number, message: string): Response {
  return json({ jsonrpc: "2.0", id: id ?? null, error: { code, message } });
}

function toolError(id: unknown, msg: string): Response {
  return rpcResult(id, { content: [{ type: "text", text: msg }], isError: true });
}

export async function handleMcp(env: Env, req: Request, url: URL): Promise<Response | null> {
  if (url.pathname !== "/mcp") return null;
  if (req.method !== "POST") {
    // 明确拒绝 GET：本服务不提供服务端推送流。
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: null,
        error: { code: -32000, message: "this MCP server is stateless; use POST" },
      }),
      { status: 405, headers: { "Content-Type": "application/json", Allow: "POST" } },
    );
  }
  // 防 DNS rebinding：浏览器跨源请求带 Origin 且与 Host 不符时拒绝。
  // 非浏览器客户端不带 Origin，不受影响。
  const origin = req.headers.get("Origin");
  if (origin) {
    let host = "";
    try {
      host = new URL(origin).host;
    } catch {
      host = "";
    }
    if (host !== url.host) return errJson(403, "origin mismatch");
  }
  const auth = await authBridge(env, req);
  if ("error" in auth) return auth.error;
  const bridge = auth.bridge;

  let rpc: RpcRequest;
  try {
    rpc = (await req.json()) as RpcRequest;
  } catch (e) {
    return rpcError(null, -32700, "parse error: " + (e instanceof Error ? e.message : String(e)));
  }
  if (rpc.jsonrpc !== "2.0" || !rpc.method) {
    return rpcError(rpc.id, -32600, "invalid request");
  }
  // 通知（无 id）不需要响应，202 收下即可。
  if (rpc.id === undefined || rpc.id === null) {
    return new Response(null, { status: 202 });
  }

  switch (rpc.method) {
    case "initialize": {
      const want = String(rpc.params?.protocolVersion || "");
      const negotiated = PROTOCOL_VERSIONS.has(want) ? want : "2025-03-26";
      return rpcResult(rpc.id, {
        protocolVersion: negotiated,
        capabilities: { tools: {} },
        serverInfo: { name: "muse-bridge", version: "cloudflare" },
        instructions:
          "用 send_message 给 Muse 发消息并同步等回复；" +
          "超时未回时用返回的 job_id 调 get_reply 继续等。回复只回给 MCP 调用方，不经过 Telegram。",
      });
    }
    case "ping":
      return rpcResult(rpc.id, {});
    case "tools/list":
      return rpcResult(rpc.id, { tools: mcpTools() });
    case "tools/call":
      return callTool(env, bridge, rpc);
    default:
      return rpcError(rpc.id, -32601, "method not found: " + rpc.method);
  }
}

function mcpTools(): unknown[] {
  return [
    {
      name: "send_message",
      description:
        "给 Muse 发送一条消息并等待回复。消息进入桥的任务队列，" +
        "Muse 处理后回复直接返回给本次调用，不会发到 Telegram。" +
        "可附带一份媒体（图片/视频/文件）：给 url 由桥下载、先 POST /upload 拿 upload_id 引用，或 base64。" +
        "wait_seconds 内没等到回复时返回 job_id，可用 get_reply 继续等。",
      inputSchema: {
        type: "object",
        properties: {
          text: { type: "string", description: "要发给 Muse 的消息文本" },
          wait_seconds: {
            type: "integer",
            description: `最长等待秒数，默认 ${DEFAULT_WAIT}，最大 ${MAX_WAIT}；0 表示只入队不等回复`,
            minimum: 0,
            maximum: MAX_WAIT,
          },
          media: {
            type: "object",
            description: "可选附件：图片/视频/文件，最大 50MB。data / url / upload_id 三选一",
            properties: {
              url: { type: "string", description: "媒体的 https 地址，桥代为下载（仅公网地址）" },
              upload_id: {
                type: "string",
                description: "先 POST /upload（multipart，桥令牌）上传文件拿到的 id，一次性，24 小时内有效",
              },
              data: { type: "string", description: "文件内容的 base64" },
              mime_type: { type: "string", description: "如 image/png、video/mp4、application/pdf" },
              filename: { type: "string", description: "文件名" },
              kind: { type: "string", description: "photo/video/document/audio/voice/animation，可空自动判断" },
            },
          },
        },
      },
    },
    {
      name: "get_reply",
      description: "按 job_id 查询一条 MCP 消息的处理状态与回复，可阻塞等待。",
      inputSchema: {
        type: "object",
        properties: {
          job_id: { type: "integer", description: "send_message 返回的 job_id" },
          wait_seconds: {
            type: "integer",
            description: `最长等待秒数，默认 0（立即返回），最大 ${MAX_WAIT}`,
            minimum: 0,
            maximum: MAX_WAIT,
          },
        },
        required: ["job_id"],
      },
    },
  ];
}

interface MediaArgs {
  data?: string;
  url?: string;
  upload_id?: string;
  mime_type?: string;
  filename?: string;
  kind?: string;
}

async function callTool(env: Env, bridge: BridgeRow, rpc: RpcRequest): Promise<Response> {
  const name = String(rpc.params?.name || "");
  const args = (rpc.params?.arguments || {}) as Record<string, unknown>;

  if (name === "send_message") {
    const text = String(args.text || "");
    const mediaArgs = args.media as MediaArgs | undefined;
    if (!text.trim() && !mediaArgs) {
      return rpcError(rpc.id, -32602, "send_message 需要 text 或 media");
    }
    const wait =
      typeof args.wait_seconds === "number" ? args.wait_seconds : DEFAULT_WAIT;
    let media: MediaInfo | null = null;
    if (mediaArgs) {
      try {
        media = await resolveMedia(env, bridge, mediaArgs);
      } catch (e) {
        return rpcError(rpc.id, -32602, e instanceof Error ? e.message : String(e));
      }
    }
    let jobId: number;
    try {
      jobId = await ingestMcp(env, bridge, text, media);
    } catch (e) {
      return toolError(rpc.id, "消息入队失败: " + (e instanceof Error ? e.message : String(e)));
    }
    return waitReply(env, bridge, rpc.id, jobId, wait);
  }

  if (name === "get_reply") {
    const jobId = Number(args.job_id) || 0;
    if (jobId <= 0) return rpcError(rpc.id, -32602, "get_reply 需要 job_id");
    const wait = typeof args.wait_seconds === "number" ? args.wait_seconds : 0;
    return waitReply(env, bridge, rpc.id, jobId, wait);
  }

  return rpcError(rpc.id, -32602, "unknown tool: " + name);
}

// waitReply 等一条 MCP 任务的回复，waitSeconds 内轮询任务状态。
// 间隔递增（1s 起步、逐步拉长），总轮询不超过 MAX_POLLS 次，
// 适应免费版 subrequest 上限；等待期间顺手回收过期租约。
async function waitReply(
  env: Env,
  bridge: BridgeRow,
  id: unknown,
  jobId: number,
  waitSeconds: number,
): Promise<Response> {
  const wait = Math.max(0, Math.min(MAX_WAIT, Math.floor(waitSeconds) || 0));
  const deadline = Date.now() + wait * 1000;
  let polls = 0;
  let lastReap = 0;

  for (;;) {
    const job = await getJobContext(env, jobId);
    polls++;
    if (!job || job.bridge_id !== bridge.id || job.source !== "mcp") {
      // 跨桥和不存在不区分，避免拿 job_id 探测别的桥。
      return toolError(id, `任务 ${jobId} 不存在`);
    }
    if ((job.mcp_reply_at || 0) > 0) {
      const reply = job.mcp_reply || "";
      const content: Record<string, unknown>[] = [{ type: "text", text: reply }];
      const structured: Record<string, unknown> = {
        job_id: jobId,
        status: "done",
        reply,
      };
      if ((job.mcp_reply_media_id || 0) > 0) {
        const extra = await replyMediaContent(env, job.mcp_reply_media_id as number);
        if (extra.pub) {
          structured.media = extra.pub;
          content.push(...extra.content);
        }
      }
      return rpcResult(id, { content, structuredContent: structured, isError: false });
    }
    if (job.status === "dead") {
      let msg = `任务 ${jobId} 已进死信（尝试 ${job.attempts ?? 0} 次）`;
      if (job.last_error) msg += "：" + job.last_error;
      return toolError(id, msg);
    }
    const remain = deadline - Date.now();
    if (remain <= 0 || polls >= MAX_POLLS) {
      let text = `消息已入队（job_id=${jobId}，状态 ${job.status}），Muse 还没回复；用 get_reply 继续等。`;
      if (job.mcp_reply) text += "\n中间稿：" + job.mcp_reply;
      return rpcResult(id, {
        content: [{ type: "text", text }],
        structuredContent: { job_id: jobId, status: job.status, reply: job.mcp_reply || "" },
        isError: false,
      });
    }
    if (Date.now() - lastReap > 10000) {
      lastReap = Date.now();
      await reap(env).catch(() => {});
    }
    // 间隔递增：1s、1.5s、2.25s……上限 15s，且不超过剩余等待时间
    const interval = Math.min(15000, 1000 * Math.pow(1.5, polls - 1), remain);
    await sleep(interval);
  }
}

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

// resolveMedia 把三种附件来源统一成存进 R2 的媒体。
async function resolveMedia(env: Env, bridge: BridgeRow, args: MediaArgs): Promise<MediaInfo> {
  const sources = [args.data, args.url, args.upload_id].filter(
    (v) => v && String(v).trim() !== "",
  ).length;
  if (sources !== 1) throw new Error("media 的 data / url / upload_id 必须三选一");

  if (args.upload_id) {
    const media = await claimUpload(env, bridge, String(args.upload_id).trim());
    if (args.kind && validKind(args.kind)) media.kind = args.kind;
    return media;
  }
  if (args.url) {
    const got = await fetchMediaUrl(String(args.url));
    return saveMediaBytes(
      env,
      bridge,
      got.data,
      args.mime_type || got.mimeType,
      args.filename || got.filename,
      args.kind || "",
    );
  }
  const raw = String(args.data || "").replace(/\s/g, "");
  let bin: string;
  try {
    bin = atob(raw);
  } catch {
    // 容忍无填充的 base64
    const padded = raw + "=".repeat((4 - (raw.length % 4)) % 4);
    try {
      bin = atob(padded);
    } catch {
      throw new Error("media.data 不是合法 base64");
    }
  }
  const data = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) data[i] = bin.charCodeAt(i);
  return saveMediaBytes(env, bridge, data.buffer, args.mime_type || "", args.filename || "", args.kind || "");
}

// claimUpload 一次性领取 upload_id（校验归属桥、未用、未过期，原子置 used_at）。
async function claimUpload(env: Env, bridge: BridgeRow, uploadId: string): Promise<MediaInfo> {
  const now = nowSec();
  const row = await env.DB.prepare(
    `UPDATE media_uploads SET used_at=?
      WHERE id=? AND bridge_id=? AND used_at=0 AND created_at>=?
      RETURNING media_json`,
  )
    .bind(now, uploadId, bridge.id, now - UPLOAD_MAX_AGE)
    .first<{ media_json: string }>();
  const media = row ? parseMedia(row.media_json) : null;
  if (!media || !media.local_path) {
    throw new Error("upload_id 不存在、已用过或已过期");
  }
  return media;
}

// saveMediaBytes 校验并把媒体字节存进 R2。
async function saveMediaBytes(
  env: Env,
  bridge: BridgeRow,
  data: ArrayBuffer,
  mimeType: string,
  filename: string,
  kindIn: string,
): Promise<MediaInfo> {
  if (data.byteLength === 0) throw new Error("媒体文件为空");
  if (data.byteLength > MAX_UPLOAD) throw new Error("媒体超过 50MB 上限");
  const kind = kindIn || detectKind(mimeType, filename);
  if (!validKind(kind)) {
    throw new Error("media.kind 只能是 photo/video/document/audio/voice/animation/video_note");
  }
  let name = sanitizeFileName(filename);
  if (name === "file") name = defaultFileName({ kind, mime_type: mimeType }, 0);
  const key = `media/${bridge.id}/${randomHex(8)}-${name}`;
  await env.MEDIA.put(key, data, {
    httpMetadata: { contentType: mimeType || "application/octet-stream" },
  });
  return {
    kind,
    file_name: name,
    mime_type: mimeType,
    file_size: data.byteLength,
    local_path: key,
  };
}

// fetchMediaUrl 代下载媒体 URL。这是 SSRF 面：Workers 里没法像 Go 版那样
// 解析 DNS 校验每个 IP 再直拨，退而求其次：只允许 https、拒绝私网/回环
// IP 字面量与 localhost 类主机名、拒绝带账号密码、大小与时间有上限。
// 域名解析到私网的 rebinding 在 Workers 上风险低得多（打不到内网服务），
// 但仍挡住字面量与明显的内网主机名。
async function fetchMediaUrl(
  rawUrl: string,
): Promise<{ data: ArrayBuffer; mimeType: string; filename: string }> {
  let u: URL;
  try {
    u = new URL(rawUrl.trim());
  } catch {
    throw new Error("media.url 必须是 https 地址");
  }
  if (u.protocol !== "https:" || !u.hostname) {
    throw new Error("media.url 必须是 https 地址");
  }
  if (u.username || u.password) throw new Error("media.url 不能带账号密码");
  if (isPrivateHost(u.hostname)) {
    throw new Error("media.url 指向非公网地址，已拒绝");
  }
  let resp: Response;
  try {
    resp = await fetch(u.toString(), {
      headers: { "User-Agent": "muse-bridge media fetch" },
      redirect: "follow",
      signal: AbortSignal.timeout(90000),
    });
  } catch (e) {
    throw new Error("下载 media.url 失败: " + (e instanceof Error ? e.message : String(e)));
  }
  if (!resp.ok) throw new Error(`下载 media.url 失败: HTTP ${resp.status}`);
  // 重定向后的最终地址同样校验
  try {
    const final = new URL(resp.url);
    if (final.protocol !== "https:" || isPrivateHost(final.hostname)) {
      throw new Error("media.url 重定向到了非公网地址，已拒绝");
    }
  } catch (e) {
    if (e instanceof Error && e.message.includes("已拒绝")) throw e;
  }
  const data = await resp.arrayBuffer();
  if (data.byteLength === 0) throw new Error("media.url 下载到的文件为空");
  if (data.byteLength > MAX_UPLOAD) throw new Error("media.url 的文件超过 50MB 上限");
  const mimeType = (resp.headers.get("Content-Type") || "").split(";")[0].trim();
  let filename = "";
  const cd = resp.headers.get("Content-Disposition") || "";
  const cdMatch = cd.match(/filename\*?=(?:UTF-8'')?"?([^";]+)"?/i);
  if (cdMatch) filename = decodeURIComponent(cdMatch[1]);
  if (!filename) {
    const base = new URL(resp.url).pathname.split("/").pop() || "";
    filename = decodeURIComponent(base);
  }
  return { data, mimeType, filename };
}

// isPrivateHost 判断主机名是否为私网/回环/链路本地（IP 字面量与内网名）。
function isPrivateHost(hostname: string): boolean {
  const host = hostname.toLowerCase().replace(/^\[|\]$/g, "");
  if (
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host.endsWith(".local") ||
    host.endsWith(".internal") ||
    host.endsWith(".lan") ||
    host.endsWith(".home") ||
    !host.includes(".")
  ) {
    return true;
  }
  // IPv6 字面量：回环、链路本地、唯一本地
  if (host.includes(":")) {
    return (
      host === "::1" ||
      host === "::" ||
      host.startsWith("fe8") ||
      host.startsWith("fe9") ||
      host.startsWith("fea") ||
      host.startsWith("feb") ||
      host.startsWith("fc") ||
      host.startsWith("fd")
    );
  }
  const m = host.match(/^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/);
  if (!m) return false;
  const [a, b] = [parseInt(m[1], 10), parseInt(m[2], 10)];
  return (
    a === 0 ||
    a === 10 ||
    a === 127 ||
    (a === 169 && b === 254) ||
    (a === 172 && b >= 16 && b <= 31) ||
    (a === 192 && b === 168) ||
    (a === 192 && b === 0) ||
    (a === 198 && (b === 18 || b === 19)) ||
    (a === 100 && b >= 64 && b <= 127) ||
    a >= 224
  );
}

// replyMediaContent 把回复媒体做成 MCP content：图片/音频 10MB 内内联
// base64，视频和文件给下载路径（structuredContent.media.download_path，
// 带桥令牌取）。
async function replyMediaContent(
  env: Env,
  messageId: number,
): Promise<{ content: Record<string, unknown>[]; pub: Record<string, unknown> | null }> {
  const mm = await env.DB.prepare("SELECT media_json FROM messages WHERE id=?")
    .bind(messageId)
    .first<{ media_json: string | null }>();
  const media = mm ? parseMedia(mm.media_json) : null;
  if (!media) return { content: [], pub: null };
  const pub = mediaPublic(media, messageId);
  if (!media.local_path || (media.file_size || 0) > 10 << 20) {
    return { content: [], pub };
  }
  const mime = media.mime_type || "";
  if (!mime.startsWith("image/") && !mime.startsWith("audio/")) {
    return { content: [], pub };
  }
  const obj = await env.MEDIA.get(media.local_path);
  if (!obj) return { content: [], pub };
  const buf = new Uint8Array(await obj.arrayBuffer());
  let bin = "";
  const CHUNK = 0x8000;
  for (let i = 0; i < buf.length; i += CHUNK) {
    bin += String.fromCharCode(...buf.subarray(i, i + CHUNK));
  }
  const type = mime.startsWith("image/") ? "image" : "audio";
  return { content: [{ type, data: btoa(bin), mimeType: mime }], pub };
}
