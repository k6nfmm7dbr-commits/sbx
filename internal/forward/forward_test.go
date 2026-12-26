package forward

import (
	"context"
	"database/sql"
	"errors"
	_ "modernc.org/sqlite"
	"testing"
)

func dbForTest(t *testing.T) *sql.DB {
	d, e := sql.Open("sqlite", ":memory:")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

type capApply struct {
	n      int
	script string
}

func (a *capApply) Apply(_ context.Context, r []Rule) error {
	a.n++
	a.script = RenderNFT(r)
	return nil
}
func TestValidationAndConflict(t *testing.T) {
	if Validate(Rule{Protocol: "tcp", ListenIP: "1.1.1.1", ListenPort: 1, TargetIP: "::1", TargetPort: 2}) == nil {
		t.Fatal("family mismatch")
	}
	a := &capApply{}
	s, _ := New(dbForTest(t), a)
	_, e := s.Create(context.Background(), Rule{Protocol: "TCP", ListenIP: "0.0.0.0", ListenPort: 80, TargetIP: "10.0.0.2", TargetPort: 8080, Enabled: true})
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.Create(context.Background(), Rule{Protocol: "tcp", ListenIP: "192.0.2.1", ListenPort: 80, TargetIP: "10.0.0.3", TargetPort: 8080, Enabled: true})
	if !errors.Is(e, ErrConflict) || r.ID != 0 {
		t.Fatalf("conflict: %v", e)
	}
}
func TestCRUDAndRender(t *testing.T) {
	a := &capApply{}
	s, e := New(dbForTest(t), a)
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.Create(context.Background(), Rule{Protocol: "udp", ListenIP: "::", ListenPort: 53, TargetIP: "2001:db8::2", TargetPort: 5353})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetEnabled(context.Background(), r.ID, true); e != nil {
		t.Fatal(e)
	}
	xs, _ := s.List(context.Background())
	if len(xs) != 1 || !xs[0].Enabled {
		t.Fatal(xs)
	}
	if !contains(a.script, "udp dport 53") || !contains(a.script, "2001:db8::2") {
		t.Fatal(a.script)
	}
	if e = s.Delete(context.Background(), r.ID); e != nil {
		t.Fatal(e)
	}
}
func contains(s, x string) bool {
	return len(s) >= len(x) && func() bool {
		for i := 0; i+len(x) <= len(s); i++ {
			if s[i:i+len(x)] == x {
				return true
			}
		}
		return false
	}()
}

func TestAtomicForwardLifecycle(t *testing.T) {
	ctx := context.Background()
	bad := false
	calls := 0
	s, e := New(dbForTest(t), NftApplyFunc(func(ctx context.Context, script string) error {
		calls++
		if bad {
			return errors.New("fixture")
		}
		return nil
	}))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Restore(ctx); e != nil || calls != 1 {
		t.Fatal("empty restore must remove stale rules")
	}
	r := Rule{Protocol: "tcp+udp", ListenIP: "0.0.0.0", ListenPort: 20012, TargetIP: "192.0.2.3", TargetPort: 20001, Enabled: true}
	r, e = s.Create(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	dup := r
	dup.Protocol = "udp"
	if _, e = s.Create(ctx, dup); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	if e = s.CheckCandidate(ctx, []byte(`[{"id":1,"type":"socks","port":20012}]`)); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	if !errors.Is(SystemGuard(20012, "unused")([]Rule{r}), ErrConflict) {
		t.Fatal("management port not reserved")
	}
	bad = true
	if s.Delete(ctx, r.ID) == nil || s.SetEnabled(ctx, r.ID, false) == nil {
		t.Fatal("accepted nft failure")
	}
	r.TargetPort++
	if _, e = s.Update(ctx, r); e == nil {
		t.Fatal("accepted update")
	}
	rs, e := s.List(ctx)
	if e != nil || len(rs) != 1 || !rs[0].Enabled || rs[0].TargetPort != 20001 {
		t.Fatal(rs, e)
	}
	if s.Restore(ctx) == nil || s.Ready() {
		t.Fatal("false readiness")
	}
	bad = false
	if s.Restore(ctx) != nil || !s.Ready() {
		t.Fatal("failed recovery")
	}
}
