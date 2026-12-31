package api

import (
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForwardPendingAndErrors(t *testing.T) {
	s, _ := sseTestServer(t, `[]`)
	dir := filepath.Dir(s.cfg.NodesFile)
	t.Setenv("SBX_LOCK", filepath.Join(dir, "lock"))
	var err error
	s.forward, err = forward.New(s.db.DB, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := func(m, path string, code int, expected string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleForward(w, httptest.NewRequest(m, "/api/port-forwards"+path, strings.NewReader("{}")))
		if w.Code != code || !strings.Contains(w.Body.String(), expected) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	call("GET", "/1", 405, "error")
	call("POST", "/1/toggle", 400, "enabled")
	call("POST", "/1/reset", 404, "error")
	if err = os.WriteFile(filepath.Join(dir, "node-transition.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		call(m, "/1", 409, "transition_pending")
	}
	call("GET", "?view=selector", 200, "rules")
	for key, e := range map[string]error{"forward_storage": errors.New("private-path"), "forward_apply": errors.Join(forward.ErrApply, errors.New("private-path"))} {
		w := httptest.NewRecorder()
		s.forwardError(w, httptest.NewRequest("GET", "/", nil), e)
		if w.Code != 500 || !strings.Contains(w.Body.String(), key) || strings.Contains(w.Body.String(), "private-path") {
			t.Fatal(w.Body.String())
		}
	}
}
