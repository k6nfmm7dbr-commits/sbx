package forward

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"net"
	"os"
	"strings"
)

// Reserve managed ports even when a node is paused: it can be resumed later.
func checkNodes(rs []Rule, ns []nodes.Node) error {
	used := map[int]bool{}
	for _, r := range rs {
		if r.Enabled {
			used[r.ListenPort] = true
		}
	}
	for _, n := range ns {
		for _, span := range nodes.ParsePorts(n) {
			for p := span[0]; p <= span[1]; p++ {
				if used[int(p)] {
					return fmt.Errorf("%w: 节点端口 %d 与转发规则冲突", ErrConflict, p)
				}
			}
		}
	}
	return nil
}
func (s *Store) CheckCandidate(ctx context.Context, data []byte) error {
	return CheckDatabase(ctx, s.db, data)
}
func CheckDatabase(ctx context.Context, db *sql.DB, data []byte) error {
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sbx_forward')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	// Only listen_port/enabled matter here. Selecting the full rule (list) would
	// require the policy column that forward.New adds lazily, and node CLI
	// commit calls this guard before any Store exists on old databases.
	rows, err := db.QueryContext(ctx, `SELECT listen_port,enabled FROM sbx_forward ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var rs []Rule
	for rows.Next() {
		var r Rule
		var enabled int
		if err = rows.Scan(&r.ListenPort, &enabled); err != nil {
			return err
		}
		r.Enabled = enabled != 0
		rs = append(rs, r)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(rs) == 0 {
		return nil
	}
	ns, err := nodes.ValidateToolNodes(data)
	if err != nil {
		return err
	}
	return checkNodes(rs, ns)
}
func SystemGuard(panelPort int, path string) func([]Rule) error {
	return func(rs []Rule) error {
		active := false
		for _, r := range rs {
			if !r.Enabled {
				continue
			}
			active = true
			if r.ListenPort == panelPort {
				return fmt.Errorf("%w: 面板端口", ErrConflict)
			}
			family, key := "4", "/proc/sys/net/ipv4/ip_forward"
			if net.ParseIP(r.ListenIP).To4() == nil {
				family, key = "6", "/proc/sys/net/ipv6/conf/all/forwarding"
			}
			v, err := os.ReadFile(key)
			if err != nil || strings.TrimSpace(string(v)) != "1" {
				return fmt.Errorf("%w: IPv%s 转发未启用", ErrInvalid, family)
			}
			addr := net.JoinHostPort(r.ListenIP, fmt.Sprint(r.ListenPort))
			for _, proto := range strings.Split(r.Protocol, "+") {
				if proto == "tcp" {
					l, e := net.Listen(proto+family, addr)
					if e != nil {
						return ErrConflict
					}
					l.Close()
				} else {
					l, e := net.ListenPacket(proto+family, addr)
					if e != nil {
						return ErrConflict
					}
					l.Close()
				}
			}
		}
		if !active {
			return nil
		}
		ns, err := nodes.LoadToolNodesStrict(path)
		if err != nil {
			return err
		}
		return checkNodes(rs, ns)
	}
}
