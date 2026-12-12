package policy

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// genPolicyNFT 曾遍历 map 生成规则行，相同输入产出不同脚本文本
// （规则不可 diff、无法 golden 测试、线上排查时顺序乱跳）。
func TestGenPolicyNFTIsDeterministic(t *testing.T) {
	mk := func(id, port int64) nodes.Node {
		return nodes.Node{
			"id":   json.Number(strconv.FormatInt(id, 10)),
			"type": "vless",
			"port": json.Number(strconv.FormatInt(port, 10)),
		}
	}
	list := []nodes.Node{mk(1, 443), mk(2, 8443), mk(3, 9443), mk(4, 10443), mk(5, 11443)}
	ipLimits := map[string]map[string]bool{
		"1": {"1.1.1.1": true, "2606:4700::1111": true},
		"2": {"2.2.2.2": true},
		"3": {"3.3.3.3": true},
		"4": {"4.4.4.4": true},
		"5": {"5.5.5.5": true},
	}
	paused := map[int64]bool{8443: true, 443: true}

	first := genPolicyNFT(paused, ipLimits, nil, nil, list)
	for i := 0; i < 200; i++ {
		if got := genPolicyNFT(paused, ipLimits, nil, nil, list); got != first {
			t.Fatalf("第 %d 次生成与首次不一致(map 迭代顺序泄漏到输出)\n--- want ---\n%s\n--- got ---\n%s",
				i, first, got)
		}
	}

	// 规则行必须按端口升序，便于人工核对
	var ports []int
	for _, line := range strings.Split(first, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "tcp dport ") || !strings.Contains(line, "ip saddr") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		p, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		ports = append(ports, p)
	}
	for i := 1; i < len(ports); i++ {
		if ports[i] < ports[i-1] {
			t.Errorf("IP limit 规则未按端口升序: %v", ports)
			break
		}
	}
}

// 策略脚本路径绝不能是计数规则文件：否则覆盖 sbx_traffic 计数表定义，
// 且 firewall.Nft.Repair 自愈时重放策略脚本，计数器永远建不回来。
func TestPolicyConfPathIsSeparateFromCounterRules(t *testing.T) {
	if got := DefaultPolicyConf("/etc/sbx"); got != "/etc/sbx/policy.nft" {
		t.Fatalf("默认策略脚本路径异常: %s", got)
	}
	if strings.HasSuffix(DefaultPolicyConf("/etc/sbx"), "/nft.conf") {
		t.Fatal("策略脚本路径不得与计数规则 nft.conf 相同")
	}
	// 空 policyConf 时也必须落到 policy.nft，不能回退成 nft.conf
	s := New(nil, "/tmp/sbxtest", "")
	if s.PolicyConfPath() != "/tmp/sbxtest/policy.nft" {
		t.Fatalf("空 policyConf 未回退到 policy.nft: %s", s.PolicyConfPath())
	}
}

// ---- 安全边界：策略脚本只操作 sbx_policy 表 --------------------------------
//
// 强制要求（不可回归）：SBX 只能管理自己创建的表。策略脚本绝不允许
// flush ruleset、绝不允许操作非 sbx_policy 的表/链，也绝不引用 iptables。
func TestPolicyNFTOnlyTouchesOwnTable(t *testing.T) {
	list := []nodes.Node{{
		"id": json.Number("1"), "type": "vless", "port": json.Number("443"),
	}}
	script := genPolicyNFT(map[int64]bool{443: true},
		map[string]map[string]bool{"1": {"1.1.1.1": true}}, nil, nil, list)

	if !strings.HasPrefix(script, "#!/usr/sbin/nft -f") {
		t.Errorf("策略脚本必须是 nft 脚本, 首行: %q", strings.SplitN(script, "\n", 2)[0])
	}
	if strings.Contains(script, "flush ruleset") {
		t.Fatalf("策略脚本绝不允许 flush ruleset:\n%s", script)
	}
	for _, bad := range []string{"iptables", "ip6tables", "SBX_IN", "SBX_OUT", "-A ", "-N "} {
		if strings.Contains(script, bad) {
			t.Errorf("策略脚本不应包含 iptables 痕迹 %q:\n%s", bad, script)
		}
	}
	// table / delete table 只能针对 sbx_policy
	for _, line := range strings.Split(script, "\n") {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(l, "table ") && !strings.HasPrefix(l, "delete ") &&
			!strings.HasPrefix(l, "flush ") {
			continue
		}
		if !strings.Contains(l, PolicyTable) {
			t.Errorf("策略脚本操作了非 %s 的对象: %q", PolicyTable, l)
		}
	}
	// 计数表绝不能出现在策略脚本里（否则会覆盖计数表定义）
	if strings.Contains(script, "sbx_traffic") {
		t.Errorf("策略脚本不得引用计数表 sbx_traffic:\n%s", script)
	}
}

