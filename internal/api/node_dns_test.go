package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestPanelNodeDNSCRUDAndRollback(t *testing.T) {
	ts, nodesFile, _, _, srv := newNodeCRUDTestServer(t)
	conf := os.Getenv("SBX_SB_CONF")
	binary := os.Getenv("SBX_SB_BIN")
	const endpoint = "https://dns.google/dns-query"
	const replacement = "https://cloudflare-dns.com/dns-query"
	read := func(p string) []byte {
		t.Helper()
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	request := func(method, path, body string, want int) map[string]any {
		t.Helper()
		code, resp := doJSON(t, ts, method, path, body)
		if code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%v", method, path, code, want, resp)
		}
		return resp
	}
	assertDTO := func(resp map[string]any, want string) {
		t.Helper()
		if resp == nil || resp["node_dns"] != want {
			t.Fatalf("node_dns DTO = %#v, want %q", resp, want)
		}
	}
	assertCleanPair := func(oldNodes, oldConf []byte) {
		t.Helper()
		if !bytes.Equal(oldNodes, read(nodesFile)) || !bytes.Equal(oldConf, read(conf)) {
			t.Fatal("live node/config pair changed on rejected mutation")
		}
		for _, p := range []string{nodesFile, conf} {
			if _, err := os.Stat(p + ".candidate"); !os.IsNotExist(err) {
				t.Fatalf("candidate not cleaned up: %s (%v)", p, err)
			}
		}
	}
	for _, value := range []string{`null`, `0`, `false`, `[]`, `{}`, `"http://dns.google"`, `"udp://1.1.1.1"`, `"https://127.0.0.1"`} {
		oldNodes, oldConf := read(nodesFile), read(conf)
		request(http.MethodPost, "/api/nodes", fmt.Sprintf(`{"type":"shadowsocks","port":32101,"node_dns":%s}`, value), http.StatusBadRequest)
		assertCleanPair(oldNodes, oldConf)
	}
	created := request(http.MethodPost, "/api/nodes", fmt.Sprintf(`{"type":"shadowsocks","port":32101,"node_dns":%q}`, endpoint), http.StatusOK)
	assertDTO(created["node"].(map[string]any), endpoint)
	inherited := request(http.MethodPost, "/api/nodes", `{"type":"shadowsocks","port":32103}`, http.StatusOK)
	assertDTO(inherited["node"].(map[string]any), "")
	assertDTO(request(http.MethodPut, "/api/nodes/1", `{"port":32102}`, http.StatusOK)["node"].(map[string]any), endpoint)
	listed := request(http.MethodGet, "/api/nodes", "", http.StatusOK)
	assertDTO(listed["nodes"].([]any)[0].(map[string]any), endpoint)
	oldNodes, oldConf := read(nodesFile), read(conf)
	if !strings.Contains(string(oldNodes), endpoint) || !strings.Contains(string(oldConf), "sbx-node-dns-1") {
		t.Fatal("node DNS not persisted in node/config pair")
	}
	request(http.MethodPut, "/api/nodes/1", `{"node_dns":null}`, http.StatusBadRequest)
	assertCleanPair(oldNodes, oldConf)
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"node_dns":%q}`, replacement)
	request(http.MethodPut, "/api/nodes/1", body, http.StatusUnprocessableEntity)
	assertCleanPair(oldNodes, oldConf)
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	restarts := 0
	srv.SetNodeMutationHooks(func(context.Context) error {
		restarts++
		if restarts == 1 {
			return errors.New("simulated restart failure")
		}
		return nil
	}, func(context.Context) error { return nil })
	request(http.MethodPut, "/api/nodes/1", body, http.StatusUnprocessableEntity)
	assertCleanPair(oldNodes, oldConf)
	if restarts != 2 {
		t.Fatalf("expected failed restart and restored config restart, got %d", restarts)
	}
	assertDTO(request(http.MethodPut, "/api/nodes/1", body, http.StatusOK)["node"].(map[string]any), replacement)
	assertDTO(request(http.MethodPut, "/api/nodes/1", `{"node_dns":""}`, http.StatusOK)["node"].(map[string]any), "")
	if strings.Contains(string(read(nodesFile)), "node_dns") || strings.Contains(string(read(conf)), "sbx-node-dns-") {
		t.Fatal("clear left persisted DNS or generated artifacts")
	}
	assertDTO(request(http.MethodPut, "/api/nodes/1", `{"node_dns":""}`, http.StatusOK)["node"].(map[string]any), "")
	request(http.MethodPut, "/api/nodes/1", body, http.StatusOK)
	request(http.MethodDelete, "/api/nodes/1", "", http.StatusOK)
	if strings.Contains(string(read(conf)), "sbx-node-dns-") {
		t.Fatal("delete left generated DNS artifacts")
	}
}
