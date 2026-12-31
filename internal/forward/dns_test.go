package forward

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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
	if err = restart.Restore(ctx); err != nil || !restart.Ready() || a.n != 2 || !strings.Contains(a.script, "10.0.0.1:8443") {
		t.Fatal("startup fallback", err, a.script)
	}
	if got := restart.Snapshot().Rules[0]; got.DNSStatus != "stale" || !got.Enabled || got.ResolvedIP != "10.0.0.1" {
		t.Fatal(got)
	}
	if !errors.Is(restart.RefreshRuleDNS(ctx, r.ID), ErrInvalid) {
		t.Fatal("manual fallback reported success")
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

func TestDNSColdIsolationExpiryAndRecovery(t *testing.T) {
	ctx := t.Context()
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	a := &capApply{}
	seed, e := New(db, a)
	if e != nil {
		t.Fatal(e)
	}
	ip := netip.MustParseAddr("192.0.2.55")
	seed.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{ip}, nil }
	r := recoveryRule()
	r.TargetIP = "down.example"
	r, e = seed.Create(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	good := recoveryRule()
	good.ListenPort++
	if _, e = seed.Create(ctx, good); e != nil {
		t.Fatal(e)
	}
	offline := func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("offline") }
	var s *Store
	for _, bad := range []struct {
		ip    string
		stamp time.Time
	}{{ip.String(), time.Now().Add(-dnsMaxAge)}, {ip.String(), time.Now().Add(time.Hour)}, {"::1", time.Now()}, {"0.0.0.0", time.Now()}, {"garbage", time.Now()}} {
		if _, e = db.Exec(`UPDATE sbx_forward_dns SET ip=?,success=?`, bad.ip, bad.stamp.UnixMilli()); e != nil {
			t.Fatal(e)
		}
		s, e = New(db, a)
		if e != nil {
			t.Fatal(e)
		}
		s.lookup = offline
		if e = s.Restore(ctx); e != nil || !s.Ready() || strings.Contains(a.script, "19999") || !strings.Contains(a.script, "20000") {
			t.Fatal(e, a.script)
		}
		if got := s.Snapshot().Rules[0]; !got.Enabled || got.DNSStatus != "unresolved" || got.ResolvedIP != "" {
			t.Fatal(got)
		}
	}
	good.ListenPort++
	added, e := s.Create(ctx, good)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Delete(ctx, added.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Update(ctx, r); !errors.Is(e, ErrInvalid) {
		t.Fatal(e)
	}
	s.lookup = seed.lookup
	if e = s.RefreshRuleDNS(ctx, r.ID); e != nil || !strings.Contains(a.script, "192.0.2.55:8080") || s.Snapshot().Rules[0].DNSStatus != "ok" {
		t.Fatal(e, a.script)
	}
	s.lookup = offline
	dup := r
	dup.ListenPort += 3
	if _, e = s.Create(ctx, dup); !errors.Is(e, ErrInvalid) {
		t.Fatal("cached write", e)
	}
	m := s.currentDNS()
	k := r.dnsKey()
	old := m[k]
	old.success = time.Now().Add(-dnsMaxAge)
	m[k] = old
	if e = s.RefreshRuleDNS(ctx, r.ID); !errors.Is(e, ErrInvalid) || !s.Ready() || strings.Contains(a.script, "19999") || s.Snapshot().Rules[0].DNSStatus != "unresolved" {
		t.Fatal(e, a.script)
	}
}

func TestDNSIndependentFamilyRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	s, e := New(dbForTest(t), nil)
	if e != nil {
		t.Fatal(e)
	}
	s.lookup = func(_ context.Context, n, h string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.0.2.55"), netip.MustParseAddr("2001:db8::1")}, nil
	}
	r := recoveryRule()
	r.TargetIP = "shared.example"
	if _, e = s.Create(ctx, r); e != nil {
		t.Fatal(e)
	}
	r.ListenIP = "::"
	r, e = s.Create(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	var count int
	s.lookup = func(c context.Context, n, h string) ([]netip.Addr, error) {
		if n != "ip6" {
			t.Error("healthy family retried early")
			return nil, nil
		}
		if _, ok := c.Deadline(); !ok {
			t.Error("missing deadline")
		}
		count++
		if count == 3 {
			cancel()
		}
		return nil, errors.New("offline")
	}
	if e = s.RefreshRuleDNS(ctx, r.ID); e == nil {
		t.Fatal("manual fallback")
	}
	k := r.dnsKey()
	a := s.currentDNS()[k]
	if a.due(dnsRetry).Sub(a.checked) != 2*time.Second {
		t.Fatal(a)
	}
	k.network = "ip4"
	a = s.currentDNS()[k]
	if a.due(dnsRetry).Sub(a.checked) != 5*time.Second {
		t.Fatal(a)
	}
	s.runDNS(ctx, 10*time.Millisecond)
	if count != 3 {
		t.Fatal(count)
	}
}

func TestDNSConcurrentDedupAndIndependentTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(Store)
		calls := make(chan string, 12)
		s.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			calls <- host
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != dnsTimeout {
				t.Error("shared timeout", deadline)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		key := dnsKey{"a.test", "ip4"}
		keys := map[dnsKey]bool{}
		for _, c := range "abcdefghi" {
			keys[dnsKey{string(c) + ".test", "ip4"}] = true
		}
		for i := 0; i < 3; i++ {
			go func() {
				if _, e := s.queryDNS(t.Context(), key, answer{}); !errors.Is(e, context.DeadlineExceeded) {
					t.Error(e)
				}
			}()
		}
		synctest.Wait()
		if len(calls) != 1 {
			t.Fatalf("got %d duplicate lookups", len(calls))
		}
		time.Sleep(dnsTimeout)
		synctest.Wait()
		if next, e := s.batch(t.Context(), keys, nil); !errors.Is(e, context.DeadlineExceeded) || len(next) != 9 || len(calls) != 10 {
			t.Fatal(e, len(next), len(calls))
		}
	})
}

func TestStartupResolvesWithinOneBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := dbForTest(t)
		s, e := New(db, &capApply{})
		if e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 20; i++ {
			_, e = db.Exec(`INSERT INTO sbx_forward(protocol,listen_ip,listen_port,target_ip,target_port,enabled) VALUES('tcp','0.0.0.0',?,?,443,1)`, 18000+i, fmt.Sprintf("edge%d.test", i))
			if e != nil {
				t.Fatal(e)
			}
		}
		s.lookup = func(ctx context.Context, _, _ string) ([]netip.Addr, error) { <-ctx.Done(); return nil, ctx.Err() }
		start := time.Now()
		if e = s.Restore(t.Context()); e != nil || !s.Ready() || time.Since(start) > dnsTimeout {
			t.Fatal(e, time.Since(start))
		}
		if len(s.Snapshot().Rules) != 20 {
			t.Fatal("lost rules")
		}
	})
}
