package firewall

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Nft 通过 exec `nft -j list counters table inet sbx_traffic` 读取计数器。
//
// 关于 fork/exec 开销（审计项「nft 采集 fork/exec 开销」）：真机实测单次
// `nft -j list counters table inet sbx_traffic` 约 4.6ms（输出约 900 字节），
// 按默认 2 秒采样即 ~0.23% 单核——不是当前的主要开销（真正的大头是每秒
// conntrack 与 /proc 解析，已另行优化）。netlink 直读可省掉这部分，但需要
// 引入 netlink 依赖与内核特性探测，目前保留外部命令读取。
//
// 这里只做一件**零陈旧风险**的事：合并读取（single-flight）——同一时刻的
// 并发 Read 共享一次 exec。它不会缓存上一次的结果，因此任何一次 Read 只要
// 不是与别人并发，拿到的都是当次真实读数，不存在"读到旧计数"的可能。
type Nft struct {
	confPath string

	mu       sync.Mutex
	inflight *nftReadCall
}

// nftReadCall 是一次进行中的读取；等待者共享同一结果。
type nftReadCall struct {
	done chan struct{}
	snap Snapshot
	err  error
}

// NewNft 构造 nft 后端，confPath 用于 repair() 重建规则表。
func NewNft(confPath string) *Nft { return &Nft{confPath: confPath} }

func (n *Nft) Name() string { return "nft" }

// Read 读取 nftables 计数器快照。使用流式 JSON 解析，仅提取需要的计数器：
// 节点计数器、system 计数器和 epoch 标记。另外保留 sbx_ct_activate 供
// 更新规则时检查对象是否存在；它不参与流量记账。
func (n *Nft) Read(ctx context.Context) (snap Snapshot, err error) {
	n.mu.Lock()
	if call := n.inflight; call != nil {
		n.mu.Unlock()
		select {
		case <-call.done:
			return call.snap, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &nftReadCall{done: make(chan struct{})}
	n.inflight = call
	n.mu.Unlock()

	// readOnce 只处理外部命令和 JSON。即使未来某个解析分支出现 panic，
	// 也必须完成 single-flight 清理并唤醒等待者；否则 n.inflight 会永久卡住，
	// 后续每一轮采集都会等待同一次未完成的读取。
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				snap = nil
				err = fmt.Errorf("nft 读取异常: %v", rec)
			}
		}()
		snap, err = n.readOnce(ctx)
	}()

	n.mu.Lock()
	n.inflight = nil
	call.snap, call.err = snap, err
	n.mu.Unlock()
	close(call.done)
	return snap, err
}

// readOnce 执行一次真实读取。
func (n *Nft) readOnce(ctx context.Context) (Snapshot, error) {
	rc, out, errMsg := runCmdFn(ctx, "nft", "-j", "list", "counters", "table", "inet", NFTTable)
	if rc != 0 {
		msg := strings.TrimSpace(errMsg)
		// 只有明确的「目标不存在」才算 ErrLookup（可自愈）。禁止把任意 rc=1
		// （如 permission denied / syntax error）误判为规则不存在——否则
		// Collector 会误以为缺规则而反复 Repair。
		if IsMissingMsg(msg) {
			if msg == "" {
				msg = "nft table missing"
			}
			return nil, &ErrLookup{Msg: msg}
		}
		if msg == "" {
			msg = fmt.Sprintf("nft 退出码 %d", rc)
		}
		return nil, fmt.Errorf("nft 读取失败: %s", msg)
	}

	// 使用流式 json.Decoder 解析，跳过不需要的计数器。
	res := make(Snapshot)
	hasAccounting, hasEpoch := false, false
	dec := json.NewDecoder(strings.NewReader(out))
	// 解析外层 { "nftables": [...] }
	if err := skipToKey(dec, "nftables"); err != nil {
		return nil, fmt.Errorf("nft JSON 解析失败: %w", err)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, fmt.Errorf("nft JSON 计数器列表无效")
	}

	for {
		// 尝试解析数组中的下一个元素
		var item struct {
			Counter *struct {
				Name    string `json:"name"`
				Bytes   int64  `json:"bytes"`
				Packets int64  `json:"packets"`
			} `json:"counter"`
		}
		// 如果到达数组末尾，退出循环
		if dec.More() {
			if err := dec.Decode(&item); err != nil {
				return nil, fmt.Errorf("nft JSON 解析失败: %w", err)
			}
		} else {
			break
		}

		if item.Counter == nil {
			continue
		}
		name := item.Counter.Name
		if _, ok := ParseEpochName(name); ok {
			if hasEpoch {
				return nil, fmt.Errorf("nft JSON 包含多个计数世代")
			}
			hasEpoch = true
		} else if _, _, ok := ParseCounterName(name); ok {
			hasAccounting = true
		} else if name != CTActivateCounter {
			continue
		}
		if _, exists := res[name]; exists {
			return nil, fmt.Errorf("nft JSON 包含重复计数器: %s", name)
		}
		res[name] = [2]int64{item.Counter.Bytes, item.Counter.Packets}
	}
	// dec.More alone also stops at EOF; require a complete document.
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return nil, fmt.Errorf("nft JSON 计数器列表不完整")
	}
	if err := skipObject(dec); err != nil {
		return nil, fmt.Errorf("nft JSON 解析失败: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("nft JSON 计数器列表后有多余内容")
	}
	if !hasAccounting && !hasEpoch {
		// A successful listing proves the table exists; preserve that fact so
		// Apply can populate the empty table without deleting any objects.
		return res, &ErrLookup{Msg: "现有 nft 计数表没有流量计数器"}
	}
	return res, nil
}

