package api

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

// TestProvincesEndpoint 返回完整、去重、有序的省级名单。
func TestProvincesEndpoint(t *testing.T) {
	ts, _, _, _, _ := newNodeCRUDTestServer(t)
	code, body := doJSON(t, ts, http.MethodGet, "/api/provinces", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/provinces = %d, want 200", code)
	}
	raw, ok := body["provinces"].([]any)
	if !ok || len(raw) != 34 {
		t.Fatalf("应返回 34 个省级行政区, 实得 %#v", body["provinces"])
	}
	seen := map[string]bool{}
	for _, v := range raw {
		s, ok := v.(string)
		if !ok || s == "" {
			t.Fatalf("省份名单含非法项: %#v", v)
		}
		if seen[s] {
			t.Fatalf("省份重复: %s", s)
		}
		seen[s] = true
	}
	if !seen["广东"] || !seen["北京"] || !seen["新疆"] {
		t.Fatalf("省份名单缺项: %v", seen)
	}
}

// TestCreateNodeWithProvinces 覆盖：全称规范化、落盘、DTO 回显。
func TestCreateNodeWithProvinces(t *testing.T) {
	ts, nodesFile, _, _, _ := newNodeCRUDTestServer(t)
	code, body := doJSON(t, ts, http.MethodPost, "/api/nodes",
		`{"type":"shadowsocks","port":31001,"provinces":["广东省","北京"]}`)
	if code != http.StatusOK {
		t.Fatalf("创建带省份限制的节点失败: %d %v", code, body)
	}
	node, _ := body["node"].(map[string]any)
	provs, _ := node["provinces"].([]any)
	if len(provs) != 2 || provs[0] != "北京" || provs[1] != "广东" {
		t.Fatalf("省份应被规范化为短名并按面板顺序返回, 实得 %#v", node["provinces"])
	}

	// 落盘形状：nodes.json 里存短名，且没有多余字段。
	raw, err := os.ReadFile(nodesFile)
	if err != nil {
		t.Fatal(err)
	}
	var saved []map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	got, _ := saved[0]["provinces"].([]any)
	if len(got) != 2 || got[0] != "北京" || got[1] != "广东" {
		t.Fatalf("nodes.json 省份落盘不正确: %#v", saved[0]["provinces"])
	}
}

// TestCreateNodeRejectsUnknownProvince 未知省份必须 400，绝不静默丢弃。
func TestCreateNodeRejectsUnknownProvince(t *testing.T) {
	ts, nodesFile, restarts, _, _ := newNodeCRUDTestServer(t)
	code, body := doJSON(t, ts, http.MethodPost, "/api/nodes",
		`{"type":"shadowsocks","port":31002,"provinces":["广东","火星"]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("未知省份应 400, 实得 %d %v", code, body)
	}
	if *restarts != 0 {
		t.Fatal("校验失败不应触发节点变更")
	}
	raw, _ := os.ReadFile(nodesFile)
	if string(raw) != "[]" {
		t.Fatalf("校验失败不应写 nodes.json: %s", raw)
	}
}

// TestEditNodeProvincesAndClear 覆盖修改与「传空数组解除限制」。
func TestEditNodeProvincesAndClear(t *testing.T) {
	ts, nodesFile, _, _, _ := newNodeCRUDTestServer(t)
	code, body := doJSON(t, ts, http.MethodPost, "/api/nodes",
		`{"type":"shadowsocks","port":31003,"provinces":["广东"]}`)
	if code != http.StatusOK {
		t.Fatalf("创建失败: %d %v", code, body)
	}
	node, _ := body["node"].(map[string]any)
	id := int64(node["id"].(float64))
	idStr := jsonNumber(id)

	// 改成多选
	code, body = doJSON(t, ts, http.MethodPut, "/api/nodes/"+idStr,
		`{"provinces":["广东","广西","海南"]}`)
	if code != http.StatusOK {
		t.Fatalf("修改省份失败: %d %v", code, body)
	}
	node, _ = body["node"].(map[string]any)
	if provs, _ := node["provinces"].([]any); len(provs) != 3 {
		t.Fatalf("修改后应有 3 个省, 实得 %#v", node["provinces"])
	}

	// 空数组解除限制
	code, body = doJSON(t, ts, http.MethodPut, "/api/nodes/"+idStr, `{"provinces":[]}`)
	if code != http.StatusOK {
		t.Fatalf("解除省份限制失败: %d %v", code, body)
	}
	node, _ = body["node"].(map[string]any)
	if _, has := node["provinces"]; has {
		t.Fatalf("解除限制后 DTO 不应再带 provinces: %#v", node)
	}
	raw, _ := os.ReadFile(nodesFile)
	var saved []map[string]any
	_ = json.Unmarshal(raw, &saved)
	if _, has := saved[0]["provinces"]; has {
		t.Fatalf("解除限制后 nodes.json 不应保留字段: %s", raw)
	}
}

// TestEditNodeUnknownProvinceKeepsOriginal 非法输入不得改动已有配置。
func TestEditNodeUnknownProvinceKeepsOriginal(t *testing.T) {
	ts, _, _, _, _ := newNodeCRUDTestServer(t)
	_, body := doJSON(t, ts, http.MethodPost, "/api/nodes",
		`{"type":"shadowsocks","port":31004,"provinces":["广东"]}`)
	node, _ := body["node"].(map[string]any)
	idStr := jsonNumber(int64(node["id"].(float64)))

	code, _ := doJSON(t, ts, http.MethodPut, "/api/nodes/"+idStr, `{"provinces":[" Atlantis"]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("未知省份应 400, 实得 %d", code)
	}
	_, body = doJSON(t, ts, http.MethodGet, "/api/nodes", "")
	nodes, _ := body["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("节点数异常: %#v", body)
	}
	kept, _ := nodes[0].(map[string]any)
	if provs, _ := kept["provinces"].([]any); len(provs) != 1 || provs[0] != "广东" {
		t.Fatalf("非法输入不应改写原配置: %#v", kept["provinces"])
	}
}

// jsonNumber 把 int64 转成请求路径里的十进制串。
func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
