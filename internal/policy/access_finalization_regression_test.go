package policy

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

const duplicatePorts = `[{"id":1,"type":"shadowsocks","port":31001},{"id":2,"type":"shadowsocks","port":31001}]`

func TestSuccessfulNodeFinalizationIgnoresRequestCancellation(t *testing.T) {
	for _, sourcesOnly := range []bool{false, true} {
		p, startup, conf := lifecyclePolicy(t)
		writeLifecycle(t, p.nodesFile, lifecycleNode)
		ctx, cancel := context.WithCancel(context.Background())
		var finalizations int
		p.SetNFTApply(func(ctx context.Context, script string) error {
			b, err := os.ReadFile(script)
			if err != nil {
				return err
			}
			if string(b) == clearGuardScript {
				if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
					t.Fatalf("unbounded or canceled finalization: %v", ctx.Err())
				}
				finalizations++
			}
			return nil
		})
		data := []byte(`[{"id":1,"type":"shadowsocks","port":31001,"provinces":["广东"]}]`)
		c := []byte(`{"candidate":true}`)
		restart := func(ctx context.Context) error {
			if err := startup.EnforceStartup(ctx, conf); err != nil {
				return err
			}
			cancel() // The restart succeeded; request cancellation must not undo it.
			return nil
		}
		if sourcesOnly {
			c, restart = nil, nil
			apply := p.nftApply
			p.SetNFTApply(func(ctx context.Context, path string) error {
				b, _ := os.ReadFile(path)
				err := apply(ctx, path)
				if strings.Contains(string(b), "table inet "+PolicyTable) {
					cancel()
				}
				return err
			})
		}
		err := p.ApplyNodeFiles(ctx, conf, data, c, restart)
		cancel()
		if err != nil || p.TransitionPending() || finalizations != 1 {
			t.Fatalf("sources-only %v: err %v, pending %v, ran %d finalizations", sourcesOnly, err, p.TransitionPending(), finalizations)
		}
	}
}

func TestFailedFinalizationResumesReadyPair(t *testing.T) {
	p, startup, conf := lifecyclePolicy(t)
	ctx := context.Background()
	writeLifecycle(t, p.nodesFile, lifecycleNode)
	p.SetNFTApply(func(_ context.Context, path string) error {
		b, _ := os.ReadFile(path)
		if string(b) == clearGuardScript {
			return errors.New("guard cleanup unavailable")
		}
		return nil
	})
	if err := p.ApplyNodeFiles(ctx, conf, []byte(lifecycleNode), []byte(`{"new":true}`), func(ctx context.Context) error {
		return startup.EnforceStartup(ctx, conf)
	}); !errors.Is(err, ErrFinalizationPending) || !p.HasNodeTransition() {
		t.Fatalf("cleanup must be recoverable instead of being treated as failed apply: %v", err)
	}
	if err := startup.ResumeNodeFiles(ctx, conf, false, func(context.Context) error { return nil }, func(ctx context.Context) error {
		return p.EnforceStartup(ctx, conf)
	}); err != nil || p.TransitionPending() {
		t.Fatalf("could not finish ready pair: %v", err)
	}
}

func TestDuplicatePortRepairRemainsGuardedUntilValidatedForward(t *testing.T) {
	p, startup, conf := lifecyclePolicy(t)
	ctx := context.Background()
	writeLifecycle(t, p.nodesFile, duplicatePorts)
	if err := p.ApplyNodeFiles(ctx, conf, []byte(lifecycleNode), []byte(`{"repaired":true}`), func(context.Context) error {
		return errors.New("restart unavailable")
	}); err == nil || !p.HasNodeTransition() {
		t.Fatalf("expected retained guarded candidate: %v", err)
	}
	if err := startup.RecoverNodeFiles(ctx, conf, false, func(context.Context) error {
		t.Fatal("must not restart with duplicate ports")
		return nil
	}); err == nil {
		t.Fatal("accepted strict-invalid rollback")
	}
	if err := startup.ResumeNodeFiles(ctx, conf, true, func(context.Context) error {
		return errors.New("validator temporarily unavailable")
	}, nil); err == nil || !p.HasNodeTransition() {
		t.Fatalf("failed validation cleared journal: %v", err)
	}
	if err := startup.EnforceStartup(ctx, conf); !errors.Is(err, ErrTransitionPending) {
		t.Fatalf("startup permitted non-ready repair: %v", err)
	}
	if err := startup.ResumeNodeFiles(ctx, conf, true, func(context.Context) error { return nil }, func(ctx context.Context) error {
		return p.EnforceStartup(ctx, conf)
	}); err != nil || p.TransitionPending() {
		t.Fatalf("validated forward recovery failed: %v", err)
	}
	if b, err := os.ReadFile(p.nodesFile); err != nil || string(b) != lifecycleNode {
		t.Fatalf("wrong forward pair: %s %v", b, err)
	}
}
