package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

const accessAllJSON = `{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"all","provinces":[]}}`

func TestAccessOptionsAndScriptAreServed(t *testing.T) {
	ts, _, _, _, _ := newNodeCRUDTestServer(t)
	code, body := doAccessJSON(t, ts, http.MethodGet, "/api/access-options", "")
	if code != 200 || body["services"] == nil || body["sources"] == nil {
		t.Fatalf("options: %d %#v", code, body)
	}
	response, err := http.Get(ts.URL + "/access.js")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(response.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("access.js: %d", response.StatusCode)
	}
}

func attachAccessPolicy(t *testing.T, s *Server) *policy.Service {
	t.Helper()
	p := policy.New(s.db.DB, filepath.Dir(s.cfg.NodesFile), filepath.Join(filepath.Dir(s.cfg.NodesFile), "policy.nft"))
	p.SetNodesFile(s.cfg.NodesFile)
	p.SetNFTApply(func(context.Context, string) error { return nil })
	s.policy = p
	return p
}

func TestAccessSourcesOnlyDoesNotRestartAndPreservesOptions(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	attachAccessPolicy(t, s)
	code, _ := doAccessJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32001}`)
	if code != 200 {
		t.Fatal(code)
	}
	code, response := doAccessJSON(t, ts, http.MethodGet, "/api/nodes/1/access", "")
	status, _ := response["status"].(map[string]any)
	if code != 200 || status["sources"] != "unrestricted" || status["services"] != "unrestricted" {
		t.Fatalf("new node access: %d %#v", code, response)
	}
	before := *restarts
	body := `{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"allowlist","provinces":["广东省","北京"]}}`
	code, response = doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1/access", body)
	if code != 200 {
		t.Fatalf("sources-only: %d %#v", code, response)
	}
	if *restarts != before {
		t.Fatalf("sources-only restarted node: %d -> %d", before, *restarts)
	}
	status, _ = response["status"].(map[string]any)
	if status["sources"] != "applied" {
		t.Fatalf("status %#v", status)
	}
	bytes, _ := os.ReadFile(file)
	if !strings.Contains(string(bytes), "广东") {
		t.Fatal("missing persisted province")
	}
	// An ordinary port edit must not erase either access dimension.
	code, response = doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1", `{"port":32002}`)
	if code != 200 {
		t.Fatalf("ordinary edit: %d %#v", code, response)
	}
	code, response = doAccessJSON(t, ts, http.MethodGet, "/api/nodes/1/access", "")
	a := response["access"].(map[string]any)
	sources := a["sources"].(map[string]any)
	if sources["mode"] != "allowlist" {
		t.Fatalf("port edit cleared access: %#v", a)
	}
	code, response = doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1/access", accessAllJSON)
	if code != 200 {
		t.Fatalf("clear access: %d %#v", code, response)
	}
}

func TestAccessInvalidInputAndAmbiguousLegacyDoesNotWrite(t *testing.T) {
	ts, file, _, _, _ := newNodeCRUDTestServer(t)
	code, _ := doAccessJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32003}`)
	if code != 200 {
		t.Fatal(code)
	}
	initial, _ := os.ReadFile(file)
	for _, body := range []string{
		`{}`, `{"services":{"mode":"allowlist","selected":[],"dns":true,"probes":true},"sources":{"mode":"all","provinces":[]}}`,
		`{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"allowlist","provinces":[" "]}}`,
	} {
		code, response := doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1/access", body)
		if code != 400 {
			t.Fatalf("invalid accepted: %d %#v", code, response)
		}
	}
	code, response := doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1", `{"access":`+accessAllJSON+`,"provinces":[]}`)
	if code != 400 {
		t.Fatalf("ambiguous: %d %#v", code, response)
	}
	final, _ := os.ReadFile(file)
	if string(final) != string(initial) {
		t.Fatal("invalid inputs touched nodes")
	}
}

