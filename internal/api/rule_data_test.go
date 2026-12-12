package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

const testRuleCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const olderRuleCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const ruleTestNodes = `[{"id":1,"type":"shadowsocks","port":31001,"name":"one","allow":["Apple","YouTube"]},{"id":2,"type":"shadowsocks","port":31002,"name":"two"}]`
const ruleTestConf = `{"inbounds":[],"route":{}}`

type ruleTestTransport func(*http.Request) (*http.Response, error)

func (t ruleTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func ruleFixture(t *testing.T) (*Server, ruleDataPaths, *int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SBX_DIR", dir)
	t.Setenv("SBX_LOCK", filepath.Join(dir, "sbx.lock"))
	t.Setenv("SBX_SB_CONF", filepath.Join(dir, "sing-box.json"))
	t.Setenv("SBX_SB_BIN", filepath.Join(dir, "fake-sing-box"))
	nfile := filepath.Join(dir, "nodes.json")
	db, err := database.Open(filepath.Join(dir, "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := &config.Config{DB: db.Path(), NodesFile: nfile, Token: testToken}
	pol := policy.New(db.DB, dir, "")
	pol.SetNodesFile(nfile)
	pol.SetNFTApply(func(context.Context, string) error { return nil })
	s, _ := New(cfg, db, nil, pol)
	restarts := new(int)
	s.SetNodeMutationHooks(func(context.Context) error { *restarts++; return nil }, nil)
	p, err := s.ruleDataPaths()
	if err != nil {
		t.Fatal(err)
	}
	writeTemp(t, p.nodes, ruleTestNodes)
	writeTemp(t, p.conf, ruleTestConf)
	if err = os.WriteFile(filepath.Join(dir, "fake-sing-box"), []byte("#!/bin/sh\ntest \"$1\" = check && test -f \"$3\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.ruleData.serviceClient = &http.Client{Transport: ruleTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.URL.Host == "api.github.com" && strings.HasSuffix(r.URL.Path, "/git/ref/heads/master"):
			body = fmt.Sprintf(`{"object":{"type":"commit","sha":%q}}`, testRuleCommit)
		case r.URL.Host == "raw.githubusercontent.com" && strings.Contains(r.URL.Path, "/"+testRuleCommit+"/"):
			body = "DOMAIN,new.example\nIP-CIDR,203.0.113.0/24,no-resolve\nPROCESS-NAME,example\n"
		default:
			return nil, errors.New("unhandled upstream fixture URL")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return s, p, restarts
}

func ruleHTTP(s *Server, method, body string, authorized bool, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://panel.local/api/rule-data", strings.NewReader(body))
	if authorized {
		r.Header.Set("Authorization", "Bearer "+testToken)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func ruleOK(t *testing.T, s *Server, method, body string) map[string]ruleDataView {
	t.Helper()
	w := ruleHTTP(s, method, body, true, "")
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var m map[string]ruleDataView
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{ruleServices, ruleProvinces} {
		if v, ok := m[kind]; !ok || kind == ruleProvinces && v.Active == "" {
			t.Fatalf("missing %s view: %s", kind, w.Body.String())
		}
	}
	return m
}

func rollbackRuleBody(kind, action, token string) string {
	return fmt.Sprintf(`{"kind":%q,"action":%q,"rollback_token":%q}`, kind, action, token)
}

func TestRuleDataRouteSecurity(t *testing.T) {
	s, _, _ := ruleFixture(t)
	for _, c := range []struct {
		method, body, origin string
		auth                 bool
		status               int
	}{
		{"GET", "", "", false, 401},
		{"POST", `{"kind":"services","action":"check"}`, "", false, 401},
		{"POST", `{"kind":"services","action":"check"}`, "https://other.local", true, 403},
		{"POST", `{"kind":"services","action":"check","path":"/tmp"}`, "", true, 400},
		{"POST", `{"kind":"services","action":"check"} {}`, "", true, 400},
		{"POST", `{"kind":"services","action":"rollback"}`, "", true, 400},
		{"POST", `{"kind":"services","action":"revert","rollback_token":"not-a-token"}`, "", true, 400},
		{"PUT", "", "", true, 405},
		{"HEAD", "", "", true, 200},
	} {
		if w := ruleHTTP(s, c.method, c.body, c.auth, c.origin); w.Code != c.status {
			t.Errorf("%s %s = %d, want %d: %s", c.method, c.body, w.Code, c.status, w.Body.String())
		}
	}
}

func TestRuleDataServiceTransaction(t *testing.T) {
	s, p, restarts := ruleFixture(t)
	if err := os.MkdirAll(p.services, 0700); err != nil {
		t.Fatal(err)
	}
	apple := filepath.Join(p.services, "Apple.json")
	marker := filepath.Join(p.services, "Apple.sbx-upstream")
	manual := filepath.Join(p.services, "YouTube.list")
	old := `{"version":1,"rules":[{"domain":["old.example"]}]}`
	prov := fmt.Sprintf(`{"version":1,"commit":"","sha256":"%x"}`, sha256.Sum256([]byte(old)))
	writeTemp(t, apple, old)
	writeTemp(t, marker, prov)
	writeTemp(t, manual, "DOMAIN,manual.example\n")
	check := `{"kind":"services","action":"check"}`
	c := ruleOK(t, s, "POST", check)[ruleServices].Candidate
	if c == nil || c.Revision != testRuleCommit || !c.Restart || len(c.Nodes) != 2 || len(c.Changes) != 1 || c.Changes[0].Added != 2 || c.Changes[0].Removed != 1 || len(c.Skipped) != 1 || c.Skipped[0] != "YouTube" {
		t.Fatalf("bad preview: %#v", c)
	}
	if len(c.Omissions) != 1 || c.Omissions[0].Name != "Apple" || fmt.Sprint(c.Omissions[0].Items) != "[{MODIFIER:NO-RESOLVE 1} {PROCESS-NAME 1}]" {
		t.Fatalf("bad conversion omissions: %#v", c.Omissions)
	}
	assertFile := func(path, want string) {
		t.Helper()
		b, e := os.ReadFile(path)
		if e != nil || string(b) != want {
			t.Fatalf("file %s = %q (%v), want %q", filepath.Base(path), b, e, want)
		}
	}
	assertFile(apple, old)
	assertFile(marker, prov)
	if _, err := os.Stat(p.archive(ruleServices)); !os.IsNotExist(err) || *restarts != 0 {
		t.Fatalf("check mutated live state: %v restarts=%d", err, *restarts)
	}
	apply := func(id string) string { return fmt.Sprintf(`{"kind":"services","action":"apply","id":%q}`, id) }
	writeTemp(t, p.nodes, ruleTestNodes+"\n")
	if w := ruleHTTP(s, "POST", apply(c.ID), true, ""); w.Code != 409 {
		t.Fatalf("stale check status %d: %s", w.Code, w.Body.String())
	}
	assertFile(apple, old)
	c = ruleOK(t, s, "POST", check)[ruleServices].Candidate
	v := ruleOK(t, s, "POST", apply(c.ID))[ruleServices]
	if v.Candidate != nil || v.Active != "" || v.LastApplied != testRuleCommit || v.Previous != previousServiceState || v.RollbackToken == "" || *restarts != 1 {
		t.Fatalf("bad apply result: %#v restarts=%d", v, *restarts)
	}
	assertFile(p.nodes, ruleTestNodes+"\n")
	assertFile(p.conf, ruleTestConf)
	assertFile(manual, "DOMAIN,manual.example\n")
	// A new process has no candidate registry, but reads the same rollback file.
	fresh, _ := New(s.cfg, s.db, nil, s.policy)
	fresh.SetNodeMutationHooks(s.nodeRestart, nil)
	confirmed := rollbackRuleBody(ruleServices, "rollback", v.RollbackToken)
	if freshView := ruleOK(t, fresh, "GET", "")[ruleServices]; freshView.RollbackToken != v.RollbackToken {
		t.Fatalf("confirmation did not survive process reload: %#v", freshView)
	}
	v = ruleOK(t, fresh, "POST", confirmed)[ruleServices]
	if v.Previous != "" || v.RollbackToken != "" || v.Active != "" || v.LastApplied != testRuleCommit || *restarts != 2 {
		t.Fatalf("bad rollback: %#v restarts=%d", v, *restarts)
	}
	assertFile(apple, old)
	assertFile(marker, prov)
	if w := ruleHTTP(fresh, "POST", confirmed, true, ""); w.Code != 409 {
		t.Fatalf("repeated rollback status %d: %s", w.Code, w.Body.String())
	}
}

func TestRuleDataRefusesManualOverrideAndValidationFailure(t *testing.T) {
	s, p, restarts := ruleFixture(t)
	const check = `{"kind":"services","action":"check"}`
	c := ruleOK(t, s, "POST", check)[ruleServices].Candidate
	if c == nil {
		t.Fatal("missing candidate")
	}
	if _, err := os.Stat(p.services); !os.IsNotExist(err) {
		t.Fatalf("check created live directory: %v", err)
	}
	if err := os.MkdirAll(p.services, 0700); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(p.services, "Apple.list")
	writeTemp(t, override, "DOMAIN,override.example\n")
	apply := func(id string) string { return fmt.Sprintf(`{"kind":"services","action":"apply","id":%q}`, id) }
	if w := ruleHTTP(s, "POST", apply(c.ID), true, ""); w.Code != 409 {
		t.Fatalf("override status %d: %s", w.Code, w.Body.String())
	}
	c = ruleOK(t, s, "POST", check)[ruleServices].Candidate
	if err := os.WriteFile(filepath.Join(p.app, "fake-sing-box"), []byte("#!/bin/sh\nexit 9\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if w := ruleHTTP(s, "POST", apply(c.ID), true, ""); w.Code != 503 {
		t.Fatalf("invalid config status %d: %s", w.Code, w.Body.String())
	}
	for _, path := range []string{filepath.Join(p.services, "YouTube.json"), filepath.Join(p.services, "YouTube.sbx-upstream"), p.archive(ruleServices)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("failed validation left %s: %v", path, err)
		}
	}
	if s.policy.TransitionPending() {
		t.Fatal("successful rollback left a pending transaction")
	}
	// Verify the restored configuration, without depending on how recovery
	// chooses to invoke the restart hook after a failed pre-start validation.
	if b, err := os.ReadFile(p.conf); err != nil || string(b) != ruleTestConf {
		t.Fatalf("config restore %q: %v; restarts %d", b, err, *restarts)
	}
}

func TestRuleDataProvinceApplyRollbackAndProviderDisagreement(t *testing.T) {
	s, p, restarts := ruleFixture(t)
	embedded, err := geo.EmbeddedProvinceSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	var artifact strings.Builder
	if _, err = embedded.WriteTo(&artifact); err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(artifact.String(), "\n", 3)
	before := embedded.Metadata().SourceCommit
	body := strings.ReplaceAll(parts[2], before, testRuleCommit)
	contents := fmt.Sprintf("%s\n%x\n%s", parts[0], sha256.Sum256([]byte(body)), body)
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err = os.WriteFile(fixture, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := geo.LoadProvinceSnapshot(fixture)
	if err != nil {
		t.Fatal(err)
	}
	s.ruleData.fetchProvince = func(context.Context) (*geo.ProvinceSnapshot, error) { return next, nil }
	const check = `{"kind":"provinces","action":"check"}`
	c := ruleOK(t, s, "POST", check)[ruleProvinces].Candidate
	if c == nil || c.Restart || c.Revision != testRuleCommit || len(c.Nodes) != 2 || !c.Nodes[0].Guarded || len(c.Changes) != 0 {
		t.Fatalf("bad province preview: %#v", c)
	}
	target := filepath.Join(p.app, provinceRuleFile)
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("check changed active provider: %v", err)
	}
	apply := func(id string) string { return fmt.Sprintf(`{"kind":"provinces","action":"apply","id":%q}`, id) }
	// Different provider directory initially also reads the embedded baseline.
	// The post-publication check must detect that it did not switch revisions.
	orig := s.policy
	foreign := policy.New(s.db.DB, t.TempDir(), "")
	foreign.SetNodesFile(p.nodes)
	foreign.SetNFTApply(func(context.Context, string) error { return nil })
	s.policy = foreign
	if w := ruleHTTP(s, "POST", apply(c.ID), true, ""); w.Code != 503 {
		t.Fatalf("provider mismatch status %d: %s", w.Code, w.Body.String())
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("failed validation did not restore absent province artifact: %v", err)
	}
	if _, err = os.Stat(p.archive(ruleProvinces)); !os.IsNotExist(err) {
		t.Fatalf("failed validation left rollback archive: %v", err)
	}
	s.policy = orig
	c = ruleOK(t, s, "POST", check)[ruleProvinces].Candidate
	state := ruleOK(t, s, "POST", apply(c.ID))[ruleProvinces]
	if state.Active != testRuleCommit || state.Previous != before || state.RollbackToken == "" || *restarts != 0 {
		t.Fatalf("bad province apply: %#v restarts=%d", state, *restarts)
	}
	marker := filepath.Join(p.app, provinceExpectationFile)
	if _, err = os.Stat(marker); err != nil {
		t.Fatalf("apply did not publish expectation: %v", err)
	}
	state = ruleOK(t, s, "POST", rollbackRuleBody(ruleProvinces, "revert", state.RollbackToken))[ruleProvinces]
	if state.Active != before || state.Previous != "" || *restarts != 0 {
		t.Fatalf("bad province rollback: %#v restarts=%d", state, *restarts)
	}
	for _, path := range []string{target, marker} {
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("rollback did not restore embedded fallback (%s): %v", path, err)
		}
	}
}

func TestRuleDataRollbackRejectsSameLabelNewGeneration(t *testing.T) {
	s, p, restarts := ruleFixture(t)
	const check = `{"kind":"services","action":"check"}`
	// Pre-existing pinned files all agree on the older revision.
	if err := os.MkdirAll(p.services, 0700); err != nil {
		t.Fatal(err)
	}
	writeRule := func(name, pin string) {
		old := `{"version":1,"rules":[{"domain":["restore.example"]}]}`
		writeTemp(t, filepath.Join(p.services, name+".json"), old)
		writeTemp(t, filepath.Join(p.services, name+".sbx-upstream"), fmt.Sprintf(`{"version":1,"commit":%q,"sha256":"%x"}`, pin, sha256.Sum256([]byte(old))))
	}
	writeRule("Apple", olderRuleCommit)
	writeRule("YouTube", olderRuleCommit)
	read := func() ruleDataView { return ruleOK(t, s, "GET", "")[ruleServices] }
	apply := func() ruleDataView {
		c := ruleOK(t, s, "POST", check)[ruleServices].Candidate
		if c == nil || !c.CanApply {
			t.Fatalf("no applicable candidate: %#v", c)
		}
		return ruleOK(t, s, "POST", fmt.Sprintf(`{"kind":"services","action":"apply","id":%q}`, c.ID))[ruleServices]
	}
	if v := read(); v.Active != olderRuleCommit || v.LastApplied != "" {
		t.Fatalf("verification incorrectly depends on prior application: %#v", v)
	}
	first := apply()
	if first.Active != testRuleCommit || first.LastApplied != testRuleCommit || first.RollbackToken == "" {
		t.Fatalf("pinned apply did not verify selection: %#v", first)
	}
	report := ruleOK(t, s, "POST", check)[ruleServices].Candidate
	if report == nil || report.CanApply || len(report.Changes) != 0 || len(report.Omissions) != 2 {
		t.Fatalf("expected omissions even without file changes: %#v", report)
	}
	// A newly enabled service must not inherit the historical applied label.
	writeTemp(t, p.nodes, strings.Replace(ruleTestNodes, `"YouTube"`, `"YouTube","Google"`, 1))
	if v := read(); v.Active != "" || v.LastApplied != testRuleCommit {
		t.Fatalf("missing selection looked verified: %#v", v)
	}
	writeRule("Google", olderRuleCommit)
	if v := read(); v.Active != "" || v.LastApplied != testRuleCommit {
		t.Fatalf("mixed selection looked verified: %#v", v)
	}
	writeTemp(t, p.nodes, ruleTestNodes)
	request := rollbackRuleBody(ruleServices, "rollback", first.RollbackToken)
	v := ruleOK(t, s, "POST", request)[ruleServices]
	if v.Active != olderRuleCommit || v.LastApplied != testRuleCommit {
		t.Fatalf("restored rules were not verified independently: %#v", v)
	}
	second := apply()
	if second.Active != first.Active || second.Previous != first.Previous || second.RollbackToken == first.RollbackToken {
		t.Fatalf("identical labels did not get distinct tokens: %#v and %#v", first, second)
	}
	oldRestarts := *restarts
	if w := ruleHTTP(s, "POST", request, true, ""); w.Code != 409 || !strings.Contains(w.Body.String(), "rule_data_conflict") {
		t.Fatalf("stale token: status %d: %s", w.Code, w.Body.String())
	}
	if v = read(); v.RollbackToken != second.RollbackToken || *restarts != oldRestarts {
		t.Fatalf("stale confirmation changed rule data: %#v, restarts %d", v, *restarts)
	}
}

func TestRuleDataRepairsDenyRouteUnderGuard(t *testing.T) {
	for _, validationFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("validationFails=%t", validationFails), func(t *testing.T) {
			s, p, restarts := ruleFixture(t)
			const wantFallback = `{"inbounds":[],"route":{"rules":[{"inbound":["sbx-n1"],"action":"reject"}]}}`
			writeTemp(t, p.nodes, `[{"id":1,"type":"shadowsocks","port":31001,"deny":["Apple"]}]`)
			writeTemp(t, p.conf, wantFallback)
			candidateHook := fmt.Sprintf("#!/bin/sh\nset -eu\ntest \"$1\" = check\ntest -f %q\ntest -f %q\ngrep -Fq sbx-rs-Apple \"$3\"\n", filepath.Join(p.services, "Apple.json"), filepath.Join(p.app, "node-transition.json"))
			if validationFails {
				candidateHook += "exit 9\n"
			}
			validator := filepath.Join(p.app, "fake-sing-box")
			if err := os.WriteFile(validator, []byte(candidateHook), 0700); err != nil {
				t.Fatal(err)
			}
			c := ruleOK(t, s, "POST", `{"kind":"services","action":"check"}`)[ruleServices].Candidate
			if c == nil || !c.CanApply || !c.Restart {
				t.Fatalf("expected restart preview: %+v", c)
			}
			body := fmt.Sprintf(`{"kind":"services","action":"apply","id":%q}`, c.ID)
			if validationFails {
				if w := ruleHTTP(s, "POST", body, true, ""); w.Code != 503 || strings.Contains(w.Body.String(), "finalization_pending") {
					t.Fatalf("failed validation: %d %s", w.Code, w.Body.String())
				}
				if got := string(readDenyRepairFile(t, p.conf)); got != wantFallback {
					t.Fatalf("original route not restored: %s", got)
				}
				if _, err := os.Stat(filepath.Join(p.services, "Apple.json")); !os.IsNotExist(err) || s.policy.TransitionPending() {
					t.Fatalf("rollback incomplete: %v", err)
				}
				return
			}
			v := ruleOK(t, s, "POST", body)[ruleServices]
			if got := string(readDenyRepairFile(t, p.conf)); !strings.Contains(got, "sbx-rs-Apple") || *restarts != 1 {
				t.Fatalf("deny route not repaired: %s, restarts=%d", got, *restarts)
			}
			c = ruleOK(t, s, "POST", `{"kind":"services","action":"check"}`)[ruleServices].Candidate
			if c != nil && (c.CanApply || c.Restart) {
				t.Fatalf("idempotent check offered another mutation: %+v", c)
			}
			if err := os.WriteFile(validator, []byte("#!/bin/sh\n! grep -Fq sbx-rs-Apple \"$3\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			ruleOK(t, s, "POST", rollbackRuleBody(ruleServices, "rollback", v.RollbackToken))
			cfg, err := decodeServiceConfig(readDenyRepairFile(t, p.conf))
			if err != nil || !denyRouteIsFallback(cfg, "1") || *restarts != 2 || s.policy.TransitionPending() {
				t.Fatalf("rule rollback did not restore deny fallback: %v, %v", cfg, err)
			}
		})
	}
}

func TestRuleDataFinalizationPendingResponse(t *testing.T) {
	s, p, restarts := ruleFixture(t)
	clear := fmt.Sprintf("table inet %s\ndelete table inet %s\n", policy.AccessGuardTable, policy.AccessGuardTable)
	s.policy.SetNFTApply(func(_ context.Context, path string) error {
		if string(readDenyRepairFile(t, path)) == clear {
			return errors.New("guard cleanup unavailable")
		}
		return nil
	})
	c := ruleOK(t, s, "POST", `{"kind":"services","action":"check"}`)[ruleServices].Candidate
	if c == nil {
		t.Fatal("missing candidate")
	}
	w := ruleHTTP(s, "POST", fmt.Sprintf(`{"kind":"services","action":"apply","id":%q}`, c.ID), true, "")
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 503 || body["error_code"] != "rule_data_finalization_pending" || !strings.Contains(body["error"], "recover-access finish") {
		t.Fatalf("unexpected finalization response: %d %s", w.Code, w.Body.String())
	}
	if !s.policy.TransitionPending() || *restarts != 1 {
		t.Fatalf("expected applied pair with journal: restarts=%d", *restarts)
	}
	if _, err := os.Stat(p.archive(ruleServices)); err != nil {
		t.Fatal(err)
	}
	s.policy.SetNFTApply(func(context.Context, string) error { return nil })
	if err := s.policy.ResumeNodeFiles(context.Background(), p.conf, false, func(ctx context.Context) error {
		return validateSingBoxCandidate(ctx, p.conf)
	}, s.nodeRestart); err != nil || s.policy.TransitionPending() {
		t.Fatalf("recover finish: %v", err)
	}
	v := ruleOK(t, s, "GET", "")[ruleServices]
	if v.LastApplied != testRuleCommit || v.RollbackToken == "" || v.Candidate != nil {
		t.Fatalf("applied rule archive lost: %+v", v)
	}
}
