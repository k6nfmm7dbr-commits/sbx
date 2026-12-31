package forward

import (
	"context"
	"database/sql"
	"errors"
	"maps"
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
	raw   map[int64]Usage
	stats map[int64]Stats
	day   string
	// The store mutex protects the applied rules snapshot and pending sweep.
	enabled           map[int64]bool
	previouslyEnabled map[int64]bool
	pending           bool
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
	if err := m.load(ctx, local); err != nil {
		return err
	}
	type change struct{ raw, delta Usage }
	changes := map[int64]change{}
	for id, c := range counters {
		if id <= 0 || c.Up < 0 || c.Down < 0 {
			return ErrInvalid
		}
		old, exists := m.raw[id]
		delta := Usage{meterDelta(c.Up, old.Up), meterDelta(c.Down, old.Down)}
		var rate meterRate
		if _, ok := m.rates[id]; ok && elapsed > 0 {
			rate = meterRate{float64(delta.Up) / elapsed, float64(delta.Down) / elapsed}
		}
		rates[id] = rate
		if !exists || old != c {
			changes[id] = change{c, delta}
		}
	}
	if len(changes) > 0 {
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		totalStmt, err := tx.PrepareContext(ctx, `INSERT INTO sbx_forward_meter(rule_id,raw_up,raw_down,total_up,total_down) VALUES(?,?,?,?,?)
 ON CONFLICT(rule_id) DO UPDATE SET raw_up=excluded.raw_up,raw_down=excluded.raw_down,
 total_up=total_up+excluded.total_up,total_down=total_down+excluded.total_down`)
		if err != nil {
			return err
		}
		defer totalStmt.Close()
		dayStmt, err := tx.PrepareContext(ctx, `INSERT INTO sbx_forward_daily(day,rule_id,up,down) VALUES(?,?,?,?)
 ON CONFLICT(day,rule_id) DO UPDATE SET up=up+excluded.up,down=down+excluded.down`)
		if err != nil {
			return err
		}
		defer dayStmt.Close()
		// 日历史永久保留，不做固定天数清理。
		for id, v := range changes {
			c, up, down := v.raw, v.delta.Up, v.delta.Down
			_, err = totalStmt.ExecContext(ctx, id, c.Up, c.Down, up, down)
			if err != nil {
				return err
			}
			if up != 0 || down != 0 {
				_, err = dayStmt.ExecContext(ctx, date, id, up, down)
				if err != nil {
					return err
				}
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		for id, v := range changes {
			m.raw[id] = v.raw
			st := m.stats[id]
			st.Total.Up += v.delta.Up
			st.Total.Down += v.delta.Down
			st.Today.Up += v.delta.Up
			st.Today.Down += v.delta.Down
			m.stats[id] = st
		}
	}
	for id := range m.rates {
		st := m.stats[id]
		st.RateUp, st.RateDown = 0, 0
		m.stats[id] = st
	}
	for id, r := range rates {
		st := m.stats[id]
		st.RateUp, st.RateDown = r.up, r.down
		m.stats[id] = st
	}
	m.last, m.rates = now, rates
	return nil
}

func (m *Meter) Stats(ctx context.Context) (map[int64]Stats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(ctx, m.now().In(m.loc)); err != nil {
		return nil, err
	}
	return maps.Clone(m.stats), nil
}

// Meter is the sole writer. Publish cache changes only after commit.
func (m *Meter) load(ctx context.Context, now time.Time) error {
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	if today == m.day {
		return nil
	}
	raw := map[int64]Usage{}
	rows, err := m.db.QueryContext(ctx, `SELECT m.rule_id,m.raw_up,m.raw_down,m.total_up,m.total_down,
 coalesce(d.day,''),coalesce(d.up,0),coalesce(d.down,0)
 FROM sbx_forward_meter m LEFT JOIN sbx_forward_daily d ON d.rule_id=m.rule_id AND d.day BETWEEN ? AND ?`, yesterday, today)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := make(map[int64]Stats)
	for rows.Next() {
		var id int64
		var day string
		var total, u, c Usage
		if err = rows.Scan(&id, &c.Up, &c.Down, &total.Up, &total.Down, &day, &u.Up, &u.Down); err != nil {
			return err
		}
		raw[id] = c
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
	if err := rows.Err(); err != nil {
		return err
	}
	m.raw, m.stats, m.day = raw, out, today
	return nil
}

// History returns nonempty days newest first, including deleted rules.
func (m *Meter) History(ctx context.Context, id int64) ([]Day, error) {
	return m.HistoryPage(ctx, id, "", 0)
}
func (m *Meter) HistoryPage(ctx context.Context, id int64, before string, limit int) ([]Day, error) {
	if id < 0 || limit < 0 || limit > 366 {
		return nil, ErrInvalid
	}
	query := `SELECT day,sum(up),sum(down) FROM sbx_forward_daily WHERE 1=1`
	var args []any
	if id > 0 {
		query += " AND rule_id=?"
		args = append(args, id)
	}
	if before != "" {
		if _, err := time.Parse(time.DateOnly, before); err != nil {
			return nil, ErrInvalid
		}
		query += " AND day<?"
		args = append(args, before)
	}
	query += " GROUP BY day ORDER BY day DESC"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := m.db.QueryContext(ctx, query, args...)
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
