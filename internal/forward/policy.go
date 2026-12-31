package forward

import (
	"encoding/json"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"io"
	"net/netip"
	"strings"
)

type Policy struct {
	Mode      string   `json:"mode"`
	CIDRs     []string `json:"cidrs"`
	Provinces []string `json:"provinces"`
	MaxIPs    int      `json:"max_ips"`
	Up        int      `json:"up_mbps"`
	Down      int      `json:"down_mbps"`
}

func encode(p *Policy) string {
	if p == nil {
		return "{}"
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// Reject unknown/duplicate keys and null scalars rather than silently
// defaulting a damaged restriction to unrestricted access. Old {} is valid.
func decodePolicy(r *Rule, raw string) bool {
	d := json.NewDecoder(strings.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		k, ok := tok.(string)
		if err != nil || !ok || seen[k] {
			return false
		}
		seen[k] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return false
		}
		switch k {
		case "notify", "monthly": // obsolete settings from older installations
			if string(value) != "true" && string(value) != "false" {
				return false
			}
		case "quota_bytes":
			var quota int64
			if string(value) == "null" || json.Unmarshal(value, &quota) != nil || quota < 0 {
				return false
			}
		case "cidrs", "provinces":
		case "mode", "max_ips", "up_mbps", "down_mbps":
			if string(value) == "null" {
				return false
			}
		default:
			return false
		}
	}
	if _, err := d.Token(); err != nil {
		return false
	}
	if _, err := d.Token(); err != io.EOF {
		return false
	}
	if json.Unmarshal([]byte(raw), &r.Policy) != nil || r.Policy == nil {
		return false
	}
	if r.Policy.Mode == "" && len(r.Policy.CIDRs) > 0 {
		return false
	}
	p, err := policyFor(*r)
	r.Policy = &p
	return err == nil
}
func policyFor(r Rule) (Policy, error) {
	p := Policy{Mode: "all"}
	if r.Policy != nil {
		p = *r.Policy
	}
	if p.Mode == "" {
		p.Mode = "all"
	}
	if len([]rune(r.Name)) > 64 || len(p.CIDRs) > 256 || len(p.Provinces) > 40 || p.MaxIPs < 0 || p.MaxIPs > 65535 || p.Up < 0 || p.Down < 0 || p.Up > 100000 || p.Down > 100000 {
		return p, fmt.Errorf("%w: 超出策略范围", ErrInvalid)
	}
	if p.Mode != "all" && p.Mode != "allowlist" && p.Mode != "denylist" || p.Mode != "all" && len(p.CIDRs) == 0 {
		return p, fmt.Errorf("%w: 请检查来源名单", ErrInvalid)
	}
	ip, err := netip.ParseAddr(r.ListenIP)
	if err != nil {
		return p, ErrInvalid
	}
	ip = ip.Unmap()
	entries := make([]string, 0, len(p.CIDRs))
	for _, v := range p.CIDRs {
		v = strings.TrimSpace(v)
		if a, e := netip.ParseAddr(v); e == nil && a.Zone() == "" {
			v = netip.PrefixFrom(a, a.BitLen()).String()
		}
		n, e := netip.ParsePrefix(v)
		if e != nil || n.Addr().Is4In6() || n.Addr().Is4() != ip.Is4() || n != n.Masked() {
			return p, fmt.Errorf("%w: 来源 IP 或 CIDR 与规则不匹配", ErrInvalid)
		}
		entries = append(entries, n.String())
	}
	p.CIDRs = entries
	if len(p.Provinces) > 0 {
		if !ip.Is4() {
			return p, fmt.Errorf("%w: 省份仅支持 IPv4", ErrInvalid)
		}
		p.Provinces, err = geo.NormalizeAll(p.Provinces)
		if err != nil || len(p.Provinces) == 0 {
			return p, fmt.Errorf("%w: 省份无效", ErrInvalid)
		}
	}
	return p, nil
}

// Only forward traffic matching the original listener AND the resulting DNAT tuple.
// Named counters outlive chain rebuilds. No arbitrary user text is interpolated.
func renderFilters(rs []Rule) string { return renderGate(rs, nil, nil) }
func renderGate(rs, previous []Rule, keep map[int64]bool) string {
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	line("add table inet sbx_meter")
	line("add chain inet sbx_meter transit { type filter hook forward priority 5; policy accept; }")
	line("flush chain inet sbx_meter transit")
	// The table may not exist yet (fresh host or an upgrade from a release
	// without forwarding policies); "delete table" fails in that case, so
	// create it first and then reset it.
	if len(keep) == 0 {
		line("add table inet sbx_gate")
		line("delete table inet sbx_gate")
		line("add table inet sbx_gate")
		line("add chain inet sbx_gate transit { type filter hook forward priority -5; policy accept; }")
	} else {
		// Only touch objects from the last successful apply. Flush references
		// before deleting objects; no destroy or other new-kernel verbs.
		line("flush chain inet sbx_gate transit")
		for _, old := range previous {
			if !old.Enabled {
				continue
			}
			p, err := policyFor(old)
			if err != nil {
				return "invalid policy\n"
			}
			line("flush chain inet sbx_gate match%d", old.ID)
			line("delete chain inet sbx_gate match%d", old.ID)
			line("flush chain inet sbx_gate gate%d", old.ID)
			line("delete chain inet sbx_gate gate%d", old.ID)
			if p.Mode != "all" {
				line("delete set inet sbx_gate src%d", old.ID)
			}
			if len(p.Provinces) > 0 {
				line("delete set inet sbx_gate region%d", old.ID)
			}
			if p.MaxIPs > 0 && !keep[old.ID] {
				line("delete set inet sbx_gate users%d", old.ID)
			}
		}
	}
	for _, r := range rs {
		if !r.Enabled {
			continue
		}
		p, e := policyFor(r)
		if e != nil {
			return "invalid policy\n"
		}
		id := r.ID
		f, addr := "ip", "ipv4_addr"
		if netip.MustParseAddr(r.TargetIP).Unmap().Is6() {
			f, addr = "ip6", "ipv6_addr"
		}
		chain := fmt.Sprintf("gate%d", id)
		line("add chain inet sbx_gate %s", chain)
		guard := func(expr string) { line("add rule inet sbx_gate %s %s", chain, expr) }
		src := "ct original " + f + " saddr"
		restrict := func(name string, items []string, allow bool) {
			set := fmt.Sprintf("%s%d", name, id)
			line("add set inet sbx_gate %s { type %s; flags interval; auto-merge; elements = { %s }; }", set, addr, strings.Join(items, ", "))
			op := " "
			if allow {
				op = " != "
			}
			guard(src + op + "@" + set + " drop")
		}
		if p.Mode != "all" {
			restrict("src", p.CIDRs, p.Mode == "allowlist")
		}
		if len(p.Provinces) > 0 {
			cidrs, err := geo.CIDRs(p.Provinces)
			if err != nil || len(cidrs) == 0 {
				return "invalid province\n"
			}
			restrict("region", cidrs, true)
		}
		if p.MaxIPs > 0 {
			if !keep[id] {
				line("add set inet sbx_gate users%d { type %s; flags dynamic,timeout; size %d; timeout 60s; gc-interval 5s; }", id, addr, p.MaxIPs)
			}
			guard(fmt.Sprintf("update @users%d { %s timeout 60s }", id, src))
			guard(fmt.Sprintf("%s != @users%d drop", src, id))
		}
		for _, d := range []struct {
			dir  string
			rate int
		}{{"original", p.Up}, {"reply", p.Down}} {
			if d.rate > 0 {
				guard(fmt.Sprintf("ct direction %s limit rate over %d bytes/second burst 65536 bytes drop", d.dir, int64(d.rate)*125000))
			}
		}
		// End a successful policy match just like the accept base policy.
		guard("accept")
		writeMatches(&b, r, true)
	}
	return b.String()
}

// A miss must return to transit (other listeners can share this port).
// Keep the complete direction-specific DNAT tuple in the refreshed chains.
func writeMatches(b *strings.Builder, r Rule, create bool) {
	line := func(f string, a ...any) { fmt.Fprintf(b, f+"\n", a...) }
	id := r.ID
	f := "ip"
	if netip.MustParseAddr(r.TargetIP).Unmap().Is6() {
		f = "ip6"
	}
	for _, table := range []string{"sbx_gate", "sbx_meter"} {
		if create {
			line("add chain inet %s match%d", table, id)
			line("add rule inet %s transit ct status dnat ct original proto-dst %d jump match%d", table, r.ListenPort, id)
		}
		line("flush chain inet %s match%d", table, id)
	}
	for _, d := range []struct{ dir, name, field, port string }{{"original", "up", "daddr", "dport"}, {"reply", "down", "saddr", "sport"}} {
		if create {
			line("add counter inet sbx_meter %s%d", d.name, id)
		}
		for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
			match := fmt.Sprintf("ct status dnat ct direction %s ct original proto-dst %d %s %s %s %s %s %d", d.dir, r.ListenPort, f, d.field, netip.MustParseAddr(r.TargetIP).Unmap(), proto, d.port, r.TargetPort)
			if host := netip.MustParseAddr(r.ListenIP).Unmap(); !host.IsUnspecified() {
				match += " ct original " + f + " daddr " + host.String()
			}
			line("add rule inet sbx_gate match%d %s goto gate%d", id, match, id)
			line("add rule inet sbx_meter match%d %s counter name %s%d accept", id, match, d.name, id)
		}
	}
}
