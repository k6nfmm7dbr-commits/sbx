package forward

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDomainLifecycle(t *testing.T) {
	ctx := t.Context()
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	a := &capApply{}
	s, err := New(db, a)
	if err != nil {
		t.Fatal(err)
	}
	r := Rule{Protocol: "tcp", ListenIP: "192.0.2.1", ListenPort: 443, TargetIP: "Gate.Example.", TargetPort: 8443, Enabled: true, ResolvedIP: "1.1.1.1", Policy: &Policy{Mode: "allowlist", CIDRs: []string{"192.0.2.5"}}}
	for _, h := range []string{"", "x;flush ruleset", "a\nb", "a..b", "-bad.example", "x.example:123", "http://example", "foo_.bar", "999.999.1.1", strings.Repeat("a", 64) + ".example"} {
		bad := r
		bad.TargetIP = h
		if Validate(bad) == nil {
			t.Fatal(h)
		}
	}
	answers := []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("224.0.0.1"), netip.MustParseAddr("10.0.0.1")}
	s.lookup = func(ctx context.Context, n, h string) ([]netip.Addr, error) {
		if n != "ip4" {
			t.Fatal(n)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("no deadline")
		}
		if !s.mu.TryLock() {
			t.Fatal("DNS under lock")
		}
		s.mu.Unlock()
		if db.Stats().InUse != 0 {
			t.Fatal("DNS in transaction")
		}
		return answers, nil
	}
	r, err = s.Create(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.List(ctx)
	if err != nil || len(rows) != 1 || rows[0].TargetIP != "Gate.Example." || rows[0].ResolvedIP != "10.0.0.1" || strings.Contains(a.script, "Gate") || !strings.Contains(a.script, "10.0.0.1:8443") {
		t.Fatal(rows, a.script, err)
	}
	path := filepath.Join(t.TempDir(), "conn")
	if err = os.WriteFile(path, []byte(onlineTCP), 0600); err != nil {
		t.Fatal(err)
	}
	online, err := readOnline(ctx, rows, path)
	if err != nil || len(online[r.ID]) != 1 {
		t.Fatal(online, err)
	}
	if err = s.RefreshDNS(ctx); err != nil || a.n != 1 {
		t.Fatal(err, a.n)
	}
	answers = answers[:2]
	r.TargetIP = "other.example"
	if _, err = s.Update(ctx, r); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if s.RefreshDNS(ctx) == nil || a.n != 1 || !s.Ready() {
		t.Fatal("bad lookup changed rules")
	}
	restart, err := New(db, a)
	if err != nil {
		t.Fatal(err)
	}
	restart.lookup = s.lookup
	if restart.Restore(ctx) == nil || restart.Ready() || a.n != 1 {
		t.Fatal("startup DNS failure")
	}
	answers = []netip.Addr{netip.MustParseAddr("10.0.0.2")}
	if err = restart.RefreshDNS(ctx); err != nil || !restart.Ready() || !strings.Contains(a.script, "10.0.0.2:8443") {
		t.Fatal(err, a.script)
	}
	answers[0] = netip.MustParseAddr("10.0.0.3")
	if err = restart.RefreshDNS(ctx); err != nil || !strings.Contains(a.script, "10.0.0.3:8443") {
		t.Fatal(err, a.script)
	}
}

func TestDomainTimeoutAndIPv6(t *testing.T) {
	a := &capApply{}
	s, err := New(dbForTest(t), a)
	if err != nil {
		t.Fatal(err)
	}
	r := Rule{Protocol: "udp", ListenIP: "::", ListenPort: 53, TargetIP: "test.example", TargetPort: 5353}
	s.lookup = func(ctx context.Context, n, h string) ([]netip.Addr, error) { <-ctx.Done(); return nil, ctx.Err() }
	r, err = s.Create(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err = s.SetEnabled(ctx, r.ID, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	s.lookup = func(ctx context.Context, n, h string) ([]netip.Addr, error) {
		if n != "ip6" {
			t.Fatal(n)
		}
		return []netip.Addr{netip.MustParseAddr("2001:db8::2")}, nil
	}
	if err = s.SetEnabled(t.Context(), r.ID, true); err != nil || !strings.Contains(a.script, "[2001:db8::2]:5353") {
		t.Fatal(err, a.script)
	}
}

func TestRefreshSharedTargets(t *testing.T) {
	ctx := t.Context()
	a := &capApply{}
	s, e := New(dbForTest(t), a)
	if e != nil {
		t.Fatal(e)
	}
	next := "192.0.2.1"
	fail := false
	s.lookup = func(_ context.Context, network, h string) ([]netip.Addr, error) {
		if fail && h == "b.test" {
			return nil, errors.New("offline")
		}
		return []netip.Addr{netip.MustParseAddr(next)}, nil
	}
	for i, h := range []string{"a.test", "a.test", "b.test", "192.0.2.10"} {
		r := recoveryRule()
		r.ListenPort += i
		r.TargetIP = h
		if _, e = s.Create(ctx, r); e != nil {
			t.Fatal(e)
		}
	}
	if s.RefreshRuleDNS(ctx, 4) == nil {
		t.Fatal("literal IP refresh")
	}
	if !errors.Is(s.RefreshRuleDNS(ctx, 999), ErrNotFound) {
		t.Fatal("missing id")
	}
	before := a.n
	next = "192.0.2.2"
	fail = true
	if e = s.RefreshRuleDNS(ctx, 1); e != nil {
		t.Fatal(e)
	}
	rows := s.Snapshot().Rules
	if rows[0].ResolvedIP != next || rows[1].ResolvedIP != next || rows[2].ResolvedIP != "192.0.2.1" || a.n != before+1 {
		t.Fatal(rows)
	}
	if e = s.RefreshRuleDNS(ctx, 1); e != nil || a.n != before+1 {
		t.Fatal(e, a.n)
	}
	next = "192.0.2.3"
	if s.pollDNS(ctx, 0) == nil {
		t.Fatal("missing retry signal")
	}
	rows = s.Snapshot().Rules
	if rows[0].ResolvedIP != next || rows[2].ResolvedIP != "192.0.2.1" || !s.Ready() {
		t.Fatal(rows)
	}
}
