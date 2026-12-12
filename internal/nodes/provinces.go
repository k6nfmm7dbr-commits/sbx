package nodes

// ProvincesKey 是节点记录里「限制来源省份」的字段名。
//
// 缺省或空数组表示不限制——与 allow（限制可访问服务）相互独立：
// allow 决定「连上后能访问什么」，provinces 决定「谁能连上来」。
//
// 值存的是 internal/geo 规范化后的省份短名（"广东"），保证同一省份
// 不会因用户输入"广东省"而存成两种形态。
const ProvincesKey = "provinces"

// malformedProvince is deliberately not a valid geo name. It preserves the
// restriction intent of corrupt storage so geo rejects it into an empty deny set.
const malformedProvince = "<invalid-provinces>"

// ProvincesOf preserves unknown/blank entries for strict geo validation. Missing
// or an explicit empty array is unrestricted; malformed values must never become
// unrestricted, even when other nodes in the same file are healthy.
func ProvincesOf(n Node) []string {
	raw, ok := n[ProvincesKey]
	if !ok {
		return nil
	}
	var items []string
	switch v := raw.(type) {
	case []string:
		items = v
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok {
				items = append(items, s)
			} else {
				items = append(items, malformedProvince)
			}
		}
	default:
		return []string{malformedProvince}
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// HasProvinces reports restriction intent, including malformed persisted data.
func HasProvinces(n Node) bool { return len(ProvincesOf(n)) > 0 }

// SetProvinces 写入省份白名单；空列表删除字段，让节点保持升级前的形状
// （nodes.json 里不出现空数组，避免与"未配置"产生两种表示）。
func SetProvinces(n Node, names []string) {
	if len(names) == 0 {
		delete(n, ProvincesKey)
		return
	}
	out := make([]any, len(names))
	for i, s := range names {
		out[i] = s
	}
	n[ProvincesKey] = out
}
