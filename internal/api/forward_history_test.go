package api

import "testing"

func TestHistoryBounds(t *testing.T) {
	for _, bad := range []string{"limit=", "limit=0", "limit=367", "limit=-1", "limit=2&limit=1", "before=2026-02-29", "before=2026-1-1", "before=", "before=%ZZ"} {
		if _, _, err := historyBounds(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if b, n, e := historyBounds(""); e != nil || b != "" || n != 0 {
		t.Fatal(b, n, e)
	}
	if b, n, e := historyBounds("limit=366&before=2024-02-29"); e != nil || b != "2024-02-29" || n != 366 {
		t.Fatal(b, n, e)
	}
}
