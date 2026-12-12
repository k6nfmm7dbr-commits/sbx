package nodes

import (
	"os"
	"strings"
	"testing"
)

func TestCLIExplicitAccessAndUnrelatedEdit(t *testing.T) {
	cli, store, _ := newTestCLI(t)
	access := `{"services":{"mode":"all","selected":[],"dns":false,"probes":false},"sources":{"mode":"allowlist","provinces":["广东省"]}}`
	if rc := cli.Run([]string{"add", "shadowsocks", "--port=32401", "--password=test-only", "--access=" + access}); rc != 0 {
		t.Fatalf("add: %s", cli.err())
	}
	if rc := cli.Run([]string{"commit"}); rc != 0 {
		t.Fatal(rc)
	}
	if rc := cli.Run([]string{"edit", "1", "--port=32402"}); rc != 0 {
		t.Fatal(rc)
	}
	if rc := cli.Run([]string{"commit"}); rc != 0 {
		t.Fatal(rc)
	}
	list, err := LoadToolNodesStrict(store.NodesPath())
	if err != nil {
		t.Fatal(err)
	}
	a := AccessOf(list[0])
	if a.Sources.Mode != "allowlist" || len(a.Sources.Provinces) != 1 || a.Services.DNS || a.Services.Probes {
		t.Fatalf("unrelated edit lost access: %#v", a)
	}
	data, _ := os.ReadFile(store.NodesPath())
	if strings.Contains(string(data), `"access":`) {
		t.Fatal("persisted duplicate policy")
	}
	if rc := cli.Run([]string{"edit", "1", "--access=" + access, "--provinces="}); rc == 0 {
		t.Fatal("ambiguous legacy flags accepted")
	}
}
