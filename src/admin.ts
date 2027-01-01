// 管理后台：cookie 会话 + CSRF 双提交，页面结构与文案移植自 Go 版
// bridge/internal/server/admin.go 与 templates/*.html。
// Cloudflare 版差异：接收方式固定 webhook（无长轮询）、无在线升级页、
// 备份改为 R2 归档（见 cron.ts），blocked 提示存 settings 表。
import type { Env } from "./env";
import type { BridgeRow, TokenRow } from "./db";
import { getBridgeById, getSetting, setSetting, nowSec } from "./db";
import {
  encryptSecret,
  decryptSecret,
  sha256Hex,
  randomHex,
  hashPassword,
  verifyPassword,
} from "./crypto";
import { tgCallRawToken } from "./telegram";
import type { TgUser } from "./telegram";
import { runArchive } from "./cron";

const SESSION_COOKIE = "mb_admin";
const CSRF_COOKIE = "mb_csrf";
const FLASH_COOKIE = "mb_flash";
const SESSION_TTL = 7 * 24 * 3600; // 会话 7 天

// ---------- 小工具 ----------

// esc 转义用户输入后拼进 HTML。所有动态文本都必须过这一道。
function esc(s: unknown): string {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function truncate(s: string, n: number): string {
  const chars = [...s];
  return chars.length > n ? chars.slice(0, n).join("") + "…" : s;
}

// ts 把 unix 秒格式化成上海时间，和 Go 版后台显示一致。
function ts(sec: number | null | undefined): string {
  if (!sec) return "";
  return new Intl.DateTimeFormat("zh-CN", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  })
    .format(new Date(sec * 1000))
    .replace(/\//g, "-");
}

function parseCookies(req: Request): Map<string, string> {
  const out = new Map<string, string>();
  for (const part of (req.headers.get("Cookie") || "").split(";")) {
    const i = part.indexOf("=");
    if (i > 0) out.set(part.slice(0, i).trim(), part.slice(i + 1).trim());
  }
  return out;
}

function cookieHeader(name: string, value: string, maxAge: number, httpOnly = true): string {
  const parts = [`${name}=${value}`, "Path=/", `Max-Age=${maxAge}`, "SameSite=Lax", "Secure"];
  if (httpOnly) parts.push("HttpOnly");
  return parts.join("; ");
}

function redirect(to: string, cookies: string[] = []): Response {
  const h = new Headers({ Location: to });
  for (const c of cookies) h.append("Set-Cookie", c);
  return new Response(null, { status: 303, headers: h });
}

// flash 一次性提示放 cookie，下次渲染读出来。值要 URL 编码，
// 否则中文进 Cookie 头会被浏览器丢弃（Go 版踩过这个坑）。
function flashCookie(kind: "ok" | "err", msg: string): string {
  return cookieHeader(FLASH_COOKIE, encodeURIComponent(`${kind}|${msg}`), 30);
}

function flashRedirect(to: string, kind: "ok" | "err", msg: string): Response {
  return redirect(to, [flashCookie(kind, msg)]);
}

function readFlash(req: Request): { kind: string; msg: string } | null {
  const raw = parseCookies(req).get(FLASH_COOKIE);
  if (!raw) return null;
  try {
    const v = decodeURIComponent(raw);
    const i = v.indexOf("|");
    if (i < 0) return null;
    return { kind: v.slice(0, i), msg: v.slice(i + 1) };
  } catch {
    return null;
  }
}

// parseAllowedUserIDs 解析允许名单：逗号/空格/分号分隔的正整数，去重。
// 空名单合法，含义是"谁都不收"。
function parseAllowedUserIDs(raw: string): { value: string } | { error: string } {
  const parts = raw.split(/[,，;；\s]+/).filter(Boolean);
  const seen = new Set<string>();
  const out: string[] = [];
  for (const p of parts) {
    if (!/^-?\d+$/.test(p)) {
      return { error: `"${p}" 不是用户 ID：它应该是一串纯数字，例如 123456789` };
    }
    const v = parseInt(p, 10);
    if (v <= 0) {
      return { error: `${v} 是群或频道的会话 ID；这里要填人的 ID（正数），可私聊 @userinfobot 获取` };
    }
    if (!seen.has(p)) {
      seen.add(p);
      out.push(String(v));
    }
  }
  return { value: out.join(",") };
}

function randomSlug(n: number): string {
  // 去掉容易看错的 l/1/0/o，slug 会出现在 webhook 地址里。
  const alphabet = "abcdefghijkmnpqrstuvwxyz23456789";
  const buf = crypto.getRandomValues(new Uint8Array(n));
  return [...buf].map((b) => alphabet[b % alphabet.length]).join("");
}

function newBridgeToken(): string {
  return "mb_" + randomHex(24);
}

// ---------- 页面骨架（样式移植自 layout_head.html） ----------

const CSS = `
:root{--bg:#f6f7f9;--panel:#ffffff;--line:#e3e6ea;--text:#1c1f23;--muted:#6b7280;
--accent:#2563eb;--accent-weak:#eef3ff;--ok:#15803d;--ok-bg:#e9f7ef;--warn:#a16207;
--warn-bg:#fdf6e3;--err:#b91c1c;--err-bg:#fdecec;
--mono:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;color-scheme:light}
*{box-sizing:border-box}
html{-webkit-text-size-adjust:100%}
body{margin:0;background:var(--bg);color:var(--text);overflow-wrap:break-word;
font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Hiragino Sans GB","Microsoft YaHei",sans-serif}
a{color:var(--accent);text-decoration:none}
a:hover{text-decoration:underline}
header{background:#fff;border-bottom:1px solid var(--line);position:sticky;top:0;z-index:10}
.wrap{max-width:1080px;margin:0 auto;padding:0 20px}
.bar{display:flex;align-items:center;gap:20px;height:56px}
.brand{font-weight:650;letter-spacing:.2px;white-space:nowrap;color:var(--text)}
.brand:hover{text-decoration:none}
.brand span{color:var(--muted);font-weight:400;font-size:13px;margin-left:8px}
nav{display:flex;gap:4px;margin-left:auto;min-width:0;overflow-x:auto;scrollbar-width:none}
nav::-webkit-scrollbar{display:none}
nav a{padding:6px 12px;border-radius:7px;color:var(--text);font-size:14px;white-space:nowrap;flex:0 0 auto}
nav a:hover{background:var(--bg);text-decoration:none}
nav a.on{background:var(--accent-weak);color:var(--accent)}
nav form{flex:0 0 auto;margin:0}
main{padding:28px 0 60px}
h1{font-size:22px;margin:0 0 4px}
h2{font-size:16px;margin:0 0 12px}
.sub{color:var(--muted);font-size:13px;margin:0 0 22px}
.card{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:18px 20px;margin-bottom:16px}
.grid{display:grid;gap:12px}
.stats{grid-template-columns:repeat(auto-fit,minmax(140px,1fr))}
.stat{background:#fff;border:1px solid var(--line);border-radius:10px;padding:14px 16px}
.stat b{display:block;font-size:22px;font-weight:650;line-height:1.3}
.stat span{color:var(--muted);font-size:12px}
.tw{overflow-x:auto;-webkit-overflow-scrolling:touch}
table{width:100%;border-collapse:collapse;font-size:14px}
th,td{text-align:left;padding:10px 8px;border-bottom:1px solid var(--line);vertical-align:top}
th{color:var(--muted);font-weight:500;font-size:12px;text-transform:uppercase;letter-spacing:.04em;white-space:nowrap}
tr:last-child td{border-bottom:0}
.pill{display:inline-block;padding:2px 8px;border-radius:999px;font-size:12px;line-height:1.7;white-space:nowrap}
.pill.ok{background:var(--ok-bg);color:var(--ok)}
.pill.warn{background:var(--warn-bg);color:var(--warn)}
.pill.mute{background:#f0f2f5;color:var(--muted)}
code,.mono{font-family:var(--mono);font-size:13px}
code{overflow-wrap:anywhere}
.token{background:#f7f8fa;border:1px dashed var(--line);border-radius:8px;padding:10px 12px;
word-break:break-all;font-family:var(--mono);font-size:13px}
.copyhead{display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap;margin:18px 0 7px}
.copyhead.first{margin-top:0}
.copyhead .lbl{margin:0;font-size:13px;color:var(--muted)}
textarea.copybox{width:100%;min-height:230px;padding:11px 12px;border:1px solid var(--line);
border-radius:8px;background:#f7f8fa;color:var(--text);resize:vertical;
font-family:var(--mono);font-size:12.5px;line-height:1.65}
.copybtn{white-space:nowrap;flex:0 0 auto}
.fold>summary{display:inline-flex;align-items:center;gap:6px;padding:7px 12px;
border:1px solid var(--line);border-radius:8px;background:#fff;
font-size:13px;color:var(--accent);cursor:pointer;list-style:none;user-select:none}
.fold>summary::-webkit-details-marker{display:none}
.fold>summary:hover{background:var(--bg)}
.fold .fold-act{color:var(--muted);font-size:12px}
.fold .fold-act::before{content:"· 展开"}
.fold[open] .fold-act::before{content:"· 收起"}
.fold[open]>summary{margin-bottom:7px}
label{display:block;font-size:13px;color:var(--muted);margin:12px 0 6px}
input[type=text],input[type=password],input[type=search],input[type=date],select,textarea{
width:100%;padding:9px 11px;border:1px solid var(--line);border-radius:8px;font-size:14px;
background:#fff;color:var(--text);font-family:inherit}
input:focus,select:focus,textarea:focus{outline:2px solid var(--accent-weak);border-color:var(--accent)}
.btn{display:inline-block;padding:8px 14px;border-radius:8px;border:1px solid var(--line);
background:#fff;color:var(--text);font-size:14px;cursor:pointer;font-family:inherit;line-height:1.4}
.btn:hover{background:var(--bg)}
.btn.primary{background:var(--accent);border-color:var(--accent);color:#fff}
.btn.primary:hover{filter:brightness(.95)}
.btn.danger{color:var(--err);border-color:#f3c7c7}
.row{display:flex;gap:10px;align-items:center;flex-wrap:wrap}
.danger-zone{margin-top:18px;padding-top:16px;border-top:1px solid var(--line)}
.msg{padding:10px 14px;border-radius:9px;margin-bottom:16px;font-size:14px}
.msg.ok{background:var(--ok-bg);color:var(--ok)}
.msg.err{background:var(--err-bg);color:var(--err)}
.chat{display:flex;flex-direction:column;gap:10px}
.bubble{max-width:78%;padding:9px 13px;border-radius:12px;background:#fff;border:1px solid var(--line)}
.bubble.out{align-self:flex-end;background:var(--accent-weak);border-color:#d8e3ff}
.bubble .body{white-space:pre-wrap;word-break:break-word}
.meta{font-size:11px;color:var(--muted);margin-bottom:3px}
.empty{color:var(--muted);font-size:14px;padding:18px 0;text-align:center}
.split{display:grid;grid-template-columns:1fr 1fr;gap:16px}
.list{list-style:none;margin:0;padding:0}
.list li{padding:10px 0;border-bottom:1px solid var(--line);display:flex;gap:10px;align-items:center}
.list li:last-child{border-bottom:0}
.list .grow{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
@media(max-width:760px){.split{grid-template-columns:1fr}.bubble{max-width:92%}}
@media(max-width:720px){
.wrap{padding:0 14px}.bar{height:52px;gap:10px}.brand{font-size:15px}.brand span{display:none}
nav{gap:2px}nav a{padding:7px 9px;font-size:13px}nav .btn{padding:6px 9px;font-size:13px}
main{padding:18px 0 40px}h1{font-size:20px}h2{font-size:15px}
.sub{font-size:12.5px;margin-bottom:16px}.card{padding:14px;border-radius:10px;margin-bottom:12px}
.stats{grid-template-columns:repeat(2,1fr);gap:8px}.stat{padding:11px 12px}.stat b{font-size:19px}
th,td{padding:9px 6px;font-size:13px}th{font-size:11px}
input[type=text],input[type=password],input[type=search],input[type=date],select,textarea{font-size:16px;padding:10px 11px}
.btn{padding:9px 12px}.row{gap:8px}.list li{flex-wrap:wrap;gap:4px}
.list .grow{flex:1 1 100%;white-space:normal;overflow:visible;text-overflow:clip}
.list .grow + span{margin-left:auto;text-align:right}
.bubble{max-width:96%}.meta{font-size:10.5px;line-height:1.5}
.meta .pill{font-size:10.5px;padding:1px 6px}
textarea.copybox{font-size:12px;min-height:210px}.copyhead{margin:16px 0 6px}}
`;

// 复制按钮脚本：按 data-copy 指向的元素 id 取文本写剪贴板。
// 无 clipboard API 时退化为全选。折叠展开时把 textarea 撑到实际高度。
const COPY_SCRIPT = `<script>
(function(){
'use strict';
function textOf(el){return (el.tagName==='TEXTAREA'||el.tagName==='INPUT')?el.value:el.textContent;}
function selectAll(el){
  if(el.select){el.focus();el.select();return;}
  var r=document.createRange();r.selectNodeContents(el);
  var s=window.getSelection();if(s){s.removeAllRanges();s.addRange(r);}
}
function flash(btn,text){
  if(btn.dataset.busy==='1')return;
  var old=btn.textContent;btn.dataset.busy='1';btn.textContent=text;
  setTimeout(function(){btn.textContent=old;btn.dataset.busy='';},1800);
}
function autosize(el){el.style.height='auto';el.style.height=(el.scrollHeight+2)+'px';}
var folds=document.querySelectorAll('details.fold');
for(var i=0;i<folds.length;i++){
  folds[i].addEventListener('toggle',function(){
    if(!this.open)return;
    var ta=this.querySelector('textarea.copybox');
    if(ta)autosize(ta);
  });
}
document.addEventListener('click',function(e){
  var btn=e.target.closest('[data-copy]');
  if(!btn)return;
  e.preventDefault();
  var el=document.getElementById(btn.getAttribute('data-copy'));
  if(!el)return;
  var text=textOf(el);
  if(navigator.clipboard&&window.isSecureContext){
    navigator.clipboard.writeText(text).then(function(){flash(btn,'已复制');},
      function(){selectAll(el);flash(btn,'已选中，请复制');});
  }else{selectAll(el);flash(btn,'已选中，请复制');}
});
})();
</script>`;

interface PageOpts {
  title: string;
  active: string;
  csrf: string;
  flash?: { kind: string; msg: string } | null;
  cookies?: string[];
}

function page(opts: PageOpts, body: string): Response {
  const nav: Array<[string, string, string]> = [
    ["new", "/bridges/new", "搭桥"],
    ["conversations", "/conversations", "会话"],
    ["settings", "/settings", "设置"],
  ];
  const navHtml = nav
    .map(([key, href, label]) => `<a href="${href}" class="${opts.active === key ? "on" : ""}">${label}</a>`)
    .join("");
  const flashHtml = opts.flash
    ? `<div class="msg ${opts.flash.kind === "ok" ? "ok" : "err"}">${esc(opts.flash.msg)}</div>`
    : "";
  const html = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>${esc(opts.title)} · Muse Bridge</title>
<style>${CSS}</style>
</head>
<body>
<header><div class="wrap bar">
<a class="brand" href="/">Muse Bridge</a>
<nav>${navHtml}</nav>
</div></header>
<main class="wrap">
${flashHtml}
${body}
</main>
${COPY_SCRIPT}
</body>
</html>`;
  const h = new Headers({
    "Content-Type": "text/html; charset=utf-8",
    "Content-Security-Policy":
      "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; base-uri 'none'; form-action 'self'",
    "X-Content-Type-Options": "nosniff",
    "Referrer-Policy": "same-origin",
  });
  for (const c of opts.cookies || []) h.append("Set-Cookie", c);
  if (opts.flash) h.append("Set-Cookie", cookieHeader(FLASH_COOKIE, "", 0));
  return new Response(html, { headers: h });
}

// 登录/初始化页样式（移植自 login.html / setup.html）。
function authPage(title: string, body: string): Response {
  const html = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>${esc(title)} · Muse Bridge</title>
<style>
:root{color-scheme:light}
*{box-sizing:border-box}
html{-webkit-text-size-adjust:100%}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:#f6f7f9;color:#1c1f23;
padding:20px;font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
.box{width:min(340px,100%);background:#fff;border:1px solid #e3e6ea;border-radius:14px;padding:26px 24px}
h1{font-size:19px;margin:0 0 4px}
p{color:#6b7280;font-size:13px;margin:0 0 18px}
label{display:block;font-size:13px;color:#6b7280;margin:12px 0 6px}
input{width:100%;padding:9px 11px;border:1px solid #e3e6ea;border-radius:8px;font-size:14px;
font-family:inherit;background:#fff;color:#1c1f23}
input:focus{outline:2px solid #eef3ff;border-color:#2563eb}
button{width:100%;margin-top:18px;padding:10px;border:0;border-radius:8px;background:#2563eb;
color:#fff;font-size:14px;cursor:pointer;font-family:inherit}
.err{background:#fdecec;color:#b91c1c;padding:9px 12px;border-radius:8px;font-size:13px;margin-bottom:6px}
.hint{font-size:12px;color:#6b7280;margin:6px 0 0}
@media(max-width:720px){.box{padding:22px 18px}input{font-size:16px}}
</style>
</head>
<body>${body}</body>
</html>`;
  return new Response(html, {
    headers: {
      "Content-Type": "text/html; charset=utf-8",
      "Content-Security-Policy":
        "default-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'",
      "X-Content-Type-Options": "nosniff",
    },
  });
}

function csrfField(csrf: string): string {
  return `<input type="hidden" name="csrf_token" value="${esc(csrf)}">`;
}

// ---------- 会话与 CSRF ----------

async function countAdmins(env: Env): Promise<number> {
  const r = await env.DB.prepare("SELECT COUNT(*) AS n FROM admins").first<{ n: number }>();
  return r?.n ?? 0;
}

interface AdminRow {
  id: number;
  username: string;
  password_hash: string;
  created_at: number;
}

async function currentAdmin(env: Env): Promise<AdminRow | null> {
  return env.DB.prepare("SELECT * FROM admins ORDER BY id LIMIT 1").first<AdminRow>();
}

// startSession 发会话 cookie（库里只存 sha256）+ CSRF cookie。
async function startSession(env: Env): Promise<string[]> {
  const token = randomHex(32);
  const now = nowSec();
  await env.DB.prepare("INSERT INTO sessions(token_hash, expires_at, created_at) VALUES(?,?,?)")
    .bind(await sha256Hex(token), now + SESSION_TTL, now)
    .run();
  return [
    cookieHeader(SESSION_COOKIE, token, SESSION_TTL),
    cookieHeader(CSRF_COOKIE, randomHex(24), SESSION_TTL),
  ];
}

async function sessionValid(env: Env, req: Request): Promise<boolean> {
  const token = parseCookies(req).get(SESSION_COOKIE);
  if (!token) return false;
  const r = await env.DB.prepare(
    "SELECT id FROM sessions WHERE token_hash=? AND expires_at>?",
  )
    .bind(await sha256Hex(token), nowSec())
    .first();
  return r !== null;
}

// validCSRF 双提交校验：mb_csrf cookie 与表单字段 / X-CSRF-Token 头比对。
function validCSRF(req: Request, form: FormData | null): boolean {
  const cookie = parseCookies(req).get(CSRF_COOKIE);
  if (!cookie) return false;
  const got = req.headers.get("X-CSRF-Token") || String(form?.get("csrf_token") ?? "");
  if (got.length !== cookie.length) return false;
  let diff = 0;
  for (let i = 0; i < got.length; i++) diff |= got.charCodeAt(i) ^ cookie.charCodeAt(i);
  return diff === 0;
}

// ensureCSRF 取现有 CSRF token；没有就新发一枚并随响应下发。
function ensureCSRF(req: Request): { csrf: string; cookies: string[] } {
  const existing = parseCookies(req).get(CSRF_COOKIE);
  if (existing) return { csrf: existing, cookies: [] };
  const csrf = randomHex(24);
  return { csrf, cookies: [cookieHeader(CSRF_COOKIE, csrf, SESSION_TTL)] };
}

// ---------- 登录 / 初始化 ----------

function loginPage(error = ""): Response {
  return authPage(
    "登录",
    `<form class="box" method="post" action="/login">
<h1>Muse Bridge</h1>
<p>管理员登录</p>
${error ? `<div class="err">${esc(error)}</div>` : ""}
<label>用户名</label>
<input type="text" name="username" autocomplete="username" autofocus required>
<label>密码</label>
<input type="password" name="password" autocomplete="current-password" required>
<button type="submit">登录</button>
</form>`,
  );
}

function setupPage(error = "", username = ""): Response {
  return authPage(
    "创建管理员",
    `<form class="box" method="post" action="/setup">
<h1>创建管理员</h1>
<p>设一个管理员账号。</p>
${error ? `<div class="err">${esc(error)}</div>` : ""}
<label>用户名</label>
<input type="text" name="username" value="${esc(username)}" autocomplete="username" pattern="[A-Za-z0-9._\\-]{3,32}" required autofocus>
<label>密码</label>
<input type="password" name="password" autocomplete="new-password" minlength="8" required>
<label>再输一次密码</label>
<input type="password" name="password2" autocomplete="new-password" minlength="8" required>
<p class="hint">密码至少 8 位，忘了只能改数据库重置。</p>
<button type="submit">创建并进入</button>
</form>`,
  );
}

async function handleSetupPost(env: Env, form: FormData): Promise<Response> {
  if ((await countAdmins(env)) > 0) return redirect("/login");
  const username = String(form.get("username") ?? "").trim();
  const password = String(form.get("password") ?? "");
  const password2 = String(form.get("password2") ?? "");
  if (!/^[A-Za-z0-9._-]{3,32}$/.test(username)) {
    return setupPage("用户名 3–32 位，只能用字母、数字、点、下划线和连字符", username);
  }
  if (password.length < 8) return setupPage("密码至少 8 位", username);
  if (password !== password2) return setupPage("两次输入的密码不一致", username);
  // 判断"表为空"和写入同一条 SQL，并发提交只有一个人能建成。
  const res = await env.DB.prepare(
    `INSERT INTO admins(username, password_hash, created_at)
     SELECT ?,?,? WHERE NOT EXISTS (SELECT 1 FROM admins)`,
  )
    .bind(username, await hashPassword(password), nowSec())
    .run();
  if (!res.meta.changes) return redirect("/login");
  return redirect("/", await startSession(env));
}

async function handleLoginPost(env: Env, form: FormData): Promise<Response> {
  if ((await countAdmins(env)) === 0) return redirect("/setup");
  const username = String(form.get("username") ?? "").trim();
  const password = String(form.get("password") ?? "");
  const admin = await env.DB.prepare("SELECT * FROM admins WHERE username=?")
    .bind(username)
    .first<AdminRow>();
  // 失败统一提示，不区分用户不存在还是密码不对。
  if (!admin || !(await verifyPassword(password, admin.password_hash))) {
    return loginPage("用户名或密码不正确");
  }
  return redirect("/", await startSession(env));
}

async function handleLogout(env: Env, req: Request, form: FormData): Promise<Response> {
  // 退出也走 CSRF 校验，避免别的站点一键把人登出。
  const token = parseCookies(req).get(SESSION_COOKIE);
  if (token && !validCSRF(req, form)) {
    return new Response("CSRF token 校验失败，请刷新页面后重试", { status: 403 });
  }
  if (token) {
    await env.DB.prepare("DELETE FROM sessions WHERE token_hash=?")
      .bind(await sha256Hex(token))
      .run();
  }
  return redirect("/login", [
    cookieHeader(SESSION_COOKIE, "", 0),
    cookieHeader(CSRF_COOKIE, "", 0),
  ]);
}

// ---------- 接入提示词（文案原样移植自 Go 版，令牌不进提示词） ----------

function onboardPrompt(base: string, slug: string): string {
  const hook = `/pending-count?bridge=${slug}`;
  return `桥地址：${base}
桥标识：${slug}

这是一个桥，用户发送的消息在桥暂存，你认领、回复，桥负责把回复发回用户。

接入步骤：
1. 注册 connector：api_key，bearer_header，api_hosts 用上面的桥地址；
2. 令牌我另外单独发给你 —— 通过 Muse 的安全录入页面提交，不要让我粘贴在聊天里。收到后按 bearer_header 方式带上。
3. 写一个 helper（命名为 muse-bridge.py），实现下面的接口；写好后先跑一次 stats 确认连通，再开始收消息。如果超时，重试一次再判断。

接口（除 pending-count 外都要带 Bearer 令牌；任务 id 的字段名就是 id，返回都是 JSON，成功时 ok 为 true）：
- GET ${hook} → {"ok":true,"pending":N}，N 是这座桥的待处理消息数；
- GET /poll?limit=5&lease_seconds=180 → 认领待处理消息，返回 {"ok":true,"lease_id":"...","messages":[...]}。每条消息有 id、lease_id、source，以及消息文本、发送者、chat_id 等字段；source 为 mcp 的消息来自 MCP 调用方，回复会直接回给它，处理方式不变；返回空数组表示当前没有可认领的消息，直接结束这一轮；lease_seconds 要够覆盖你的思考时间，默认 180 秒，范围 30–900；
- POST /reply {"id":1,"lease_id":"...","text":"...","mode":"final"} → 发出回复。mode 只能是 draft 或 final，省略按 final 处理：draft 先占位、后续编辑同一条，适合边想边发；final 是定稿。桥会自动分段、退避重试并 ack，发完不用再调 ack；
- 媒体：消息带图片/视频/文件时，poll 的每条消息多一个 media 字段（kind、file_name、mime_type、file_size、download_path）。带令牌 GET download_path 就能拿到文件本体，保存到本地再查看；downloadable 为 false 表示文件太大桥取不到（超过 20MB），只能根据配文和文件名回应；
- POST /reply-media（multipart/form-data）→ 发送图片/视频/文件。字段：file（文件本体）、id、lease_id、caption（可选配文）、kind（可空自动判断；document 表示原样发文件不压缩）。发送即定稿并自动 ack。不回复、主动发到某个会话时，把 id/lease_id 换成 chat_id。图片上限 10MB，其他文件 50MB；
- POST /ack {"ids":[1],"lease_id":"..."} → 不回复，直接完成；
- POST /fail {"id":1,"lease_id":"...","error":"..."} → 没能完成，让桥稍后重投；超过上限进死信，后台可重放；
- POST /extend {"id":1,"lease_id":"...","lease_seconds":180} → 续租，lease_seconds 同样 30–900。处理时间可能超过租约时先续租，否则过期会被重新投递，导致重复回复；
- GET /stats → 队列状态。

Hook 与定时任务：
- 建一个名为 muse-bridge-pending 的 hook，每 5 秒请求一次 GET ${hook}。
- pending 为 0 就安静退出，不要产生任何输出；大于 0 就唤醒你，走一遍 poll → reply；
- 同一批待处理不要反复唤醒自己：上一次唤醒后 90 秒内、且数量没有增加，继续等下一轮；
- 唤醒只是提示「有活」，具体有哪些消息仍然要靠 poll 认领，不要拿 pending 的数字当消息内容。
- 再建一个每 5 分钟运行一次的定时任务，内容和上面的 hook 完全一样：请求 GET ${hook}，pending 为 0 就安静退出、大于 0 就走一遍 poll → reply，同样遵守 90 秒内不重复唤醒。它是 hook 的兜底：hook 漏掉或你没被唤醒时，定时任务最多迟 5 分钟把消息捞回来。`;
}

function mcpPrompt(base: string, slug: string): string {
  return `接入 MCP：给 Muse 发消息

这是一个 MCP 服务（Streamable HTTP），连上之后你可以用工具给 Muse 发消息并同步等回复。回复直接回给你，不经过其他渠道。

连接信息：
- 端点：${base}/mcp
- 传输：Streamable HTTP（POST JSON-RPC，无状态，不需要 session）
- 鉴权：Authorization: Bearer <桥令牌>。令牌我另外单独发给你，不要让我粘贴在聊天里，通过你的安全录入方式保存。

客户端配置示例（把 <桥令牌> 换成我给你的令牌）：
{
  "mcpServers": {
    "muse-bridge-${slug}": {
      "type": "http",
      "url": "${base}/mcp",
      "headers": { "Authorization": "Bearer <桥令牌>" }
    }
  }
}

工具：
- send_message {text, wait_seconds, media} → 给 Muse 发消息并阻塞等回复，回复就是工具返回值。wait_seconds 默认 120、最大 600，0 表示只入队不等；超时没等到会返回 job_id；
- get_reply {job_id, wait_seconds} → 按 job_id 继续等或查询回复，wait_seconds 默认 0（立即返回）。

带图片/视频/文件时，send_message 的 media 三选一（最大 50MB）：
- {"url": "https://..."}：文件在网上时用这个，服务端代为下载（仅公网地址）；
- {"upload_id": "up_..."}：本地文件先上传再引用：POST ${base}/upload（multipart，带同样的 Bearer 令牌，字段 file）拿到 upload_id，一次性、24 小时内有效；
- {"data": "<base64>", "mime_type": "image/png", "filename": "x.png"}：小文件内联。
Muse 回复带图片/音频时会内联返回，视频/文件给 download_path，带令牌 GET ${base} + download_path 下载。

连上后先发一条测试消息确认能收到回复，再开始正式使用。`;
}

// ---------- 首页（桥列表） ----------

interface DeadJob {
  job_id: number;
  bridge_id: number;
  text: string;
  last_error: string | null;
  updated_at: number;
  chat_id: number;
  chat_title: string | null;
}

async function listDeadJobs(env: Env, bridgeId: number, limit: number): Promise<DeadJob[]> {
  const q = bridgeId
    ? `SELECT j.id AS job_id, j.bridge_id, m.text, j.last_error, j.updated_at,
              c.chat_id, c.title AS chat_title
         FROM jobs j JOIN messages m ON m.id=j.message_id
         JOIN conversations c ON c.id=m.conversation_id
        WHERE j.status='dead' AND j.bridge_id=? ORDER BY j.updated_at DESC LIMIT ?`
    : `SELECT j.id AS job_id, j.bridge_id, m.text, j.last_error, j.updated_at,
              c.chat_id, c.title AS chat_title
         FROM jobs j JOIN messages m ON m.id=j.message_id
         JOIN conversations c ON c.id=m.conversation_id
        WHERE j.status='dead' ORDER BY j.updated_at DESC LIMIT ?`;
  const stmt = bridgeId ? env.DB.prepare(q).bind(bridgeId, limit) : env.DB.prepare(q).bind(limit);
  const { results } = await stmt.all<DeadJob>();
  return results;
}

function deadTable(jobs: DeadJob[], csrf: string, withChat: boolean): string {
  const rows = jobs
    .map(
      (j) => `<tr>
<td class="mono">${esc(ts(j.updated_at))}</td>
${withChat ? `<td>${esc(j.chat_title || j.chat_id)}</td>` : ""}
<td style="max-width:320px">${esc(truncate(j.text, 120))}</td>
<td style="max-width:220px;color:var(--err)">${esc(truncate(j.last_error || "", 100))}</td>
<td><form method="post" action="/jobs/${j.job_id}/replay" style="margin:0">${csrfField(csrf)}<button class="btn">重放</button></form></td>
</tr>`,
    )
    .join("");
  return `<div class="tw"><table>
<thead><tr><th>时间</th>${withChat ? "<th>会话</th>" : ""}<th>内容</th><th>错误</th><th></th></tr></thead>
<tbody>${rows}</tbody></table></div>`;
}

async function dashboardPage(env: Env, req: Request): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const { results: bridges } = await env.DB.prepare(
    "SELECT * FROM bridges ORDER BY id",
  ).all<BridgeRow>();
  const counts = await env.DB.prepare(
    `SELECT
       (SELECT COUNT(*) FROM jobs WHERE status='pending' AND next_retry_at<=?) AS pending,
       (SELECT COUNT(*) FROM jobs WHERE status='processing') AS processing,
       (SELECT COUNT(*) FROM jobs WHERE status='dead') AS dead,
       (SELECT COUNT(*) FROM messages WHERE created_at>=?) AS today`,
  )
    .bind(nowSec(), startOfTodayShanghai())
    .first<{ pending: number; processing: number; dead: number; today: number }>();
  const dead = await listDeadJobs(env, 0, 20);
  const bridgeList = bridges.length
    ? `<ul class="list">${bridges
        .map((b) => `<li><a href="/bridges/${b.id}">${esc(b.name)}</a></li>`)
        .join("")}</ul>`
    : `<div class="empty">还没有桥。点顶部「搭桥」开一座。</div>`;
  const body = `<h1>桥</h1>
<div class="grid stats" style="margin-bottom:18px">
<div class="stat"><b>${counts?.today ?? 0}</b><span>今日消息</span></div>
<div class="stat"><b>${counts?.pending ?? 0}</b><span>待处理</span></div>
<div class="stat"><b>${counts?.processing ?? 0}</b><span>处理中</span></div>
<div class="stat"><b>${counts?.dead ?? 0}</b><span>死信</span></div>
</div>
<div class="card">
${bridgeList}
</div>
${
  dead.length
    ? `<div class="card"><h2>死信</h2>
<p class="sub" style="margin-bottom:10px">重试到上限仍失败，检查后点重放。</p>
${deadTable(dead, csrf, true)}</div>`
    : ""
}`;
  return page(
    { title: "桥", active: "", csrf, flash: readFlash(req), cookies },
    body,
  );
}

