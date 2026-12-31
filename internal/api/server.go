// Package api 实现面板 HTTP 服务：路由、鉴权、静态资源与 JSON API，
// 与旧 Python ThreadingHTTPServer 版本对外行为保持一致。
package api

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

// New 构造配置好超时参数的 HTTP Server（不启动监听）。
// 超时设置：慢头部/慢请求不会长期占用连接；写超时放宽以兼容 CSV 导出。
func New(cfg *config.Config, db *database.DB, src traffic.LiveSource, pol *policy.Service) (*Server, *http.Server) {
	s := &Server{cfg: cfg, db: db, src: src, policy: pol}
	hs := &http.Server{
		// IPv6 监听地址必须用 net.JoinHostPort 拼接（"::" → "[::]:8080"），
		// 不能用 cfg.Listen + ":" + port 得到非法 ":::8080"。
		Addr: net.JoinHostPort(cfg.Listen, strconv.Itoa(cfg.Port)),
		// Handler 直接用 *Server：中间件在 ServeHTTP 内统一装配（见那里的注释），
		// 避免「用 http.Server 装配 → 直接用 Server 当 handler 的路径绕过保护」。
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	return s, hs
}

// Server 持有面板运行依赖。
type Server struct {
	telegramMu     sync.RWMutex
	telegramState  *telegramSnapshot
	telegramReload func(string, map[int64]struct{})
	cfg            *config.Config
	db             *database.DB
	src            traffic.LiveSource
	policy         *policy.Service

	// apiLimiter 为每个 RemoteAddr IP 提供有界的 API 令牌桶；零值可直接安全使用。
	apiLimiter apiRateLimiter

	// cache 缓存 /api/summary、/api/live、/api/daily 的构建+序列化结果。
	// 懒初始化：零值 Server（单测直接构造）也能安全使用，见 cacheFor。
	cacheOnce sync.Once
	cacheInst *ttlCache

	// sse 缓存「当前策略版本 → 各节点 SSE payload」，跨连接共享序列化结果
	// （见 ssePayloads 的注释）。
	sseMu    sync.Mutex
	sseVer   uint64
	sseCache map[string]string

	// verMu 保护 dataVersion 串缓存：高频 API 请求共用同一版本字符串，
	// 避免每次重新 FormatInt + FormatUint + 拼接。读多写少，用 RWMutex。
	verMu  sync.RWMutex
	verKey int64  // 上次 FormatInt 的 lastOK
	verSeq uint64 // 上次成功采样的单调版本
	verPol uint64 // 上次 FormatUint 的 polVer
	verStr string // 已生成的 "lastOK.seq.polVer" 串

	// 节点配置页面 mutation hooks 由 service.Serve 注入，测试可替换。
	nodeRestart func(context.Context) error
	nodeFwApply func(context.Context) error
	forward     *forward.Store
	ruleData    ruleDataState
	mutationMu  sync.Mutex // 同进程保护 candidate/backup 区间；跨进程使用 SBX_LOCK
}

// SetNodeMutationHooks 设置节点配置变更后的服务动作；仅 Serve 启动流程调用。
func (s *Server) SetNodeMutationHooks(restart, applyFirewall func(context.Context) error) {
	s.nodeRestart = restart
	s.nodeFwApply = applyFirewall
}

// cacheFor 返回缓存实例（懒初始化，保证零值 Server 可用）。
func (s *Server) cacheFor() *ttlCache {
	s.cacheOnce.Do(func() {
		if s.cacheInst == nil {
			s.cacheInst = newTTLCache(cacheTTL)
		}
	})
	return s.cacheInst
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &trackingWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("HTTP 处理器异常",
					"request_id", requestID(r), "error_code", "handler_panic",
					"method", r.Method, "path", r.URL.Path, "err", rec)
				// 响应可能已经开始写出（例如 SSE 长连接）：此时再写头只会产生
				// "superfluous response.WriteHeader" 噪声，客户端也已经拿到部分
				// 内容。这里只记录日志并结束本次连接，不重复写响应。
				if !tw.wrote {
					// panic 路径也必须带统一安全头：直接 http.Error 会让 no-store /
					// CSP / X-Frame-Options 等全部缺失，与其余响应不一致（安全测试 F4）。
					s.securityHeaders(tw.Header())
					http.Error(tw, errInternalText, http.StatusInternalServerError)
				}
			}
		}()
		next.ServeHTTP(tw, r)
	})
}

