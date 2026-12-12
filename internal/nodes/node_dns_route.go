package nodes

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// The namespace is reserved for generated configuration. Remove previous
// artifacts before working out the original DNS/default outbound order.
const nodeDNSPrefix = "sbx-node-dns-"
const nodeDNSLocal = nodeDNSPrefix + "local"

// Record ownership in a generated node transport's tag; this adds neither
// an unused transport nor fields outside sing-box's schema. Bind the marker
// to the exact synthesized string, not to a later operator-chosen resolver.
func defaultResolverMarker(tag string) string {
	return fmt.Sprintf("-default-%x", sha256.Sum256([]byte(tag)))
}

func copyObject(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func withoutNodeDNS(items []any, key string) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		m, _ := item.(map[string]any)
		if !strings.HasPrefix(Str(m, key), nodeDNSPrefix) {
			out = append(out, item)
		}
	}
	return out
}

// buildNodeDNS runs after BuildRoute. Use an egress resolver rather than a
// non-terminal resolve action: the latter changes IP-based route/allowlist
// matching and can fail before the existing reject or hijack action runs.
func buildNodeDNS(cfg map[string]any, nodes []Node) error {
	route := cfg["route"].(map[string]any)
	rawRules, _ := route["rules"].([]any)
	baseRules := withoutNodeDNS(rawRules, "outbound")
	if len(baseRules) != len(rawRules) {
		if len(baseRules) == 0 {
			delete(route, "rules")
		} else {
			route["rules"] = baseRules
		}
	}
	rawOut, _ := cfg["outbounds"].([]any)
	baseOut := withoutNodeDNS(rawOut, "tag")
	if len(rawOut) != len(baseOut) {
		cfg["outbounds"] = baseOut
	}
	dns, _ := cfg["dns"].(map[string]any)
	rawServers, _ := dns["servers"].([]any)
	if current, _ := route["default_domain_resolver"].(string); current != "" {
		// Older builds only recorded ownership when synthesizing the reserved
		// local tag. Do not guess ownership of a legacy plain resolver string.
		marker := defaultResolverMarker(current)
		if current == nodeDNSLocal {
			delete(route, "default_domain_resolver")
		} else {
			for _, raw := range rawServers {
				server, _ := raw.(map[string]any)
				tag, marked := strings.CutSuffix(Str(server, "tag"), marker)
				id, generated := strings.CutPrefix(tag, nodeDNSPrefix)
				if marked && generated && isManagedTag(TagOf(id)) {
					delete(route, "default_domain_resolver")
					break
				}
			}
		}
	}
	servers := withoutNodeDNS(rawServers, "tag")
	if len(servers) != len(rawServers) {
		if len(servers) != 0 {
			dns["servers"] = servers
		} else {
			delete(dns, "servers")
			if len(dns) == 0 {
				delete(cfg, "dns")
			}
		}
	}

	type resolver struct {
		inbound string
		server  map[string]any
	}
	var resolvers []resolver
	for _, n := range nodes {
		value, present := n[NodeDNSKey]
		if !present || value == "" {
			continue
		}
		raw, ok := value.(string)
		if !ok {
			return fmt.Errorf("node %s: node_dns must be a string", IDString(n))
		}
		server, err := nodeDNSTransport(raw)
		if err != nil {
			return fmt.Errorf("node %s: %w", IDString(n), err)
		}
		server["tag"] = nodeDNSPrefix + IDString(n)
		resolvers = append(resolvers, resolver{TagOf(IDString(n)), server})
	}
	if len(resolvers) == 0 {
		return nil
	}
	if v, exists := cfg["dns"]; exists {
		dns, _ = v.(map[string]any)
		if dns == nil {
			return fmt.Errorf("sing-box dns must be an object")
		}
		if v, exists := dns["servers"]; exists {
			if _, ok := v.([]any); !ok {
				return fmt.Errorf("sing-box dns.servers must be an array")
			}
		}
	} else {
		dns = map[string]any{}
	}

	// Use a dedicated local server for DoH bootstrap (no per-node lookup
	// recursion). If servers were absent, local must remain first, otherwise
	// the first DoH server would silently become the global default resolver.
	// Before adding transports, make the kernel's implicit single-server
	// default explicit. With multiple transports sing-box 1.14 requires it.
	if route["default_domain_resolver"] == nil || route["default_domain_resolver"] == "" {
		switch len(servers) {
		case 0:
			route["default_domain_resolver"] = nodeDNSLocal
		case 1:
			server, _ := servers[0].(map[string]any)
			tag := Str(server, "tag")
			if tag == "" {
				tag = "0" // sing-box's implicit tag for the first transport
			}
			route["default_domain_resolver"] = tag
			resolvers[0].server["tag"] = Str(resolvers[0].server, "tag") + defaultResolverMarker(tag)
		}
	}
	needLocal := len(servers) == 0
	for _, r := range resolvers {
		needLocal = needLocal || r.server["domain_resolver"] != nil
	}
	if needLocal {
		servers = append(servers, map[string]any{"type": "local", "tag": nodeDNSLocal})
	}
	for _, r := range resolvers {
		servers = append(servers, r.server)
	}
	dns["servers"] = servers
	cfg["dns"] = dns

	// Preserve the first outbound and existing direct dialer settings. Only
	// substitute a direct egress, never route traffic around another outbound.
	directs := make(map[string]map[string]any)
	out := baseOut
	final := Str(route, "final")
	if len(baseOut) == 0 && (final == "" || final == "direct") {
		// The kernel's implicit direct fallback would disappear if we made
		// the first outbound a DNS clone. Materialize that fallback only in
		// the generated configuration (tagged cleanup is handled separately).
		return fmt.Errorf("node_dns requires an explicit direct outbound when outbounds is empty")
	}
	for i, x := range baseOut {
		m, _ := x.(map[string]any)
		tag := outboundTag(m, i)
		if Str(m, "type") == "direct" {
			directs[tag] = m
		}
	}
	cloneTags := make(map[string][]string)
	variants := func(tag string) []string {
		if tags, ok := cloneTags[tag]; ok {
			return tags
		}
		original := directs[tag]
		if original == nil {
			return nil
		}
		tags := make([]string, 0, len(resolvers))
		for _, r := range resolvers {
			clone := copyObject(original)
			cloneTag := fmt.Sprintf("%segress-%d-%s", nodeDNSPrefix, len(cloneTags), r.inbound)
			clone["tag"] = cloneTag
			resolverOptions, hasResolverOptions := original["domain_resolver"].(map[string]any)
			if original["domain_resolver"] == nil || original["domain_resolver"] == "" {
				resolverOptions, hasResolverOptions = route["default_domain_resolver"].(map[string]any)
			}
			resolverTag := Str(r.server, "tag")
			if hasResolverOptions {
				options := copyObject(resolverOptions)
				options["server"] = resolverTag
				clone["domain_resolver"] = options
			} else {
				clone["domain_resolver"] = resolverTag
			}
			out = append(out, clone)
			tags = append(tags, cloneTag)
		}
		cloneTags[tag] = tags
		return tags
	}

	// Duplicate each terminal direct route immediately before itself, guarded
	// by the node and not-port-53 predicates. Keep the original route as the
	// fallback for every other connection. Nonterminal actions and all other
	// terminal actions stay in their original order.
	var rules []any
	for _, raw := range baseRules {
		m, _ := raw.(map[string]any)
		if action := Str(m, "action"); action == "" || action == "route" {
			if port, _ := toInt(m["override_port"]); port != 53 {
				if tags := variants(Str(m, "outbound")); len(tags) != 0 {
					for i, tag := range tags {
						rules = append(rules, nodeDNSRoute(resolvers[i].inbound, tag, m))
					}
				}
			}
		}
		rules = append(rules, raw)
	}
	for i, tag := range variants(final) {
		rules = append(rules, nodeDNSRoute(resolvers[i].inbound, tag, nil))
	}
	if len(out) != len(baseOut) {
		cfg["outbounds"] = out
		route["rules"] = rules
	}
	return nil
}

func nodeDNSRoute(inbound, outbound string, original map[string]any) map[string]any {
	guard := []any{
		map[string]any{"inbound": []any{inbound}},
		map[string]any{"port": []any{53}, "invert": true},
	}
	out := map[string]any{"type": "logical", "mode": "and", "action": "route", "outbound": outbound}
	if original != nil {
		match := copyObject(original)
		// Terminal action options belong to the outer rule, not its match.
		// List corresponds to RawRouteOptionsActionOptions in sing-box.
		for _, k := range []string{"override_address", "override_port", "network_strategy", "fallback_delay", "udp_disable_domain_unmapping", "udp_connect", "udp_timeout", "tls_fragment", "tls_fragment_fallback_delay", "tls_record_fragment", "tls_spoof", "tls_spoof_method"} {
			if v, ok := match[k]; ok {
				out[k] = v
				delete(match, k)
			}
		}
		delete(match, "action")
		delete(match, "outbound")
		unconditional := true
		for k := range match {
			if k != "type" && k != "invert" {
				unconditional = false
				break
			}
		}
		if !unconditional {
			guard = append(guard, match)
		}
	}
	out["rules"] = guard
	return out
}
