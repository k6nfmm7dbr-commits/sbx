package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestDailyScopeValidation(t *testing.T) {
	ts, _, _ := newTestServer(t, "", &fakeSource{backend: "nft"}, "")
	for _, scope := range []string{"", "node:1", "node:123456789012345678"} {
		path := "/api/daily"
		if scope != "" {
			path += "?scope=" + url.QueryEscape(scope)
		}
		resp := doReq(t, ts, http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("合法 scope %q 应返回 200，got %d: %s", scope, resp.StatusCode, body(t, resp))
		} else {
			resp.Body.Close()
		}
	}
	for _, scope := range []string{"node:abc", "node:-1", "node:1;DROP", "node:0", "node:" + strings.Repeat("9", 19)} {
		path := "/api/daily?scope=" + url.QueryEscape(scope)
		resp := doReq(t, ts, http.MethodGet, path, nil)
		got := body(t, resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("非法 scope %q 应返回 400，got %d: %s", scope, resp.StatusCode, got)
			continue
		}
		if !strings.Contains(got, `"error_code":"`+codeInvalidScope+`"`) || !strings.Contains(got, "node:<positive integer>") {
			t.Errorf("非法 scope 响应缺错误码或原因: %s", got)
		}
	}
}

func TestDailyHistoryBoundsAndTotals(t *testing.T) {
	ts, db, _ := newTestServer(t, "", &fakeSource{backend: "nft"}, "")
	_, err := db.Exec(`WITH RECURSIVE dates(d) AS (
 VALUES('2023-12-01') UNION ALL SELECT date(d,'+1 day') FROM dates WHERE d<'2024-12-31'
 ) INSERT INTO daily(day,scope,rx,tx,rx_pkts,tx_pkts)
 SELECT d,'node:1',1,2,3,4 FROM dates UNION ALL
 SELECT d,'node:2',5,6,7,8 FROM dates UNION ALL
 SELECT d,'system',90,90,90,90 FROM dates`)
	if err != nil {
		t.Fatal(err)
	}

	for days, want := range map[string]int{"": 30, "0": 397, "100000": 366, "367": 366, "1": 1, "365": 365, "366": 366, "-1": -1} {
		resp := doReq(t, ts, http.MethodGet, "/api/daily?days="+days, nil)
		raw := body(t, resp)
		if want < 0 {
			if resp.StatusCode != 400 {
				t.Errorf("negative days: %d", resp.StatusCode)
			}
			continue
		}
		var data struct{ Days []map[string]any }
		if json.Unmarshal([]byte(raw), &data) != nil || len(data.Days) != want {
			t.Errorf("days=%s got %d rows, want %d", days, len(data.Days), want)
			continue
		}
		last := data.Days[want-1]

		if last["day"] != "2024-12-31" || last["rx"] != 6.0 || last["tx"] != 8.0 || last["rx_pkts"] != 10.0 || last["tx_pkts"] != 12.0 {
			t.Errorf("days=%s last=%v", days, last)
		}
	}
}
