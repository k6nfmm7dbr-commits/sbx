package geo

import (
	"fmt"
	"net/netip"
)

// IPv4Range is an inclusive, contiguous IPv4 address range.
type IPv4Range struct {
	Start netip.Addr `json:"start"`
	End   netip.Addr `json:"end"`
}

// CoverageDiff contains sorted, disjoint, maximal ranges and their exact
// cardinalities. The counts are uint64 so all 2^32 addresses can be represented.
type CoverageDiff struct {
	Added            []IPv4Range `json:"added"`
	Removed          []IPv4Range `json:"removed"`
	AddedAddresses   uint64      `json:"added_addresses"`
	RemovedAddresses uint64      `json:"removed_addresses"`
}

// ProvinceDiff describes the change to one named province.
type ProvinceDiff struct {
	Province string `json:"province"`
	CoverageDiff
}

// DiffProvinceSnapshots compares each province in Names order, including those
// that did not change. A province-to-province transfer appears in both entries.
func DiffProvinceSnapshots(before, after *ProvinceSnapshot) ([]ProvinceDiff, error) {
	if !before.valid() || !after.valid() {
		return nil, fmt.Errorf("province diff requires two validated snapshots")
	}
	out := make([]ProvinceDiff, 0, len(provinceOrder))
	for _, name := range provinceOrder {
		out = append(out, ProvinceDiff{name, diffRanges(before.ranges[name], after.ranges[name])})
	}
	return out, nil
}

// DiffProvinceCoverage compares the effective union for the requested names.
// A transfer inside that union doesn't add or remove any permitted address.
func DiffProvinceCoverage(before, after *ProvinceSnapshot, names []string) (CoverageDiff, error) {
	a, err := before.union(names)
	if err != nil {
		return CoverageDiff{}, err
	}
	b, err := after.union(names)
	if err != nil {
		return CoverageDiff{}, err
	}
	return diffRanges(a, b), nil
}

func diffRanges(before, after []ipRange) CoverageDiff {
	added, na := subtractRanges(after, before)
	removed, nr := subtractRanges(before, after)
	return CoverageDiff{Added: added, Removed: removed, AddedAddresses: na, RemovedAddresses: nr}
}

// subtractRanges computes a−b in linear time over canonical sorted unions.
func subtractRanges(a, b []ipRange) ([]IPv4Range, uint64) {
	var out []IPv4Range
	var count uint64
	emit := func(start, end uint64) {
		out = append(out, IPv4Range{u32addr(uint32(start)), u32addr(uint32(end))})
		count += end - start + 1
	}
	j := 0
	for _, r := range a {
		cursor, end := uint64(r.start), uint64(r.end)
		for j < len(b) && uint64(b[j].start) <= end {
			if next := uint64(b[j].end) + 1; next > cursor {
				if start := uint64(b[j].start); start > cursor {
					emit(cursor, start-1)
				}
				cursor = next
				if cursor > end {
					break // This b interval may also overlap the next a interval.
				}
			}
			j++
		}
		if cursor <= end {
			emit(cursor, end)
		}
	}
	return out, count
}
