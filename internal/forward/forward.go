// Package forward provides persistent nftables port forwarding rules.
package forward

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Rule struct {
	Policy     *Policy `json:"policy"`
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Protocol   string  `json:"protocol"`
	ListenIP   string  `json:"listen_host"`
	ListenPort int     `json:"listen_port"`
	TargetIP   string  `json:"target_host"`
	TargetPort int     `json:"target_port"`
	Enabled    bool    `json:"enabled"`
}

var (
	ErrInvalid  = errors.New("invalid forwarding rule")
	ErrConflict = errors.New("port forwarding conflict")
	ErrNotFound = errors.New("forwarding rule not found")
)

type Applier interface {
	Apply(ctx context.Context, rules []Rule) error
}
type NftApplyFunc func(context.Context, string) error

func (f NftApplyFunc) Apply(ctx context.Context, rules []Rule) error { return f(ctx, RenderNFT(rules)) }

type Store struct {
	meter       *Meter
	lastStats   map[int64]Stats
	active      bool
	samplingOK  bool
	alerts      map[int64]bool
	mu          sync.Mutex
	unavailable atomic.Bool
	Guard       func([]Rule) error
	db          *sql.DB
	apply       Applier
}

func New(db *sql.DB, apply Applier) (*Store, error) {
	if db == nil {
		return nil, errors.New("nil database")
	}
	s := &Store{db: db, apply: apply}
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS sbx_forward (id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT NOT NULL DEFAULT '',protocol TEXT NOT NULL,listen_ip TEXT NOT NULL,listen_port INTEGER NOT NULL,target_ip TEXT NOT NULL,target_port INTEGER NOT NULL,enabled INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL DEFAULT (unixepoch()),updated_at INTEGER NOT NULL DEFAULT (unixepoch()))`)
	if e != nil {
		return nil, e
	}
	var exists bool
	if e = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('sbx_forward') WHERE name='policy')`).Scan(&exists); e != nil {
		return nil, e
	}
	if !exists {
		if _, e = db.Exec(`ALTER TABLE sbx_forward ADD COLUMN policy TEXT NOT NULL DEFAULT '{}'`); e != nil {
			return nil, e
		}
	}
	return s, nil
}
func Validate(r Rule) error {
	r.Protocol = strings.ToLower(r.Protocol)
	if r.Protocol != "tcp" && r.Protocol != "udp" && r.Protocol != "tcp+udp" {
		return fmt.Errorf("%w: protocol", ErrInvalid)
	}
	if r.ListenPort < 1 || r.ListenPort > 65535 || r.TargetPort < 1 || r.TargetPort > 65535 {
		return fmt.Errorf("%w: port", ErrInvalid)
	}
	a := net.ParseIP(r.ListenIP)
	b := net.ParseIP(r.TargetIP)
	if a == nil || b == nil || b.IsUnspecified() || b.IsMulticast() {
		return fmt.Errorf("%w: ip", ErrInvalid)
	}
	if (a.To4() != nil) != (b.To4() != nil) {
		return fmt.Errorf("%w: IPv4/IPv6 family mismatch", ErrInvalid)
	}
	return nil
}

