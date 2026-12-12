package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeShareOfflineExport(t *testing.T) {
	_, nodesFile, restarts, applies, srv := newNodeCRUDTestServer(t)
	state := filepath.Join(filepath.Dir(nodesFile), "state.json")
	writeTemp(t, state, `{"host":"share.example","host6":"[2001:db8::8]","token":"state-token-marker"}`)
	writeTemp(t, nodesFile, `[
	  {"id":1,"name":"测试节点","type":"anytls","port":8443,"sni":"sni.example","password":"only-selected-password",
	   "cert":"/secret/certificate-marker","key":"/secret/key-marker","private_key":"private-key-marker",
	   "log":"log-file-marker","panel_token":"panel-token-marker"},
	  {"id":2,"type":"snell","port":8444,"version":6,"psk":"other-node-psk"}
	]`)
	get := func(path string, cookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://panel.local"+path, nil)
		if cookie {
			r.AddCookie(&http.Cookie{Name: "sbx_token", Value: testToken})
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	const path = "/api/nodes/1/links"
	for _, p := range []string{path, path + "?token=" + testToken} {
		if w := get(p, false); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "only-selected-password") {
			t.Fatalf("unauthenticated share returned status %d or disclosed the node", w.Code)
		}
	}
	w := get(path, true)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("unexpected share status or headers: %d", w.Code)
	}
	for _, forbidden := range []string{testToken, "state-token-marker", "panel-token-marker", "certificate-marker", "key-marker", "log-file-marker", "other-node-psk"} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatal("share returned unrelated sensitive data")
		}
	}
	var share nodeLinksResponse
	if err := json.Unmarshal(w.Body.Bytes(), &share); err != nil {
		t.Fatal(err)
	}
	if share.ID != 1 || !strings.Contains(share.IPv4, "@share.example:8443") || !strings.Contains(share.IPv6, "@[2001:db8::8]:8443") ||
		share.SingBox == nil || share.SingBox.IPv4 == nil || share.SingBox.IPv6 == nil {
		t.Fatal("share omitted a URI or config from the selected node")
	}
	for server, cfg := range map[string]*singleNodeConfig{"share.example": share.SingBox.IPv4, "2001:db8::8": share.SingBox.IPv6} {
		out := cfg.Outbounds[0]
		if out["server"] != server || out["server_port"] != float64(8443) || out["type"] != "anytls" || out["password"] != "only-selected-password" {
			t.Fatal("config did not match the selected endpoint")
		}
	}
	w = get("/api/nodes/2/links", true)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"sing_box"`) || !strings.Contains(w.Body.String(), `"surge"`) {
		t.Fatal("Snell should have its existing shares but no sing-box export")
	}

	writeTemp(t, state, `{"host6":"2001:db8::8"}`)
	w = get(path, true)
	share = nodeLinksResponse{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &share) != nil || !strings.Contains(share.IPv4, "SERVER_IP") ||
		share.SingBox == nil || share.SingBox.IPv4 != nil || share.SingBox.IPv6 == nil {
		t.Fatal("placeholder should not produce a config or suppress usable IPv6")
	}
	writeTemp(t, nodesFile, `[{"id":1,"type":"anytls","port":"corrupt-marker"}]`)
	w = get(path, true)
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "corrupt-marker") || strings.Contains(w.Body.String(), `"sing_box"`) {
		t.Fatal("corrupt node store did not fail closed")
	}
	if *restarts != 0 || *applies != 0 {
		t.Fatal("sharing must not apply or restart anything")
	}
}
