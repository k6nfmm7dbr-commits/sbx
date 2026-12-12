package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/connection"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

type degradedConnsSource struct{ st traffic.Status }

func (s degradedConnsSource) Snapshot() traffic.Status { return s.st }
func (s degradedConnsSource) StatusLite() traffic.Status {
	return traffic.Status{Version: s.st.Version}
}
func (degradedConnsSource) BackendName() string { return "nft" }

func TestStatsEndpointsReportDegradedConns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.json")
	writeTemp(t, path, `[{"id":1,"type":"vless","port":443}]`)
	lastTCP := 7
	for _, tc := range []struct {
		name  string
		conns map[string]connection.Conns
		total float64
		tcp   any
	}{
		{name: "unavailable"},
		{name: "stale", conns: map[string]connection.Conns{"1": {TCP: &lastTCP}}, total: 7, tcp: float64(7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := degradedConnsSource{traffic.Status{Conns: tc.conns, ConnsFailed: true, Version: 1}}
			ts, _, _ := newTestServer(t, "", src, path)
			for _, route := range []string{"/api/summary", "/api/live"} {
				resp := doReq(t, ts, http.MethodGet, route, nil)
				defer resp.Body.Close()
				var got struct {
					Healthy  bool             `json:"healthy"`
					Status   string           `json:"conns_status"`
					Total    *float64         `json:"conns_total"`
					UDPTotal *float64         `json:"conns_udp_total"`
					Nodes    []map[string]any `json:"nodes"`
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s status=%d", route, resp.StatusCode)
				}
				if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
					t.Fatal(err)
				}
				if !got.Healthy || got.Status != tc.name || got.Total == nil || *got.Total != tc.total ||
					got.UDPTotal == nil || *got.UDPTotal != 0 || len(got.Nodes) != 1 {
					t.Fatalf("%s unexpected response: %+v", route, got)
				}
				if tcp, ok := got.Nodes[0]["conns_tcp"]; !ok || tcp != tc.tcp {
					t.Fatalf("%s unexpected TCP count: %+v", route, got.Nodes[0])
				}
			}
		})
	}
}
