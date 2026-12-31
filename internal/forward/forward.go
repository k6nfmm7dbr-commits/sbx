// Package forward provides persistent nftables port forwarding rules.
package forward

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Rule struct {
	DNSStatus     string  `json:"dns_status,omitempty"`
	PolicyInvalid bool    `json:"policy_invalid,omitempty"`
	ResolvedIP    string  `json:"resolved_ip,omitempty"`
	Policy        *Policy `json:"policy"`
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	Protocol      string  `json:"protocol"`
	ListenIP      string  `json:"listen_host"`
	ListenPort    int     `json:"listen_port"`
	TargetIP      string  `json:"target_host"`
	TargetPort    int     `json:"target_port"`
	Enabled       bool    `json:"enabled"`
}

var (
	ErrApply    = errors.New("forwarding nft apply failed")
	ErrInvalid  = errors.New("invalid forwarding rule")
	ErrConflict = errors.New("port forwarding conflict")
	ErrNotFound = errors.New("forwarding rule not found")
)

type Applier interface {
	Apply(ctx context.Context, rules []Rule) error
}
type NftApplyFunc func(context.Context, string) error

func (f NftApplyFunc) Apply(ctx context.Context, rules []Rule) error {
	script := RenderNFT(rules)
	if script == "" {
		return ErrInvalid
	}
	return f(ctx, script)
}

