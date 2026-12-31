package api

import (
	"context"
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
