package traffic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/clash"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/connection"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

// sampleKeepSeconds 实时速率窗口（旧 SAMPLE_KEEP_SECONDS）。
const sampleKeepSeconds = int64(120)

// legacyBaselineKey 判断 counter_state 里的键是否是升级前旧后端写入的历史形态
// （`sbx:n1:i@v4` —— 冒号分隔 + @family 后缀）。
//
// 为什么需要它：nftables-only 之后新快照只有 `sbx_n1_i` 这种形态，老库里的
// 历史键必然「在快照中缺失」。若把它们计入 partial-snapshot 保护，升级后
// 每一轮 Tick 都会判定快照不完整而永久拒绝提交（统计彻底停摆）。
// 这类键只是历史残留，第一次成功提交时会被 counter_state 的 DELETE+重写自然清掉。
func legacyBaselineKey(name string) bool {
	return strings.ContainsAny(name, "@:")
}

// nonAccountingBaselineKey 判断虽存在于 counter_state、但不参与流量记账的历史键。
// 旧版本可能把 nft 的诊断计数器 sbx_ct_activate 写进基线；当前 Read 有意不
// 返回它。它消失不代表业务计数快照不完整，应跳过缺项保护并在本轮差异提交
// 中清理，避免升级后 Apply 的最终采样永久 fail-closed。
func nonAccountingBaselineKey(name string) bool {
	return legacyBaselineKey(name) || name == firewall.CTActivateCounter
}

type Clock func() time.Time

type warnState struct {
	msg string
	at  int64
}

// Collector 单调差分累加采集器。并发模型：单个 goroutine 执行 Tick，
// 状态经 RWMutex 暴露给 HTTP 层快照读取。
type Collector struct {
	cfg     *config.Config
	db      *database.DB
	backend firewall.Backend
	now     Clock

	mu            sync.RWMutex
	lastError     string
	lastOKTs      int64
	lastSampleTs  int64
	sampleVersion uint64
	lastConns     map[string]connection.Conns
	hasConns      bool
	connsFailed   bool
	repairAt      int64
	// 每类错误来源独立退避（采集 tick / nodes.json 读取）；map key 固定为少数代码常量。
	lastWarn map[string]warnState

	rateMu      sync.Mutex
	rateVersion uint64
	rateReady   bool
	rates       map[string]Rate

	// 域名流量统计：数据来自 sing-box 的连接表（Clash API）。
	// 只在采集线程里使用，不需要额外加锁。
	sbConf     string
	domTracker *domainTracker
	// clashCli 只在 sing-box 配置变化时重建（见 clashClient）。
	clashCli  *clash.Client
	clashMod  time.Time
	clashSize int64

	doneOnce sync.Once
	done     chan struct{}
}

// NewCollector 构造采集器。nftables-only：唯一后端是 nftables named counter，
// 不存在后端选择与回退。
func NewCollector(cfg *config.Config, db *database.DB) *Collector {
	return &Collector{
		cfg:     cfg,
		db:      db,
		backend: firewall.NewNft(cfg.NftConf),
		now:     time.Now,
		done:    make(chan struct{}),
		// sing-box 配置路径只在构造时解析一次；域名统计要从中读管理接口地址。
		sbConf:     nodes.NewStore().SBConf,
		domTracker: newDomainTracker(),
	}
}

// SetBackend 替换后端（仅测试使用：注入 fake backend 做故障注入）。
func (c *Collector) SetBackend(b firewall.Backend) { c.backend = b }

// SetClock 注入时钟（仅测试使用）。
func (c *Collector) SetClock(fn Clock) { c.now = fn }

// BackendName 返回后端名。nftables-only 架构下恒为 "nft"；
// 保留该方法是为了 /api/summary 的 backend 字段维持 schema 兼容。
func (c *Collector) BackendName() string { return c.backend.Name() }

// Done 在 Run 返回后被关闭。
func (c *Collector) Done() <-chan struct{} { return c.done }

