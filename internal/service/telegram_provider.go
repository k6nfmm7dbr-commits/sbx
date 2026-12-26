package service

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
	"strings"
)

func (p telegramProvider) ForwardAlerts(ctx context.Context) []string {
	if p.forward == nil {
		return nil
	}
	return p.forward.Notifications(ctx)
}

type telegramProvider struct {
	forward *forward.Store
	cfg     *config.Config
	db      *sql.DB
	src     traffic.LiveSource
}

func (p telegramProvider) Command(ctx context.Context, cmd string) (string, error) {
	_ = ctx
	switch cmd {
	case "forward":
		rs, e := p.forward.List(ctx)
		if e != nil {
			return "", e
		}
		stats, over := p.forward.Summary()
		if stats == nil {
			return "转发统计暂不可用", nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "转发共 %d 条", len(rs))
		for _, r := range rs {
			v := stats[r.ID]
			fmt.Fprintf(&b, "\n%s :%d · 今日 %s · 累计 %s", r.Name, r.ListenPort, traffic.Human(v.Today.Up+v.Today.Down), traffic.Human(v.Total.Up+v.Total.Down))
			if over[r.ID] {
				b.WriteString(" · 已达配额")
			}
		}
		return b.String(), nil
	case "status":
		st := p.src.StatusLite()
		return fmt.Sprintf("采集器: %s\n最近采样: %d", map[bool]string{true: "正常", false: "异常"}[st.Error == ""], st.LastOK), nil
	case "nodes", "traffic":
		s, e := traffic.BuildSummary(p.cfg, p.db, p.src)
		if e != nil {
			return "", e
		}
		if cmd == "nodes" {
			var b strings.Builder
			fmt.Fprintf(&b, "节点共 %d 个", len(s.Nodes))
			for _, n := range s.Nodes {
				fmt.Fprintf(&b, "\n%s · 今日 %s", n.Name, traffic.Human(n.Today.Rx+n.Today.Tx))
			}
			return b.String(), nil
		}
		return fmt.Sprintf("今日 %s · 累计 %s\n上传 %s/s · 下载 %s/s", traffic.Human(s.Today.Rx+s.Today.Tx), traffic.Human(s.Total.Rx+s.Total.Tx), traffic.Human(int64(s.RateTotal.Rx)), traffic.Human(int64(s.RateTotal.Tx))), nil
	default:
		return "未知命令", nil
	}
}
