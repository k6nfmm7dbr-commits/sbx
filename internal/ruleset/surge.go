package ruleset

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// 上游 blackmatrix7/ios_rule_script 提供的是 Surge 的「一行一条」文本规则，
// sing-box 用的是自己的规则集格式。本文件负责两者的转换。
//
// 转换是**有损的**：本转换器不实现 IP-ASN / USER-AGENT / PROCESS-NAME /
// URL-REGEX 及 Surge 的 AND / OR 逻辑组合，这些行会被跳过并计数。
// sing-box 本身支持部分逻辑规则，但不能据此假设两种格式语义等价。
//
// 被跳过的指令和忽略的修饰符会出现在日志和规则更新预览中。

// sourceRuleVersion 是 sing-box source 规则集的版本号。
const sourceRuleVersion = 5

// sourceRule 是 sing-box source 格式里的一条规则。
// 本转换器将各目的地维度分成独立规则，便于查看与调试。sing-box 1.14
// 默认规则中 domain、domain_suffix、domain_keyword 和 ip_cidr 同属 OR 组；
// 不能笼统地说同一条规则的不同字段都是 AND。实际语义以目标内核为准。
type sourceRule struct {
	Domain        []string `json:"domain,omitempty"`
	DomainSuffix  []string `json:"domain_suffix,omitempty"`
	DomainKeyword []string `json:"domain_keyword,omitempty"`
	IPCIDR        []string `json:"ip_cidr,omitempty"`
}

// sourceFile 是 sing-box source 规则集文件的完整结构。
type sourceFile struct {
	Version int          `json:"version"`
	Rules   []sourceRule `json:"rules"`
}

// domainSet 边解析边去重。用 map 而不是 slice：上游同一份文件里重复条目很常见，
// 合并多个文件（AI 归纳集就是这情况）时重复更多。
type domainSet struct {
	domain  map[string]struct{}
	suffix  map[string]struct{}
	keyword map[string]struct{}
	ipcidr  map[string]struct{}
	skipped map[string]int
}

func newDomainSet() *domainSet {
	return &domainSet{
		domain:  map[string]struct{}{},
		suffix:  map[string]struct{}{},
		keyword: map[string]struct{}{},
		ipcidr:  map[string]struct{}{},
		skipped: map[string]int{},
	}
}

// feed 处理一行。无法表达的指令记进 skipped 计数，不返回错误——
// 上游某一行用了新语法不该让整次保存失败。
func (d *domainSet) feed(raw string) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
		return
	}
	// Only inspect modifiers on directives that we actually convert. Commas
	// in an unsupported logical rule are part of its expression.
	parts := strings.SplitN(line, ",", 3)
	if len(parts) < 2 {
		d.skip("MALFORMED")
		return
	}
	kind := strings.ToUpper(strings.TrimSpace(parts[0]))
	value := strings.TrimSpace(parts[1])
	if value == "" {
		d.skip(kind)
		return
	}
	switch kind {
	case "DOMAIN":
		d.domain[normalizeDomain(value)] = struct{}{}
	case "DOMAIN-SUFFIX":
		d.suffix[normalizeDomain(value)] = struct{}{}
	case "DOMAIN-KEYWORD":
		d.keyword[strings.ToLower(value)] = struct{}{}
	case "IP-CIDR", "IP-CIDR6":
		d.ipcidr[value] = struct{}{}
	default:
		d.skip(kind)
		return
	}
	if len(parts) == 3 {
		for modifier := range strings.SplitSeq(parts[2], ",") {
			modifier = strings.ToUpper(strings.TrimSpace(modifier))
			if modifier != "" {
				d.skip("MODIFIER:" + modifier)
			}
		}
	}
}

// Do not expose arbitrarily long upstream text or an unbounded number of
// distinct kinds in the preview (or logs).
func omissionToken(s string) string {
	if len(s) == 0 || len(s) > 40 {
		return "OTHER"
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "OTHER"
		}
	}
	return s
}

func (d *domainSet) skip(kind string) {
	if modifier, ok := strings.CutPrefix(kind, "MODIFIER:"); ok {
		kind = "MODIFIER:" + omissionToken(modifier)
	} else {
		kind = omissionToken(kind)
	}
	d.addOmission(kind, 1)
}

func (d *domainSet) addOmission(kind string, n int) {
	if len(d.skipped) >= 32 && d.skipped[kind] == 0 {
		if strings.HasPrefix(kind, "MODIFIER:") {
			kind = "MODIFIER:OTHER"
		} else {
			kind = "OTHER"
		}
	}
	d.skipped[kind] += n
}

// absorb 把另一份集合并入自己，用于把多个上游文件合成一个规则集。
func (d *domainSet) absorb(other *domainSet) {
	for k := range other.domain {
		d.domain[k] = struct{}{}
	}
	for k := range other.suffix {
		d.suffix[k] = struct{}{}
	}
	for k := range other.keyword {
		d.keyword[k] = struct{}{}
	}
	for k := range other.ipcidr {
		d.ipcidr[k] = struct{}{}
	}
	for _, k := range sortedKeys(other.skipped) {
		d.addOmission(k, other.skipped[k])
	}
}

// build 产出排序后的 source 规则集。排序让同一份输入永远得到字节一致的输出，
// 既便于比对，也避免每次重新生成都产生无意义的文件改动。
func (d *domainSet) build() sourceFile {
	f := sourceFile{Version: sourceRuleVersion}
	if v := sortedKeys(d.domain); len(v) > 0 {
		f.Rules = append(f.Rules, sourceRule{Domain: v})
	}
	if v := sortedKeys(d.suffix); len(v) > 0 {
		f.Rules = append(f.Rules, sourceRule{DomainSuffix: v})
	}
	if v := sortedKeys(d.keyword); len(v) > 0 {
		f.Rules = append(f.Rules, sourceRule{DomainKeyword: v})
	}
	if v := sortedKeys(d.ipcidr); len(v) > 0 {
		f.Rules = append(f.Rules, sourceRule{IPCIDR: v})
	}
	return f
}

// ruleCount 返回可表达规则的总条数，用来判断一份文本是不是「什么都没解析出来」。
func (d *domainSet) ruleCount() int {
	return len(d.domain) + len(d.suffix) + len(d.keyword) + len(d.ipcidr)
}

// parseSurgeList 解析一份 Surge 规则文本。
func parseSurgeList(data []byte) (*domainSet, error) {
	set := newDomainSet()
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		set.feed(sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取规则文本失败: %w", err)
	}
	return set, nil
}

// marshalSourceFile 输出写入磁盘的内容：带缩进，方便运维直接阅读与手改。
func marshalSourceFile(f sourceFile) ([]byte, error) {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// normalizeDomain 统一域名写法：上游偶尔会写 `*.example.com` 或 `.example.com`，
// sing-box 的 domain / domain_suffix 不接受这两个前缀，必须去掉，否则规则静默失配。
func normalizeDomain(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	v = strings.TrimPrefix(v, "*.")
	v = strings.TrimPrefix(v, ".")
	return strings.TrimSuffix(v, ".")
}

func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
