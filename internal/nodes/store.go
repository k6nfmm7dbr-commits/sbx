// Package nodes 是节点领域模型：nodes.json/state.json 读写、端口与协议归属、
// sing-box inbound 构造、分享链接生成，以及原 nodes_tool.py 的全部 CLI 行为。
package nodes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Node 用通用映射表示，保证 nodes.json 中的未知字段（cert/key/method/...）
// 在 /api/nodes 与写回时原样保留（旧 Python 行为）。
type Node map[string]any

// Store 持有节点相关文件路径。
type Store struct {
	AppDir    string
	SBConf    string
	NodesFile string // 可选：panel.json 使用自定义 nodes_file 时覆盖默认路径
}

// NewStore 从环境变量构造（SBX_DIR / SBX_SB_CONF），默认值与旧实现一致。
func NewStore() *Store {
	app := os.Getenv("SBX_DIR")
	if app == "" {
		app = "/etc/sbx"
	}
	sb := os.Getenv("SBX_SB_CONF")
	if sb == "" {
		sb = "/etc/sing-box/config.json"
	}
	return &Store{AppDir: app, SBConf: sb}
}

func (s *Store) NodesPath() string {
	if s.NodesFile != "" {
		return s.NodesFile
	}
	return filepath.Join(s.AppDir, "nodes.json")
}
func (s *Store) StatePath() string { return filepath.Join(s.AppDir, "state.json") }
func (s *Store) CertDir() string   { return filepath.Join(s.AppDir, "certs") }

// DecodeJSON 以保留数字字面量的方式解析 JSON。
func DecodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// LoadToolNodes 对齐 nodes_tool.load_nodes：只接受顶层数组，任何异常静默返回 nil。
// 仅限只读场景（list/count/last/info/links 等）；修改类操作必须用 LoadToolNodesStrict。
func LoadToolNodes(path string) []Node {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	list, _, err := decodeNodesFile(data)
	if err != nil {
		return nil
	}
	return list
}

// LoadToolNodesStrict 严格读取：文件不存在视为空列表（保持“全新安装可直接添加”）；
// 但存在却损坏/顶层结构错误/节点语义非法时返回错误——修改类操作必须据此拒绝
// 覆盖原文件，防止把损坏误判为空而写回只剩新数据的文件。
func LoadToolNodesStrict(path string) ([]Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // 不存在 = 空列表（与旧行为一致）
		}
		return nil, fmt.Errorf("nodes.json 读取失败: %w", err)
	}
	return ValidateToolNodes(data)
}

// ValidateToolNodes validates the exact bytes to be written by a transaction.
func ValidateToolNodes(data []byte) ([]Node, error) {
	list, _, err := decodeNodesFile(data)
	if err != nil {
		return nil, fmt.Errorf("nodes.json 解析失败，已拒绝修改。原文件未被覆盖: %w", err)
	}
	if err := validateNodes(list); err != nil {
		return nil, fmt.Errorf("nodes.json 校验失败，已拒绝修改。原文件未被覆盖: %w", err)
	}
	return list, nil
}

// LoadToolNodesRepair 严格解析节点文件并校验 id/端口范围/type，但允许历史文件中
// 暂存重复端口。仅供 edit/remove 这类可修复操作读取；最终候选仍必须通过
// validateNodes 的完整唯一端口校验，绝不会把重复端口配置写回或应用。
func LoadToolNodesRepair(path string) ([]Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("nodes.json 读取失败: %w", err)
	}
	list, _, err := decodeNodesFile(data)
	if err != nil {
		return nil, fmt.Errorf("nodes.json 解析失败，已拒绝修改。原文件未被覆盖: %w", err)
	}
	if err := validateNodeRecords(list); err != nil {
		return nil, fmt.Errorf("nodes.json 校验失败，已拒绝修改。原文件未被覆盖: %w", err)
	}
	return list, nil
}