// 上海时区今日零点的 unix 秒（今日消息统计用）。
function startOfTodayShanghai(): number {
  const now = new Date();
  const parts = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).format(now);
  return Math.floor(Date.parse(`${parts}T00:00:00+08:00`) / 1000);
}

// ---------- 搭桥 ----------

function newBridgePage(req: Request): Response {
  const { csrf, cookies } = ensureCSRF(req);
  const body = `<h1>搭桥</h1>
<p class="sub">一个机器人 + 一个 Muse。token 加密存储。</p>
<form class="card" method="post" action="/bridges">${csrfField(csrf)}
<label>桥名字</label>
<input type="text" name="name" placeholder="例如：小助手 / 客服一号" required>
<label>机器人 token（从 @BotFather 获取）</label>
<input type="text" name="bot_token" placeholder="123456789:AA..." required autocomplete="off">
<label>允许的 Telegram 用户 ID（可留空，逗号分隔，私聊 @userinfobot 获取ID）。</label>
<input type="text" name="allowed_user_ids" placeholder="留空 = 谁都不收，建好后在详情页填" inputmode="numeric">
<p class="sub" style="margin:6px 0 0">建桥时自动注册 webhook。</p>
<div class="row" style="margin-top:20px">
<button class="btn primary" type="submit">创建并校验 token</button>
<a class="btn" href="/">取消</a>
</div>
</form>`;
  return page({ title: "搭桥", active: "new", csrf, flash: readFlash(req), cookies }, body);
}

