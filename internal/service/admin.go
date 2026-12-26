package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

func openDB(cfg *config.Config) (*database.DB, func(), error) {
	db, err := database.Open(cfg.DB)
	if err != nil {
		return nil, nil, err
	}
	return db, func() { db.Close() }, nil
}

// Once 执行单轮采集（旧 cmd_once）。
// 会写 SQLite（daily/totals/samples/counter_state），属 mutation：
// panel.json 存在但损坏时必须 fail-closed，绝不基于 defaults 误写数据库。
func Once() error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	db, closer, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closer()
	c := traffic.NewCollector(cfg, db)
	if err := c.Tick(context.Background()); err != nil {
		return err
	}
	fmt.Println("采集完成")
	return nil
}

// Show 输出今日/累计表格（旧 cmd_show）。
func Show() error {
	cfg := config.Load()
	db, closer, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closer()
	s, err := traffic.BuildSummary(cfg, db.DB, nil)
	if err != nil {
		return err
	}
	fmt.Print(renderShow(s, terminalCols()))
	return nil
}

// Daily 输出最近 N 天每日流量表（旧 cmd_daily）。
func Daily(days int) error {
	cfg := config.Load()
	db, closer, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closer()
	rows, err := traffic.QDaily(db.DB, days, "")
	if err != nil {
		return err
	}
	fmt.Print(renderDaily(rows, terminalCols()))
	return nil
}

