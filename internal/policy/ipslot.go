package policy

import (
	"sort"
	"strings"
	"time"
)

// cloneForPersist 是唯一允许把 conntrack 字符串存入长期状态的入口：解析器返回的
// IP 可能只是整张 /proc 文件的子串，直接持久化会让大缓冲区存活到 idle GC；
// 每个持久化新 key 只复制 IP 本身的少量字节，后续 lookup 仍按内容匹配。
func cloneForPersist(s string) string { return strings.Clone(s) }

// 状态表容量上限。
//
// Slots/Observed/Rejected 原本只有「过期」没有「峰值」：伪造源 IP 的 SYN 泛洪
// 每秒可产生上万个不同源地址，每一条都要活满 idle / rejectedTTL（60s），
// 于是内存占用由攻击速率决定，而不是由配置决定。多节点还要各存一份。
//
// 上限不参与安全判定——allow set 的权威来源始终是 Slots，被淘汰的只是
// 「没拿到名额的陌生 IP」的记忆；丢一条 Rejected 记录最多让同一个 IP
// 被重复拒绝一次。
const (
	// slotsHardCap 是未启用 IP 限制（maxIPs<=0）时 Slots 的硬顶。
	// 启用限制时上限就是 maxIPs，由 API 限制在 1..65535。
	slotsHardCap = 65536
	// observedFloor 是 Observed/Rejected 的最小上限；启用 IP 限制时按名额放大，
	// 避免大规模真实部署被误伤（真实大流量节点会有远超 8192 的瞬时 IP）。
	observedFloor = 8192
	observedCeil  = 65536
	// observedPerSlot 是每个允许名额折算的观察条目数：在线 IP 的几倍足以覆盖
	// 「连上又断开」「扫描」这类短期噪声。
	observedPerSlot = 4
)

// stateCaps 返回本轮 Slots 与 Observed/Rejected 的硬上限。
func stateCaps(maxIPs int) (slots, observed int) {
	if maxIPs <= 0 {
		return slotsHardCap, observedFloor
	}
	observed = maxIPs * observedPerSlot
	if observed < observedFloor {
		observed = observedFloor
	}
	if observed > observedCeil {
		observed = observedCeil
	}
	return maxIPs, observed
}

// IPActivity 是单轮采集得到的某个客户端 IP 的活动摘要（TCP/UDP 合并）。
type IPActivity struct {
	IP          string
	TCPSessions int
	UDPSessions int
	Traffic     bool // 本轮判定有流量（conntrack 字节有增量）
}

// IPSlot 已获得使用资格（granted）的 IP：既可能是已确认在线（ESTABLISHED），
// 也可能是候选（刚发 SYN 尚未完成握手）的 provisional 授予。
type IPSlot struct {
	IP          string
	GrantedAt   time.Time
	LastSeen    time.Time
	LastTraffic time.Time
	TCP         bool
	UDP         bool
	// Provisional 为 true 表示该 slot 是「候选 → 临时授予」，握手尚未完成；
	// 若超过 provisionalTTL 仍未建立，将被释放。
	Provisional bool
	CandidateAt time.Time
}

// ObservedIP 采集层观察到的 IP。
type ObservedIP struct {
	IP          string
	FirstSeen   time.Time
	LastSeen    time.Time
	LastTraffic time.Time
	TCPSessions int
	UDPSessions int
}

// NodeIPState 单节点 IP 状态：
//
//	Slots    = Granted（合法使用资格，allow set 的权威来源）
//	Observed = 发现过（含候选/扫描）
//	Rejected = 因超出上限被拒绝
type NodeIPState struct {
	Slots    map[string]*IPSlot
	Observed map[string]*ObservedIP
	Rejected map[string]time.Time
	MaxIPs   int
}

func newIPState() *NodeIPState {
	return &NodeIPState{
		Slots:    map[string]*IPSlot{},
		Observed: map[string]*ObservedIP{},
		Rejected: map[string]time.Time{},
	}
}

func lastActive(lastSeen, lastTraffic time.Time) time.Time {
	if lastTraffic.After(lastSeen) {
		return lastTraffic
	}
	return lastSeen
}