// Status 是给 HTTP 层的只读快照。
type Status struct {
	Error       string
	LastOK      int64
	Version     uint64
	Conns       map[string]connection.Conns
	HasConns    bool
	ConnsFailed bool // 最近一轮尝试更新连接数时失败；Conns 仍可包含上次完整快照。
}

// Snapshot 返回当前状态快照（无锁竞争开销极小）。
// Conns map 做 defensive copy：不暴露内部 map 引用，避免未来调用方误写
// 引发 data race 或状态污染。
func (c *Collector) Snapshot() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{
		Error:       c.lastError,
		LastOK:      c.lastOKTs,
		Version:     c.sampleVersion,
		Conns:       cloneConns(c.lastConns),
		HasConns:    c.hasConns,
		ConnsFailed: c.connsFailed,
	}
}

// StatusLite 返回不含连接数 map 的轻量状态：只读标量字段，不做任何分配。
//
// 用途：缓存版本号（dataVersion）与 /healthz 只需要 Error / LastOK 两个标量，
// 而 Snapshot 每次都会深拷贝整张连接数 map（50 节点 = 1 张 map + 100 个 *int）。
// 这些路径每个 HTTP 请求都会走到，用 StatusLite 可以完全避免这份无谓分配。
func (c *Collector) StatusLite() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{
		Error: c.lastError, LastOK: c.lastOKTs, Version: c.sampleVersion,
		HasConns: c.hasConns, ConnsFailed: c.connsFailed,
	}
}

// cloneConns 深拷贝连接数 map（Conns 含 *int 指针字段，须复制指向值）。
func cloneConns(m map[string]connection.Conns) map[string]connection.Conns {
	if m == nil {
		return nil
	}
	out := make(map[string]connection.Conns, len(m))
	for k, v := range m {
		var cc connection.Conns
		if v.TCP != nil {
			t := *v.TCP
			cc.TCP = &t
		}
		if v.UDP != nil {
			u := *v.UDP
			cc.UDP = &u
		}
		out[k] = cc
	}
	return out
}

// RateSnapshot 按采样版本缓存速率查询结果。Summary 与 Live 可能在同一采样
// 周期内被多个浏览器同时请求；第一个请求查询 SQLite，其余请求直接复用，
// 避免每个端点各自执行 MAX(ts)+GROUP BY。缓存不参与采集正确性，查询失败仍
// 返回错误，调用方会按原路径报告。
func (c *Collector) RateSnapshot() (map[string]Rate, bool, error) {
	c.rateMu.Lock()
	defer c.rateMu.Unlock()

	c.mu.RLock()
	version := c.sampleVersion
	lastOK := c.lastOKTs
	c.mu.RUnlock()
	if version == 0 {
		// 首次采样前保留旧行为：允许 API 直接读取数据库中尚未过期的历史样本。
		return nil, false, nil
	}
	if c.rateReady && c.rateVersion == version {
		if len(c.rates) > 0 && rateSnapshotStale(lastOK, c.cfg.Interval, c.now().Unix()) {
			return map[string]Rate{}, true, nil
		}
		return cloneRates(c.rates), true, nil
	}

	rates, err := QRate(c.db.DB, c.cfg.Interval, lastOK)
	if err != nil {
		return nil, false, err
	}
	c.rateVersion = version
	c.rateReady = true
	c.rates = cloneRates(rates)
	return cloneRates(c.rates), true, nil
}

