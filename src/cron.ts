// 定时任务：每天归档昨天及之前未归档的消息到 R2（JSONL.gz），
// 已归档超过 7 天的消息从 D1 删除（媒体 R2 对象一并删），
// 并清理过期上传与过期会话。
//
// 日期按 UTC+8 切（与 Go 版服务器时区 Asia/Shanghai 一致）。
// 归档文件存 R2 本身即备份，archive_state 记录每一天的状态：
// archived_at/uploaded_at 置位后才允许 purge，状态以表为准。
import type { Env } from "./env";
import { nowSec } from "./db";
import { parseMedia } from "./mediainfo";
import { cleanupUploads } from "./media";
import { reap } from "./api";

const DAY = 86400;
const KEEP_DAYS = 7;

// dayOf 把 unix 秒换成 UTC+8 的日期字符串 YYYY-MM-DD。
function dayOf(ts: number): string {
  return new Date((ts + 8 * 3600) * 1000).toISOString().slice(0, 10);
}

// dayStart 返回某天（UTC+8）零点的 unix 秒。
function dayStart(day: string): number {
  return Date.parse(day + "T00:00:00Z") / 1000 - 8 * 3600;
}

interface ArchiveRecord {
  time: string;
  direction: string;
  bridge: string;
  bridge_id: number;
  chat_id: number;
  chat_type: string;
  chat_title: string;
  sender: string;
  username: string;
  text: string;
  kind: string;
  tg_message_id?: number;
}

// runArchive 归档昨天（UTC+8）及之前所有未归档天，返回本次归档结果。
export async function runArchive(env: Env): Promise<{ day: string; records: number }[]> {
  const today = dayOf(nowSec());
  // 有消息、且在今天之前、且未归档的日期
  const rows = await env.DB.prepare(
    `SELECT DISTINCT strftime('%Y-%m-%d', created_at, 'unixepoch', '+08:00') AS day
       FROM messages
      WHERE created_at < ?
      ORDER BY day`,
  )
    .bind(dayStart(today))
    .all<{ day: string }>();
  const done = await env.DB.prepare(
    "SELECT day FROM archive_state WHERE archived_at>0",
  ).all<{ day: string }>();
  const archived = new Set(done.results.map((r) => r.day));

  const out: { day: string; records: number }[] = [];
  for (const { day } of rows.results) {
    if (archived.has(day)) continue;
    const records = await archiveDay(env, day);
    out.push({ day, records });
  }
  await purgeOld(env, today);
  return out;
}