// TestPolicyNFTProvinceRestriction 校验省份白名单的规则形态与顺序。
func TestPolicyNFTProvinceRestriction(t *testing.T) {
	list := []nodes.Node{
		{"id": json.Number("1"), "type": "vless", "port": json.Number("443")},
	}
	prov := map[string][]string{"1": {"1.2.9.0/24", "1.2.10.0/24"}}
	script := genPolicyNFT(nil, nil, nil, prov, list)

	// v4 集合：元素必须排序输出，方便人工核对与 golden 测试。
	if !strings.Contains(script, "set prov_1_v4 {\n        type ipv4_addr\n        flags interval\n        elements = { 1.2.10.0/24, 1.2.9.0/24 }") {
		t.Fatalf("省份 v4 集合不正确:\n%s", script)
	}
	// v6 集合必须存在且为空：让 `!= @空集` 恒真，IPv6 一律拒绝。
	if !strings.Contains(script, "set prov_1_v6 {\n        type ipv6_addr\n        flags interval\n    }") {
		t.Fatalf("省份 v6 集合应为空集且存在:\n%s", script)
	}
	for _, want := range []string{
		"tcp dport 443 ip saddr != @prov_1_v4 drop",
		"udp dport 443 ip saddr != @prov_1_v4 drop",
		"tcp dport 443 ip6 saddr != @prov_1_v6 drop",
		"udp dport 443 ip6 saddr != @prov_1_v6 drop",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("缺少规则 %q:\n%s", want, script)
		}
	}
	// 省份规则必须早于 IP limit 规则：来源省份判定不应依赖 slot 状态。
	if ipLimit := strings.Index(script, "ct state established"); ipLimit >= 0 {
		if strings.Index(script, "prov_1_v4 drop") > ipLimit {
			t.Error("省份规则应排在 IP limit 规则之前")
		}
	}
	// 确定性：重复生成必须一致。
	for i := 0; i < 20; i++ {
		if got := genPolicyNFT(nil, nil, nil, prov, list); got != script {
			t.Fatal("省份规则输出不确定")
		}
	}
	// 未配置省份的节点不得产生任何 prov_ 集合或规则。
	plain := genPolicyNFT(nil, nil, nil, nil, list)
	if strings.Contains(plain, "prov_") {
		t.Fatalf("无省份限制时不应出现 prov 规则:\n%s", plain)
	}
}

// TestProvinceKeys 只收录配了省份限制的节点，且值稳定。
func TestProvinceKeys(t *testing.T) {
	list := []nodes.Node{
		{"id": json.Number("1"), "type": "vless", "port": json.Number("443")},
		{"id": json.Number("2"), "type": "vless", "port": json.Number("444"),
			"provinces": []any{"广东", "广西"}},
	}
	keys := provinceKeys(list)
	if len(keys) != 1 {
		t.Fatalf("应只有 1 个受限节点, 实得 %v", keys)
	}
	if keys["2"] != "广东,广西" {
		t.Fatalf("省份串不正确: %q", keys["2"])
	}
}
