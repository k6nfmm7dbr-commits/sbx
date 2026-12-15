package nodes

import (
	"fmt"
	"sort"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

// AllowKey 是节点记录里「只允许访问的规则集」的字段名。
//
// 缺省或空数组表示不限制——这正是本次改动之前所有节点的行为，
// 因此老节点升级后语义不变。
const AllowKey = "allow"

// ruleSetTagPrefix 是 sbx 写入 sing-box 配置的 rule_set 标签前缀。
// 重建时按此前缀清理旧项，用户自建的 rule_set 不受影响。
const ruleSetTagPrefix = "sbx-rs-"

// RouteSetTagPrefix 导出给测试与外部诊断使用。
const RouteSetTagPrefix = ruleSetTagPrefix

// RuleSetTagOf 返回某个规则集在 sing-box 配置中的 tag。
func RuleSetTagOf(name string) string { return ruleSetTagPrefix + name }

// 可选的客户端延迟探测例外。历史节点默认开启，新策略可显式关闭。
// 路由只能按域名或后缀匹配，不能限制到探测 URL，也不限制端口；
// 开启后这些域名/后缀的其他流量同样获准，并不等于严格的服务白名单。
var (
	connectivityProbeDomains = []string{
		// Clash / Mihomo / sing-box 系客户端默认
		"www.gstatic.com",
		"connectivitycheck.gstatic.com",
		// v2rayN / v2rayNG / 部分 Clash 配置
		"www.google.com",
		// Clash Verge / Rev / OpenClash
		"cp.cloudflare.com",
		"speed.cloudflare.com",
		// Surge / Loon / Quantumult X 默认
		"www.apple.com",
		// Apple 设备联网检测
		"captive.apple.com",
		// Windows 联网检测
		"www.msftconnecttest.com",
		"www.msftncsi.com",
		// 手机系统联网检测
		"connectivitycheck.platform.hicloud.com",
		"wifi.vivo.com.cn",
		"connect.rom.miui.com",
		"connectivitycheck.android.com",
		// 部分客户端/机场面板用百度做连通性探测
		"www.baidu.com",
	}
	connectivityProbeSuffixes = []string{
		"gstatic.com",
		"msftconnecttest.com",
		"msftncsi.com",
	}
)

// 内置探测例外不包含 IP 目标。目的 IP 与域名混用时的解析和匹配行为
// 依赖 sing-box 版本及路由设置，不能仅凭是否出现 ip_cidr 推断。

// RulesPerLimitedNode 是两个辅助例外都开启、且服务名单有效时的规则条数：
// DNS / 探测域名 / 探测后缀 / 白名单 / 兜底拒绝。
// 禁用例外或名单完全失效时规则数会更少；拒绝规则始终存在。
const RulesPerLimitedNode = 5

// anyStrings 把字符串切片转成写配置用的 []any。
func anyStrings(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// AllowOf 返回当前可用于生成路由的规则集名。历史名称可能映射到当前清单；
// 原始名称和不能映射的项由 AccessOf 的 Selected 和 Issues 保留供修复。
// 不能用本函数返回值是否为空来判断是否受限，须使用 HasAllow。
func AllowOf(n Node) []string {
	if _, deny := n[DenyKey]; deny {
		return nil
	}
	return legacyRuleServicesOf(n)
}

func legacyRuleServicesOf(n Node) []string {
	items, _, _ := legacyAccessList(n, AllowKey)
	mapped, _ := ruleset.MigrateAllow(items)
	sort.Strings(mapped)
	return mapped
}

// HasAllow 按原始白名单配置的限制意图判断；损坏或全部失效不等于无限制。
// 黑名单使用单独的模式，不能把其降级哨兵 allow:null 当作白名单。
func HasAllow(n Node) bool {
	if _, deny := n[DenyKey]; deny {
		return false
	}
	_, limited, _ := legacyAccessList(n, AllowKey)
	return limited
}

// RuleServicesOf 返回节点引用的当前规则集名称，供缓存准备及规则更新使用。
// 这不是路由授权判断：即使损坏，仍返回可识别的名称供排查或修复。
func RuleServicesOf(n Node) []string {
	names := legacyRuleServicesOf(n)
	if _, deny := n[DenyKey]; deny {
		items, _, _ := legacyAccessList(n, DenyKey)
		for _, name := range items {
			if ruleset.Known(name) {
				names = append(names, name)
			}
		}
	}
	return sortedUnique(names)
}

// isManagedInboundList 判断一条 route 规则的 inbound 是否完全由 sbx 节点组成。
//
// 这是识别「这条规则是 sbx 生成的」的唯一依据——sing-box 的 JSON 解析是严格的，
// 不允许未知字段，因此没法给自己生成的规则打标记。约定：凡是 inbound 全为
// sbx-n<数字> 的规则都归 sbx 所有，重建时清掉重来。
func isManagedInboundList(v any) bool {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	for _, e := range arr {
		s, ok := e.(string)
		if !ok || !isManagedTag(s) {
			return false
		}
	}
	return true
}

// limitedNodes 返回配了服务限制的节点，按 id 排序以保证生成结果稳定。
func limitedNodes(list []Node) []Node {
	var out []Node
	for _, n := range list {
		if _, deny := n[DenyKey]; deny || HasAllow(n) {
			out = append(out, n)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return IDString(out[i]) < IDString(out[j])
	})
	return out
}

// BuildRoute 重建 route 中由 sbx 管理的服务访问规则及引用的 rule_set。
// 黑名单仅拒绝匹配项，其他流量继续走既有路由；损坏或未就绪时拒绝整个入站。
// 用户自己写的 rule_set 与 route 规则原样保留。
//
// 生成的规则形如（以配了 Google+TikTok 的节点为例）：
//
//	{ "inbound": ["sbx-n2"], "port": [53], "action": "route", ... }          ← DNS 放行
//	{ "inbound": ["sbx-n2"], "domain": ["www.gstatic.com", ...], ... }       ← 延迟探测放行
//	{ "inbound": ["sbx-n2"], "domain_suffix": ["gstatic.com", ...], ... }    ← 延迟探测放行
//	{ "inbound": ["sbx-n2"], "rule_set": ["sbx-rs-Google","sbx-rs-TikTok"],
//	  "action": "route", "outbound": "direct" }                              ← 白名单内放行
//	{ "inbound": ["sbx-n2"], "action": "reject" }                            ← 其余一律拒绝
//
// 每条都带 inbound 条件，因此只影响该节点——这是「一个自用、一个给员工」能
// 共存于同一个 sing-box 进程的关键。
//
// 顺序上 sbx 规则必须排在用户规则之前：白名单的语义是「除这些以外都不许」，
// 一旦被后面某条规则先匹配走（例如用户写的 geosite:cn → direct），限制就被绕过了。
func BuildRoute(cfg map[string]any, list []Node, ruleSetDir string) error {
	route, ok := cfg["route"].(map[string]any)
	if !ok {
		return fmt.Errorf("读取 sing-box 配置失败: route 必须是对象")
	}
	for _, key := range []string{"rules", "rule_set"} {
		if raw := route[key]; raw != nil {
			if _, ok := raw.([]any); !ok {
				return fmt.Errorf("读取 sing-box 配置失败: route.%s 必须是数组", key)
			}
		}
	}
	final, _ := route["final"].(string)
	if final == "" {
		final = "direct"
	}

	limited := limitedNodes(list)
	needed := make(map[string]bool)
	addRuleTags := func(names []string) []any {
		tags := make([]any, len(names))
		for i, name := range names {
			needed[name] = true
			tags[i] = RuleSetTagOf(name)
		}
		return tags
	}

	// A cache file may be shared across many denylist nodes. Validate it
	// only once per rebuild; legacy allowlists deliberately keep old behavior.
	cache := make(map[string]bool)
	cached := func(name string) bool {
		if valid, ok := cache[name]; ok {
			return valid
		}
		valid := ruleset.Cached(ruleSetDir, name)
		cache[name] = valid
		return valid
	}
	var denies []any
	for _, n := range limited {
		if _, present := n[DenyKey]; !present {
			continue
		}
		rule := map[string]any{"inbound": []any{TagOf(IDString(n))}, "action": "reject"}
		names, issues := storedDeny(n)
		if len(issues) == 0 && validateDenyCache(names, cached) == nil {
			rule["rule_set"] = addRuleTags(names)
		}
		// No rule_set on error means unconditional reject for this inbound.
		// A partial denylist would allow destinations from the missing sets.
		denies = append(denies, rule)
	}

	// ---- rules：先放 sbx 黑名单和白名单规则，再保留用户规则 ----
	userRules := make([]any, 0)
	if raw, ok := route["rules"].([]any); ok {
		for _, it := range raw {
			if m, isMap := it.(map[string]any); isMap && isManagedInboundList(m["inbound"]) {
				continue
			}
			userRules = append(userRules, it)
		}
	}
	probeDomains := anyStrings(connectivityProbeDomains)
	probeSuffixes := anyStrings(connectivityProbeSuffixes)

	managed := make([]any, 0, len(limited)*RulesPerLimitedNode)
	for _, n := range limited {
		if _, deny := n[DenyKey]; deny {
			continue
		}
		tag := TagOf(IDString(n))
		names := addRuleTags(AllowOf(n))
		// 历史兼容例外可以逐项关闭。端口 53 是端口放行而非 DNS
		// 协议认证；探测放行也是域名级而非指定 URL，均可能扩大访问范围。
		access := AccessOf(n).Services
		if access.DNS {
			managed = append(managed, map[string]any{
				"inbound":  []any{tag},
				"port":     []any{53},
				"action":   "route",
				"outbound": final,
			})
		}
		if access.Probes {
			managed = append(managed, map[string]any{
				"inbound":  []any{tag},
				"domain":   probeDomains,
				"action":   "route",
				"outbound": final,
			})
			managed = append(managed, map[string]any{
				"inbound":       []any{tag},
				"domain_suffix": probeSuffixes,
				"action":        "route",
				"outbound":      final,
			})
		}
		// 全部旧服务失效时不写空 rule_set，而保留兜底 reject。
		if len(names) > 0 {
			managed = append(managed, map[string]any{
				"inbound":  []any{tag},
				"rule_set": names,
				"action":   "route",
				"outbound": final,
			})
		}
		// 4) 其余一律拒绝。必须最后，reject 是无条件匹配。
		managed = append(managed, map[string]any{
			"inbound": []any{tag},
			"action":  "reject",
		})
	}

	// ---- rule_set：保留用户自建项，只生成真正引用的 sbx 项 ----
	ruleSets := make([]any, 0, len(needed))
	if raw, ok := route["rule_set"].([]any); ok {
		for _, it := range raw {
			if m, isMap := it.(map[string]any); isMap {
				if tag, _ := m["tag"].(string); strings.HasPrefix(tag, ruleSetTagPrefix) {
					continue
				}
			}
			ruleSets = append(ruleSets, it)
		}
	}
	names := make([]string, 0, len(needed))
	for name := range needed {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ruleSets = append(ruleSets, map[string]any{
			"tag":    RuleSetTagOf(name),
			"type":   "local",
			"format": "source",
			"path":   ruleset.FilePath(ruleSetDir, name),
		})
	}

	// 清理空键，避免给没用到这些字段的配置留下无意义的 "rules": []。
	if len(ruleSets) == 0 {
		delete(route, "rule_set")
	} else {
		route["rule_set"] = ruleSets
	}
	if len(denies)+len(managed)+len(userRules) == 0 {
		delete(route, "rules")
	} else {
		route["rules"] = append(append(denies, managed...), userRules...)
	}
	return nil
}