type Store struct {
	flights     sync.Map
	revision    atomic.Uint64
	view        atomic.Pointer[Snapshot]
	syncing     int
	dns         atomic.Pointer[answers]
	lookup      func(context.Context, string, string) ([]netip.Addr, error)
	meter       *Meter
	active      bool
	samplingOK  bool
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
	// A committed intent survives a crash between nft submission and COMMIT.
	// The committed rule table is always the recovery image.
	if _, e = db.Exec(`CREATE TABLE IF NOT EXISTS sbx_forward_pending (id INTEGER PRIMARY KEY CHECK(id=1))`); e != nil {
		return nil, e
	}
	if e = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sbx_forward_pending)`).Scan(&exists); e != nil {
		return nil, e
	}
	s.unavailable.Store(exists)
	rs, e := list(context.Background(), db)
	if e != nil {
		return nil, e
	}
	if e = s.loadDNS(rs); e != nil {
		return nil, e
	}
	s.publish(rs)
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
	if a != nil && b == nil && validHost(r.TargetIP) {
		return nil
	}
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

func (s *Store) List(ctx context.Context) ([]Rule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return copyRules(s.view.Load().Rules), nil
}
func list(ctx context.Context, q reader) ([]Rule, error) {
	rows, e := q.QueryContext(ctx, `SELECT id,name,protocol,listen_ip,listen_port,target_ip,target_port,enabled,coalesce(policy,'null') FROM sbx_forward ORDER BY id`)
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
		if !decodePolicy(&r, raw) {
			r.PolicyInvalid = true
			r.Policy = nil
			slog.Warn("隔离无效转发策略", "rule_id", r.ID)
		}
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
func (s *Store) applyRules(ctx context.Context, rs []Rule, m answers) error {
	rs = append([]Rule(nil), rs...)
	for i, r := range rs {
		rs[i].DNSStatus = ""
		if r.PolicyInvalid || (net.ParseIP(r.TargetIP) == nil && m[r.dnsKey()].ip == "") {
			rs[i].ResolvedIP = ""
			rs[i].Enabled = false
			continue
		}
		if !r.Enabled {
			continue
		}
		if e := Validate(r); e != nil {
			return e
		}
		r.ResolvedIP = m[r.dnsKey()].ip
		r.DNSStatus = "" // The applied copy uses a numeric target, not the prior snapshot's status.
		var err error
		rs[i], err = numeric(r)
		if err != nil {
			return err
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
	if err != nil {
		return fmt.Errorf("%w: %w", ErrApply, err)
	}
	s.active = false
	for _, r := range rs {
		if r.Enabled {
			s.active = true
			break
		}
	}
	return nil
}

const clearPending = `DELETE FROM sbx_forward_pending`

func (s *Store) Ready() bool { return !s.unavailable.Load() }
func (s *Store) Restore(ctx context.Context) error {
	return s.refresh(ctx, true)
}
func (s *Store) change(ctx context.Context, idHint int64, edit *Rule, on bool, query string, args ...any) (int64, error) {
	repair := false
	revision := s.revision.Load()
	preview, e := list(ctx, s.db)
	if e != nil {
		return 0, e
	}
	if idHint == 0 && edit != nil && edit.ID == 0 {
		preview = append(preview, *edit)
	} else {
		for i, r := range preview {
			if r.ID == idHint {
				if r.PolicyInvalid && (on || edit != nil && edit.Policy == nil) {
					return 0, ErrInvalid
				}
				if edit != nil {
					repair = r.PolicyInvalid
					if repair {
						preview[i].Enabled = false
					}
					preview[i].PolicyInvalid = false
					preview[i].ListenIP = edit.ListenIP
					preview[i].TargetIP = edit.TargetIP
				} else {
					preview[i].Enabled = on
				}
			}
		}
	}
	// Validate only the changed live target. Never use fallback for a write.
	var required dnsKey
	var fresh answer
	for _, r := range preview {
		if r.ID == idHint && r.Enabled && (edit != nil || on) && isDomain(r) {
			required = r.dnsKey()
			fresh, e = s.queryDNS(ctx, required, s.currentDNS()[required])
			if e != nil {
				return 0, e
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision != s.revision.Load() || s.syncing != 0 {
		return 0, fmt.Errorf("%w: 规则已变化，请重试", ErrConflict)
	}
	previous := s.currentDNS()
	var committed []Rule
	s.beginSync()
	defer func() { s.endSync(committed) }()
	if s.active && s.meter != nil {
		if e := s.capture(ctx); e != nil {
			s.samplingOK = false
		}
	}
	// Pin SQLite so a failed COMMIT (e.g. deferred constraint) can be
	// rolled back on the same connection before re-reading committed rules.
	tx, e := s.db.Conn(ctx)
	if e != nil {
		return 0, e
	}
	defer tx.Close()
	if _, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO sbx_forward_pending VALUES(1)`); e != nil {
		return 0, e
	}
	finished := false
	rollback := func(rc context.Context) error {
		finished = true
		_, err := tx.ExecContext(rc, "ROLLBACK")
		// SQLite may have already rolled back an interrupted transaction.
		if err != nil && !strings.Contains(err.Error(), "no transaction is active") {
			s.unavailable.Store(true)
			// Never return an open transaction to the pool.
			tx.Raw(func(any) error { return driver.ErrBadConn })
			return err
		}
		return nil
	}
	defer func() {
		if finished {
			return
		}
		rc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if rollback(rc) == nil && s.Ready() {
			if _, err := tx.ExecContext(rc, clearPending); err != nil {
				s.unavailable.Store(true)
			}
		}
	}()
	if _, e = tx.ExecContext(ctx, "BEGIN IMMEDIATE"); e != nil {
		return 0, e
	}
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
	if repair {
		if _, e = tx.ExecContext(ctx, `UPDATE sbx_forward SET enabled=0 WHERE id=?`, idHint); e != nil {
			return 0, e
		}
	}
	id, _ := res.LastInsertId()
	rs, e := list(ctx, tx)
	if e != nil {
		return 0, e
	}
	if idHint == 0 && edit != nil {
		idHint = id
	}
	for _, r := range rs {
		if r.ID != idHint {
			continue
		}
		if r.PolicyInvalid && (edit != nil || on) {
			return 0, ErrInvalid
		}
		// Unresolved rules still reserve their desired listener for recovery.
		if r.Enabled && (edit != nil || on) {
			for _, other := range rs {
				if other.ID != idHint && other.Enabled && !other.PolicyInvalid && conflict(r, other) {
					return 0, ErrConflict
				}
			}
		}
	}
	next := make(answers)
	for k := range domainKeys(rs) {
		a := previous[k]
		if k == required {
			a = fresh
		} else if !a.valid(time.Now()) {
			a.ip = ""
			a.stale = true
		}
		next[k] = a
	}
	if e = saveDNS(ctx, tx, previous, next); e != nil {
		return 0, e
	}
	if _, e = tx.ExecContext(ctx, clearPending); e != nil {
		return 0, e
	}
	if e = s.applyRules(ctx, rs, next); e != nil {
		if errors.Is(e, ErrApply) {
			s.unavailable.Store(true)
		}
		return 0, e
	}
	if _, e = tx.ExecContext(ctx, "COMMIT"); e != nil {
		s.unavailable.Store(true)
		rc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := rollback(rc); err != nil {
			return 0, errors.Join(e, err)
		}
		old, err := list(rc, tx)
		if err == nil {
			err = s.applyRules(rc, old, previous)
		}
		if err == nil {
			_, err = tx.ExecContext(rc, clearPending)
		}
		if err == nil {
			committed = old
			s.dns.Store(&previous)
			s.unavailable.Store(false)
		}
		return 0, errors.Join(e, err)
	}
	finished = true
	s.revision.Add(1)
	if edit != nil && required.host != "" {
		edit.DNSStatus, edit.ResolvedIP = "ok", next[required].ip
	}
	committed = rs
	s.dns.Store(&next)
	s.unavailable.Store(false)
	return id, nil
}
func (s *Store) Create(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return Rule{}, e
	}
	r.Protocol = strings.ToLower(r.Protocol)
	r.ID = 0
	r.DNSStatus = ""
	r.ResolvedIP = ""
	r.PolicyInvalid = false
	id, e := s.change(ctx, 0, &r, false, `INSERT INTO sbx_forward(name,protocol,listen_ip,listen_port,target_ip,target_port,enabled,policy) VALUES(?,?,?,?,?,?,?,?)`, r.Name, r.Protocol, r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, r.Enabled, encode(r.Policy))
	r.ID = id
	return r, e
}
func (s *Store) Update(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return r, e
	}
	r.Protocol = strings.ToLower(r.Protocol)
	r.DNSStatus = ""
	r.ResolvedIP = ""
	r.PolicyInvalid = false
	if r.ID <= 0 {
		return r, ErrNotFound
	}
	var payload any
	if r.Policy != nil {
		payload = encode(r.Policy)
	}
	_, e := s.change(ctx, r.ID, &r, false, `UPDATE sbx_forward SET name=?,protocol=?,listen_ip=?,listen_port=?,target_ip=?,target_port=?,policy=COALESCE(?,policy),updated_at=unixepoch() WHERE id=?`, r.Name, r.Protocol, r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, payload, r.ID)
	return r, e
}
func (s *Store) Delete(ctx context.Context, id int64) error {
	_, e := s.change(ctx, id, nil, false, `DELETE FROM sbx_forward WHERE id=?`, id)
	return e
}
func (s *Store) SetEnabled(ctx context.Context, id int64, on bool) error {
	_, e := s.change(ctx, id, nil, on, `UPDATE sbx_forward SET enabled=?,updated_at=unixepoch() WHERE id=?`, on, id)
	return e
}

// Replace only the two owned tables in the same nft transaction.
func RenderNFT(rs []Rule) string {
	rs = append([]Rule(nil), rs...)
	for i, r := range rs {
		if r.PolicyInvalid || r.DNSStatus == "unresolved" {
			rs[i].Enabled = false
			continue
		}
		if r.Enabled {
			var err error
			rs[i], err = numeric(r)
			if err != nil {
				return ""
			}
		}
	}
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
