package api

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

// handleEvents 提供 Server-Sent Events：单向实时推送节点在线 IP 状态。
// 鉴权复用现有 authorized（Bearer / HttpOnly Cookie），绝不接受 ?token=。
// 首次连接立即下发完整 snapshot；之后仅推送发生变化的节点。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.policy == nil {
		s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "policy 未初始化"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.sendJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "streaming 不支持"})
		return
	}

	s.securityHeaders(w.Header())
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// 覆盖 http.Server 的 WriteTimeout（60s，从请求开始计），避免 SSE 长连接被掐断。
	//
	// 这里刻意**不用** SetWriteDeadline(time.Time{}) 永久清除：那样对端假死的
	// 连接在写路径上永远不超时，hs.Shutdown 会一直等到 10s 宽限期耗尽，
	// 而 Shutdown 超时后 main 直接 os.Exit——可能正好切在节点变更两次
	// RenameAtomic 之间，留下 config 与 nodes.json 代际不一致的现场。
	// 改为每次写前推一个有限截止时间（见 writeSSE），死连接最多阻塞一个周期。
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	}

	// 先订阅，再取得首包。若先写首包、后 Subscribe，reconcile 可能在这段窗口
	// 发布更新，更新信号无人接收；更隐蔽的是首包后的去重基线可能已经读到
	// 新版本，客户端就会永久漏掉那次变化。
	notify, unsub := s.policy.Subscribe()
	defer unsub()

	// 首包与增量基线来自同一份不可变快照。订阅期间的新变化由 notify 补发。
	last, lastVer := s.ssePayloads()
	if !writeSSE(w, flusher, "snapshot", snapshotPayload(last)) {
		return
	}

	// 即使漏掉通知，也会在 5 秒内按版本检查一次。
	fallback := time.NewTicker(5 * time.Second)
	defer fallback.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !writeSSE(w, flusher, "ping", nil) {
				return
			}
			continue
		case <-notify:
		case <-fallback.C:
		}

		if s.policy.Version() == lastVer {
			continue
		}
		payloads, ver := s.ssePayloads()
		for id, payload := range payloads {
			if payload == "" || last[id] == payload {
				continue
			}
			if !writeSSE(w, flusher, "node", []byte(payload)) {
				return
			}
		}
		last, lastVer = payloads, ver
	}
}

// 首包按节点 ID 排序，复用已经编码的节点 JSON。
func snapshotPayload(payloads map[string]string) []byte {
	var small [128]string
	ids := small[:0]
	if len(payloads) > len(small) {
		ids = make([]string, 0, len(payloads))
	}
	size := 32
	for id, p := range payloads {
		if p != "" {
			ids = append(ids, id)
			size += len(p) + 1
		}
	}
	sort.Strings(ids)
	buf := make([]byte, 0, size)
	buf = append(buf, `{"nodes":[`...)
	for i, id := range ids {
		if i != 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, payloads[id]...)
	}
	return append(buf, `],"type":"snapshot"}`...)
}

// marshalSnap 序列化节点快照；失败返回空串（调用方跳过该节点）。
//
// 测试可替换 marshalSnapFn 统计调用次数（验证跨连接共享缓存生效）。
var marshalSnapFn = marshalSnap

func marshalSnap(ns policy.NodeIPSnapshot) string {
	b, err := json.Marshal(ns)
	if err != nil {
		return ""
	}
	return string(b)
}

// ssePayloads 返回当前策略版本对应的「nodeID → 序列化 payload」缓存。
//
// 为什么需要它：reconcile 每秒发布一次新快照并向所有 SSE 订阅者广播，旧实现里
// **每个连接**各自调用 IPStateSnapshot() 并对**每个节点**做一次完整 JSON
// marshal（哪怕内容没变，也要先序列化才能做去重比较）。序列化成本随
// 「节点数 × 在线 IP 数 × SSE 连接数」相乘增长——50 节点 × 5 个浏览器标签页
// 时，每秒要白做 4 份一模一样的全量 marshal。改为按 policy.Version() 缓存
// 一份：同一版本的所有连接共享同一份 payload，序列化只发生一次。
//
// 正确性依据：Version() 在每次 reconcile 发布新快照时单调自增（mu 保护），
// 版本不变则快照必然不变——缓存不可能返回过期内容。
func (s *Server) ssePayloads() (map[string]string, uint64) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	// 命中时只读版本，避免每个浏览器都复制节点和在线 IP。
	if s.sseCache != nil && s.sseVer == s.policy.Version() {
		return s.sseCache, s.sseVer
	}
	snap, ver := s.policy.IPStateSnapshotVersion()
	payloads := make(map[string]string, len(snap))
	for id, ns := range snap {
		payloads[id] = marshalSnapFn(ns)
	}
	s.sseVer = ver
	s.sseCache = payloads
	return payloads, ver
}

// writeSSE 写一条 SSE 事件并 flush。返回 false 表示写入失败（客户端已断开）。
// sseWriteTimeout 是单次 SSE 写的截止时间。心跳间隔 15s，取 30s：
// 正常客户端即使偶发卡顿也足够；假死连接最多拖 30s 就会被写错误终结，
// 不会把 hs.Shutdown 拖到宽限超时。
const sseWriteTimeout = 30 * time.Second

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event string, data []byte) bool {
	// 每次写前推进截止时间：连接只要活着并被正常消费，截止就永远够不着；
	// 对端假死（TCP 重传堆积）时最多 30s 报错退出，释放连接与 goroutine。
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	}
	if data == nil {
		// heartbeat：只写注释行
		if _, err := w.Write([]byte(": ping\n\n")); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if _, err := w.Write([]byte("event: " + event + "\ndata: ")); err != nil {
		return false
	}
	if _, err := w.Write(data); err != nil {
		return false
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		return false
	}
	flusher.Flush()
	return true
}