// decodeNodesFile 解析顶层数组；返回 (列表, 是否为合法 JSON, 错误)。
// 严格模式要求：一个合法 JSON value 之后只允许空白与 EOF——
// `[] garbage`、`[] {}` 这类 trailing data 一律拒绝。
func decodeNodesFile(data []byte) ([]Node, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false, err
	}
	list, ok := v.([]any)
	if !ok {
		return nil, true, fmt.Errorf("顶层必须是数组")
	}
	out := make([]Node, 0, len(list))
	for _, it := range list {
		m, isMap := it.(map[string]any)
		if !isMap {
			return nil, true, fmt.Errorf("数组元素必须是对象")
		}
		out = append(out, Node(m))
	}
	var extra any
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return out, true, nil
		}
		return nil, true, fmt.Errorf("尾部存在非法数据: %w", err)
	}
	return nil, true, fmt.Errorf("存在多个 JSON 值")
}

// LoadPanelNodes 对齐 panel.load_nodes：容忍 {"nodes":[...]} 包装，
// 且只保留含 "id" 字段的对象。
//
// 注意：宽松读取仅限纯展示场景。所有会生成/覆盖 nftables 规则或改写
// counter_state / epoch 的路径必须使用 LoadPanelNodesStrict。
//
// 性能：与 LoadPanelNodesStrict 同理走 (文件身份, mtime, size) 缓存——本函数在
// /api/summary 与 /api/live 的每次构建中被调用（面板开着就每 2~8 秒一次），
// 50 节点解析约 340µs/87KB/1386 allocs，属于纯重复工作。缓存语义与严格版一致：
// 只缓存成功解析的结果，任何读失败/解析失败都返回 nil 且不写缓存；文件被替换
// （原子 rename 或 mtime/size 变化）必然失效重读。返回的切片是只读共享视图，
// 调用方不得改写（展示路径只遍历）。
func LoadPanelNodes(path string) []Node {
	fi, statErr := osStat(path)
	if statErr == nil {
		if list, ok := panelTolerantCache.lookup(path, fi); ok {
			return list
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := DecodeJSON(data)
	if err != nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		v = m["nodes"]
	}
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]Node, 0, len(list))
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if _, has := m["id"]; has {
			out = append(out, Node(m))
		}
	}
	// 仅在成功解析后写缓存（与严格版同规则）：读失败/解析失败一律不缓存，
	// 因此「文件损坏期间反复读取」不会被旧结果掩盖，也不会缓存损坏态。
	if statErr == nil {
		panelTolerantCache.put(path, fi, out)
	}
	return out
}

// LoadPanelNodesStrict 严格读取面板节点列表：
//   - 文件不存在：返回空列表（全新安装合法状态，允许以 0 节点首次建规则）；
//   - 文件存在但读取失败 / JSON 损坏 / 顶层结构错误 / 节点语义非法：返回错误。
//
// 与宽松版不同：数组元素必须都是对象且含 id（不再 continue 跳过），并额外
// 校验 id/port/type。典型事故场景：nodes.json 损坏 → 宽松读取得到空列表 →
// Apply 以 0 节点重建防火墙并清掉全部 per-node 计数基线。strict 模式在改动
// 任何防火墙状态之前即中止。
//
// 性能：本函数在策略 reconcile（1Hz）与采集器（0.5Hz）的热路径上每轮都被调用，
// 但 nodes.json 只在人工 add/edit/remove 时才变（走原子 rename 落盘）。因此内部
// 用 (file identity, mtime, size) 做缓存，命中即复用上轮解析结果，不再重复 read+JSON 解析
// （50 节点实测省下 ~340µs + 87KB/1386 allocs 每次）。
//
// 缓存与 fail-closed 语义的相容性（关键，不可回归）：
//   - 只有**成功解析**才写缓存；损坏返回 error 且不缓存 → 下一轮仍是缓存未命中、
//     仍重新读、仍返回 error，reconcile 继续保持上一轮 enforcement。绝无
//     「缓存了一个损坏态」或「用旧的好结果掩盖当前损坏」的可能。
//   - 原子 rename 落盘保证永不读到半写文件；写入必然改变 mtime（纳秒级）或
//     size，任一变化即缓存失效重读。
//   - 返回的 []Node 是不可变共享视图：所有调用方（reconcile/collector/API）都
//     只读遍历，不写 Node map。若将来有调用方需要改写，必须先深拷贝。
func LoadPanelNodesStrict(path string) ([]Node, error) { return loadPanelNodes(path, false) }