// trackingWriter 记录响应是否已开始写出，供 panic 恢复判断能否安全补写错误响应。
//
// 同时保留底层 writer 的两个可选能力（用 Unwrap 暴露给 http.ResponseController）：
//   - http.Flusher：SSE（/api/events）依赖它逐条 flush；
//   - 写截止时间控制：SSE 用它清除 http.Server 的 WriteTimeout。
//
// 若只包一层而不实现 Unwrap，SSE 会静默失去 flush 能力（表现为事件卡住不推送）。
type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (t *trackingWriter) WriteHeader(code int) {
	if !t.wrote {
		t.wrote = true
	}
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

// Flush 透传 http.Flusher（缺失时静默忽略，与标准库行为一致）。
func (t *trackingWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能定位到底层 ResponseWriter。
func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// ServeHTTP 实现 http.Handler：统一入口，**始终**套用 request-id 与 panic 恢复。
//
// 为什么中间件在这里而不是在 api.New 的 http.Server 上装配：那样只有经
// http.Server 进来的请求才有保护，任何「把 *Server 直接当 http.Handler 用」的
// 路径（单元测试、未来嵌入式复用）都会静默绕过——实际就是这么漏掉过一次。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 顺序不可颠倒：withRequestID 在最外层，panic 日志与错误响应才能共用同一个
	// request_id。两次闭包分配相对本请求的 JSON 序列化可忽略。
	s.withRequestID(s.recoverMiddleware(http.HandlerFunc(s.serveRoutes))).ServeHTTP(w, r)
}

// serveRoutes 是实际路由逻辑（已处于 request-id / panic 恢复保护之下）。
func toolPath(path, base string) bool { return path == base || strings.HasPrefix(path, base+"/") }
func panelTool(path string) bool {
	return toolPath(path, "/api/ip-records") || toolPath(path, "/api/backups") || path == "/api/bulk"
}

func (s *Server) serveRoutes(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimRight(r.URL.Path, "/")
	if route == "" {
		route = "/"
	}

	// 总限速覆盖 /api/* 与 /login 表单：登录接口不在 /api/ 前缀下，旧实现漏掉了
	// 它，导致并发失败登录不受令牌桶约束（安全测试 F5）。探活与静态资源仍刻意
	// 免限速，避免破坏 systemd 探针与首屏加载。
	limited := strings.HasPrefix(route, "/api/") ||
		(r.Method == http.MethodPost && route == "/login")
	if limited && !s.apiLimiter.allowRequest(r, time.Now()) {
		auditEvent(r, "api_rate_limited", "rejected", "error_code", codeRateLimited)
		rid := requestID(r)
		s.sendJSON(w, r, http.StatusTooManyRequests, map[string]any{
			"error": "rate limit exceeded", "error_code": codeRateLimited, "request_id": rid,
		})
		return
	}

	// 图标目录：只放行 .png 且拒绝路径穿越（embed FS 本身也不接受 ".."，
	// 这里再挡一层，避免把异常路径透传到 fs.Open）。
	if strings.HasPrefix(route, "/icons/") {
		name := strings.TrimPrefix(route, "/")
		if strings.Contains(name, "..") || !strings.HasSuffix(name, ".png") {
			s.sendText(w, r, http.StatusNotFound, "not found")
			return
		}
		s.serveAsset(w, r, name, "image/png")
		return
	}

	// GET/HEAD 处理只读 API；POST 仅开放节点管理与登出 API，以及独立的 /login 表单。
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if strings.HasPrefix(route, "/api/") {
			s.handleAPI(w, r, route)
			return
		}
		s.handleGet(w, r, route)
	case http.MethodPost:
		if panelTool(route) || strings.HasPrefix(route, "/api/nodes") || strings.HasPrefix(route, "/api/port-forwards") || route == "/api/telegram/test" || route == "/api/logout" || route == "/api/rule-data" {
			s.handleAPI(w, r, route)
			return
		}
		s.handlePost(w, r, route)
	case http.MethodDelete:
		if panelTool(route) || strings.HasPrefix(route, "/api/nodes/") || strings.HasPrefix(route, "/api/port-forwards/") {
			s.handleAPI(w, r, route)
			return
		}
		s.sendText(w, r, http.StatusNotFound, "not found")
	case http.MethodPut:
		if strings.HasPrefix(route, "/api/") {
			s.handleAPI(w, r, route)
			return
		}
		s.sendText(w, r, http.StatusNotFound, "not found")
	default:
		s.sendText(w, r, http.StatusNotFound, "not found")
	}
}

