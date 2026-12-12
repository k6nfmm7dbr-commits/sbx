package nodes

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

const NodeDNSKey = "node_dns"

// ValidateNodeDNS does not resolve hostnames or probe endpoints. Node DNS
// is trusted administrator configuration, not a sandbox for untrusted URLs.
func ValidateNodeDNS(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := nodeDNSTransport(raw)
	return err
}

// nodeDNSTransport translates either a bare public IP (UDP/53), or a DoH URL.
func nodeDNSTransport(raw string) (map[string]any, error) {
	if addr, err := netip.ParseAddr(raw); err == nil {
		if !publicNodeDNSIP(addr) {
			return nil, fmt.Errorf("node_dns: plain DNS requires a public IP address")
		}
		return map[string]any{"type": "udp", "server": addr.String(), "server_port": 53}, nil
	}
	u, err := parseNodeDNS(raw)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	path := u.EscapedPath()
	if path == "" {
		path = "/dns-query"
	}
	server := map[string]any{"type": "https", "server": host, "path": path}
	if port := u.Port(); port != "" {
		p, _ := strconv.Atoi(port)
		server["server_port"] = p
	}
	if ip, err := netip.ParseAddr(host); err != nil {
		server["domain_resolver"] = nodeDNSLocal
	} else if ip.Is6() && (server["server_port"] == nil || server["server_port"] == 443) {
		// sing-box v1.14.3 needs an explicit bracketed IPv6 authority here.
		server["headers"] = map[string]any{"Host": "[" + host + "]"}
	}
	return server, nil
}

func parseNodeDNS(raw string) (*url.URL, error) {
	// The HTTPS transport accepts a path but has no query/fragment option.
	invalid := fmt.Errorf("node_dns: expected an HTTPS DoH URL with a public hostname or IP, without credentials, query, or fragment")
	if len(raw) > 2048 || strings.ContainsAny(raw, "?#\\") || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, invalid
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Host == "" ||
		strings.ContainsRune(u.Path, '\\') || strings.ContainsFunc(u.Path, unicode.IsControl) {
		return nil, invalid
	}
	host, port := u.Hostname(), u.Port()
	if port != "" {
		if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
			return nil, invalid
		}
	}
	addr, ipErr := netip.ParseAddr(host)
	authority := host
	if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	if port != "" {
		authority = net.JoinHostPort(host, port)
	}
	if authority != u.Host || (ipErr == nil && !publicNodeDNSIP(addr)) || (ipErr != nil && !publicNodeDNSName(host)) {
		return nil, invalid
	}
	return u, nil
}

var nodeDNSNonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}
var nodeDNSGlobalIPv6 = netip.MustParsePrefix("2000::/3")

func publicNodeDNSIP(a netip.Addr) bool {
	if a.Zone() != "" || a.Is4In6() || !a.IsGlobalUnicast() || a.IsPrivate() || (a.Is6() && !nodeDNSGlobalIPv6.Contains(a)) {
		return false
	}
	for _, prefix := range nodeDNSNonPublic {
		if prefix.Contains(a) {
			return false
		}
	}
	return true
}

func publicNodeDNSName(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	labels := strings.Split(host, ".")
	if len(host) > 253 || len(labels) < 2 {
		return false
	}
	tld := labels[len(labels)-1]
	// Exclude private/special DNS suffixes and ambiguous numeric IP spellings.
	switch tld {
	case "localhost", "local", "localdomain", "internal", "lan", "home", "corp", "test", "invalid", "example", "onion", "arpa":
		return false
	}
	if tld == "" || tld[0] < 'a' || tld[0] > 'z' {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func applyNodeDNSFlag(p *parsed, n Node) error {
	if raw, present := p.flags["node-dns"]; present {
		if err := ValidateNodeDNS(raw); err != nil {
			return err
		}
		if raw == "" {
			delete(n, NodeDNSKey)
		} else {
			n[NodeDNSKey] = raw
		}
	}
	return nil
}