func TestAccessSourcesFailureRollsBackRatherThanReturnsSuccess(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	p := attachAccessPolicy(t, s)
	code, _ := doAccessJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32004}`)
	if code != 200 {
		t.Fatal(code)
	}
	old, _ := os.ReadFile(file)
	before := *restarts
	failOnce := true
	p.SetNFTApply(func(context.Context, string) error {
		if failOnce {
			failOnce = false
			return errors.New("injected nft failure")
		}
		return nil
	})
	code, response := doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1/access", `{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"allowlist","provinces":["广东"]}}`)
	if code == 200 {
		t.Fatalf("failed apply advertised success: %#v", response)
	}
	current, _ := os.ReadFile(file)
	if string(current) != string(old) {
		t.Fatal("failed source change persisted")
	}
	if *restarts != before {
		t.Fatal("source-only failure restarted sing-box")
	}
}

func TestAccessSourcesChangeGuardedBeforeWriteAndNoRestart(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	p := attachAccessPolicy(t, s)
	code, _ := doAccessJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32005}`)
	if code != 200 {
		t.Fatal(code)
	}
	beforeRestart := *restarts
	guardSeen := false
	policySeen := false
	p.SetNFTApply(func(_ context.Context, path string) error {
		script, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(script), "chain input_guard") {
			saved, _ := os.ReadFile(file)
			if strings.Contains(string(saved), `"provinces"`) {
				t.Error("saved sources before guard")
			}
			guardSeen = true
		} else if strings.Contains(string(script), "table inet sbx_policy") {
			if !guardSeen {
				t.Error("policy change lacked guard")
			}
			policySeen = true
		}
		return nil
	})
	code, response := doAccessJSON(t, ts, http.MethodPut, "/api/nodes/1/access", `{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"allowlist","provinces":["广东"]}}`)
	if code != 200 || !guardSeen || !policySeen {
		t.Fatalf("missing guarded update %d %#v %v %v", code, response, guardSeen, policySeen)
	}
	if *restarts != beforeRestart {
		t.Fatal("source update restarted listener")
	}
	if p.TransitionPending() {
		t.Fatal("successful update left guard")
	}
}

func doAccessJSON(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	if method == http.MethodPut && strings.HasSuffix(path, "/access") {
		code, current := doJSON(t, ts, http.MethodGet, path, "")
		if code != 200 {
			t.Fatalf("read before access update: %d %#v", code, current)
		}
		revision, ok := current["revision"].(string)
		if !ok || revision == "" {
			t.Fatal("missing access revision")
		}
		return doAccessAtRevision(t, ts, path, body, revision)
	}
	return doJSON(t, ts, method, path, body)
}

func doAccessAtRevision(t *testing.T, ts *httptest.Server, path, body, revision string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	if revision != "" {
		req.Header.Set("If-Match", "\""+revision+"\"")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&data)
	return resp.StatusCode, data
}

func TestAccessStaleEditorCannotOverwriteConcurrentPolicy(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	attachAccessPolicy(t, s)
	code, _ := doJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32006}`)
	if code != 200 {
		t.Fatal(code)
	}
	_, initial := doJSON(t, ts, http.MethodGet, "/api/nodes/1/access", "")
	oldRevision := initial["revision"].(string)
	ruleDir := filepath.Join(filepath.Dir(os.Getenv("SBX_SB_CONF")), "rulesets")
	if err := os.MkdirAll(ruleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ruleDir, "Google.json"), []byte(`{"version":5,"rules":[{"domain":["google.com"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bPolicy := `{"services":{"mode":"allowlist","selected":["Google"],"dns":false,"probes":false},"sources":{"mode":"allowlist","provinces":["北京"]}}`
	code, bSaved := doAccessAtRevision(t, ts, "/api/nodes/1/access", bPolicy, oldRevision)
	if code != 200 {
		t.Fatalf("editor B update: %d %#v", code, bSaved)
	}
	before, _ := os.ReadFile(file)
	beforeRestarts := *restarts
	// Editor A still has all-services + old auxiliary settings and now tries to
	// submit only a source selection. Its whole old policy must not overwrite B.
	aPolicy := `{"services":{"mode":"all","selected":[],"dns":true,"probes":true},"sources":{"mode":"allowlist","provinces":["广东"]}}`
	code, response := doAccessAtRevision(t, ts, "/api/nodes/1/access", aPolicy, oldRevision)
	if code != http.StatusConflict || response["error_code"] != "access_conflict" {
		t.Fatalf("stale editor accepted: %d %#v", code, response)
	}
	after, _ := os.ReadFile(file)
	if string(before) != string(after) || *restarts != beforeRestarts {
		t.Fatal("conflicting editor changed current config")
	}
	if bSaved["revision"] == oldRevision {
		t.Fatal("policy update did not advance revision")
	}
	code, _ = doAccessAtRevision(t, ts, "/api/nodes/1/access", aPolicy, "")
	if code != http.StatusPreconditionRequired {
		t.Fatalf("unconditional update status %d", code)
	}
}
