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

func TestValidateNodeDNS(t *testing.T) {
	for _, raw := range []string{"", "https://dns.google", "https://DNS.Google.:8443/custom%2Fpath", "https://1.1.1.1/dns-query", "https://[2606:4700:4700::1111]:443/dns-query"} {
		if err := ValidateNodeDNS(raw); err != nil {
			t.Errorf("valid %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		" ", "https://dns.google/white space", "https://dns.google/%0dtest", "https://dns.google/%5cfoo", "https://dns.google/path?", "https://dns.google/#", "https://a@dns.google/path", "https://user:pass@dns.google/path", "https://dns.google:", "https://dns.google:0", "https://dns.google:65536", "https://[dns.google]", "https://", "https:dns.google", "http://dns.google", "udp://1.1.1.1", "https://localhost", "https://something.internal", "https://bad..net/", "https://127.0.0.1", "https://10.0.0.1", "https://169.254.169.254", "https://100.64.0.1", "https://0177.0.0.1", "https://[::1]", "https://[::ffff:1.1.1.1]", "https://[fd00::1]", "https://[fe80::1%25eth0]", "https://[2001:db8::1]", "https://dns.google/" + strings.Repeat("a", 2048),
	} {
		if err := ValidateNodeDNS(raw); err == nil {
			t.Errorf("invalid %q was accepted", raw)
		}
	}
}

func TestPlainNodeDNSTransport(t *testing.T) {
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		got, err := nodeDNSTransport(raw)
		want := map[string]any{"type": "udp", "server": raw, "server_port": 53}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q = %#v, %v; want %#v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "fd00::1", "fe80::1%eth0", "::ffff:1.1.1.1", "1.1.1.1:53", "[2606:4700:4700::1111]", "1.1.1.1/32", " 8.8.8.8", "dns.google"} {
		if err := ValidateNodeDNS(raw); err == nil {
			t.Errorf("invalid plain DNS %q was accepted", raw)
		}
	}
}

func TestNodeDNSRenderingPreservesRoutingAndCleansUp(t *testing.T) {
	store := &Store{AppDir: t.TempDir()}
	store.SBConf = filepath.Join(store.AppDir, "sing-box.json")
	const config = `{
 "experimental":{"clash_api":{"external_controller":"127.0.0.1:40963","secret":"fixture-only"}},
 "dns":{"servers":[{"type":"local","tag":"existing"}],"final":"existing"},
 "outbounds":[{"type":"direct","tag":"direct"},{"type":"direct","tag":"selected","routing_mark":42},{"type":"socks","tag":"other","server":"1.1.1.1","server_port":1080}],
 "route":{"final":"direct","default_domain_resolver":"existing","rules":[{"action":"sniff"},{"ip_cidr":["1.1.1.0/24"],"action":"route","outbound":"other"},{"action":"reject","domain":"blocked.example"},{"type":"logical","mode":"or","rules":[{"domain":"other.example"},{"domain_suffix":"test.example"}],"action":"route","outbound":"selected","override_port":443}]}}
`
	if err := os.WriteFile(store.SBConf, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	list := []Node{
		{"id": 1, "type": "socks", "port": 39971, "username": "fixture", "password": "fixture"},
		{"id": 2, "type": "socks", "port": 39972, "username": "fixture", "password": "fixture", "allow": []any{"Google"}},
		{"id": 3, "type": "socks", "port": 39973, "username": "fixture", "password": "fixture"},
	}
	baseline, err := RebuildConfig(store, list)
	if err != nil {
		t.Fatal(err)
	}
	list[0][NodeDNSKey] = "https://dns.google:8443/custom%2Fpath"
	list[1][NodeDNSKey] = "https://[2606:4700:4700::1111]/dns-query"
	rendered, err := RebuildConfig(store, list)
	if err != nil {
		t.Fatal(err)
	}
	dns := rendered["dns"].(map[string]any)
	servers := dns["servers"].([]any)
	if dns["final"] != "existing" || len(servers) != 4 || !reflect.DeepEqual(servers[0], baseline["dns"].(map[string]any)["servers"].([]any)[0]) {
		t.Fatalf("inherited DNS changed: %#v", dns)
	}
	hostname := servers[2].(map[string]any)
	if hostname["server"] != "dns.google" || hostname["path"] != "/custom%2Fpath" || hostname["server_port"] != 8443 || hostname["domain_resolver"] != nodeDNSLocal {
		t.Fatalf("hostname transport: %#v", hostname)
	}
	ipv6 := servers[3].(map[string]any)
	if ipv6["server"] != "2606:4700:4700::1111" || ipv6["domain_resolver"] != nil {
		t.Fatalf("IPv6 transport: %#v", ipv6)
	}
	route := rendered["route"].(map[string]any)
	rules := route["rules"].([]any)
	if route["final"] != "direct" || !reflect.DeepEqual(withoutNodeDNS(rules, "outbound"), baseline["route"].(map[string]any)["rules"]) {
		t.Fatalf("original rules or final changed: %#v", route)
	}
	outbounds := rendered["outbounds"].([]any)
	if len(outbounds) != 7 || !reflect.DeepEqual(outbounds[:3], baseline["outbounds"]) || outbounds[6].(map[string]any)["routing_mark"] != json.Number("42") {
		t.Fatalf("direct dialer options/order not preserved: %#v", outbounds)
	}
	for _, raw := range rules {
		rule := raw.(map[string]any)
		if !strings.HasPrefix(Str(rule, "outbound"), nodeDNSPrefix) {
			continue
		}
		guard := rule["rules"].([]any)
		if !reflect.DeepEqual(guard[1], map[string]any{"port": []any{53}, "invert": true}) || strings.Contains(Str(guard[0].(map[string]any), "inbound"), "sbx-n3") {
			t.Fatalf("missing DNS/peer bypass: %#v", rule)
		}
	}
	if err := saveJSONFile(store.SBConf, rendered, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := RebuildConfig(store, list)
	if err != nil {
		t.Fatal(err)
	}
	canonical := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	if canonical(again) != canonical(rendered) {
		t.Fatal("repeated sync changed rendered configuration")
	}
	if bin := os.Getenv("SBX_NODE_DNS_TEST_SINGBOX"); bin != "" {
		dir := ruleset.Dir(store.SBConf)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ruleset.FilePath(dir, "Google"), []byte(`{"version":3,"rules":[{"domain_suffix":["google.com"]},{"ip_cidr":["8.8.8.8/32"]}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command(bin, "check", "-c", store.SBConf).CombinedOutput(); err != nil {
			t.Fatalf("real sing-box check: %v: %s", err, output)
		}
	}
	delete(list[0], NodeDNSKey)
	list[1][NodeDNSKey] = ""
	cleared, err := RebuildConfig(store, list)
	if err != nil {
		t.Fatal(err)
	}
	if canonical(cleared) != canonical(baseline) {
		t.Fatalf("clear did not restore baseline: %s", canonical(cleared))
	}
	list[1][NodeDNSKey] = []any{"not a string"}
	if _, err := RebuildConfig(store, list); err == nil {
		t.Fatal("corrupt persisted DNS did not fail closed")
	}
}

func TestNodeDNSResolvesFinalBeforeRendering(t *testing.T) {
	for _, tc := range []struct{ name, final, outbounds, want string }{
		{"omitted custom direct", "", `{"type":"direct","tag":"main","routing_mark":42}`, "main"},
		{"stale final", `"final":"deleted"`, `{"type":"direct","tag":"main"}`, "main"},
		{"implicit tag", "", `{"type":"direct"}`, "0"},
		{"preserve managed direct preference", "", `{"type":"socks","tag":"proxy","server":"127.0.0.1","server_port":1080},{"type":"direct","tag":"main"}`, "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{SBConf: filepath.Join(t.TempDir(), "sing-box.json")}
			config := `{"outbounds":[` + tc.outbounds + `],"route":{` + tc.final + `}}`
			if err := os.WriteFile(store.SBConf, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			list := []Node{{"id": 1, "type": "socks", "port": 39978, "username": "fixture", "password": "fixture", NodeDNSKey: "8.8.8.8", "allow": []any{"Google"}}}
			render := func() map[string]any {
				t.Helper()
				cfg, err := RebuildConfig(store, list)
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
			first := render()
			route := first["route"].(map[string]any)
			baseCount := len(strings.Split(tc.outbounds, "},{"))
			if route["final"] != tc.want || len(first["outbounds"].([]any)) != baseCount+1 {
				t.Fatalf("final or DNS egress missing on first render: %#v", first)
			}
			cloneTag := Str(first["outbounds"].([]any)[baseCount].(map[string]any), "tag")
			var dnsAllow, plainAllow, fallback bool
			for _, raw := range route["rules"].([]any) {
				rule := raw.(map[string]any)
				if Str(rule, "outbound") == cloneTag {
					parts := rule["rules"].([]any)
					fallback = fallback || len(parts) == 2
					dnsAllow = dnsAllow || len(parts) > 2 && parts[2].(map[string]any)["rule_set"] != nil
				} else if rule["rule_set"] != nil && rule["outbound"] == tc.want {
					plainAllow = true
				}
			}
			if !dnsAllow || !plainAllow || !fallback {
				t.Fatalf("missing selected final on allowlist or DNS routes: %#v", route)
			}
			if err := saveJSONFile(store.SBConf, first, 0600); err != nil {
				t.Fatal(err)
			}
			if err := SanitizeRouteFinal(store.SBConf); err != nil {
				t.Fatal(err)
			}
			canonical := func(v any) string { b, _ := json.Marshal(v); return string(b) }
			if again := render(); canonical(again) != canonical(first) {
				t.Fatalf("repeat render or candidate sanitization changed configuration: %s", canonical(again))
			}
			if bin := os.Getenv("SBX_NODE_DNS_TEST_SINGBOX"); bin != "" {
				dir := ruleset.Dir(store.SBConf)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ruleset.FilePath(dir, "Google"), []byte(`{"version":5,"rules":[{"domain":["example.com"]}]}`), 0600); err != nil {
					t.Fatal(err)
				}
				if output, err := exec.Command(bin, "check", "-c", store.SBConf).CombinedOutput(); err != nil {
					t.Fatalf("real sing-box check: %v: %s", err, output)
				}
			}
			delete(list[0], NodeDNSKey)
			cleared := render()
			if len(cleared["outbounds"].([]any)) != baseCount || cleared["route"].(map[string]any)["final"] != tc.want || cleared["dns"] != nil {
				t.Fatalf("clear did not keep the original effective egress: %#v", cleared)
			}
		})
	}
}

func TestNodeDNSOnlyRemovesOwnedGlobalResolver(t *testing.T) {
	for _, tc := range []struct{ name, dns, route, expected string }{
		{"named implicit resolver", `{"servers":[{"type":"local","tag":"system"}]}`, `{}`, "system"},
		{"untagged implicit resolver", `{"servers":[{"type":"local"}]}`, `{}`, "0"},
		{"explicit same string", `{"servers":[{"type":"local","tag":"system"}]}`, `{"default_domain_resolver":"system"}`, "system"},
		{"explicit options", `{"servers":[{"type":"local","tag":"system"}]}`, `{"default_domain_resolver":{"server":"system","strategy":"ipv4_only"}}`, ""},
		{"explicit replacement while enabled", `{"servers":[{"type":"local","tag":"system"}]}`, `{}`, "system"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{SBConf: filepath.Join(t.TempDir(), "sing-box.json")}
			if err := os.WriteFile(store.SBConf, []byte(`{"experimental":{"clash_api":{"external_controller":"127.0.0.1:40963","secret":"fixture-only"}},"dns":`+tc.dns+`,"route":`+tc.route+`}`), 0600); err != nil {
				t.Fatal(err)
			}
			list := []Node{
				{"id": 1, "type": "socks", "port": 39601, "username": "fixture", "password": "fixture"},
				{"id": 2, "type": "socks", "port": 39602, "username": "fixture", "password": "fixture"},
			}
			render := func() map[string]any {
				t.Helper()
				cfg, err := RebuildConfig(store, list)
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
			save := func(cfg map[string]any) {
				t.Helper()
				if err := saveJSONFile(store.SBConf, cfg, 0600); err != nil {
					t.Fatal(err)
				}
			}
			baseline := render()
			list[0][NodeDNSKey], list[1][NodeDNSKey] = "1.1.1.1", "https://dns.google"
			active := render()
			if got, _ := active["route"].(map[string]any)["default_domain_resolver"].(string); got != tc.expected {
				t.Fatalf("active default resolver = %q, want %q", got, tc.expected)
			}
			save(active)
			list[0][NodeDNSKey] = ""
			stillActive := render()
			if got, _ := stillActive["route"].(map[string]any)["default_domain_resolver"].(string); got != tc.expected {
				t.Fatalf("clearing one override lost the global resolver: %#v", stillActive)
			}
			if tc.name == "explicit replacement while enabled" {
				newResolver := map[string]any{"server": "system", "strategy": "ipv6_only"}
				stillActive["route"].(map[string]any)["default_domain_resolver"] = newResolver
				baseline["route"].(map[string]any)["default_domain_resolver"] = newResolver
			}
			save(stillActive)
			delete(list[1], NodeDNSKey)
			cleared := render()
			canonical := func(v any) string { b, _ := json.Marshal(v); return string(b) }
			if canonical(cleared) != canonical(baseline) {
				t.Fatalf("clearing final override did not match baseline: %s, want %s", canonical(cleared), canonical(baseline))
			}
		})
	}
}
