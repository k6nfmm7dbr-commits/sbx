// Package geo 提供省级 IPv4 归属段（离线数据，派生自 ip2region）。
//
// 只解决一个问题：给定一组省份，返回这些省份的 IPv4 段并集，供 nftables
// interval set 做精确匹配。不做城市/运营商区分，也不做运行时 IP 查询——
// 面板只负责把「哪些省份允许」翻译成防火墙规则，判断发生在内核。
package geo

import (
	"fmt"
	"math/bits"
	"net/netip"
	"sort"
	"strings"
	"sync"
)

// Names 返回全部省份短名，顺序为面板展示顺序。
// 返回副本：调用方（API 响应、前端渲染）不应改动内部顺序表。
func Names() []string {
	out := make([]string, len(provinceOrder))
	copy(out, provinceOrder)
	return out
}

// alias 把 ip2region 与用户可能输入的全称映射到短名。
// 只收录省级行政区，避免"广州""深圳"这类市级输入被误判为省份。
var alias = func() map[string]string {
	m := map[string]string{}
	add := func(short string, names ...string) {
		for _, n := range names {
			m[n] = short
		}
	}
	for _, p := range provinceOrder {
		switch p {
		case "内蒙古":
			add(p, p, "内蒙古自治区")
		case "广西":
			add(p, p, "广西壮族自治区")
		case "西藏":
			add(p, p, "西藏自治区")
		case "宁夏":
			add(p, p, "宁夏回族自治区")
		case "新疆":
			add(p, p, "新疆维吾尔自治区")
		case "香港":
			add(p, p, "香港特别行政区")
		case "澳门":
			add(p, p, "澳门特别行政区")
		case "北京", "天津", "上海", "重庆":
			add(p, p, p+"市")
		default:
			add(p, p, p+"省")
		}
	}
	return m
}()

// Normalize 把省份名（短名或全称）规范化为短名。
func Normalize(name string) (string, bool) {
	s, ok := alias[strings.TrimSpace(name)]
	return s, ok
}

// NormalizeAll 规范化并去重一组省份，按面板顺序返回。
// 任一名称无法识别时返回错误：静默丢弃会让「限制省份」在用户不知情时放宽。
func NormalizeAll(names []string) ([]string, error) {
	seen := map[string]bool{}
	var unknown []string
	for _, raw := range names {
		s, ok := Normalize(raw)
		if !ok {
			if strings.TrimSpace(raw) == "" {
				return nil, fmt.Errorf("省份名称不能为空或仅含空白")
			}
			unknown = append(unknown, strings.TrimSpace(raw))
			continue
		}
		seen[s] = true
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("未知省份: %s", strings.Join(unknown, "、"))
	}
	out := make([]string, 0, len(seen))
	for _, p := range provinceOrder {
		if seen[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

// ipRange 是闭区间的 IPv4 段。
type ipRange struct{ start, end uint32 }

var embeddedSnapshot = sync.OnceValues(func() (*ProvinceSnapshot, error) {
	return snapshotFromCIDRs(provinceMetadata, provinceCIDRText)
})

// EmbeddedProvinceSnapshot returns the validated offline baseline.
func EmbeddedProvinceSnapshot() (*ProvinceSnapshot, error) { return embeddedSnapshot() }

func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func u32addr(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// CIDRs 返回多个省份的 IPv4 段并集（合并重叠/相邻后转回最小 CIDR 集，已排序）。
// 入参接受短名或全称（内部统一 Normalize）；空列表返回 nil。
func CIDRs(names []string) ([]string, error) {
	snapshot, err := EmbeddedProvinceSnapshot()
	if err != nil {
		return nil, err
	}
	return snapshot.CIDRs(names)
}

// CIDRs returns the canonical IPv4 union for the requested provinces.
func (s *ProvinceSnapshot) CIDRs(names []string) ([]string, error) {
	ranges, err := s.union(names)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range ranges {
		out = appendRangeCIDRs(out, r.start, r.end)
	}
	return out, nil
}

func (s *ProvinceSnapshot) union(names []string) ([]ipRange, error) {
	if !s.valid() {
		return nil, fmt.Errorf("province snapshot is not validated")
	}
	normalized, err := NormalizeAll(names)
	if err != nil {
		return nil, err
	}
	var all []ipRange
	for _, n := range normalized {
		all = append(all, s.ranges[n]...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	merged := all[:0]
	for _, r := range all {
		merged = appendMerged(merged, r)
	}
	return merged, nil
}

// appendMerged requires monotonically increasing starts.
func appendMerged(rs []ipRange, r ipRange) []ipRange {
	if len(rs) > 0 {
		last := &rs[len(rs)-1]
		if uint64(r.start) <= uint64(last.end)+1 {
			last.end = max(last.end, r.end)
			return rs
		}
	}
	return append(rs, r)
}

// rangeToCIDRs 把闭区间拆成最小 CIDR 集（按 start 升序）。
func rangeToCIDRs(start, end uint32) []string { return appendRangeCIDRs(nil, start, end) }

func appendRangeCIDRs(out []string, start, end uint32) []string {
	s, e := uint64(start), uint64(end)
	for s <= e {
		// 以 s 的对齐长度与剩余长度取较小者作为块大小。
		align := 32
		if s != 0 {
			align = bits.TrailingZeros64(s)
			if align > 32 {
				align = 32
			}
		}
		remaining := e - s + 1
		size := bits.Len64(remaining) - 1 // floor(log2(remaining))，remaining ≥ 1
		if size > align {
			size = align
		}
		out = append(out, netip.PrefixFrom(u32addr(uint32(s)), 32-size).String())
		s += uint64(1) << uint(size)
	}
	return out
}
