package policy

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// TestProvinceRestrictionAppliedToNFT 端到端：节点带省份白名单 → reconcile
// 生成的策略脚本包含该节点的 allow set 与 drop 规则，且集合内容来自真实数据。
func TestProvinceRestrictionAppliedToNFT(t *testing.T) {
	var scripts []string
	s := newTestService(t)
	s.SetNFTApply(func(_ context.Context, p string) error {
		b, _ := os.ReadFile(p)
		scripts = append(scripts, string(b))
		return nil
	})
	seedNode(t, s, 1, "vless", 443)

	ctx := context.Background()
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(scripts) > 0 && strings.Contains(scripts[len(scripts)-1], "prov_") {
		t.Fatalf("未配省份时不应生成 prov 规则: %v", scripts)
	}

	// 给节点加省份限制（直接改 nodes.json，模拟 CLI/API 写入后的文件状态）。
	path := s.nodesPath()
	list, err := nodes.LoadToolNodesStrict(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range list {
		nodes.SetProvinces(list[i], []string{"广东"})
	}
	if err := nodes.SaveNodesFile(path, list); err != nil {
		t.Fatal(err)
	}

	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	last := scripts[len(scripts)-1]
	for _, want := range []string{
		"set prov_1_v4",
		"tcp dport 443 ip saddr != @prov_1_v4 drop",
		"udp dport 443 ip saddr != @prov_1_v4 drop",
		"tcp dport 443 ip6 saddr != @prov_1_v6 drop",
	} {
		if !strings.Contains(last, want) {
			t.Fatalf("策略脚本缺少 %q:\n%s", want, last)
		}
	}
	// 集合必须非空：广东有实际 IPv4 段。
	if strings.Contains(last, "set prov_1_v4 {\n        type ipv4_addr\n    }") {
		t.Fatal("广东的 v4 集合不应为空")
	}

	// 解除限制后规则必须消失（不能残留旧集合继续拦截）。
	list, err = nodes.LoadToolNodesStrict(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range list {
		nodes.SetProvinces(list[i], nil)
	}
	if err := nodes.SaveNodesFile(path, list); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scripts[len(scripts)-1], "prov_1") {
		t.Fatalf("解除限制后仍残留省份规则:\n%s", scripts[len(scripts)-1])
	}
}

// TestProvinceChangeTriggersReapply 省份变化必须立即重写 nft，
// 不能被「IP allow set 内容变化」的节流窗口吞掉。
func TestProvinceChangeTriggersReapply(t *testing.T) {
	var scripts []string
	s := newTestService(t)
	s.SetNFTApply(func(_ context.Context, p string) error {
		b, _ := os.ReadFile(p)
		scripts = append(scripts, string(b))
		return nil
	})
	// 打开节流：只允许「IP allow set 内容变化」被合并。
	s.enforceMinInterval = 3600e9 // 1 小时（time.Duration 单位 ns）

	path := s.nodesPath()
	list := []nodes.Node{{"id": json.Number("1"), "type": "vless", "port": json.Number("443")}}
	if err := nodes.SaveNodesFile(path, list); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	base := len(scripts)

	list[0]["provinces"] = []any{"广东"}
	if err := nodes.SaveNodesFile(path, list); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != base+1 {
		t.Fatalf("省份变化应立即触发一次改写, 实际新增 %d 次", len(scripts)-base)
	}
	if !strings.Contains(scripts[len(scripts)-1], "prov_1_v4") {
		t.Fatalf("改写后的脚本缺少省份规则:\n%s", scripts[len(scripts)-1])
	}
}
