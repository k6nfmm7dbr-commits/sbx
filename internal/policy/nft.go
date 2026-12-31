package policy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// PolicyTable 是策略 enforcement 的独立 nft 表名，与计数表 sbx_traffic 分离，
// 绝不 flush 用户自己的 nftables ruleset。
const PolicyTable = "sbx_policy"

// policyPriority 是策略 drop 链的优先级：必须早于计数链（300），
// 这样被 pause/IP limit 拒绝的包不会进入计数。
const policyPriority = 200

// genPolicyNFT 生成策略 enforcement 的 nft 脚本。
// pausedPorts: 已暂停节点端口；ipLimits: nodeID -> 允许的 IP 集合；
// rateLimitPorts: 端口 -> 限速值（Mbps，每方向独立），仅含 mbps>0 的端口；
// provSets: nodeID -> 该节点允许的来源省份 IPv4 段（并集，已合并）。
// 暂停对 input dport 和 output sport 都 drop，优先级早于流量计数链，覆盖已建立连接。
// IP limit 用 allow set：达限后只放行已获 slot 的 IP，其余 drop（不随机踢旧 IP）。
//
// 省份限制用「源地址白名单」：`ip saddr != @prov_<id>_v4 drop`，非白名单源
// 连 SYN 都进不来（不像 IP limit 需要放行 SYN 让 conntrack 观察候选）。
// 省级数据只覆盖 IPv4；启用限制的节点会同时创建空的 v6 allow set，
// 使 `ip6 saddr != @空集` 恒真——IPv6 一律拒绝（fail-closed），
// 绝不因为「查不到省份」而默认放行。
//
// 限速用 nftables `limit rate over ... drop`（policer，丢弃超额包）实现，不引入
// tc/qdisc 等额外子系统——与「nftables-only、单二进制、绝不 flush 用户规则」的
// 架构一致。据实说明其性质：这是**限速器（policing，丢超额包）而非整形器
// （shaping，排队延迟）**；对 TCP 仍能有效限流（丢包触发拥塞控制回退），
// 但不如 tc HTB 平滑、会有少量重传开销。Mbps 按 10^6 bit/s 计：
// 每秒字节数 = mbps × 125000。
func genPolicyNFT(pausedPorts map[int64]bool, ipLimits map[string]map[string]bool, rateLimitPorts map[int64]int, provSets map[string][]string, list []nodes.Node) string {
	var b strings.Builder
	b.WriteString("#!/usr/sbin/nft -f\n")
	b.WriteString("# 由 sbx 策略层自动生成，请勿手工编辑\n")
	fmt.Fprintf(&b, "table inet %s\n", PolicyTable)
	fmt.Fprintf(&b, "delete table inet %s\n", PolicyTable)
	fmt.Fprintf(&b, "table inet %s {\n", PolicyTable)

	// 端口 -> 节点 id 映射（IP limit 规则需要按端口写）
	portToID := map[int64]string{}
	for _, n := range list {
		id := nodes.IDString(n)
		if p, ok := nodes.ListenPort(n); ok {
			portToID[p] = id
		}
	}
	// 输出必须确定性：map 迭代顺序随机会让相同输入产出不同脚本文本，
	// 导致规则不可 diff、无法 golden 测试、线上排查时规则顺序乱跳。
	orderedPorts := make([]int64, 0, len(portToID))
	for p := range portToID {
		orderedPorts = append(orderedPorts, p)
	}
	sortInt64(orderedPorts)

	orderedIPLimitIDs := make([]string, 0, len(ipLimits))
	for id := range ipLimits {
		orderedIPLimitIDs = append(orderedIPLimitIDs, id)
	}
	sort.Strings(orderedIPLimitIDs)

	orderedProvIDs := make([]string, 0, len(provSets))
	for id := range provSets {
		orderedProvIDs = append(orderedProvIDs, id)
	}
	sort.Strings(orderedProvIDs)

	// 限速端口按升序输出（确定性）。
	orderedRatePorts := make([]int64, 0, len(rateLimitPorts))
	for p := range rateLimitPorts {
		if rateLimitPorts[p] > 0 {
			orderedRatePorts = append(orderedRatePorts, p)
		}
	}
	sortInt64(orderedRatePorts)

	hasAny := len(pausedPorts) > 0 || len(ipLimits) > 0 || len(orderedRatePorts) > 0 || len(provSets) > 0
	if hasAny {
		if len(pausedPorts) > 0 {
			ports := make([]int64, 0, len(pausedPorts))
			for p := range pausedPorts {
				ports = append(ports, p)
			}
			sortInt64(ports)
			fmt.Fprintf(&b, "    set paused_ports {\n        type inet_service\n        flags interval\n        elements = { %s }\n    }\n",
				joinPorts(ports))
		}
		// IP limit 节点固定创建 v4/v6 两个 allow set（空集也合法），保证规则引用始终有效。
		for _, id := range orderedIPLimitIDs {
			ips := ipLimits[id]
			v4 := []string{}
			v6 := []string{}
			for ip := range ips {
				if strings.Contains(ip, ":") {
					v6 = append(v6, ip)
				} else {
					v4 = append(v4, ip)
				}
			}
			writeIPSet(&b, "ip_allow_"+id+"_v4", "ipv4_addr", v4, false)
			writeIPSet(&b, "ip_allow_"+id+"_v6", "ipv6_addr", v6, false)
		}
		// 省份白名单节点：v4 集合是该节点所选省份的段并集；v6 集合刻意为空，
		// 让 `ip6 saddr != @空集` 恒成立——省级数据不覆盖 IPv6，宁可拒绝。
		for _, id := range orderedProvIDs {
			writeIPSet(&b, "prov_"+id+"_v4", "ipv4_addr", provSets[id], true)
			writeIPSet(&b, "prov_"+id+"_v6", "ipv6_addr", nil, true)
		}
	}

	// input 链：暂停规则先于 IP allow 和 rate policing，并早于计数链，
	// 因此暂停节点的 TCP/UDP 包（含既有连接）全被丢弃且不计入其流量。
	fmt.Fprintf(&b, "    chain policy_in {\n        type filter hook input priority %d; policy accept;\n", policyPriority)
	if len(pausedPorts) > 0 {
		b.WriteString("        tcp dport @paused_ports drop\n")
		b.WriteString("        udp dport @paused_ports drop\n")
	}
	// 省份白名单：源地址不在允许集合内一律 drop（含 SYN）。放在 IP limit 之前，
	// 让「来源省份」这一层判定不依赖 slot 授予状态。
	for _, p := range orderedPorts {
		id := portToID[p]
		if _, ok := provSets[id]; !ok {
			continue
		}
		fmt.Fprintf(&b, "        tcp dport %d ip saddr != @prov_%s_v4 drop\n", p, id)
		fmt.Fprintf(&b, "        udp dport %d ip saddr != @prov_%s_v4 drop\n", p, id)
		// v6 集合为空：`!= @空集` 恒真，IPv6 连接一律拒绝（省级数据仅覆盖 IPv4）。
		fmt.Fprintf(&b, "        tcp dport %d ip6 saddr != @prov_%s_v6 drop\n", p, id)
		fmt.Fprintf(&b, "        udp dport %d ip6 saddr != @prov_%s_v6 drop\n", p, id)
	}
	for _, p := range orderedPorts {
		id := portToID[p]
		if _, ok := ipLimits[id]; !ok {
			continue
		}
		// 达 IP 限的节点：只放行 allow set 内的源 IP。
		// 关键：只 drop「已建立（ct state established）」的连接，放行 SYN（new）——
		// 否则第二个 IP 的 SYN 会被直接丢弃，连握手都起不来，conntrack 也看不到候选，
		// 导致「严格 allow set」出现鸡生蛋死锁（第二个 IP 永远拿不到 slot）。
		// 放行 SYN 后，握手可完成、conntrack 能看到 SYN_RECV 候选，Slot Manager
		// 才会临时授予并把它加进 allow set，随后其数据包放行。
		fmt.Fprintf(&b, "        tcp dport %d ct state established ip saddr != @ip_allow_%s_v4 drop\n", p, id)
		fmt.Fprintf(&b, "        udp dport %d ct state established ip saddr != @ip_allow_%s_v4 drop\n", p, id)
		fmt.Fprintf(&b, "        tcp dport %d ct state established ip6 saddr != @ip_allow_%s_v6 drop\n", p, id)
		fmt.Fprintf(&b, "        udp dport %d ct state established ip6 saddr != @ip_allow_%s_v6 drop\n", p, id)
	}
	// 限速（入站方向 = 客户端上传）：丢弃超过 mbps 的包。
	for _, p := range orderedRatePorts {
		bps := rateBytesPerSec(rateLimitPorts[p])
		fmt.Fprintf(&b, "        tcp dport %d limit rate over %d bytes/second burst %d bytes drop\n", p, bps, bps)
		fmt.Fprintf(&b, "        udp dport %d limit rate over %d bytes/second burst %d bytes drop\n", p, bps, bps)
	}
	b.WriteString("    }\n")

	// output 链：暂停节点的回包也必须阻断；限速同样包含下载方向。
	fmt.Fprintf(&b, "    chain policy_out {\n        type filter hook output priority %d; policy accept;\n", policyPriority)
	if len(pausedPorts) > 0 {
		b.WriteString("        tcp sport @paused_ports drop\n")
		b.WriteString("        udp sport @paused_ports drop\n")
	}
	// Only original inbound flows' reply direction is filtered. A local upstream
	// connection whose ephemeral source port collides with a node port is NOT a
	// client reply. Conntrack's original source preserves the same GeoIP boundary
	// as ingress (proxies/SNAT still hide the end client). Missing conntrack cannot
	// prove reply identity; ingress filtering remains effective in that case.
	for _, p := range orderedPorts {
		id := portToID[p]
		if _, ok := provSets[id]; !ok {
			continue
		}
		for _, proto := range []string{"tcp", "udp"} {
			fmt.Fprintf(&b, "        meta nfproto ipv4 %s sport %d ct direction reply ct original proto-dst %d ct original ip saddr != @prov_%s_v4 drop\n", proto, p, p, id)
			fmt.Fprintf(&b, "        meta nfproto ipv6 %s sport %d ct direction reply ct original proto-dst %d ct original ip6 saddr != @prov_%s_v6 drop\n", proto, p, p, id)
		}
	}
	// 限速（出站方向 = 客户端下载）：与入站独立各自限到 mbps。
	for _, p := range orderedRatePorts {
		bps := rateBytesPerSec(rateLimitPorts[p])
		fmt.Fprintf(&b, "        tcp sport %d limit rate over %d bytes/second burst %d bytes drop\n", p, bps, bps)
		fmt.Fprintf(&b, "        udp sport %d limit rate over %d bytes/second burst %d bytes drop\n", p, bps, bps)
	}
	b.WriteString("    }\n")

	b.WriteString("}\n")
	return b.String()
}