type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) List(ctx context.Context) ([]Rule, error) { return list(ctx, s.db) }
func list(ctx context.Context, q reader) ([]Rule, error) {
	rows, e := q.QueryContext(ctx, `SELECT id,name,protocol,listen_ip,listen_port,target_ip,target_port,enabled,policy FROM sbx_forward ORDER BY id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		var r Rule
		var en int
		var raw string
		if e = rows.Scan(&r.ID, &r.Name, &r.Protocol, &r.ListenIP, &r.ListenPort, &r.TargetIP, &r.TargetPort, &en, &raw); e != nil {
			return nil, e
		}
		r.Enabled = en != 0
		if json.Unmarshal([]byte(raw), &r.Policy) != nil || r.Policy == nil {
			return nil, ErrInvalid
		}
		p, e := policyFor(r)
		if e != nil {
			return nil, e
		}
		r.Policy = &p
		out = append(out, r)
	}
	return out, rows.Err()
}

func conflict(a, b Rule) bool {
	if a.ListenPort != b.ListenPort || (a.Protocol != b.Protocol && a.Protocol != "tcp+udp" && b.Protocol != "tcp+udp") {
		return false
	}
	x, y := net.ParseIP(a.ListenIP), net.ParseIP(b.ListenIP)
	return (x.To4() == nil) == (y.To4() == nil) && (x.Equal(y) || x.IsUnspecified() || y.IsUnspecified())
}
func (s *Store) applyRules(ctx context.Context, rs []Rule) error {
	for i, r := range rs {
		if !r.Enabled {
			continue
		}
		if e := Validate(r); e != nil {
			return e
		}
		for _, other := range rs[:i] {
			if other.Enabled && conflict(r, other) {
				return ErrConflict
			}
		}
	}
	if s.Guard != nil {
		if e := s.Guard(rs); e != nil {
			return e
		}
	}
	if s.apply == nil {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	err := s.apply.Apply(c, rs)
	if err == nil {
		s.active = false
		s.alerts = map[int64]bool{}
		for _, r := range rs {
			if r.Enabled {
				s.active = true
			}
		}
	}
	return err
}
func (s *Store) Ready() bool { return !s.unavailable.Load() }
func (s *Store) Restore(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, e := s.List(ctx)
	if e == nil && s.meter != nil {
		s.lastStats, e = s.meter.Stats(ctx)
		s.samplingOK = e == nil
	}
	if e == nil {
		e = s.applyRules(ctx, rs)
	}
	s.unavailable.Store(e != nil)
	return e
}
func (s *Store) change(ctx context.Context, query string, args ...any) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active && s.meter != nil {
		if e := s.capture(ctx); e != nil {
			s.samplingOK = false
		}
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	res, e := tx.ExecContext(ctx, query, args...)
	if e != nil {
		return 0, e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return 0, e
	}
	if n == 0 {
		return 0, ErrNotFound
	}
	id, _ := res.LastInsertId()
	rs, e := list(ctx, tx)
	if e != nil {
		return 0, e
	}
	if e = s.applyRules(ctx, rs); e != nil {
		return 0, e
	}
	if e = tx.Commit(); e != nil {
		rc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		old, err := s.List(rc)
		if err == nil {
			err = s.applyRules(rc, old)
		}
		s.unavailable.Store(err != nil)
		return 0, errors.Join(e, err)
	}
	s.unavailable.Store(false)
	return id, nil
}
func (s *Store) Create(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return Rule{}, e
	}
	r.Protocol = strings.ToLower(r.Protocol)
	id, e := s.change(ctx, `INSERT INTO sbx_forward(name,protocol,listen_ip,listen_port,target_ip,target_port,enabled,policy) VALUES(?,?,?,?,?,?,?,?)`, r.Name, r.Protocol, r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, r.Enabled, encode(r.Policy))
	r.ID = id
	return r, e
}
func (s *Store) Update(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return r, e
	}
	r.Protocol = strings.ToLower(r.Protocol)
	var payload any
	if r.Policy != nil {
		payload = encode(r.Policy)
	}
	_, e := s.change(ctx, `UPDATE sbx_forward SET name=?,protocol=?,listen_ip=?,listen_port=?,target_ip=?,target_port=?,policy=COALESCE(?,policy),updated_at=unixepoch() WHERE id=?`, r.Name, r.Protocol, r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, payload, r.ID)
	return r, e
}
func (s *Store) Delete(ctx context.Context, id int64) error {
	_, e := s.change(ctx, `DELETE FROM sbx_forward WHERE id=?`, id)
	return e
}
func (s *Store) SetEnabled(ctx context.Context, id int64, on bool) error {
	_, e := s.change(ctx, `UPDATE sbx_forward SET enabled=?,updated_at=unixepoch() WHERE id=?`, on, id)
	return e
}

// Replace only the two owned tables in the same nft transaction.
func RenderNFT(rs []Rule) string {
	var b strings.Builder
	for _, family := range []string{"ip", "ip6"} {
		name := "sbx_forward"
		if family == "ip6" {
			name += "6"
		}
		fmt.Fprintf(&b, "add table %s %s\ndelete table %s %s\n", family, name, family, name)
		var pre, post strings.Builder
		for _, r := range rs {
			if !r.Enabled || (net.ParseIP(r.TargetIP).To4() == nil) != (family == "ip6") {
				continue
			}
			dest := net.ParseIP(r.TargetIP).String()
			if family == "ip6" {
				dest = "[" + dest + "]"
			}
			match := "fib daddr type local"
			if ip := net.ParseIP(r.ListenIP); !ip.IsUnspecified() {
				match += " " + family + " daddr " + ip.String()
			}
			for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
				fmt.Fprintf(&pre, " %s %s dport %d counter dnat to %s:%d\n", match, proto, r.ListenPort, dest, r.TargetPort)
				fmt.Fprintf(&post, " ct status dnat ct original proto-dst %d %s daddr %s %s dport %d counter masquerade\n", r.ListenPort, family, net.ParseIP(r.TargetIP).String(), proto, r.TargetPort)
			}
		}
		if pre.Len() > 0 {
			fmt.Fprintf(&b, "table %s %s {\n chain prerouting { type nat hook prerouting priority dstnat; policy accept;\n%s }\n chain postrouting { type nat hook postrouting priority srcnat; policy accept;\n%s }\n}\n", family, name, pre.String(), post.String())
		}
	}
	return b.String() + renderFilters(rs)
}
