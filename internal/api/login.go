package api

import (
	"container/list"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// maxLoginBody 限制登录表单体大小，防止异常请求占用内存。
const maxLoginBody = 64 << 10

// 登录失败节流参数：同一来源 IP 在 loginFailWindow 内累计失败达
// loginFailBurst 次后进入封禁窗口（loginThrottle 返回值 > 0），后续失败
// 请求直接以 429 拒绝，不再 sleep 占住连接。32 hex token 暴破本不现实，
// 节流主要挡日志刷屏、凭据喷洒与并发连接占用（安全测试 F5）。
const (
	loginFailBurst  = 5
	loginFailWindow = 5 * time.Minute
	loginFailDelay  = 2 * time.Second // 保留作封禁判据，不再用于 sleep
	loginFailMaxLen = 4096            // 追踪表上限，防内存被大量伪造源 IP 撑大
	loginGCInterval = 30 * time.Second
)

type loginFailState struct {
	elem  *list.Element
	count int
	last  time.Time
}

var (
	loginFailMu sync.Mutex
	loginFails  = map[string]*loginFailState{}
	loginLastGC time.Time
	loginOrder  sourceOrder
)

// loginClientKey 取来源标识。刻意只用 RemoteAddr 的 IP 部分，不信任
// X-Forwarded-For（可伪造，会让攻击者绕过节流并污染表）。
func loginClientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// loginThrottle 返回该来源是否处于失败封禁窗口。返回值 > 0 表示后续失败请求
// 应直接以 429 拒绝；旧实现把它当作 sleep 时长（占住连接），现已改为立即拒绝。
func loginThrottle(key string, now time.Time) time.Duration {
	loginFailMu.Lock()
	defer loginFailMu.Unlock()
	gcLoginFailsLocked(now)
	st, ok := loginFails[key]
	if !ok || now.Sub(st.last) > loginFailWindow {
		return 0
	}
	if st.count < loginFailBurst {
		return 0
	}
	return loginFailDelay
}

// 记账与节流判定共用一把锁，避免两步之间的并发淘汰。
func loginRecordFail(key string, now time.Time) bool {
	loginFailMu.Lock()
	defer loginFailMu.Unlock()
	gcLoginFailsLocked(now)
	st := loginFails[key]
	if st == nil {
		if len(loginFails) >= loginFailMaxLen {
			loginOrder.expire(func(k string) bool { return now.Sub(loginFails[k].last) > loginFailWindow }, func(k string) { delete(loginFails, k) })
		}
		if len(loginFails) >= loginFailMaxLen {
			e := loginOrder.single.Back()
			if e == nil {
				e = loginOrder.protected.Back()
				// 不淘汰已封禁来源；极端饱和时仍对错误凭据返回 429。
				if e == nil {
					return true
				}
			}
			loginOrder.remove(e)
			delete(loginFails, e.Value.(string))
		}
		st = &loginFailState{}
		loginFails[key] = st
	}
	if now.Sub(st.last) > loginFailWindow {
		st.count = 0
	}
	if st.count < loginFailBurst {
		st.count++
	}
	if now.After(st.last) {
		st.last = now
	}
	q := &loginOrder.single
	if st.count >= loginFailBurst {
		q = &loginOrder.banned
	} else if st.count > 1 {
		q = &loginOrder.protected
	}
	st.elem = loginOrder.touch(key, st.elem, q)
	return st.count >= loginFailBurst
}

func loginRecordSuccess(key string) {
	loginFailMu.Lock()
	defer loginFailMu.Unlock()
	if st := loginFails[key]; st != nil {
		loginOrder.remove(st.elem)
		delete(loginFails, key)
	}
}

// gcLoginFailsLocked 清理过期条目（调用方持锁）。
// 登录失败请求是外部可控的；若每次请求都扫描最多 4096 个来源地址，攻击者
// 可以把一次登录尝试放大成 O(4096) 的锁内工作，并与正常登录争用全局锁。
// 过期项只影响内存回收，不影响 loginThrottle 的窗口判断，因此按固定间隔
// 批量清理即可；表上限仍由 loginRecordFail 强制执行。
func gcLoginFailsLocked(now time.Time) {
	if !loginLastGC.IsZero() && now.Sub(loginLastGC) < loginGCInterval {
		return
	}
	loginLastGC = now
	for k, st := range loginFails {
		if now.Sub(st.last) > loginFailWindow {
			loginOrder.remove(st.elem)
			delete(loginFails, k)
		}
	}
}

// handleLogout 清除浏览器中保存的静态 token Cookie。阶段 A 不维护服务端会话，
// 因此登出只让当前浏览器删除 Cookie；Bearer token 与已复制的 token 不会因此失效。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie := &http.Cookie{
		Name:     "sbx_token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	if s.cfg.SecureCookie {
		cookie.Secure = true
	}
	http.SetCookie(w, cookie)
	auditEvent(r, "logout", "success")
	s.sendJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

