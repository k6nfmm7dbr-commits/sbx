package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

// accessResponse distinguishes desired configuration from verified firewall state.
// Service routing is never advertised as independently verified from a config file.
type accessResponse struct {
	Revision string              `json:"revision"`
	Access   nodes.AccessConfig  `json:"access"`
	Node     nodes.PublicNodeDTO `json:"node"`
	Status   map[string]string   `json:"status"`
	Warnings []string            `json:"warnings"`
	Warning  string              `json:"warning,omitempty"`
}

var errAccessConflict = errors.New("访问配置已被其他操作更新，请重新打开核对；草稿未覆盖服务器配置")

// Hash only non-secret policy fields, preserving missing versus null. Include
// the node port so a concurrent endpoint move also invalidates an old editor.
func accessRevision(n nodes.Node) string {
	fields := map[string]any{"id": n["id"], "port": n["port"]}
	for _, key := range []string{nodes.AllowKey, nodes.DenyKey, nodes.ProvincesKey, "access_options"} {
		if v, ok := n[key]; ok {
			fields[key] = v
		}
	}
	b, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (s *Server) checkAccessRevision(id, expected string) error {
	list, err := nodes.LoadToolNodesRepair(s.cfg.NodesFile)
	if err != nil {
		return err
	}
	for _, n := range list {
		if nodes.IDString(n) == id {
			if accessRevision(n) != expected {
				return errAccessConflict
			}
			return nil
		}
	}
	return fmt.Errorf("节点不存在")
}

func (s *Server) accessView(n nodes.Node, warning string) accessResponse {
	a := nodes.AccessOf(n)
	status := map[string]string{"services": "unrestricted", "sources": "unrestricted"}
	if a.Services.Mode != nodes.AccessModeAll {
		status["services"] = "configured"
	}
	warnings := append([]string{}, a.Issues...)
	if a.Services.Mode == nodes.AccessModeDenylist {
		if err := nodes.ValidateDenyRules(s.ruleSetDir(), a.Services.Selected); err != nil {
			status["services"] = "unavailable"
			warnings = append(warnings, "禁止名单规则不可用："+err.Error()+"。修复规则后请重新保存以应用。")
		} else if data, err := os.ReadFile(s.nodeStore().SBConf); err == nil {
			if cfg, err := decodeServiceConfig(data); err == nil && denyRouteIsFallback(cfg, nodes.IDString(n)) {
				status["services"] = "unavailable"
				warnings = append(warnings, "禁止名单缓存已就绪，但配置仍拒绝此节点的所有流量。请重新保存以应用。")
			}
		}
	}
	if len(a.Issues) > 0 {
		status["services"] = "unavailable"
	}
	if a.Sources.Mode == "allowlist" {
		status["sources"] = "pending"
		if s.policy != nil {
			status["sources"] = s.policy.ProvinceStatus(nodes.IDString(n), a.Sources.Provinces)
			if status["sources"] == "unreadable" {
				status["sources"] = "error" // compatibility with the panel's status labels
				status["sources_verification"] = "unreadable"
				warnings = append(warnings, "无法读回内核来源策略，当前不能确认已生效。")
			}
		}
		warnings = append(warnings, "来源地区只按服务器收到的 IPv4 源地址判断；IPv6、未知地区和未选地区均拒绝。VPN、NAT 或转发可能改变可见来源，IP 归属不是身份认证。")
	}
	if s.policy != nil && s.policy.TransitionPending() {
		status["sources"] = "error"
		status["services"] = "unavailable"
		warnings = append(warnings, "检测到未完成的节点访问控制变更；相关端口保持安全隔离。请管理员保留事务日志和选定备份，按文档执行 recover-access；不要手工删除隔离规则。")
	}
	if warning != "" {
		warnings = append(warnings, warning)
	}
	return accessResponse{Revision: accessRevision(n), Access: a, Node: nodes.PublicNodes([]nodes.Node{n})[0], Status: status, Warnings: warnings, Warning: warning}
}

func (s *Server) handleAccessOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.sendText(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cached := ruleset.CachedSet(s.ruleSetDir())
	groups := make([]rulesetGroupDTO, 0)
	for _, g := range ruleset.Catalog() {
		items := make([]rulesetItemDTO, 0, len(g.Items))
		for _, it := range g.Items {
			items = append(items, rulesetItemDTO{Name: it.Name, Label: it.Label, Cached: cached[it.Name]})
		}
		groups = append(groups, rulesetGroupDTO{Name: g.Name, Items: items})
	}
	regions := []struct {
		Name  string
		Names []string
	}{
		{"华北", []string{"北京", "天津", "河北", "山西", "内蒙古"}},
		{"东北", []string{"辽宁", "吉林", "黑龙江"}},
		{"华东", []string{"上海", "江苏", "浙江", "安徽", "福建", "江西", "山东"}},
		{"华中", []string{"河南", "湖北", "湖南"}},
		{"华南", []string{"广东", "广西", "海南"}},
		{"西南", []string{"重庆", "四川", "贵州", "云南", "西藏"}},
		{"西北", []string{"陕西", "甘肃", "青海", "宁夏", "新疆"}},
		{"港澳台", []string{"香港", "澳门", "台湾"}},
	}
	pg := make([]map[string]any, 0, len(regions))
	for _, g := range regions {
		items := make([]map[string]string, 0, len(g.Names))
		for _, n := range g.Names {
			items = append(items, map[string]string{"name": n, "label": n})
		}
		pg = append(pg, map[string]any{"name": g.Name, "items": items})
	}
	presets := []map[string]any{}
	for _, p := range []struct {
		Name, Label string
		Selected    []string
	}{
		{"ai", "AI 工具", []string{"AI"}},
		{"office", "办公协作", []string{"Microsoft", "Google", "GitHub", "Notion"}},
		{"media", "影音娱乐", []string{"YouTube", "Netflix", "Spotify"}},
	} {
		selected := []string{}
		for _, n := range p.Selected {
			if ruleset.Known(n) {
				selected = append(selected, n)
			}
		}
		presets = append(presets, map[string]any{"name": p.Name, "label": p.Label, "selected": selected})
	}
	sources := map[string]any{"groups": pg, "ipv4_only": true, "data": geo.Metadata()}
	if s.policy != nil {
		snapshot, err := s.policy.ProvinceSnapshot()
		if err != nil {
			delete(sources, "data")
			sources["data_error"] = "活动省份数据不可用，已配置来源限制的节点将保持隔离。"
		} else {
			sources["data"] = snapshot.Metadata()
		}
	}
	s.sendJSON(w, r, http.StatusOK, map[string]any{"services": map[string]any{"groups": groups, "presets": presets}, "sources": sources})
}

func (s *Server) nodeAccess(w http.ResponseWriter, r *http.Request, rawID string) {
	id, err := parsePositiveNodeID(rawID)
	if err != nil {
		s.sendText(w, r, http.StatusBadRequest, "invalid node id")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPut {
		s.sendText(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.Method != http.MethodPut {
		list, e := nodes.LoadPanelNodesRepair(s.cfg.NodesFile)
		if e != nil {
			s.failUnavailable(w, r, codeNodesFileUnavailable, id, "节点配置不可用", e)
			return
		}
		for _, n := range list {
			if nodes.IDString(n) == id {
				s.sendJSON(w, r, http.StatusOK, s.accessView(n, ""))
				return
			}
		}
		s.sendText(w, r, http.StatusNotFound, "not found")
		return
	}
	var requested nodes.AccessConfig
	if err = decodeNodeBody(r, &requested); err != nil {
		s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid access policy JSON"})
		return
	}
	normalized, err := nodes.NormalizeAccess(requested)
	if err != nil {
		s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	expected := strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), "\"")
	if expected == "" {
		s.sendJSON(w, r, http.StatusPreconditionRequired, map[string]string{"error": "请先读取访问配置并用 If-Match 提交 revision", "error_code": "access_revision_required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	n, warning, err := s.updateNodeAccess(ctx, id, normalized, expected)
	if errors.Is(err, errAccessConflict) {
		s.sendJSON(w, r, http.StatusConflict, map[string]string{"error": errAccessConflict.Error(), "error_code": "access_conflict"})
		return
	}
	if errors.Is(err, policy.ErrFinalizationPending) {
		s.invalidateCache()
		auditEvent(r, "node_access_change", "finalization_pending", "node_id", id)
		s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": policy.ErrFinalizationPending.Error(), "error_code": "access_finalization_pending"})
		return
	}
	if err != nil {
		auditEvent(r, "node_access_change", "failure", "node_id", id)
		s.respondNodeMutationError(w, r, err)
		return
	}
	auditEvent(r, "node_access_change", "success", "node_id", id)
	s.invalidateCache()
	s.sendJSON(w, r, http.StatusOK, s.accessView(n, warning))
}

func (s *Server) updateNodeAccess(ctx context.Context, id string, desired nodes.AccessConfig, expected string) (nodes.Node, string, error) {
	// Read/compare under the same node lock used by CLI and general node mutations.
	// Sources-only edits are one atomic nodes.json write + nft reconcile: no restart.
	s.mutationMu.Lock()
	lock, err := withNodeFileLock(ctx)
	if err != nil {
		s.mutationMu.Unlock()
		return nil, "", err
	}
	unlock := func() { _ = lock.Close(); s.mutationMu.Unlock() }
	if s.policy != nil && s.policy.TransitionPending() {
		unlock()
		return nil, "", policy.ErrTransitionPending
	}
	list, err := nodes.LoadToolNodesRepair(s.cfg.NodesFile)
	if err != nil {
		unlock()
		return nil, "", err
	}
	var target nodes.Node
	for _, n := range list {
		if nodes.IDString(n) == id {
			target = n
			break
		}
	}
	if target == nil {
		unlock()
		return nil, "", fmt.Errorf("节点不存在")
	}
	if accessRevision(target) != expected {
		unlock()
		return nil, "", errAccessConflict
	}
	before := nodes.AccessOf(target)
	verifySources := func() error {
		if desired.Sources.Mode != "allowlist" || reflect.DeepEqual(before.Sources, desired.Sources) {
			return nil
		}
		if s.policy == nil {
			return fmt.Errorf("来源限制服务未就绪，原配置未改动")
		}
		if _, err := s.policy.ProvinceSnapshot(); err != nil {
			return fmt.Errorf("省份数据未通过完整性检查，原配置未改动: %w", err)
		}
		return nil
	}
	// Repairing malformed legacy data must rebuild routing even when the visible
	// selected strings happen to match; fail-closed effective rules may differ.
	if reflect.DeepEqual(before.Services, desired.Services) && len(before.Issues) == 0 {
		var liveConfig []byte
		var repairRoute bool
		confPath := s.nodeStore().SBConf
		if desired.Services.Mode == nodes.AccessModeDenylist && nodes.ValidateDenyRules(s.ruleSetDir(), desired.Services.Selected) == nil {
			liveConfig, err = os.ReadFile(confPath)
			if err == nil {
				var cfg map[string]any
				cfg, err = decodeServiceConfig(liveConfig)
				if err == nil {
					repairRoute = denyRouteIsFallback(cfg, id)
				}
			}
			if err != nil {
				unlock()
				return nil, "", err
			}
		}
		sameSources := reflect.DeepEqual(before.Sources, desired.Sources)
		if sameSources && !repairRoute {
			unlock()
			return target, "", nil
		}
		if s.policy == nil {
			unlock()
			return nil, "", fmt.Errorf("来源限制服务未就绪，原配置未改动")
		}
		if err := verifySources(); err != nil {
			unlock()
			return nil, "", err
		}
		// Clone before mutation: guard calculation must see the old restriction,
		// not two slice aliases pointing to the same already-updated Node map.
		next := append([]nodes.Node(nil), list...)
		updated := make(nodes.Node, len(target))
		for k, v := range target {
			updated[k] = v
		}
		if !sameSources {
			nodes.SetAccess(updated, desired)
		}
		for i, n := range next {
			if nodes.IDString(n) == id {
				next[i] = updated
			}
		}
		var data []byte
		var e error
		if sameSources {
			data, e = os.ReadFile(s.cfg.NodesFile)
		} else {
			data, e = json.Marshal(next)
		}
		if e == nil && repairRoute {
			if s.nodeRestart == nil {
				e = errors.New("节点重启接口未就绪，原配置未改动")
			} else {
				e = s.policy.ApplyDataFilesWithConfig(ctx, confPath, data, nil, func(ctx context.Context) ([]byte, error) {
					return buildCheckedServiceConfig(ctx, confPath, s.ruleSetDir(), liveConfig, next, true)
				}, s.nodeRestart)
			}
		} else if e == nil {
			e = s.policy.ApplyNodeFiles(ctx, confPath, data, nil, nil)
		}
		if e != nil {
			unlock()
			return nil, "", e
		}

		unlock()
		return updated, "", nil
	}
	unlock()
	// Re-read and apply inside the normal mutation transaction; never save a stale
	// snapshot from above. The explicit --access flag touches only this policy.
	encoded, _ := json.Marshal(desired)
	cli, _, _ := s.newNodeCLI()
	_, warning, err := s.withNodeMutationBuild(ctx, cli, func() ([]string, error) {
		// Recheck in the final file-transaction lock: a concurrent editor may
		// have changed services while the fast-path lock above was released.
		if err := s.checkAccessRevision(id, expected); err != nil {
			return nil, err
		}
		if err := verifySources(); err != nil {
			return nil, err
		}
		return []string{"edit", id, "--access=" + string(encoded)}, nil
	})
	if err != nil {
		return nil, "", err
	}
	current, err := nodes.LoadPanelNodesRepair(s.cfg.NodesFile)
	if err != nil {
		return nil, "", err
	}
	for _, n := range current {
		if nodes.IDString(n) == id {
			return n, warning, nil
		}
	}
	return nil, "", fmt.Errorf("更新后节点不可用")
}

func accessCLIFlag(a nodes.AccessConfig) (string, error) {
	n, err := nodes.NormalizeAccess(a)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(n)
	return "--access=" + strings.TrimSpace(string(b)), err
}
