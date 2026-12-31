package traffic

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
)

// Commit a writer immediately before the second report SELECT (the first
// query's domain rows have been consumed and its snapshot established).
type betweenDomainQueries struct {
	*sql.Tx
	write func()
}

func (q *betweenDomainQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.write != nil {
		q.write()
		q.write = nil
	}
	return q.Tx.QueryRowContext(ctx, query, args...)
}

func TestDomainReportUsesOneWALSnapshot(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writer := db.MaintenanceDB()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const day, scope = "2026-11-20", "node:1"
	write := func(pool *sql.DB, total, domain int64) {
		t.Helper()
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `INSERT INTO daily(day,scope,rx) VALUES(?,?,?)
ON CONFLICT(day,scope) DO UPDATE SET rx=excluded.rx`, day, scope, total); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO domain_daily(day,scope,domain,rx) VALUES(?,?,'one.example',?)
ON CONFLICT(day,scope,domain) DO UPDATE SET rx=excluded.rx`, day, scope, domain); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	write(db.DB, 100, 50)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	interleaved := false
	rows, total, classified, err := queryDomainReport(ctx, &betweenDomainQueries{Tx: tx, write: func() {
		write(writer, 200, 120)
		interleaved = true
	}}, day, day, scope, 1)
	if !interleaved || err != nil || len(rows) != 1 || rows[0].Total != 50 || total != 100 || classified != 50 {
		t.Fatalf("mixed read snapshot: rows=%v, total=%d, classified=%d, err=%v", rows, total, classified, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, total, classified, err = DomainReport(ctx, db.DB, day, day, scope, 1)
	if err != nil || len(rows) != 1 || rows[0].Total != 120 || total != 200 || classified != 120 {
		t.Fatalf("new snapshot missing committed changes: %v %d %d %v", rows, total, classified, err)
	}
}

func TestOldHistorySurvivesTickAndReopen(t *testing.T) {
	e := newEnv(t, 2)
	for _, q := range []string{
		`INSERT INTO samples(ts,scope,rx,duration_ms) VALUES(123,'node:1',42,2000)`,
		`INSERT INTO domain_daily(day,scope,domain,rx) VALUES('2010-12-31','node:1','old.example',42)`,
		`INSERT INTO daily(day,scope,rx) VALUES('2010-12-31','node:1',42)`,
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.push(map[string][2]int64{"sbx_n1_i": {100, 1}, "sbx_n1_o": {200, 2}})
	e.tickOK()
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(e.cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"samples WHERE ts=123", "domain_daily WHERE day='2010-12-31'", "daily WHERE day='2010-12-31'"} {
		var rx int
		if err := db.QueryRow("SELECT rx FROM " + q).Scan(&rx); err != nil || rx != 42 {
			t.Fatalf("%s: %d %v", q, rx, err)
		}
	}
}

func TestKeepConcurrentSample(t *testing.T) {
	e := newEnv(t, 2)
	e.push(map[string][2]int64{"sbx_n1_i": {100, 10}, "sbx_n1_o": {50, 5}})
	e.tickOK()
	e.advance(2000)
	ts := e.now().Unix()
	if _, err := e.db.Exec(`INSERT INTO samples(ts,scope,rx,duration_ms) VALUES(?,'node:1',42,500)`, ts); err != nil {
		t.Fatal(err)
	}
	e.push(map[string][2]int64{"sbx_n1_i": {150, 15}, "sbx_n1_o": {75, 8}})
	e.tickOK()
	var count int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM samples WHERE ts>=? AND scope='node:1'", ts).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}
