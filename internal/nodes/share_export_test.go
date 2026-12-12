package nodes

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestBuildShareOutbound(t *testing.T) {
	for _, tc := range []struct {
		name, proto string
		fields      Node
		want        map[string]any
	}{
		{"Reality", "vless", Node{"uuid": "dummy-uuid", "flow": "xtls-rprx-vision", "sni": "sni.example", "public_key": "dummy-public", "short_id": "abcd"},
			map[string]any{"uuid": "dummy-uuid", "flow": "xtls-rprx-vision", "tls": map[string]any{
				"enabled": true, "server_name": "sni.example", "utls": map[string]any{"enabled": true, "fingerprint": "chrome"},
				"reality": map[string]any{"enabled": true, "public_key": "dummy-public", "short_id": "abcd"},
			}}},
		{"no-flow", "vless", Node{"uuid": "dummy-uuid", "sni": "sni.example", "public_key": "dummy-public", "short_id": ""},
			map[string]any{"uuid": "dummy-uuid", "tls": map[string]any{
				"enabled": true, "server_name": "sni.example", "utls": map[string]any{"enabled": true, "fingerprint": "chrome"},
				"reality": map[string]any{"enabled": true, "public_key": "dummy-public", "short_id": ""},
			}}},
		{"Shadowsocks", "shadowsocks", Node{"method": SS2022Method256, "password": "dummy+/="}, map[string]any{"method": SS2022Method256, "password": "dummy+/="}},
		{"legacy Shadowsocks", "shadowsocks", Node{"password": "dummy"}, map[string]any{"method": SS2022Method128, "password": "dummy"}},
		{"Trojan", "trojan", Node{"password": "a:/+% 字", "sni": "sni.example"}, map[string]any{"password": "a:/+% 字", "tls": map[string]any{"enabled": true, "insecure": true, "server_name": "sni.example"}}},
		{"AnyTLS", "anytls", Node{"password": "dummy", "sni": "sni.example"}, map[string]any{"password": "dummy", "tls": map[string]any{"enabled": true, "insecure": true, "server_name": "sni.example"}}},
		{"SOCKS5", "socks", Node{"username": "real-user", "password": "dummy"}, map[string]any{"version": "5", "username": "real-user", "password": "dummy"}},
		{"default SOCKS5 user", "socks", Node{"password": "dummy"}, map[string]any{"version": "5", "username": "u", "password": "dummy"}},
		{"no SOCKS5 auth", "socks", Node{"username": "ignored"}, map[string]any{"version": "5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := tc.fields
			n["id"], n["type"], n["port"], n["name"] = 8, tc.proto, json.Number("9443"), "测试节点"
			for _, field := range []string{"private_key", "cert", "key", "psk", "node_dns", "access", "token", "log"} {
				n[field] = "not part of the export"
			}
			tc.want["type"], tc.want["tag"], tc.want["server"], tc.want["server_port"] = tc.proto, "测试节点-IPv6", "2001:db8::4", int64(9443)
			if got := BuildShareOutbound(n, "[2001:db8::4]", "-IPv6"); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("outbound = %#v; want %#v", got, tc.want)
			}
		})
	}
}

func TestBuildShareOutboundUnavailable(t *testing.T) {
	for _, node := range []Node{
		{"type": "snell", "port": 443, "psk": "dummy", "version": 6},
		{"type": "unknown", "port": 443},
		{"type": "socks", "port": 65536},
		{"type": "socks", "port": 4.5},
		{"type": "vless", "port": 443, "uuid": "dummy", "sni": "node.example", "short_id": "ab"},
		{"type": "anytls", "port": 443, "sni": "node.example"},
		{"type": "trojan", "port": 443, "password": []string{"not a string"}},
	} {
		if BuildShareOutbound(node, "node.example", "") != nil {
			t.Errorf("unexpected outbound for %s", Str(node, "type"))
		}
	}
	node := Node{"type": "socks", "port": 443}
	for _, host := range []string{"", "SERVER_IP", "https://node.example", "node.example:443", "user:pass@node.example", "2001:db8::1%eth0", "[192.0.2.5]", "[2001:db8::4]:443", "a..example"} {
		if BuildShareOutbound(node, host, "") != nil {
			t.Errorf("unexpected outbound for host %q", host)
		}
	}
	for _, host := range []string{"node.example", "192.0.2.5", "2001:db8::4"} {
		if out := BuildShareOutbound(node, host, ""); out["server"] != host || out["tag"] != "socks" {
			t.Errorf("address or tag mismatch for %q", host)
		}
	}
}