// handlePost 仅处理 /login：POST 提交令牌，成功后下发 HttpOnly 会话 Cookie
// 并重定向；令牌不再出现在 URL 里（与旧实现一致）。
func (s *Server) handlePost(w http.ResponseWriter, r *http.Request, route string) {
	if route != "/login" {
		s.sendText(w, r, http.StatusNotFound, "not found")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxLoginBody+1))
	if err != nil {
		s.redirect(w, "/login?error=1")
		return
	}
	// 超限必须 413 拒绝，不得截断后继续解析（否则可能构造部分令牌绕过）。
	if len(body) > maxLoginBody {
		s.sendText(w, r, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	vals, perr := url.ParseQuery(string(body))
	given := ""
	if perr == nil {
		for _, v := range vals["token"] {
			if v != "" {
				given = v
				break
			}
		}
	}
	key := loginClientKey(r)
	now := time.Now()

	token := s.token()
	if token != "" && tokenEqual(given, token) {
		// 成功路径绝不延迟：节流只惩罚失败尝试。
		// （早期实现把 sleep 放在校验之前，导致手滑几次后即使输对也要等 2s，
		//  真机实测确认了这个问题；对攻击者的限速效果两种写法等价，
		//  因为失败请求同样会占住连接 2s。）
		loginRecordSuccess(key)
		auditEvent(r, "login_success", "success")
		cookie := &http.Cookie{
			Name:     "sbx_token",
			Value:    nodes.PyQuote(token, "/"),
			Path:     "/",
			MaxAge:   604800,
			HttpOnly: true,
			// Lax 而非 Strict：iOS Safari 从外部链接/书签/回访直接打开面板时，
			// Strict 会让 Cookie 不随顶级导航发送，表现就像“没记住登录”。
			// Lax 仍能阻止跨站 POST/隐式子请求携带 Cookie（防 CSRF），
			// 但允许顶级 GET 导航携带，兼顾安全与“同设备免重复登录”。
			SameSite: http.SameSiteLaxMode,
		}
		// 仅当用户显式配置 secure_cookie（前端套了 HTTPS 反代）时才加 Secure，
		// 不能无条件 Secure=true，否则纯 HTTP 直连登录会失效。
		if s.cfg.SecureCookie {
			cookie.Secure = true
		}
		s.securityHeaders(w.Header())
		http.SetCookie(w, cookie)
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusFound)
		return
	}
	// 失败：先记账。达到阈值后**直接拒绝**，不再 sleep 占住连接——旧实现每个
	// 失败请求各占一个 goroutine + 连接 2s，并发喷洒可撑满连接表（安全测试 F5）。
	// 成功路径不受影响（见上面的注释），正常用户手滑几次仍回登录页。
	throttled := loginRecordFail(key, now)
	auditEvent(r, "login_failure", "failure")
	if throttled {
		auditEvent(r, "login_throttled", "rejected", "error_code", codeRateLimited)
		w.Header().Set("Retry-After", strconv.Itoa(int(loginFailWindow/time.Second)))
		s.sendText(w, r, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	s.redirect(w, "/login?error=1")
}

func (s *Server) redirect(w http.ResponseWriter, location string) {
	s.securityHeaders(w.Header())
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
}