// Reconcile 执行一轮严格 admission（原子：检查容量 + 授予 + 更新内存在同一调用内完成）。
//
// active 是「已建立并判活在线」的 IP；candidates 是「发起握手但尚未 ESTABLISHED」的 IP。
// maxIPs<=0 表示不限制。
//
//   - 已持有 slot 优先保留；
//   - active 优先于 candidate；
//   - 候选在有名额时 provisional 授予（进 allow set，让握手完成）；
//   - 候选超过 provisionalTTL 仍未建立 → 释放 provisional slot；
//   - 超出上限的（actives 与 candidates）→ Rejected，绝不进 allow set。
//
// 返回 allowSet（所有 slot，含 provisional）与是否有新拒绝。
func (st *NodeIPState) Reconcile(active, candidates map[string]IPActivity, maxIPs int, now time.Time, idle, rejectedTTL, provisionalTTL time.Duration) (allowSet map[string]bool, hasRejected bool) {
	return st.reconcile(active, candidates, maxIPs, now, idle, rejectedTTL, provisionalTTL, true)
}

// reconcile 执行 slot 状态更新。production reconcile 在未启用 IP limit 时不需要
// nft allowSet，因此可传 false 避免每个节点每轮构造一张随后被丢弃的 map；导出
// Reconcile 包装仍保持原有返回契约（总是返回所有 slots）。
func (st *NodeIPState) reconcile(active, candidates map[string]IPActivity, maxIPs int, now time.Time, idle, rejectedTTL, provisionalTTL time.Duration, buildAllowSet bool) (allowSet map[string]bool, hasRejected bool) {
	st.MaxIPs = maxIPs
	slotCap, observedCap := stateCaps(maxIPs)

	type want struct {
		ip     string
		active bool
	}
	all := make([]want, 0, len(active)+len(candidates))

	// 1) 更新 Observed（active 与 candidate 都算「见过」）。active/candidates
	// 本身已经是去重 map；再额外构造一个 seen map 只为记录同样的 membership
	// 会多一次每 IP 的写入与整张临时 map。候选重叠直接查 active，slot 保留则查
	// 两个源 map，消除该临时集合而不改变去重/释放语义。
	for ip, a := range active {
		stableIP := st.touchObserved(ip, a, now)
		all = append(all, want{ip: stableIP, active: true})
	}
	for ip, a := range candidates {
		if _, ok := active[ip]; ok {
			continue // 已在 active 里
		}
		stableIP := st.touchObserved(ip, a, now)
		all = append(all, want{ip: stableIP, active: false})
	}

	// 2) Rejected TTL 清理。
	for ip, t := range st.Rejected {
		if now.Sub(t) > rejectedTTL {
			delete(st.Rejected, ip)
		}
	}

	// 3) 释放 slot：本轮不在 active（conntrack 已无 ESTABLISHED 流 = 确认关闭/FIN/RST/超时）
	// 立即释放；grace/dead 由 buildActivity 的字节增量判活承担（半开 ESTABLISHED 仍保留）。
	// released 记录本轮刚释放的 IP，admission 不得在同一轮立刻 re-grant。
	released := map[string]bool{}
	for ip, slot := range st.Slots {
		_, isActive := active[ip]
		_, isCandidate := candidates[ip]
		if !isActive && !isCandidate {
			delete(st.Slots, ip)
			released[ip] = true
			continue
		}
		if slot.Provisional && now.Sub(slot.CandidateAt) > provisionalTTL {
			delete(st.Slots, ip)
			released[ip] = true
		}
	}

	// 4) 只有出现「没有 slot、且非本轮刚释放」的新 IP 时才需要排序。
	// 稳态每秒重复看到的 IP 已全部持有 slot，admission 顺序不会改变任何结果，
	// 原先仍对所有 IP 排序（50 个在线 IP/node × 50 节点 → 每秒约 15k 次
	// comparator/map lookup）。现在稳态跳过 sort；发生新 IP admission 时则保留
	// 完全相同的优先级与 FirstSeen/IP tie-break 语义。
	needsAdmission := false
	for i := range all {
		if _, has := st.Slots[all[i].ip]; !has && !released[all[i].ip] {
			needsAdmission = true
			break
		}
	}
	if needsAdmission {
		// 排序元数据只在有新 IP 时临时分配，稳态路径的 want slice 保持紧凑。
		type rankedWant struct {
			want
			priority  uint8
			firstSeen time.Time
		}
		ranked := make([]rankedWant, len(all))
		for i, w := range all {
			entry := rankedWant{want: w}
			slot, has := st.Slots[w.ip]
			switch {
			case has && !slot.Provisional && w.active:
				entry.priority = 0
			case w.active:
				entry.priority = 1
			case has && slot.Provisional:
				entry.priority = 2
			default:
				entry.priority = 3
			}
			if o := st.Observed[w.ip]; o != nil {
				entry.firstSeen = o.FirstSeen
			}
			ranked[i] = entry
		}
		sort.Slice(ranked, func(i, j int) bool {
			a, b := ranked[i], ranked[j]
			if a.priority != b.priority {
				return a.priority < b.priority
			}
			if !a.firstSeen.Equal(b.firstSeen) {
				return a.firstSeen.Before(b.firstSeen)
			}
			return a.ip < b.ip
		})
		for i := range all {
			all[i] = ranked[i].want
		}
	}

	// 5) Admission。
	for _, w := range all {
		if released[w.ip] {
			continue // 本轮刚释放，不 re-grant
		}
		a := active[w.ip]
		if !w.active {
			a = candidates[w.ip]
		}
		if slot, ok := st.Slots[w.ip]; ok {
			slot.LastSeen = now
			if a.TCPSessions > 0 {
				slot.TCP = true
			}
			if a.UDPSessions > 0 {
				slot.UDP = true
			}
			if a.Traffic {
				slot.LastTraffic = now
			}
			if w.active {
				// 成功建立 → 不再是 provisional。
				slot.Provisional = false
				slot.CandidateAt = time.Time{}
			}
			continue
		}
		hasRoom := len(st.Slots) < slotCap
		// 名额已满但本 IP 已完成握手 → 抢占一个 provisional slot。
		// provisional 只是「让 SYN 能过 nft」的临时预留，不代表在用连接；
		// 真实客户端的优先级必须高于它，否则只发 SYN 的陌生 IP 能占死名额。
		// 被抢占者进 Rejected（其 SYN 本轮起被拦，下轮可重新竞争）。
		if !hasRoom && w.active {
			if victim := oldestProvisional(st); victim != "" {
				delete(st.Slots, victim)
				st.Rejected[victim] = now
				hasRejected = true
				hasRoom = true
			}
		}
		if hasRoom {
			slot := &IPSlot{
				IP:        w.ip,
				GrantedAt: now,
				LastSeen:  now,
				TCP:       a.TCPSessions > 0,
				UDP:       a.UDPSessions > 0,
			}
			if w.active {
				if a.Traffic {
					slot.LastTraffic = now
				}
			} else {
				slot.Provisional = true
				slot.CandidateAt = now
			}
			st.Slots[w.ip] = slot
		} else {
			st.Rejected[w.ip] = now
			hasRejected = true
		}
	}

	// 6) allow set = 所有 slot（含 provisional，保证候选手握能通过 nft）。
	// IP limit 未启用时 production 调用方不消费 allowSet，跳过这张临时 map。
	if buildAllowSet {
		allowSet = make(map[string]bool, len(st.Slots))
		for ip := range st.Slots {
			allowSet[ip] = true
		}
	}

	// 7) Observed GC：无 slot、无拒绝、久未活跃的观察项清理。
	for ip, o := range st.Observed {
		if _, ok := st.Slots[ip]; ok {
			continue
		}
		if _, ok := st.Rejected[ip]; ok {
			continue
		}
		if now.Sub(lastActive(o.LastSeen, o.LastTraffic)) > idle {
			delete(st.Observed, ip)
		}
	}

	// 8) 硬容量上限：TTL 只保证「最终会清」，不保证峰值。伪造源 IP 的泛洪在
	// idle 窗口内可以堆积任意多条，因此这里再按「最久未活跃」淘汰到 7/8 水位，
	// 让内存占用有确定上界。淘汰绝不触碰持有 slot 的 IP——slot 才是在线与
	// allow set 的权威来源，Observed 只承担展示与 FirstSeen 排序。
	if len(st.Observed) > observedCap {
		pruneOldestObserved(st, observedCap-observedCap/8)
	}
	if len(st.Rejected) > observedCap {
		pruneOldestRejected(st, observedCap-observedCap/8)
	}

	return allowSet, hasRejected
}

