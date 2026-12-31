package traffic

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// Human 以 1024 进制格式化字节数：
//
//	B     整数（0 B / 512 B）
//	KiB+  最多 2 位小数，去掉无意义尾零（1.24 KiB / 35.8 MiB / 2.34 GiB / 1.08 TiB）
//
// 数值本身不变，仅优化显示。
func Human(n int64) string {
	if n >= 0 && n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	neg := n < 0
	f := float64(n)
	if neg {
		f = -f
	}
	unit := "B"
	for f >= 1024 && unit != "PiB" {
		f /= 1024
		switch unit {
		case "B":
			unit = "KiB"
		case "KiB":
			unit = "MiB"
		case "MiB":
			unit = "GiB"
		case "GiB":
			unit = "TiB"
		case "TiB":
			unit = "PiB"
		}
	}
	s := strconv.FormatFloat(f, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if neg {
		s = "-" + s
	}
	return s + " " + unit
}

// DailyRow 对齐 daily 表行 / q_daily 返回结构。
type DailyRow struct {
	Day    string `json:"day"`
	Rx     int64  `json:"rx"`
	Tx     int64  `json:"tx"`
	RxPkts int64  `json:"rx_pkts"`
	TxPkts int64  `json:"tx_pkts"`
}

// TotalsRow 对齐 totals 表行。
type TotalsRow struct {
	Scope  string
	Rx     int64
	Tx     int64
	RxPkts int64
	TxPkts int64
}

// Rate 是字节/秒速率。
type Rate struct {
	Rx float64 `json:"rx"`
	Tx float64 `json:"tx"`
}

// QDaily 查询每日流量；scope 为空时聚合全部 node:* scope。
// 结果按日期升序（旧实现 DESC LIMIT 后反转）。
func QDaily(db *sql.DB, days int, scope string) ([]DailyRow, error) {
	return QDailyBefore(db, days, scope, "")
}

// QDailyBefore uses an exclusive cursor; keep ascending response order for older clients.
func QDailyBefore(db *sql.DB, days int, scope, before string) ([]DailyRow, error) {
	query := "SELECT day,rx,tx,rx_pkts,tx_pkts FROM daily"
	args := []any{}
	if scope != "" {
		query += " WHERE scope=?"
		args = append(args, scope)
	} else {
		query = "SELECT day,SUM(rx),SUM(tx),SUM(rx_pkts),SUM(tx_pkts) FROM daily WHERE scope LIKE 'node:%'"
	}
	if before != "" {
		query += " AND day<?"
		args = append(args, before)
	}
	if scope == "" {
		query += " GROUP BY day"
	}
	query += " ORDER BY day DESC"
	if days > 0 {
		query += " LIMIT ?"
		args = append(args, days)
	}
	return scanDaily(db.Query(query, args...))
}

// QDailyThrough 按日期升序返回截至 day（含）最近 days 天的全部节点合计。
func QDailyThrough(db *sql.DB, days int, day string) ([]DailyRow, error) {
	return scanDaily(db.Query(
		"SELECT day, SUM(rx), SUM(tx), SUM(rx_pkts), SUM(tx_pkts) "+
			"FROM daily WHERE day<=? AND scope LIKE 'node:%' GROUP BY day ORDER BY day DESC LIMIT ?",
		day, days))
}

func scanDaily(rows *sql.Rows, err error) ([]DailyRow, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []DailyRow{}
	for rows.Next() {
		var r DailyRow
		if err := rows.Scan(&r.Day, &r.Rx, &r.Tx, &r.RxPkts, &r.TxPkts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 反转：旧->新
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// QTotals 返回 {scope: row}。
func QTotals(db *sql.DB) (map[string]TotalsRow, error) {
	rows, err := db.Query("SELECT scope,rx,tx,rx_pkts,tx_pkts FROM totals")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TotalsRow{}
	for rows.Next() {
		var r TotalsRow
		if err := rows.Scan(&r.Scope, &r.Rx, &r.Tx, &r.RxPkts, &r.TxPkts); err != nil {
			return nil, err
		}
		out[r.Scope] = r
	}
	return out, rows.Err()
}

// sampleLatestTS 取最近一条有效样本的秒级时间戳。
func sampleLatestTS(db *sql.DB) (int64, bool, error) {
	var m sql.NullInt64
	err := db.QueryRow("SELECT MAX(ts) AS m FROM samples WHERE valid=1 AND duration_ms>0").Scan(&m)
	if err != nil {
		return 0, false, err
	}
	if !m.Valid || m.Int64 == 0 {
		return 0, false, nil
	}
	return m.Int64, true, nil
}

// QRate 最近有效样本的加权平均速率（字节/真实采样耗时）。
// 样本过期（超过 max(15, iv*4) 秒）时返回空表 —— 与旧实现一致，
// 让前端把速率显示回落为“未知”而不是冻结的旧值。
func QRate(db *sql.DB, interval int, nowUnix int64) (map[string]Rate, error) {
	iv := interval
	if iv < 1 {
		iv = 1
	}
	window := 8
	if iv*4 > window {
		window = iv * 4
	}
	staleLimit := int64(15)
	if int64(iv*4) > staleLimit {
		staleLimit = int64(iv * 4)
	}

	latest, ok, err := sampleLatestTS(db)
	if err != nil || !ok {
		return map[string]Rate{}, err
	}
	if nowUnix-latest > staleLimit {
		return map[string]Rate{}, nil
	}
	rows, err := db.Query(
		"SELECT scope, SUM(rx) rx, SUM(tx) tx, SUM(duration_ms) dur FROM samples "+
			"WHERE valid=1 AND duration_ms>0 AND ts>? AND ts<=? GROUP BY scope",
		latest-int64(window), latest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Rate{}
	for rows.Next() {
		var scope string
		var rx, tx, dur sql.NullInt64
		if err := rows.Scan(&scope, &rx, &tx, &dur); err != nil {
			return nil, err
		}
		sec := float64(dur.Int64) / 1000.0
		if sec < 0.001 {
			sec = 0.001
		}
		out[scope] = Rate{Rx: float64(rx.Int64) / sec, Tx: float64(tx.Int64) / sec}
	}
	return out, rows.Err()
}