// A stale collector is not ready even if the process is still alive.
func (s *Server) readiness() (ready, policyOK, collectorOK bool, lastOK int64) {
	policyOK = s.policy != nil && s.policy.Ready()
	interval := 2
	if s.cfg != nil && s.cfg.Interval > 0 {
		interval = s.cfg.Interval
	}
	if s.src != nil {
		st := s.src.StatusLite()
		lastOK = st.LastOK
		age := time.Now().Unix() - lastOK
		collectorOK = st.Error == "" && lastOK > 0 && age >= -5 && age <= int64(max(15, interval*4))
	}
	ready = collectorOK && policyOK && (s.forward == nil || s.forward.Ready())
	return
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request, route string) {
	switch route {
	case "/readyz":
		ready, policyOK, collectorOK, _ := s.readiness()
		status := http.StatusOK
		if !ready {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Cache-Control", "no-store")
		s.sendJSON(w, r, status, map[string]bool{"ready": ready, "policy_ok": policyOK, "collector_ok": collectorOK})

	case "/healthz":
		// 存活探针必须始终免鉴权、HTTP 200 且 ok:true：systemd/外部监控只据此判断
		// 进程是否活着。错误原文只能写结构化服务端日志，不能回显绝对路径、nft stderr
		// 等内部细节；客户端只拿布尔降级位与采样年龄，干净态仍精确为 {"ok":true}。
		resp := map[string]any{"ok": true}
		if r.URL.Query().Get("detail") == "1" && r.RemoteAddr != "" {
			host, _, e := net.SplitHostPort(r.RemoteAddr)
			if e == nil && net.ParseIP(host).IsLoopback() {
				stale, unresolved := 0, 0
				if s.forward != nil {
					for _, rule := range s.forward.Snapshot().Rules {
						if rule.Enabled {
							switch rule.DNSStatus {
							case "stale":
								stale++
							case "unresolved":
								unresolved++
							}
						}
					}
				}
				resp["dns_stale"] = stale
				resp["dns_unresolved"] = unresolved
				resp["sample_age_s"] = int64(-1)
			}
		}
		if s.src != nil {
			st := s.src.StatusLite()
			if st.Error != "" {
				resp["collector_ok"] = false
				slog.Error("healthz collector degraded",
					"request_id", requestID(r), "error_code", codeCollectorDegraded,
					"method", r.Method, "path", r.URL.Path, "err", st.Error)
			}
			if st.LastOK > 0 {
				resp["sample_age_s"] = time.Now().Unix() - st.LastOK
			}
		}
		if s.policy != nil {
			if perr := s.policy.LastError(); perr != "" {
				resp["policy_ok"] = false
				slog.Error("healthz policy degraded",
					"request_id", requestID(r), "error_code", codePolicyDegraded,
					"method", r.Method, "path", r.URL.Path, "err", perr)
			}
		}
		s.sendJSON(w, r, http.StatusOK, resp)

	case "/", "/index.html":
		if !s.authorized(r) {
			s.serveAsset(w, r, "login.html", "text/html; charset=utf-8")
			return
		}
		data, err := assetBytes("index.html")
		if err != nil {
			s.sendText(w, r, http.StatusInternalServerError, "web assets missing")
			return
		}
		s.send(w, r, http.StatusOK, "text/html; charset=utf-8", data)

	case "/iprecord.js", "/backup.js", "/bulk.js":
		s.serveAsset(w, r, route[1:], "application/javascript; charset=utf-8")
	case "/iprecord.css", "/backup.css", "/bulk.css":
		s.serveAsset(w, r, route[1:], "text/css; charset=utf-8")
	case "/app.js":
		s.serveAsset(w, r, "app.js", "application/javascript; charset=utf-8")

	case "/tma":
		data, err := assetBytes("tma.html")
		if err != nil {
			s.sendText(w, r, http.StatusInternalServerError, "web assets missing")
			return
		}
		s.send(w, r, http.StatusOK, "text/html; charset=utf-8", data)

	case "/tma.js":
		s.serveAsset(w, r, "tma.js", "application/javascript; charset=utf-8")

	case "/tma.css":
		s.serveAsset(w, r, "tma.css", "text/css; charset=utf-8")

	case "/access.js":
		s.serveAsset(w, r, "access.js", "application/javascript; charset=utf-8")

	case "/login.js":
		s.serveAsset(w, r, "login.js", "application/javascript; charset=utf-8")

	case "/style.css":
		s.serveAsset(w, r, "style.css", "text/css; charset=utf-8")

	case "/manifest.json":
		// 刻意免登录：iOS/Android 在「添加到主屏幕」时会抓 manifest 与图标，
		// 此时用户可能停在登录页。这些文件不含任何环境信息。
		s.serveAsset(w, r, "manifest.json", "application/manifest+json; charset=utf-8")

	case "/login":
		// 兼容性修复：登录失败重定向到 /login?error=1 后，旧实现返回 404
		// 导致用户卡死（login.html 的错误提示逻辑从未生效）。这里改为
		// 渲染登录页，行为与前端代码的既有意图一致。
		s.serveAsset(w, r, "login.html", "text/html; charset=utf-8")

	default:
		s.sendText(w, r, http.StatusNotFound, "not found")
	}
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, name, ctype string) {
	data, err := assetBytes(name)
	if err != nil {
		s.sendText(w, r, http.StatusNotFound, "not found")
		return
	}
	s.send(w, r, http.StatusOK, ctype, data)
}
