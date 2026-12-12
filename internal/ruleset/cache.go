package ruleset

import (
	"bytes"
	"encoding/json"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// cacheValid 做本地 source 规则集的有界结构与常见字段校验。它不是策略
// 审批，也不能替代实际运行版本的 sing-box check；未知字段/版本按未就绪
// 处理，而不是把任何以 '{' 开头的文件当作可用规则集。
func cacheValid(path string) bool {
	// 避免为超大文件分配内存，也不读取设备、管道或目录。
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxCompiledSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxCompiledSize {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCompiledSize+1))
	return err == nil && validSourceData(data)
}

func validSourceData(data []byte) bool {
	if len(data) == 0 || len(data) > maxCompiledSize {
		return false
	}
	var src struct {
		Version int               `json:"version"`
		Rules   []json.RawMessage `json:"rules"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&src); err != nil {
		return false
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return false
	}
	if src.Version < 1 || src.Version > sourceRuleVersion || len(src.Rules) == 0 {
		return false
	}
	for _, rule := range src.Rules {
		if !validHeadlessRule(rule, 0) {
			return false
		}
	}
	return true
}

// 以下字段覆盖 sing-box 1.14 source headless rule 的常见字段；尚未支持的
// 字段保守视为未就绪，避免把无法理解的规则误报为已验证。
var cacheStringFields = map[string]bool{
	"network": true, "domain": true, "domain_suffix": true, "domain_keyword": true,
	"domain_regex": true, "source_ip_cidr": true, "ip_cidr": true,
	"source_port_range": true, "port_range": true, "process_name": true,
	"process_path": true, "process_path_regex": true, "package_name": true,
	"package_name_regex": true, "network_type": true, "wifi_ssid": true,
	"wifi_bssid": true, "default_interface_address": true,
}

func validHeadlessRule(raw json.RawMessage, depth int) bool {
	if depth > 32 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return false
	}
	typ := "default"
	if v, ok := fields["type"]; ok && (string(bytes.TrimSpace(v)) == "null" || json.Unmarshal(v, &typ) != nil || typ == "") {
		return false
	}
	if typ == "logical" {
		var mode string
		var rules []json.RawMessage
		if json.Unmarshal(fields["mode"], &mode) != nil || (mode != "and" && mode != "or") ||
			json.Unmarshal(fields["rules"], &rules) != nil || len(rules) == 0 {
			return false
		}
		for k, v := range fields {
			switch k {
			case "type", "mode", "rules":
			case "invert":
				if !validBool(v) {
					return false
				}
			default:
				return false
			}
		}
		for _, child := range rules {
			if !validHeadlessRule(child, depth+1) {
				return false
			}
		}
		return true
	}
	if typ != "default" {
		return false
	}
	matched := false
	for key, value := range fields {
		switch {
		case key == "type":
		case key == "invert":
			if !validBool(value) {
				return false
			}
		case key == "network_is_expensive" || key == "network_is_constrained":
			var b bool
			if !validBool(value) || json.Unmarshal(value, &b) != nil {
				return false
			}
			matched = matched || b
		case key == "port" || key == "source_port":
			if !validPorts(value) {
				return false
			}
			matched = true
		case key == "query_type":
			if !validQueryTypes(value) {
				return false
			}
			matched = true
		case key == "network_interface_address":
			var m map[string]json.RawMessage
			if json.Unmarshal(value, &m) != nil || len(m) == 0 {
				return false
			}
			for k, v := range m {
				if k == "" || !validStrings(v, "ip_cidr") {
					return false
				}
			}
			matched = true
		case cacheStringFields[key]:
			if !validStrings(value, key) {
				return false
			}
			matched = true
		default:
			return false
		}
	}
	// 空规则或只有 invert 的规则可能产生不期望的宽匹配。
	return matched
}

func validBool(raw json.RawMessage) bool {
	// Unmarshal null 到 bool 不报错，因此显式拒绝。
	if string(bytes.TrimSpace(raw)) == "null" {
		return false
	}
	var b bool
	return json.Unmarshal(raw, &b) == nil
}

func validStrings(raw json.RawMessage, kind string) bool {
	var one string
	var vals []string
	if json.Unmarshal(raw, &one) == nil && string(raw) != "null" {
		vals = []string{one}
	} else if json.Unmarshal(raw, &vals) != nil || len(vals) == 0 {
		return false
	}
	for _, s := range vals {
		if s == "" || strings.TrimSpace(s) != s || strings.ContainsAny(s, "\x00\r\n") {
			return false
		}
		switch kind {
		case "domain", "domain_suffix", "domain_keyword":
			// 目的域名不是 URL、通配符表达式或带空白的文本。
			if strings.ContainsAny(s, " \t*/:@?#\\\\") {
				return false
			}
			if kind != "domain_keyword" {
				d := strings.TrimPrefix(s, ".")
				d = strings.TrimSuffix(d, ".")
				if d == "" || strings.Contains(d, "..") || len(d) > 253 {
					return false
				}
			}
		case "network":
			if s != "tcp" && s != "udp" && s != "icmp" {
				return false
			}
		case "ip_cidr", "source_ip_cidr", "default_interface_address":
			if _, err := netip.ParsePrefix(s); err != nil {
				if _, err := netip.ParseAddr(s); err != nil {
					return false
				}
			}
		case "domain_regex", "process_path_regex", "package_name_regex":
			if _, err := regexp.Compile(s); err != nil {
				return false
			}
		case "port_range", "source_port_range":
			if !validPortRange(s) {
				return false
			}
		}
	}
	return true
}

func validPortRange(s string) bool {
	left, right, ok := strings.Cut(s, ":")
	if !ok || (left == "" && right == "") {
		return false
	}
	lo, hi := 0, 65535
	if left != "" {
		v, err := strconv.Atoi(left)
		if err != nil || v < 0 || v > 65535 {
			return false
		}
		lo = v
	}
	if right != "" {
		v, err := strconv.Atoi(right)
		if err != nil || v < 0 || v > 65535 {
			return false
		}
		hi = v
	}
	return lo <= hi
}

func validPorts(raw json.RawMessage) bool {
	var one int
	var vals []int
	if json.Unmarshal(raw, &one) == nil && string(raw) != "null" {
		vals = []int{one}
	} else if json.Unmarshal(raw, &vals) != nil || len(vals) == 0 {
		return false
	}
	for _, p := range vals {
		if p < 0 || p > 65535 {
			return false
		}
	}
	return true
}

func validQueryTypes(raw json.RawMessage) bool {
	var vals []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		if json.Unmarshal(raw, &vals) != nil || len(vals) == 0 {
			return false
		}
	} else {
		vals = []json.RawMessage{raw}
	}
	for _, v := range vals {
		if string(v) == "null" {
			return false
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			if s == "" || strings.TrimSpace(s) != s {
				return false
			}
			continue
		}
		var n int
		if json.Unmarshal(v, &n) != nil || n < 0 || n > 65535 {
			return false
		}
	}
	return true
}
