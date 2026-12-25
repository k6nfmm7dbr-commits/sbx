// Package forward provides persistent nftables port forwarding rules.
package forward

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

type Rule struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Protocol   string `json:"protocol"`
	ListenIP   string `json:"listen_host"`
	ListenPort int    `json:"listen_port"`
	TargetIP   string `json:"target_host"`
	TargetPort int    `json:"target_port"`
	Enabled    bool   `json:"enabled"`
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
	db    *sql.DB
	apply Applier
}

func New(db *sql.DB, apply Applier) (*Store, error) {
	if db == nil {
		return nil, errors.New("nil database")
	}
	s := &Store{db: db, apply: apply}
	_, e := db.Exec(`CREATE TABLE IF NOT EXISTS sbx_forward (id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT NOT NULL DEFAULT '',protocol TEXT NOT NULL,listen_ip TEXT NOT NULL,listen_port INTEGER NOT NULL,target_ip TEXT NOT NULL,target_port INTEGER NOT NULL,enabled INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL DEFAULT (unixepoch()),updated_at INTEGER NOT NULL DEFAULT (unixepoch()))`)
	return s, e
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
	if a == nil || b == nil {
		return fmt.Errorf("%w: ip", ErrInvalid)
	}
	if (a.To4() != nil) != (b.To4() != nil) {
		return fmt.Errorf("%w: IPv4/IPv6 family mismatch", ErrInvalid)
	}
	return nil
}
func (s *Store) List(ctx context.Context) ([]Rule, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT id,name,protocol,listen_ip,listen_port,target_ip,target_port,enabled FROM sbx_forward ORDER BY id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		var r Rule
		var en int
		if e = rows.Scan(&r.ID, &r.Name, &r.Protocol, &r.ListenIP, &r.ListenPort, &r.TargetIP, &r.TargetPort, &en); e != nil {
			return nil, e
		}
		r.Enabled = en != 0
		out = append(out, r)
	}
	return out, rows.Err()
}
func conflict(a, b Rule) bool {
	if a.Protocol != b.Protocol || a.ListenPort != b.ListenPort {
		return false
	}
	return a.ListenIP == b.ListenIP || a.ListenIP == "0.0.0.0" || a.ListenIP == "::" || b.ListenIP == "0.0.0.0" || b.ListenIP == "::"
}
func (s *Store) Create(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return r, e
	}
	rs, e := s.List(ctx)
	if e != nil {
		return r, e
	}
	for _, x := range rs {
		if x.Enabled && conflict(r, x) {
			return r, ErrConflict
		}
	}
	res, e := s.db.ExecContext(ctx, `INSERT INTO sbx_forward(name,protocol,listen_ip,listen_port,target_ip,target_port,enabled) VALUES(?,?,?,?,?,?,?)`, r.Name, strings.ToLower(r.Protocol), r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, boolInt(r.Enabled))
	if e != nil {
		return r, e
	}
	r.ID, e = res.LastInsertId()
	if e == nil {
		e = s.refresh(ctx)
	}
	return r, e
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
func (s *Store) refresh(ctx context.Context) error {
	if s.apply == nil {
		return nil
	}
	rs, e := s.List(ctx)
	if e != nil {
		return e
	}
	return s.apply.Apply(ctx, rs)
}

func (s *Store) SetEnabled(ctx context.Context, id int64, on bool) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var r Rule
	var en int
	if e = tx.QueryRowContext(ctx, `SELECT id,name,protocol,listen_ip,listen_port,target_ip,target_port,enabled FROM sbx_forward WHERE id=?`, id).Scan(&r.ID, &r.Name, &r.Protocol, &r.ListenIP, &r.ListenPort, &r.TargetIP, &r.TargetPort, &en); e != nil {
		if e == sql.ErrNoRows {
			return ErrNotFound
		}
		return e
	}
	r.Enabled = on
	if on {
		var rows *sql.Rows
		rows, e = tx.QueryContext(ctx, `SELECT protocol,listen_ip,listen_port FROM sbx_forward WHERE enabled=1 AND id<>?`, id)
		if e != nil {
			return e
		}
		for rows.Next() {
			var p, ip string
			var port int
			rows.Scan(&p, &ip, &port)
			if conflict(r, Rule{Protocol: p, ListenIP: ip, ListenPort: port}) {
				rows.Close()
				return ErrConflict
			}
		}
		rows.Close()
	}
	if _, e = tx.ExecContext(ctx, `UPDATE sbx_forward SET enabled=?,updated_at=unixepoch() WHERE id=?`, boolInt(on), id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	return s.refresh(ctx)
}
func (s *Store) Update(ctx context.Context, r Rule) (Rule, error) {
	if e := Validate(r); e != nil {
		return r, e
	}
	if _, e := s.db.ExecContext(ctx, `UPDATE sbx_forward SET name=?,protocol=?,listen_ip=?,listen_port=?,target_ip=?,target_port=?,updated_at=unixepoch() WHERE id=?`, r.Name, r.Protocol, r.ListenIP, r.ListenPort, r.TargetIP, r.TargetPort, r.ID); e != nil {
		return r, e
	}
	if e := s.refresh(ctx); e != nil {
		return r, e
	}
	return r, nil
}

func (s *Store) Delete(ctx context.Context, id int64) error {
	res, e := s.db.ExecContext(ctx, `DELETE FROM sbx_forward WHERE id=?`, id)
	if e != nil {
		return e
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if e = s.refresh(ctx); e != nil {
		return e
	}
	return nil
}
func RenderNFT(rs []Rule) string {
	var v4, v6 strings.Builder
	v4.WriteString("table ip sbx_forward {\n chain prerouting { type nat hook prerouting priority dstnat; policy accept;\n")
	v6.WriteString("table ip6 sbx_forward6 {\n chain prerouting { type nat hook prerouting priority dstnat; policy accept;\n")
	for _, r := range rs {
		if !r.Enabled {
			continue
		}
		b := &v4
		if net.ParseIP(r.TargetIP).To4() == nil {
			b = &v6
		}
		protocols := []string{r.Protocol}
		if r.Protocol == "tcp+udp" {
			protocols = []string{"tcp", "udp"}
		}
		for _, protocol := range protocols {
			b.WriteString(" " + protocol + " dport " + strconv.Itoa(r.ListenPort) + " dnat to " + r.TargetIP + ":" + strconv.Itoa(r.TargetPort) + "\n")
		}
	}
	v4.WriteString(" }\n}\n")
	v6.WriteString(" }\n}\n")
	return v4.String() + v6.String()
}