// archiveDay 把一天的消息导出 JSONL.gz 存 R2 并记录 archive_state。
async function archiveDay(env: Env, day: string): Promise<number> {
  const from = dayStart(day);
  const to = from + DAY;
  const lines: string[] = [];
  let lastId = 0;
  for (;;) {
    const batch = await env.DB.prepare(
      `SELECT m.id, m.created_at, m.direction, b.name AS bridge_name, m.bridge_id,
              c.chat_id, c.chat_type, COALESCE(c.title,'') AS chat_title,
              COALESCE(m.sender_name,'') AS sender_name,
              COALESCE(m.sender_username,'') AS sender_username,
              m.text, m.content_kind, COALESCE(m.tg_message_id,0) AS tg_message_id
         FROM messages m
         JOIN conversations c ON c.id=m.conversation_id
         JOIN bridges b ON b.id=m.bridge_id
        WHERE m.created_at>=? AND m.created_at<? AND m.id>?
        ORDER BY m.id
        LIMIT 2000`,
    )
      .bind(from, to, lastId)
      .all<{
        id: number;
        created_at: number;
        direction: string;
        bridge_name: string;
        bridge_id: number;
        chat_id: number;
        chat_type: string;
        chat_title: string;
        sender_name: string;
        sender_username: string;
        text: string;
        content_kind: string;
        tg_message_id: number;
      }>();
    for (const r of batch.results) {
      const rec: ArchiveRecord = {
        time: new Date((r.created_at + 8 * 3600) * 1000)
          .toISOString()
          .slice(0, 19)
          .replace("T", " "),
        direction: r.direction,
        bridge: r.bridge_name,
        bridge_id: r.bridge_id,
        chat_id: r.chat_id,
        chat_type: r.chat_type,
        chat_title: r.chat_title,
        sender: r.sender_name,
        username: r.sender_username,
        text: r.text,
        kind: r.content_kind,
      };
      if (r.tg_message_id) rec.tg_message_id = r.tg_message_id;
      lines.push(JSON.stringify(rec));
      lastId = r.id;
    }
    if (batch.results.length < 2000) break;
  }

  const plain = new TextEncoder().encode(lines.length ? lines.join("\n") + "\n" : "");
  const gz = await gzip(plain);
  await env.MEDIA.put(`archive/${day}.jsonl.gz`, gz, {
    httpMetadata: { contentType: "application/gzip" },
  });
  const now = nowSec();
  await env.DB.prepare(
    `INSERT INTO archive_state(day, records, bytes, archived_at, uploaded_at, upload_error)
     VALUES(?,?,?,?,?,'')
     ON CONFLICT(day) DO UPDATE SET records=excluded.records, bytes=excluded.bytes,
       archived_at=excluded.archived_at, uploaded_at=excluded.uploaded_at, upload_error=''`,
  )
    .bind(day, lines.length, gz.byteLength, now, now)
    .run();
  return lines.length;
}

async function gzip(data: Uint8Array): Promise<ArrayBuffer> {
  const stream = new Blob([data as BlobPart])
    .stream()
    .pipeThrough(new CompressionStream("gzip"));
  return new Response(stream).arrayBuffer();
}

// purgeOld 删除已归档且超过 KEEP_DAYS 天的消息与媒体对象。
async function purgeOld(env: Env, today: string): Promise<void> {
  const cutoffDay = dayOf(dayStart(today) - KEEP_DAYS * DAY);
  const states = await env.DB.prepare(
    "SELECT day FROM archive_state WHERE archived_at>0 AND purged_at=0 AND day<? ORDER BY day",
  )
    .bind(cutoffDay)
    .all<{ day: string }>();
  for (const { day } of states.results) {
    const from = dayStart(day);
    const to = from + DAY;
    // 先删媒体 R2 对象（local_path 指向的对象），再删消息行（jobs 级联删）
    let lastId = 0;
    for (;;) {
      const batch = await env.DB.prepare(
        `SELECT id, media_json FROM messages
          WHERE created_at>=? AND created_at<? AND id>? AND media_json IS NOT NULL
          ORDER BY id LIMIT 500`,
      )
        .bind(from, to, lastId)
        .all<{ id: number; media_json: string }>();
      const keys: string[] = [];
      for (const r of batch.results) {
        lastId = r.id;
        const m = parseMedia(r.media_json);
        if (m?.local_path) keys.push(m.local_path);
      }
      if (keys.length) await env.MEDIA.delete(keys).catch(() => {});
      if (batch.results.length < 500) break;
    }
    await env.DB.prepare("DELETE FROM messages WHERE created_at>=? AND created_at<?")
      .bind(from, to)
      .run();
    await env.DB.prepare("UPDATE archive_state SET purged_at=? WHERE day=?")
      .bind(nowSec(), day)
      .run();
  }
}

// handleScheduled 是 Cron Trigger 入口：回收租约、归档、清理过期数据。
export async function handleScheduled(env: Env): Promise<void> {
  await reap(env).catch((e) => console.error("cron reap 失败", e));
  await runArchive(env).catch((e) => console.error("cron 归档失败", e));
  await cleanupUploads(env).catch((e) => console.error("cron 清理上传失败", e));
  await env.DB.prepare("DELETE FROM sessions WHERE expires_at<?")
    .bind(nowSec())
    .run()
    .catch((e) => console.error("cron 清理会话失败", e));
}
