package api

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/iprecord"
)

func TestIPRecordActions(t *testing.T) {
	p := &forward.Policy{Mode: "allowlist", CIDRs: []string{"192.0.2.0/24"}, Provinces: []string{"湖南"}, MaxIPs: 5}
	v := forward.Snapshot{Applied: true, Rules: []forward.Rule{{ID: 7, ListenIP: "0.0.0.0", Policy: p, Enabled: true}}}
	x := iprecord.Entry{Source: 7, Kind: "forward", IP: "198.51.100.1"}
	rule, ok := recordAction(v, &x)
	if !ok || x.Action != "allowlist" || x.Revision == "" || len(p.CIDRs) != 1 || strings.Join(rule.Policy.CIDRs, ",") != "192.0.2.0/24,198.51.100.1/32" || rule.Policy.MaxIPs != 5 || rule.Policy.Provinces[0] != "湖南" {
		t.Fatal(x, rule)
	}
	for _, addr := range []string{"192.0.2.8", "::1", "invalid"} {
		y := x
		y.IP = addr
		if _, ok = recordAction(v, &y); ok {
			t.Fatal(addr)
		}
	}
	p.Mode = "all"
	if _, ok = recordAction(v, &x); ok {
		t.Fatal("dormant entries")
	}
	p.CIDRs = nil
	rev := x.Revision
	if _, ok = recordAction(v, &x); !ok || x.Action != "denylist" || x.Revision == rev {
		t.Fatal(x)
	}
	x.Kind = "node"
	if _, ok = recordAction(v, &x); ok {
		t.Fatal("node action")
	}
}
func TestIPRecordAPI(t *testing.T) {
	db, e := database.Open(filepath.Join(t.TempDir(), "traffic.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	s := Server{db: db, cfg: &config.Config{TelegramBotToken: "do-not-emit"}}
	call := func(path, body string, status int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "/api/ip-records"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handleIPRecord(w, r)
		out := w.Body.String()
		if w.Code != status || strings.Contains(out, "do-not-emit") || !json.Valid(w.Body.Bytes()) {
			t.Fatal(w.Code, out)
		}
		return out
	}
	call("?page=-1", "", 400)
	call("/config", `{"enabled":true,"telegram":true,"revision":0}`, 400)
	body := `{"enabled":true,"telegram":false,"revision":0}`
	call("/config", body, 200)
	call("/config", body, 409)
	st := iprecord.Store{DB: db.DB}
	c, e := st.Config(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	var rows []iprecord.Entry
	for i := 1; i <= 26; i++ {
		rows = append(rows, iprecord.Entry{Source: int64(i), Kind: "node", IP: "198.51.100.2"})
	}
	if _, e = st.Sample(t.Context(), c, 30, rows); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(call("", "", 200), `"more":true`) || !strings.Contains(call("?page=2", "", 200), `"more":false`) {
		t.Fatal("pagination")
	}
	call("/review", `{"id":1,"note":"office","old":""}`, 200)
	call("/review", `{"id":1,"note":"bad","old":""}`, 409)
}
