// Package iprecord stores one lifetime aggregate per source and client address.
package iprecord

import (
	"context"
	"database/sql"
	"net/netip"
	"time"
)

const Interval = 30 * time.Second
const PageSize = 25

type Config struct {
	Enabled  bool  `json:"enabled"`
	Telegram bool  `json:"telegram"`
	Revision int64 `json:"revision"`
}
type Entry struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Source   int64  `json:"source"`
	IP       string `json:"ip"`
	Province string `json:"province"`
	First    int64  `json:"first"`
	Last     int64  `json:"last"`
	Seconds  int64  `json:"seconds"`
	Note     string `json:"note"`
	Online   bool   `json:"online"`
	New      bool   `json:"new"`
	Action   string `json:"action,omitempty"`
	Revision string `json:"revision,omitempty"`
}
type Store struct{ *sql.DB }

func (s Store) Init(ctx context.Context) error {
	_, err := s.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ip_record_config(id INTEGER PRIMARY KEY,enabled INTEGER NOT NULL,telegram INTEGER NOT NULL,revision INTEGER NOT NULL,tick INTEGER NOT NULL);
 INSERT OR IGNORE INTO ip_record_config VALUES(1,0,0,0,0);
 CREATE TABLE IF NOT EXISTS ip_record(id INTEGER PRIMARY KEY,kind TEXT NOT NULL,source INTEGER NOT NULL,ip TEXT NOT NULL,province TEXT NOT NULL,first INTEGER NOT NULL,last INTEGER NOT NULL,seconds INTEGER NOT NULL DEFAULT 0,note TEXT NOT NULL DEFAULT '',fresh INTEGER NOT NULL DEFAULT 1,tick INTEGER NOT NULL,UNIQUE(kind,source,ip));
 CREATE INDEX IF NOT EXISTS ip_record_recent ON ip_record(last DESC,id DESC);
 CREATE INDEX IF NOT EXISTS ip_record_new ON ip_record(fresh,last DESC,id DESC);`)
	return err
}
func (s Store) Config(ctx context.Context) (c Config, err error) {
	err = s.QueryRowContext(ctx, "SELECT enabled,telegram,revision FROM ip_record_config WHERE id=1").Scan(&c.Enabled, &c.Telegram, &c.Revision)
	return
}
func (s Store) Configure(ctx context.Context, c Config) error {
	return changed(s.ExecContext(ctx, "UPDATE ip_record_config SET enabled=?,telegram=?,revision=revision+1,tick=tick+1 WHERE id=1 AND revision=?", c.Enabled, c.Enabled && c.Telegram, c.Revision))
}
func changed(r sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e == nil && n == 0 {
		return sql.ErrNoRows
	}
	return e
}
func (s Store) Review(ctx context.Context, id int64, note, old string) error {
	return changed(s.ExecContext(ctx, "UPDATE ip_record SET note=?,fresh=0 WHERE id=? AND note=?", note, id, old))
}
func (s Store) Forward(ctx context.Context, id int64) (x Entry, err error) {
	err = s.QueryRowContext(ctx, "SELECT source,ip FROM ip_record WHERE id=? AND kind='forward'", id).Scan(&x.Source, &x.IP)
	return
}
func (s Store) Page(ctx context.Context, offset int, fresh bool, kind string) ([]Entry, bool, error) {
	q := "SELECT id,kind,source,ip,province,first,last,seconds,note,fresh, (tick=(SELECT tick FROM ip_record_config WHERE id=1 AND enabled=1) AND last BETWEEN unixepoch()-45 AND unixepoch()) IS TRUE FROM ip_record WHERE 1=1"
	var args []any
	if fresh {
		q += " AND fresh=1"
	}
	if kind != "" {
		q += " AND kind=?"
		args = append(args, kind)
	}
	rows, e := s.QueryContext(ctx, q+" ORDER BY last DESC,id DESC LIMIT ? OFFSET ?", append(args, PageSize+1, offset)...)
	if e != nil {
		return nil, false, e
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var x Entry
		if e = rows.Scan(&x.ID, &x.Kind, &x.Source, &x.IP, &x.Province, &x.First, &x.Last, &x.Seconds, &x.Note, &x.New, &x.Online); e != nil {
			return nil, false, e
		}
		if len(out) == PageSize {
			return out, true, nil
		}
		out = append(out, x)
	}
	return out, false, rows.Err()
}

// Consecutive ticks only. Empty rounds break continuity; a revision change
// invalidates samples collected before the user disabled recording.
func (s Store) Sample(ctx context.Context, c Config, now int64, items []Entry) ([]Entry, error) {
	tx, e := s.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var tick int64
	e = tx.QueryRowContext(ctx, "UPDATE ip_record_config SET tick=tick+1 WHERE id=1 AND enabled=1 AND revision=? RETURNING tick", c.Revision).Scan(&tick)
	if e != nil {
		return nil, e
	}
	stmt, e := tx.PrepareContext(ctx, `INSERT INTO ip_record(kind,source,ip,province,first,last,tick) VALUES(?,?,?,?,?,?,?) ON CONFLICT(kind,source,ip) DO UPDATE SET
 seconds=seconds+CASE WHEN tick=excluded.tick-1 AND excluded.last-last BETWEEN 1 AND 45 THEN excluded.last-last ELSE 0 END,
 last=max(last,excluded.last),tick=excluded.tick,province=coalesce(nullif(excluded.province,''),province) RETURNING id`)
	if e != nil {
		return nil, e
	}
	defer stmt.Close()
	var prior int64
	if e = tx.QueryRowContext(ctx, "SELECT coalesce(max(id),0) FROM ip_record").Scan(&prior); e != nil {
		return nil, e
	}
	var added []Entry
	for _, x := range items {
		a, err := netip.ParseAddr(x.IP)
		if err != nil || a.Zone() != "" || x.Source <= 0 || (x.Kind != "node" && x.Kind != "forward") {
			continue
		}
		x.IP = a.Unmap().String()
		if e = stmt.QueryRowContext(ctx, x.Kind, x.Source, x.IP, x.Province, now, now, tick).Scan(&x.ID); e != nil {
			return nil, e
		}
		if x.ID > prior {
			added = append(added, x)
			prior = x.ID
		}
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return added, nil
}
