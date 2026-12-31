package api

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/backup"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var vaultMu sync.Mutex

func (s *Server) RunBackups(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for ctx.Err() == nil {
		if vaultMu.TryLock() {
			v, e := backup.Open()
			if e == nil {
				e = v.Tick(time.Now().Unix())
			}
			vaultMu.Unlock()
			if e != nil {
				slog.Warn("定时备份失败，请检查存储与配置")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
func (s *Server) backupTransport(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !net.ParseIP(host).IsLoopback() {
		return false
	}
	h, _, e := net.SplitHostPort(r.Host)
	if e != nil {
		h = r.Host
	}
	return h == "localhost" || net.ParseIP(h).IsLoopback() || ((s.cfg.SecureCookie || strings.HasPrefix(s.cfg.TrustedOrigin, "https://")) && strings.HasPrefix(r.Header.Get("Origin"), "https://"))
}
func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) { s.sendJSON(w, r, status, map[string]string{"error": msg}) }
	if s.token() == "" || !s.authorized(r) {
		fail(403, "请先配置面板令牌")
		return
	}
	op := strings.TrimPrefix(strings.TrimRight(r.URL.Path, "/"), "/api/backups")
	if r.Method != "POST" && (op != "" || (r.Method != "GET" && r.Method != "HEAD")) {
		fail(405, "请求方法无效")
		return
	}
	if r.Method == "POST" && !s.originAllowed(r) {
		fail(403, "来源不受信任")
		return
	}
	if (op == "/export" || op == "/import") && !s.backupTransport(r) {
		fail(403, "请用 SSH 隧道访问 localhost，或配置本机 HTTPS 反代和 secure_cookie")
		return
	}
	if !vaultMu.TryLock() {
		fail(409, "备份操作进行中，请稍后刷新")
		return
	}
	defer vaultMu.Unlock()
	v, e := backup.Open()
	if e != nil {
		fail(500, "备份目录不可用")
		return
	}
	var a struct {
		ID, Password, Scope string
		Hours, Keep         int
	}
	var blob []byte
	if r.Method == "POST" {
		if op == "/import" {
			blob, e = io.ReadAll(http.MaxBytesReader(w, r.Body, backup.Limit+512))
			if e != nil || len(blob) < 2 {
				fail(400, "文件无效或过大")
				return
			}
			n := int(blob[0])*256 + int(blob[1])
			if n > 256 || len(blob) <= 2+n {
				fail(400, "口令无效")
				return
			}
			a.Password = string(blob[2 : n+2])
			blob = blob[n+2:]
		} else {
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil || json.Unmarshal(b, &a) != nil {
				fail(400, "参数错误")
				return
			}
		}
	}
	out := map[string]any{}
	switch op {
	case "":
		if r.Method == "POST" {
			out["id"], e = v.Create("m")
		} else {
			out["items"], e = v.List()
			if e == nil {
				out["plan"], e = v.Plan()
			}
		}
	case "/schedule":
		e = v.Set(a.Hours, a.Keep)
	case "/verify":
		e = v.Verify(a.ID)
	case "/delete":
		e = v.Delete(a.ID)
	case "/restore":
		if !backup.Allows(a.ID, a.Scope) {
			e = backup.Invalid
		} else if e = v.Verify(a.ID); e == nil {
			out["command"] = "sbx --restore " + a.ID + " " + a.Scope
		}
	case "/export":
		blob, e = v.Export(a.ID, a.Password)
		if e == nil {
			w.Header().Set("Content-Disposition", `attachment; filename="history.sbx"`)
			s.send(w, r, 200, "application/octet-stream", blob)
			return
		}
	case "/import":
		out["id"], e = v.Import(blob, a.Password)
	default:
		fail(404, "未知操作")
		return
	}
	if e != nil {
		if errors.Is(e, backup.Invalid) || errors.Is(e, backup.Full) {
			fail(400, e.Error())
		} else {
			fail(500, "操作失败，请检查配置、数据库及可用空间")
		}
		return
	}
	s.sendJSON(w, r, 200, out)
}
