package api

import (
	"bytes"
	"compress/gzip"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/webui"
)

// assetCache 缓存常用内嵌静态资源，避免每次 HTTP 请求都重新读取文件。
// 使用 sync.Once 确保只加载一次；加载失败时缓存 nil，后续请求回退到实时读取。
var (
	assetCache     = map[string][]byte{}
	assetCacheOnce sync.Once
)

func initAssetCache() {
	for _, name := range []string{"index.html", "login.html", "app.js", "login.js", "style.css", "iprecord.js", "iprecord.css", "backup.js", "backup.css", "bulk.js", "bulk.css"} {
		data, err := assetBytesUncached(name)
		if err != nil {
			slog.Warn("预加载静态资源失败", "name", name, "err", err)
			continue
		}
		assetCache[name] = data
	}
}

// assetBytes 从内嵌前端读取文件。优先使用缓存；缓存未命中时实时读取。
func assetBytes(name string) ([]byte, error) {
	name = strings.TrimLeft(name, "/")
	assetCacheOnce.Do(initAssetCache)
	if data, ok := assetCache[name]; ok {
		return data, nil
	}
	return assetBytesUncached(name)
}

// assetBytesUncached 直接从内嵌 FS 读取文件（不经缓存）。
func assetBytesUncached(name string) ([]byte, error) {
	f, err := webui.FS().Open(strings.TrimLeft(name, "/"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- 响应输出（对齐旧 _send/_json 的头与编码） ---------------------------

func (s *Server) securityHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	// 前端已无内联脚本；style.css 里 select 的下拉箭头用 data:image/svg+xml，
	// 因此 img-src 需额外放行 data:。
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:")
	h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
	// 只有明确表示前置 HTTPS 反代的配置才启用 HSTS；纯 HTTP 直连启用会锁住客户端，
	// 使其后续无法访问，因此 secure_cookie 是这一模式的显式 opt-in。
	if s.cfg != nil && s.cfg.SecureCookie {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
}

func (s *Server) send(w http.ResponseWriter, r *http.Request, code int, ctype string, body []byte) {
	w.Header().Set("Content-Type", ctype)
	s.securityHeaders(w.Header())
	w.WriteHeader(code)
	if r.Method != http.MethodHead && len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func (s *Server) sendText(w http.ResponseWriter, r *http.Request, code int, text string) {
	s.send(w, r, code, "text/plain; charset=utf-8", []byte(text))
}

// sendJSON 序列化 v 为 JSON，若客户端支持 gzip 且数据 > 1KB 则压缩后发送。
func (s *Server) sendJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	data, err := fsx.MarshalCompact(v)
	if err != nil {
		slog.Error("JSON 序列化失败", "err", err)
		s.sendText(w, r, http.StatusInternalServerError, "internal error")
		return
	}
	// 仅对 GET 请求且 Accept-Encoding 包含 gzip 且数据量足够大时才压缩。
	if r.Method == http.MethodGet &&
		strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") &&
		len(data) > 1024 {
		s.securityHeaders(w.Header())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(code)
		gz := gzip.NewWriter(w)
		_, _ = gz.Write(data)
		_ = gz.Close()
		return
	}
	s.send(w, r, code, "application/json; charset=utf-8", data)
}

// ---- 鉴权 ---------------------------------------------------------------

func (s *Server) token() string { return s.cfg.Token }

// authorized 复刻旧 _authorized：Bearer 头 > Cookie sbx_token。
// 服务端未配置 token 时**仅在本机直连形态**下完全开放。
//
// 安全要求（v3.0.5）：不再接受 query string `?token=` 形式——token 会泄漏进
// 浏览器历史 / access log / reverse proxy log / referrer。仅保留
// Authorization: Bearer 与 HttpOnly Cookie 两种渠道。
//
// 安全要求（渗透测试 F1）：secure_cookie / trusted_origin 是「前面挂了反向代理」
// 的明确信号，此时即使 token 为空也绝不能 fail-open——否则任何绕过 Serve
// 启动闸门直接构造 Server 的路径（测试、嵌入式复用）都会让全部管理 API
// 无鉴权可达。启动闸门见 service.rejectEmptyToken，这里是 API 层第二道防线。
func (s *Server) authorized(r *http.Request) bool {
	token := s.token()
	if token == "" {
		if s.cfg != nil && (s.cfg.SecureCookie || s.cfg.TrustedOrigin != "") {
			return false
		}
		return true
	}
	given := ""
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		given = auth[len("Bearer "):]
	}
	if given == "" {
		given = cookieToken(r)
	}
	return tokenEqual(given, token)
}

// cookieToken 提取 Cookie 中的 sbx_token 并做百分号解码（不把 + 当空格），
// 与 Python re.search + urllib.parse.unquote 的组合一致。
func cookieToken(r *http.Request) string {
	cookie := r.Header.Get("Cookie")
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "sbx_token=") {
			continue
		}
		raw := part[len("sbx_token="):]
		if raw == "" {
			return ""
		}
		if dec, err := nodes.PyUnquote(raw); err == nil {
			return dec
		}
		return raw
	}
	return ""
}

// tokenEqual 等长度 secret 内容比较（常量时间）。
// 长度本身不是保密信息，长度不等时直接返回 false；等长度内容用
// crypto/subtle.ConstantTimeCompare 避免因首个不同字符的位置产生 timing 差异。
func tokenEqual(given, token string) bool {
	if given == "" || token == "" {
		return false
	}
	if len(given) != len(token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(given), []byte(token)) == 1
}
