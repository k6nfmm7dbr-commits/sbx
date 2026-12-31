package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/iprecord"
)

// Only offer an append in the current mode. Starting a denylist is safe
// only on an unrestricted rule with no dormant entries. Never flip a list.
func recordAction(v forward.Snapshot, x *iprecord.Entry) (forward.Rule, bool) {
	a, e := netip.ParseAddr(x.IP)
	if e != nil || a.Zone() != "" || x.Kind != "forward" || !v.Applied || v.Syncing {
		return forward.Rule{}, false
	}
	for _, r := range v.Rules {
		if r.ID != x.Source || !r.Enabled || r.PolicyInvalid || r.Policy == nil {
			continue
		}
		listen, e := netip.ParseAddr(r.ListenIP)
		if e != nil || listen.Unmap().Is4() != a.Is4() {
			break
		}
		p := *r.Policy
		if len(p.CIDRs) >= 256 {
			break
		}
		switch p.Mode {
		case "all":
			if len(p.CIDRs) != 0 {
				return forward.Rule{}, false
			}
			p.Mode = "denylist"
		case "allowlist", "denylist":
			if len(p.CIDRs) == 0 {
				return forward.Rule{}, false
			}
		default:
			return forward.Rule{}, false
		}
		for _, raw := range p.CIDRs {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil || prefix.Contains(a) {
				return forward.Rule{}, false
			}
		}
		b, _ := json.Marshal(r)
		x.Revision = fmt.Sprintf("%x", sha256.Sum256(b))
		x.Action = p.Mode
		p.CIDRs = append(append([]string{}, p.CIDRs...), netip.PrefixFrom(a, a.BitLen()).String())
		r.Policy = &p
		return r, true
	}
	return forward.Rule{}, false
}

func (s *Server) handleIPRecord(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) { s.sendJSON(w, r, status, map[string]string{"error": msg}) }
	bad := func() { fail(400, "请求参数无效") }
	busy := func() { fail(503, "历史记录暂不可用") }
	conflict := func() { fail(409, "记录或策略已变化，请刷新核对") }
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if s.db == nil || s.db.DB == nil {
		busy()
		return
	}
	store := iprecord.Store{DB: s.db.DB}
	if store.Init(ctx) != nil {
		busy()
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/ip-records")
	if (path == "" || path == "/") && (r.Method == "GET" || r.Method == "HEAD") {
		q := r.URL.Query()
		page := 1
		var e error
		if q.Has("page") {
			page, e = strconv.Atoi(q.Get("page"))
		}
		kind := q.Get("kind")
		if e != nil || page < 1 || page > 10000000 || (kind != "" && kind != "node" && kind != "forward") {
			bad()
			return
		}
		c, e := store.Config(ctx)
		if e != nil {
			busy()
			return
		}
		rows, more, e := store.Page(ctx, (page-1)*iprecord.PageSize, q.Get("new") == "1", kind)
		if e != nil {
			busy()
			return
		}
		if s.forward != nil {
			v := s.forward.Snapshot()
			for i := range rows {
				recordAction(v, &rows[i])
			}
		}
		s.sendJSON(w, r, 200, map[string]any{"config": c, "records": rows, "more": more})
		return
	}
	if r.Method != "POST" {
		fail(405, "请求方法不支持")
		return
	}
	if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "application/json" {
		bad()
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	decode := func(v any) bool { return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF }
	var err error
	switch path {
	case "/config":
		var req struct {
			Enabled, Telegram *bool
			Revision          *int64
		}
		if !decode(&req) || req.Enabled == nil || req.Telegram == nil || req.Revision == nil {
			bad()
			return
		}
		if *req.Telegram {
			if !*req.Enabled || s.cfg == nil {
				bad()
				return
			}
			t := s.telegramConfig()
			if t.token == "" || len(t.ids) == 0 {
				fail(400, "请先配置 Telegram 机器人和接收用户")
				return
			}
		}
		err = store.Configure(ctx, iprecord.Config{Enabled: *req.Enabled, Telegram: *req.Telegram, Revision: *req.Revision})
	case "/review":
		var req struct {
			ID        int64
			Note, Old *string
		}
		if !decode(&req) || req.ID <= 0 || req.Note == nil || req.Old == nil || utf8.RuneCountInString(*req.Note) > 120 {
			bad()
			return
		}
		err = store.Review(ctx, req.ID, strings.TrimSpace(*req.Note), *req.Old)
	case "/list":
		var req struct {
			ID               int64
			Action, Revision string
		}
		if !decode(&req) || req.ID <= 0 || req.Revision == "" || s.forward == nil {
			bad()
			return
		}
		lock, e := withNodeFileLock(ctx)
		if e != nil {
			busy()
			return
		}
		defer lock.Close()
		if s.policy != nil && s.policy.TransitionPending() {
			conflict()
			return
		}
		x, e := store.Forward(ctx, req.ID)
		if e != nil {
			conflict()
			return
		}
		x.Kind = "forward"
		rule, ok := recordAction(s.forward.Snapshot(), &x)
		if !ok || req.Action != x.Action || req.Revision != x.Revision {
			conflict()
			return
		}
		if _, e = s.forward.Update(ctx, rule); e != nil {
			auditEvent(r, "ip_record_list", "failure", "rule_id", x.Source)
			fail(503, "更新失败，请核对转发策略")
			return
		}
		s.invalidateCache()
		auditEvent(r, "ip_record_list", "success", "rule_id", x.Source, "mode", x.Action)
	default:
		fail(404, "未知操作")
		return
	}
	if err == sql.ErrNoRows {
		conflict()
		return
	}
	if err != nil {
		busy()
		return
	}
	s.sendJSON(w, r, 200, map[string]bool{"ok": true})
}