// LoadManagedNodes requires an explicit inventory, even when it has no nodes.
func LoadManagedNodes(path string) ([]Node, error) { return loadPanelNodes(path, true) }

func loadPanelNodes(path string, required bool) ([]Node, error) {
	// 单次 stat：既拿到缓存失效判据，也顺带判断文件是否存在。
	fi, statErr := osStat(path)
	if statErr == nil {
		if list, ok := panelStrictCache.lookup(path, fi); ok {
			return list, nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil, nil // 不存在 = 空列表（与全新安装行为一致）
		}
		return nil, fmt.Errorf("nodes.json 读取失败: %w", err)
	}
	list, err := decodePanelNodesStrict(data)
	if err != nil {
		return nil, fmt.Errorf("nodes.json 损坏, 拒绝据此修改防火墙规则(请修复 %s): %w", path, err)
	}
	if err := validateNodes(list); err != nil {
		return nil, fmt.Errorf("nodes.json 校验失败, 拒绝据此修改防火墙规则(%s): %w", path, err)
	}
	// 仅在解析成功后写缓存，且用 read 之前 stat 到的 FileInfo：若 read 与 stat
	// 之间文件被替换，本次缓存的身份与下轮 stat 不同 → 下轮 miss 重读；损坏/读失败
	// 一律不缓存 → fail-closed 语义不受影响。
	if statErr == nil {
		panelStrictCache.put(path, fi, list)
	}
	return list, nil
}

// LoadPanelNodesRepair 供面板节点管理页展示与修复入口使用。它严格解析文件并校验
// 节点身份、类型、端口范围，但暂时容忍重复端口，使用户仍能看到、编辑或删除冲突项。
// 此函数不得用于防火墙 enforcement；任何写入候选仍须通过完整 validateNodes 校验。
func LoadPanelNodesRepair(path string) ([]Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("nodes.json 读取失败: %w", err)
	}
	list, err := decodePanelNodesStrict(data)
	if err != nil {
		return nil, fmt.Errorf("nodes.json 损坏，拒绝据此修改防火墙规则(请修复 %s): %w", path, err)
	}
	if err := validateNodeRecords(list); err != nil {
		return nil, fmt.Errorf("nodes.json 校验失败，拒绝据此修改防火墙规则(%s): %w", path, err)
	}
	return list, nil
}

// decodePanelNodesStrict 严格解析面板节点文件（容忍 {"nodes":[...]} 包装）：
// 顶层只能是一个 JSON value + EOF；数组元素必须都是对象且含 id。
func decodePanelNodesStrict(data []byte) ([]Node, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		v = m["nodes"]
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("顶层必须是数组或 {\"nodes\":[...]}")
	}
	out := make([]Node, 0, len(list))
	for _, it := range list {
		m, isMap := it.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf("数组元素必须是对象")
		}
		if _, has := m["id"]; !has {
			return nil, fmt.Errorf("节点缺少 id")
		}
		out = append(out, Node(m))
	}
	var extra any
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		return nil, fmt.Errorf("尾部存在非法数据: %w", err)
	}
	return nil, fmt.Errorf("存在多个 JSON 值")
}

// SaveNodesFile 原子写 nodes.json（indent=2 + 结尾换行，Python 兼容格式）。
func SaveNodesFile(path string, list []Node) error {
	// Node 类型即 map[string]any，可直接序列化，无需转换为 []any。
	return saveJSONFile(path, list, 0o600)
}

