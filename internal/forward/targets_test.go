package forward

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestTargetBatch(t *testing.T) {
	var batches []string
	reject := 0
	a := trackedApply{meter: &Meter{}, applier: NftApplyFunc(func(_ context.Context, script string) error {
		batches = append(batches, script)
		if reject > 0 {
			reject--
			return errors.New("missing chain")
		}
		return nil
	})}
	rs := []Rule{
		{ID: 1, Enabled: true, ListenIP: "192.0.2.1", ListenPort: 443, Protocol: "tcp+udp", TargetIP: "192.0.2.10", TargetPort: 8443, Policy: &Policy{MaxIPs: 3}},
		{ID: 2, Enabled: true, ListenIP: "192.0.2.2", ListenPort: 443, Protocol: "tcp", TargetIP: "192.0.2.11", TargetPort: 8443, Policy: &Policy{MaxIPs: 4}},
		{ID: 3, Enabled: true, ListenIP: "2001:db8::1", ListenPort: 443, Protocol: "udp", TargetIP: "2001:db8::2", TargetPort: 8443},
	}
	apply := func() string {
		t.Helper()
		if err := a.Apply(t.Context(), rs); err != nil {
			t.Fatal(err)
		}
		return batches[len(batches)-1]
	}
	require := func(script string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(script, part) {
				t.Fatalf("missing %q: %s", part, script)
			}
		}
	}
	require(apply(), "fib daddr type local ip daddr 192.0.2.1 tcp dport 443 jump pre1", "ct status dnat ct original proto-dst 443 jump post1", "jump match2", "update @users2")
	rs[0].TargetIP = "192.0.2.12"
	rs[0].ResolvedIP = rs[0].TargetIP
	rs[2].TargetIP = "2001:db8::3"
	delta := apply()
	if len(batches) != 2 || strings.Count(delta, "flush chain") != 8 {
		t.Fatal(batches)
	}
	for _, bad := range []string{"table ", "users", "match2", "pre2", "post2", "add counter", "192.0.2.11", "transit"} {
		if strings.Contains(delta, bad) {
			t.Fatal(delta)
		}
	}
	require(delta, "dnat to [2001:db8::3]:8443", "ip6 daddr 2001:db8::3 udp dport 8443 counter masquerade", "ct status dnat ct direction reply ct original proto-dst 443 ip saddr 192.0.2.12 tcp sport 8443 ct original ip daddr 192.0.2.1 counter name down1 accept", "ip daddr 192.0.2.12 udp dport 8443 ct original ip daddr 192.0.2.1 goto gate1", "counter name up3")
	reject = 1
	rs[2].TargetIP = "2001:db8::4"
	full := apply()
	if len(batches) != 4 || strings.Contains(full, "set inet sbx_gate users2") {
		t.Fatal(batches)
	}
	require(full, "delete table ip sbx_forward", "flush chain inet sbx_meter transit", "update @users2", "[2001:db8::4]:8443")
	rs[0].TargetPort++
	rs[0].TargetIP = "192.0.2.13"
	require(apply(), "delete table ip sbx_forward", "192.0.2.13:8444")
	reject = 3
	rs[2].TargetIP = "2001:db8::5"
	if a.Apply(t.Context(), rs) == nil || a.previous != nil {
		t.Fatal("uncertain state reused")
	}
	require(apply(), "delete table inet sbx_gate")
}

func TestUnresolvedOnline(t *testing.T) {
	r := Rule{ID: 1, Enabled: true, ListenIP: "0.0.0.0", ListenPort: 443, Protocol: "tcp", TargetIP: "test.example", TargetPort: 8443}
	if rows, err := readOnline(t.Context(), []Rule{r}, "not-present"); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	r.ResolvedIP = "broken"
	if _, err := readOnline(t.Context(), []Rule{r}, "not-present"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
