package forward

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
)

type OnlineIP struct {
	IP       string `json:"ip"`
	TCP      int    `json:"tcp"`
	UDP      int    `json:"udp"`
	Province string `json:"province"`
}

// ReadOnline counts established TCP and replied UDP conntrack entries per rule.
func ReadOnline(ctx context.Context, rules []Rule) (map[int64][]OnlineIP, error) {
	return readOnline(ctx, rules, "/proc/net/nf_conntrack")
}

type onlineKey struct {
	proto          string
	listen, target netip.AddrPort
}

func readOnline(ctx context.Context, rules []Rule, path string) (map[int64][]OnlineIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := map[onlineKey]int64{}
	families := map[string]bool{}
	out := map[int64][]OnlineIP{}
	for _, r := range rules {
		if !r.Enabled || (r.ResolvedIP == "" && validHost(r.TargetIP) && net.ParseIP(r.TargetIP) == nil) {
			continue
		}
		r, err := numeric(r)
		if err != nil {
			return nil, err
		}
		listen := netip.MustParseAddr(r.ListenIP).Unmap()
		target := netip.MustParseAddr(r.TargetIP).Unmap()
		if listen.Is4() {
			families["ipv4"] = true
		} else {
			families["ipv6"] = true
		}
		for _, proto := range strings.Split(strings.ToLower(r.Protocol), "+") {
			index[onlineKey{proto, netip.AddrPortFrom(listen, uint16(r.ListenPort)), netip.AddrPortFrom(target, uint16(r.TargetPort))}] = r.ID
		}
	}
	if len(index) == 0 {
		return out, nil
	}
	type source struct {
		id int64
		ip netip.Addr
	}
	counts := map[source]*OnlineIP{}
	scan := func(reader io.Reader) error {
		s := bufio.NewScanner(reader)
		for s.Scan() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key, ip, ok := onlineFlow(s.Text())
			if !ok {
				continue
			}
			id, ok := index[key]
			if !ok {
				anyIP := netip.IPv4Unspecified()
				if ip.Is6() {
					anyIP = netip.IPv6Unspecified()
				}
				key.listen = netip.AddrPortFrom(anyIP, key.listen.Port())
				id, ok = index[key]
				if !ok {
					continue
				}
			}
			k := source{id, ip}
			c := counts[k]
			if c == nil {
				c = &OnlineIP{IP: ip.String(), Province: geo.LookupProvince(ip.String())}
				counts[k] = c
			}
			if key.proto == "tcp" {
				c.TCP++
			} else {
				c.UDP++
			}
		}
		return s.Err()
	}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		if err := scan(f); err != nil {
			return nil, err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// conntrack defaults to IPv4. Stream each needed family separately.
		for family := range families {
			cmd := exec.CommandContext(ctx, "conntrack", "-L", "-f", family)
			pipe, e := cmd.StdoutPipe()
			if e != nil {
				return nil, e
			}
			if e = cmd.Start(); e != nil {
				return nil, e
			}
			e = scan(pipe)
			if e != nil {
				_ = cmd.Process.Kill()
			}
			waitErr := cmd.Wait()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if e != nil {
				return nil, e
			}
			if waitErr != nil {
				return nil, fmt.Errorf("conntrack -L -f %s: %w", family, waitErr)
			}
		}
	} else {
		return nil, err
	}
	for k, c := range counts {
		out[k.id] = append(out[k.id], *c)
	}
	for _, rows := range out {
		sort.Slice(rows, func(i, j int) bool { return rows[i].IP < rows[j].IP })
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Original: client -> listener. Reply: target -> client or MASQUERADE
// endpoint (both address and port may have changed). Require actual DNAT:
// ordinary connections to the backend must not match wildcard listeners.
func onlineFlow(line string) (onlineKey, netip.Addr, bool) {
	var key onlineKey
	var client netip.Addr
	fields := strings.Fields(line)
	family := ""
	if len(fields) >= 2 && (fields[0] == "ipv4" || fields[0] == "ipv6") {
		family = fields[0]
		fields = fields[2:]
	}
	if len(fields) < 11 {
		return key, client, false
	}
	key.proto = fields[0]
	switch key.proto {
	case "tcp":
		if fields[3] != "ESTABLISHED" {
			return key, client, false
		}
	case "udp":
	default:
		return key, client, false
	}
	var tuple [2]struct {
		src, dst     netip.Addr
		sport, dport uint16
	}
	names := [...]string{"src", "dst", "sport", "dport"}
	n := 0
	for _, f := range fields[3:] {
		if f == "[UNREPLIED]" || f == "[DYING]" {
			return key, client, false
		}
		name, value, _ := strings.Cut(f, "=")
		switch name {
		case "src", "dst", "sport", "dport":
		default:
			continue
		}
		if n >= 8 || name != names[n%4] {
			return key, client, false
		}
		t := &tuple[n/4]
		if n%4 < 2 {
			a, err := netip.ParseAddr(value)
			a = a.Unmap()
			if err != nil || a.Zone() != "" || a.IsUnspecified() || a.IsMulticast() || (n > 0 && a.BitLen() != tuple[0].src.BitLen()) {
				return key, client, false
			}
			if name == "src" {
				t.src = a
			} else {
				t.dst = a
			}
		} else {
			p, err := strconv.ParseUint(value, 10, 16)
			if err != nil || p == 0 {
				return key, client, false
			}
			if name == "sport" {
				t.sport = uint16(p)
			} else {
				t.dport = uint16(p)
			}
		}
		n++
	}
	orig, reply := tuple[0], tuple[1]
	if n != 8 || family == "ipv4" && !orig.src.Is4() || family == "ipv6" && !orig.src.Is6() {
		return key, client, false
	}
	key.listen = netip.AddrPortFrom(orig.dst, orig.dport)
	key.target = netip.AddrPortFrom(reply.src, reply.sport)
	return key, orig.src, key.listen != key.target
}
