package service

import (
	"path/filepath"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
)

// 「清空统计数据」必须把 domain_daily 一并清掉。
//
// 它存的是「某节点某天访问了哪些域名、各多少字节」，是整库里隐私属性最强的
// 一张表。此前 reset 只删 daily/totals/samples，用户以为已清空，
// 节点详情页的日历仍能翻出完整访问史（只是合计变成 0）。
func TestResetAlsoClearsDomainHistory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SBX_DIR", dir)
	t.Setenv("SBX_CONF", filepath.Join(dir, "panel.json"))

	cfg, err := config.LoadStrict()
	if err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO daily(day,scope,rx,tx,rx_pkts,tx_pkts) VALUES('2026-01-01','node:1',1,2,3,4)",
		"INSERT INTO totals(scope,rx,tx,rx_pkts,tx_pkts) VALUES('node:1',1,2,3,4)",
		"INSERT INTO domain_daily(day,scope,domain,rx,tx,hits) VALUES('2026-01-01','node:1','a.com',1,2,1)",
		"INSERT INTO domain_daily(day,scope,domain,rx,tx,hits) VALUES('2026-01-01','node:2','b.com',3,4,1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// 先验证 scoped reset 只清该节点。
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Reset("node:1"); err != nil {
		t.Fatal(err)
	}
	db2, err := database.Open(cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db2.QueryRow("SELECT COUNT(*) FROM domain_daily WHERE scope='node:1'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("scoped reset 后 node:1 的域名历史应清空，实得 %d 行", n)
	}
	if err := db2.QueryRow("SELECT COUNT(*) FROM domain_daily WHERE scope='node:2'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("scoped reset 不得影响其它节点，node:2 实得 %d 行", n)
	}
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}

	// 全量 reset 必须把四张表都清空。
	if err := Reset(""); err != nil {
		t.Fatal(err)
	}
	db3, err := database.Open(cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	for _, tbl := range []string{"daily", "totals", "samples", "domain_daily"} {
		var cnt int
		if err := db3.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Errorf("全量清空后 %s 仍有 %d 行", tbl, cnt)
		}
	}
}
