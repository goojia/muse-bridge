// Package server 暴露两组接口：
//
//   - 公网：Telegram webhook 和 Muse 接入 API，只做协议转换；
//   - 后台：单管理员登录后的管理界面，就在域名根路径上，
//     同时保留 127.0.0.1 的独立监听作为兜底入口。
//
// 两组接口共用同一个端口，路径不重叠：API 用 /poll、/reply 这类动词，
// 后台页面用 /bridges、/export 这类名词，根路径 {$} 精确匹配给总览。
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"muse-bridge/internal/backup"
	"muse-bridge/internal/config"
	"muse-bridge/internal/domain"
	"muse-bridge/internal/secret"
	"muse-bridge/internal/store"
	"muse-bridge/internal/upgrade"
)

// Server 持有依赖并构造路由。
type Server struct {
	cfg *config.Config
	svc *domain.Service
	st  *store.Store
	// up 为 nil 表示在线升级被禁用（BRIDGE_UPGRADE_DISABLED=1）。
	up *upgrade.Service
	// bk 为 nil 表示在线备份被禁用（BRIDGE_BACKUP_DISABLED=1）。
	bk *backup.Service
}

// New 构造 Server。
func New(cfg *config.Config, svc *domain.Service, st *store.Store) *Server {
	if svc.MediaDir == "" {
		svc.MediaDir = cfg.MediaDir()
	}
	return &Server{cfg: cfg, svc: svc, st: st}
}

// SetUpgrader 挂上在线升级服务。传 nil 表示该实例不支持在线升级。
func (s *Server) SetUpgrader(up *upgrade.Service) { s.up = up }

// Upgrader 返回升级服务，nil 表示该实例不支持在线升级。
func (s *Server) Upgrader() *upgrade.Service { return s.up }

// SetBackup 挂上归档与备份服务。传 nil 表示该实例不提供在线备份。
func (s *Server) SetBackup(bk *backup.Service) { s.bk = bk }

// Backuper 返回备份服务，nil 表示该实例不支持在线备份。
func (s *Server) Backuper() *backup.Service { return s.bk }

type ctxKey string

const (
	ctxBridge  ctxKey = "bridge"
	ctxTokenID ctxKey = "token_id"
)

func bridgeFrom(ctx context.Context) *store.Bridge {
	b, _ := ctx.Value(ctxBridge).(*store.Bridge)
	return b
}

func tokenIDFrom(ctx context.Context) int64 {
	v, _ := ctx.Value(ctxTokenID).(int64)
	return v
}

// writeJSON 输出 JSON，禁用缓存。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

// readJSON 限制体积解析请求体。桥收到的 JSON 都很小，64KB 足够。
func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}

// bearer 取出 Authorization: Bearer 后的令牌。
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// withBridge 校验桥令牌，把桥放进 context。
//
// 令牌只存摘要，这里做的是哈希反查；令牌无效一律 401，
// 不区分"没这个令牌"和"桥被暂停"，避免探测。
func (s *Server) withBridge(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if token == "" {
			writeErr(w, http.StatusUnauthorized, "缺少 Bearer 令牌")
			return
		}
		b, tokenID, err := s.st.ResolveToken(r.Context(), hashToken(token))
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "令牌无效或已吊销")
			return
		}
		if b.Status != "active" {
			writeErr(w, http.StatusForbidden, "该桥已暂停")
			return
		}
		s.st.TouchToken(r.Context(), tokenID, s.svc.Now())
		ctx := context.WithValue(r.Context(), ctxBridge, b)
		ctx = context.WithValue(ctx, ctxTokenID, tokenID)
		next(w, r.WithContext(ctx))
	}
}

const csrfCookie = "mb_csrf"

// withAdmin 校验后台会话；POST 还要校验 CSRF token。
//
// 只靠 SameSite=Lax 不够：同站子域、以及 Lax 对新建 cookie 的两分钟窗口
// 都能让跨站表单带上会话 cookie。token 采用双提交：登录时下发 mb_csrf
// cookie，后台每个 POST 表单带一个同值的隐藏字段，跨站页面读不到 cookie
// 就拼不出这个字段。脚本调用可用 X-CSRF-Token 头代替表单字段。
func (s *Server) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if !s.st.SessionValid(r.Context(), hashToken(c.Value), s.svc.Now()) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !validCSRF(r) {
			http.Error(w, "CSRF token 校验失败，请刷新页面后重试", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// validCSRF 比对 mb_csrf cookie 与表单字段 / 请求头里的 token。
func validCSRF(r *http.Request) bool {
	c, err := r.Cookie(csrfCookie)
	if err != nil || c.Value == "" {
		return false
	}
	got := r.Header.Get("X-CSRF-Token")
	if got == "" {
		// ParseForm 后 handler 再 ParseForm 是安全的，结果会被缓存复用。
		_ = r.ParseForm()
		got = r.PostFormValue("csrf_token")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(c.Value)) == 1
}

// issueCSRF 下发一枚新的 CSRF token cookie 并返回其值。
func issueCSRF(w http.ResponseWriter, r *http.Request) string {
	token := secret.RandomHex(32)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return token
}

// isNotFound 判断是否为"记录不存在"。
func isNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// hashToken 与 secret.HashToken 等价，单独包一层避免 handlers 到处引入 secret。
func hashToken(token string) string { return secret.HashToken(token) }
