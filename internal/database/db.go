// Package database 封装 SQLite 访问：单个共享连接池、每连接 PRAGMA、
// 与旧 Python 完全一致的建表/迁移逻辑。
package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

// Schema 按 SQL 语句维护统计库表；流量表与旧 panel.py 兼容，node_policy 存放 SBX 当前策略状态。
const Schema = `
CREATE TABLE IF NOT EXISTS meta (
    k TEXT PRIMARY KEY,
    v TEXT
);
CREATE TABLE IF NOT EXISTS counter_state (
    name       TEXT PRIMARY KEY,
    last_bytes INTEGER NOT NULL DEFAULT 0,
    last_pkts  INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS daily (
    day     TEXT NOT NULL,
    scope   TEXT NOT NULL,
    rx      INTEGER NOT NULL DEFAULT 0,
    tx      INTEGER NOT NULL DEFAULT 0,
    rx_pkts INTEGER NOT NULL DEFAULT 0,
    tx_pkts INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, scope)
);
-- 覆盖索引 ×2：趋势查询只走索引、不回表。真机实测（1 核 VPS，
-- 50 节点 × 1095 天历史，benchtime=40x）：
--   全节点趋势聚合（GROUP BY day + SUM，180 天窗口）   4.11ms → 1.90ms
--   单节点趋势（WHERE scope=? ORDER BY day DESC）     0.83ms → 0.14ms
--   写路径（每 tick 每 scope 一次 upsert，事务内）     无可测回归（3.8ms → 2.7ms，
--   三个变体一致，差异在噪声内）
-- 存量库升级时由 IF NOT EXISTS 自动补建。
CREATE INDEX IF NOT EXISTS idx_daily_day_vals
    ON daily(day, scope, rx, tx, rx_pkts, tx_pkts);
CREATE INDEX IF NOT EXISTS idx_daily_scope_vals
    ON daily(scope, day, rx, tx, rx_pkts, tx_pkts);
CREATE TABLE IF NOT EXISTS totals (
    scope   TEXT PRIMARY KEY,
    rx      INTEGER NOT NULL DEFAULT 0,
    tx      INTEGER NOT NULL DEFAULT 0,
    rx_pkts INTEGER NOT NULL DEFAULT 0,
    tx_pkts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS samples (
    ts          INTEGER NOT NULL,
    scope       TEXT NOT NULL,
    rx          INTEGER NOT NULL DEFAULT 0,
    tx          INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    valid       INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY (ts, scope)
);
CREATE INDEX IF NOT EXISTS idx_samples_ts ON samples(ts);
-- domain_daily 按「域名」维度记录流量，数据来自 sing-box 的 Clash API 连接表。
-- 主键 (day, scope, domain) 以 day 开头：按 (scope, day) 查询只能对 day 做
-- 范围扫描，窗口内**所有节点**的行都要扫完再过滤 scope。补一个 (scope, day)
-- 前缀索引，单节点查询从最坏几十万行降到该节点自己的行数（差 50 倍）。
CREATE TABLE IF NOT EXISTS domain_daily (
    day    TEXT NOT NULL,
    scope  TEXT NOT NULL,
    domain TEXT NOT NULL,
    rx     INTEGER NOT NULL DEFAULT 0,
    tx     INTEGER NOT NULL DEFAULT 0,
    hits   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, scope, domain)
);
CREATE INDEX IF NOT EXISTS idx_domain_daily_scope_day ON domain_daily(scope, day);
CREATE TABLE IF NOT EXISTS node_policy (
    node_id                TEXT PRIMARY KEY,
    paused                 INTEGER NOT NULL DEFAULT 0,
    ip_limit_enabled       INTEGER NOT NULL DEFAULT 0,
    ip_limit_max           INTEGER NOT NULL DEFAULT 0,
    rate_limit_enabled     INTEGER NOT NULL DEFAULT 0,
    rate_limit_mbps        INTEGER NOT NULL DEFAULT 0
);
`

// DB 包装 *sql.DB。SQLite 是单写者数据库，这里把连接数限制为 1：
// 采集写入与 API 查询天然串行（历史查询需走索引），彻底规避 SQLITE_BUSY，
// busy_timeout 仅在与其他进程（如迁移期共存的旧面板）竞争时兜底。
type DB struct {
	*sql.DB
	path string
}

