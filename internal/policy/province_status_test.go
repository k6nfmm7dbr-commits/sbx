package policy

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestProvinceStatusSuccessfulSnapshotOnly(t *testing.T) {
	s := newTestService(t)
	list := []nodes.Node{{"id": int64(1), "type": "socks", "port": int64(41001), "provinces": []any{"广东"}}}
	desired := []string{"广东"}
	if got := s.ProvinceStatus("1", desired); got != "pending" {
		t.Fatal(got)
	}
	failed := true
	calls := 0
	s.SetNFTApply(func(context.Context, string) error {
		calls++
		if failed {
			return errors.New("nft unavailable")
		}
		return nil
	})
	if err := s.applyEnforcement(context.Background(), nil, nil, nil, list); err == nil {
		t.Fatal("expected failure")
	}
	if got := s.ProvinceStatus("1", desired); got != "error" {
		t.Fatal(got)
	}
	if len(s.appliedProv) != 0 {
		t.Fatal("failed apply recorded success")
	}
	failed = false
	if err := s.applyEnforcement(context.Background(), nil, nil, nil, list); err != nil {
		t.Fatal(err)
	}
	if got := s.ProvinceStatus("1", []string{"广东省"}); got != "applied" {
		t.Fatal(got)
	}
	if got := s.ProvinceStatus("1", nil); got != "pending" {
		t.Fatal("removal must not be applied before transaction: ", got)
	}
	if got := s.ProvinceStatus("1", []string{"广东", "广西"}); got != "pending" {
		t.Fatal(got)
	}
	if calls != 2 {
		t.Fatal("status applied a candidate")
	}
	s.appliedProvVersion = "old-data"
	s.provCacheVersion = "old-data"
	if got := s.ProvinceStatus("1", desired); got != "pending" {
		t.Fatal(got)
	}
	if err := s.applyEnforcement(context.Background(), nil, nil, nil, list); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || s.appliedProvVersion != geo.Metadata().DataSHA256 || s.provCacheVersion != geo.Metadata().DataSHA256 {
		t.Fatal("data change did not invalidate applied/cache snapshot")
	}
}

func TestMalformedProvinceIsolatedDenySet(t *testing.T) {
	s := newTestService(t)
	list := []nodes.Node{
		{"id": int64(1), "type": "socks", "port": int64(41001), "provinces": []any{42}},
		{"id": int64(2), "type": "socks", "port": int64(41002), "provinces": []any{"广东"}},
	}
	if err := s.applyEnforcement(context.Background(), nil, nil, nil, list); err == nil {
		t.Fatal("malformed province must be reported")
	}
	if _, ok := s.provCache["1"]; !ok || len(s.provCache["1"]) != 0 {
		t.Fatal("bad node lost deny set")
	}
	if len(s.provCache["2"]) == 0 {
		t.Fatal("healthy node lost its whitelist")
	}
	if s.ProvinceStatus("1", nodes.ProvincesOf(list[0])) != "error" || s.ProvinceStatus("2", []string{"广东"}) != "applied" {
		t.Fatal("per-node status isolation failed")
	}
	script, _ := os.ReadFile(s.policyConf)
	for _, want := range []string{
		"tcp dport 41001 ip saddr != @prov_1_v4 drop",
		"meta nfproto ipv4 tcp sport 41002 ct direction reply ct original proto-dst 41002 ct original ip saddr != @prov_2_v4 drop",
		"meta nfproto ipv6 udp sport 41002 ct direction reply ct original proto-dst 41002 ct original ip6 saddr != @prov_2_v6 drop",
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("missing %s", want)
		}
	}
}
