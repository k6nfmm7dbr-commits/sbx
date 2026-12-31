package forward

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type dnsKey struct{ host, network string }
type answers map[dnsKey]answer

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

func numeric(r Rule) (Rule, error) {
	if net.ParseIP(r.TargetIP) == nil {
		r.TargetIP = r.ResolvedIP
	}
	if net.ParseIP(r.TargetIP) == nil {
		return r, fmt.Errorf("%w: 目标域名尚未解析", ErrInvalid)
	}
	return r, Validate(r)
}

const (
	dnsInterval = 5 * time.Second
	dnsRetry    = 2 * time.Second
	dnsTimeout  = 4 * time.Second
	dnsMaxAge   = 5 * time.Minute
)

type answer struct {
	ip               string
	success, checked time.Time
	stale            bool
}

func (a answer) valid(now time.Time) bool {
	return a.ip != "" && !a.success.After(now) && now.Sub(a.success) < dnsMaxAge
}
func isDomain(r Rule) bool { return r.Enabled && !r.PolicyInvalid && net.ParseIP(r.TargetIP) == nil }
func domainKeys(rs []Rule) map[dnsKey]bool {
	keys := map[dnsKey]bool{}
	for _, r := range rs {
		if isDomain(r) {
			keys[r.dnsKey()] = true
		}
	}
	return keys
}
func usable(k dnsKey, ip netip.Addr) bool {
	return ip.IsValid() && ip.Zone() == "" && ip.Is4() == (k.network == "ip4") && !ip.IsUnspecified() && !ip.IsMulticast()
}

func (s *Store) loadDNS(rs []Rule) error {
	if _, e := s.db.Exec(`CREATE TABLE IF NOT EXISTS sbx_forward_dns(host TEXT NOT NULL,network TEXT NOT NULL,ip TEXT NOT NULL,success INTEGER NOT NULL,PRIMARY KEY(host,network))`); e != nil {
		return e
	}
	rows, e := s.db.Query(`SELECT host,network,ip,success FROM sbx_forward_dns WHERE typeof(success)='integer'`)
	if e != nil {
		return e
	}
	defer rows.Close()
	keys := domainKeys(rs)
	m := answers{}
	for rows.Next() {
		var k dnsKey
		var a answer
		var stamp int64
		if e = rows.Scan(&k.host, &k.network, &a.ip, &stamp); e != nil {
			return e
		}
		a.success = time.UnixMilli(stamp)
		a.stale = true
		ip, err := netip.ParseAddr(a.ip)
		if keys[k] && validHost(k.host) && a.valid(time.Now()) && err == nil && usable(k, ip.Unmap()) {
			a.ip = ip.Unmap().String()
			m[k] = a
		}
	}
	s.dns.Store(&m)
	return rows.Err()
}

type dnsWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveDNS(ctx context.Context, w dnsWriter, old, next answers) error {
	for k := range old {
		if _, ok := next[k]; !ok {
			if _, e := w.ExecContext(ctx, `DELETE FROM sbx_forward_dns WHERE host=? AND network=?`, k.host, k.network); e != nil {
				return e
			}
		}
	}
	for k, a := range next {
		if a.ip != "" && !a.stale && a != old[k] {
			if _, e := w.ExecContext(ctx, `INSERT INTO sbx_forward_dns(host,network,ip,success) VALUES(?,?,?,?)
 ON CONFLICT(host,network) DO UPDATE SET ip=excluded.ip,success=excluded.success
 WHERE ip!=excluded.ip OR success>excluded.success OR success<=excluded.success-30000 OR typeof(success)!='integer' `, k.host, k.network, a.ip, a.success.UnixMilli()); e != nil {
				return e
			}
		}
	}
	return nil
}

type dnsFlight struct {
	done chan struct{}
	a    answer
	err  error
}

