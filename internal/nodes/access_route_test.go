package nodes

import (
	"reflect"
	"testing"
)

func TestBuildRouteAccessOptions(t *testing.T) {
	cases := []struct {
		name        string
		dns, probes bool
		want        []string
	}{
		{"strict", false, false, []string{"allow", "reject"}},
		{"dns", true, false, []string{"dns", "allow", "reject"}},
		{"probes", false, true, []string{"domain", "suffix", "allow", "reject"}},
		{"both", true, true, []string{"dns", "domain", "suffix", "allow", "reject"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := mkNode("1", "Google")
			n["access_options"] = map[string]any{"dns": tc.dns, "probes": tc.probes}
			cfg := routeCfg("")
			if err := BuildRoute(cfg, []Node{n}, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, item := range rulesOf(t, cfg) {
				r := item.(map[string]any)
				switch {
				case r["action"] == "reject":
					got = append(got, "reject")
				case r["port"] != nil:
					got = append(got, "dns")
				case r["domain"] != nil:
					got = append(got, "domain")
				case r["domain_suffix"] != nil:
					got = append(got, "suffix")
				case r["rule_set"] != nil:
					got = append(got, "allow")
				default:
					t.Fatalf("unexpected rule: %#v", r)
				}
				if !reflect.DeepEqual(r["inbound"], []any{"sbx-n1"}) {
					t.Fatal(r)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildRouteUnavailableAndMalformedStillReject(t *testing.T) {
	for _, raw := range []any{[]any{"Bilibili"}, []any{"unknown"}, []any{42}, []any{" "}, "Google", nil} {
		for _, extra := range []bool{false, true} {
			n := mkNode("1")
			n["allow"] = raw
			n["access_options"] = map[string]any{"dns": extra, "probes": extra}
			cfg := routeCfg("")
			if err := BuildRoute(cfg, []Node{n}, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			rules := rulesOf(t, cfg)
			want := 1
			if extra {
				want = 4
			}
			if len(rules) != want {
				t.Fatalf("raw=%#v extra=%v: %#v", raw, extra, rules)
			}
			for _, item := range rules {
				if _, exists := item.(map[string]any)["rule_set"]; exists {
					t.Fatalf("unavailable must not generate rule_set: %#v", item)
				}
			}
			last := rules[len(rules)-1].(map[string]any)
			if last["action"] != "reject" || !reflect.DeepEqual(last["inbound"], []any{"sbx-n1"}) {
				t.Fatal(last)
			}
			if _, exists := routeOf(t, cfg)["rule_set"]; exists {
				t.Fatal("invalid rule-set reference")
			}
		}
	}
}

func TestBuildRoutePartialLegacyKeepsKnownAndRejectsRemainder(t *testing.T) {
	n := mkNode("2", "Bilibili", "TikTok", "Google")
	n["access_options"] = map[string]any{"dns": false, "probes": false}
	cfg := routeCfg("")
	if err := BuildRoute(cfg, []Node{mkNode("1"), n}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	rules := rulesOf(t, cfg)
	if len(rules) != 2 {
		t.Fatal(rules)
	}
	if got := strList(t, rules[0].(map[string]any)["rule_set"]); !reflect.DeepEqual(got, []string{"sbx-rs-Google", "sbx-rs-TikTok"}) {
		t.Fatal(got)
	}
	if rules[1].(map[string]any)["action"] != "reject" || len(AccessOf(n).Issues) == 0 {
		t.Fatal(rules)
	}
}