async function issueToken(env: Env, bridgeId: number, label: string): Promise<number> {
  const token = newBridgeToken();
  const res = await env.DB.prepare(
    `INSERT INTO bridge_tokens(bridge_id, label, token_hash, token_prefix, token_enc, created_at)
     VALUES(?,?,?,?,?,?)`,
  )
    .bind(
      bridgeId,
      label,
      await sha256Hex(token),
      token.slice(0, 10),
      await encryptSecret(env, token),
      nowSec(),
    )
    .run();
  return res.meta.last_row_id;
}

async function registerWebhook(env: Env, botToken: string, slug: string, secret: string): Promise<void> {
  await tgCallRawToken(botToken, "setWebhook", {
    url: `${env.PUBLIC_URL}/tg/${slug}`,
    secret_token: secret,
  });
}

async function createBridge(env: Env, req: Request, form: FormData): Promise<Response> {
  const name = String(form.get("name") ?? "").trim();
  const botToken = String(form.get("bot_token") ?? "").trim();
  const allowed = parseAllowedUserIDs(String(form.get("allowed_user_ids") ?? ""));
  if ("error" in allowed) return flashRedirect("/bridges/new", "err", allowed.error);
  if (!name || !botToken) {
    return flashRedirect("/bridges/new", "err", "桥名字和机器人 token 都必须填写");
  }
  let info: TgUser;
  try {
    info = await tgCallRawToken<TgUser>(botToken, "getMe");
  } catch (e) {
    return flashRedirect(
      "/bridges/new",
      "err",
      `Token 校验失败：${e instanceof Error ? e.message : e}`,
    );
  }
  const now = nowSec();
  const secret = randomHex(24);
  // slug 随机生成，撞名重摇（只有 UNIQUE 冲突才值得重试）。
  let bridgeId = 0;
  let slug = "";
  for (let attempt = 0; attempt < 6; attempt++) {
    slug = randomSlug(8);
    try {
      const res = await env.DB.prepare(
        `INSERT INTO bridges(slug, name, bot_token_enc, bot_id, bot_username, webhook_secret,
                             allowed_user_ids, mode, status, created_at, updated_at)
         VALUES(?,?,?,?,?,?,?,'webhook','active',?,?)`,
      )
        .bind(
          slug,
          name,
          await encryptSecret(env, botToken),
          info.id,
          info.username ?? null,
          secret,
          allowed.value,
          now,
          now,
        )
        .run();
      bridgeId = res.meta.last_row_id;
      break;
    } catch (e) {
      if (attempt >= 5 || !String(e).includes("UNIQUE")) {
        return flashRedirect("/bridges/new", "err", `创建失败：${e instanceof Error ? e.message : e}`);
      }
    }
  }
  await issueToken(env, bridgeId, "默认");
  let flash: string[] = [];
  try {
    await registerWebhook(env, botToken, slug, secret);
  } catch (e) {
    flash = [flashCookie("err", `webhook 注册失败（${e instanceof Error ? e.message : e}），可在详情页保存设置重试。`)];
  }
  // 303 跳详情页，刷新不会重复建桥；令牌存了密文，详情页能显示。
  return redirect(`/bridges/${bridgeId}?created=1`, flash);
}

