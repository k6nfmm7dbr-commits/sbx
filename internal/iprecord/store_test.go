package iprecord

import (
	"context"
	"database/sql"
	_ "modernc.org/sqlite"
	"path/filepath"
	"testing"
)

func TestIPRecordLifecycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data.db")
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	open := func() Store {
		db, e := sql.Open("sqlite", path)
		check(e)
		t.Cleanup(func() { db.Close() })
		s := Store{DB: db}
		check(s.Init(ctx))
		return s
	}
	s := open()
	c, e := s.Config(ctx)
	check(e)
	if c.Enabled || c.Telegram {
		t.Fatal(c)
	}
	x := Entry{Kind: "node", Source: 1, IP: "::ffff:192.0.2.5", Province: "浙江"}
	y := x
	y.Kind = "forward"
	if _, e = s.Sample(ctx, c, 10, []Entry{x}); e != sql.ErrNoRows {
		t.Fatal(e)
	}
	c.Enabled = true
	check(s.Configure(ctx, c))
	c, e = s.Config(ctx)
	check(e)
	sample := func(now int64, want int, items ...Entry) {
		t.Helper()
		a, e := s.Sample(ctx, c, now, items)
		check(e)
		if len(a) != want {
			t.Fatal(a)
		}
	}
	sample(30, 2, x, y, x)
	sample(60, 0, x)
	sample(90, 0)
	sample(120, 0, x)
	sample(900, 0, x)
	rows, _, e := s.Page(ctx, 0, true, "node")
	check(e)
	if len(rows) != 1 || rows[0].Seconds != 30 || rows[0].IP != "192.0.2.5" || rows[0].First != 30 || rows[0].Last != 900 {
		t.Fatal(rows)
	}
	check(s.Review(ctx, rows[0].ID, "家庭", ""))
	if s.Review(ctx, rows[0].ID, "覆盖", "") != sql.ErrNoRows {
		t.Fatal("stale note")
	}
	old := c
	c.Enabled = false
	check(s.Configure(ctx, c))
	if _, e = s.Sample(ctx, old, 930, []Entry{x}); e != sql.ErrNoRows {
		t.Fatal(e)
	}
	check(s.Close())
	s = open()
	rows, _, e = s.Page(ctx, 0, false, "node")
	check(e)
	if len(rows) != 1 || rows[0].Note != "家庭" || rows[0].New {
		t.Fatal(rows)
	}
	rows, _, e = s.Page(ctx, 0, true, "")
	check(e)
	if len(rows) != 1 || rows[0].Kind != "forward" {
		t.Fatal(rows)
	}
}