// pruneOldestObserved 把 Observed 淘汰到 target 条，跳过持有 slot 的 IP。
func pruneOldestObserved(st *NodeIPState, target int) {
	type victim struct {
		ip   string
		seen time.Time
	}
	victims := make([]victim, 0, len(st.Observed))
	for ip, o := range st.Observed {
		if _, held := st.Slots[ip]; held {
			continue
		}
		victims = append(victims, victim{ip: ip, seen: lastActive(o.LastSeen, o.LastTraffic)})
	}
	sort.Slice(victims, func(i, j int) bool {
		if !victims[i].seen.Equal(victims[j].seen) {
			return victims[i].seen.Before(victims[j].seen)
		}
		return victims[i].ip < victims[j].ip
	})
	for i := 0; i < len(victims) && len(st.Observed) > target; i++ {
		delete(st.Observed, victims[i].ip)
	}
}

// pruneOldestRejected 把 Rejected 淘汰到 target 条（按拒绝时间，最早的先丢）。
func pruneOldestRejected(st *NodeIPState, target int) {
	type victim struct {
		ip string
		at time.Time
	}
	victims := make([]victim, 0, len(st.Rejected))
	for ip, at := range st.Rejected {
		victims = append(victims, victim{ip: ip, at: at})
	}
	sort.Slice(victims, func(i, j int) bool {
		if !victims[i].at.Equal(victims[j].at) {
			return victims[i].at.Before(victims[j].at)
		}
		return victims[i].ip < victims[j].ip
	})
	for i := 0; i < len(victims) && len(st.Rejected) > target; i++ {
		delete(st.Rejected, victims[i].ip)
	}
}

