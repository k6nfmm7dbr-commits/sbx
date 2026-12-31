package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

type concurrentCSV struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (w *concurrentCSV) Write(b []byte) (int, error) {
	if w.onWrite != nil && strings.Contains(string(b), "node:0001") {
		f := w.onWrite
		w.onWrite = nil
		f()
	}
	return w.ResponseRecorder.Write(b)
}
func TestCSVStableDuringWrites(t *testing.T) {
	s, _ := sseTestServer(t, `[]`)
	if _, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i<1001) INSERT INTO daily(day,scope,rx) SELECT '2026-01-01',printf('node:%04d',i),1 FROM ids`); err != nil {
		t.Fatal(err)
	}
	w := &concurrentCSV{ResponseRecorder: httptest.NewRecorder(), onWrite: func() {
		if _, err := s.db.Exec(`UPDATE daily SET rx=999 WHERE scope='node:1001'`); err != nil {
			t.Fatal(err)
		}
	}}
	s.handleExport(w, httptest.NewRequest("GET", "/api/export", nil))
	if w.onWrite != nil || !strings.Contains(w.Body.String(), "node:1001,1,") {
		t.Fatal("second page did not use the original snapshot")
	}
}
