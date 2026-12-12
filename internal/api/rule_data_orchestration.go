package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/ruleset"
)

func (s *Server) runRuleData(ctx context.Context, req ruleDataRequest) (map[string]ruleDataView, error) {
	var out map[string]ruleDataView
	if req.Action == "check" {
		delete(s.ruleData.candidates, req.Kind)
		if err := s.checkRuleData(ctx, req.Kind); err != nil {
			return nil, err
		}
	}
	err := s.withRuleDataLock(ctx, func() error {
		p, err := s.ruleDataPaths()
		if err != nil {
			return err
		}
		load := func() (map[string]ruleDataView, error) {
			views := make(map[string]ruleDataView, 2)
			n, conf, list, pairErr := p.pair()
			for _, kind := range []string{ruleServices, ruleProvinces} {
				if kind == ruleProvinces && s.policy != nil {
					if _, err := s.ruleDataProvinceAgreement(p); err != nil {
						return nil, err
					}
				}
				v, _, stamp, err := p.view(kind)
				if err != nil {
					return nil, err
				}
				if kind == ruleServices && pairErr == nil {
					v.Active = ruleset.VerifiedSelectionCommit(p.services, selectedRuleServices(list))
				}
				if c := s.ruleData.candidates[kind]; c != nil {
					if pairErr == nil && c.paths == p && c.base == (ruleDataStamp{ruleDigest(n), ruleDigest(conf), stamp}) {
						if p.checkFiles(kind, c.files) == nil {
							v.Candidate = &c.preview
						}
					}
					if v.Candidate == nil {
						delete(s.ruleData.candidates, kind)
					}
				}
				views[kind] = v
			}
			return views, nil
		}
		if req.Action == "apply" || req.Action == "rollback" || req.Action == "revert" {
			// Preflight both views: never commit and then discover a known unreadable response.
			if _, err = load(); err != nil {
				return err
			}
			if err = s.mutateRuleData(ctx, p, req); err != nil {
				return err
			}
		}
		out, err = load()
		return err
	})
	return out, err
}

