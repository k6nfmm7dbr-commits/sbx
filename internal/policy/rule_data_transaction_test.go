package policy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuleDataTransactionRestoresFilesAndAbsence(t *testing.T) {
	panel, startup, conf := lifecyclePolicy(t)
	writeLifecycle(t, panel.nodesFile, lifecycleNode)
	old := filepath.Join(panel.appDir, "old-rule")
	fresh := filepath.Join(panel.appDir, "new-rule")
	writeLifecycle(t, old, "before")
	ctx := context.Background()
	checkErr := errors.New("candidate rejected")
	files := []DataFile{{Path: old, Absent: true}, {Path: fresh, Data: []byte("candidate")}}
	err := panel.ApplyDataFiles(ctx, conf, []byte(lifecycleNode), nil, files, func(context.Context) error {
		if got, e := os.ReadFile(fresh); e != nil || string(got) != "candidate" {
			t.Fatalf("validate staged data: %q %v", got, e)
		}
		if _, e := os.Stat(old); !os.IsNotExist(e) {
			t.Fatalf("file not removed before validation: %v", e)
		}
		return checkErr
	}, nil)
	if !errors.Is(err, checkErr) || panel.HasNodeTransition() {
		t.Fatalf("validation rollback: %v", err)
	}
	if got, e := os.ReadFile(old); e != nil || string(got) != "before" {
		t.Fatalf("restored data: %q %v", got, e)
	}
	if _, e := os.Stat(fresh); !os.IsNotExist(e) {
		t.Fatalf("new file not removed on rollback: %v", e)
	}
	if e := startup.EnforceStartup(ctx, conf); e != nil {
		t.Fatal(e)
	}
	if e := panel.ApplyDataFiles(ctx, conf, []byte(lifecycleNode), nil, files, nil, nil); e != nil {
		t.Fatal(e)
	}
	if got, e := os.ReadFile(fresh); e != nil || string(got) != "candidate" {
		t.Fatalf("active data: %q %v", got, e)
	}
	if _, e := os.Stat(old); !os.IsNotExist(e) {
		t.Fatalf("old file persists: %v", e)
	}
}

func TestRuleDataStartupRejectsChangedCandidate(t *testing.T) {
	panel, startup, conf := lifecyclePolicy(t)
	writeLifecycle(t, panel.nodesFile, lifecycleNode)
	path := filepath.Join(panel.appDir, "rule-data")
	writeLifecycle(t, path, "old")
	restarts := 0
	restart := func(ctx context.Context) error {
		restarts++
		if restarts == 1 {
			writeLifecycle(t, path, "unexpected")
			e := startup.EnforceStartup(ctx, conf)
			if e == nil || !strings.Contains(e.Error(), "does not match") {
				t.Fatalf("startup did not reject mixed data: %v", e)
			}
			return e
		}
		return startup.EnforceStartup(ctx, conf)
	}
	err := panel.ApplyDataFiles(context.Background(), conf, []byte(lifecycleNode), []byte(`{"new":true}`), []DataFile{{Path: path, Data: []byte("new")}}, nil, restart)
	if err == nil || restarts != 2 || panel.HasNodeTransition() {
		t.Fatalf("expected successful rollback, got %v (%d restarts)", err, restarts)
	}
	if got, e := os.ReadFile(path); e != nil || string(got) != "old" {
		t.Fatalf("restored data: %q %v", got, e)
	}
}

func TestRuleDataRejectsSymlinkBeforeJournal(t *testing.T) {
	panel, _, conf := lifecyclePolicy(t)
	writeLifecycle(t, panel.nodesFile, lifecycleNode)
	path := filepath.Join(panel.appDir, "linked-rule")
	target := filepath.Join(panel.appDir, "operator-rule")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	for _, exists := range []bool{false, true} {
		if exists {
			writeLifecycle(t, target, "old")
		}
		files := []DataFile{{Path: path, Data: []byte("new")}}
		err := panel.ApplyDataFiles(context.Background(), conf, []byte(lifecycleNode), nil, files, nil, nil)
		if err == nil || panel.HasNodeTransition() {
			t.Fatalf("expected preflight failure, got %v", err)
		}
		if got, err := os.Readlink(path); err != nil || got != target {
			t.Fatalf("link lost: %q %v", got, err)
		}
	}
}