// skipToKey 定位当前 JSON 对象中的 key，返回时 key 的 value 尚未消费。
// json.Decoder.Token 不会返回冒号，因此不能把冒号当作独立 token；也不能在
// 读到对象起始 '{' 后直接 skipObject，否则会把目标 key 一并跳过。
func skipToKey(dec *json.Decoder, key string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("期望 JSON 对象")
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		name, ok := kt.(string)
		if !ok {
			return fmt.Errorf("JSON 对象键不是字符串")
		}
		if name == key {
			return nil
		}
		if err := skipValue(dec); err != nil {
			return err
		}
	}
	return io.EOF
}

// skipObject 跳过当前 JSON 对象（调用方已消费 '{'）。
func skipObject(dec *json.Decoder) error {
	for dec.More() {
		// 跳过 key
		if _, err := dec.Token(); err != nil {
			return err
		}
		// 跳过 value
		if err := skipValue(dec); err != nil {
			return err
		}
	}
	// 消费 '}'
	_, err := dec.Token()
	return err
}

// skipArray 跳过当前 JSON 数组（调用方已消费 '['）。
func skipArray(dec *json.Decoder) error {
	for dec.More() {
		if err := skipValue(dec); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// skipValue 跳过任意 JSON 值。
func skipValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); ok {
		switch delim {
		case '{':
			return skipObject(dec)
		case '[':
			return skipArray(dec)
		}
	}
	return nil
}

// ApplyScript loads one generated atomic nft batch; neither a temporary file
// nor the separately published bootstrap file is needed for a live update.
func ApplyScript(ctx context.Context, lock *os.File, script string) error {
	rc, _, detail := runCmd(ctx, lock, strings.NewReader(script), "nft", "-f", "-")
	if rc != 0 {
		if rc == 127 {
			detail = "未找到 nft 命令，请先安装 nftables"
		}
		return fmt.Errorf("nft -f 失败 (%d): %s", rc, strings.TrimSpace(detail))
	}
	return nil
}

// Repair is for a missing table only. It never flushes a live table.
func (n *Nft) Repair(ctx context.Context) error { return n.RepairLocked(ctx, nil) }

// RepairLocked keeps the collector lock alive during the nft command.
func (n *Nft) RepairLocked(ctx context.Context, lock *os.File) error {
	data, err := os.ReadFile(n.confPath)
	if err != nil {
		return fmt.Errorf("读取 nft 规则文件失败: %w", err)
	}
	script, err := repairScript(string(data), uint64(time.Now().UnixNano()))
	if err != nil {
		return err
	}
	return ApplyScript(ctx, lock, script)
}

var bootstrapEpochLine = regexp.MustCompile(`(?m)^    counter sbx_epoch_[0-9]+ [{] [}]$`)

func repairScript(script string, epoch uint64) (string, error) {
	// Older released files started by adding then deleting the table. Accept
	// their exact generated preamble, but never replay that destructive batch.
	legacy := nftHeader + "table inet " + NFTTable + "\ndelete table inet " + NFTTable + "\ntable inet " + NFTTable + " {\n"
	if body, ok := strings.CutPrefix(script, legacy); ok {
		script = nftHeader + nftCreateTable + body
	}
	if !strings.HasPrefix(script, nftHeader+nftCreateTable) || len(bootstrapEpochLine.FindAllStringIndex(script, 2)) != 1 {
		return "", fmt.Errorf("无法安全使用现有 nft 规则文件，请运行 sbx --apply-firewall")
	}
	// Reusing the saved epoch on every boot/repair could make the collector
	// subtract last boot's baseline from a freshly created counter.
	return bootstrapEpochLine.ReplaceAllString(script, fmt.Sprintf("    counter sbx_epoch_%d { }", epoch)), nil
}
