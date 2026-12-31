package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
)

func TestBulkConditionalChanges(t *testing.T) {
	s, pol := sseTestServer(t, `{"nodes":[{"id":1,"type":"vless","port":10001,"uuid":"u","name":"n1"}]}`)
	t.Setenv("SBX_LOCK", filepath.Join(filepath.Dir(s.cfg.NodesFile), "lock"))
	call := func(b bulkItem, code int) {
		t.Helper()
		buf, e := json.Marshal(b)
		if e != nil {
			t.Fatal(e)
		}
		w := httptest.NewRecorder()
		s.handleBulk(w, httptest.NewRequest("POST", "/api/bulk", bytes.NewReader(buf)))
		if w.Code != code {
			t.Fatalf("%s: %d %s", b.Action, w.Code, w.Body.String())
		}
	}
	ctx := context.Background()
	cfg, e := pol.GetConfig(ctx, "1")
	if e != nil {
		t.Fatal(e)
	}
	cfg.IPLimitEnabled = true
	cfg.IPLimitMax = 3
	if e = pol.UpsertConfig(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	n, e := s.publicNodeByID("1")
	if e != nil {
		t.Fatal(e)
	}
	call(bulkItem{Node: &n, Action: "pause"}, 200)
	call(bulkItem{Node: &n, Action: "pause"}, 409)
	rate := 10
	call(bulkItem{Node: &n, Action: "rate", Mbps: &rate}, 200)
	call(bulkItem{Node: &n, Action: "rate", Mbps: &rate}, 409)
	cfg, e = pol.GetConfig(ctx, "1")
	if e != nil || !cfg.IPLimitEnabled || cfg.IPLimitMax != 3 || !cfg.Paused || cfg.RateLimitMbps != 10 {
		t.Fatalf("%+v %v", cfg, e)
	}
	s.forward, e = forward.New(s.db.DB, forward.NftApplyFunc(func(context.Context, string) error { return nil }))
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.forward.Create(ctx, forward.Rule{ListenIP: "0.0.0.0", ListenPort: 31234, Protocol: "tcp", TargetIP: "192.0.2.1", TargetPort: 443, Policy: &forward.Policy{Mode: "all", MaxIPs: 2}})
	if e != nil {
		t.Fatal(e)
	}
	old := s.forward.Snapshot().Rules[0]
	call(bulkItem{Rule: &old, Action: "target", Host: "192.0.2.2"}, 200)
	call(bulkItem{Rule: &old, Action: "delete"}, 409)
	cur := s.forward.Snapshot().Rules[0]
	if cur.TargetIP != "192.0.2.2" || cur.TargetPort != 443 || cur.Enabled || cur.Policy.MaxIPs != 2 {
		t.Fatal(cur)
	}
	call(bulkItem{Rule: &cur, Action: "delete"}, 200)
}
