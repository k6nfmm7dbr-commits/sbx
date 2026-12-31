package traffic

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/k6nfmm7dbr-commits/sbx/internal/clash"
)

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
