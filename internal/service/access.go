package service

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
)

// EnforceAccess is a mandatory sing-box pre-start gate for managed installs.
// Unlike panel liveness it must fail closed: no restricted listener may open
// when the source firewall failed to load. A crash marker requires manual repair
// rather than guessing which of two partially committed files is authoritative.
func EnforceAccess() error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	db, closeDB, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closeDB()
	p := policy.New(db.DB, config.AppDir(), policy.DefaultPolicyConf(config.AppDir()))
	p.SetNodesFile(cfg.NodesFile)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = p.EnforceStartup(ctx, nodes.NewStore().SBConf); err != nil {
		return fmt.Errorf("访问控制预启动检查失败，拒绝开启节点监听: %w", err)
	}

	return nil
}

// RecoverAccess is explicit: restore the selected backup, finish the exact
// ready pair, or adopt the staged duplicate-port repair. Never infer a backup
// or release isolation before checking policy and any required restart.
func RecoverAccess(kind string) error {
	if kind != "sources" && kind != "node" && kind != "finish" && kind != "forward" {
		return fmt.Errorf("用法: sbx-core recover-access sources|node|finish|forward（回滚仅来源/完整事务、完成已就绪配置、确认历史端口修复）")
	}
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	lock, err := nodes.Lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()

	db, closer, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closer()
	p := policy.New(db.DB, config.AppDir(), policy.DefaultPolicyConf(config.AppDir()))
	p.SetNodesFile(cfg.NodesFile)
	if kind == "forward" || kind == "finish" {
		if !p.HasNodeTransition() {
			return fmt.Errorf("没有可确认完成的节点事务，请勿手工删除隔离")
		}
		sbConf := nodes.NewStore().SBConf
		check := func(ctx context.Context) error {
			rc, _, detail := firewall.RunCmd(ctx, singBoxBinary(), "check", "-c", sbConf)
			if rc != 0 {
				return fmt.Errorf("候选配置未通过 sing-box check: %s", trimErr(detail))
			}
			return nil
		}
		if err := p.ResumeNodeFiles(ctx, sbConf, kind == "forward", check, restartSingBoxForNodeMutation); err != nil {
			return err
		}
		fmt.Println("已完成所选配置与访问规则，并解除该事务隔离")
		return nil
	}
	if p.HasNodeTransition() {
		if err := p.RecoverNodeFiles(ctx, nodes.NewStore().SBConf, kind == "sources", restartSingBoxForNodeMutation); err != nil {
			return err
		}
		fmt.Println("已恢复该事务备份与访问规则，并解除隔离")
		return nil
	}
	if !p.HasAccessTransition() {
		return fmt.Errorf("没有未完成的访问控制隔离事务")
	}
	if err = p.RestoreAccessTransition(ctx); err != nil {
		return err
	}
	nodeBackup := cfg.NodesFile + ".access-bak"
	if kind == "node" {
		nodeBackup = cfg.NodesFile + ".bak"
	}
	if _, err = nodes.LoadToolNodesStrict(nodeBackup); err != nil {
		return fmt.Errorf("恢复节点备份无效，隔离保持: %w", err)
	}
	content, err := os.ReadFile(nodeBackup)
	if err != nil {
		return err
	}
	sbConf := nodes.NewStore().SBConf
	confSource := sbConf
	if kind == "node" {
		confSource = sbConf + ".bak"
	}
	rc, _, detail := firewall.RunCmd(ctx, singBoxBinary(), "check", "-c", confSource)
	if rc != 0 {
		return fmt.Errorf("恢复配置未通过 sing-box check，隔离保持: %s", trimErr(detail))
	}
	if kind == "node" {
		conf, err := os.ReadFile(confSource)
		if err != nil {
			return err
		}
		if err = fsx.WriteFileAtomic(sbConf, conf, 0o600); err != nil {
			return err
		}
	}
	if err = fsx.WriteFileAtomic(cfg.NodesFile, content, 0o600); err != nil {
		return err
	}
	if err = p.EnforceStartup(ctx, sbConf); err != nil {
		return fmt.Errorf("恢复来源策略失败，隔离保持: %w", err)
	}
	if err = restartSingBoxForNodeMutation(ctx); err != nil {
		return fmt.Errorf("恢复节点重启失败，隔离保持: %w", err)
	}
	if err = p.EndAccessTransition(ctx); err != nil {
		return fmt.Errorf("恢复已生效，但旧版隔离清理失败，请重新核对并重试同一恢复类型: %w", err)
	}
	fmt.Println("已恢复备份配置与访问规则，并解除该事务隔离")
	return nil
}
