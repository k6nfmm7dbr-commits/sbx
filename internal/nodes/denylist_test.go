package nodes

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

const denyCacheFixture = `{"version":3,"rules":[{"domain_suffix":["blocked.example"]},{"ip_cidr":["192.0.2.53/32"]}]}`

func writeDenyCache(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ruleset.FilePath(dir, name), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDenylistAccessPersistenceAndDowngrade(t *testing.T) {
	n := Node{"id": "2", AllowKey: []any{"Netflix"}}
	input := AccessConfig{
		Services: ServiceAccess{Mode: AccessModeDenylist, Selected: []string{" TikTok ", "Google", "TikTok"}, DNS: true, Probes: true},
		Sources:  SourceAccess{Mode: AccessModeAllowlist, Provinces: []string{"广东省", "上海市"}},
	}
	SetAccess(n, input)
	raw, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip Node
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if allow, present := roundTrip[AllowKey]; !present || allow != nil {
		t.Fatalf("missing explicit downgrade sentinel: %s", raw)
	}
	if !reflect.DeepEqual(roundTrip[DenyKey], []any{"Google", "TikTok"}) ||
		!reflect.DeepEqual(roundTrip[accessOptionsKey], map[string]any{"dns": false, "probes": false}) {
		t.Fatalf("noncanonical persisted access: %s", raw)
	}
	got := AccessOf(roundTrip)
	if got.Services.Mode != AccessModeDenylist || got.Services.DNS || got.Services.Probes || len(got.Issues) != 0 ||
		!reflect.DeepEqual(got.Services.Selected, []string{"Google", "TikTok"}) ||
		!reflect.DeepEqual(got.Sources, SourceAccess{Mode: AccessModeAllowlist, Provinces: []string{"上海", "广东"}}) {
		t.Fatalf("unexpected round trip: %#v", got)
	}
	if HasAllow(roundTrip) || len(AllowOf(roundTrip)) != 0 || !reflect.DeepEqual(RuleServicesOf(roundTrip), []string{"Google", "TikTok"}) {
		t.Fatalf("unexpected dependency/display for denylist: %#v", roundTrip)
	}

	// A reader before denylist support ignores deny and sees a restricted,
	// empty allowlist with both exceptions off.
	delete(roundTrip, DenyKey)
	got = AccessOf(roundTrip)
	if !HasAllow(roundTrip) || got.Services.DNS || got.Services.Probes || len(AllowOf(roundTrip)) != 0 {
		t.Fatalf("downgrade would not reject: %#v", got)
	}
	cfg := map[string]any{"route": map[string]any{}}
	if err := BuildRoute(cfg, []Node{roundTrip}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	wantReject := []any{map[string]any{"inbound": []any{"sbx-n2"}, "action": "reject"}}
	if got := cfg["route"].(map[string]any)["rules"]; !reflect.DeepEqual(got, wantReject) {
		t.Fatalf("downgraded rules = %#v", got)
	}

	for _, mode := range []string{AccessModeAll, AccessModeAllowlist} {
		SetAccess(n, input)
		out := input
		out.Services.Mode = mode
		out.Services.Selected = nil
		if mode == AccessModeAllowlist {
			out.Services.Selected = []string{"Netflix"}
		}
		SetAccess(n, out)
		if _, ok := n[DenyKey]; ok || AccessOf(n).Services.Mode != mode {
			t.Fatalf("failed to switch to %s: %#v", mode, n)
		}
	}
}

func TestDenylistNormalizeAndCacheValidation(t *testing.T) {
	cfg := AccessConfig{Services: ServiceAccess{Mode: AccessModeDenylist}, Sources: SourceAccess{Mode: AccessModeAll}}
	for _, names := range [][]string{nil, {"Google", " "}, {"Google", "OpenAI"}, {"../Google"}} {
		cfg.Services.Selected = names
		if _, err := NormalizeAccess(cfg); err == nil {
			t.Errorf("accepted invalid deny names %q", names)
		}
		n := Node{AllowKey: []any{"Google"}}
		SetAccess(n, cfg)
		if want := (Node{AllowKey: []any{"Google"}}); !reflect.DeepEqual(n, want) {
			t.Errorf("invalid write modified node: %#v", n)
		}
	}
	dir := t.TempDir()
	writeDenyCache(t, dir, "Google", denyCacheFixture)
	if err := ValidateDenyRules(dir, []string{" Google ", "Google"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDenyRules(dir, []string{"Google", "TikTok"}); err == nil || !strings.Contains(err.Error(), "TikTok") {
		t.Errorf("expected missing cache diagnostic for TikTok, got %v", err)
	}
	writeDenyCache(t, dir, "TikTok", `{"version":3,"rules":[]}`)
	if err := ValidateDenyRules(dir, []string{"Google", "TikTok"}); err == nil {
		t.Fatal("accepted invalid empty source")
	}
	if err := ValidateDenyRules(dir, []string{"Google", "OpenAI"}); err == nil {
		t.Fatal("accepted retired name")
	}
	cfg.Services.Selected = []string{"Google"}
	cfg.Sources.Mode = AccessModeDenylist
	if _, err := NormalizeAccess(cfg); err == nil {
		t.Fatal("denylist unexpectedly applied to source provinces")
	}
}

func TestDenylistRejectsEntireInboundWhenBroken(t *testing.T) {
	dir := t.TempDir()
	writeDenyCache(t, dir, "Google", denyCacheFixture)
	writeDenyCache(t, dir, "Netflix", `{"version":999,"rules":[{"domain":["bad.example"]}]}`)
	for _, tc := range []struct {
		name  string
		deny  any
		allow any
		issue string
	}{
		{"null", nil, nil, "null"},
		{"not an array", "Google", nil, "数组"},
		{"empty", []any{}, nil, "不能为空"},
		{"partial damaged", []any{"Google", 7}, nil, "不是字符串"},
		{"blank item", []any{"Google", " "}, nil, "为空"},
		{"retired name", []any{"Google", "OpenAI"}, nil, "OpenAI"},
		{"missing cache", []any{"Google", "TikTok"}, nil, ""},
		{"invalid cache", []any{"Google", "Netflix"}, nil, ""},
		{"conflicting allowlist", []any{"Google"}, []any{"OpenAI"}, "冲突"},
		{"conflicting empty allow", []any{"Google"}, []any{}, "冲突"},
		{"conflicting invalid allow", []any{"Google"}, true, "冲突"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := Node{"id": "8", DenyKey: tc.deny, AllowKey: tc.allow, accessOptionsKey: map[string]any{"dns": true, "probes": true}}
			a := AccessOf(n)
			if a.Services.Mode != AccessModeDenylist || a.Services.DNS || a.Services.Probes ||
				(tc.issue != "" && !strings.Contains(strings.Join(a.Issues, ";"), tc.issue)) {
				t.Fatalf("unexpected deny status: %#v", a)
			}
			if tc.name == "conflicting allowlist" && !reflect.DeepEqual(RuleServicesOf(n), []string{"AI", "Google"}) {
				t.Fatalf("missing known dependencies of conflicting record: %#v", RuleServicesOf(n))
			}
			route := map[string]any{"final": "other"}
			if err := BuildRoute(map[string]any{"route": route}, []Node{n, {"id": "9"}}, dir); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"final": "other", "rules": []any{map[string]any{"inbound": []any{"sbx-n8"}, "action": "reject"}}}
			if !reflect.DeepEqual(route, want) {
				t.Fatalf("broken denylist did not reject only its inbound: %#v", route)
			}
		})
	}
}

func TestDenylistRebuildPrecedesRoutingAndNodeDNS(t *testing.T) {
	store := &Store{SBConf: filepath.Join(t.TempDir(), "sing-box.json")}
	dir := ruleset.Dir(store.SBConf)
	writeDenyCache(t, dir, "Google", denyCacheFixture)
	const base = `{
		"outbounds":[{"type":"direct","tag":"direct"},{"type":"direct","tag":"selected"}],
		"route":{"final":"direct","rules":[
			{"port":[53],"action":"hijack-dns"},
			{"type":"logical","mode":"and","rules":[{"inbound":["sbx-n2"]},{"domain_suffix":["example"]}],"action":"route","outbound":"selected"}
		],"rule_set":[{"tag":"custom","type":"inline","rules":[{"domain":"custom.example"}]}]}
	}`
	if err := os.WriteFile(store.SBConf, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	list := []Node{
		{"id": 1, "type": "socks", "port": 39971, AllowKey: []any{"Google"}},
		{"id": 2, "type": "socks", "port": 39972, DenyKey: []string{"Google"}, NodeDNSKey: "8.8.8.8"},
		{"id": 3, "type": "socks", "port": 39973},
	}
	rebuild := func() map[string]any {
		t.Helper()
		cfg, err := RebuildConfig(store, list)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := rebuild()
	route := cfg["route"].(map[string]any)
	rules := route["rules"].([]any)
	want := map[string]any{"inbound": []any{"sbx-n2"}, "rule_set": []any{"sbx-rs-Google"}, "action": "reject"}
	if !reflect.DeepEqual(rules[0], want) {
		t.Fatalf("deny must precede DNS/probes and explicit/final routes: %#v", rules)
	}
	baseRules := withoutNodeDNS(rules, "outbound")
	if len(baseRules) != 1+RulesPerLimitedNode+2 || route["final"] != "direct" {
		t.Fatalf("unexpected fallback or legacy rules: %#v", route)
	}
	if Str(baseRules[len(baseRules)-2].(map[string]any), "action") != "hijack-dns" ||
		Str(baseRules[len(baseRules)-1].(map[string]any), "outbound") != "selected" {
		t.Fatalf("nonmatches lost existing routes: %#v", baseRules)
	}
	sets := route["rule_set"].([]any)
	if len(sets) != 2 || Str(sets[0].(map[string]any), "tag") != "custom" ||
		Str(sets[1].(map[string]any), "tag") != "sbx-rs-Google" {
		t.Fatalf("unexpected custom/shared definitions: %#v", sets)
	}
	dnsRoutes := 0
	for _, raw := range rules[1:] {
		r := raw.(map[string]any)
		if strings.HasPrefix(Str(r, "outbound"), nodeDNSPrefix) {
			node := r["rules"].([]any)[0]
			if reflect.DeepEqual(node, map[string]any{"inbound": []any{"sbx-n2"}}) {
				dnsRoutes++
			}
		}
	}
	if dnsRoutes < 2 {
		t.Fatalf("missing explicit and fallback node DNS routes: %#v", rules)
	}
	if err := saveJSONFile(store.SBConf, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if bin := os.Getenv("SBX_NODE_DNS_TEST_SINGBOX"); bin != "" {
		if out, err := exec.Command(bin, "check", "-c", store.SBConf).CombinedOutput(); err != nil {
			t.Fatalf("sing-box check: %v: %s", err, out)
		}
	}
	canonical := func(v any) string { data, _ := json.Marshal(v); return string(data) }
	if again := rebuild(); canonical(again) != canonical(cfg) {
		t.Fatal("repeated rebuild changed deny/DNS configuration")
	}
	delete(list[1], DenyKey)
	list[0][AllowKey] = []any{"TikTok"}
	cleared := rebuild()["route"].(map[string]any)
	if strings.Contains(canonical(cleared), "sbx-rs-Google") || strings.Contains(canonical(cleared), canonical(want)) {
		t.Fatalf("obsolete deny policy survived mode change: %#v", cleared)
	}
}
