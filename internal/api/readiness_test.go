package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReadinessWaitsForPolicy(t *testing.T) {
	s, pol := sseTestServer(t, `[]`)
	probe := func(code int, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != code || w.Body.String() != body || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected probe response: %d %s", w.Code, w.Body.String())
		}
	}
	probe(503, `{"collector_ok":false,"policy_ok":false,"ready":false}`)
	if err := pol.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	probe(503, `{"collector_ok":false,"policy_ok":true,"ready":false}`)
	s.src = &fakeSource{backend: "nft", lastOK: time.Now().Add(-time.Hour).Unix()}
	probe(503, `{"collector_ok":false,"policy_ok":true,"ready":false}`)
	s.src = &fakeSource{backend: "nft", lastOK: time.Now().Unix()}
	probe(200, `{"collector_ok":true,"policy_ok":true,"ready":true}`)
}

func TestHealthDetailIsLocal(t *testing.T) {
	s, _ := sseTestServer(t, `[]`)
	for _, ip := range []string{"127.0.0.1:23456", "[::1]:50000", "203.0.113.1:1234"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/healthz?detail=1", nil)
		r.RemoteAddr = ip
		s.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		var payload map[string]any
		if json.Unmarshal(w.Body.Bytes(), &payload) != nil {
			t.Fatal("bad JSON")
		}
		for _, k := range []string{"dns_stale", "dns_unresolved", "sample_age_s"} {
			if _, ok := payload[k]; ok != (ip != "203.0.113.1:1234") {
				t.Fatal(ip, k, w.Body.String())
			}
		}
	}
}
