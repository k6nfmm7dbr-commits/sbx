package api

import (
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestToolRoutingGuards(t *testing.T) {
	cfg := &config.Config{Token: testToken, Listen: "127.0.0.1", Port: 8080}
	s, _ := New(cfg, nil, nil, nil)
	for _, item := range []struct{ verb, path string }{
		{"GET", "/api/ip-records"}, {"POST", "/api/ip-records/config"}, {"POST", "/api/ip-records/list"}, {"POST", "/api/ip-records/review"},
		{"GET", "/api/backups"}, {"POST", "/api/backups"}, {"POST", "/api/backups/restore"}, {"POST", "/api/backups/import"}, {"POST", "/api/backups/export"}, {"POST", "/api/backups/delete"}, {"POST", "/api/backups/schedule"}, {"POST", "/api/bulk"},
	} {
		check := func(token, origin string, want int) {
			t.Helper()
			r := httptest.NewRequest(item.verb, "http://panel.example"+item.path, strings.NewReader("{}"))
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("%s %s: %d != %d", item.verb, item.path, w.Code, want)
			}
		}
		check("", "", 401)
		if item.verb != "GET" {
			check(testToken, "https://foreign.invalid", 403)
		}
		cfg.Token = ""
		check("", "", 403)
		cfg.Token = testToken
	}
	for _, name := range []string{"iprecord", "backup", "bulk"} {
		for _, ext := range []string{"js", "css"} {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+name+"."+ext, nil))
			if w.Code != 200 || w.Body.Len() == 0 || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("asset %s.%s: %d", name, ext, w.Code)
			}
		}
	}
}
