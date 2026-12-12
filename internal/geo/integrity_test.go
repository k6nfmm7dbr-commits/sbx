package geo

import (
	"net/netip"
	"strings"
	"testing"
)

func TestMetadataAndHighAddressCoverage(t *testing.T) {
	m := Metadata()
	if !m.Verified || m.IPv6Supported || m.SourceBytes != 36682637 || m.SourceRecords != 516862 || m.CIDRCount != 35059 {
		t.Fatalf("unexpected verified snapshot: %+v", m)
	}
	if m.SourceCommit != "f8410adb250b075c20f4c6f463c4b52b821a7970" || m.SourceSHA256 != "81b9a4c7641eb1da98faf89cf6a34510dcefe2743d1b3c11b98060ec77ea47a7" {
		t.Fatal("provenance changed without updating pinned regression")
	}
	// These expected regions are taken from this exact verified upstream snapshot.
	for ip, province := range map[string]string{"114.114.114.114": "江苏", "183.2.172.185": "广东", "219.133.38.1": "广东"} {
		cidrs, err := CIDRs([]string{province})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range cidrs {
			p := netip.MustParsePrefix(c)
			if p.Contains(netip.MustParseAddr(ip)) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("snapshot lost %s in %s (truncated table?)", ip, province)
		}
	}
}

func TestBlankNamesNeverDisableRestriction(t *testing.T) {
	for _, names := range [][]string{{""}, {" "}, {"广东", ""}, {"\t"}} {
		if _, err := NormalizeAll(names); err == nil {
			t.Errorf("blank accepted: %#v", names)
		}
	}
	if got, err := NormalizeAll([]string{}); err != nil || len(got) != 0 {
		t.Fatal("explicit empty list compatibility lost")
	}
}

func TestMetadataRejectsMissingOrChangedPayload(t *testing.T) {
	clone := make(map[string]string)
	for k, v := range provinceCIDRText {
		clone[k] = v
	}
	clone["广东"] = "1.2.3.0/24"
	if validateMetadata(provinceMetadata, provinceOrder, clone) == nil {
		t.Fatal("changed payload accepted")
	}
	delete(clone, "广东")
	if validateMetadata(provinceMetadata, provinceOrder, clone) == nil {
		t.Fatal("missing province accepted")
	}
	m := provinceMetadata
	m.SourceSHA256 = strings.Repeat("x", 64)
	if validateMetadata(m, provinceOrder, provinceCIDRText) == nil {
		t.Fatal("invalid source digest accepted")
	}
}
