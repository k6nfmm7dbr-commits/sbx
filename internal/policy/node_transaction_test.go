package policy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
)

const lifecycleNode = `[{"id":1,"type":"shadowsocks","port":31001}]`

func lifecyclePolicy(t *testing.T) (*Service, *Service, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	makePolicy := func() *Service {
		s := New(db.DB, dir, "")
		s.SetNFTApply(func(context.Context, string) error { return nil })
		return s
	}
	a, b := makePolicy(), makePolicy()
	conf := filepath.Join(dir, "sing-box.json")
	writeLifecycle(t, conf, `{"old":true}`)
	return a, b, conf
}
func writeLifecycle(t *testing.T, p, data string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestManagedStartupRequiresExplicitInventory(t *testing.T) {
	p, _, conf := lifecyclePolicy(t)
	ctx := context.Background()
	if err := p.EnforceStartup(ctx, conf); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing inventory: %v", err)
	}
	writeLifecycle(t, p.nodesFile, "[]")
	if err := p.EnforceStartup(ctx, conf); err != nil {
		t.Fatalf("explicit []: %v", err)
	}
}

func TestNodeTransactionDeleteRollbackRetainsPolicyRows(t *testing.T) {
	for _, successful := range []bool{false, true} {
		name := "rollback"
		if successful {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			panel, startup, conf := lifecyclePolicy(t)
			writeLifecycle(t, panel.nodesFile, lifecycleNode)
			want := Config{NodeID: "1", Paused: true, IPLimitEnabled: true, IPLimitMax: 2, RateLimitEnabled: true, RateLimitMbps: 5}
			if err := panel.UpsertConfig(ctx, want); err != nil {
				t.Fatal(err)
			}
			other := Config{NodeID: "99", Paused: true}
			if err := panel.UpsertConfig(ctx, other); err != nil {
				t.Fatal(err)
			}
			var restarts int
			restart := func(ctx context.Context) error {
				restarts++
				if err := startup.EnforceStartup(ctx, conf); err != nil {
					t.Fatalf("nested pre-start: %v", err)
				}
				if err := panel.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				got, err := panel.GetConfig(ctx, "1")
				if err != nil || got != want {
					t.Fatalf("candidate pruned policy: %+v, %v", got, err)
				}
				if !successful && restarts == 1 {
					return errors.New("injected restart failure")
				}
				return nil
			}
			err := panel.ApplyNodeFiles(ctx, conf, []byte("[]"), []byte(`{"new":true}`), restart)
			if successful != (err == nil) || panel.TransitionPending() {
				t.Fatalf("unexpected completion: %v, pending %v", err, panel.TransitionPending())
			}
			if err := panel.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := panel.GetConfig(ctx, "1")
			if err != nil {
				t.Fatal(err)
			}
			if unrelated, err := panel.GetConfig(ctx, "99"); err != nil || unrelated != other {
				t.Fatalf("unrelated policy changed: %+v %v", unrelated, err)
			}
			if (got == want) == successful {
				t.Fatalf("wrong post-completion policy: %+v", got)
			}
			if !successful {
				data, _ := os.ReadFile(panel.nodesFile)
				if string(data) != lifecycleNode || restarts != 2 {
					t.Fatalf("wrong rollback: nodes=%s restarts=%d", data, restarts)
				}
			}
		})
	}
}

func TestPendingJournalRejectsMixedPairAndKeepsUniqueBackup(t *testing.T) {
	ctx := context.Background()
	panel, startup, conf := lifecyclePolicy(t)
	writeLifecycle(t, panel.nodesFile, lifecycleNode)
	// Simulate an ambiguous guard apply. No official file changes, but startup
	// cannot accept the incomplete phase and another writer cannot overwrite it.
	panel.SetNFTApply(func(context.Context, string) error { return errors.New("injected apply interruption") })
	err := panel.ApplyNodeFiles(ctx, conf, []byte("[]"), []byte(`{"new":true}`), func(context.Context) error { return nil })
	if err == nil || !panel.TransitionPending() {
		t.Fatal("lost pending transaction")
	}
	j, _, err := panel.loadJournal(conf)
	if err != nil {
		t.Fatal(err)
	}
	writeLifecycle(t, panel.nodesFile, "[]")
	if err := startup.EnforceStartup(ctx, conf); !errors.Is(err, ErrTransitionPending) {
		t.Fatalf("accepted incomplete pair: %v", err)
	}
	if err := startup.ApplyNodeFiles(ctx, conf, []byte("[]"), nil, nil); !errors.Is(err, ErrTransitionPending) {
		t.Fatalf("overwrote pending transaction: %v", err)
	}
	j2, _, err := startup.loadJournal(conf)
	if err != nil || j2.Backup != j.Backup {
		t.Fatalf("backup not preserved: %v %v", j2, err)
	}
	if err := startup.RecoverNodeFiles(ctx, conf, true, func(context.Context) error { return nil }); err == nil {
		t.Fatal("wrong recovery kind accepted")
	}
	if err := startup.RecoverNodeFiles(ctx, conf, false, func(ctx context.Context) error { return startup.EnforceStartup(ctx, conf) }); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(panel.nodesFile)
	if string(data) != lifecycleNode || startup.TransitionPending() {
		t.Fatalf("recovery left state: %s", data)
	}
}

func TestPolicyWriterGenerationAndImmutableInputs(t *testing.T) {
	a, b, _ := lifecyclePolicy(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	writeLifecycle(t, a.nodesFile, lifecycleNode)
	want := Config{NodeID: "1", Paused: true}
	if err := a.UpsertConfig(ctx, want); err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	stub := func(_ context.Context, p string) error {
		if p == a.PolicyConfPath() || paths[p] {
			t.Errorf("mutable or reused nft input %s", p)
		}
		paths[p] = true
		data, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(data), PolicyTable) {
			t.Errorf("bad script: %v", err)
		}
		return nil
	}
	a.SetNFTApply(stub)
	b.SetNFTApply(stub)
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 {
		t.Fatalf("local dedup ignored foreign writer, got %d applies", len(paths))
	}
	lock, err := LockWriter(ctx, a.appDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	wait, stop := context.WithTimeout(ctx, 40*time.Millisecond)
	defer stop()
	if err := b.Reconcile(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second open lock bypassed writer: %v", err)
	}
}
