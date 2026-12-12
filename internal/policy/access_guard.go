package policy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

const AccessGuardTable = "sbx_access_guard"

func (s *Service) accessGuardPath() string { return filepath.Join(s.appDir, "access-transition.nft") }

// BeginAccessTransition temporarily closes BOTH old and new restricted ports.
// It is called while the shared node transaction lock is held, before either
// config file is committed. Reconcile touches only sbx_policy and cannot remove
// this independent guard. A crash leaves the guard and marker for startup recovery.
func (s *Service) BeginAccessTransition(ctx context.Context, before, after []nodes.Node) (installed bool, err error) {
	err = s.withWriter(ctx, func() error { installed, err = s.beginAccessTransition(ctx, before, after); return err })
	return installed, err
}

func (s *Service) beginAccessTransition(ctx context.Context, before, after []nodes.Node) (bool, error) {
	if s.HasAccessTransition() {
		return false, fmt.Errorf("存在未完成的访问控制变更，隔离守卫仍在；请先恢复事务后再修改节点")
	}
	old := map[string]nodes.Node{}
	next := map[string]nodes.Node{}
	for _, n := range before {
		old[nodes.IDString(n)] = n
	}
	for _, n := range after {
		next[nodes.IDString(n)] = n
	}
	ports := map[int64]bool{}
	restricted := func(n nodes.Node) bool {
		if n == nil {
			return false
		}
		a := nodes.AccessOf(n)
		return a.Services.Mode == "allowlist" || a.Sources.Mode == "allowlist"
	}
	for id, n := range old {
		newer := next[id]
		if !restricted(n) && !restricted(newer) {
			continue
		}
		if newer != nil && reflect.DeepEqual(nodes.AccessOf(n), nodes.AccessOf(newer)) && nodes.Str(n, "port") == nodes.Str(newer, "port") {
			continue
		}
		for _, r := range nodes.ParsePorts(n) {
			for p := r[0]; p <= r[1]; p++ {
				ports[p] = true
			}
		}
		if newer != nil {
			for _, r := range nodes.ParsePorts(newer) {
				for p := r[0]; p <= r[1]; p++ {
					ports[p] = true
				}
			}
		}
	}
	for id, n := range next {
		if old[id] != nil || !restricted(n) {
			continue
		}
		for _, r := range nodes.ParsePorts(n) {
			for p := r[0]; p <= r[1]; p++ {
				ports[p] = true
			}
		}
	}
	script := guardScript(ports)
	if script == "" {
		return false, nil
	}
	if err := fsx.WriteFileAtomic(s.accessGuardPath(), []byte(script), 0600); err != nil {
		return false, err
	}
	if err := s.applyPrivateScript(ctx, script); err != nil {
		return false, fmt.Errorf("无法安装访问控制变更守卫: %w", err)
	}
	return true, nil
}

func guardScript(ports map[int64]bool) string {
	if len(ports) == 0 {
		return ""
	}
	ordered := make([]int, 0, len(ports))
	for p := range ports {
		ordered = append(ordered, int(p))
	}
	sort.Ints(ordered)
	names := []string{}
	for _, p := range ordered {
		names = append(names, fmt.Sprint(p))
	}
	portList := strings.Join(names, ", ")
	return fmt.Sprintf("table inet %s\ndelete table inet %s\ntable inet %s {\n set ports { type inet_service; elements = { %s }; }\n chain input_guard { type filter hook input priority 190; policy accept; tcp dport @ports drop; udp dport @ports drop; }\n chain output_guard { type filter hook output priority 190; policy accept; tcp sport @ports drop; udp sport @ports drop; }\n}\n", AccessGuardTable, AccessGuardTable, AccessGuardTable, portList)
}

func (s *Service) applyAccessScript(ctx context.Context, path string) error {
	if s.nftApply != nil {
		return s.nftApply(ctx, path)
	}
	rc, _, stderr := firewall.RunCmd(ctx, "nft", "-f", path)
	if rc != 0 {
		return fmt.Errorf("nft access guard: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// RestoreAccessTransition reapplies a persisted guard after reboot before any
// managed listener starts. It never removes isolation or chooses a config pair.
func (s *Service) RestoreAccessTransition(ctx context.Context) error {
	return s.withWriter(ctx, func() error { return s.restoreAccessTransition(ctx) })
}

func (s *Service) restoreAccessTransition(ctx context.Context) error {
	if !s.HasAccessTransition() {
		return nil
	}
	data, err := os.ReadFile(s.accessGuardPath())
	if err != nil {
		return err
	}
	return s.applyPrivateScript(ctx, string(data))
}

func (s *Service) HasAccessTransition() bool {
	_, err := os.Stat(s.accessGuardPath())
	// Only confirmed absence is safe. Permission/I/O errors must block a new
	// mutation rather than silently treating an unknown transition as completed.
	return !os.IsNotExist(err)
}

// EndAccessTransition must only run after BOTH policy application and sing-box
// restart (or a complete rollback) have succeeded. A marker cleanup error after
// kernel removal is an uncertain cleanup, not permission to roll back unguarded.
const clearGuardScript = "table inet " + AccessGuardTable + "\ndelete table inet " + AccessGuardTable + "\n"

func (s *Service) EndAccessTransition(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizationTimeout)
	defer cancel()
	return s.withWriter(ctx, func() error {
		if !s.HasAccessTransition() {
			return nil
		}
		if err := s.applyPrivateScript(ctx, clearGuardScript); err != nil {
			return err
		}
		return fsx.RemoveDurable(s.accessGuardPath())
	})
}
