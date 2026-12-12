package firewall

import (
	"fmt"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

const nftHeader = "#!/usr/sbin/nft -f\n# 由 sbx 自动生成，请勿手工编辑\n"

// nft 1.0.6 ignores nested objects in a create-table block. Make the
// exclusive creation a separate command in the same atomic nft batch.
const nftCreateTable = "create table inet " + NFTTable + "\ntable inet " + NFTTable + " {\n"

// GenNFT is the bootstrap/repair file. Exclusive table creation means even a
// manual nft -f against a live table cannot reset its counters. Use Apply to
// update the live rules.
func GenNFT(list []nodes.Node, epoch uint64) string {
	return genNFT(list, epoch, nil)
}

// GenNFTUpdate replaces only the rules in SBX's three chains, in one nft
// transaction. Existing named counter objects (including the epoch marker)
// are neither redeclared nor reset. In-flight execution of the old rules still
// increments the same objects after the switch; removed nodes' counters remain
// readable until the whole table goes away. Keep the objects even when their
// rules are gone: there is no safe inferred last packet from the userspace dump.
// This costs two objects per distinct node ID seen in this table's lifetime;
// there is no growth on reapplying the same ID. SBX allocates IDs monotonically.
// The caller must serialize this plan with the SBX collector, repair and clear.
func GenNFTUpdate(list []nodes.Node, current Snapshot, newEpoch uint64) string {
	// A completely empty table has no baseline worth preserving. Add a fresh
	// epoch so the collector does not subtract the baseline of a lost table.
	return genNFT(list, newEpoch, current)
}

func genNFT(list []nodes.Node, epoch uint64, current Snapshot) string {
	var b strings.Builder
	b.WriteString(nftHeader)
	if current == nil {
		b.WriteString(nftCreateTable)
	} else {
		// Keep the base chains themselves so no hook is unregistered. Plain
		// add also covers older tables without sbx_ct. Do not add the table:
		// an external deletion between read and apply should fail the batch.
		for _, chain := range []string{"sbx_in", "sbx_out", "sbx_ct"} {
			fmt.Fprintf(&b, "add chain inet %s %s { %s }\n", NFTTable, chain, chainHook(chain))
			fmt.Fprintf(&b, "flush chain inet %s %s\n", NFTTable, chain)
		}
	}
	declareCounter := func(name string) {
		if _, exists := current[name]; !exists {
			if current == nil {
				fmt.Fprintf(&b, "    counter %s { }\n", name)
			} else {
				fmt.Fprintf(&b, "add counter inet %s %s\n", NFTTable, name)
			}
		}
	}
	_, hasCT := current[CTActivateCounter]
	if len(current) == 0 || (len(current) == 1 && hasCT) {
		declareCounter(fmt.Sprintf("sbx_epoch_%d", epoch))
	}
	declareCounter("sbx_sys_i")
	declareCounter("sbx_sys_o")
	for _, n := range list {
		id := nodes.IDString(n)
		declareCounter("sbx_n" + id + "_i")
		declareCounter("sbx_n" + id + "_o")
	}

	if current != nil {
		declareCounter(CTActivateCounter)
	}
	openChain := func(name string) {
		if current == nil {
			fmt.Fprintf(&b, "    chain %s {\n        %s\n", name, chainHook(name))
		}
	}
	closeChain := func() {
		if current == nil {
			b.WriteString("    }\n")
		}
	}
	rule := func(chain, format string, args ...any) {
		if current == nil {
			b.WriteString("        ")
		} else {
			fmt.Fprintf(&b, "add rule inet %s %s ", NFTTable, chain)
		}
		fmt.Fprintf(&b, format, args...)
		b.WriteByte('\n')
	}

	portSet := func(ranges [][2]int64) string {
		parts := make([]string, 0, len(ranges))
		for _, r := range ranges {
			if r[0] == r[1] {
				parts = append(parts, fmt.Sprintf("%d", r[0]))
			} else {
				parts = append(parts, fmt.Sprintf("%d-%d", r[0], r[1]))
			}
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	}

	type chainDef struct {
		chain   string
		ifaceKw string
		dirKw   string
		suffix  string
	}
	for _, cd := range []chainDef{
		{"sbx_in", "iifname", "dport", "i"},
		{"sbx_out", "oifname", "sport", "o"},
	} {
		openChain(cd.chain)
		rule(cd.chain, "%s \"lo\" return", cd.ifaceKw)
		rule(cd.chain, "counter name sbx_sys_%s", cd.suffix)
		for _, n := range list {
			ranges := nodes.ParsePorts(n)
			if len(ranges) == 0 {
				continue
			}
			for _, proto := range nodes.Protocols(n) {
				if cd.chain == "sbx_out" {
					// 出站（服务端→客户端回包）只按源端口匹配会误计：本机任何
					// 进程的随机临时端口（32768-60999，与节点默认分配区重叠）
					// 一旦撞上节点端口，整条无关连接（含 sing-box 自己访问上游、
					// 下载规则集、系统更新）的字节都会记到该节点头上，表现为
					// 「没人连节点也有流量」。加上 conntrack 原始方向的目的端口
					// ——这条连接当初就是连到这个节点端口的——才是真正的回包。
					rule(cd.chain, "%s %s %s ct original proto-dst %s counter name sbx_n%s_%s",
						proto, cd.dirKw, portSet(ranges), portSet(ranges), nodes.IDString(n), cd.suffix)
					continue
				}
				rule(cd.chain, "%s %s %s counter name sbx_n%s_%s",
					proto, cd.dirKw, portSet(ranges), nodes.IDString(n), cd.suffix)
			}
		}
		closeChain()
	}

	// conntrack 激活链（v3.0.8）：内核只在**存在引用 conntrack 的 netfilter 规则**时
	// 才真正为连接建立 conntrack 条目。全新的 Debian/Ubuntu 机器若没有任何防火墙规则，
	// nf_conntrack 模块虽已加载、/proc/net/nf_conntrack 也存在，但内容恒为空。
	//
	// 后果（真机实测）：面板的「在线 IP」判活以 conntrack 为主数据源，且刻意不在
	// conntrack「可用」时回退 /proc（避免已断开的 socket 残留复活成在线 IP）——
	// 于是 conntrack 恒空 ⇒ 在线 IP 恒为 0，而连接数（直接读 /proc/net/tcp）却正常，
	// 表现为「有连接数但在线 IP 显示 0」。
	//
	// 这里挂一条只做 `ct state new` 计数的链：它不 drop、不 accept 决策
	// （policy accept，counter 是终结动作之外的观察动作），因此对放行行为零影响，
	// 唯一作用是让内核为流量建立 conntrack 条目。优先级 -150（早于 filter，
	// 与 conntrack 的 defrag/prerouting 语义无冲突），仅 input 方向即可激活跟踪。

	if current == nil {
		declareCounter(CTActivateCounter)
	}
	openChain("sbx_ct")
	rule("sbx_ct", "ct state new counter name %s", CTActivateCounter)
	closeChain()
	if current == nil {
		b.WriteString("}\n")
	}
	return b.String()
}

func chainHook(chain string) string {
	switch chain {
	case "sbx_in":
		return "type filter hook input priority 300; policy accept;"
	case "sbx_out":
		return "type filter hook output priority 300; policy accept;"
	case "sbx_ct":
		return "type filter hook input priority -150; policy accept;"
	default:
		panic("unknown SBX traffic chain: " + chain)
	}
}
