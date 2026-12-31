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
	m, err := NewMeter(s.db, loc)
	if err != nil {
		return err
	}
	s.meter = m
	if a, ok := s.apply.(*trackedApply); ok {
		a.meter = m
	} else if s.apply != nil {
		s.apply = &trackedApply{applier: s.apply, meter: m}
	}
	return nil
}
func (s *Store) Summary() map[int64]Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.samplingOK || s.meter == nil {
		return nil
	}
	// Also refresh the day boundary when no rule is running.
	stats, err := s.meter.Stats(context.Background())
	if err != nil {
		return nil
	}
	return stats
}
func (s *Store) History(ctx context.Context, id int64) ([]Day, error) {
	return s.HistoryPage(ctx, id, "", 0)
}
func (s *Store) HistoryPage(ctx context.Context, id int64, before string, limit int) ([]Day, error) {
	if s.meter == nil {
		return nil, ErrInvalid
	}
	return s.meter.HistoryPage(ctx, id, before, limit)
}

func (m *Meter) clearStopped() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.rates {
		if !m.enabled[id] {
			delete(m.rates, id)
			st := m.stats[id]
			st.RateUp, st.RateDown = 0, 0
			m.stats[id] = st
		}
	}
}

// Never synthesize a zero for an absent direction: that would reset its
// baseline. Ignore noncanonical names and objects outside our own table.
func counterPairs(raw []byte) (map[int64]Usage, error) {
	var doc struct {
		Nftables []struct {
			Counter *struct {
				Family, Table, Name string
				Bytes               *int64
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	values := map[int64]Usage{}
	flags := map[int64]int{}
	for _, obj := range doc.Nftables {
		c := obj.Counter
		if c == nil || c.Family != "inet" || c.Table != "sbx_meter" {
			continue
		}
		digits, up := strings.CutPrefix(c.Name, "up")
		if !up {
			var ok bool
			digits, ok = strings.CutPrefix(c.Name, "down")
			if !ok {
				continue
			}
		}
		id, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != digits {
			continue
		}
		bit := 2
		if up {
			bit = 1
		}
		if c.Bytes == nil || *c.Bytes < 0 || flags[id]&bit != 0 {
			return nil, ErrInvalid
		}
		v := values[id]
		if up {
			v.Up = *c.Bytes
		} else {
			v.Down = *c.Bytes
		}
		values[id] = v
		flags[id] |= bit
	}
	for id, flag := range flags {
		if flag != 3 {
			delete(values, id)
		}
	}
	return values, nil
}

// Only sweep after an accepted nft batch, outside the config transaction.
// Disabled IDs still own their counters. For deleted IDs require a complete
// pair plus a persisted baseline or a previously applied rule.
func (s *Store) retired(ctx context.Context, values map[int64]Usage) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sbx_forward`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	live := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		live[id] = true
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	m := s.meter
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(ctx, m.now().In(m.loc)); err != nil {
		return nil, err
	}
	var ids []int64
	for id := range values {
		if live[id] || m.enabled[id] {
			continue
		}
		if _, ok := m.raw[id]; ok || m.previouslyEnabled[id] {
			ids = append(ids, id)
		} else {
			delete(values, id)
		}
	}
	return ids, nil
}
func (s *Store) capture(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	raw, e := exec.CommandContext(c, "nft", "-j", "list", "counters", "table", "inet", "sbx_meter").Output()
	if e != nil {
		return e
	}
	values, e := counterPairs(raw)
	if e != nil {
		return e
	}
	m := s.meter
	for id := range m.enabled {
		if _, ok := values[id]; !ok {
			return fmt.Errorf("missing forwarding counters: %d", id)
		}
	}
	var ids []int64
	if m.pending {
		ids, e = s.retired(ctx, values)
		if e != nil {
			return e
		}
	} else {
		for id := range values {
			if !m.enabled[id] {
				delete(values, id)
			}
		}
	}
	if e = m.Sample(ctx, values); e != nil {
		return e
	}
	m.clearStopped()
	s.samplingOK = true
	if len(ids) > 0 {
		var script strings.Builder
		for _, id := range ids {
			fmt.Fprintf(&script, "delete counter inet sbx_meter up%d\ndelete counter inet sbx_meter down%d\n", id, id)
		}
		cmd := exec.CommandContext(c, "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(script.String())
		// Failure leaves all counters intact and must not invalidate the sample.
		if cmd.Run() != nil {
			return nil
		}
	}
	clear(m.previouslyEnabled)
	m.pending = false
	return nil
}
func (s *Store) tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meter == nil || (!s.active && !s.meter.pending) {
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
