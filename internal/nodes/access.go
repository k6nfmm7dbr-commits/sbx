package nodes

import (
	"fmt"
	"sort"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

const (
	AccessModeAll       = "all"
	AccessModeAllowlist = "allowlist"
	AccessModeDenylist  = "denylist"
	DenyKey             = "deny"
	accessOptionsKey    = "access_options"
)

// AccessConfig 是服务目的地和连接来源的统一视图。Issues 仅由读取端产生，
// 用来报告不可识别的历史数据；不能把它当作新的策略输入。
// 持久化仍只使用 allow、deny、provinces 和 access_options，避免两份事实源分叉。
type AccessConfig struct {
	Services ServiceAccess `json:"services"`
	Sources  SourceAccess  `json:"sources"`
	Issues   []string      `json:"issues,omitempty"`
}

type ServiceAccess struct {
	Mode     string   `json:"mode"`
	Selected []string `json:"selected"`
	DNS      bool     `json:"dns"`
	Probes   bool     `json:"probes"`
}

type SourceAccess struct {
	Mode      string   `json:"mode"`
	Provinces []string `json:"provinces"`
}

// legacyAccessList 与旧数据兼容：缺省和空数组代表无限制；显式 null、
// 错误类型或非空但损坏的数组均保留限制意图，即使没有可读取的字符串。
func legacyAccessList(n Node, key string) (items []string, restricted bool, issues []string) {
	raw, exists := n[key]
	if !exists {
		return nil, false, nil
	}
	if raw == nil {
		return nil, true, []string{fmt.Sprintf("%s 为 null，已保留访问限制", key)}
	}
	var values []any
	switch v := raw.(type) {
	case []string:
		values = make([]any, len(v))
		for i, s := range v {
			values[i] = s
		}
	case []any:
		values = v
	default:
		return nil, true, []string{fmt.Sprintf("%s 不是数组，已保留访问限制", key)}
	}
	if len(values) == 0 {
		return nil, false, nil
	}
	seen := make(map[string]bool, len(values))
	for i, v := range values {
		s, ok := v.(string)
		if !ok {
			issues = append(issues, fmt.Sprintf("%s[%d] 不是字符串", key, i))
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" {
			issues = append(issues, fmt.Sprintf("%s[%d] 为空", key, i))
			continue
		}
		if !seen[s] {
			seen[s] = true
			items = append(items, s)
		}
	}
	sort.Strings(items)
	return items, true, issues
}

// storedDeny 保留合法字符串供管理端修复，但任一问题都禁止生成部分黑名单。
// 调用者先检查 deny 键是否存在：不同于旧白名单，显式空数组也表示受限。
func storedDeny(n Node) (items []string, issues []string) {
	items, _, issues = legacyAccessList(n, DenyKey)
	if len(items) == 0 && len(issues) == 0 {
		issues = append(issues, "服务黑名单不能为空")
	}
	if n[AllowKey] != nil {
		issues = append(issues, "allow 与 deny 冲突：黑名单仅允许 allow 为 null 或缺省")
	}
	for _, name := range items {
		if !ruleset.Known(name) {
			issues = append(issues, fmt.Sprintf("黑名单服务 %q 已失效或未知，需重新选择", name))
		}
	}
	return items, issues
}

// AccessOf 只读取策略字段，不改写节点。保留原服务名（包括失效名），
// 使管理端能显示和修复；旧白名单实际路由用 AllowOf 取得当前有效的映射结果。
// 没有 access_options 的旧节点沿用此前 DNS/探测行为；黑名单始终关闭例外。
func AccessOf(n Node) AccessConfig {
	c := AccessConfig{
		Services: ServiceAccess{Mode: AccessModeAll, Selected: []string{}, DNS: true, Probes: true},
		Sources:  SourceAccess{Mode: AccessModeAll, Provinces: []string{}},
	}
	_, deny := n[DenyKey]
	if deny {
		c.Services.Mode = AccessModeDenylist
		items, issues := storedDeny(n)
		c.Services.Selected = append(c.Services.Selected, items...)
		c.Issues = append(c.Issues, issues...)
	} else if items, limited, issues := legacyAccessList(n, AllowKey); limited {
		c.Services.Mode = AccessModeAllowlist
		c.Services.Selected = append(c.Services.Selected, items...)
		c.Issues = append(c.Issues, issues...)
		for _, name := range items {
			mapped, dropped := ruleset.MigrateAllow([]string{name})
			if len(dropped) > 0 || len(mapped) == 0 {
				c.Issues = append(c.Issues, fmt.Sprintf("服务 %q 已失效或未知，需重新选择", name))
			} else if len(mapped) != 1 || mapped[0] != name {
				c.Issues = append(c.Issues, fmt.Sprintf("旧服务 %q 当前映射到 %s，范围可能变化", name, strings.Join(mapped, ", ")))
			}
		}
	}
	items, limited, issues := legacyAccessList(n, ProvincesKey)
	c.Issues = append(c.Issues, issues...)
	if limited {
		c.Sources.Mode = AccessModeAllowlist
		for _, name := range items {
			if normalized, ok := geo.Normalize(name); ok {
				c.Sources.Provinces = append(c.Sources.Provinces, normalized)
			} else {
				c.Sources.Provinces = append(c.Sources.Provinces, name)
				c.Issues = append(c.Issues, fmt.Sprintf("来源省份 %q 未知，需重新选择", name))
			}
		}
		c.Sources.Provinces = sortedUnique(c.Sources.Provinces)
	}
	if raw, exists := n[accessOptionsKey]; exists {
		opts, ok := raw.(map[string]any)
		if !ok {
			c.Services.DNS, c.Services.Probes = false, false
			c.Issues = append(c.Issues, "access_options 不是对象，DNS 和探测例外已关闭")
		} else {
			// 配置对象出现后必须明确包含两个布尔值。部分损坏时关闭相应
			// 例外，避免损坏静默扩大授权；只有整个字段缺省才是旧版默认。
			for _, field := range []struct {
				key    string
				target *bool
			}{{"dns", &c.Services.DNS}, {"probes", &c.Services.Probes}} {
				value, valid := opts[field.key].(bool)
				if !valid {
					*field.target = false
					c.Issues = append(c.Issues, fmt.Sprintf("access_options.%s 缺失或不是布尔值，例外已关闭", field.key))
				} else {
					*field.target = value
				}
			}
		}
	}
	if deny {
		c.Services.DNS, c.Services.Probes = false, false
	}
	return c
}

func sortedUnique(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// NormalizeAccess 验证管理端请求，并生成可安全写入的规范形式。
// 对新请求绝不静默丢弃空值或未知项；Issues 是只读输出，会被清除。
func NormalizeAccess(c AccessConfig) (AccessConfig, error) {
	c.Issues = nil
	switch c.Services.Mode {
	case AccessModeAll:
		if len(c.Services.Selected) != 0 {
			return AccessConfig{}, fmt.Errorf("服务模式 all 不允许选择服务")
		}
		c.Services.Selected = []string{}
	case AccessModeAllowlist:
		if len(c.Services.Selected) == 0 {
			return AccessConfig{}, fmt.Errorf("服务白名单不能为空")
		}
		for _, name := range c.Services.Selected {
			if strings.TrimSpace(name) == "" {
				return AccessConfig{}, fmt.Errorf("服务白名单包含空项")
			}
		}
		names, err := ruleset.Validate(c.Services.Selected)
		if err != nil {
			return AccessConfig{}, err
		}
		if len(names) == 0 {
			return AccessConfig{}, fmt.Errorf("服务白名单不能为空")
		}
		c.Services.Selected = sortedUnique(names)
	case AccessModeDenylist:
		names, err := normalizeDenyNames(c.Services.Selected)
		if err != nil {
			return AccessConfig{}, err
		}
		c.Services.Selected = names
		c.Services.DNS, c.Services.Probes = false, false
	default:
		return AccessConfig{}, fmt.Errorf("无效的服务访问模式: %q", c.Services.Mode)
	}
	switch c.Sources.Mode {
	case AccessModeAll:
		if len(c.Sources.Provinces) != 0 {
			return AccessConfig{}, fmt.Errorf("来源模式 all 不允许选择省份")
		}
		c.Sources.Provinces = []string{}
	case AccessModeAllowlist:
		if len(c.Sources.Provinces) == 0 {
			return AccessConfig{}, fmt.Errorf("来源省份白名单不能为空")
		}
		for _, name := range c.Sources.Provinces {
			if strings.TrimSpace(name) == "" {
				return AccessConfig{}, fmt.Errorf("来源省份白名单包含空项")
			}
		}
		names, err := geo.NormalizeAll(c.Sources.Provinces)
		if err != nil {
			return AccessConfig{}, err
		}
		if len(names) == 0 {
			return AccessConfig{}, fmt.Errorf("来源省份白名单不能为空")
		}
		c.Sources.Provinces = sortedUnique(names)
	default:
		return AccessConfig{}, fmt.Errorf("无效的来源访问模式: %q", c.Sources.Mode)
	}
	return c, nil
}

func normalizeDenyNames(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("服务黑名单不能为空")
	}
	for _, name := range raw {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("服务黑名单包含空项")
		}
	}
	names, err := ruleset.Validate(raw)
	if err != nil {
		return nil, err
	}
	return sortedUnique(names), nil
}

