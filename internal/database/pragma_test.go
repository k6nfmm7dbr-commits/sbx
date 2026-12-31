package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
)

// 审计项「SQLite 写入优化」要求锁定 PRAGMA 档位，防止将来被误改回默认
// （默认 journal_mode=delete + synchronous=FULL 会让每次 2s 采集都强制 fsync）。
func TestPragmaProfile(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	read := func(name string) string {
		var v string
		if err := db.QueryRow("PRAGMA " + name).Scan(&v); err != nil {
			t.Fatalf("读 PRAGMA %s 失败: %v", name, err)
		}
		return v
	}
	if got := read("journal_mode"); got != "wal" {
		t.Errorf("journal_mode 应为 wal, got %q", got)
	}
	// synchronous: 0=OFF 1=NORMAL 2=FULL 3=EXTRA
	if got := read("synchronous"); got != "1" {
		t.Errorf("synchronous 应为 1(NORMAL), got %q", got)
	}
	if got := read("busy_timeout"); got != "30000" {
		t.Errorf("busy_timeout 应为 30000, got %q", got)
	}
	if got := read("journal_size_limit"); got != "8388608" {
		t.Errorf("journal_size_limit 应为 8388608, got %q", got)
	}
}

// 覆盖值必须走白名单：任意字符串不得被拼进 PRAGMA 语句。
func TestSynchronousOverrideWhitelist(t *testing.T) {
	for _, ok := range []string{"FULL", "normal", " Extra "} {
		if _, err := synchronousMode(ok); err != nil {
			t.Errorf("%q 应被接受: %v", ok, err)
		}
	}
	for _, bad := range []string{"2; DROP TABLE totals", "", "FULLY", "NORMAL;"} {
		if _, err := synchronousMode(bad); err == nil {
			t.Errorf("%q 应被拒绝（白名单）", bad)
		}
	}
}

// 环境变量覆盖路径：合法值生效，非法值不致命（保持 NORMAL）。
func TestSynchronousEnvOverride(t *testing.T) {
	t.Setenv("SBX_SQLITE_SYNCHRONOUS", "FULL")
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow("PRAGMA synchronous").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != "2" {
		t.Errorf("SBX_SQLITE_SYNCHRONOUS=FULL 应生效(2), got %q", v)
	}
}

// 写入性能基线：采集每轮提交 1 次事务、写入 N 个 scope。
// 用基准而不是"断言耗时"，避免 CI 抖动导致 flaky；关注点是 allocs/op 与
// 是否走了单事务批量路径（逐条自动提交会慢一个数量级）。
func BenchmarkCommitTickBatch(b *testing.B) {
	db, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	const scopes = 50
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			b.Fatal(err)
		}
		st, err := tx.PrepareContext(ctx,
			"INSERT INTO totals(scope,rx,tx,rx_pkts,tx_pkts) VALUES(?,?,?,?,?) "+
				"ON CONFLICT(scope) DO UPDATE SET rx=rx+excluded.rx, tx=tx+excluded.tx")
		if err != nil {
			b.Fatal(err)
		}
		for s := 0; s < scopes; s++ {
			if _, err := st.ExecContext(ctx, "node:"+strconv.Itoa(s), 1, 2, 3, 4); err != nil {
				b.Fatal(err)
			}
		}
		st.Close()
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestMaintenanceProfileAfterReconnect(t *testing.T) {
	for mode, want := range map[string]int{"": 1, "invalid": 1, " FULL ": 2, "extra": 3, "off": 0} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SBX_SQLITE_SYNCHRONOUS", mode)
			d, err := Open(filepath.Join(t.TempDir(), "db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			t.Setenv("SBX_SQLITE_SYNCHRONOUS", "NORMAL")
			m := d.MaintenanceDB()
			defer m.Close()
			for pool, timeout := range map[*sql.DB]int{d.DB: 30000, m: 25} {
				pool.SetMaxIdleConns(0)
				for name, value := range map[string]int{"busy_timeout": timeout, "synchronous": want} {
					var got int
					if err := pool.QueryRow("PRAGMA " + name).Scan(&got); err != nil || got != value {
						t.Fatalf("%s=%d want %d err=%v", name, got, value, err)
					}
				}
			}
		})
	}
}

func TestSchemaScriptLiteralAndRollback(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.migrate(Schema + `-- comment; ignored
 INSERT INTO meta VALUES('old','a;b');`); err != nil {
		t.Fatal(err)
	}
	if err := d.migrate(`UPDATE meta SET v='bad'; INVALID SQL;`); err == nil {
		t.Fatal("invalid SQL accepted")
	}
	var got string
	if err := d.QueryRow(`SELECT v FROM meta WHERE k='old'`).Scan(&got); err != nil || got != "a;b" {
		t.Fatalf("history=%q err=%v", got, err)
	}
}