// SaveNodesFileFast 与 SaveNodesFile 行为一致，但不走 reload-check。
// 供内部调用方（已自行验证数据完整性）使用，避免大节点列表的二次解析开销。
func SaveNodesFileFast(path string, list []Node) error {
	return saveJSONFile(path, list, 0o600)
}

// LoadState 读取 state.json（损坏时返回空表，不报错——对齐 read_json 容错）。
func LoadState(path string) map[string]any {
	st := map[string]any{}
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	v, err := DecodeJSON(data)
	if err != nil {
		return st
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return st
}

// SaveState 原子写 state.json。
func SaveState(path string, st map[string]any) error {
	return saveJSONFile(path, st, 0o600)
}

// NextID 单调递增分配节点 ID，永不回收；立即持久化游标到 state.json。
// 兜底兼容“已有节点 id 更大”的手工数据（对齐 next_id 注释语义）。
func NextID(store *Store, loaded []Node) (int64, error) {
	st := LoadState(store.StatePath())
	var base int64
	if v, ok := st["next_node_id"]; ok {
		if n, err := toInt(v); err == nil {
			base = n
		}
	}
	var usedMax int64
	for _, n := range loaded {
		if id, err := IDOf(n); err == nil && id > usedMax {
			usedMax = id
		}
	}
	nid := max(base, usedMax) + 1
	st["next_node_id"] = json.Number(strconv.FormatInt(nid, 10))
	if err := SaveState(store.StatePath(), st); err != nil {
		return 0, err
	}
	return nid, nil
}

// IDOf 提取节点 id 为 int64。非法时返回错误（等价 Python 的类型异常路径）。
func IDOf(n Node) (int64, error) {
	v, ok := n["id"]
	if !ok {
		return 0, fmt.Errorf("节点缺少 id")
	}
	return toInt(v)
}

// IDString 返回与 Python "%s" % id 一致的字符串形式。
func IDString(n Node) string {
	if v, ok := n["id"]; ok {
		switch t := v.(type) {
		case json.Number:
			return t.String()
		case string:
			return t
		default:
			return fmt.Sprint(t)
		}
	}
	return ""
}

func toInt(v any) (int64, error) {
	switch t := v.(type) {
	case json.Number:
		return t.Int64()
	case float64:
		return int64(t), nil
	case int64:
		return t, nil
	case int:
		return int64(t), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(t), 10, 64)
	}
	return 0, fmt.Errorf("不是整数: %v", v)
}