// ValidateDenyRules 验证黑名单名称及本地缓存是否可用，不下载、不修改文件。
// 写入新策略前调用；缓存结构检查不能替代提交时的 sing-box check。
func ValidateDenyRules(ruleSetDir string, names []string) error {
	normalized, err := normalizeDenyNames(names)
	if err != nil {
		return err
	}
	return validateDenyCache(normalized, func(name string) bool { return ruleset.Cached(ruleSetDir, name) })
}

func validateDenyCache(names []string, cached func(string) bool) error {
	for _, name := range names {
		if !cached(name) {
			return fmt.Errorf("黑名单规则集 %q 的本地缓存缺失或无效", name)
		}
	}
	return nil
}

// SetAccess 写入已验证的配置。防御性地再次验证；无效输入不修改节点。
// 调用方必须先调用 NormalizeAccess 并处理错误，不能用此函数代替输入校验。
func SetAccess(n Node, c AccessConfig) {
	c, err := NormalizeAccess(c)
	if err != nil || n == nil {
		return
	}
	switch c.Services.Mode {
	case AccessModeDenylist:
		// 旧版本不认识 deny，但会把显式 allow:null 视为无可放行项。
		n[AllowKey] = nil
		n[DenyKey] = anyStrings(c.Services.Selected)
	case AccessModeAllowlist:
		n[AllowKey] = anyStrings(c.Services.Selected)
		delete(n, DenyKey)
	default:
		delete(n, AllowKey)
		delete(n, DenyKey)
	}
	if c.Sources.Mode == AccessModeAllowlist {
		n[ProvincesKey] = anyStrings(c.Sources.Provinces)
	} else {
		delete(n, ProvincesKey)
	}
	n[accessOptionsKey] = map[string]any{"dns": c.Services.DNS, "probes": c.Services.Probes}
}
