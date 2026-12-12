package nodes

import (
	"net/netip"
	"regexp"
	"strings"
)

// BuildShareOutbound projects only client-side fields from a single managed node.
// Nil means that the node/endpoint cannot be exported. A share URI can still
// be available, e.g. for Snell or before a share host has been configured.
func BuildShareOutbound(n Node, host, labelSuffix string) map[string]any {
	port, ok := strictInt64(n["port"])
	if !ok || port < 1 || port > 65535 {
		return nil
	}
	server := shareOutboundServer(host)
	if server == "" {
		return nil
	}
	typ, _ := n["type"].(string)
	tag, _ := n["name"].(string)
	if tag == "" {
		tag = typ
	}
	out := map[string]any{"type": typ, "tag": tag + labelSuffix, "server": server, "server_port": port}
	password, _ := n["password"].(string)
	sni, _ := n["sni"].(string)
	switch typ {
	case "vless":
		uuid, _ := n["uuid"].(string)
		pub, _ := n["public_key"].(string)
		sid, hasShortID := n["short_id"].(string)
		if uuid == "" || sni == "" || pub == "" || !hasShortID {
			return nil
		}
		out["uuid"] = uuid
		if flow, _ := n["flow"].(string); flow != "" {
			out["flow"] = flow
		}
		out["tls"] = map[string]any{
			"enabled": true, "server_name": sni,
			"utls":    map[string]any{"enabled": true, "fingerprint": "chrome"},
			"reality": map[string]any{"enabled": true, "public_key": pub, "short_id": sid},
		}
	case "shadowsocks":
		if password == "" {
			return nil
		}
		method, _ := n["method"].(string)
		if method == "" {
			method = SS2022Method128 // same legacy default as BuildInbound
		}
		out["method"], out["password"] = method, password
	case "trojan", "anytls":
		if password == "" {
			return nil
		}
		out["password"] = password
		// Match LinkFor: SBX provisions self-signed TLS for these nodes.
		// Never read or export the server certificate/key paths; the UI warns
		// that the generated outbound does not verify the server certificate.
		out["tls"] = map[string]any{"enabled": true, "server_name": sni, "insecure": true}
	case "socks":
		out["version"] = "5"
		if password != "" {
			username, _ := n["username"].(string)
			if username == "" {
				username = "u" // same default as BuildInbound and LinkFor
			}
			out["username"], out["password"] = username, password
		}
	default:
		// In particular, do not synthesize an upstream sing-box Snell outbound.
		return nil
	}
	return out
}

var shareDNSLabel = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func shareOutboundServer(raw string) string {
	host := strings.TrimSpace(raw)
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		return host
	}
	// Brackets are URI authority syntax, not part of sing-box's server field.
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		literal := host[1 : len(host)-1]
		if ip, err := netip.ParseAddr(literal); err == nil && ip.Is6() && ip.Zone() == "" {
			return literal
		}
		return ""
	}
	// Accept an ASCII/punycode DNS name, not a URL, authority or placeholder.
	name := strings.TrimSuffix(host, ".")
	if len(name) > 253 || strings.EqualFold(name, "SERVER_IP") {
		return ""
	}
	for _, label := range strings.Split(name, ".") {
		if !shareDNSLabel.MatchString(label) {
			return ""
		}
	}
	return host
}
