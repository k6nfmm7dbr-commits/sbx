package forward

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"strings"
	"sync"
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

const dnsInterval = 5 * time.Second
const dnsRetry = 2 * time.Second

// RefreshRuleDNS reuses the same answer for every rule sharing a host and family.
func (s *Store) RefreshRuleDNS(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrInvalid
	}
	return s.pollDNS(ctx, id)
}
func (s *Store) pollDNS(ctx context.Context, id int64) error {
	version := s.dns.Load()
	view := s.view.Load()
	if view.Syncing {
		return ErrConflict
	}
	keys := map[dnsKey]Rule{}
	found := id == 0
	for _, r := range view.Rules {
		if id != 0 && r.ID != id {
			continue
		}
		found = true
		if !r.Enabled || r.PolicyInvalid || net.ParseIP(r.TargetIP) != nil {
			continue
		}
		keys[r.dnsKey()] = r
	}
	if !found {
		return ErrNotFound
	}
	if len(keys) == 0 {
		if id != 0 {
			return fmt.Errorf("%w: 请选择启用中的域名规则", ErrInvalid)
		}
		return nil
	}
	if !s.Ready() {
		return s.RefreshDNS(ctx)
	}
	if version == nil {
		return s.RefreshDNS(ctx)
	}
	old := *version
	next := maps.Clone(old)
	// A timeout on one host must not discard another host's new address.
	batch, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first error
	jobs := make(chan Rule, len(keys))
	for _, r := range keys {
		jobs <- r
	}
	close(jobs)
	for i := 0; i < min(8, len(keys)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				resolved, e := s.resolve(batch, []Rule{r}, old, true)
				mu.Lock()
				if e != nil {
					if first == nil {
						first = e
					}
				} else {
					maps.Copy(next, resolved)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if maps.Equal(old, next) {
		return first
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dns.Load() != version || !s.Ready() || s.syncing != 0 {
		return ErrConflict
	}
	s.beginSync()
	var committed []Rule
	defer func() { s.endSync(committed) }()
	if s.active && s.meter != nil {
		if err := s.capture(ctx); err != nil {
			s.samplingOK = false
		}
	}
	if err := s.applyRules(ctx, view.Rules, next); err != nil {
		s.unavailable.Store(true)
		return err
	}
	s.dns.Store(&next)
	committed = view.Rules
	return first
}
func (s *Store) RunDNS(ctx context.Context) { s.runDNS(ctx, dnsRetry) }
func (s *Store) runDNS(ctx context.Context, retryInterval time.Duration) {
	delay := dnsInterval
	if !s.Ready() {
		delay = retryInterval
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var lastWarn time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			var err error
			if !s.Ready() {
				err = s.RefreshDNS(ctx)
			} else {
				err = s.pollDNS(ctx, 0)
			}
			if ctx.Err() != nil {
				return
			}
			delay = dnsInterval
			if err != nil || !s.Ready() {
				delay = retryInterval
				if time.Since(lastWarn) >= time.Minute {
					slog.Warn("转发地址刷新未完全成功，将重试", "err", err)
					lastWarn = time.Now()
				}
			}
			timer.Reset(delay)
		}
	}
}
