package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// Exactly one conditional operation per request. The panel owns sequencing;
// never replay a whole stale policy or rule supplied by the browser.
type bulkItem struct {
	Action string               `json:"action"`
	Node   *nodes.PublicNodeDTO `json:"node"`
	Rule   *forward.Rule        `json:"rule"`
	Host   string               `json:"host"`
	Port   *int                 `json:"port"`
	Mbps   *int                 `json:"mbps"`
	DNS    *string              `json:"dns"`
}

var errBulkConflict = errors.New("配置已变化，请重新打开核对")

func (s *Server) handleBulk(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) { s.sendJSON(w, r, code, map[string]string{"error": msg}) }
	if r.Method != "POST" {
		fail(405, "仅支持 POST")
		return
	}
	var b bulkItem
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	if decodeNodeBody(r, &b) != nil || (b.Node == nil) == (b.Rule == nil) {
		fail(400, "请求无效")
		return
	}
	timeout := 12 * time.Second
	if b.Node != nil {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	r = r.WithContext(ctx)
	result := "failure"
	var warning string
	if b.Node != nil && b.Action == "dns" {
		id := strconv.FormatInt(b.Node.ID, 10)
		if b.Node.ID <= 0 || b.DNS == nil || nodes.ValidateNodeDNS(*b.DNS) != nil {
			fail(400, "DNS 无效")
			return
		}
		defer func() { auditEvent(r, "node_edit", result, "node_id", id) }()
		cli, _, _ := s.newNodeCLI()
		_, warn, err := s.withNodeMutationBuild(ctx, cli, func() ([]string, error) {
			cur, e := s.publicNodeByID(id)
			if e != nil || cur.NodeDNS != b.Node.NodeDNS || cur.Port != b.Node.Port || cur.Protocol != b.Node.Protocol {
				return nil, errBulkConflict
			}
			return []string{"edit", id, "--node-dns=" + *b.DNS}, nil
		})
		if errors.Is(err, errBulkConflict) {
			fail(409, err.Error())
			return
		}
		if err != nil {
			s.respondNodeMutationError(w, r, err)
			return
		}
		warning = warn
	} else {
		lock, e := withNodeFileLock(ctx)
		if e != nil {
			fail(503, "配置正在修改")
			return
		}
		defer lock.Close()
		if s.policy != nil && s.policy.TransitionPending() {
			fail(409, "访问策略变更尚未完成")
			return
		}
		if n := b.Node; n != nil {
			id := strconv.FormatInt(n.ID, 10)
			if s.policy == nil {
				fail(503, "策略服务未就绪")
				return
			}
			if !s.requireNode(w, r, id) {
				return
			}
			current, e := s.publicNodeByID(id)
			if e != nil || current.Port != n.Port || current.Protocol != n.Protocol {
				fail(409, errBulkConflict.Error())
				return
			}
			cur, e := s.policy.GetConfig(ctx, id)
			if e != nil {
				s.failInternalNode(w, r, codePolicyLoad, id, e)
				return
			}
			switch b.Action {
			case "pause", "enable":
				if cur.Paused != n.Paused {
					fail(409, errBulkConflict.Error())
					return
				}
				cur.Paused = b.Action == "pause"
			case "rate":
				if b.Mbps == nil || *b.Mbps < 0 || *b.Mbps > maxRateLimitMbps {
					fail(400, "限速超出范围")
					return
				}
				if cur.RateLimitEnabled != n.RateLimitOn || cur.RateLimitEnabled && cur.RateLimitMbps != n.RateLimitMbps {
					fail(409, errBulkConflict.Error())
					return
				}
				cur.RateLimitEnabled = *b.Mbps > 0
				cur.RateLimitMbps = *b.Mbps
			default:
				fail(400, "操作无效")
				return
			}
			defer func() { auditEvent(r, "policy_change", result, "node_id", id) }()
			if e = s.policy.UpsertConfig(ctx, cur); e != nil {
				s.failInternalNode(w, r, codePolicySave, id, e)
				return
			}
			if e = s.policy.Reconcile(ctx); e != nil {
				result = "apply_failure"
				s.invalidateCache()
				s.failInternalMsg(w, r, codePolicyApply, id, "策略已保存但应用失败", e)
				return
			}
		} else {
			if s.forward == nil {
				fail(503, "转发未就绪")
				return
			}
			x := *b.Rule
			x.DNSStatus = ""
			x.ResolvedIP = ""
			view := s.forward.Snapshot()
			found := false
			for _, cur := range view.Rules {
				cur.DNSStatus = ""
				cur.ResolvedIP = ""
				if cur.ID == x.ID && reflect.DeepEqual(cur, x) {
					x = cur
					found = true
					break
				}
			}
			if !found || view.Syncing || x.PolicyInvalid && b.Action != "delete" {
				fail(409, "规则已变化、正在同步或策略异常，请重新核对")
				return
			}
			defer func() { auditEvent(r, "forward_change", result, "forward_id", x.ID) }()
			switch b.Action {
			case "delete":
				e = s.forward.Delete(ctx, x.ID)
			case "enable", "pause":
				e = s.forward.SetEnabled(ctx, x.ID, b.Action == "enable")
			case "target":
				x.TargetIP = b.Host
				if b.Port != nil {
					x.TargetPort = *b.Port
				}
				x.Policy = nil // Store.Update retains the raw policy column.
				_, e = s.forward.Update(ctx, x)
			default:
				fail(400, "操作无效")
				return
			}
			if e != nil {
				s.forwardError(w, r, e)
				return
			}
		}
	}
	result = "success"
	s.invalidateCache()
	s.sendJSON(w, r, 200, map[string]any{"ok": true, "warning": warning})
}