// Open 打开（必要时创建）数据库并执行迁移。
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录失败: %w", err)
		}
	}
	db := sql.OpenDB(&pragmaConnector{dsn: "file:" + path})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0) // 进程生命周期内复用同一连接
	db.SetConnMaxIdleTime(0)

	d := &DB{DB: db, path: path}
	// WAL 让读写并发互不阻塞；个别文件系统不支持时静默退回（对齐旧行为）。
	if _, err := d.Exec("PRAGMA journal_mode=WAL"); err != nil {
		slog.Debug("WAL 不可用, 使用默认日志模式", "err", err)
	}
	// 限制 -wal 文件上限：checkpoint 后把超出 limit 的 wal 截断回收，
	// 避免 IO 尖峰后 wal 长期占住高水位（真机观察到 wal≈4MB 而主库仅 57KB）。
	if _, err := d.Exec("PRAGMA journal_size_limit=8388608"); err != nil {
		slog.Debug("journal_size_limit 设置失败", "err", err)
	}
	// WAL 下 synchronous=NORMAL 是官方推荐档位：事务提交不做 fsync，只在
	// checkpoint 时 fsync。权衡（据实说明，不掩盖）：
	//   - 收益：每次采集提交（默认 2s 一次）不再强制落盘，显著降低写延迟与
	//     IOPS，对 SD 卡/低端 VPS 尤其明显；
	//   - 代价：**掉电/内核崩溃**可能丢失最近若干个已提交事务，但数据库不会
	//     损坏（这是 NORMAL 与 OFF 的本质区别，OFF 才可能损坏）。
	//   - 用户态进程重启时内核计数器仍在，之后的样本可以补账。掉电/内核崩溃
	//     则会同时丢失易失的内核计数器，无法保证补回。
	//   - SBX_SQLITE_SYNCHRONOUS=FULL 提高已提交事务的掉电持久性，但不保护
	//     还没有采样落库的内核计数器。
	if v := os.Getenv("SBX_SQLITE_SYNCHRONOUS"); v != "" {
		if err := d.applySynchronous(v); err != nil {
			slog.Warn("synchronous 覆盖值无效, 保持 NORMAL", "value", v, "err", err)
		}
	} else if _, err := d.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		slog.Debug("synchronous=NORMAL 设置失败", "err", err)
	}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// Path 返回数据库文件路径。
func (d *DB) Path() string { return d.path }

// MaintenanceDB returns a separate single-connection pool for bounded,
// independent access. It does not migrate or change journal mode.
// The short busy timeout lets existing SQLite writers win rather than tying
// up the collector's connection. The caller must close the returned pool.
func (d *DB) MaintenanceDB() *sql.DB {
	db := sql.OpenDB(&pragmaConnector{dsn: "file:" + d.path, busyMS: 25})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db
}

// applySynchronous 应用 SBX_SQLITE_SYNCHRONOUS 覆盖值。
// 用白名单限定取值，绝不把环境变量直接拼进 PRAGMA 语句。
func (d *DB) applySynchronous(v string) error {
	norm := strings.ToUpper(strings.TrimSpace(v))
	switch norm {
	case "FULL", "NORMAL", "OFF", "EXTRA":
		_, err := d.Exec("PRAGMA synchronous=" + norm)
		return err
	}
	return fmt.Errorf("不支持的值: %q（可选 FULL/NORMAL/OFF/EXTRA）", v)
}