func cloneRates(in map[string]Rate) map[string]Rate {
	if in == nil {
		return nil
	}
	out := make(map[string]Rate, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func rateSnapshotStale(last int64, interval int, now int64) bool {
	iv := interval
	if iv < 1 {
		iv = 1
	}
	limit := int64(15)
	if int64(iv*4) > limit {
		limit = int64(iv * 4)
	}
	return now-last > limit
}

func (c *Collector) loadEpoch(ctx context.Context) (string, bool, error) {
	var val sql.NullString
	err := c.db.QueryRowContext(ctx, "SELECT v FROM meta WHERE k='epoch'").Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("读取计数世代失败: %w", err)
	}
	return val.String, val.Valid, nil
}

// counterBaseline: [bytes, packets, updatedAtMs]
type counterBaseline [3]int64

func (c *Collector) loadState(ctx context.Context) (map[string]counterBaseline, error) {
	rows, err := c.db.QueryContext(ctx,
		"SELECT name,last_bytes,last_pkts,updated_at FROM counter_state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]counterBaseline{}
	for rows.Next() {
		var name string
		var b, p, upd int64
		if err := rows.Scan(&name, &b, &p, &upd); err != nil {
			return nil, err
		}
		// 旧版存秒，新版存毫秒；升级时自动兼容。
		if upd > 0 && upd < 1_000_000_000_000 {
			upd *= 1000
		}
		out[name] = counterBaseline{b, p, upd}
	}
	return out, rows.Err()
}

// ---- 提交 ---------------------------------------------------------------

const (
	sqlUpsertDaily = "INSERT INTO daily(day,scope,rx,tx,rx_pkts,tx_pkts) VALUES(?,?,?,?,?,?) " +
		"ON CONFLICT(day,scope) DO UPDATE SET rx=rx+excluded.rx, tx=tx+excluded.tx, " +
		"rx_pkts=rx_pkts+excluded.rx_pkts, tx_pkts=tx_pkts+excluded.tx_pkts"
	sqlUpsertTotals = "INSERT INTO totals(scope,rx,tx,rx_pkts,tx_pkts) VALUES(?,?,?,?,?) " +
		"ON CONFLICT(scope) DO UPDATE SET rx=rx+excluded.rx, tx=tx+excluded.tx, " +
		"rx_pkts=rx_pkts+excluded.rx_pkts, tx_pkts=tx_pkts+excluded.tx_pkts"
	sqlUpsertSample = "INSERT INTO samples(ts,scope,rx,tx,duration_ms,valid) VALUES(?,?,?,?,?,1) " +
		"ON CONFLICT(ts,scope) DO UPDATE SET rx=rx+excluded.rx, tx=tx+excluded.tx, " +
		"duration_ms=MAX(duration_ms,excluded.duration_ms), valid=1"
	sqlUpsertMeta     = "INSERT INTO meta(k,v) VALUES('epoch',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v"
	sqlInsertBaseline = "INSERT INTO counter_state(name,last_bytes,last_pkts,updated_at) VALUES(?,?,?,?)"
	sqlUpsertBaseline = sqlInsertBaseline +
		" ON CONFLICT(name) DO UPDATE SET last_bytes=excluded.last_bytes,last_pkts=excluded.last_pkts,updated_at=excluded.updated_at"
)

type deltaSlot struct {
	rx, tx, rxPkts, txPkts int64
	durationMS             int64
	valid                  bool
	seenRX, seenTX         bool
	retired                bool
}

func (d *deltaSlot) anyTraffic() bool {
	return d.rx != 0 || d.tx != 0 || d.rxPkts != 0 || d.txPkts != 0
}

// commitTick 把一轮差分结果原子入账：增量、样本、基线、世代同事务。
func (c *Collector) commitTick(ctx context.Context, deltas map[string]*deltaSlot,
	snap firewall.Snapshot, state map[string]counterBaseline, freshRuleset bool,
	ts, tsMS int64, epoch uint64, hasEpoch bool, domDeltas []domainDelta, day string) error {

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stDaily, err := tx.PrepareContext(ctx, sqlUpsertDaily)
	if err != nil {
		return err
	}
	defer stDaily.Close()
	stTotals, err := tx.PrepareContext(ctx, sqlUpsertTotals)
	if err != nil {
		return err
	}
	defer stTotals.Close()
	stSample, err := tx.PrepareContext(ctx, sqlUpsertSample)
	if err != nil {
		return err
	}
	defer stSample.Close()

	scopes := make([]string, 0, len(deltas))
	for k := range deltas {
		scopes = append(scopes, k)
	}
	sort.Strings(scopes)

	for _, scope := range scopes {
		d := deltas[scope]
		if d.anyTraffic() {
			if _, err := stDaily.ExecContext(ctx, day, scope, d.rx, d.tx, d.rxPkts, d.txPkts); err != nil {
				return err
			}
			if _, err := stTotals.ExecContext(ctx, scope, d.rx, d.tx, d.rxPkts, d.txPkts); err != nil {
				return err
			}
		}
		// valid=1 才进入实时速率窗口；零字节也写样本，让速率回落到零。
		if d.valid && d.durationMS > 0 {
			if _, err := stSample.ExecContext(ctx, ts, scope, d.rx, d.tx, d.durationMS); err != nil {
				return err
			}
		}
	}

	// 同一规则世代内只差异更新计数基线，避免每轮 DELETE + 全量 INSERT 造成
	// 不必要的 SQLite 写放大。规则世代变化时仍全量重建，保证旧计数器绝不
	// 与新规则集混用；历史旧后端键也会在差异删除阶段自然清理。
	fullBaseline := freshRuleset || state == nil
	names := make([]string, 0, len(snap))
	for k, value := range snap {
		if k == firewall.CTActivateCounter {
			continue
		}
		if scope, _, ok := firewall.ParseCounterName(k); ok && deltas[scope].retired && !fullBaseline {
			// Keep the baseline even after removal, but do not rewrite an idle
			// retired node's rows on every sample.
			if prev, ok := state[k]; ok && prev[0] == value[0] && prev[1] == value[1] {
				continue
			}
		}
		names = append(names, k)
	}
	sort.Strings(names)
	if fullBaseline {
		if _, err := tx.ExecContext(ctx, "DELETE FROM counter_state"); err != nil {
			return err
		}
	}
	baselineSQL := sqlUpsertBaseline
	if fullBaseline {
		baselineSQL = sqlInsertBaseline
	}
	stBase, err := tx.PrepareContext(ctx, baselineSQL)
	if err != nil {
		return err
	}
	defer stBase.Close()
	for _, name := range names {
		v := snap[name]
		if _, err := stBase.ExecContext(ctx, name, v[0], v[1], tsMS); err != nil {
			return err
		}
	}
	if !fullBaseline {
		stDelete, err := tx.PrepareContext(ctx, "DELETE FROM counter_state WHERE name=?")
		if err != nil {
			return err
		}
		defer stDelete.Close()
		stale := make([]string, 0)
		for name := range state {
			if _, ok := snap[name]; !ok || name == firewall.CTActivateCounter {
				stale = append(stale, name)
			}
		}
		sort.Strings(stale)
		for _, name := range stale {
			if _, err := stDelete.ExecContext(ctx, name); err != nil {
				return err
			}
		}
	}

	if hasEpoch {
		if _, err := tx.ExecContext(ctx, sqlUpsertMeta, strconv.FormatUint(epoch, 10)); err != nil {
			return err
		}
	}
	// 域名明细与计数同事务入账：避免出现「总量已更新、域名还没写」的中间态。
	if err := applyDomainDeltas(ctx, tx, day, domDeltas); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM samples WHERE ts < ?", ts-sampleKeepSeconds); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- 单轮采集 -----------------------------------------------------------

// tickMu 串行化同一进程里的 Tick；collectFileLock 再用 flock 跨进程串行化。
//
// This lock also covers SBX Apply/Clear/Repair. Taking it only around the SQL
// transaction would let two samplers read the same baseline or let a repair
// race a successful install. Do not hold it during retention cleanup.
//
// 文件锁默认位于数据库同目录（traffic.db.collect.lock），这样服务进程与 CLI
// 在使用同一配置文件时自然共享；`SBX_COLLECT_LOCK` 仅供测试/特殊部署覆盖。
// 不能复用 SBX_LOCK：节点变更流程已持有 SBX_LOCK，再进入 Tick 会自死锁。
var tickMu sync.Mutex

func acquireCollectFileLock(ctx context.Context, dbPath string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := os.Getenv("SBX_COLLECT_LOCK")
	if path == "" {
		path = filepath.Clean(dbPath + ".collect.lock")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建采集锁目录失败: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开采集锁失败: %w", err)
	}
	// OpenFile 的 mode 仅在首次创建时生效；若文件已存在且权限过宽，
	// 收紧到 0600，避免其它本机用户抢占这把锁导致采集被人为暂停。
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("收紧采集锁权限失败: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("获取采集锁失败: %w", err)
		}
		t := time.NewTimer(40 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// Tick 执行一轮采集：读计数器 → 差分 → 原子入账 → 刷新连接数缓存。
func (c *Collector) Tick(ctx context.Context) error {
	return c.sample(ctx, false, nil)
}

// WithFinalSample commits counters before an administrative mutation, holding
// the same lock across both. A nil snapshot specifically means no live table.
// The mutation may pass the lock to nft (without closing it) so a killed
// parent does not release it while the child is still executing the batch.
func (c *Collector) WithFinalSample(ctx context.Context, mutate func(firewall.Snapshot, *os.File) error) error {
	return c.sample(ctx, false, mutate)
}

func (c *Collector) sample(ctx context.Context, repair bool, mutate func(firewall.Snapshot, *os.File) error) error {
	tickMu.Lock()
	defer tickMu.Unlock()

	lock, err := acquireCollectFileLock(ctx, c.cfg.DB)
	if err != nil {
		return fmt.Errorf("采集互斥锁不可用，本轮拒绝采样: %w", err)
	}
	defer lock.Close() // the kernel releases the flock on the last close

	tsMS := c.now().UnixMilli()
	snapshot, err := c.backend.Read(ctx)
	if err != nil {
		if firewall.IsLookup(err) {
			if mutate != nil {
				return mutate(snapshot, lock)
			}
			if repair && snapshot == nil {
				c.repairMissingLocked(ctx, lock)
			}
		}
		return err
	}
	if err := c.commitSnapshot(ctx, tsMS, snapshot); err != nil {
		return err
	}
	if mutate != nil {
		return mutate(snapshot, lock)
	}
	return nil
}

func (c *Collector) repairMissingLocked(ctx context.Context, lock *os.File) {
	nowSec := time.Now().Unix()
	c.mu.Lock()
	due := nowSec-c.repairAt > 30
	if due {
		c.repairAt = nowSec
	}
	c.mu.Unlock()
	if !due {
		return
	}
	var err error
	if nft, ok := c.backend.(*firewall.Nft); ok {
		err = nft.RepairLocked(ctx, lock)
	} else {
		err = c.backend.Repair(ctx)
	}
	if err != nil && ctx.Err() == nil {
		c.warnThrottled("repair", "无法重建缺失的计数表", err)
	}
}

func (c *Collector) commitSnapshot(ctx context.Context, tsMS int64, snapshot firewall.Snapshot) error {
	wallTs := tsMS / 1000
	var err error

	c.mu.RLock()
	prevSampleTs := c.lastSampleTs
	c.mu.RUnlock()

	// samples 主键是秒；保证极端调度/时钟回拨时仍单调，不覆盖上一条样本。
	ts := wallTs
	if prevSampleTs != 0 && wallTs < prevSampleTs+1 {
		ts = prevSampleTs + 1
	}

	epoch, hasEpoch := firewall.SnapshotEpoch(snapshot)
	prevEpoch, hasPrev, err := c.loadEpoch(ctx)
	if err != nil {
		return err
	}
	epochStr := ""
	if hasEpoch {
		epochStr = strconv.FormatUint(epoch, 10)
	}
	freshRuleset := hasEpoch && hasPrev && epochStr != prevEpoch

	state := map[string]counterBaseline{}
	if !freshRuleset {
		if state, err = c.loadState(ctx); err != nil {
			return err
		}
		// 跨进程重启保护：同一 epoch 内，历史基线中存在的计数器若在本轮
		// 快照中缺失，说明快照不完整。此时禁止提交任何变更，否则
		// DELETE+重写的 counter_state 会丢掉缺失计数器的基线，
		// 恢复后它被当成新计数器全量重复入账。
		//
		// 这条保护对 nftables 同样必要（不是 iptables 专属逻辑）：nft 读取可能
		// 因权限、内核瞬时错误、表被外部部分修改而返回不完整的 counter 集合。
		//
		// Only recreating the table changes its epoch. Live rule updates may
		// add counters, but never remove any objects within that epoch.
		//
		// 兼容：老库里可能残留旧后端键，或早期版本写入 counter_state 的
		// nft 诊断计数器 sbx_ct_activate。这些键不参与流量记账；缺失时跳过保护，
		// 差异提交会删除其陈旧基线。
		if len(state) > 0 {
			for name := range state {
				if nonAccountingBaselineKey(name) {
					continue
				}
				if _, ok := snapshot[name]; !ok {
					return fmt.Errorf("快照缺少既有计数器 %s（epoch 未变化）——疑似部分读取, 本轮放弃提交", name)
				}
			}
		}
	}

	interval := c.cfg.Interval
	if interval < 1 {
		interval = 1
	}
	expectedMs := int64(interval) * 1000
	minMs := expectedMs / 4
	if minMs < 200 {
		minMs = 200
	}
	maxMs := expectedMs*3 + 500

	deltas := map[string]*deltaSlot{}
	resetHits := 0

	for name, val := range snapshot {
		byts, pkts := val[0], val[1]
		scope, direction, ok := firewall.ParseCounterName(name)
		if !ok {
			continue
		}
		slot := deltas[scope]
		if slot == nil {
			slot = &deltaSlot{valid: true}
			deltas[scope] = slot
		}

		var dBytes, dPkts int64
		var durationMs int64
		valid := false

		prev, had := state[name]
		if !had {
			// 第一次看到这个计数器：字节可累计，但起点未知，不能拿来算速率。
			dBytes, dPkts = byts, pkts
		} else {
			durationMs = tsMS - prev[2]
			if durationMs < 0 {
				durationMs = 0
			}
			if byts < prev[0] {
				// 计数器归零：补进累计，但发生时刻未知，不制造速率尖峰。
				dBytes, dPkts = byts, pkts
				resetHits++
			} else {
				dBytes = byts - prev[0]
				dPkts = pkts - prev[1]
				if dPkts < 0 {
					dPkts = 0
				}
				valid = durationMs >= minMs && durationMs <= maxMs
			}
		}

		if direction == "rx" {
			slot.rx += dBytes
			slot.rxPkts += dPkts
			slot.seenRX = true
		} else {
			slot.tx += dBytes
			slot.txPkts += dPkts
			slot.seenTX = true
		}
		if durationMs > slot.durationMS {
			slot.durationMS = durationMs
		}
		slot.valid = slot.valid && valid
	}

	// Retired objects still contribute any last bytes to daily/totals, but
	// must not generate continuous zero-rate samples for deleted nodes. A
	// missing/corrupt manifest is not proof that a node was removed.
	nodeList, nerr := nodes.LoadPanelNodesStrict(c.cfg.NodesFile)
	var active map[string]struct{}
	if nerr == nil && nodeList != nil {
		active = make(map[string]struct{}, len(nodeList)+1)
		active["system"] = struct{}{}
		for _, node := range nodeList {
			active["node:"+nodes.IDString(node)] = struct{}{}
		}
	}
	for scope, d := range deltas {
		_, isActive := active[scope]
		d.retired = active != nil && !isActive
		d.valid = !d.retired && d.valid && d.seenRX && d.seenTX && d.durationMS > 0
	}

	// 域名流量：读一次 sing-box 连接表并结算增量。失败只降级，不影响上面的计数。
	//
	// day 只算一次、observe 与 commitTick 共用：两处各调一次 TodayAt 的话，
	// tick 恰好跨零点时 observe 按昨天差分、commit 按今天入账，个别连接
	// 的流量会记错日期。
	day := TodayAt(c.cfg.TZ, c.now())
	domDeltas, domRollback := c.observeDomains(ctx, day)

	if err := c.commitTick(ctx, deltas, snapshot, state, freshRuleset, ts, tsMS, epoch, hasEpoch, domDeltas, day); err != nil {
		// 提交失败：把域名游标基线也回滚，这一轮已差分出的增量下轮重算。
		// 计数器基线在 DB 里随事务回滚，无需处理；域名游标在内存里。
		domRollback()
		return err
	}

	// 连接数缓存：由采集线程每轮算一次，HTTP 请求不再逐次读 /proc。
	// nodes.json 损坏或 /proc 部分读取失败时保留上一份可信快照，
	// 绝不把「损坏→空列表」或「partial 读取」当作完整连接数覆盖成 0。
	connsUpdated := false
	connsMap := map[string]connection.Conns{}
	if nerr != nil {
		c.warnThrottled("nodes", "节点文件损坏, 连接数保留上次快照", nerr)
	} else {
		res, cerr := connection.CountForNodes(nodeList)
		switch {
		case cerr != nil:
			slog.Debug("连接数统计失败", "err", cerr)
		case res.Partial:
			slog.Debug("连接数统计不完整(/proc 部分读取失败), 保留上次快照")
		default:
			connsMap = res.Conns
			connsUpdated = true
		}
	}

	c.mu.Lock()
	c.lastSampleTs = ts
	c.lastOKTs = wallTs
	c.sampleVersion++
	c.lastError = ""
	c.connsFailed = !connsUpdated
	if connsUpdated {
		c.lastConns = connsMap
		c.hasConns = true
	}
	c.mu.Unlock()

	if freshRuleset {
		slog.Info("检测到规则集世代变化, 累计流量已衔接，速率从新基线开始",
			"from", prevEpoch, "to", epochStr)
	}
	if resetHits > 0 {
		slog.Warn("检测到计数器归零, 已补入累计；为避免假峰值，本轮不写速率",
			"count", resetHits)
	}
	return nil
}

// ---- 常驻循环 -----------------------------------------------------------

func (c *Collector) setError(msg string) {
	c.mu.Lock()
	c.lastError = msg
	c.mu.Unlock()
}

// warnThrottled 按「来源 + 错误文本」节流 Warn 日志。
//
// 背景：持续性故障（磁盘满、DB 锁死、nodes.json 损坏）若每 tick 打一条，
// 默认 2s 间隔就是 4.3 万行/天，非 systemd 运行时（OpenRC 直接写文件）能把
// 日志盘写满，进而让 SQLite 写失败——一个故障引发第二个故障。
// 同一条错误 5 分钟内只记一次；错误内容变化立即再记。
// key 区分来源（tick / nodes），避免两类不同故障互相压制。
func (c *Collector) warnThrottled(key, msg string, err error) {
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	c.mu.Lock()
	nowSec := time.Now().Unix()
	if c.lastWarn == nil {
		c.lastWarn = make(map[string]warnState, 2)
	}
	prev := c.lastWarn[key]
	repeat := detail == prev.msg && nowSec-prev.at < 300
	if !repeat {
		c.lastWarn[key] = warnState{msg: detail, at: nowSec}
	}
	c.mu.Unlock()
	if repeat {
		return
	}
	if err != nil {
		slog.Warn(msg, "source", key, "err", err)
		return
	}
	slog.Warn(msg, "source", key)
}

// Run 常驻采集循环：绝对周期调度，执行耗时不会叠加进下一轮；
// 跨周期挂起后从当前重新对齐，不补跑假样本。
func (c *Collector) Run(ctx context.Context) {
	defer c.doneOnce.Do(func() { close(c.done) })
	purgeDone := make(chan struct{})
	go func() {
		defer close(purgeDone)
		c.runDomainRetention(ctx)
	}()
	defer func() { <-purgeDone }()

	interval := time.Duration(c.cfg.Interval) * time.Second
	if interval < time.Second {
		interval = time.Second
	}
	deadline := time.Now()
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.sample(ctx, true, nil)
		if err != nil {
			if firewall.IsLookup(err) {
				c.setError("计数器不存在: " + err.Error())

			} else {
				c.setError(err.Error())
				c.warnThrottled("tick", "采集异常", err)
			}
		}
		deadline = deadline.Add(interval)
		nowT := time.Now()
		if !deadline.After(nowT) {
			// 若系统挂起/卡顿跨过多个周期，从当前重新对齐
			deadline = nowT.Add(interval)
		}
		timer := time.NewTimer(deadline.Sub(nowT))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
