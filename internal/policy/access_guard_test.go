package policy

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestAccessTransitionGuardsOldAndNewRestrictedPorts(t *testing.T) {
	s := newTestService(t)
	var scripts []string
	s.SetNFTApply(func(_ context.Context, path string) error {
		b, e := os.ReadFile(path)
		scripts = append(scripts, string(b))
		return e
	})
	old := []nodes.Node{{"id": json.Number("1"), "type": "shadowsocks", "port": json.Number("32001"), "provinces": []any{"广东"}}}
	next := []nodes.Node{{"id": json.Number("1"), "type": "shadowsocks", "port": json.Number("32002"), "provinces": []any{"北京"}}}
	installed, err := s.BeginAccessTransition(context.Background(), old, next)
	if err != nil || !installed {
		t.Fatalf("guard %v %v", installed, err)
	}
	if !s.HasAccessTransition() {
		t.Fatal("missing recovery marker")
	}
	for _, part := range []string{"32001, 32002", "hook input priority 190", "hook output priority 190", "tcp dport @ports drop", "udp sport @ports drop"} {
		if !strings.Contains(scripts[0], part) {
			t.Fatalf("missing %q", part)
		}
	}
	if err := s.EndAccessTransition(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.HasAccessTransition() {
		t.Fatal("guard marker left after success")
	}
	if len(scripts) != 2 || !strings.Contains(scripts[1], "delete table inet "+AccessGuardTable) {
		t.Fatal("guard not cleared")
	}
}

func TestAccessTransitionUnrestrictedUnchangedDoesNotTouchNFT(t *testing.T) {
	s := newTestService(t)
	called := false
	s.SetNFTApply(func(context.Context, string) error { called = true; return nil })
	list := []nodes.Node{{"id": json.Number("1"), "type": "shadowsocks", "port": json.Number("32001")}}
	guarded, err := s.BeginAccessTransition(context.Background(), list, list)
	if err != nil || guarded || called {
		t.Fatalf("unrelated change touched guard: %v %v %v", guarded, called, err)
	}
}

func TestAccessTransitionCannotOverwritePendingGuard(t *testing.T) {
	s := newTestService(t)
	s.SetNFTApply(func(context.Context, string) error { return nil })
	old := []nodes.Node{{"id": json.Number("1"), "type": "shadowsocks", "port": json.Number("32001")}}
	next := []nodes.Node{{"id": json.Number("1"), "type": "shadowsocks", "port": json.Number("32001"), "provinces": []any{"广东"}}}
	if ok, e := s.BeginAccessTransition(context.Background(), old, next); e != nil || !ok {
		t.Fatal(ok, e)
	}
	before, _ := os.ReadFile(s.accessGuardPath())
	other := []nodes.Node{{"id": json.Number("2"), "type": "shadowsocks", "port": json.Number("32002"), "provinces": []any{"北京"}}}
	if _, err := s.BeginAccessTransition(context.Background(), nil, other); err == nil {
		t.Fatal("overwrote pending transition")
	}
	after, _ := os.ReadFile(s.accessGuardPath())
	if string(before) != string(after) {
		t.Fatal("pending guard changed")
	}
}
