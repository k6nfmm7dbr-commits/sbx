package service

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

// RunNodeCLI is the managed entry point. Standalone edits stage and commit
// under one lock; the installer may stage and commit across commands only
// while its inherited node lock remains open.
func RunNodeCLI(args []string, stdout, stderr io.Writer) int {
	fail := func(err error) int { fmt.Fprintln(stderr, err); return 1 }
	store := nodes.NewStore()
	cfg, err := config.LoadStrict()
	if err != nil {
		return fail(err)
	}
	store.NodesFile = cfg.NodesFile
	cli := &nodes.CLI{Store: store, Stdout: stdout, Stderr: stderr}
	if len(args) == 0 {
		return cli.Run(args)
	}
	command := args[0]
	switch command {
	case "add", "add-batch", "remove", "remove-batch", "edit", "sync", "rulesets", "commit", "rollback":
	default:
		return cli.Run(args)
	}
	inherited, err := nodes.InheritedLock()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if !inherited {
		lock, err := nodes.Lock(ctx)
		if err != nil {
			return fail(err)
		}
		defer lock.Close()
	}
	// Check persistent state even on stage-only calls. Do not touch any artifact
	// left for recovery, nor generate candidates from a half-written pair.
	pending := policy.New(nil, store.AppDir, "")
	if pending.TransitionPending() {
		return fail(policy.ErrTransitionPending)
	}
	if command == "rollback" {
		return cli.RunUnlocked(args)
	}
	if command == "rulesets" {
		return cli.RunUnlocked(args)
	}
	if command == "commit" {
		if len(args) != 1 || !inherited {
			return fail(fmt.Errorf("node commit requires a candidate prepared under the inherited node transaction lock"))
		}
	} else {
		// A new stage replaces abandoned candidates, including after an interrupted
		// prepare. Never use a stale counterpart if a stage fails midway.
		if rc := cli.RunUnlocked([]string{"rollback"}); rc != 0 {
			return rc
		}
		if _, err = os.Stat(store.NodesPath()); err != nil {
			return fail(err)
		}
		if rc := cli.RunUnlocked(args); rc != 0 {
			_ = cli.RunUnlocked([]string{"rollback"})
			return rc
		}
		if inherited {
			return 0
		}
	}
	defer cli.RunUnlocked([]string{"rollback"})
	db, closer, err := openDB(cfg)
	if err != nil {
		return fail(err)
	}
	defer closer()
	p := policy.New(db.DB, store.AppDir, policy.DefaultPolicyConf(store.AppDir))
	p.SetNodesFile(cfg.NodesFile)
	if err = commitManagedCandidate(ctx, store, p); err != nil {
		return fail(err)
	}
	if command == "commit" {
		fmt.Fprintln(stdout, "ok")
	}
	return 0
}

func commitManagedCandidate(ctx context.Context, store *nodes.Store, p *policy.Service) error {
	candidate := store.SBConf + ".candidate"
	if err := nodes.SanitizeRouteFinal(candidate); err != nil {
		return fmt.Errorf("候选 sing-box 配置无效: %w", err)
	}
	if rc, _, detail := firewall.RunCmd(ctx, singBoxBinary(), "check", "-c", candidate); rc != 0 {
		return fmt.Errorf("sing-box 候选配置校验失败: %s", trimErr(detail))
	}
	conf, err := os.ReadFile(candidate)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(store.NodesPath() + ".candidate")
	if err != nil {
		return err
	}
	return p.ApplyNodeFiles(ctx, store.SBConf, data, conf, restartSingBoxForNodeMutation)
}
