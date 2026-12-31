package api

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/iprecord"
)

func (s *Server) RunIPRecords(ctx context.Context) {
	if s.db == nil || s.db.DB == nil {
		return
	}
	store := iprecord.Store{DB: s.db.DB}
	ticker := time.NewTicker(iprecord.Interval)
	defer ticker.Stop()
	initialized := false
	for ctx.Err() == nil {
		if !initialized {
			initialized = store.Init(ctx) == nil
		}
		if initialized {
			s.sampleIPRecords(ctx, store)
		} else {
			slog.Warn("IP 历史初始化失败")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (s *Server) sampleIPRecords(ctx context.Context, store iprecord.Store) {
	c, e := store.Config(ctx)
	if e != nil || !c.Enabled {
		return
	}
	now := time.Now().Unix()
	var rows []iprecord.Entry
	if s.policy != nil && !s.policy.TransitionPending() && s.policy.LastError() == "" {
		for id, v := range s.policy.IPStateSnapshot() {
			n, _ := strconv.ParseInt(id, 10, 64)
			for _, x := range v.IPs {
				if x.Granted && (x.TCP > 0 || x.UDP > 0) {
					rows = append(rows, iprecord.Entry{Kind: "node", Source: n, IP: x.IP, Province: x.Province})
				}
			}
		}
	}
	if s.forward != nil {
		v := s.forward.Snapshot()
		if v.Applied && len(v.Rules) > 0 {
			sub, cancel := context.WithTimeout(ctx, 2*time.Second)
			ips, err := forward.CachedOnline(sub, v.Rules)
			cancel()
			if err == nil {
				for id, list := range ips {
					for _, x := range list {
						rows = append(rows, iprecord.Entry{Kind: "forward", Source: id, IP: x.IP, Province: x.Province})
					}
				}
			}
		}
	}
	added, e := store.Sample(ctx, c, now, rows)
	if e != nil {
		if e != sql.ErrNoRows && ctx.Err() == nil {
			slog.Warn("IP 历史写入失败")
		}
		return
	}
	if len(added) == 0 || !c.Telegram || s.cfg == nil {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SBX · 新见 %d 个来源地址", len(added))
	for i, x := range added {
		if i == 20 {
			b.WriteString("\n其余请在面板查看")
			break
		}
		kind := "节点"
		if x.Kind == "forward" {
			kind = "转发"
		}
		fmt.Fprintf(&b, "\n%s #%d · %s", kind, x.Source, x.IP)
	}
	sub, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t := s.telegramConfig()
	if t.token == "" {
		return
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for id := range t.ids {
		cur, e := store.Config(sub)
		if e != nil || cur != c {
			return
		}
		data := url.Values{"chat_id": {strconv.FormatInt(id, 10)}, "text": {b.String()}, "disable_web_page_preview": {"true"}}
		req, e := http.NewRequestWithContext(sub, "POST", "https://api.telegram.org/bot"+url.PathEscape(t.token)+"/sendMessage", strings.NewReader(data.Encode()))
		if e != nil {
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, e := client.Do(req)
		if e == nil {
			resp.Body.Close()
		}
		if e != nil || resp.StatusCode != 200 {
			slog.Warn("IP 历史 Telegram 提醒未送达")
		}
	}
}
