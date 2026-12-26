package forward

import (
	"context"
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const onlineTCP = "ipv4 2 tcp 6 120 ESTABLISHED src=192.0.2.5 dst=192.0.2.1 sport=40000 dport=443 packets=2 bytes=82 src=10.0.0.1 dst=10.0.0.2 sport=8443 dport=40001 [ASSURED] use=1"
const onlineUDP6 = "udp 17 50 src=2001:db8::1 dst=2001:db8::2 sport=33 dport=443 src=2001:db8::3 dst=2001:db8::1 sport=443 dport=33"

func TestOnlineTuples(t *testing.T) {
	r := Rule{ID: 1, Enabled: true, Protocol: "tcp+udp", ListenIP: "192.0.2.1", ListenPort: 443, TargetIP: "10.0.0.1", TargetPort: 8443}
	udp := strings.Replace(onlineTCP, "tcp 6 120 ESTABLISHED", "udp 17 80", 1)
	lines := []string{onlineTCP, udp, udp + " [UNREPLIED]", strings.ReplaceAll(onlineTCP, "40000", "40555"), onlineUDP6}
	for _, pair := range [][2]string{{"ESTABLISHED", "TIME_WAIT"}, {"dst=192.0.2.1", "dst=192.0.2.9"}, {"dport=443", "dport=444"}, {"10.0.0.1", "10.0.0.9"}, {"sport=8443", "sport=443"}, {"dport=40001", ""}, {"10.0.0.2", "::1"}} {
		lines = append(lines, strings.ReplaceAll(onlineTCP, pair[0], pair[1]))
	}
	path := filepath.Join(t.TempDir(), "nf_conntrack")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	disabled := r
	disabled.ID = 2
	disabled.Enabled = false
	got, err := readOnline(t.Context(), []Rule{r, disabled}, path)
	if err != nil || len(got) != 1 || len(got[1]) != 1 || got[1][0] != (OnlineIP{IP: "192.0.2.5", TCP: 2, UDP: 1}) {
		t.Fatalf("%v %v", got, err)
	}
	if _, _, ok := onlineFlow(strings.ReplaceAll(onlineUDP6, "::2", "::3")); ok {
		t.Fatal("not DNAT")
	}
	cidrs, err := geo.CIDRs([]string{"北京"})
	if err != nil || len(cidrs) == 0 || geo.LookupProvince(netip.MustParsePrefix(cidrs[0]).Addr().String()) != "北京" {
		t.Fatal("province")
	}
}

func TestOnlineFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	cmd := filepath.Join(dir, "conntrack")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\n[ \"$*\" = '-L -f ipv6' ] || exit 1\necho '"+onlineUDP6+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "missing")
	rules := []Rule{{ID: 3, Enabled: true, Protocol: "udp", ListenIP: "::", ListenPort: 443, TargetIP: "2001:db8::3", TargetPort: 443}}
	got, err := readOnline(t.Context(), rules, path)
	if err != nil || len(got[3]) != 1 || got[3][0] != (OnlineIP{IP: "2001:db8::1", UDP: 1}) {
		t.Fatalf("%v %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadOnline(ctx, rules); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := readOnline(t.Context(), rules, path); err == nil {
		t.Fatal("missing command")
	}
}