// rateBytesPerSec 把 Mbps（10^6 bit/s）换算为每秒字节数，供 nft limit rate 使用。
func rateBytesPerSec(mbps int) int64 { return int64(mbps) * 125000 }

func sortInt64(a []int64) { sort.Slice(a, func(i, j int) bool { return a[i] < a[j] }) }

func joinPorts(ports []int64) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, fmt.Sprintf("%d", p))
	}
	return strings.Join(parts, ", ")
}

// writeIPSet 写一个 nft set；空列表时省略 elements（空 set 合法且可被规则引用）。
// interval 为 true 时声明 flags interval：nft 要求含前缀（CIDR）元素的集合必须
// 显式声明，否则 `nft -f` 直接报错；纯地址集合不需要，保持原有集合类型不变。
func writeIPSet(b *strings.Builder, name, typ string, elements []string, interval bool) {
	sort.Strings(elements)
	fmt.Fprintf(b, "    set %s {\n        type %s\n", name, typ)
	if interval {
		b.WriteString("        flags interval\n")
	}
	if len(elements) > 0 {
		fmt.Fprintf(b, "        elements = { %s }\n", strings.Join(elements, ", "))
	}
	b.WriteString("    }\n")
}

// applyEnforcement 生成策略 nft 脚本并应用。暂停节点、IP limit 和 rate limit 共用独立策略表。
//
// 返回错误不阻断 reconcile 的状态发布（见 reconcile 注释）：调用方把它记进
// lastErr 并继续发布状态，这样 nft 应用暂时失败时面板仍显示真实用量，
// 且用户能从 policy_error 看到「阻断未生效」。
//
// 后端：nftables-only。策略 enforcement 用 allow set + ct state 规则实现，
// 与流量统计共用同一套 nftables 基础设施（表分离：sbx_policy / sbx_traffic）。
//
// 应用节流：
//   - 立即应用：节点暂停翻转 / IP 受限节点集合变化 / 节点端口形态变化；
//   - 节流合并：仅 allow set 的 IP 内容变化（slot 授予/释放/provisional 超时）。
//     此类变化在名额未满的受限节点上可被扫描者用 SYN churn 诱发成
//     「每秒一次整表 nft -f 重写」；合并到 enforceMinInterval 窗口后，
//     最坏情况是已被拒的 IP 多等一个窗口才重试、新 grant 的 IP 多等一个窗口
//     才完全生效（其 SYN 本就靠 provisional 放行），语义可接受。
//     合并不是丢弃：applied 与目标持续不一致，间隔一到下一轮立即应用，收敛。
func (s *Service) applyEnforcement(ctx context.Context, pausedNodes map[string]bool,
	ipBlocked map[string]map[string]bool, rateLimited map[string]int, list []nodes.Node) error {

	return s.enforcePolicy(ctx, pausedNodes, ipBlocked, rateLimited, list, false)
}

