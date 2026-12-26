package forward

import (
	"slices"
	"testing"
	"time"
)

func TestMeterLifecycle(t *testing.T) {
	ctx := t.Context()
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	now := time.Date(2026, 12, 31, 15, 59, 59, 0, time.UTC)
	open := func() *Meter {
		m, err := NewMeter(db, time.FixedZone("UTC+8", 8*3600))
		if err != nil {
			t.Fatal(err)
		}
		m.now = func() time.Time { return now }
		return m
	}
	m := open()
	sample := func(c map[int64]Usage) {
		t.Helper()
		if err := m.Sample(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want Stats) {
		t.Helper()
		s, err := m.Stats(ctx)
		if err != nil || s[1] != want {
			t.Fatalf("got %+v err %v want %+v", s[1], err, want)
		}
	}
	history := func(id int64, want ...Day) {
		t.Helper()
		days, err := m.History(ctx, id)
		if err != nil || !slices.Equal(days, want) {
			t.Fatalf("got %+v err %v want %+v", days, err, want)
		}
	}
	sample(map[int64]Usage{1: {10, 20}, 2: {2, 3}})
	now = now.Add(2 * time.Second)
	sample(map[int64]Usage{1: {14, 28}})
	want := Stats{Today: Usage{4, 8}, Yesterday: Usage{10, 20}, Total: Usage{14, 28}, RateUp: 2, RateDown: 4}
	check(want)
	m = open()
	want.RateUp, want.RateDown = 0, 0
	check(want)
	sample(map[int64]Usage{1: {14, 28}})
	check(want)
	sample(nil)
	sample(map[int64]Usage{1: {2, 31}})
	history(0, Day{"2027-01-01", 6, 11}, Day{"2026-12-31", 12, 23})
	history(1, Day{"2027-01-01", 6, 11}, Day{"2026-12-31", 10, 20})
	if err := m.Reset(ctx, 0); err == nil {
		t.Fatal("aggregate reset allowed")
	}
	if err := m.Reset(ctx, 1); err != nil {
		t.Fatal(err)
	}
	check(Stats{})
	history(1)
	history(0, Day{"2026-12-31", 2, 3})
	m = open()
	sample(map[int64]Usage{1: {4, 35}})
	history(1, Day{"2027-01-01", 2, 4})
	now = now.AddDate(0, 0, 179)
	sample(nil)
	history(0, Day{"2027-01-01", 2, 4}, Day{"2026-12-31", 2, 3})
	now = now.AddDate(0, 0, 1)
	sample(nil)
	history(0, Day{"2027-01-01", 2, 4}, Day{"2026-12-31", 2, 3})
	check(Stats{Total: Usage{2, 4}})
}

func TestMeterAtomicSample(t *testing.T) {
	ctx := t.Context()
	db := dbForTest(t)
	m, err := NewMeter(db, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TRIGGER fail_day BEFORE INSERT ON sbx_forward_daily BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	c := map[int64]Usage{1: {1, 2}}
	if m.Sample(ctx, c) == nil {
		t.Fatal("expected write failure")
	}
	if s, err := m.Stats(ctx); err != nil || len(s) != 0 {
		t.Fatal(s, err)
	}
	if _, err = db.Exec(`DROP TRIGGER fail_day`); err != nil {
		t.Fatal(err)
	}
	if err = m.Sample(ctx, c); err != nil {
		t.Fatal(err)
	}
	if s, err := m.Stats(ctx); err != nil || s[1].Total != c[1] {
		t.Fatal(s, err)
	}
}