// oldestProvisional 返回最早授予的 provisional slot 的 IP（无则空串）。
// 用于「真实客户端抢占仅 SYN 候选占用的名额」，按 CandidateAt 最早、
// 同刻按 IP 升序，保证确定性。
func oldestProvisional(st *NodeIPState) string {
	best := ""
	var bestAt time.Time
	for ip, slot := range st.Slots {
		if !slot.Provisional {
			continue
		}
		if best == "" || slot.CandidateAt.Before(bestAt) ||
			(slot.CandidateAt.Equal(bestAt) && ip < best) {
			best, bestAt = ip, slot.CandidateAt
		}
	}
	return best
}

func (st *NodeIPState) touchObserved(ip string, a IPActivity, now time.Time) string {
	o, ok := st.Observed[ip]
	if !ok {
		// IP 字符串常来自 conntrack 的 unsafe.String 子串；持久 map key 若直接
		// 保存它，会把整张 conntrack 文件缓冲区保活到 IP idle GC。只在新 IP
		// 首次落入长期状态时克隆这几字节，避免每 tick 保留整份大文件。
		ip = cloneForPersist(ip)
		o = &ObservedIP{IP: ip, FirstSeen: now}
		st.Observed[ip] = o
	}
	o.LastSeen = now
	o.TCPSessions = a.TCPSessions
	o.UDPSessions = a.UDPSessions
	if a.Traffic {
		o.LastTraffic = now
	}
	return o.IP
}

// grantedCount 返回持有 slot 的 IP 数（含 provisional）。仅供测试引用；
// reconcile 改用 buildNodeSnapshots 的 snap.Granted（一次遍历同时生成）。
func (st *NodeIPState) grantedCount() int { return len(st.Slots) }

// activeGrantedCount 返回已建立（非 provisional）的 granted IP 数。
// 仅供测试引用；reconcile 改用 buildNodeSnapshots 的 snap.Granted。
func (st *NodeIPState) activeGrantedCount() int {
	n := 0
	for _, s := range st.Slots {
		if !s.Provisional {
			n++
		}
	}
	return n
}
