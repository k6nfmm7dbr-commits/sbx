package api

import (
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBackupRouteSafety(t *testing.T) {
	t.Setenv("SBX_DIR", t.TempDir())
	s := &Server{cfg: &config.Config{Token: "test"}}
	for _, tc := range []struct {
		op, auth, origin, body string
		status                 int
	}{
		{"/schedule", "", "", `{"hours":24,"keep":1}`, 401},
		{"/schedule", "test", "https://other.test", `{"hours":24,"keep":1}`, 403},
		{"/schedule", "test", "http://panel.test", `{"hours":24,"keep":1}`, 200},
		{"/restore", "test", "", `{"scope":"db","id":"../../secret"}`, 400},
		{"/delete", "test", "", `{"id":"../panel.json"}`, 400},
		{"/export", "test", "", `{}`, 403},
		{"/import", "test", "", `{}`, 403},
	} {
		r := httptest.NewRequest("POST", "http://panel.test/api/backups"+tc.op, strings.NewReader(tc.body))
		if tc.auth != "" {
			r.Header.Set("Authorization", "Bearer "+tc.auth)
		}
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.op, w.Code, w.Body.String())
		}
	}
}