// ---------- 桥详情 ----------

interface ConversationRow {
  id: number;
  bridge_id: number;
  platform: string;
  chat_id: number;
  chat_type: string;
  title: string | null;
  last_message_at: number;
  message_count: number;
  pending_count: number;
}

interface BlockedNotice {
  user_id?: number;
  name?: string;
  username?: string;
  at?: number;
}

async function bridgeDetailPage(
  env: Env,
  req: Request,
  bridge: BridgeRow,
  justCreated: boolean,
): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const base = env.PUBLIC_URL;
  const { results: tokens } = await env.DB.prepare(
    "SELECT * FROM bridge_tokens WHERE bridge_id=? ORDER BY id DESC",
  )
    .bind(bridge.id)
    .all<TokenRow>();
  // 最新一枚有效令牌靠 token_enc 解密展示；解不开标 legacy。
  let tokenPlain = "";
  let tokenLegacy = false;
  for (const t of tokens) {
    if (t.revoked_at) continue;
    if (!t.token_enc) {
      tokenLegacy = true;
      break;
    }
    try {
      tokenPlain = await decryptSecret(env, t.token_enc);
    } catch {
      tokenLegacy = true;
    }
    break;
  }
  const dead = await listDeadJobs(env, bridge.id, 20);
  let blocked: BlockedNotice | null = null;
  const blockedRaw = await getSetting(env, `blocked:${bridge.id}`);
  if (blockedRaw) {
    try {
      const b = JSON.parse(blockedRaw) as Record<string, unknown>;
      blocked = {
        user_id: Number(b.sender_id ?? b.user_id ?? 0),
        name: String(b.sender_name ?? b.name ?? ""),
        username: String(b.username ?? ""),
        at: Number(b.at ?? 0),
      };
    } catch {
      blocked = null;
    }
  }

  const tokenBlock = (id: string, note: string) =>
    tokenPlain
      ? `<div class="token" id="${id}">${esc(tokenPlain)}</div><p class="sub" style="margin:8px 0 0">${note}</p>`
      : tokenLegacy
        ? `<div class="token" style="color:var(--muted)">旧令牌只存了摘要，无法显示。点「轮转令牌」换新的。</div>`
        : `<div class="empty" style="padding:8px 0">还没有令牌，点「轮转令牌」生成。</div>`;

  const body = `<h1>${esc(bridge.name)}</h1>
<p class="sub">
<span class="mono">${esc(bridge.slug)}</span>
${bridge.status === "active" ? `<span class="pill ok">运行中</span>` : `<span class="pill mute">已暂停</span>`}
${bridge.bot_username ? `<span class="pill mute">@${esc(bridge.bot_username)}</span>` : ""}
</p>
${
  !bridge.allowed_user_ids
    ? `<div class="card" style="border-color:#bfd3ff;background:var(--accent-weak)">
