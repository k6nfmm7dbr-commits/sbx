package forward

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
)

// Only patch a known layout and only when addresses alone changed. The
// applier sees numeric targets; ResolvedIP may mirror the same address.
func changedTargets(old, next []Rule) []Rule {
	if len(old) != len(next) {
		return nil
	}
	var changed []Rule
	for i, r := range next {
		prev := old[i]
		if r.Enabled && prev.Enabled && prev.TargetIP != r.TargetIP {
			if netip.MustParseAddr(prev.TargetIP).Unmap().Is4() != netip.MustParseAddr(r.TargetIP).Unmap().Is4() {
				return nil
			}
			prev.TargetIP, prev.ResolvedIP = r.TargetIP, r.ResolvedIP
			changed = append(changed, r)
		}
		if !reflect.DeepEqual(prev, r) {
			return nil
		}
	}
	return changed
}

func (a *trackedApply) applyNFT(ctx context.Context, run NftApplyFunc, rs []Rule) error {
	for _, r := range rs {
		if r.Enabled {
			if _, err := netip.ParseAddr(r.TargetIP); err != nil || r.PolicyInvalid || Validate(r) != nil {
				return ErrInvalid
			}
		}
	}
	if changes := changedTargets(a.previous, rs); len(changes) > 0 {
		var b strings.Builder
		for _, r := range changes {
			writeNAT(&b, r, false)
			writeMatches(&b, r, false)
		}
		if err := run(ctx, b.String()); err == nil || ctx.Err() != nil {
			return err
		}
	}
	// Rebuild all dispatch chains atomically. Prefer to preserve unchanged
	// occupancy sets, but tolerate missing objects after an external reset.
	keep := retainedUsers(a.previous, rs)
	nat := renderNAT(rs)
	if len(keep) > 0 {
		if err := run(ctx, nat+renderGate(rs, a.previous, keep)); err == nil || ctx.Err() != nil {
			return err
		}
	}
	return run(ctx, nat+renderGate(rs, nil, nil))
}

func renderNAT(rs []Rule) string {
	var b strings.Builder
	for _, table := range []string{"ip sbx_forward", "ip6 sbx_forward6"} {
		fmt.Fprintf(&b, "add table %s\ndelete table %s\n", table, table)
		created := false
		for _, r := range rs {
			if !r.Enabled || (table == "ip sbx_forward") != netip.MustParseAddr(r.TargetIP).Unmap().Is4() {
				continue
			}
			if !created {
				fmt.Fprintf(&b, "add table %s\nadd chain %s prerouting { type nat hook prerouting priority dstnat; policy accept; }\nadd chain %s postrouting { type nat hook postrouting priority srcnat; policy accept; }\n", table, table, table)
				created = true
			}
			writeNAT(&b, r, true)
		}
	}
	return b.String()
}

func writeNAT(b *strings.Builder, r Rule, create bool) {
	target := netip.MustParseAddr(r.TargetIP).Unmap()
	family, table := "ip", "ip sbx_forward"
	if target.Is6() {
		family, table = "ip6", "ip6 sbx_forward6"
	}
	id := r.ID
	if create {
		fmt.Fprintf(b, "add chain %s pre%d\nadd chain %s post%d\n", table, id, table, id)
		match := "fib daddr type local"
		if ip := netip.MustParseAddr(r.ListenIP).Unmap(); !ip.IsUnspecified() {
			match += " " + family + " daddr " + ip.String()
		}
		for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
			fmt.Fprintf(b, "add rule %s prerouting %s %s dport %d jump pre%d\n", table, match, proto, r.ListenPort, id)
		}
		fmt.Fprintf(b, "add rule %s postrouting ct status dnat ct original proto-dst %d jump post%d\n", table, r.ListenPort, id)
	} else {
		fmt.Fprintf(b, "flush chain %s pre%d\nflush chain %s post%d\n", table, id, table, id)
	}
	for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
		fmt.Fprintf(b, "add rule %s pre%d %s dport %d counter dnat to %s\n", table, id, proto, r.ListenPort, netip.AddrPortFrom(target, uint16(r.TargetPort)))
		fmt.Fprintf(b, "add rule %s post%d %s daddr %s %s dport %d counter masquerade\n", table, id, family, target, proto, r.TargetPort)
	}
}