func (s *Server) checkRuleData(ctx context.Context, kind string) error {
	var p ruleDataPaths
	var stamp ruleDataStamp
	var active *geo.ProvinceSnapshot
	var list []nodes.Node
	var provinceBase, expectationBase ruleDataDigest
	err := s.withRuleDataLock(ctx, func() error {
		var err error
		if p, err = s.ruleDataPaths(); err != nil {
			return err
		}
		n, conf, ls, err := p.pair()
		if err != nil {
			return err
		}
		list = ls
		_, _, a, err := p.view(kind)
		if err != nil {
			return err
		}
		stamp = ruleDataStamp{ruleDigest(n), ruleDigest(conf), a}
		if kind == ruleProvinces {
			active, err = s.ruleDataProvinceAgreement(p)
			if err != nil {
				return err
			}
			old, err := readRuleDataFile(filepath.Join(p.app, provinceRuleFile), maxRuleGeneration)
			if err != nil {
				return err
			}
			provinceBase = ruleDigest(old)
			expectation, err := readRuleDataFile(filepath.Join(p.app, provinceExpectationFile), maxRuleGeneration)
			if err != nil {
				return err
			}
			expectationBase = ruleDigest(expectation)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var stage *ruleset.Candidate
	var next *geo.ProvinceSnapshot
	// No node/policy lock is held while waiting on upstream. A check can only
	// publish a candidate after revalidating the inputs under the same locks.
	if kind == ruleServices {
		names := selectedRuleServices(list)
		if len(names) == 0 {
			return nil
		}
		root, err := os.MkdirTemp("", "sbx-rule-check-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(root)
		stage, err = ruleset.CheckCandidate(ctx, p.services, root, names, ruleset.CheckOptions{Client: s.ruleData.serviceClient})
		if err != nil {
			return err
		}
	} else {
		fetch := s.ruleData.fetchProvince
		if fetch == nil {
			fetch = geo.FetchProvinceCandidate
		}
		next, err = fetch(ctx)
		if err != nil {
			return err
		}
	}
	return s.withRuleDataLock(ctx, func() error {
		now, err := s.ruleDataPaths()
		if err != nil {
			return err
		}
		n, conf, _, err := now.pair()
		if err != nil {
			return err
		}
		_, _, a, err := now.view(kind)
		if err != nil {
			return err
		}
		if p != now || stamp != (ruleDataStamp{ruleDigest(n), ruleDigest(conf), a}) {
			return errRuleDataConflict
		}
		c := &ruleDataCandidate{base: stamp, paths: p}
		if kind == ruleServices {
			if err = prepareServiceRuleData(p, stage, c); err != nil {
				return err
			}
		} else {
			if _, err = s.ruleDataProvinceAgreement(p); err != nil {
				return err
			}
			if err = prepareProvinceRuleData(active, next, provinceBase, expectationBase, c); err != nil {
				return err
			}
		}
		if err = p.checkFiles(kind, c.files); err != nil {
			return err
		}
		if len(c.files) == 0 && len(c.preview.Skipped) == 0 && len(c.preview.Omissions) == 0 {
			return nil
		}
		c.preview.CanApply = len(c.files) != 0
		c.preview.Restart = ruleDataNeedsRestart(kind, c.files)
		c.preview.Nodes = ruleDataImpact(kind, list, c.files, active, next)
		if c.preview.ID, err = randomUUID(); err != nil {
			return err
		}
		c.expires = time.Now().Add(ruleCandidateTTL)
		s.ruleData.candidates[kind] = c
		return nil
	})
}

func selectedRuleServices(list []nodes.Node) []string {
	set := map[string]bool{}
	for _, n := range list {
		for _, name := range nodes.RuleServicesOf(n) {
			set[name] = true
		}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func prepareServiceRuleData(p ruleDataPaths, stage *ruleset.Candidate, c *ruleDataCandidate) error {
	c.preview.Revision = stage.Commit
	changes, err := stage.Changes(p.services)
	if err != nil {
		return fmt.Errorf("%w: %v", errRuleDataConflict, err)
	}
	var total int
	targets := make(map[string]bool, len(changes))
	for _, f := range changes {
		targets[filepath.Base(f.Target)] = true
	}
	for _, f := range changes {
		name := filepath.Base(f.Target)
		path, err := p.target(ruleServices, name)
		if err != nil {
			return err
		}
		old, err := readRuleDataFile(path, maxRuleGeneration-total)
		if err != nil {
			return err
		}
		total += len(old)
		newData, err := readRuleDataFile(f.Source, maxRuleGeneration-total)
		if err != nil {
			return err
		}
		if len(newData) == 0 {
			return errRuleDataConflict
		}
		total += len(newData)
		c.files = append(c.files, ruleDataReplacement{name: name, before: ruleDigest(old), data: newData})
		// A provenance-only update still depends on the corresponding rule bytes.
		if service, ok := strings.CutSuffix(name, ".sbx-upstream"); ok && !targets[service+".json"] {
			rule := service + ".json"
			path, err := p.target(ruleServices, rule)
			if err != nil {
				return err
			}
			b, err := readRuleDataFile(path, maxRuleGeneration-total)
			if err != nil {
				return err
			}
			if b == nil {
				return errRuleDataConflict
			}
			total += len(b)
			c.files = append(c.files, ruleDataReplacement{name: rule, before: ruleDigest(b), verifyOnly: true})
		}
	}
	for _, d := range stage.Services {
		if d.Status == "manual" {
			c.preview.Skipped = append(c.preview.Skipped, d.Name)
			continue
		}
		if len(d.Omissions) != 0 {
			c.preview.Omissions = append(c.preview.Omissions, ruleDataOmissions{Name: d.Name, Items: d.Omissions})
		}
		if d.Added.Count+d.Removed.Count == 0 {
			continue
		}
		d1 := ruleDataChange{Name: d.Name, Added: uint64(d.Added.Count), Removed: uint64(d.Removed.Count)}
		for _, v := range d.Added.Samples {
			d1.AddedSample = append(d1.AddedSample, v.Kind+": "+v.Value)
		}
		for _, v := range d.Removed.Samples {
			d1.RemovedSample = append(d1.RemovedSample, v.Kind+": "+v.Value)
		}
		c.preview.Changes = append(c.preview.Changes, d1)
	}
	return nil
}

func prepareProvinceRuleData(active, next *geo.ProvinceSnapshot, before, expectationBefore ruleDataDigest, c *ruleDataCandidate) error {
	diffs, err := geo.DiffProvinceSnapshots(active, next)
	if err != nil {
		return err
	}
	if active.Metadata() == next.Metadata() {
		return nil
	}
	c.preview.Revision = next.Metadata().SourceCommit
	var b bytes.Buffer
	if _, err = next.WriteTo(&b); err != nil {
		return err
	}
	marker, err := policy.EncodeProvinceExpectation(next)
	if err != nil {
		return err
	}
	c.files = []ruleDataReplacement{
		{name: provinceRuleFile, before: before, data: b.Bytes()},
		{name: provinceExpectationFile, before: expectationBefore, data: marker},
	}
	samples := 100
	take := func(r []geo.IPv4Range) []string {
		var out []string
		for _, v := range r[:min(len(r), 5, samples)] {
			out = append(out, v.Start.String()+"–"+v.End.String())
			samples--
		}
		return out
	}
	for _, d := range diffs {
		if d.AddedAddresses+d.RemovedAddresses != 0 {
			c.preview.Changes = append(c.preview.Changes, ruleDataChange{d.Province, d.AddedAddresses, d.RemovedAddresses, take(d.Added), take(d.Removed)})
		}
	}
	return nil
}

func ruleDataNeedsRestart(kind string, files []ruleDataReplacement) bool {
	if kind == ruleServices {
		for _, f := range files {
			if !f.verifyOnly && strings.HasSuffix(f.name, ".json") {
				return true
			}
		}
	}
	return false
}

func ruleDataImpact(kind string, list []nodes.Node, files []ruleDataReplacement, active, next *geo.ProvinceSnapshot) []ruleDataNode {
	if len(files) == 0 {
		return nil
	}
	changedServices := map[string]bool{}
	for _, f := range files {
		if name, ok := strings.CutSuffix(f.name, ".json"); ok && !f.verifyOnly {
			changedServices[name] = true
		}
	}
	// The transaction guards every managed port even if a node's own rules do
	// not change. Also report the direct policy delta separately for each node.
	type coverage struct {
		added, removed uint64
		uncertain      bool
	}
	coverageBySelection := map[string]coverage{}
	out := make([]ruleDataNode, 0, len(list))
	for _, n := range list {
		name, _ := n["name"].(string)
		item := ruleDataNode{ID: nodes.IDString(n), Name: name, Guarded: true}
		if kind == ruleServices {
			for _, service := range nodes.RuleServicesOf(n) {
				if changedServices[service] {
					item.Services = append(item.Services, service)
				}
			}
		} else if a := nodes.AccessOf(n).Sources; a.Mode == nodes.AccessModeAllowlist {
			key := strings.Join(a.Provinces, "\x00")
			d, ok := coverageBySelection[key]
			if !ok {
				diff, err := geo.DiffProvinceCoverage(active, next, a.Provinces)
				d = coverage{diff.AddedAddresses, diff.RemovedAddresses, err != nil || len(a.Provinces) == 0}
				coverageBySelection[key] = d
			}
			item.AddedAddresses, item.RemovedAddresses, item.CoverageUncertain = d.added, d.removed, d.uncertain
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) ruleDataProvinceAgreement(p ruleDataPaths) (*geo.ProvinceSnapshot, error) {
	installed, err := p.province()
	if err != nil {
		return nil, err
	}
	if s.policy == nil {
		return nil, errors.New("policy service is not configured")
	}
	runtime, err := s.policy.ProvinceSnapshot()
	if err != nil {
		return nil, err
	}
	if installed == nil || runtime == nil || runtime.Metadata() != installed.Metadata() {
		return nil, errors.New("API and policy province snapshots disagree")
	}
	return installed, nil
}

func (s *Server) mutateRuleData(ctx context.Context, p ruleDataPaths, req ruleDataRequest) error {
	kind := req.Kind
	v, a, stamp, err := p.view(kind)
	if err != nil {
		return err
	}
	n, conf, list, err := p.pair()
	if err != nil {
		return err
	}
	var files []ruleDataReplacement
	var next ruleDataArchive
	if req.Action == "apply" {
		c := s.ruleData.candidates[kind]
		if c == nil || c.preview.ID != req.ID || !time.Now().Before(c.expires) || c.paths != p || c.base != (ruleDataStamp{ruleDigest(n), ruleDigest(conf), stamp}) {
			return errRuleDataConflict
		}
		if len(c.files) == 0 {
			delete(s.ruleData.candidates, kind)
			return nil
		}
		files = c.files
		next.Active, next.Previous = c.preview.Revision, v.Active
		if kind == ruleServices {
			next.Previous = previousServiceState
		}
	} else {
		if v.RollbackToken == "" {
			return errRuleDataNoPrevious
		}
		if v.RollbackToken != req.RollbackToken {
			return errRuleDataConflict
		}
		next.Active = v.Previous
		if kind == ruleServices {
			next.Active = v.LastApplied // historical only; verify restored files independently
		}
		hasExpectation := false
		for _, f := range a.Files {
			files = append(files, ruleDataReplacement{name: f.Name, before: f.After, data: f.Before, verifyOnly: f.VerifyOnly})
			hasExpectation = hasExpectation || f.Name == provinceExpectationFile
		}
		if kind == ruleProvinces && !hasExpectation {
			// A pre-marker archive did not capture the expectation. Restore
			// its snapshot without a marker instead of retaining a stale pin.
			old, err := readRuleDataFile(filepath.Join(p.app, provinceExpectationFile), maxRuleGeneration)
			if err != nil {
				return err
			}
			files = append(files, ruleDataReplacement{name: provinceExpectationFile, before: ruleDigest(old)})
		}
	}
	next.Generation, err = randomUUID()
	if err != nil {
		return err
	}
	if s.policy == nil {
		return errors.New("policy service is not configured")
	}
	if err = p.checkFiles(kind, files); err != nil {
		return err
	}
	var validate func(context.Context) error
	if kind == ruleProvinces {
		if _, err = s.ruleDataProvinceAgreement(p); err != nil {
			return err
		}
		// Run again after publication but before reconcile/startup can accept it.
		validate = func(context.Context) error {
			installed, err := s.ruleDataProvinceAgreement(p)
			if err != nil {
				return err
			}
			if installed.Metadata().SourceCommit != next.Active {
				return errors.New("runtime did not select installed province revision")
			}
			return nil
		}
	}

	restart := ruleDataNeedsRestart(kind, files)
	if restart && s.nodeRestart == nil {
		return errors.New("sing-box restart hook is not configured")
	}
	data := make([]policy.DataFile, 0, len(files)+1)
	var total int
	for _, f := range files {
		path, err := p.target(kind, f.name)
		if err != nil {
			return err
		}
		old, err := readRuleDataFile(path, maxRuleGeneration-total)
		if err != nil {
			return err
		}
		if ruleDigest(old) != f.before {
			return errRuleDataConflict
		}
		total += len(old) + len(f.data)
		if total > maxRuleGeneration {
			return errors.New("rule generation size limit exceeded")
		}
		if req.Action == "apply" {
			if f.verifyOnly {
				next.Files = append(next.Files, ruleDataUndo{Name: f.name, After: f.before, VerifyOnly: true})
			} else {
				next.Files = append(next.Files, ruleDataUndo{Name: f.name, Before: old, After: ruleDigest(f.data)})
			}
		}
		if f.verifyOnly {
			continue
		}
		data = append(data, policy.DataFile{Path: path, Data: f.data, Absent: f.data == nil})
	}
	archive, err := encodeRuleDataArchive(next)
	if err != nil {
		return err
	}
	data = append(data, policy.DataFile{Path: p.archive(kind), Data: archive})
	if kind == ruleServices {
		// The rules directory is normally provisioned by Ensure. Creating an empty
		// directory here is safe; the transaction owns all file changes inside it.
		if err = os.Mkdir(p.services, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	delete(s.ruleData.candidates, kind)
	defer s.invalidateCache()
	if restart {
		return s.policy.ApplyDataFilesWithConfig(ctx, p.conf, n, data, func(ctx context.Context) ([]byte, error) {
			return buildCheckedServiceConfig(ctx, p.conf, p.services, conf, list, ruleDataAffectsDenylist(list, files))
		}, s.nodeRestart)
	}
	return s.policy.ApplyDataFiles(ctx, p.conf, n, nil, data, validate, nil)
}

func ruleDataAffectsDenylist(list []nodes.Node, files []ruleDataReplacement) bool {
	changed := map[string]bool{}
	for _, f := range files {
		if name, ok := strings.CutSuffix(f.name, ".json"); ok && !f.verifyOnly {
			changed[name] = true
		}
	}
	for _, n := range list {
		if _, deny := n[nodes.DenyKey]; deny {
			for _, service := range nodes.RuleServicesOf(n) {
				if changed[service] {
					return true
				}
			}
		}
	}
	return false
}

func decodeServiceConfig(data []byte) (map[string]any, error) {
	value, err := nodes.DecodeJSON(data)
	cfg, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil, errors.New("无法读取 sing-box 路由配置")
	}
	return cfg, nil
}

func denyRouteIsFallback(cfg map[string]any, id string) bool {
	route, _ := cfg["route"].(map[string]any)
	rules, _ := route["rules"].([]any)
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		inbounds, _ := rule["inbound"].([]any)
		if len(rule) == 2 && rule["action"] == "reject" && len(inbounds) == 1 && inbounds[0] == nodes.TagOf(id) {
			return true
		}
	}
	return false
}

// The caller holds the transaction guard. Validate the exact bytes that will
// be installed, with rule-set references resolved against the live directory.
func buildCheckedServiceConfig(ctx context.Context, confPath, rulesDir string, conf []byte, list []nodes.Node, rebuild bool) ([]byte, error) {
	if !rebuild {
		return conf, validateSingBoxCandidate(ctx, confPath)
	}
	cfg, err := decodeServiceConfig(conf)
	if err != nil {
		return nil, err
	}
	if err = nodes.RebuildAccessRoutes(cfg, list, rulesDir); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	candidate, err := os.CreateTemp(filepath.Dir(confPath), ".sbx-service-config-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(candidate.Name())
	_, err = candidate.Write(data)
	if err = errors.Join(err, candidate.Close()); err != nil {
		return nil, err
	}
	return data, validateSingBoxCandidate(ctx, candidate.Name())
}
