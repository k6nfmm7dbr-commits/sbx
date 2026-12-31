package forward

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// Called under Store.mu, including rollback. Never access SQLite here:
// the caller can hold the only database connection in a transaction.
type trackedApply struct {
	applier  Applier
	previous []Rule
	meter    *Meter
}

func (a *trackedApply) Apply(ctx context.Context, rs []Rule) error {
	var err error
	if run, ok := a.applier.(NftApplyFunc); ok {
		full := RenderNFT(rs)
		keep := retainedUsers(a.previous, rs)
		prefix, _, found := strings.Cut(full, "add table inet sbx_meter\n")
		if found && len(keep) > 0 {
			err = run(ctx, prefix+renderGate(rs, a.previous, keep))
			// nft batches are atomic. Missing objects or older kernels can
			// reject the incremental transaction; retry the proven full form.
			if err != nil && ctx.Err() == nil {
				err = run(ctx, full)
			}
		} else {
			err = run(ctx, full)
		}
	} else {
		err = a.applier.Apply(ctx, rs)
	}
	if err != nil {
		// A killed nft process may have submitted its batch already.
		a.previous = nil
		return err
	}
	a.previous = slices.Clone(rs)
	enabled := map[int64]bool{}
	for i, r := range rs {
		if r.Enabled {
			enabled[r.ID] = true
		}
		if r.Policy != nil {
			p := *r.Policy
			p.CIDRs = slices.Clone(p.CIDRs)
			p.Provinces = slices.Clone(p.Provinces)
			a.previous[i].Policy = &p
		}
	}
	m := a.meter
	if m.previouslyEnabled == nil {
		m.previouslyEnabled = make(map[int64]bool)
	}
	for id := range m.enabled {
		if !enabled[id] {
			m.previouslyEnabled[id] = true
		}
	}
	m.enabled = enabled
	_, m.pending = a.applier.(NftApplyFunc)
	m.clearStopped()
	return nil
}
func retainedUsers(previous, next []Rule) map[int64]bool {
	old := map[int64]Rule{}
	for _, r := range previous {
		if r.Enabled && r.Policy != nil && r.Policy.MaxIPs > 0 {
			old[r.ID] = r
		}
	}
	keep := map[int64]bool{}
	for _, r := range next {
		if prior, ok := old[r.ID]; ok && reflect.DeepEqual(prior, r) {
			keep[r.ID] = true
		}
	}
	return keep
}

// One bounded snapshot for the local conntrack namespace. A rule change
// (including a changed resolved address) can never reuse an old snapshot.
type onlineSnapshot struct {
	key     string
	done    chan struct{}
	expires time.Time
	rows    map[int64][]OnlineIP
	err     error
}
type onlineCache struct {
	mu      sync.Mutex
	current *onlineSnapshot
}

var localOnline onlineCache

func CachedOnline(ctx context.Context, rs []Rule) (map[int64][]OnlineIP, error) {
	return localOnline.read(ctx, rs, ReadOnline)
}
func (c *onlineCache) read(ctx context.Context, rs []Rule, read func(context.Context, []Rule) (map[int64][]OnlineIP, error)) (map[int64][]OnlineIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(rs)
	if err != nil {
		return nil, err
	}
	key := string(data)
	c.mu.Lock()
	v := c.current
	if v == nil || v.key != key || !v.expires.IsZero() && !time.Now().Before(v.expires) {
		v = &onlineSnapshot{key: key, done: make(chan struct{})}
		c.current = v
		c.mu.Unlock()
		rows, err := read(ctx, rs)
		c.mu.Lock()
		v.rows, v.err = rows, err
		v.expires = time.Now().Add(2 * time.Second)
		if err != nil && c.current == v {
			c.current = nil
		}
		close(v.done)
		c.mu.Unlock()
	} else {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-v.done:
		}
	}
	if v.err != nil {
		return nil, v.err
	}
	out := make(map[int64][]OnlineIP, len(v.rows))
	for id, ips := range v.rows {
		out[id] = slices.Clone(ips)
	}
	return out, nil
}
