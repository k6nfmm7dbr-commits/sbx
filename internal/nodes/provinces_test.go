package nodes

import (
	"encoding/json"
	"os"
	"testing"
)

// TestCLIAddAndEditProvinces 覆盖 --provinces 的写入、规范化与清除。
func TestCLIAddAndEditProvinces(t *testing.T) {
	cli, store, _ := newTestCLI(t)

	if rc := cli.run([]string{"add", "shadowsocks", "--port", "8399",
		"--method", "2022-blake3-aes-128-gcm", "--password", "pw",
		"--provinces", "广东省,北京,广东"}); rc != 0 {
		t.Fatalf("add 失败: %s", cli.err())
	}
	if rc := cli.run([]string{"commit"}); rc != 0 {
		t.Fatalf("commit 失败: %s", cli.err())
	}
	list, err := LoadToolNodesStrict(store.NodesPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应创建 1 个节点, 实得 %d", len(list))
	}
	got := ProvincesOf(list[0])
	if len(got) != 2 || got[0] != "北京" || got[1] != "广东" {
		t.Fatalf("省份应规范化去重并按面板顺序, 实得 %#v", got)
	}

	// 改成单选（只剩一个省）
	if rc := cli.run([]string{"edit", "1", "--provinces", "上海"}); rc != 0 {
		t.Fatalf("edit 失败: %s", cli.err())
	}
	if rc := cli.run([]string{"commit"}); rc != 0 {
		t.Fatalf("commit 失败: %s", cli.err())
	}
	list, _ = LoadToolNodesStrict(store.NodesPath())
	if got := ProvincesOf(list[0]); len(got) != 1 || got[0] != "上海" {
		t.Fatalf("单选结果不正确: %#v", got)
	}

	// 空值解除限制，字段应从 nodes.json 中消失
	if rc := cli.run([]string{"edit", "1", "--provinces="}); rc != 0 {
		t.Fatalf("解除限制失败: %s", cli.err())
	}
	if rc := cli.run([]string{"commit"}); rc != 0 {
		t.Fatalf("commit 失败: %s", cli.err())
	}
	raw, err := os.ReadFile(store.NodesPath())
	if err != nil {
		t.Fatal(err)
	}
	var saved []map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, has := saved[0][ProvincesKey]; has {
		t.Fatalf("解除限制后不应保留字段: %s", raw)
	}
}

// TestCLIRejectsUnknownProvince 未知省份必须报错且不落盘。
func TestCLIRejectsUnknownProvince(t *testing.T) {
	cli, store, _ := newTestCLI(t)
	rc := cli.run([]string{"add", "shadowsocks", "--port", "8398",
		"--method", "2022-blake3-aes-128-gcm", "--password", "pw",
		"--provinces", "广东,火星"})
	if rc == 0 {
		t.Fatal("未知省份不应创建成功")
	}
	if raw, err := os.ReadFile(store.NodesPath()); err == nil && string(raw) != "[]" {
		t.Fatalf("失败时不应写入节点: %s", raw)
	}
}

// Malformed storage preserves restriction intent instead of becoming all-access.
func TestProvincesOfPreservesMalformedIntent(t *testing.T) {
	cases := []Node{
		{"provinces": nil}, {"provinces": "广东"}, {"provinces": 42},
		{"provinces": []any{1, true, nil}}, {"provinces": []any{""}},
		{"provinces": []any{"广东", 42}}, {"provinces": []any{"火星"}},
	}
	for i, n := range cases {
		if len(ProvincesOf(n)) == 0 || !HasProvinces(n) {
			t.Errorf("case %d lost restriction intent", i)
		}
	}
	for _, n := range []Node{{}, {"provinces": []any{}}, {"provinces": []string{}}} {
		if HasProvinces(n) {
			t.Fatal("missing/explicit empty array must remain unrestricted")
		}
	}
	n := Node{}
	SetProvinces(n, []string{"广东", "广东", ""})
	if got := ProvincesOf(n); len(got) != 2 || got[0] != "广东" || got[1] != "" {
		t.Fatalf("dedup must not hide invalid entries: %#v", got)
	}
	SetProvinces(n, nil)
	if _, has := n[ProvincesKey]; has {
		t.Fatal("empty list should delete field")
	}
}
