package forward

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"net"
	"os"
	"strconv"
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
		if p, ok := nodes.ListenPort(n); ok {
			if used[int(p)] {
				return fmt.Errorf("%w: 节点端口 %d 与转发规则冲突", ErrConflict, p)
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

// Read each kernel socket table once per guard invocation. This snapshot
// cannot reserve a port against concurrent binds, but never binds it itself.
type sockets map[int][]net.IP

func readSockets(proto string) (sockets, error) {
	out := sockets{}
	for _, suffix := range []string{"", "6"} {
		f, err := os.Open("/proc/net/" + proto + suffix)
		if suffix == "6" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		scan := bufio.NewScanner(f)
		if !scan.Scan() {
			return nil, ErrInvalid
		}
		for scan.Scan() {
			fields := strings.Fields(scan.Text())
			if len(fields) < 4 {
				return nil, ErrInvalid
			}
			if proto == "tcp" && fields[3] != "0A" {
				continue
			}
			host, port, _ := strings.Cut(fields[1], ":")
			n, err := strconv.ParseUint(port, 16, 16)
			if err != nil || len(host) != 8 && len(host) != 32 {
				return nil, ErrInvalid
			}
			ip := make(net.IP, len(host)/2)
			for i := 0; i < len(host); i += 8 {
				word, err := strconv.ParseUint(host[i:i+8], 16, 32)
				if err != nil {
					return nil, err
				}
				binary.NativeEndian.PutUint32(ip[i/2:], uint32(word))
			}
			out[int(n)] = append(out[int(n)], ip)
		}
		if err := scan.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func SystemGuard(panelPort int, path string) func([]Rule) error {
	return func(rs []Rule) error {
		active := false
		tables := map[string]sockets{}
		checked := map[string]bool{}
		var local []net.Addr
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
			if !checked[key] {
				v, err := os.ReadFile(key)
				if err != nil || strings.TrimSpace(string(v)) != "1" {
					return fmt.Errorf("%w: IPv%s 转发未启用", ErrInvalid, family)
				}
				checked[key] = true
			}
			ip := net.ParseIP(r.ListenIP)
			if ip == nil {
				return ErrInvalid
			}
			if !ip.IsUnspecified() {
				if local == nil {
					var err error
					local, err = net.InterfaceAddrs()
					if err != nil {
						return err
					}
				}
				found := false
				for _, addr := range local {
					if n, ok := addr.(*net.IPNet); ok && n.IP.Equal(ip) {
						found = true
						break
					}
				}
				if !found {
					return ErrConflict
				}
			}
			for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
				if proto != "tcp" && proto != "udp" {
					return ErrInvalid
				}
				if tables[proto] == nil {
					var err error
					tables[proto], err = readSockets(proto)
					if err != nil {
						return err
					}
				}
				for _, bound := range tables[proto][r.ListenPort] {
					// An IPv6 wildcard may also own the IPv4 port (dual stack).
					if bound.IsUnspecified() && bound.To4() == nil || (bound.To4() == nil) == (ip.To4() == nil) && (ip.IsUnspecified() || bound.IsUnspecified() || ip.Equal(bound)) {
						return ErrConflict
					}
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
