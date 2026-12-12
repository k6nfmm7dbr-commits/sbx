package ruleset

import (
	"net/netip"
	"strings"
)

// normalizeEntries also canonicalizes bare addresses as host prefixes. Keep
// exact-domain, suffix, keyword, and prefix entries separate: e.g. adding an
// exact domain under an existing suffix is an entry change, not extra coverage.
func normalizeEntries(in *domainSet) *domainSet {
	out := newDomainSet()
	for k := range in.domain {
		out.domain[normalizeDomain(k)] = struct{}{}
	}
	for k := range in.suffix {
		out.suffix[normalizeDomain(k)] = struct{}{}
	}
	for k := range in.keyword {
		out.keyword[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
	}
	for k := range in.ipcidr {
		if p, err := netip.ParsePrefix(k); err == nil {
			k = p.Masked().String()
		} else if a, err := netip.ParseAddr(k); err == nil && a.Zone() == "" {
			k = netip.PrefixFrom(a, a.BitLen()).String()
		}
		out.ipcidr[k] = struct{}{}
	}
	out.skipped = in.skipped
	return out
}

func diffEntries(a, b *domainSet, limit int, budget *int) EntryDiff {
	var diff EntryDiff
	for _, field := range []struct {
		kind string
		a, b map[string]struct{}
	}{
		{"domain", a.domain, b.domain},
		{"domain_keyword", a.keyword, b.keyword},
		{"domain_suffix", a.suffix, b.suffix},
		{"ip_cidr", a.ipcidr, b.ipcidr},
	} {
		// Keep only the lexicographically smallest sample candidates in this
		// field, rather than materializing and sorting the full difference.
		n := min(limit-len(diff.Samples), *budget)
		var small []string
		if n > 0 {
			small = make([]string, 0, n)
		}
		for value := range field.a {
			if _, exists := field.b[value]; exists {
				continue
			}
			diff.Count++
			if n <= 0 || len(value) > 256 {
				continue
			}
			i := len(small)
			if i == n {
				i--
				if value >= small[i] {
					continue
				}
			} else {
				small = append(small, "")
			}
			for i > 0 && value < small[i-1] {
				small[i] = small[i-1]
				i--
			}
			small[i] = value
		}
		for _, value := range small {
			diff.Samples = append(diff.Samples, RuleEntry{Kind: field.kind, Value: value})
		}
		*budget -= len(small)
	}
	return diff
}
