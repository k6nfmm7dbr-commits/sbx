package forward

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func (s *Store) ConfigureMeter(loc *time.Location) error {
	var err error
	if loc == nil {
		loc = time.Local
	}
	s.meter, err = NewMeter(s.db, loc)
	return err
}
func (s *Store) Summary() (map[int64]Stats, map[int64]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.samplingOK {
		return nil, cloneAlerts(s.alerts)
	}
	return cloneStats(s.lastStats), cloneAlerts(s.alerts)
}
func (s *Store) History(ctx context.Context, id int64) ([]Day, error) {
	if s.meter == nil {
		return nil, ErrInvalid
	}
	return s.meter.History(ctx, id)
}
func (s *Store) Reset(ctx context.Context, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meter == nil {
		return ErrInvalid
	}
	rs, e := s.List(ctx)
	if e != nil {
		return e
	}
	found := false
	for _, r := range rs {
		if r.ID == id {
			found = true
		}
	}
	if !found {
		return ErrNotFound
	}
	if err := s.capture(ctx); err != nil {
		return err
	}
	if e = s.meter.Reset(ctx, id); e != nil {
		return e
	}
	s.lastStats, e = s.meter.Stats(ctx)
	if e == nil {
		e = s.applyRules(ctx, rs)
	}
	s.unavailable.Store(e != nil)
	return e
}
func (s *Store) capture(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	raw, e := exec.CommandContext(c, "nft", "-j", "list", "counters", "table", "inet", "sbx_meter").Output()
	if e != nil {
		return e
	}
	var doc struct {
		Nftables []struct {
			Counter *struct {
				Name  string
				Bytes int64
			}
		}
	}
	if e = json.Unmarshal(raw, &doc); e != nil {
		return e
	}
	values := map[int64]Usage{}
	flags := map[int64]int{}
	for _, obj := range doc.Nftables {
		if obj.Counter == nil {
			continue
		}
		name := obj.Counter.Name
		digits := strings.TrimPrefix(strings.TrimPrefix(name, "down"), "up")
		id, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		v := values[id]
		switch name {
		case "up" + digits:
			v.Up = obj.Counter.Bytes
			flags[id] |= 1
		case "down" + digits:
			v.Down = obj.Counter.Bytes
			flags[id] |= 2
		default:
			continue
		}
		values[id] = v
	}
	rs, e := s.List(ctx)
	if e != nil {
		return e
	}
	for _, r := range rs {
		if r.Enabled && flags[r.ID] != 3 {
			return fmt.Errorf("missing forwarding counters: %d", r.ID)
		}
	}
	if e = s.meter.Sample(ctx, values); e != nil {
		return e
	}
	stats, e := s.meter.Stats(ctx)
	if e != nil {
		return e
	}
	s.lastStats = stats
	s.samplingOK = true
	return nil
}
func (s *Store) tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return
	}
	err := s.capture(ctx)
	if err != nil {
		s.samplingOK = false
		return
	}
	// 转发只统计流量，不因流量值阻断或暂停规则。
}
func (s *Store) RunMeter(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			s.tick(c)
			cancel()
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Store) Notifications(ctx context.Context) []string { return nil }

func cloneStats(in map[int64]Stats) map[int64]Stats {
	if in == nil {
		return nil
	}
	out := make(map[int64]Stats, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func cloneAlerts(in map[int64]bool) map[int64]bool {
	if in == nil {
		return nil
	}
	out := make(map[int64]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