<h2>还没设置允许名单</h2>
<p class="sub" style="margin:0">名单为空谁都不收。在下面填你的 Telegram 用户 ID；
先给机器人发一条，这里会显示被拦下的 ID。</p>
</div>`
    : ""
}
${
  blocked
    ? `<div class="card" style="border-color:#f0d48a;background:#fffcf2">
<h2>刚拦下一条消息</h2>
<p class="sub" style="margin:0 0 6px">${esc(ts(blocked.at))} 收到${esc(blocked.name || "未知用户")}${
        blocked.username ? `（@${esc(blocked.username)}）` : ""
      }的消息${blocked.user_id ? `（ID <code>${blocked.user_id}</code>）` : ""}不在允许名单，已丢弃。</p>
<p class="sub" style="margin:0">${
        bridge.allowed_user_ids
          ? `当前只允许 <code>${esc(bridge.allowed_user_ids)}</code>，是你就把 ID 加进去。`
          : "把这个 ID 填进下面的允许列表即可。"
      }</p>
</div>`
    : ""
}
<div class="card" style="border-color:#bfd3ff">
<h2>${justCreated ? "桥已创建，接下来交给 Muse" : "接入 Muse"}</h2>
<p class="sub" style="margin:0 0 4px">提示词和令牌分开复制，令牌不要转发。</p>
<div class="copyhead first">
<p class="lbl">① 接入提示词（发给 Muse）</p>
<button type="button" class="btn copybtn" data-copy="prompt">复制提示词</button>
</div>
<details class="fold">
<summary>提示词全文<span class="fold-act"></span></summary>
<textarea class="copybox" id="prompt" readonly spellcheck="false">${esc(onboardPrompt(base, bridge.slug))}</textarea>
</details>
<div class="copyhead">
<p class="lbl">② 桥令牌${tokenLegacy ? ` <span class="pill mute">旧令牌无法显示</span>` : ""}</p>
<div class="row" style="gap:8px">
${tokenPlain ? `<button type="button" class="btn copybtn" data-copy="token">复制令牌</button>` : ""}
<form method="post" action="/bridges/${bridge.id}/tokens/rotate" style="margin:0">${csrfField(csrf)}<button class="btn copybtn">轮转令牌</button></form>
</div>
</div>
${tokenBlock("token", "怀疑泄露就轮转：旧令牌立即作废。")}
</div>

<div class="card" style="border-color:#bfd3ff">
<h2>接入 MCP</h2>
<p class="sub" style="margin:0 0 4px">外部 AI 连 <code>${esc(base)}/mcp</code> 给 Muse 发消息，回复不经 Telegram。</p>
<div class="copyhead first">
<p class="lbl">① MCP 接入提示词（发给要接入的 AI / 工具）</p>
<button type="button" class="btn copybtn" data-copy="mcp-prompt">复制提示词</button>
</div>
<details class="fold">
<summary>提示词全文<span class="fold-act"></span></summary>
<textarea class="copybox" id="mcp-prompt" readonly spellcheck="false">${esc(mcpPrompt(base, bridge.slug))}</textarea>
</details>
<div class="copyhead">
<p class="lbl">② MCP 令牌（与桥令牌同一枚）${tokenLegacy ? ` <span class="pill mute">旧令牌无法显示</span>` : ""}</p>
${tokenPlain ? `<button type="button" class="btn copybtn" data-copy="mcp-token">复制令牌</button>` : ""}
</div>
${tokenBlock("mcp-token", "<code>Authorization: Bearer &lt;令牌&gt;</code>，与桥令牌同一枚。")}
</div>

${
  dead.length
    ? `<div class="card"><h2>死信</h2>${deadTable(dead, csrf, false)}</div>`
    : ""
}

<div class="card">
<h2>设置</h2>
<form method="post" action="/bridges/${bridge.id}/settings">${csrfField(csrf)}
<label>名字</label>
<input type="text" name="name" value="${esc(bridge.name)}" required>
<label>允许的 Telegram 用户 ID</label>
<input type="text" name="allowed_user_ids" value="${esc(bridge.allowed_user_ids || "")}" inputmode="numeric">
<p class="sub" style="margin:6px 0 0">只收这些 ID，逗号分隔，留空谁都不收。查 ID 私聊 <a href="https://t.me/userinfobot" target="_blank" rel="noopener">@userinfobot</a>。保存时重注册 webhook。</p>
<div class="row" style="margin-top:16px"><button class="btn primary">保存</button></div>
</form>
<div class="row danger-zone">
<form method="post" action="/bridges/${bridge.id}/${bridge.status === "active" ? "pause" : "resume"}" style="margin:0">${csrfField(csrf)}
${
  bridge.status === "active"
    ? `<button class="btn">暂停</button>`
    : `<button class="btn primary">恢复运行</button>`
}
</form>
<a class="btn danger" href="/bridges/${bridge.id}/delete">删除</a>
<span class="sub" style="margin:0">删除连同会话、消息、令牌一起清掉，不可恢复。</span>
</div>
</div>`;
  return page(
    { title: bridge.name, active: "", csrf, flash: readFlash(req), cookies },
    body,
  );
}

