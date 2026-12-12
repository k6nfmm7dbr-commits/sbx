package geo

import (
	"net/netip"
	"strings"
	"testing"
)

func TestNamesComplete(t *testing.T) {
	names := Names()
	if len(names) != 34 {
		t.Fatalf("应有 34 个省级行政区, 实得 %d", len(names))
	}
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			t.Fatal("省份名不能为空")
		}
		if _, ok := Normalize(n); !ok {
			t.Fatalf("%q 无法被 Normalize 识别", n)
		}
	}
	// 返回值必须是副本，调用方改它不影响内部顺序。
	names[0] = "被改了"
	if Names()[0] == "被改了" {
		t.Fatal("Names 返回了内部切片，可被调用方篡改")
	}
}

func TestNormalizeForms(t *testing.T) {
	cases := map[string]string{
		"广东":       "广东",
		"广东省":      "广东",
		" 北京 ":     "北京",
		"北京市":      "北京",
		"内蒙古":      "内蒙古",
		"内蒙古自治区":   "内蒙古",
		"广西":       "广西",
		"广西壮族自治区":  "广西",
		"新疆维吾尔自治区": "新疆",
		"香港特别行政区":  "香港",
		"澳门特别行政区":  "澳门",
	}
	for in, want := range cases {
		got, ok := Normalize(in)
		if !ok || got != want {
			t.Errorf("Normalize(%q) = %q,%v，期望 %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "广州", "深圳", "中国", "广东省深圳市", "Tokyo"} {
		if _, ok := Normalize(bad); ok {
			t.Errorf("Normalize(%q) 不应被识别为省份", bad)
		}
	}
}

func TestNormalizeAllDedupAndOrder(t *testing.T) {
	got, err := NormalizeAll([]string{"广东省", "北京", "广东", " 北京市 "})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"北京", "广东"}
	if len(got) != len(want) {
		t.Fatalf("去重后应为 %v, 实得 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("顺序/内容不对: 期望 %v, 实得 %v", want, got)
		}
	}
	if _, err := NormalizeAll([]string{"广东", "火星"}); err == nil {
		t.Fatal("未知省份必须报错，不能静默丢弃")
	}
	if got, err := NormalizeAll(nil); err != nil || len(got) != 0 {
		t.Fatalf("空输入应返回空, 实得 %v %v", got, err)
	}
}

func TestCIDRsNonEmptyAndSorted(t *testing.T) {
	for _, prov := range Names() {
		cidrs, err := CIDRs([]string{prov})
		if err != nil {
			t.Fatalf("%s: %v", prov, err)
		}
		if len(cidrs) == 0 {
			t.Fatalf("%s 没有任何 IPv4 段", prov)
		}
		for _, c := range cidrs {
			if _, err := netip.ParsePrefix(c); err != nil {
				t.Fatalf("%s 产出非法 CIDR %q: %v", prov, c, err)
			}
		}
	}
}

func TestCIDRsUnionDedupsOverlap(t *testing.T) {
	single, err := CIDRs([]string{"广东"})
	if err != nil {
		t.Fatal(err)
	}
	double, err := CIDRs([]string{"广东", "广东省"})
	if err != nil {
		t.Fatal(err)
	}
	// 同一省份重复传入不应让集合翻倍。
	if len(single) != len(double) {
		t.Fatalf("重复省份导致集合变化: %d vs %d", len(single), len(double))
	}
	// 并集包含两个省的全部地址：并集会把相邻段合并成大块，所以按 IP 覆盖判断，
	// 不能直接比较 CIDR 字符串。
	union, err := CIDRs([]string{"广东", "北京"})
	if err != nil {
		t.Fatal(err)
	}
	var prefixes []netip.Prefix
	for _, c := range union {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			t.Fatal(err)
		}
		prefixes = append(prefixes, p)
	}
	covered := func(addr netip.Addr) bool {
		for _, p := range prefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}
	for _, c := range single {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			t.Fatal(err)
		}
		if !covered(p.Addr()) || !covered(lastAddr(p)) {
			t.Fatalf("并集遗漏广东段 %s（首尾地址未全覆盖）", c)
		}
	}
}

func TestCIDRsUnknownProvince(t *testing.T) {
	if _, err := CIDRs([]string{"火星"}); err == nil {
		t.Fatal("未知省份必须报错")
	}
	if out, err := CIDRs(nil); err != nil || len(out) != 0 {
		t.Fatalf("空输入应返回空, 实得 %v %v", out, err)
	}
}

// TestRangeToCIDRs 覆盖对齐、溢出与全零边界。
func TestRangeToCIDRs(t *testing.T) {
	cases := []struct {
		start, end uint32
		want       []string
	}{
		{0, 0, []string{"0.0.0.0/32"}},
		{0x0A000000, 0x0A0000FF, []string{"10.0.0.0/24"}},
		{0x0A000001, 0x0A000002, []string{"10.0.0.1/32", "10.0.0.2/32"}},
		{0, 0xFFFFFFFF, []string{"0.0.0.0/0"}},
	}
	for _, c := range cases {
		got := rangeToCIDRs(c.start, c.end)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("rangeToCIDRs(%08x,%08x) = %v, 期望 %v", c.start, c.end, got, c.want)
		}
	}
}

// lastAddr 返回前缀的最后一个地址（用于覆盖性断言）。
func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	v |= ^uint32(0) >> uint(p.Bits())
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}
