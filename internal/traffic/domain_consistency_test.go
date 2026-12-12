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

func TestRetentionDeletesOneBoundedBatchOutsideCollectLock(t *testing.T) {
	env := newEnv(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := acquireCollectFileLock(ctx, env.cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := env.db.ExecContext(ctx, `WITH RECURSIVE ids(i) AS
    (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i < ?)
INSERT INTO domain_daily(day,scope,domain) SELECT '2020-01-01','node:1',printf('%04d',i) FROM ids`, domainPurgeBatchSize+1); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(ctx, `INSERT INTO domain_daily(day,scope,domain) VALUES('2020-01-02','node:1','boundary.example')`); err != nil {
		t.Fatal(err)
	}
	maintenance := env.db.MaintenanceDB()
	defer maintenance.Close()
	for i, wantMore := range []bool{true, false} {
		more, err := purgeDomainsBatch(ctx, maintenance, "2020-01-02")
		if err != nil || more != wantMore {
			t.Fatalf("retention batch %d: more=%v err=%v", i, more, err)
		}
		var old int
		if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_daily WHERE day='2020-01-01'`).Scan(&old); err != nil || old != 1-i {
			t.Fatalf("retention batch %d: old=%d err=%v", i, old, err)
		}
	}
	var kept int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_daily`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("boundary row was deleted: %d %v", kept, err)
	}
}