func (d *DB) migrate() error {
	// 迁移全部放入单个事务：CREATE / ALTER / UPDATE 任一失败即整体回滚，
	// 绝不留半迁移 schema。MaxOpenConns=1 下事务独占连接，因此 PRAGMA
	// 查询也必须走 tx（不能走 d.Query，否则会与事务争用同一连接而死锁）。
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range splitStatements(Schema) {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("建表失败: %w", err)
		}
	}
	// 无损迁移旧库：旧 samples 没有 duration_ms / valid 列。
	cols, err := sampleColumns(tx)
	if err != nil {
		return err
	}
	if _, ok := cols["duration_ms"]; !ok {
		if _, err := tx.Exec("ALTER TABLE samples ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if _, ok := cols["valid"]; !ok {
		if _, err := tx.Exec("ALTER TABLE samples ADD COLUMN valid INTEGER NOT NULL DEFAULT 1"); err != nil {
			return err
		}
	}
	// 升级前的旧样本没有真实耗时，不能用于实时速率计算；daily/totals 不受影响。
	// 只在补列的同一事务中修复，不在每次启动时重扫全部样本。
	if !cols["duration_ms"] || !cols["valid"] {
		if _, err := tx.Exec("UPDATE samples SET valid=0 WHERE duration_ms<=0"); err != nil {
			return err
		}
	}
	// node_policy 收敛为「节点暂停 / IP limit / rate limit」。旧版 quota 字段不再读取。
	// 先补齐当前保留字段，再重建表丢弃 quota_*，兼容所有已发布的旧 schema；
	// 迁移在上方单事务里执行，失败时旧表及其配额数据仍完整回滚。
	npCols, err := tableColumns(tx, "node_policy")
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"paused", "ALTER TABLE node_policy ADD COLUMN paused INTEGER NOT NULL DEFAULT 0"},
		{"ip_limit_enabled", "ALTER TABLE node_policy ADD COLUMN ip_limit_enabled INTEGER NOT NULL DEFAULT 0"},
		{"ip_limit_max", "ALTER TABLE node_policy ADD COLUMN ip_limit_max INTEGER NOT NULL DEFAULT 0"},
		{"rate_limit_enabled", "ALTER TABLE node_policy ADD COLUMN rate_limit_enabled INTEGER NOT NULL DEFAULT 0"},
		{"rate_limit_mbps", "ALTER TABLE node_policy ADD COLUMN rate_limit_mbps INTEGER NOT NULL DEFAULT 0"},
	} {
		if _, ok := npCols[col.name]; !ok {
			if _, err := tx.Exec(col.ddl); err != nil {
				return err
			}
			npCols[col.name] = true
		}
	}
	if npCols["quota_enabled"] || npCols["quota_limit_bytes"] || npCols["quota_reset_baseline"] {
		if _, err := tx.Exec(`CREATE TABLE node_policy_clean (
			node_id TEXT PRIMARY KEY,
			paused INTEGER NOT NULL DEFAULT 0,
			ip_limit_enabled INTEGER NOT NULL DEFAULT 0,
			ip_limit_max INTEGER NOT NULL DEFAULT 0,
			rate_limit_enabled INTEGER NOT NULL DEFAULT 0,
			rate_limit_mbps INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO node_policy_clean
			(node_id,paused,ip_limit_enabled,ip_limit_max,rate_limit_enabled,rate_limit_mbps)
			SELECT node_id,paused,ip_limit_enabled,ip_limit_max,rate_limit_enabled,rate_limit_mbps
			FROM node_policy`); err != nil {
			return err
		}
		if _, err := tx.Exec("DROP TABLE node_policy"); err != nil {
			return err
		}
		if _, err := tx.Exec("ALTER TABLE node_policy_clean RENAME TO node_policy"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// querier 抽象 *sql.DB 与 *sql.Tx 共有的查询能力，供 sampleColumns 复用。
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func sampleColumns(q querier) (map[string]bool, error) {
	return tableColumns(q, "samples")
}

// tableColumns 返回指定表的列集合。table 只允许来自代码内的字面量表名
// （非用户输入），这里仍做一次标识符白名单校验，杜绝把任意串拼进 PRAGMA。
func tableColumns(q querier, table string) (map[string]bool, error) {
	for _, r := range table {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return nil, fmt.Errorf("非法表名: %q", table)
		}
	}
	rows, err := q.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// pragmaConnector 包装 modernc 驱动：每个新建连接自动执行 busy_timeout，
// 保证连接池重建后设置不丢。
type pragmaConnector struct {
	dsn    string
	busyMS int
}

func (c *pragmaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if ec, ok := conn.(driver.ExecerContext); ok {
		busyMS := c.busyMS
		if busyMS == 0 {
			busyMS = 30000
		}
		if _, err := ec.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", busyMS), nil); err != nil {
			slog.Debug("busy_timeout 设置失败", "err", err)
		}
	}
	return conn, nil
}

func (c *pragmaConnector) Driver() driver.Driver { return &sqlite.Driver{} }

// splitStatements 把 SQL 脚本按分号切成独立语句。
func splitStatements(script string) []string {
	var out []string
	for _, part := range strings.Split(script, ";") {
		stmt := strings.TrimSpace(part)
		if stmt == "" || isCommentOnly(stmt) {
			continue
		}
		out = append(out, stmt)
	}
	return out
}

func isCommentOnly(stmt string) bool {
	for _, line := range strings.Split(stmt, "\n") {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "--") {
			return false
		}
	}
	return true
}
