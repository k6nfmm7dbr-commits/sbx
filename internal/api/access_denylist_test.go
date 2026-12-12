package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestAccessServiceDenylistRoundTrip(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	attachAccessPolicy(t, s)
	if code, data := doJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32235}`); code != 200 {
		t.Fatalf("create: %d %#v", code, data)
	}
	const path = "/api/nodes/1/access"
	_, previous := doJSON(t, ts, http.MethodGet, path, "")
	revision := previous["revision"].(string)
	dir := s.ruleSetDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rule := filepath.Join(dir, "Google.json")
	writeTemp(t, rule, `{"version":5,"rules":[{"domain":["blocked.example.test"]}]}`)
	c := nodes.AccessConfig{Services: nodes.ServiceAccess{Mode: nodes.AccessModeDenylist, Selected: []string{"Google"}, DNS: true, Probes: true}, Sources: nodes.SourceAccess{Mode: nodes.AccessModeAll}}
	req, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	count := *restarts
	code, saved := doAccessAtRevision(t, ts, path, string(req), revision)
	if code != 200 || saved["revision"] == revision || *restarts != count+1 {
		t.Fatalf("save: %d %#v, restarts=%d", code, saved, *restarts)
	}
	got := saved["access"].(map[string]any)["services"].(map[string]any)
	if got["mode"] != nodes.AccessModeDenylist || got["dns"] != false || got["probes"] != false || got["selected"].([]any)[0] != "Google" {
		t.Fatalf("denylist response: %#v", got)
	}
	read := func(p string) []byte {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before, conf := read(file), read(s.nodeStore().SBConf)
	var raw []map[string]any
	if err = json.Unmarshal(before, &raw); err != nil {
		t.Fatal(err)
	}
	if allow, ok := raw[0][nodes.AllowKey]; !ok || allow != nil {
		t.Fatal("missing conservative legacy fallback marker")
	}
	if code, _ := doAccessAtRevision(t, ts, path, accessAllJSON, revision); code != 409 {
		t.Fatalf("stale revision: %d", code)
	}
	if code, _ := doJSON(t, ts, http.MethodPut, "/api/nodes/1", `{"allow":[]}`); code < 400 {
		t.Fatalf("legacy allow edit unexpectedly succeeded: %d", code)
	}
	// An unusable local rule must block the candidate before any live file changes.
	writeTemp(t, filepath.Join(dir, "Netflix.json"), `{"version":5,"rules":[]}`)
	c.Services.Selected = []string{"Netflix"}
	req, err = json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := doAccessJSON(t, ts, http.MethodPut, path, string(req)); code < 400 {
		t.Fatalf("corrupt cache accepted: %d", code)
	}
	if !bytes.Equal(before, read(file)) || !bytes.Equal(conf, read(s.nodeStore().SBConf)) || *restarts != count+1 {
		t.Fatal("rejected changes must not touch live state")
	}
}

func TestRuleDataIncludesDenylistNodes(t *testing.T) {
	deny := nodes.Node{"id": 1}
	nodes.SetAccess(deny, nodes.AccessConfig{Services: nodes.ServiceAccess{Mode: nodes.AccessModeDenylist, Selected: []string{"Google"}}, Sources: nodes.SourceAccess{Mode: nodes.AccessModeAll}})
	list := []nodes.Node{deny, {"id": 2, nodes.AllowKey: []string{"Netflix"}}, {"id": 3}}
	services := selectedRuleServices(list)
	if len(services) != 2 || services[0] != "Google" || services[1] != "Netflix" {
		t.Fatalf("service coverage: %v", services)
	}
	impact := ruleDataImpact(ruleServices, list, []ruleDataReplacement{{name: "Google.json"}}, nil, nil)
	if len(impact) != 3 || len(impact[0].Services) != 1 || impact[0].Services[0] != "Google" || len(impact[1].Services) != 0 || len(impact[2].Services) != 0 {
		t.Fatalf("node impact: %+v", impact)
	}
}

func TestSameAccessRepairsDenyRouteOnce(t *testing.T) {
	ts, file, restarts, _, s := newNodeCRUDTestServer(t)
	attachAccessPolicy(t, s)
	if code, data := doJSON(t, ts, http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32236}`); code != 200 {
		t.Fatalf("create: %d %#v", code, data)
	}
	const path = "/api/nodes/1/access"
	const request = `{"services":{"mode":"denylist","selected":["Google"]},"sources":{"mode":"all"}}`
	if err := os.MkdirAll(s.ruleSetDir(), 0700); err != nil {
		t.Fatal(err)
	}
	writeTemp(t, filepath.Join(s.ruleSetDir(), "Google.json"), `{"version":5,"rules":[{"domain":["blocked.example.test"]}]}`)
	if code, data := doAccessJSON(t, ts, http.MethodPut, path, request); code != 200 {
		t.Fatalf("initial denylist: %d %#v", code, data)
	}
	confPath := s.nodeStore().SBConf
	cfg, err := decodeServiceConfig(readDenyRepairFile(t, confPath))
	if err != nil {
		t.Fatal(err)
	}
	list, err := nodes.ValidateToolNodes(readDenyRepairFile(t, file))
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes.RebuildAccessRoutes(cfg, list, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	fallback, err := json.Marshal(cfg)
	if err != nil || !denyRouteIsFallback(cfg, "1") {
		t.Fatalf("fallback fixture: %s %v", fallback, err)
	}
	writeTemp(t, confPath, string(fallback))
	before := readDenyRepairFile(t, file)
	baseline := *restarts
	_, view := doJSON(t, ts, http.MethodGet, path, "")
	if got := view["status"].(map[string]any)["services"]; got != "unavailable" {
		t.Fatalf("stale route status: %v", got)
	}
	rev := view["revision"].(string)
	for i := 0; i < 2; i++ {
		code, got := doAccessAtRevision(t, ts, path, request, rev)
		if code != 200 || got["revision"] != rev || *restarts != baseline+1 {
			t.Fatalf("save %d: %d %#v, restarts=%d", i, code, got, *restarts)
		}
	}
	if conf := readDenyRepairFile(t, confPath); !bytes.Contains(conf, []byte(`"sbx-rs-Google"`)) || !bytes.Equal(before, readDenyRepairFile(t, file)) || s.policy.TransitionPending() {
		t.Fatalf("repair failed or changed desired policy: %s", conf)
	}
}

func readDenyRepairFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
