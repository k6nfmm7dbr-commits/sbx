package traffic

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/clash"
)

// domainRetentionDays 是域名明细的保留天数。
//
// 表按 (天, 节点, 域名) 累积，不清理会随访问面扩大而无上限膨胀。保留期与流量趋势
// 对齐（180 天），是为了让面板上的日历能回看任意一天访问过什么。
// 代价是库文件会变大：单节点每天最多 5000 条域名，180 天最坏情况是几十万行。
const domainRetentionDays = 180

// clashClient 返回连接表客户端；sing-box 配置未变时复用同一个实例。
//
// 单一事实来源就是 sing-box 配置本身——不维护第二份地址副本，也就不会出现
// 两者不同步。每 tick 都解析一遍配置 JSON 太浪费（几十个节点时配置会到几百 KB），
// 所以按 mtime+size 判断是否需要重读。
func (c *Collector) clashClient() *clash.Client {
	if c.sbConf == "" {
		return nil
	}
	st, err := os.Stat(c.sbConf)
	if err != nil {
		return nil
	}
	if c.clashCli != nil && st.ModTime().Equal(c.clashMod) && st.Size() == c.clashSize {
		return c.clashCli
	}
	data, err := os.ReadFile(c.sbConf)
	if err != nil {
		return nil
	}
	var parsed struct {
		Experimental struct {
			ClashAPI struct {
				ExternalController string `json:"external_controller"`
				Secret             string `json:"secret"`
			} `json:"clash_api"`
		} `json:"experimental"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	c.clashMod, c.clashSize = st.ModTime(), st.Size()
	addr := parsed.Experimental.ClashAPI.ExternalController
	if addr == "" {
		// 配置里没有管理接口（例如尚未同步过节点配置）——本功能不可用，
		// 但必须在下次配置变化时重新判断，所以把缓存置空并记住 mtime。
		c.clashCli = nil
		return nil
	}
	c.clashCli = clash.New(addr, parsed.Experimental.ClashAPI.Secret)
	return c.clashCli
}

// observeDomains 拉一次连接表并结算本轮的域名流量增量。
//
// 任何失败都只记日志并返回 nil：域名统计是附加能力，绝不能影响主采集循环——
// 那条链路负责计费口径的流量统计。
// observeDomains 读取连接表并结算域名增量。
// 第二个返回值用于提交失败时回滚内存游标（见 domainTracker.snapshot）。
func (c *Collector) observeDomains(ctx context.Context, day string) ([]domainDelta, func()) {
	rollback := c.domTracker.snapshot()
	cli := c.clashClient()
	if cli == nil {
		return nil, rollback
	}
	conns, err := cli.Connections(ctx)
	if err != nil {
		slog.Debug("读取 sing-box 连接表失败，本轮跳过域名统计", "err", err)
		return nil, rollback
	}
	return c.domTracker.observe(conns, day), rollback
}

// Retention has its own worker/pool; no cleanup runs inside Tick, Apply or
// the collection flock. One short SQLite writer transaction at a time, then
// yield before draining the next batch; errors back off without stopping Tick.
func (c *Collector) runDomainRetention(ctx context.Context) {
	db := c.db.MaintenanceDB()
	defer db.Close()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
		}
		// Use wall time rather than the injected sampling clock; this worker
		// must not read mutable collector sampling state from another goroutine.
		day := TodayAt(c.cfg.TZ, time.Now())
		batchCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		more, err := purgeDomainsBatch(batchCtx, db, dayBefore(day, domainRetentionDays))
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Debug("域名过期清理失败, 稍后重试", "err", err)
			}
			timer.Reset(time.Minute)
		case more:
			timer.Reset(2 * time.Second)
		default:
			timer.Reset(time.Hour)
		}
	}
}

// dayBefore 返回 day 往前 n 天的日期；day 形如 2006-01-02。
func dayBefore(day string, n int) string {
	t, err := time.ParseInLocation("2006-01-02", day, time.UTC)
	if err != nil {
		return day
	}
	return t.AddDate(0, 0, -n).Format("2006-01-02")
}