func (s *Service) enforcePolicy(ctx context.Context, pausedNodes map[string]bool,
	ipBlocked map[string]map[string]bool, rateLimited map[string]int, list []nodes.Node, force bool) error {

	fail := func(err error) error { s.provinceApplyError = err.Error(); return err }
	generationPath := filepath.Join(s.appDir, ".policy-generation")
	generation, err := os.ReadFile(generationPath)
	if err != nil && !os.IsNotExist(err) {
		return fail(err)
	}
	// An attempted write by another process invalidates our cached readback.
	foreignWrite := string(generation) != s.appliedGeneration
	if foreignWrite {
		s.policyReadState = ""
		s.policyHasReference = false
	}

	provKeys := provinceKeys(list)
	snapshot, snapshotErr := s.activeProvinceSnapshot(true)
	var provVersion string
	if snapshotErr == nil {
		provVersion = snapshot.Metadata().DataSHA256
	}
	s.provinceSnapshotError = snapshotErr
	needEnforce := len(pausedNodes) > 0 || len(ipBlocked) > 0 || len(rateLimited) > 0 || len(provKeys) > 0

	pausedChanged := !sameNodeSet(s.appliedPaused, pausedNodes)
	ipKeysChanged := !sameIPLimitKeys(s.appliedIPLimit, ipBlocked)
	ipContentChanged := !sameIPLimits(s.appliedIPLimit, ipBlocked)
	rateChanged := !sameRate(s.appliedRate, rateLimited)
	provChanged := !sameStringMap(s.appliedProv, provKeys) ||
		(s.appliedProvVersion != provVersion && (len(provKeys) > 0 || len(s.appliedProv) > 0))
	shape := s.cachedNodesShape(list)
	shapeChanged := shape != s.appliedShape &&
		(needEnforce || len(s.appliedPaused) > 0 || len(s.appliedIPLimit) > 0 || len(s.appliedRate) > 0 || len(s.appliedProv) > 0)
	changed := pausedChanged || ipContentChanged || rateChanged || provChanged || shapeChanged
	now := s.now()
	if !changed || !force && !foreignWrite && ipContentChanged && !pausedChanged && !ipKeysChanged && !rateChanged && !provChanged && !shapeChanged {
		state, readErr := s.verifyPolicy(ctx, force)
		if state == policyUnreadable && (!changed || !force) {
			return fail(readErr)
		}
		if !changed && !needEnforce && state == policyMissing {
			s.enforcementInitialized = true
			s.appliedGeneration = string(generation)
			return s.enforcementHealth()
		}
		if state == policyCurrent && !foreignWrite && (!changed || !force && s.enforceMinInterval > 0 && !s.lastEnforceAt.IsZero() && now.Sub(s.lastEnforceAt) < s.enforceMinInterval) {
			return s.enforcementHealth()
		}
		if state == policyDrifted || state == policyMissing && needEnforce {
			slog.Warn("nft 策略表需要重新同步", "readback", state)
		}
	}

	// 端口映射只在确定本轮确实要应用时才展开，并合并为一次节点列表遍历。
	pausedPorts := make(map[int64]bool, len(pausedNodes))
	ratePorts := make(map[int64]int, len(rateLimited))
	for _, n := range list {
		id := nodes.IDString(n)
		_, paused := pausedNodes[id]
		mbps, rate := rateLimited[id]
		if !paused && (!rate || mbps <= 0) {
			continue
		}
		if p, ok := nodes.ListenPort(n); ok {
			if paused {
				pausedPorts[p] = true
			}
			if rate && mbps > 0 {
				ratePorts[p] = mbps
			}
		}
	}
	script := genPolicyNFT(pausedPorts, ipBlocked, ratePorts, s.cachedProvinceSets(list, snapshot, provKeys), list)
	if err := os.MkdirAll(s.appDir, 0o755); err != nil {
		return fail(err)
	}
	// 必须是策略专属路径：复用计数规则文件（nft.conf）会覆盖 sbx_traffic
	// 计数表定义，且 firewall.Nft.Repair 自愈时重放策略脚本，计数器再也建不回来。
	path := s.policyConf
	if path == "" {
		path = DefaultPolicyConf(s.appDir)
	}
	if err := fsx.WriteFileAtomic(path, []byte(script), 0o644); err != nil {
		return fail(err)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fail(err)
	}
	token := hex.EncodeToString(nonce[:])
	if err := fsx.WriteFileAtomic(generationPath, []byte(token), 0600); err != nil {
		return fail(err)
	}
	// A write invalidates the previous kernel reference even if the result is
	// ambiguous. Never advertise success from the command exit code alone.
	s.policyHasReference = false
	s.policyReadState = ""
	if err := s.applyPrivateScript(ctx, script); err != nil {
		return fail(err)
	}
	state, hash, readErr := s.readPolicy(ctx, script)
	s.lastProbeAt, s.policyReadState, s.policyReadError = s.now(), state, readErr
	if state != policyCurrent {
		if readErr == nil {
			readErr = fmt.Errorf("nft 策略应用后读回状态: %s", state)
		}
		return fail(readErr)
	}
	s.policyReference, s.policyHasReference = hash, true
	s.appliedGeneration = token
	s.appliedProvVersion = provVersion
	// 只有真正应用成功才记账，否则下一轮会因「无变化」而跳过重试。
	s.appliedPaused = pausedNodes
	s.appliedIPLimit = ipBlocked
	s.appliedRate = rateLimited
	s.appliedProv = provKeys
	s.appliedShape = shape
	s.lastEnforceAt = now
	s.enforcementInitialized = true
	return s.enforcementHealth()
}

