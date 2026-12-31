package api

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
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
			rows, e := s.forward.List(r.Context())
			if e != nil {
				s.sendJSON(w, r, 500, map[string]string{"error": "list failed"})
				return
			}
			if r.URL.Query().Get("view") == "selector" {
				s.sendJSON(w, r, 200, map[string]any{"rules": rows})
				return
			}
			stats := s.forward.Summary()
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			online, err := forward.CachedOnline(ctx, rows)
			if err != nil {
				online = nil
			}
			state := nodes.LoadState(nodes.NewStore().StatePath())
			s.sendJSON(w, r, 200, map[string]any{"rules": rows, "stats": stats, "online": online, "provinces": geo.Names(), "applied": s.forward.Ready(), "public_ipv4": forwardIP(state["host"], false), "public_ipv6": forwardIP(state["host6"], true)})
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
			s.sendJSON(w, r, 405, nil)
		}
		return
	}
	parts := strings.Split(p, "/")
	id, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil {
		s.sendJSON(w, r, 400, map[string]string{"error": "invalid id"})
		return
	}
	if len(parts) == 2 && parts[1] == "toggle" && r.Method == http.MethodPost {
		var x struct {
			Enabled bool `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, nil)
			return
		}
		if e = s.forward.SetEnabled(r.Context(), id, x.Enabled); e != nil {
			s.forwardError(w, r, e)
			return
		}
		s.sendJSON(w, r, 200, map[string]bool{"ok": true})
		return
	}
	if len(parts) != 1 {
		s.sendJSON(w, r, 404, nil)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		e = s.forward.Delete(r.Context(), id)
	case http.MethodPut:
		var x forward.Rule
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, nil)
			return
		}
		x.ID = id
		_, e = s.forward.Update(r.Context(), x)
	default:
		s.sendJSON(w, r, 405, nil)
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
		s.sendJSON(w, r, 500, map[string]string{"error": "转发应用失败，请检查 nftables 和内核转发开关"})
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
