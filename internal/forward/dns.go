package forward

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"strings"
	"time"
)

type dnsKey struct{ host, network string }
type answers map[dnsKey]string

func validHost(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if len(h) == 0 || len(h) > 253 || !strings.ContainsAny(h, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				return false
			}
		}
	}
	return true
}
func (r Rule) dnsKey() dnsKey {
	network := "ip4"
	if net.ParseIP(r.ListenIP).To4() == nil {
		network = "ip6"
	}
	return dnsKey{strings.ToLower(r.TargetIP), network}
}
func (s *Store) currentDNS() answers {
	if p := s.dns.Load(); p != nil {
		return *p
	}
	return nil
}

// Resolve before taking the store mutex or opening a transaction. One budget
// covers the entire batch; prefer the current address across RR rotations.
func (s *Store) resolve(ctx context.Context, rs []Rule, old answers, refresh bool) (answers, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	lookup := s.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	out := answers{}
	for _, r := range rs {
		if !r.Enabled || r.PolicyInvalid || net.ParseIP(r.TargetIP) != nil {
			continue
		}
		if err := Validate(r); err != nil {
			return nil, err
		}
		k := r.dnsKey()
		if out[k] != "" {
			continue
		}
		if !refresh && old[k] != "" {
			out[k] = old[k]
			continue
		}
		ips, err := lookup(ctx, k.network, k.host)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: DNS %s: %w", ErrInvalid, k.host, ctx.Err())
		}
		if err == nil {
			for _, ip := range ips {
				ip = ip.Unmap()
				if !ip.IsValid() || ip.Zone() != "" || ip.Is4() != (k.network == "ip4") || ip.IsUnspecified() || ip.IsMulticast() {
					continue
				}
				if out[k] == "" || ip.String() == old[k] {
					out[k] = ip.String()
				}
			}
		}
		if out[k] == "" {
			return nil, fmt.Errorf("%w: 域名 %s 无法解析为有效的 IPv%s 地址", ErrInvalid, k.host, k.network[2:])
		}
	}
	return out, nil
}

func numeric(r Rule) (Rule, error) {
	if net.ParseIP(r.TargetIP) == nil {
		r.TargetIP = r.ResolvedIP
	}
	if net.ParseIP(r.TargetIP) == nil {
		return r, fmt.Errorf("%w: 目标域名尚未解析", ErrInvalid)
	}
	return r, Validate(r)
}

// RefreshDNS is safe to call periodically even after an unsuccessful Restore.
func (s *Store) RefreshDNS(ctx context.Context) error { return s.refresh(ctx, false) }
func (s *Store) refresh(ctx context.Context, force bool) error {
	var committed []Rule
	version := s.dns.Load()
	resolving := true
	if force {
		s.mu.Lock()
		version = s.dns.Load()
		s.unavailable.Store(true)
		s.beginSync()
		s.mu.Unlock()
		defer func() {
			if resolving {
				s.mu.Lock()
				s.endSync(nil)
				s.mu.Unlock()
			}
		}()
	}
	rs, err := list(ctx, s.db)
	if err != nil {
		return err
	}
	old := s.currentDNS()
	next, err := s.resolve(ctx, rs, old, true)
	// A pending rollback must not depend on a second successful lookup if
	// the last applied addresses are still available in this process.
	if err != nil && !force && !s.Ready() && ctx.Err() == nil && len(old) > 0 {
		complete := true
		for _, r := range rs {
			if r.Enabled && !r.PolicyInvalid && net.ParseIP(r.TargetIP) == nil && old[r.dnsKey()] == "" {
				complete = false
				break
			}
		}
		if complete {
			next, err = s.resolve(ctx, rs, old, false)
		}
	}
	if err != nil {
		return err
	}
	if !force && maps.Equal(next, old) && s.Ready() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	resolving = false
	if !force {
		s.beginSync()
	}
	defer func() { s.endSync(committed) }()
	if version != s.dns.Load() {
		return nil
	}
	if s.meter != nil && (force || !s.active) {
		_, err = s.meter.Stats(ctx)
		s.samplingOK = err == nil
		if err != nil {
			return err
		}
	}
	if s.active && s.meter != nil {
		if e := s.capture(ctx); e != nil {
			s.samplingOK = false
		}
	}
	if err = s.applyRules(ctx, rs, next); err != nil {
		s.unavailable.Store(true)
		return err
	}
	if !s.Ready() {
		if _, err = s.db.ExecContext(ctx, clearPending); err != nil {
			return err
		}
	}
	committed = rs
	s.dns.Store(&next)
	s.unavailable.Store(false)
	return nil
}

func (s *Store) RunDNS(ctx context.Context) {
	s.runDNS(ctx, 5*time.Second)
}
func (s *Store) runDNS(ctx context.Context, retryInterval time.Duration) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	retry := time.NewTicker(retryInterval)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			if !s.Ready() {
				if err := s.RefreshDNS(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("转发规则重放失败", "err", err)
				}
			}
		case <-ticker.C:
			if err := s.RefreshDNS(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("转发地址刷新失败，保留原规则", "err", err)
			}
		}
	}
}