// ---------- 桥操作 ----------

async function bridgeSettings(env: Env, bridge: BridgeRow, form: FormData): Promise<Response> {
  const name = String(form.get("name") ?? "").trim();
  const allowed = parseAllowedUserIDs(String(form.get("allowed_user_ids") ?? ""));
  if ("error" in allowed) return flashRedirect(`/bridges/${bridge.id}`, "err", allowed.error);
  if (!name) return flashRedirect(`/bridges/${bridge.id}`, "err", "名字不能为空");
  await env.DB.prepare(
    "UPDATE bridges SET name=?, allowed_user_ids=?, mode='webhook', updated_at=? WHERE id=?",
  )
    .bind(name, allowed.value, nowSec(), bridge.id)
    .run();
  // 保存时顺手重注册 webhook，域名变更或注册失败后靠这里修复。
  try {
    const botToken = await decryptSecret(env, bridge.bot_token_enc);
    await registerWebhook(env, botToken, bridge.slug, bridge.webhook_secret);
  } catch (e) {
    return flashRedirect(
      `/bridges/${bridge.id}`,
      "err",
      `已保存，但 webhook 注册失败：${e instanceof Error ? e.message : e}`,
    );
  }
  if (!allowed.value) {
    return flashRedirect(`/bridges/${bridge.id}`, "ok", "已清空允许列表：现在谁的消息都不会被接收");
  }
  return flashRedirect(`/bridges/${bridge.id}`, "ok", "已保存");
}

async function setBridgeStatus(env: Env, bridge: BridgeRow, status: string): Promise<Response> {
  await env.DB.prepare("UPDATE bridges SET status=?, updated_at=? WHERE id=?")
    .bind(status, nowSec(), bridge.id)
    .run();
  return redirect(`/bridges/${bridge.id}`);
}

// 轮转令牌：先发新的、再废旧的，中间不留零令牌瞬间。
async function rotateToken(env: Env, bridge: BridgeRow): Promise<Response> {
  const newId = await issueToken(env, bridge.id, "轮转");
  const res = await env.DB.prepare(
    "UPDATE bridge_tokens SET revoked_at=? WHERE bridge_id=? AND id<>? AND revoked_at IS NULL",
  )
    .bind(nowSec(), bridge.id, newId)
    .run();
  const revoked = res.meta.changes;
  return flashRedirect(
    `/bridges/${bridge.id}`,
    "ok",
    revoked > 0
      ? `已轮转：新令牌生效，${revoked} 枚旧令牌作废。把新令牌发给 Muse。`
      : "已签发令牌。点「复制令牌」把它发给 Muse。",
  );
}

function deleteConfirmPage(req: Request, bridge: BridgeRow): Response {
  const { csrf, cookies } = ensureCSRF(req);
  const body = `<h1>删除桥</h1>
<div class="card" style="border-color:#f3c7c7">
<h2 style="color:var(--err)">确认删除</h2>
<p>即将删除 <strong>${esc(bridge.name)}</strong>（<code>${esc(bridge.slug)}</code>）。</p>
<p class="sub">会话、消息、令牌一并删除，<strong>不可恢复</strong>。只想停用就返回点「暂停」。</p>
<form method="post" action="/bridges/${bridge.id}/delete">${csrfField(csrf)}
<button class="btn danger">确认删除</button>
<a class="btn" href="/bridges/${bridge.id}">取消</a>
</form>
</div>`;
  return page({ title: "删除桥", active: "", csrf, flash: readFlash(req), cookies }, body);
}

async function deleteBridge(env: Env, bridge: BridgeRow): Promise<Response> {
  // D1 外键级联不一定开启，手动按依赖顺序删干净。
  await env.DB.batch([
    env.DB.prepare("DELETE FROM jobs WHERE bridge_id=?").bind(bridge.id),
    env.DB.prepare("DELETE FROM messages WHERE bridge_id=?").bind(bridge.id),
    env.DB.prepare("DELETE FROM conversations WHERE bridge_id=?").bind(bridge.id),
    env.DB.prepare("DELETE FROM bridge_tokens WHERE bridge_id=?").bind(bridge.id),
    env.DB.prepare("DELETE FROM media_uploads WHERE bridge_id=?").bind(bridge.id),
    env.DB.prepare("DELETE FROM settings WHERE key=?").bind(`blocked:${bridge.id}`),
    env.DB.prepare("DELETE FROM bridges WHERE id=?").bind(bridge.id),
  ]);
  return flashRedirect("/", "ok", `已删除桥「${bridge.name}」`);
}

async function replayJob(env: Env, req: Request, jobId: number): Promise<Response> {
  const job = await env.DB.prepare("SELECT bridge_id FROM jobs WHERE id=?")
    .bind(jobId)
    .first<{ bridge_id: number }>();
  if (!job) return new Response("任务不存在", { status: 404 });
  const res = await env.DB.prepare(
    `UPDATE jobs SET status='pending', attempts=0, next_retry_at=0, last_error=NULL,
            lease_id=NULL, claimed_at=NULL, updated_at=? WHERE id=? AND status='dead'`,
  )
    .bind(nowSec(), jobId)
    .run();
  if (!res.meta.changes) {
    return flashRedirect(`/bridges/${job.bridge_id}`, "err", "重放失败：任务不在死信状态");
  }
  void req;
  return redirect(`/bridges/${job.bridge_id}`);
}

// ---------- 会话记录 ----------

interface MessageListRow {
  id: number;
  direction: string;
  source: string;
  sender_name: string | null;
  sender_username: string | null;
  text: string;
  content_kind: string;
  content_hint: string | null;
  media_json: string | null;
  created_at: number;
  job_status: string | null;
}