// Coalesce manual, scheduled and write-time requests, never holding Store.mu.
func (s *Store) queryDNS(ctx context.Context, k dnsKey, old answer) (answer, error) {
	f := &dnsFlight{done: make(chan struct{})}
	if v, loaded := s.flights.LoadOrStore(k, f); loaded {
		other := v.(*dnsFlight)
		select {
		case <-ctx.Done():
			return answer{}, ctx.Err()
		case <-other.done:
			return other.a, other.err
		}
	}
	defer s.flights.Delete(k)
	defer close(f.done)
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	lookup := s.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	var ips []netip.Addr
	if validHost(k.host) {
		ips, f.err = lookup(ctx, k.network, k.host)
	}
	now := time.Now()
	f.a.checked = now
	if ctx.Err() != nil {
		f.err = ctx.Err()
	}
	if f.err == nil {
		for _, ip := range ips {
			ip = ip.Unmap()
			if usable(k, ip) && (f.a.ip == "" || ip.String() == old.ip) {
				f.a.ip = ip.String()
			}
		}
		if f.a.ip != "" {
			f.a.success = now
			return f.a, nil
		}
		f.err = fmt.Errorf("没有有效的 IPv%s 地址", k.network[2:])
	}
	f.err = fmt.Errorf("%w: 域名 %s 解析失败: %w", ErrInvalid, k.host, f.err)
	f.a.stale = true
	if old.valid(now) {
		f.a.ip = old.ip
		f.a.success = old.success
	}
	return f.a, f.err
}

