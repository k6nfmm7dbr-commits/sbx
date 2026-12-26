package forward

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

type Usage struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

type Stats struct {
	Today     Usage   `json:"today"`
	Yesterday Usage   `json:"yesterday"`
	Total     Usage   `json:"total"`
	RateUp    float64 `json:"rate_up"`
	RateDown  float64 `json:"rate_down"`
}

type Day struct {
	Day  string `json:"day"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
}

type meterRate struct{ up, down float64 }

// Meter keeps byte baselines and lifetime totals independently of live rules.
// Only rates (bytes/s) are transient, so a restart cannot publish stale rates.
type Meter struct {
	db    *sql.DB
	loc   *time.Location
	now   func() time.Time
	mu    sync.Mutex
	last  time.Time
	rates map[int64]meterRate
}

func NewMeter(db *sql.DB, loc *time.Location) (*Meter, error) {
	if db == nil {
		return nil, errors.New("nil database")
	}
	if loc == nil {
		loc = time.Local
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS sbx_forward_meter (
 rule_id INTEGER PRIMARY KEY, raw_up INTEGER NOT NULL, raw_down INTEGER NOT NULL,
 total_up INTEGER NOT NULL, total_down INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS sbx_forward_daily (
 day TEXT NOT NULL, rule_id INTEGER NOT NULL, up INTEGER NOT NULL, down INTEGER NOT NULL,
 PRIMARY KEY(day,rule_id)) WITHOUT ROWID;
 CREATE INDEX IF NOT EXISTS sbx_forward_daily_rule ON sbx_forward_daily(rule_id,day);`)
	if err != nil {
		return nil, err
	}
	return &Meter{db: db, loc: loc, now: time.Now}, nil
}

func meterDelta(current, old int64) int64 {
	if current < old {
		return current
	}
	return current - old
}

func (m *Meter) Sample(ctx context.Context, counters map[int64]Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	local := now.In(m.loc)
	date := local.Format(time.DateOnly)
	elapsed := now.Sub(m.last).Seconds()
	rates := make(map[int64]meterRate, len(counters))
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 日历史永久保留，不做固定天数清理。
	for id, c := range counters {
		if id <= 0 || c.Up < 0 || c.Down < 0 {
			return ErrInvalid
		}
		var old Usage
		err = tx.QueryRowContext(ctx, `SELECT raw_up,raw_down FROM sbx_forward_meter WHERE rule_id=?`, id).Scan(&old.Up, &old.Down)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		up, down := meterDelta(c.Up, old.Up), meterDelta(c.Down, old.Down)
		var r meterRate
		if _, ok := m.rates[id]; ok && elapsed > 0 {
			r = meterRate{float64(up) / elapsed, float64(down) / elapsed}
		}
		rates[id] = r
		if err == nil && c == old {
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sbx_forward_meter(rule_id,raw_up,raw_down,total_up,total_down) VALUES(?,?,?,?,?)
 ON CONFLICT(rule_id) DO UPDATE SET raw_up=excluded.raw_up,raw_down=excluded.raw_down,
 total_up=total_up+excluded.total_up,total_down=total_down+excluded.total_down`, id, c.Up, c.Down, up, down)
		if err != nil {
			return err
		}
		if up != 0 || down != 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO sbx_forward_daily(day,rule_id,up,down) VALUES(?,?,?,?)
 ON CONFLICT(day,rule_id) DO UPDATE SET up=up+excluded.up,down=down+excluded.down`, date, id, up, down)
			if err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	m.last, m.rates = now, rates
	return nil
}

func (m *Meter) Stats(ctx context.Context) (map[int64]Stats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().In(m.loc)
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	start := yesterday
	rows, err := m.db.QueryContext(ctx, `SELECT m.rule_id,m.total_up,m.total_down,
 coalesce(d.day,''),coalesce(d.up,0),coalesce(d.down,0)
 FROM sbx_forward_meter m LEFT JOIN sbx_forward_daily d ON d.rule_id=m.rule_id AND d.day BETWEEN ? AND ?`, start, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]Stats)
	for rows.Next() {
		var id int64
		var day string
		var total, u Usage
		if err = rows.Scan(&id, &total.Up, &total.Down, &day, &u.Up, &u.Down); err != nil {
			return nil, err
		}
		s := out[id]
		s.Total = total
		if day == today {
			s.Today = u
		} else if day == yesterday {
			s.Yesterday = u
		}
		r := m.rates[id]
		s.RateUp, s.RateDown = r.up, r.down
		out[id] = s
	}
	return out, rows.Err()
}

// History returns nonempty days newest first, including deleted rules.
func (m *Meter) History(ctx context.Context, id int64) ([]Day, error) {
	if id < 0 {
		return nil, ErrInvalid
	}
	rows, err := m.db.QueryContext(ctx, `SELECT day,sum(up),sum(down) FROM sbx_forward_daily
 WHERE (?=0 OR rule_id=?) GROUP BY day ORDER BY day DESC`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Day{}
	for rows.Next() {
		var d Day
		if err = rows.Scan(&d.Day, &d.Up, &d.Down); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Reset clears one rule's history but keeps its last sampled kernel baseline.
func (m *Meter) Reset(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE sbx_forward_meter SET total_up=0,total_down=0 WHERE rule_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sbx_forward_daily WHERE rule_id=?`, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if _, ok := m.rates[id]; ok {
		m.rates[id] = meterRate{}
	}
	return nil
}
