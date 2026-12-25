package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

type telegramProvider struct {
	cfg *config.Config
	db  *sql.DB
	src traffic.LiveSource
}

func (p telegramProvider) Command(ctx context.Context, cmd string) (string, error) {
	_ = ctx
	switch cmd {
	case "status":
		st := p.src.StatusLite()
		return fmt.Sprintf("采集器: %s\n最近采样: %d", map[bool]string{true: "正常", false: "异常"}[st.Error == ""], st.LastOK), nil
	case "nodes", "traffic":
		s, e := traffic.BuildSummary(p.cfg, p.db, p.src)
		if e != nil {
			return "", e
		}
		b, e := json.Marshal(s)
		return string(b), e
	default:
		return "未知命令", nil
	}
}
