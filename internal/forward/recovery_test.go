package forward

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func recoveryRule() Rule {
	return Rule{Protocol: "tcp", ListenIP: "0.0.0.0", ListenPort: 19999, TargetIP: "192.0.2.11", TargetPort: 8080, Enabled: true}
}

func TestQuarantineAndRepair(t *testing.T) {
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	a := &capApply{}
	s, e := New(db, a)
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.Create(ctx, recoveryRule())
	if e != nil {
		t.Fatal(e)
	}
	good := recoveryRule()
	good.ListenPort++
	if _, e = s.Create(ctx, good); e != nil {
		t.Fatal(e)
	}
	for _, bad := range []string{`{`, `null`, `{"mode":"allowlist"}`, `{"mode":null}`, `{"mode":"allowlist","mode":"all"}`, `{"mod":"allowlist"}`} {
		if _, e = db.Exec(`UPDATE sbx_forward SET policy=?,target_ip='bad.invalid' WHERE id=?`, bad, r.ID); e != nil {
			t.Fatal(e)
		}
		if e = s.Restore(ctx); e != nil || !s.Ready() || strings.Contains(a.script, "19999") || !strings.Contains(a.script, "20000") {
			t.Fatal(e, a.script)
		}
		rs, e := s.List(ctx)
		if e != nil || !rs[0].PolicyInvalid || rs[0].Enabled || rs[0].Policy != nil {
			t.Fatal(rs, e)
		}
		if !errors.Is(s.SetEnabled(ctx, r.ID, true), ErrInvalid) {
			t.Fatal("enabled invalid rule")
		}
		if _, e = s.Update(ctx, r); !errors.Is(e, ErrInvalid) {
			t.Fatal("implicit repair", e)
		}
	}
	r.Policy = &Policy{Mode: "allowlist", CIDRs: []string{"192.0.2.20"}}
	if _, e = s.Update(ctx, r); e != nil || strings.Contains(a.script, "19999") {
		t.Fatal("repair must stay disabled", e)
	}
	if e = s.SetEnabled(ctx, r.ID, true); e != nil || !strings.Contains(a.script, "!= @src1 drop") {
		t.Fatal(e, a.script)
	}
	if _, e = db.Exec(`UPDATE sbx_forward SET policy='broken' WHERE id=?`, r.ID); e != nil {
		t.Fatal(e)
	}
	if e = s.Delete(ctx, r.ID); e != nil {
		t.Fatal(e)
	}
}

func TestDeferredCommitFailureReplay(t *testing.T) {
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	calls := 0
	s, e := New(db, NftApplyFunc(func(_ context.Context, script string) error {
		calls++
		if calls == 2 {
			return errors.New("restore failed")
		}
		if (calls == 3 || calls == 5) && strings.Contains(script, "dnat to") {
			t.Fatal("uncommitted row replayed")
		}
		return nil
	}))
	if e != nil {
		t.Fatal(e)
	}
	_, e = db.Exec(`PRAGMA foreign_keys=ON;
 CREATE TABLE parent(id INTEGER PRIMARY KEY);
 CREATE TABLE child(id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER commit_failure AFTER INSERT ON sbx_forward BEGIN INSERT INTO child VALUES(1); END;`)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Create(ctx, recoveryRule()); !errors.Is(e, ErrApply) || s.Ready() || calls != 2 {
		t.Fatal(e, calls)
	}
	restart, e := New(db, s.apply)
	if e != nil || restart.Ready() {
		t.Fatal("pending missing", e)
	}
	if e = restart.RefreshDNS(ctx); e != nil || calls != 3 || !restart.Ready() {
		t.Fatal(e, calls)
	}
	if _, e = restart.Create(ctx, recoveryRule()); e == nil || errors.Is(e, ErrApply) || !restart.Ready() {
		t.Fatal(e)
	}
	if rs, e := restart.List(ctx); e != nil || len(rs) != 0 {
		t.Fatal(rs, e)
	}
}

func TestSocketSnapshot(t *testing.T) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	a := l.Addr().(*net.TCPAddr)
	table, e := readSockets("tcp")
	if e != nil {
		t.Fatal(e)
	}
	for _, ip := range table[a.Port] {
		if ip.Equal(a.IP) {
			return
		}
	}
	t.Fatal("missing listener", a)
}

func TestRetryUsesAppliedDNS(t *testing.T) {
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	calls := 0
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	s, err := New(db, NftApplyFunc(func(_ context.Context, script string) error {
		calls++
		if calls == 2 {
			return errors.New("ambiguous nft timeout")
		}
		if !strings.Contains(script, "192.0.2.31:8080") {
			t.Fatal(script)
		}
		if calls == 3 {
			cancel()
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	s.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		if calls > 0 {
			return nil, errors.New("DNS outage")
		}
		return []netip.Addr{netip.MustParseAddr("192.0.2.31")}, nil
	}
	r := recoveryRule()
	r.TargetIP = "test.example"
	r, err = s.Create(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, r.ID); !errors.Is(err, ErrApply) || s.Ready() {
		t.Fatal(err)
	}
	s.runDNS(ctx, time.Millisecond)
	if calls != 3 {
		t.Fatal(calls)
	}
	if err = s.RefreshDNS(t.Context()); err != nil || !s.Ready() {
		t.Fatal(err)
	}
}