// Each job gets its own timeout starting when a worker becomes available.
func (s *Store) batch(ctx context.Context, keys map[dnsKey]bool, old answers) (answers, error) {
	next := answers{}
	var first error
	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan dnsKey, len(keys))
	for k := range keys {
		jobs <- k
	}
	close(jobs)
	for i := 0; i < min(8, len(keys)); i++ {
		wg.Go(func() {
			for k := range jobs {
				if ctx.Err() != nil {
					return
				}
				a, e := s.queryDNS(ctx, k, old[k])
				mu.Lock()
				next[k] = a
				if first == nil {
					first = e
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return next, first
}

func (s *Store) RefreshDNS(ctx context.Context) error { return s.refresh(ctx, false) }
func (s *Store) refresh(ctx context.Context, force bool) error {
	if !force && s.Ready() {
		return s.pollDNS(ctx, 0)
	}
	s.mu.Lock()
	if s.syncing != 0 {
		s.mu.Unlock()
		return ErrConflict
	}
	s.unavailable.Store(true)
	s.beginSync()
	s.mu.Unlock()
	var committed []Rule
	rs, e := list(ctx, s.db)
	old := s.currentDNS()
	var next answers
	if e == nil {
		// Lookup errors are isolated in their answers. Store errors and
		// cancellation, unlike per-host timeouts, abort recovery.
		// Bound startup independently of the number of temporarily unreachable names.
		keys := domainKeys(rs)
		resolveCtx, cancel := context.WithTimeout(ctx, dnsTimeout)
		next, _ = s.batch(resolveCtx, keys, old)
		cancel()
		for k := range keys {
			if _, ok := next[k]; !ok {
				a := old[k]
				a.stale = true
				next[k] = a
			}
		}
		e = ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.endSync(committed) }()
	if e != nil {
		return e
	}
	if s.meter != nil && (force || !s.active) {
		_, e = s.meter.Stats(ctx)
		s.samplingOK = e == nil
		if e != nil {
			return e
		}
	}
	if e = s.installDNS(ctx, rs, old, next, true); e != nil {
		return e
	}
	committed = rs
	return nil
}

// Called under Store.mu. A status-only transition must not reload nft.
func (s *Store) installDNS(ctx context.Context, rs []Rule, old, next answers, force bool) error {
	now := time.Now()
	for k, a := range next {
		if a.ip != "" && !a.valid(now) {
			a.ip = ""
			a.stale = true
			next[k] = a
		}
	}
	if e := saveDNS(ctx, s.db, old, next); e != nil {
		return e
	}
	changed := force
	for k, a := range next {
		if a.ip != old[k].ip {
			changed = true
			break
		}
	}
	if changed {
		if s.active && s.meter != nil {
			if e := s.capture(ctx); e != nil {
				s.samplingOK = false
			}
		}
		if e := s.applyRules(ctx, rs, next); e != nil {
			s.unavailable.Store(true)
			return e
		}
	}
	if force {
		if _, e := s.db.ExecContext(ctx, clearPending); e != nil {
			return e
		}
		s.unavailable.Store(false)
	}
	s.dns.Store(&next)
	return nil
}
func (s *Store) RefreshRuleDNS(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrInvalid
	}
	return s.pollDNS(ctx, id)
}
func (s *Store) pollDNS(ctx context.Context, id int64) error {
	view := s.view.Load()
	if view.Syncing {
		return ErrConflict
	}
	keys := domainKeys(view.Rules)
	if id != 0 {
		found := false
		for _, r := range view.Rules {
			if r.ID == id {
				found = true
				if !isDomain(r) {
					return fmt.Errorf("%w: 请选择启用中的域名规则", ErrInvalid)
				}
				keys = map[dnsKey]bool{r.dnsKey(): true}
				break
			}
		}
		if !found {
			return ErrNotFound
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return s.pollKeys(ctx, keys, id)
}
func (s *Store) pollKeys(ctx context.Context, keys map[dnsKey]bool, id int64) error {
	old := s.currentDNS()
	results, first := s.batch(ctx, keys, old)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.Ready() || s.syncing != 0 {
		if first != nil {
			return first
		}
		return ErrConflict
	}
	rs := s.view.Load().Rules
	live := domainKeys(rs)
	if id != 0 {
		matched := false
		for _, r := range rs {
			if r.ID == id && isDomain(r) && keys[r.dnsKey()] {
				matched = true
			}
		}
		if !matched {
			return ErrConflict
		}
	}
	// Other names may have committed while we waited. Merge only live keys
	// and never overwrite a newer result for the same name.
	current := s.currentDNS()
	next := maps.Clone(current)
	for k, a := range results {
		if live[k] && !a.checked.Before(current[k].checked) {
			next[k] = a
		} else if id != 0 && first == nil {
			return ErrConflict
		}
	}
	if maps.Equal(current, next) {
		return first
	}
	// A refreshed timestamp alone does not change the published view.
	visible := false
	now := time.Now()
	for k, a := range next {
		if a.ip != current[k].ip || a.stale != current[k].stale || (a.ip != "" && !a.valid(now)) {
			visible = true
			break
		}
	}
	if !visible {
		if err := saveDNS(ctx, s.db, current, next); err != nil {
			return err
		}
		s.dns.Store(&next)
		return first
	}
	var committed []Rule
	s.beginSync()
	defer func() { s.endSync(committed) }()
	if e := s.installDNS(ctx, rs, current, next, false); e != nil {
		return e
	}
	committed = rs
	return first
}

func (s *Store) RunDNS(ctx context.Context) { s.runDNS(ctx, dnsRetry) }
func (a answer) due(retry time.Duration) time.Time {
	delay := dnsInterval
	if a.stale || a.ip == "" {
		delay = retry
	}
	return a.checked.Add(delay)
}
func (s *Store) runDNS(ctx context.Context, retry time.Duration) {
	tick := time.NewTicker(min(200*time.Millisecond, retry))
	defer tick.Stop()
	type result struct {
		k   dnsKey
		err error
	}
	done := make(chan result, 8)
	busy := map[dnsKey]bool{}
	var wg sync.WaitGroup
	defer wg.Wait()
	var lastWarn, recoverAt time.Time
	warn := func(e error) {
		if e != nil && time.Since(lastWarn) >= time.Minute && ctx.Err() == nil {
			slog.Warn("转发地址刷新未完全成功，将重试", "err", e)
			lastWarn = time.Now()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-done:
			delete(busy, r.k)
			warn(r.err)
		case now := <-tick.C:
			if !s.Ready() {
				if !now.Before(recoverAt) {
					warn(s.RefreshDNS(ctx))
					recoverAt = time.Now().Add(retry)
				}
				continue
			}
			view := s.view.Load()
			if view.Syncing {
				continue
			}
			old := s.currentDNS()
			for k := range domainKeys(view.Rules) {
				if len(busy) >= cap(done) {
					break
				}
				if busy[k] || now.Before(old[k].due(retry)) {
					continue
				}
				busy[k] = true
				wg.Go(func() { done <- result{k, s.pollKeys(ctx, map[dnsKey]bool{k: true}, 0)} })
			}
		}
	}
}