// strictInt64 严格整数校验：id/port 这类字段必须是真正的整数类型
// （json.Number / int64），不接受字符串形式（如 "1"）——字符串 id 属数据损坏。
func strictInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return n, true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case float64:
		if t == float64(int64(t)) {
			return int64(t), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// validateNodeRecords 校验每条节点记录自身及 id 唯一性，但不检查端口唯一性。
// 只供恢复 UI / edit / remove 读取历史冲突状态；绝不能单独作为写入或 enforcement 校验。
func validateNodeRecords(list []Node) error {
	seenID := map[int64]bool{}
	for _, n := range list {
		id, ok := strictInt64(n["id"])
		if !ok || id <= 0 {
			return fmt.Errorf("节点 id 非法(必须为正整数): %v", n["id"])
		}
		if seenID[id] {
			return fmt.Errorf("节点 id 重复: %d", id)
		}
		seenID[id] = true

		port, ok := strictInt64(n["port"])
		if !ok || port < 1 || port > 65535 {
			return fmt.Errorf("节点 %d 端口非法: %v", id, n["port"])
		}
		t := Str(n, "type")
		if !ValidType(t) {
			return fmt.Errorf("节点 %d 类型不受支持: %q", id, t)
		}
	}
	return nil
}

// validateNodes 是最终候选与 enforcement 使用的完整语义校验：id/port 合法唯一，
// type 受支持。重复端口会让 sing-box inbound / firewall 归属产生歧义，必须拒绝。
func validateNodes(list []Node) error {
	if err := validateNodeRecords(list); err != nil {
		return err
	}
	byPort := make(map[int64][]int64, len(list))
	for _, n := range list {
		id, _ := strictInt64(n["id"])
		port, _ := strictInt64(n["port"])
		byPort[port] = append(byPort[port], id)
	}
	for _, n := range list {
		port, _ := strictInt64(n["port"])
		ids := byPort[port]
		if len(ids) > 1 {
			parts := make([]string, len(ids))
			for i, id := range ids {
				parts[i] = strconv.FormatInt(id, 10)
			}
			return fmt.Errorf("节点端口重复: %d (节点 id=%s)", port, strings.Join(parts, ","))
		}
	}
	return nil
}

// PortConflicts 返回每个冲突节点对应的其它节点 ID。用于恢复界面标记并指引用户
// 编辑或删除冲突节点；函数不修改输入，也不改变 enforcement 的严格校验行为。
func PortConflicts(list []Node) map[int64][]int64 {
	byPort := make(map[int64][]int64, len(list))
	for _, n := range list {
		id, idOK := strictInt64(n["id"])
		port, portOK := strictInt64(n["port"])
		if idOK && id > 0 && portOK && port >= 1 && port <= 65535 {
			byPort[port] = append(byPort[port], id)
		}
	}
	out := make(map[int64][]int64)
	for _, ids := range byPort {
		if len(ids) < 2 {
			continue
		}
		for _, id := range ids {
			for _, other := range ids {
				if id != other {
					out[id] = append(out[id], other)
				}
			}
		}
	}
	return out
}

// ListenPort is the single integer port used by the sing-box inbound.
// Ranges and fractional ports are not valid node records.
func ListenPort(n Node) (int64, bool) {
	p, ok := strictInt64(n["port"])
	if !ok || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

var protoTransports = map[string][]string{
	"vless":       {"tcp"},
	"trojan":      {"tcp"},
	"anytls":      {"tcp"},
	"shadowsocks": {"tcp", "udp"},
	"snell":       {"tcp", "udp"},
	"socks":       {"tcp", "udp"},
}

// Protocols 对齐 node_protocols：计数规则与连接数显示的传输层归属；
// 未知类型默认 TCP+UDP 双栈。
func Protocols(n Node) []string {
	t := strings.ToLower(Str(n, "type"))
	if ps, ok := protoTransports[t]; ok {
		return ps
	}
	return []string{"tcp", "udp"}
}

// Str 取字符串字段；缺失返回 ""。
func Str(n Node, key string) string {
	switch t := n[key].(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

// Truthy 判断字段是否为 Python 意义上的真值（非空串/非零/非 null）。
func Truthy(n Node, key string) bool {
	switch t := n[key].(type) {
	case nil:
		return false
	case string:
		return t != ""
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	case bool:
		return t
	default:
		return true
	}
}

// DisplayName 对齐 name 兜底链：name -> type -> "node<id>"。
func DisplayName(n Node) string {
	if s := Str(n, "name"); s != "" {
		return s
	}
	if s := DisplayType(n); s != "" {
		return s
	}
	return "node" + IDString(n)
}

// DisplayType 返回节点协议的用户可见名称。
// Snell 需区分版本：type=snell + version=5 → "Snell v5"；version=6 → "Snell v6"。
// 其余协议返回原始 type（与旧行为一致）。
func DisplayType(n Node) string {
	t := Str(n, "type")
	if t == "snell" {
		if v, _ := toInt(n["version"]); v == 6 {
			return "Snell v6"
		}
		return "Snell v5"
	}
	return t
}

// TruncateRunes 按“字符数”截断（对齐 Python s[:16] 的字符语义，中文按 1 字符计）。
func TruncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
