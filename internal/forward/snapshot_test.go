package forward

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSnapshotDuringPinnedWrite(t *testing.T) {
	ctx := t.Context()
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	seed, err := New(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := recoveryRule()
	r.Enabled = false
	r.Policy = &Policy{Mode: "allowlist", CIDRs: []string{"192.0.2.1"}}
	r, err = seed.Create(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = seed.ConfigureMeter(time.UTC); err != nil {
		t.Fatal(err)
	}
	if err = seed.meter.Sample(ctx, map[int64]Usage{r.ID: {Up: 42}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	fail := true
	s, err := New(db, NftApplyFunc(func(ctx context.Context, _ string) error {
		if !fail {
			return nil
		}
		close(entered)
		select {
		case <-release:
			return errors.New("nft failed")
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot(); len(got.Rules) != 1 || got.Syncing {
		t.Fatal(got)
	}
	if err = s.ConfigureMeter(time.UTC); err != nil {
		t.Fatal(err)
	}
	fail = false
	if err = s.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	fail = true
	done := make(chan error, 1)
	go func() { done <- s.SetEnabled(ctx, r.ID, true) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("apply did not start")
	}
	if db.Stats().InUse != 1 {
		t.Fatal("writer must own only connection")
	}
	read := make(chan Snapshot, 1)
	go func() {
		rows, e := s.List(ctx)
		if e != nil || len(rows) != 1 {
			t.Error(rows, e)
			return
		}
		rows[0].Policy.CIDRs[0] = "changed"
		delete(s.Summary(), r.ID)
		read <- s.Snapshot()
	}()
	select {
	case v := <-read:
		if !v.Syncing || v.Applied || len(v.Rules) != 1 || v.Rules[0].Enabled || v.Rules[0].Policy.CIDRs[0] == "changed" || v.Stats[r.ID].Total.Up != 42 {
			t.Fatal(v)
		}
	case <-time.After(time.Second):
		t.Fatal("read waited for nft or SQLite")
	}
	release <- struct{}{}
	if err = <-done; !errors.Is(err, ErrApply) {
		t.Fatal(err)
	}
	if v := s.Snapshot(); v.Syncing || v.Applied || v.Rules[0].Enabled {
		t.Fatal(v)
	}
	fail = false
	if err = s.RefreshDNS(ctx); err != nil {
		t.Fatal(err)
	}
	if v := s.Snapshot(); v.Syncing || !v.Applied || v.Rules[0].Enabled {
		t.Fatal(v)
	}
	if err = s.SetEnabled(ctx, r.ID, true); err != nil {
		t.Fatal(err)
	}
	if v := s.Snapshot(); v.Syncing || !v.Applied || !v.Rules[0].Enabled {
		t.Fatal(v)
	}
}
