// Telegram Bot API 客户端。bot token 加密存库，调用时解密；
// 错误信息不带 token。
import type { Env } from "./env";
import type { BridgeRow } from "./db";
import { decryptSecret } from "./crypto";

export interface TgUser {
  id: number;
  is_bot: boolean;
  first_name: string;
  last_name?: string;
  username?: string;
}

export interface TgChat {
  id: number;
  type: string;
  title?: string;
  username?: string;
  first_name?: string;
  last_name?: string;
}

export interface TgEntity {
  type: string;
  offset: number;
  length: number;
  user?: TgUser;
}

export interface TgMedia {
  file_id: string;
  file_unique_id?: string;
  file_name?: string;
  mime_type?: string;
  file_size?: number;
  width?: number;
  height?: number;
  duration?: number;
  title?: string;
  performer?: string;
  emoji?: string;
  is_animated?: boolean;
  is_video?: boolean;
}

export interface TgMessage {
  message_id: number;
  from?: TgUser;
  chat: TgChat;
  date: number;
  text?: string;
  caption?: string;
  entities?: TgEntity[];
  caption_entities?: TgEntity[];
  reply_to_message?: TgMessage;
  media_group_id?: string;
  photo?: TgMedia[];
  video?: TgMedia;
  document?: TgMedia;
  audio?: TgMedia;
  voice?: TgMedia;
  animation?: TgMedia;
  video_note?: TgMedia;
  sticker?: TgMedia;
}

export interface TgUpdate {
  update_id: number;
  message?: TgMessage;
  edited_message?: TgMessage;
}

export class TgError extends Error {
  retryAfter = 0;
  constructor(msg: string, retryAfter = 0) {
    super(msg);
    this.retryAfter = retryAfter;
  }
}

async function botToken(env: Env, bridge: BridgeRow): Promise<string> {
  return decryptSecret(env, bridge.bot_token_enc);
}

export async function tgCall<T = unknown>(
  env: Env,
  bridge: BridgeRow,
  method: string,
  params: Record<string, unknown> = {},
): Promise<T> {
  const token = await botToken(env, bridge);
  const resp = await fetch(`https://api.telegram.org/bot${token}/${method}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(params),
  });
  const data = (await resp.json().catch(() => null)) as {
    ok: boolean;
    result?: T;
    description?: string;
    parameters?: { retry_after?: number };
  } | null;
  if (!data?.ok) {
    throw new TgError(
      `Telegram ${method} 失败: ${data?.description || resp.status}`,
      data?.parameters?.retry_after || 0,
    );
  }
  return data.result as T;
}

// tgCallRawToken 用明文 token 调用（建桥验证 getMe/setWebhook 用）。
export async function tgCallRawToken<T = unknown>(
  token: string,
  method: string,
  params: Record<string, unknown> = {},
): Promise<T> {
  const resp = await fetch(`https://api.telegram.org/bot${token}/${method}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(params),
  });
  const data = (await resp.json().catch(() => null)) as {
    ok: boolean;
    result?: T;
    description?: string;
  } | null;
  if (!data?.ok) throw new TgError(`Telegram ${method} 失败: ${data?.description || resp.status}`);
  return data.result as T;
}

export async function tgSendMessage(
  env: Env,
  bridge: BridgeRow,
  chatId: number,
  text: string,
  replyTo: number,
  parseMode: string,
): Promise<number> {
  const params: Record<string, unknown> = { chat_id: chatId, text };
  if (replyTo) params.reply_parameters = { message_id: replyTo, allow_sending_without_reply: true };
  if (parseMode) params.parse_mode = parseMode;
  const r = await tgCall<TgMessage>(env, bridge, "sendMessage", params);
  return r.message_id;
}

export async function tgEditMessage(
  env: Env,
  bridge: BridgeRow,
  chatId: number,
  messageId: number,
  text: string,
  parseMode: string,
): Promise<void> {
  const params: Record<string, unknown> = { chat_id: chatId, message_id: messageId, text };
  if (parseMode) params.parse_mode = parseMode;
  await tgCall(env, bridge, "editMessageText", params);
}

export async function tgSendChatAction(
  env: Env,
  bridge: BridgeRow,
  chatId: number,
): Promise<void> {
  await tgCall(env, bridge, "sendChatAction", { chat_id: chatId, action: "typing" });
}

export async function tgGetFile(
  env: Env,
  bridge: BridgeRow,
  fileId: string,
): Promise<{ file_path?: string; file_size?: number }> {
  return tgCall(env, bridge, "getFile", { file_id: fileId });
}

export async function tgDownloadFile(
  env: Env,
  bridge: BridgeRow,
  filePath: string,
): Promise<ArrayBuffer> {
  const token = await botToken(env, bridge);
  const resp = await fetch(`https://api.telegram.org/file/bot${token}/${filePath}`);
  if (!resp.ok) throw new TgError(`下载 Telegram 文件失败: ${resp.status}`);
  return resp.arrayBuffer();
}

// tgSendMedia multipart 上传媒体，返回发送后的消息（含媒体 file_id）。
export async function tgSendMedia(
  env: Env,
  bridge: BridgeRow,
  chatId: number,
  kind: string,
  filename: string,
  mimeType: string,
  data: ArrayBuffer,
  caption: string,
  replyTo: number,
  parseMode: string,
): Promise<TgMessage> {
  const methodByKind: Record<string, string> = {
    photo: "sendPhoto",
    video: "sendVideo",
    document: "sendDocument",
    audio: "sendAudio",
    voice: "sendVoice",
    animation: "sendAnimation",
    video_note: "sendVideoNote",
  };
  const method = methodByKind[kind];
  if (!method) throw new TgError(`不支持的媒体类型 ${kind}`);
  const field = kind;
  const form = new FormData();
  form.set("chat_id", String(chatId));
  form.set(field, new Blob([data], { type: mimeType || "application/octet-stream" }), filename);
  if (caption && kind !== "video_note") form.set("caption", caption);
  if (parseMode && caption) form.set("parse_mode", parseMode);
  if (replyTo) {
    form.set(
      "reply_parameters",
      JSON.stringify({ message_id: replyTo, allow_sending_without_reply: true }),
    );
  }
  const token = await botToken(env, bridge);
  const resp = await fetch(`https://api.telegram.org/bot${token}/${method}`, {
    method: "POST",
    body: form,
  });
  const out = (await resp.json().catch(() => null)) as {
    ok: boolean;
    result?: TgMessage;
    description?: string;
    parameters?: { retry_after?: number };
  } | null;
  if (!out?.ok || !out.result) {
    throw new TgError(
      `Telegram ${method} 失败: ${out?.description || resp.status}`,
      out?.parameters?.retry_after || 0,
    );
  }
  return out.result;
}

export function displayName(u?: TgUser): string {
  if (!u) return "";
  return [u.first_name, u.last_name].filter(Boolean).join(" ");
}