async function conversationPage(env: Env, req: Request, url: URL, convId: number): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const conv = await env.DB.prepare("SELECT * FROM conversations WHERE id=?")
    .bind(convId)
    .first<ConversationRow>();
  if (!conv) return new Response("会话不存在", { status: 404 });
  const bridge = await getBridgeById(env, conv.bridge_id);
  if (!bridge) return new Response("桥不存在", { status: 404 });
  const before = parseInt(url.searchParams.get("before") || "0", 10) || 0;
  const { results } = await env.DB.prepare(
    `SELECT m.id, m.direction, m.source, m.sender_name, m.sender_username, m.text,
            m.content_kind, m.content_hint, m.media_json, m.created_at,
            j.status AS job_status
       FROM messages m LEFT JOIN jobs j ON j.message_id=m.id
      WHERE m.conversation_id=? AND (?=0 OR m.id<?)
      ORDER BY m.id DESC LIMIT 80`,
  )
    .bind(convId, before, before)
    .all<MessageListRow>();
  const rows = [...results].reverse(); // 查出来新到旧，反转成时间顺序
  const prevId = rows.length ? rows[0].id : 0;
  const bubbles = rows
    .map((m) => {
      const who =
        m.direction === "out"
          ? m.source === "mcp"
            ? "Muse · MCP"
            : "Muse · 机器人"
          : `${esc(m.sender_name || "用户")}${m.sender_username ? ` @${esc(m.sender_username)}` : ""}`;
      const bodyText = m.text
        ? esc(m.text)
        : `<span style="color:var(--muted)">${esc(m.content_hint || `[${m.content_kind}]`)}</span>`;
      return `<div class="bubble ${m.direction === "out" ? "out" : ""}">
<div class="meta">${who} · ${esc(ts(m.created_at))}${
        m.job_status ? ` · <span class="pill mute">${esc(m.job_status)}</span>` : ""
      }${m.direction === "in" && m.job_status ? ` <span class="pill mute">#${m.id}</span>` : ""}</div>
<div class="body">${bodyText}</div>
${m.media_json ? `<div style="margin-top:6px"><a href="/admin-media/${m.id}" target="_blank" rel="noopener">查看/下载媒体（${esc(m.content_kind)}）</a></div>` : ""}
</div>`;
    })
    .join("");
  const title = conv.title || String(conv.chat_id);
  const body = `<h1>${esc(title)}</h1>
<p class="sub">${esc(bridge.name)} · <span class="mono">${esc(conv.chat_type)}</span>
· chat_id <span class="mono">${conv.chat_id}</span>
· <a href="/export/download?bridge_id=0&conversation_id=${conv.id}&format=csv">导出这段对话</a>
${prevId ? `· <a href="/conversations/${conv.id}?before=${prevId}">更早</a>` : ""}
</p>
<div class="card">
${rows.length ? `<div class="chat">${bubbles}</div>` : `<div class="empty">这段对话还没有消息。</div>`}
</div>
${before ? `<p><a href="/conversations/${conv.id}">回到最新</a></p>` : ""}`;
  return page({ title, active: "conversations", csrf, flash: readFlash(req), cookies }, body);
}


// 平台显示名：会话列表按平台命名，接入新平台时在这里加。
function platformName(platform: string): string {
  const names: Record<string, string> = {
    telegram: "Telegram",
    mcp: "MCP",
    wechat: "微信",
    qq: "QQ",
    feishu: "飞书",
  };
  return names[platform] || platform;
}

// ---------- 会话列表 ----------

interface ConvListRow extends ConversationRow {
  message_count: number;
  pending_count: number;
}

async function conversationsPage(env: Env, req: Request): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const { results: bridges } = await env.DB.prepare(
    "SELECT id, name FROM bridges ORDER BY id",
  ).all<{ id: number; name: string }>();
  const { results: convs } = await env.DB.prepare(
    `SELECT c.*,
       (SELECT COUNT(*) FROM messages m WHERE m.conversation_id=c.id) AS message_count,
       (SELECT COUNT(*) FROM jobs j JOIN messages m ON m.id=j.message_id
         WHERE m.conversation_id=c.id AND j.status IN ('pending','processing')) AS pending_count
       FROM conversations c ORDER BY c.last_message_at DESC LIMIT 500`,
  ).all<ConvListRow>();
  const byBridge = new Map<number, ConvListRow[]>();
  for (const c of convs) {
    const arr = byBridge.get(c.bridge_id) || [];
    arr.push(c);
    byBridge.set(c.bridge_id, arr);
  }
  const rows = bridges
    .map((b) => {
      const list = byBridge.get(b.id) || [];
      const links = list.length
        ? list
            .map(
              (c) =>
                `<a href="/conversations/${c.id}">${esc(platformName(c.platform || "telegram"))}</a>${c.pending_count ? ` <span class="pill warn">待处理 ${c.pending_count}</span>` : ""} <span style="color:var(--muted);font-size:12px">${c.message_count} 条</span>`,
            )
            .join('<span style="color:var(--muted)"> · </span>')
        : `<span style="color:var(--muted)">暂无会话</span>`;
      return `<li><div class="grow"><a href="/bridges/${b.id}"><strong>${esc(b.name)}</strong></a><span style="color:var(--muted)">：</span>${links}</div></li>`;
    })
    .join("");
  const body = `<h1>会话</h1>
<div class="card">
${bridges.length ? `<ul class="list">${rows}</ul>` : `<div class="empty">还没有桥。点顶部「搭桥」开一座。</div>`}
</div>`;
  return page(
    { title: "会话", active: "conversations", csrf, flash: readFlash(req), cookies },
    body,
  );
}

// ---------- 导出 ----------

async function exportPage(env: Env, req: Request): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const { results: bridges } = await env.DB.prepare(
    "SELECT * FROM bridges ORDER BY id",
  ).all<BridgeRow>();
  const body = `<h1>导出聊天记录</h1>
<p class="sub">按桥、会话、时间导出 CSV / JSON。</p>
<form class="card" method="get" action="/export/download">
<label>桥</label>
<select name="bridge_id">
<option value="0">全部桥</option>
${bridges.map((b) => `<option value="${b.id}">${esc(b.name)}（${esc(b.slug)}）</option>`).join("")}
</select>
<label>会话 ID（可选，填了只导出这一段）</label>
<input type="text" name="conversation_id" placeholder="留空表示该桥的全部会话">
<div class="split" style="margin-top:4px">
<div><label>开始时间（可选）</label><input type="text" name="from" placeholder="2026-11-01 或 2026-11-01 08:00"></div>
<div><label>结束时间（可选）</label><input type="text" name="to" placeholder="2026-11-30 23:59"></div>
</div>
<div class="row" style="margin-top:20px">
<button class="btn primary" name="format" value="csv">下载 CSV</button>
<button class="btn" name="format" value="json">下载 JSON</button>
</div>
</form>`;
  return page({ title: "导出", active: "settings", csrf, flash: readFlash(req), cookies }, body);
}

// parseExportTime 解析导出时间范围（上海时区）；纯日期的结束时间含当天。
function parseExportTime(v: string, endOfDay: boolean): number {
  v = v.trim();
  if (!v) return 0;
  const m = v.match(/^(\d{4}-\d{2}-\d{2})(?:[ T](\d{2}:\d{2}(?::\d{2})?))?$/);
  if (!m) return 0;
  const time = m[2] ? (m[2].length === 5 ? `${m[2]}:00` : m[2]) : endOfDay ? "23:59:59" : "00:00:00";
  const t = Date.parse(`${m[1]}T${time}+08:00`);
  return Number.isNaN(t) ? 0 : Math.floor(t / 1000);
}

interface ExportRow {
  created_at: number;
  direction: string;
  bridge_name: string;
  chat_id: number;
  chat_type: string;
  chat_title: string | null;
  sender_name: string | null;
  sender_username: string | null;
  text: string;
  content_kind: string;
  tg_message_id: number | null;
}

function csvCell(v: string): string {
  return /[",\n\r]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v;
}

async function exportDownload(env: Env, url: URL): Promise<Response> {
  const q = url.searchParams;
  const bridgeId = parseInt(q.get("bridge_id") || "0", 10) || 0;
  const convId = parseInt(q.get("conversation_id") || "0", 10) || 0;
  const from = parseExportTime(q.get("from") || "", false);
  const to = parseExportTime(q.get("to") || "", true);
  const { results } = await env.DB.prepare(
    `SELECT m.created_at, m.direction, b.name AS bridge_name, c.chat_id, c.chat_type,
            c.title AS chat_title, m.sender_name, m.sender_username, m.text,
            m.content_kind, m.tg_message_id
       FROM messages m
       JOIN bridges b ON b.id=m.bridge_id
       JOIN conversations c ON c.id=m.conversation_id
      WHERE (?=0 OR m.bridge_id=?) AND (?=0 OR m.conversation_id=?)
        AND (?=0 OR m.created_at>=?) AND (?=0 OR m.created_at<=?)
      ORDER BY m.created_at, m.id LIMIT 100000`,
  )
    .bind(bridgeId, bridgeId, convId, convId, from, from, to, to)
    .all<ExportRow>();
  const stamp = new Intl.DateTimeFormat("en-CA", {
    timeZone: "Asia/Shanghai",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })
    .format(new Date())
    .replace(/[^0-9]/g, "")
    .slice(0, 12);
  const name = `muse-bridge-${stamp.slice(0, 8)}-${stamp.slice(8)}`;
  if (q.get("format") === "json") {
    const out = results.map((it) => ({
      time: ts(it.created_at),
      direction: it.direction,
      bridge: it.bridge_name,
      chat_id: it.chat_id,
      chat_type: it.chat_type,
      chat_title: it.chat_title || "",
      sender: it.sender_name || "",
      username: it.sender_username || "",
      text: it.text,
      kind: it.content_kind,
      tg_message_id: it.tg_message_id || 0,
    }));
    return new Response(JSON.stringify(out, null, 2), {
      headers: {
        "Content-Type": "application/json; charset=utf-8",
        "Content-Disposition": `attachment; filename="${name}.json"`,
      },
    });
  }
  const lines = [
    "时间,方向,桥,chat_id,类型,会话标题,发送者,用户名,内容,消息类型,TG消息ID",
    ...results.map((it) =>
      [
        ts(it.created_at),
        it.direction === "out" ? "发出" : "收到",
        it.bridge_name,
        String(it.chat_id),
        it.chat_type,
        it.chat_title || "",
        it.sender_name || "",
        it.sender_username || "",
        it.text,
        it.content_kind,
        String(it.tg_message_id || 0),
      ]
        .map(csvCell)
        .join(","),
    ),
  ];
  return new Response("\uFEFF" + lines.join("\r\n") + "\r\n", {
    headers: {
      "Content-Type": "text/csv; charset=utf-8",
      "Content-Disposition": `attachment; filename="${name}.csv"`,
    },
  });
}

// ---------- 存档（R2 归档） ----------

interface ArchiveRow {
  day: string;
  records: number;
  bytes: number;
  archived_at: number;
  uploaded_at: number;
  upload_error: string;
  purged_at: number;
}

async function backupPage(env: Env, req: Request): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const { results } = await env.DB.prepare(
    "SELECT * FROM archive_state ORDER BY day DESC LIMIT 90",
  ).all<ArchiveRow>();
  const retention = (await getSetting(env, "archive.retention_days")) || "90";
  const rows = results
    .map(
      (a) => `<tr>
<td class="mono">${esc(a.day)}</td>
<td>${a.records}</td>
<td>${a.bytes}</td>
<td>${a.archived_at ? esc(ts(a.archived_at)) : "—"}</td>
<td>${a.uploaded_at ? `<span class="pill ok">已存 R2</span>` : `<span class="pill mute">未归档</span>`}</td>
<td>${a.purged_at ? esc(ts(a.purged_at)) : "—"}</td>
<td style="color:var(--err)">${esc(truncate(a.upload_error || "", 80))}</td>
</tr>`,
    )
    .join("");
  const body = `<h1>存档</h1>
<p class="sub">每天自动归档到 R2，超期记录从 D1 清理。</p>
<div class="card">
<div class="row" style="justify-content:space-between;margin-bottom:12px">
<h2 style="margin:0">归档状态</h2>
<form method="post" action="/backup/run" style="margin:0">${csrfField(csrf)}<button class="btn primary">立即归档</button></form>
</div>
${
  results.length
    ? `<div class="tw"><table>
<thead><tr><th>日期</th><th>记录数</th><th>字节</th><th>归档时间</th><th>状态</th><th>清理时间</th><th>错误</th></tr></thead>
<tbody>${rows}</tbody></table></div>`
    : `<div class="empty">还没有归档记录。</div>`
}
</div>
<form class="card" method="post" action="/backup/settings">${csrfField(csrf)}
<h2>归档设置</h2>
<label>本地记录保留天数</label>
<input type="text" name="retention_days" value="${esc(retention)}" inputmode="numeric">
<p class="sub" style="margin:6px 0 0">超期的记录从 D1 清理，R2 归档保留。</p>
<div class="row" style="margin-top:16px"><button class="btn primary">保存</button></div>
</form>`;
  return page({ title: "存档", active: "settings", csrf, flash: readFlash(req), cookies }, body);
}

async function backupRun(env: Env): Promise<Response> {
  try {
    const done = await runArchive(env);
    const total = done.reduce((n, d) => n + d.records, 0);
    return flashRedirect(
      "/backup",
      "ok",
      done.length ? `归档完成：${done.length} 天，共 ${total} 条记录` : "没有需要归档的日期",
    );
  } catch (e) {
    return flashRedirect("/backup", "err", `归档失败：${e instanceof Error ? e.message : e}`);
  }
}

async function backupSettings(env: Env, form: FormData): Promise<Response> {
  const days = parseInt(String(form.get("retention_days") ?? ""), 10);
  if (!Number.isFinite(days) || days < 1 || days > 3650) {
    return flashRedirect("/backup", "err", "保留天数要是 1–3650 的整数");
  }
  await setSetting(env, "archive.retention_days", String(days));
  return flashRedirect("/backup", "ok", "已保存");
}

// ---------- 设置（账号 + 退出） ----------

async function accountPage(env: Env, req: Request): Promise<Response> {
  const { csrf, cookies } = ensureCSRF(req);
  const admin = await currentAdmin(env);
  if (!admin) return new Response("账号不存在", { status: 500 });
  const body = `<h1>设置</h1>
<h2>账号</h2>
<form class="card" method="post" action="/account/password">${csrfField(csrf)}
<label>用户名</label>
<input type="text" name="username" value="${esc(admin.username)}" required autocomplete="username">
<label>当前密码</label>
<input type="password" name="current_password" required autocomplete="current-password">
<label>新密码（留空表示不改）</label>
<input type="password" name="password" autocomplete="new-password">
<label>再输一次新密码</label>
<input type="password" name="password2" autocomplete="new-password">
<p class="sub" style="margin:6px 0 0">至少 8 位，改完所有登录失效。</p>
<div class="row" style="margin-top:18px"><button class="btn primary">保存</button></div>
</form>
<div class="card">
<h2>记录</h2>
<div class="row" style="gap:10px">
<a class="btn" href="/export">导出</a>
<a class="btn" href="/backup">存档</a>
</div>
</div>
<div class="card">
<h2>退出</h2>
<form method="post" action="/logout" style="margin:0">${csrfField(csrf)}<button class="btn">退出登录</button></form>
</div>`;
  return page({ title: "设置", active: "settings", csrf, flash: readFlash(req), cookies }, body);
}

function validateAdminUsername(name: string): string | null {
  if (!name) return "用户名不能为空";
  const n = [...name].length;
  if (n < 2 || n > 32) return "用户名长度要在 2–32 个字符之间";
  if (/[\s/\\]/.test(name)) return "用户名里不能有空格或斜杠";
  return null;
}

async function accountSave(env: Env, form: FormData): Promise<Response> {
  const admin = await currentAdmin(env);
  if (!admin) return new Response("账号不存在", { status: 500 });
  const current = String(form.get("current_password") ?? "");
  if (!(await verifyPassword(current, admin.password_hash))) {
    return flashRedirect("/settings", "err", "当前密码不对，没有做任何修改");
  }
  const username = String(form.get("username") ?? "").trim();
  const nameErr = validateAdminUsername(username);
  if (nameErr) return flashRedirect("/settings", "err", nameErr);
  const newPass = String(form.get("password") ?? "");
  if (newPass) {
    if (newPass.length < 8) return flashRedirect("/settings", "err", "新密码至少 8 位");
    if (newPass !== String(form.get("password2") ?? "")) {
      return flashRedirect("/settings", "err", "两次输入的新密码不一致");
    }
  }
  const hash = newPass ? await hashPassword(newPass) : admin.password_hash;
  try {
    await env.DB.prepare("UPDATE admins SET username=?, password_hash=? WHERE id=?")
      .bind(username, hash, admin.id)
      .run();
  } catch (e) {
    if (String(e).includes("UNIQUE")) {
      return flashRedirect("/settings", "err", "这个用户名已经被占用了");
    }
    return flashRedirect("/settings", "err", `保存失败：${e instanceof Error ? e.message : e}`);
  }
  if (newPass) {
    // 密码变了，所有旧 cookie 一律作废，包括当前这个。
    await env.DB.prepare("DELETE FROM sessions").run();
    return redirect("/login", [
      cookieHeader(SESSION_COOKIE, "", 0),
      cookieHeader(CSRF_COOKIE, "", 0),
      flashCookie("ok", "密码已更新，请用新密码登录"),
    ]);
  }
  return flashRedirect("/settings", "ok", "已保存");
}

// ---------- 路由 ----------

// handleAdmin 处理后台全部路由；匹配不到返回 null 交给其他模块。
export async function handleAdmin(env: Env, req: Request, url: URL): Promise<Response | null> {
  const path = url.pathname;
  const method = req.method;

  // 未登录可达：登录 / 初始化 / 退出
  if (path === "/login") {
    if (method === "GET") {
      if ((await countAdmins(env)) === 0) return redirect("/setup");
      return loginPage();
    }
    if (method === "POST") return handleLoginPost(env, await req.formData());
    return null;
  }
  if (path === "/setup") {
    if (method === "GET") {
      if ((await countAdmins(env)) > 0) return redirect("/login");
      return setupPage();
    }
    if (method === "POST") return handleSetupPost(env, await req.formData());
    return null;
  }
  if (path === "/logout" && method === "POST") {
    return handleLogout(env, req, await req.formData());
  }

  // 以下都要登录。先判断是不是后台路径，不是就交回给其他模块。
  const bridgeMatch = path.match(/^\/bridges\/(\d+)(\/(settings|pause|resume|delete|tokens\/rotate))?$/);
  const convMatch = path.match(/^\/conversations\/(\d+)$/);
  const replayMatch = path.match(/^\/jobs\/(\d+)\/replay$/);
  const known =
    path === "/" ||
    path === "/bridges/new" ||
    path === "/bridges" ||
    path === "/conversations" ||
    path === "/settings" ||
    path === "/export" ||
    path === "/export/download" ||
    path === "/backup" ||
    path === "/backup/run" ||
    path === "/backup/settings" ||
    path === "/account" ||
    path === "/account/password" ||
    bridgeMatch !== null ||
    convMatch !== null ||
    replayMatch !== null;
  if (!known) return null;

  if (!(await sessionValid(env, req))) return redirect("/login");

  // POST 统一先解析表单并校验 CSRF，再分发。
  let form: FormData | null = null;
  if (method === "POST") {
    form = await req.formData();
    if (!validCSRF(req, form)) {
      return new Response("CSRF token 校验失败，请刷新页面后重试", { status: 403 });
    }
  }

  if (path === "/" && method === "GET") return dashboardPage(env, req);
  if (path === "/bridges/new" && method === "GET") return newBridgePage(req);
  if (path === "/bridges" && method === "POST") return createBridge(env, req, form!);
  if (path === "/export" && method === "GET") return exportPage(env, req);
  if (path === "/export/download" && method === "GET") return exportDownload(env, url);
  if (path === "/backup" && method === "GET") return backupPage(env, req);
  if (path === "/backup/run" && method === "POST") return backupRun(env);
  if (path === "/backup/settings" && method === "POST") return backupSettings(env, form!);
  if (path === "/conversations" && method === "GET") return conversationsPage(env, req);
  if (path === "/settings" && method === "GET") return accountPage(env, req);
  if (path === "/account" && method === "GET") return redirect("/settings");
  if (path === "/account/password" && method === "POST") return accountSave(env, form!);
  if (convMatch && method === "GET") {
    return conversationPage(env, req, url, parseInt(convMatch[1], 10));
  }
  if (replayMatch && method === "POST") {
    return replayJob(env, req, parseInt(replayMatch[1], 10));
  }
  if (bridgeMatch) {
    const bridge = await getBridgeById(env, parseInt(bridgeMatch[1], 10));
    if (!bridge) return new Response("桥不存在", { status: 404 });
    const action = bridgeMatch[3] || "";
    if (!action && method === "GET") {
      return bridgeDetailPage(env, req, bridge, url.searchParams.get("created") === "1");
    }
    if (action === "settings" && method === "POST") return bridgeSettings(env, bridge, form!);
    if (action === "pause" && method === "POST") return setBridgeStatus(env, bridge, "paused");
    if (action === "resume" && method === "POST") return setBridgeStatus(env, bridge, "active");
    if (action === "tokens/rotate" && method === "POST") return rotateToken(env, bridge);
    if (action === "delete" && method === "GET") return deleteConfirmPage(req, bridge);
    if (action === "delete" && method === "POST") return deleteBridge(env, bridge);
  }
  return null;
}