// nodesShape 生成「节点 id→端口集合」的规范化摘要（排序、确定输出），
// 用于感知节点端口变化——规则文本按端口生成，但 applied 比较的键是节点 id，
// 不看端口就会在节点改端口后跳过应用，留下指向旧端口的死规则。
//
// Compare immutable scalar keys, including edits to maps in the same slice.
func (s *Service) cachedNodesShape(list []nodes.Node) string {
	if len(s.shapeNodes) == len(list) && s.shapeCache != "" {
		equal := true
		for i, n := range list {
			if activityNodeKey(n) != s.shapeNodes[i] {
				equal = false
				break
			}
		}
		if equal {
			return s.shapeCache
		}
	}
	keys := make([]activityKey, len(list))
	for i, n := range list {
		keys[i] = activityNodeKey(n)
	}
	s.shapeNodes = keys
	s.shapeCache = nodesShape(list)
	return s.shapeCache
}

func nodesShape(list []nodes.Node) string {
	parts := make([]string, 0, len(list))
	for _, n := range list {
		ports := make([]string, 0, 2)
		if port, ok := nodes.ListenPort(n); ok {
			ports = append(ports, fmt.Sprintf("%d-%d", port, port))
		}
		sort.Strings(ports)
		parts = append(parts, nodes.IDString(n)+"="+strings.Join(ports, ","))
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

func sameIPLimitKeys(a, b map[string]map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for id := range a {
		if _, ok := b[id]; !ok {
			return false
		}
	}
	return true
}

// probeInterval 是策略表存在性探测的间隔（每次探测是一次 nft exec，
// 不能每秒做；被外部删除后最坏一个间隔内自愈，方向仍是 fail-closed）。
func sameNodeSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// sameRate 比较两个「nodeID -> mbps」限速映射是否完全一致。
func sameRate(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for id, v := range a {
		if bv, ok := b[id]; !ok || bv != v {
			return false
		}
	}
	return true
}

func sameIPLimits(a map[string]map[string]bool, b map[string]map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for id, ips := range a {
		other, ok := b[id]
		if !ok || len(ips) != len(other) {
			return false
		}
		for ip := range ips {
			if !other[ip] {
				return false
			}
		}
	}
	return true
}

// provinceKeys 返回「配了来源省份限制」的节点及其规范化省份串，
// 用于变更比较（不含 IP 段本身，避免每轮比较上万条 CIDR）。
func provinceKeys(list []nodes.Node) map[string]string {
	out := make(map[string]string)
	for _, n := range list {
		provs := nodes.ProvincesOf(n)
		if len(provs) == 0 {
			continue
		}
		if normalized, err := geo.NormalizeAll(provs); err == nil {
			provs = normalized
		} else {
			// A malformed single entry containing commas must not match a valid list.
			out[nodes.IDString(n)] = "!invalid:" + fmt.Sprintf("%q", provs)
			continue
		}
		out[nodes.IDString(n)] = strings.Join(provs, ",")
	}
	return out
}

// sameStringMap 比较两个 string->string 映射是否完全一致。
func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// cachedProvinceSets 把节点的省份白名单展开为 IPv4 段并集，按节点 ID、规范化省份及数据版本缓存。
// 合并完整离线 CIDR 表有实际成本；节点文件与数据摘要未变化时复用。
//
// 数据异常时按「空集合」下发——`!= @空集` 恒真，等于全拒绝：宁可让用户
// 立刻发现连不上并来排查，也不能因为查不到归属就静默放行。
func (s *Service) cachedProvinceSets(list []nodes.Node, snapshot *geo.ProvinceSnapshot, keys map[string]string) map[string][]string {
	var version string
	if snapshot != nil {
		version = snapshot.Metadata().DataSHA256
	}
	if s.provCache != nil && s.provCacheVersion == version && sameStringMap(s.provNodes, keys) {
		return s.provCache
	}
	sets := make(map[string][]string)
	s.provErrors = make(map[string]string)
	for _, n := range list {
		provs := nodes.ProvincesOf(n)
		if len(provs) == 0 {
			continue
		}
		id := nodes.IDString(n)
		if snapshot == nil {
			sets[id] = nil // deny both IP families; unrelated policies still apply
			continue
		}
		cidrs, err := snapshot.CIDRs(provs)
		if err != nil {
			s.provErrors[id] = err.Error()
			slog.Error("省份 IP 段数据异常, 该节点将拒绝全部来源", "node", id, "error", err)
			cidrs = nil
		}
		sets[id] = cidrs
	}
	s.provNodes = keys
	s.provCache = sets
	s.provCacheVersion = version
	return sets
}

// A province data error here means nft enforcement itself was confirmed.
// In this case restricted ports have empty source allow sets and unrelated
// pause/IP/rate rules are still enforced. Keep it visible as degraded health.
func (s *Service) enforcementHealth() error {
	s.provinceApplyError = ""
	if s.provinceSnapshotError != nil {
		return fmt.Errorf("%w；来源受限节点保持隔离（如有）", s.provinceSnapshotError)
	}
	return s.provinceDataError()
}

func (s *Service) provinceDataError() error {
	if len(s.provErrors) == 0 {
		return nil
	}
	ids := make([]string, 0, len(s.provErrors))
	for id := range s.provErrors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return fmt.Errorf("节点 %s 的省份数据无效，已拒绝其全部来源", strings.Join(ids, ","))
}

// ProvinceStatus never mutates policy. The last bounded probe distinguishes
// unreadable from missing/drifted; no one-time write is an ongoing guarantee.
func (s *Service) ProvinceStatus(nodeID string, desired []string) string {
	canonical, err := geo.NormalizeAll(desired)
	if err != nil {
		return "error"
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.policyReadState == policyUnreadable {
		return "unreadable"
	}
	if s.provErrors[nodeID] != "" || s.provinceApplyError != "" {
		return "error"
	}
	key, restricted := s.appliedProv[nodeID]
	if len(canonical) == 0 {
		if !restricted && s.enforcementInitialized && (s.policyReadState == policyCurrent || s.policyReadState == policyMissing) {
			return "applied"
		}
		return "pending"
	}
	snapshot, err := s.ProvinceSnapshot()
	if err != nil || s.provinceSnapshotError != nil {
		return "error"
	}
	if restricted && key == strings.Join(canonical, ",") &&
		s.appliedProvVersion == snapshot.Metadata().DataSHA256 && s.policyReadState == policyCurrent {
		return "applied"
	}
	return "pending"
}
