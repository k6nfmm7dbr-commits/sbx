package api

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) SetForwardStore(v *forward.Store) { s.forward = v }
func (s *Server) handleForward(w http.ResponseWriter, r *http.Request) {
	if s.forward == nil {
		s.sendJSON(w, r, 503, map[string]string{"error": "forward unavailable"})
		return
	}
	if r.Method == http.MethodHead {
		r = r.Clone(r.Context())
		r.Method = http.MethodGet
	}
	if r.Method != http.MethodGet {
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		lock, e := withNodeFileLock(ctx)
		if e != nil {
			s.sendJSON(w, r, 503, map[string]string{"error": "配置正在修改，请稍后重试"})
			return
		}
		defer lock.Close()
		if s.policy != nil && s.policy.TransitionPending() {
			s.sendJSON(w, r, http.StatusConflict, map[string]string{"error": policy.ErrTransitionPending.Error(), "error_code": "transition_pending"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/port-forwards")
	p = strings.Trim(p, "/")
	if r.Method == "GET" && (p == "history" || strings.HasSuffix(p, "/history")) {
		var id int64
		if p != "history" {
			v, e := strconv.ParseInt(strings.TrimSuffix(p, "/history"), 10, 64)
			if e != nil || v <= 0 {
				s.forwardError(w, r, forward.ErrInvalid)
				return
			}
			id = v
		}
		before, limit, err := historyBounds(r.URL.RawQuery)
		if err != nil {
			s.forwardError(w, r, err)
			return
		}
		days, err := s.forward.HistoryPage(r.Context(), id, before, limit)
		if err != nil {
			s.forwardError(w, r, err)
			return
		}
		s.sendJSON(w, r, 200, map[string]any{"days": days})
		return
	}
	if p == "" {
		switch r.Method {
		case http.MethodGet:
			view := s.forward.Snapshot()
			rows := view.Rules
			if r.URL.Query().Get("view") == "selector" {
				s.sendJSON(w, r, 200, map[string]any{"rules": rows, "syncing": view.Syncing, "applied": view.Applied})
				return
			}
			stats := view.Stats
			var online map[int64][]forward.OnlineIP
			onlineOK := false
			if view.Applied {
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				if ips, err := forward.CachedOnline(ctx, rows); err == nil {
					online, onlineOK = ips, true
				}
			}
			state := nodes.LoadState(nodes.NewStore().StatePath())
			s.sendJSON(w, r, 200, map[string]any{"rules": rows, "stats": stats, "online": online, "online_ok": onlineOK, "provinces": geo.Names(), "applied": view.Applied, "syncing": view.Syncing, "public_ipv4": forwardIP(state["host"], false), "public_ipv6": forwardIP(state["host6"], true)})
		case http.MethodPost:
			var x forward.Rule
			if json.NewDecoder(r.Body).Decode(&x) != nil {
				s.sendJSON(w, r, 400, map[string]string{"error": "invalid json"})
				return
			}
			x.Enabled = true
			v, e := s.forward.Create(r.Context(), x)
			if e != nil {
				s.forwardError(w, r, e)
				return
			}
			s.sendJSON(w, r, 200, v)
		default:
			s.sendJSON(w, r, 405, map[string]string{"error": "不支持该请求方法"})
		}
		return
	}
	parts := strings.Split(p, "/")
	id, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil || id <= 0 {
		s.sendJSON(w, r, 400, map[string]string{"error": "invalid id"})
		return
	}
	if len(parts) == 2 && parts[1] == "refresh-dns" && r.Method == http.MethodPost {
		before := s.forward.Snapshot().Rules
		if e = s.forward.RefreshRuleDNS(r.Context(), id); e != nil {
			s.forwardError(w, r, e)
			return
		}
		var oldIP string
		for _, v := range before {
			if v.ID == id {
				oldIP = v.ResolvedIP
				break
			}
		}
		for _, v := range s.forward.Snapshot().Rules {
			if v.ID != id {
				continue
			}
			if v.DNSStatus != "ok" || v.ResolvedIP == "" {
				s.sendJSON(w, r, 503, map[string]string{"error": "解析失败，未获得新地址", "error_code": "dns_unresolved"})
				return
			}
			s.sendJSON(w, r, 200, map[string]any{"ok": true, "changed": oldIP != v.ResolvedIP, "resolved_ip": v.ResolvedIP})
			return
		}
		s.forwardError(w, r, forward.ErrNotFound)
		return
	}
	if len(parts) == 2 && parts[1] == "toggle" && r.Method == http.MethodPost {
		var x struct {
			Enabled *bool `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, map[string]string{"error": "请求内容无效"})
			return
		}
		if x.Enabled == nil {
			s.sendJSON(w, r, 400, map[string]string{"error": "缺少 enabled"})
			return
		}
		if e = s.forward.SetEnabled(r.Context(), id, *x.Enabled); e != nil {
			s.forwardError(w, r, e)
			return
		}
		s.sendJSON(w, r, 200, map[string]bool{"ok": true})
		return
	}
	if len(parts) != 1 {
		s.sendJSON(w, r, 404, map[string]string{"error": "未知转发操作"})
		return
	}
	switch r.Method {
	case http.MethodDelete:
		e = s.forward.Delete(r.Context(), id)
	case http.MethodPut:
		var x forward.Rule
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, map[string]string{"error": "请求内容无效"})
			return
		}
		x.ID = id
		_, e = s.forward.Update(r.Context(), x)
	default:
		s.sendJSON(w, r, 405, map[string]string{"error": "不支持该请求方法"})
		return
	}
	if e != nil {
		s.forwardError(w, r, e)
		return
	}
	s.sendJSON(w, r, 200, map[string]bool{"ok": true})
}
func (s *Server) forwardError(w http.ResponseWriter, r *http.Request, e error) {
	code := 500
	if errors.Is(e, forward.ErrInvalid) {
		code = 400
	}
	if errors.Is(e, forward.ErrConflict) {
		code = 409
	}
	if errors.Is(e, forward.ErrNotFound) {
		code = 404
	}
	if code == 500 {
		msg, kind := "转发数据读写失败，请检查数据库和服务日志", "forward_storage"
		if errors.Is(e, forward.ErrApply) {
			msg, kind = "转发应用失败，请检查 nftables 和内核转发开关", "forward_apply"
		} else if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			msg, kind = "转发操作超时或被取消", "forward_timeout"
		}
		s.sendJSON(w, r, 500, map[string]string{"error": msg, "error_code": kind})
		return
	}
	s.sendJSON(w, r, code, map[string]string{"error": e.Error()})
}

// Display hints only: never change the DNAT binding or resolve third-party hosts.
func forwardIP(value any, v6 bool) string {
	raw, _ := value.(string)
	ip, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(raw), "[]"))
	ip = ip.Unmap()
	if err != nil || ip.Zone() != "" || ip.Is6() != v6 || !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return ""
	}
	return ip.String()
}

func historyBounds(raw string) (string, int, error) {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q["before"]) > 1 || len(q["limit"]) > 1 {
		return "", 0, forward.ErrInvalid
	}
	before := q.Get("before")
	if q.Has("before") {
		if _, err = time.Parse(time.DateOnly, before); err != nil {
			return "", 0, forward.ErrInvalid
		}
	}
	if !q.Has("limit") {
		return before, 0, nil
	}
	n, err := strconv.ParseUint(q.Get("limit"), 10, 16)
	if err != nil || n < 1 || n > 366 {
		return "", 0, forward.ErrInvalid
	}
	return before, int(n), nil
}
