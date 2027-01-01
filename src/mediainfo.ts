// 媒体元数据。结构与 Go 版 domain.MediaInfo 一致，local_path 存 R2 key。
import type { TgMessage } from "./telegram";

export const MAX_UPLOAD = 50 << 20;
export const MAX_PHOTO = 10 << 20;
export const TG_DOWNLOAD_MAX = 20 << 20;

export interface MediaInfo {
  kind: string;
  file_id?: string;
  file_unique_id?: string;
  file_name?: string;
  mime_type?: string;
  file_size?: number;
  width?: number;
  height?: number;
  duration?: number;
  media_group_id?: string;
  local_path?: string;
}

export function parseMedia(raw: string | null | undefined): MediaInfo | null {
  if (!raw) return null;
  try {
    const m = JSON.parse(raw) as MediaInfo;
    return m && m.kind ? m : null;
  } catch {
    return null;
  }
}

export function mediaPublic(m: MediaInfo, messageId: number): Record<string, unknown> {
  const downloadable =
    !!m.local_path || (!!m.file_id && (!m.file_size || m.file_size <= TG_DOWNLOAD_MAX));
  return {
    kind: m.kind,
    downloadable,
    file_name: m.file_name || defaultFileName(m, messageId),
    mime_type: m.mime_type || "",
    file_size: m.file_size || 0,
    width: m.width || 0,
    height: m.height || 0,
    duration: m.duration || 0,
    media_group_id: m.media_group_id || "",
    download_path: `/media/${messageId}`,
  };
}

export function mediaFromTelegram(m: TgMessage): MediaInfo | null {
  const base = { media_group_id: m.media_group_id || undefined };
  if (m.animation) return { kind: "animation", ...pick(m.animation), ...base };
  if (m.photo && m.photo.length) {
    const p = m.photo[m.photo.length - 1];
    return { kind: "photo", ...pick(p), mime_type: "image/jpeg", ...base };
  }
  if (m.video) return { kind: "video", ...pick(m.video), ...base };
  if (m.video_note) return { kind: "video_note", ...pick(m.video_note), ...base };
  if (m.audio) return { kind: "audio", ...pick(m.audio), ...base };
  if (m.voice) return { kind: "voice", ...pick(m.voice), ...base };
  if (m.sticker) return { kind: "sticker", ...pick(m.sticker), ...base };
  if (m.document) return { kind: "document", ...pick(m.document), ...base };
  return null;
}

function pick(x: {
  file_id: string;
  file_unique_id?: string;
  file_name?: string;
  mime_type?: string;
  file_size?: number;
  width?: number;
  height?: number;
  duration?: number;
}): Partial<MediaInfo> {
  return {
    file_id: x.file_id,
    file_unique_id: x.file_unique_id,
    file_name: x.file_name,
    mime_type: x.mime_type,
    file_size: x.file_size,
    width: x.width,
    height: x.height,
    duration: x.duration,
  };
}

export function contentOf(m: TgMessage): { text: string; kind: string; hint: string } {
  const caption = m.caption || "";
  if (m.text) return { text: m.text, kind: "text", hint: "" };
  const media = mediaFromTelegram(m);
  if (media) {
    const names: Record<string, string> = {
      photo: "图片",
      video: "视频",
      document: "文件",
      audio: "音频",
      voice: "语音",
      animation: "动图",
      video_note: "视频消息",
      sticker: "贴纸",
    };
    let hint = `[${names[media.kind] || media.kind}]`;
    if (media.file_name) hint += ` ${media.file_name}`;
    return { text: caption, kind: media.kind, hint };
  }
  return { text: caption, kind: "text", hint: "" };
}

export function detectKind(mime: string, filename: string): string {
  const mt = (mime || "").toLowerCase();
  if (mt === "image/gif") return "animation";
  if (mt.startsWith("image/")) return "photo";
  if (mt.startsWith("video/")) return "video";
  if (mt === "audio/ogg" || mt === "audio/opus") return "voice";
  if (mt.startsWith("audio/")) return "audio";
  const ext = (filename.split(".").pop() || "").toLowerCase();
  if (["jpg", "jpeg", "png", "webp", "bmp"].includes(ext)) return "photo";
  if (ext === "gif") return "animation";
  if (["mp4", "mov", "webm", "mkv"].includes(ext)) return "video";
  if (["mp3", "m4a", "wav", "flac"].includes(ext)) return "audio";
  if (ext === "ogg" || ext === "opus") return "voice";
  return "document";
}

export function validKind(kind: string): boolean {
  return ["photo", "video", "document", "audio", "voice", "animation", "video_note"].includes(kind);
}

export function sanitizeFileName(name: string): string {
  const base = (name || "").split(/[\\/]/).pop() || "";
  const clean = base.replace(/[^\w.\- ]+/g, "_").trim();
  return clean && clean !== "." && clean !== ".." ? clean : "file";
}

const EXT_BY_KIND: Record<string, string> = {
  photo: ".jpg",
  video: ".mp4",
  animation: ".gif",
  audio: ".mp3",
  voice: ".ogg",
  video_note: ".mp4",
  sticker: ".webp",
  document: "",
};

export function defaultFileName(m: MediaInfo, id: number): string {
  if (m.file_name) return sanitizeFileName(m.file_name);
  let ext = EXT_BY_KIND[m.kind] || "";
  if (m.mime_type) {
    const sub = m.mime_type.split("/")[1]?.split(";")[0];
    if (sub && /^[a-z0-9.+-]+$/.test(sub)) ext = "." + sub.replace("jpeg", "jpg");
  }
  return `${m.kind}-${id}${ext}`;
}

export function mediaHint(m: MediaInfo): string {
  const names: Record<string, string> = {
    photo: "图片",
    video: "视频",
    document: "文件",
    audio: "音频",
    voice: "语音",
    animation: "动图",
    video_note: "视频消息",
    sticker: "贴纸",
  };
  return `[${names[m.kind] || m.kind}] ${m.file_name || ""}`.trim();
}