// Reset 清空统计数据（可选 scope，旧 cmd_reset）。
// destructive 操作：panel.json 存在但损坏时必须 fail-closed——
// 绝不允许在 defaults 猜测下打开错误路径的数据库执行删除。
func Reset(scope string) error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	db, closer, err := openDB(cfg)
	if err != nil {
		return err
	}
	defer closer()

	// 全部统计删除都在同一事务，任一失败整体回滚。
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if scope != "" {
		for _, q := range []string{
			"DELETE FROM daily WHERE scope=?", "DELETE FROM totals WHERE scope=?",
			"DELETE FROM samples WHERE scope=?", "DELETE FROM domain_daily WHERE scope=?"} {
			if _, err := tx.Exec(q, scope); err != nil {
				return err
			}
		}
	} else {
		for _, t := range []string{"daily", "totals", "samples", "domain_daily"} {
			if _, err := tx.Exec("DELETE FROM " + t); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	suffix := ""
	if scope != "" {
		suffix = fmt.Sprintf(" (%s)", scope)
	}
	fmt.Println("统计数据已清空" + suffix)
	return nil
}

// Rules writes a bootstrap nft.conf for an absent table. Use Apply, not
// nft -f nft.conf, to replace rules while the table exists.
func Rules() (uint64, error) {
	cfg, err := config.LoadStrict()
	if err != nil {
		return 0, err
	}
	list, err := nodes.LoadPanelNodesStrict(cfg.NodesFile)
	if err != nil {
		return 0, err
	}
	epoch := uint64(time.Now().UnixNano())
	if err := writeTrafficBootstrap(cfg, firewall.GenNFT(list, epoch)); err != nil {
		return 0, err
	}
	fmt.Printf("已生成计数规则: %s (%d 个节点, 世代 %d)\n", cfg.NftConf, len(list), epoch)
	return epoch, nil
}

func writeTrafficBootstrap(cfg *config.Config, script string) error {
	if err := os.MkdirAll(config.AppDir(), 0o755); err != nil {
		return err
	}
	return fsx.WriteFileAtomic(cfg.NftConf, []byte(script), 0o644)
}

// Apply preserves live objects and their epoch. The final sample is still a
// fail-closed gate, but bytes that arrive after that sample are not discarded:
// the next collector reads them from the same objects, even after a crash.
func Apply() int {
	cfg, err := config.LoadStrict()
	if err != nil {
		slog.Error(err.Error())
		return 1
	}
	if _, err := nodes.LoadPanelNodesStrict(cfg.NodesFile); err != nil {
		slog.Error("nodes.json 校验失败, 已中止 apply(规则/计数器/epoch 均未改动)", "err", err)
		return 1
	}
	db, closer, err := openDB(cfg)
	if err != nil {
		slog.Error("数据库打开失败, 已中止 apply", "err", err)
		return 1
	}
	defer closer()
	ctx := context.Background()
	c := traffic.NewCollector(cfg, db)
	err = c.WithFinalSample(ctx, func(current firewall.Snapshot, lock *os.File) error {
		// Read the desired nodes under the same lock as other Apply writers.
		list, err := nodes.LoadPanelNodesStrict(cfg.NodesFile)
		if err != nil {
			return err
		}
		epoch := uint64(time.Now().UnixNano())
		bootstrap := firewall.GenNFT(list, epoch)
		// The file publishes desired rules for a future missing-table repair;
		// it is never loaded over the live table by Apply.
		if err := writeTrafficBootstrap(cfg, bootstrap); err != nil {
			return err
		}
		batch := bootstrap
		if current != nil {
			batch = firewall.GenNFTUpdate(list, current, epoch)
		}
		return firewall.ApplyScript(ctx, lock, batch)
	})
	if err != nil {
		slog.Error("计数规则更新失败(不删除现有计数器)", "err", err)
		return 1
	}
	fmt.Println("nftables 计数规则已生效")
	return 0
}

// Clear 移除内核计数规则，保留历史统计（旧 cmd_clear）。
//
// Clear intentionally destroys volatile kernel accounting state. It commits a
// final sample and serializes the deletion, but cannot conserve packets that
// arrive between the sample and destruction (also true of service ExecStop).
// Ordinary clear only deletes the traffic table; explicit uninstall may also
// delete the SBX policy and isolation tables.
func Clear() int { return clear(false) }

func ClearUninstall() int { return clear(true) }

func clear(uninstall bool) int {
	cfg, err := config.LoadStrict()
	if err != nil {
		slog.Error(err.Error())
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if uninstall && firewall.Which("nft") {
		// Match the normal node/policy -> collect lock order. The caller must
		// have stopped both services before explicit uninstall.
		nodeLock, err := nodes.Lock(ctx)
		if err != nil {
			slog.Error("无法锁定节点卸载", "err", err)
			return 1
		}
		defer nodeLock.Close()
		writer, err := policy.LockWriter(ctx, config.AppDir())
		if err != nil {
			slog.Error("无法锁定访问策略卸载", "err", err)
			return 1
		}
		defer writer.Close()
	}
	db, closer, err := openDB(cfg)
	if err != nil {
		slog.Error("最终采样失败, 已取消清除(内核计数器保留)", "err", err)
		return 1
	}
	defer closer()
	c := traffic.NewCollector(cfg, db)
	err = c.WithFinalSample(ctx, func(_ firewall.Snapshot, lock *os.File) error {
		return clearTables(ctx, uninstall, func(ctx context.Context, args ...string) (int, string, string) {
			return firewall.RunLockedCmd(ctx, lock, args...)
		})
	})
	if err != nil {
		slog.Error("无法完成计数规则清除", "err", err)
		return 1
	}

	fmt.Println("计数规则已移除（历史统计数据保留）")
	return 0
}

func clearTables(ctx context.Context, uninstall bool, run func(context.Context, ...string) (int, string, string)) error {
	tables := []string{firewall.NFTTable}
	if uninstall {
		for _, f := range [][2]string{{"ip", "sbx_forward"}, {"ip6", "sbx_forward6"}} {
			rc, _, detail := run(ctx, "nft", "delete", "table", f[0], f[1])
			if rc != 0 && !firewall.IsMissingMsg(detail) {
				return fmt.Errorf("%s: %s", f[1], strings.TrimSpace(detail))
			}
		}
		tables = append(tables, policy.PolicyTable, policy.AccessGuardTable, "sbx_meter", "sbx_gate")
	}
	for _, table := range tables {
		rc, _, detail := run(ctx, "nft", "delete", "table", "inet", table)
		if rc != 0 && !firewall.IsMissingMsg(detail) {
			return fmt.Errorf("%s: %s", table, strings.TrimSpace(detail))
		}
	}
	return nil
}

// SelfTest 验证计数器存在且在增长（旧 cmd_selftest）。
func SelfTest() int {
	cfg := config.Load()
	b := firewall.NewNft(cfg.NftConf)
	fmt.Println("后端:", b.Name())

	ctx := context.Background()
	first, err := b.Read(ctx)
	if err != nil {
		fmt.Printf("失败: 计数器不存在 (%s)，请先执行 sbx apply\n", err.Error())
		return 1
	}
	var names []string
	var total0 int64
	for k, v := range first {
		if _, _, ok := firewall.ParseCounterName(k); ok {
			total0 += v[0]
			names = append(names, k)
		}
	}
	sort.Strings(names)
	fmt.Printf("识别到 %d 个计数器: %s\n", len(names), joinOrNone(names))
	if len(names) == 0 {
		return 1
	}
	time.Sleep(3 * time.Second)
	second, err := b.Read(ctx)
	if err != nil {
		fmt.Printf("失败: 第二次读取异常 (%s)\n", err.Error())
		return 1
	}
	var total1 int64
	for k, v := range second {
		if _, _, ok := firewall.ParseCounterName(k); ok {
			total1 += v[0]
		}
	}
	fmt.Printf("3 秒内计数变化: %s\n", traffic.Human(total1-total0))
	if total1 > total0 {
		fmt.Println("自检通过: 计数器可读且有流量")
	} else {
		fmt.Println("自检通过: 计数器可读（当前无流量，属正常）")
	}
	return 0
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "无"
	}
	out := s[0]
	for _, v := range s[1:] {
		out += ", " + v
	}
	return out
}
