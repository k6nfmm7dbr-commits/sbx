package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

// 策略 API 路由（仅 Web 面板管理）：GET/PUT policy、GET active-ips、GET ip-state。
func (s *Server) handlePolicyAPI(w http.ResponseWriter, r *http.Request, idStr string, sub string) {
	if s.policy == nil {
		s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "policy 未初始化"})
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid node id"})
		return
	}
	nodeID := strconv.FormatInt(id, 10)

	switch {
	case sub == "policy" && r.Method == http.MethodGet:
		s.getPolicy(w, r, nodeID)
	case sub == "policy" && r.Method == http.MethodPut:
		s.putPolicy(w, r, nodeID)
	case sub == "active-ips" && r.Method == http.MethodGet:
		s.activeIPs(w, r, nodeID)
	case sub == "ip-state" && r.Method == http.MethodGet:
		s.ipState(w, r, nodeID)
	default:
		s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// requireNode 校验节点 id 是否真实存在，并把「文件不可用」与「节点不存在」
// 区分开。返回 false 时已写好响应，调用方直接 return。
//
// 为什么必须区分：旧实现用宽松 LoadPanelNodes，nodes.json 损坏/不可读时得到
// 空列表 → 所有策略端点一律 404 "not found"，用户看到的是「节点没了」，
// 而真实情况是「配置文件坏了，策略仍按上一轮生效」。误导性极强。
func (s *Server) requireNode(w http.ResponseWriter, r *http.Request, nodeID string) bool {
	list, err := nodes.LoadPanelNodesStrict(s.cfg.NodesFile)
	if err != nil {
		s.failUnavailable(w, r, codeNodesFileUnavailable, "",
			"节点配置文件不可用，策略维持上一轮状态", err)
		return false
	}
	for _, n := range list {
		if nodes.IDString(n) == nodeID {
			return true
		}
	}
	s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
	return false
}

func (s *Server) getPolicy(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !s.requireNode(w, r, nodeID) {
		return
	}
	states, _ := s.policy.Snapshot()
	st, ok := states[nodeID]
	if !ok {
		// 尚未 reconcile 或无策略记录：返回默认「全不限」。
		st = policyStateDefault()
	}
	s.sendJSON(w, r, http.StatusOK, st)
}

// putPolicyRequest 是 PUT /api/nodes/:id/policy 的请求体。
type putPolicyRequest struct {
	Paused           *bool `json:"paused"` // pointer: 旧客户端未传时保留当前暂停状态
	IPLimitEnabled   bool  `json:"ip_limit_enabled"`
	IPLimitMax       int   `json:"ip_limit_max"`
	RateLimitEnabled bool  `json:"rate_limit_enabled"`
	RateLimitMbps    int   `json:"rate_limit_mbps"`
}

// maxRateLimitMbps 是单节点限速上限（Mbps）。设一个宽松但有限的上界，
// 防止误填天文数字导致 nft 计算的 bytes/second 溢出或无意义。
const maxRateLimitMbps = 100000 // 100 Gbps

// maxIPLimitCount 是单节点「最大同时在线 IP」上界。在线 IP 是 nft set 的
// 成员数，产品语境下不可能超过一个 /16；上界同样挡住误填的天文数字。
const maxIPLimitCount = 65535

// maxPolicyBody 限制策略请求体大小（实际请求只有 4 个字段，1 MiB 已极宽裕）。
const maxPolicyBody = 1 << 20

func (s *Server) putPolicy(w http.ResponseWriter, r *http.Request, nodeID string) {
	var req putPolicyRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxPolicyBody+1))
	if err := dec.Decode(&req); err != nil {
		s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	// 单个 JSON 值之后只允许 EOF：拒绝尾随数据与超限 body（不得截断后继续）。
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	// 参数校验：启用 IP limit 时 max 必须在 1..maxIPLimitCount；限速需在合理上限内。
	// max 给上界：它会被换算进 nft 规则与在线 IP 集合，无限上界的输入
	// 等于没有约束（此前与 rate_limit_mbps 的口径不一致）。
	if req.IPLimitEnabled && (req.IPLimitMax < 1 || req.IPLimitMax > maxIPLimitCount) {
		s.sendJSON(w, r, http.StatusBadRequest,
			map[string]string{"error": fmt.Sprintf("ip_limit_max 必须在 1 ~ %d 之间", maxIPLimitCount)})
		return
	}
	if req.RateLimitEnabled && (req.RateLimitMbps < 1 || req.RateLimitMbps > maxRateLimitMbps) {
		s.sendJSON(w, r, http.StatusBadRequest,
			map[string]string{"error": "rate_limit_mbps 必须在 1 ~ 100000 之间"})
		return
	}

	lock, err := withNodeFileLock(r.Context())
	if err != nil {
		s.failInternalNode(w, r, codePolicySave, nodeID, err)
		return
	}
	defer lock.Close()
	if s.policy.TransitionPending() {
		s.sendJSON(w, r, http.StatusConflict, map[string]string{"error": policy.ErrTransitionPending.Error()})
		return
	}
	if !s.requireNode(w, r, nodeID) {
		return
	}

	cur, err := s.policy.GetConfig(r.Context(), nodeID)
	if err != nil {
		s.failInternalNode(w, r, codePolicyLoad, nodeID, err)
		return
	}
	if req.Paused != nil {
		cur.Paused = *req.Paused
	}
	cur.IPLimitEnabled = req.IPLimitEnabled
	cur.IPLimitMax = req.IPLimitMax
	cur.RateLimitEnabled = req.RateLimitEnabled
	cur.RateLimitMbps = req.RateLimitMbps

	if err := s.policy.UpsertConfig(r.Context(), cur); err != nil {
		auditEvent(r, "policy_change", "failure", "node_id", nodeID)
		s.failInternalNode(w, r, codePolicySave, nodeID, err)
		return
	}
	// 立即 reconcile：让 nft enforcement 生效并刷新缓存。
	if err := s.policy.Reconcile(r.Context()); err != nil {
		auditEvent(r, "policy_change", "apply_failure", "node_id", nodeID,
			"paused", cur.Paused, "ip_limit_enabled", cur.IPLimitEnabled,
			"ip_limit_max", cur.IPLimitMax, "rate_limit_enabled", cur.RateLimitEnabled,
			"rate_limit_mbps", cur.RateLimitMbps)
		s.failInternalMsg(w, r, codePolicyApply, nodeID,
			"策略已保存但应用失败", err)
		return
	}
	auditEvent(r, "policy_change", "success", "node_id", nodeID,
		"paused", cur.Paused, "ip_limit_enabled", cur.IPLimitEnabled,
		"ip_limit_max", cur.IPLimitMax, "rate_limit_enabled", cur.RateLimitEnabled,
		"rate_limit_mbps", cur.RateLimitMbps)
	s.invalidateCache()
	states, _ := s.policy.Snapshot()
	s.sendJSON(w, r, http.StatusOK, states[nodeID])
}

func (s *Server) activeIPs(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !s.requireNode(w, r, nodeID) {
		return
	}
	ips := s.policy.ActiveIPs(nodeID)
	if ips == nil {
		ips = []string{}
	}
	s.sendJSON(w, r, http.StatusOK, map[string]any{"ips": ips})
}

func (s *Server) ipState(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !s.requireNode(w, r, nodeID) {
		return
	}
	s.sendJSON(w, r, http.StatusOK, s.policy.NodeIPSnapshot(nodeID))
}

func policyStateDefault() policy.State {
	return policy.State{
		Paused:        false,
		IPLimitOn:     false,
		IPLimitMax:    0,
		ActiveIPs:     0,
		IPLimitState:  "unlimited",
		RateLimitOn:   false,
		RateLimitMbps: 0,
	}
}
