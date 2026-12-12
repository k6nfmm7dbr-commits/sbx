package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

const (
	ruleServices     = "services"
	ruleProvinces    = "provinces"
	ruleCandidateTTL = 15 * time.Minute
)

var (
	errRuleDataConflict   = errors.New("规则数据或节点配置已变化，请重新检查")
	errRuleDataNoPrevious = errors.New("没有可安全回滚的上一版本")
)

type ruleDataRequest struct {
	Kind          string `json:"kind"`
	Action        string `json:"action"`
	ID            string `json:"id"`
	RollbackToken string `json:"rollback_token"`
}

type ruleDataChange struct {
	Name          string   `json:"name"`
	Added         uint64   `json:"added"`
	Removed       uint64   `json:"removed"`
	AddedSample   []string `json:"added_sample,omitempty"`
	RemovedSample []string `json:"removed_sample,omitempty"`
}

type ruleDataNode struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Guarded           bool     `json:"guarded"`
	Services          []string `json:"services,omitempty"`
	AddedAddresses    uint64   `json:"added_addresses,omitempty"`
	RemovedAddresses  uint64   `json:"removed_addresses,omitempty"`
	CoverageUncertain bool     `json:"coverage_uncertain,omitempty"`
}

type ruleDataOmissions struct {
	Name  string                       `json:"name"`
	Items []ruleset.ConversionOmission `json:"items"`
}

type ruleDataPreview struct {
	ID        string              `json:"id"`
	Revision  string              `json:"revision"`
	Restart   bool                `json:"restart"`
	CanApply  bool                `json:"can_apply"`
	Nodes     []ruleDataNode      `json:"nodes"`
	Skipped   []string            `json:"skipped"`
	Changes   []ruleDataChange    `json:"changes"`
	Omissions []ruleDataOmissions `json:"omissions,omitempty"`
}

type ruleDataView struct {
	Active        string           `json:"active"` // verified common file pin for services; active snapshot for provinces
	LastApplied   string           `json:"last_applied,omitempty"`
	Previous      string           `json:"previous"`
	RollbackToken string           `json:"rollback_token,omitempty"`
	Candidate     *ruleDataPreview `json:"candidate"`
}

type ruleDataCandidate struct {
	preview ruleDataPreview
	expires time.Time
	base    ruleDataStamp
	paths   ruleDataPaths
	files   []ruleDataReplacement
}

type ruleDataState struct {
	// Do not queue a fleet of expensive remote checks behind an authenticated request.
	// Lock order: ruleData.mu, mutationMu, shared node lock, policy writer lock.
	mu            sync.Mutex
	candidates    map[string]*ruleDataCandidate
	serviceClient *http.Client
	fetchProvince func(context.Context) (*geo.ProvinceSnapshot, error)
}

func (s *Server) handleRuleData(w http.ResponseWriter, r *http.Request) {
	var req ruleDataRequest
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	case http.MethodPost:
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF || !validRuleDataRequest(req) {
			s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "无效的规则数据请求", "error_code": "rule_data_bad_request"})
			return
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		s.sendJSON(w, r, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !s.ruleData.mu.TryLock() {
		s.sendJSON(w, r, http.StatusConflict, map[string]string{"error": "正在处理另一项规则数据操作，请稍后重试", "error_code": "rule_data_busy"})
		return
	}
	defer s.ruleData.mu.Unlock()
	if s.ruleData.candidates == nil {
		s.ruleData.candidates = make(map[string]*ruleDataCandidate)
	}
	for kind, c := range s.ruleData.candidates {
		if !time.Now().Before(c.expires) {
			delete(s.ruleData.candidates, kind)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	views, err := s.runRuleData(ctx, req)
	if req.Action != "" {
		result := "success"
		if errors.Is(err, policy.ErrFinalizationPending) {
			result = "finalization_pending"
		} else if err != nil {
			result = "failure"
		}
		auditEvent(r, "rule_data_"+req.Action, result, "kind", req.Kind)
	}
	if err == nil {
		s.sendJSON(w, r, http.StatusOK, views)
		return
	}
	status, code, message := http.StatusServiceUnavailable, "rule_data_unavailable", "规则数据状态未确认；请刷新，若仍失败请联系管理员"
	switch {
	case errors.Is(err, errRuleDataConflict):
		status, code, message = http.StatusConflict, "rule_data_conflict", errRuleDataConflict.Error()
	case errors.Is(err, errRuleDataNoPrevious):
		status, code, message = http.StatusConflict, "rule_data_no_previous", errRuleDataNoPrevious.Error()
	case errors.Is(err, policy.ErrFinalizationPending):
		code, message = "rule_data_finalization_pending", policy.ErrFinalizationPending.Error()
		slog.Error("rule data applied with incomplete finalization", "request_id", requestID(r), "action", req.Action, "kind", req.Kind, "err", err)
	case errors.Is(err, policy.ErrTransitionPending):
		status, code, message = http.StatusConflict, "rule_data_transition_pending", "存在未完成的访问控制事务，请先由管理员恢复"
	default:
		slog.Error("rule data operation failed", "request_id", requestID(r), "action", req.Action, "kind", req.Kind, "err", err)
	}
	s.sendJSON(w, r, status, map[string]string{"error": message, "error_code": code, "request_id": requestID(r)})
}

func validRuleDataRequest(r ruleDataRequest) bool {
	if r.Kind != ruleServices && r.Kind != ruleProvinces {
		return false
	}
	switch r.Action {
	case "check":
		return r.ID == "" && r.RollbackToken == ""
	case "rollback", "revert":
		if r.ID != "" || len(r.RollbackToken) != 64 || strings.ToLower(r.RollbackToken) != r.RollbackToken {
			return false
		}
		_, err := hex.DecodeString(r.RollbackToken)
		return err == nil
	case "apply":
		return len(r.ID) == 36 && r.RollbackToken == ""
	default:
		return false
	}
}

func (s *Server) withRuleDataLock(ctx context.Context, run func() error) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	lock, err := withNodeFileLock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.policy != nil && s.policy.TransitionPending() {
		return policy.ErrTransitionPending
	}
	return run()
}
