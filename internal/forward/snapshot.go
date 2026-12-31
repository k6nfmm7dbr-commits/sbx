package forward

import (
	"maps"
	"slices"
	"time"
)

// Snapshot is one committed generation; caller owns all returned data.
type Snapshot struct {
	Rules            []Rule
	Stats            map[int64]Stats
	Applied, Syncing bool
	day              string
	now              func() time.Time
	loc              *time.Location
}

func copyRules(rs []Rule) []Rule {
	out := slices.Clone(rs)
	for i, r := range out {
		if r.Policy != nil {
			p := *r.Policy
			p.CIDRs = slices.Clone(p.CIDRs)
			p.Provinces = slices.Clone(p.Provinces)
			out[i].Policy = &p
		}
	}
	return out
}

// Under Store.mu (or during construction). Never query SQLite here.
// nil retains the previous committed rules, including their DNS answers.
func (s *Store) publish(rs []Rule) {
	v := Snapshot{Applied: s.Ready() && s.syncing == 0, Syncing: s.syncing > 0}
	if rs == nil {
		v.Rules = s.view.Load().Rules
	} else {
		v.Rules = copyRules(rs)
		dns := s.currentDNS()
		for i, r := range v.Rules {
			if r.PolicyInvalid {
				v.Rules[i].Enabled = false
			} else if isDomain(r) {
				a := dns[r.dnsKey()]
				v.Rules[i].ResolvedIP = a.ip
				switch {
				case a.ip == "":
					v.Rules[i].DNSStatus = "unresolved"
				case a.stale:
					v.Rules[i].DNSStatus = "stale"
				default:
					v.Rules[i].DNSStatus = "ok"
				}

			}
		}
	}
	if m := s.meter; m != nil && s.samplingOK {
		m.mu.Lock()
		v.Stats = maps.Clone(m.stats)
		v.day, v.loc, v.now = m.day, m.loc, m.now
		m.mu.Unlock()
	}
	s.view.Store(&v)
}

func (s *Store) beginSync() {
	s.syncing++
	v := *s.view.Load()
	v.Syncing, v.Applied = true, false
	s.view.Store(&v)
}
func (s *Store) endSync(rs []Rule) {
	s.syncing--
	s.publish(rs)
}

func (s *Store) Snapshot() Snapshot {
	v := *s.view.Load()
	v.Rules = copyRules(v.Rules)
	v.Stats = v.summary()
	return v
}

func (v *Snapshot) summary() map[int64]Stats {
	out := maps.Clone(v.Stats)
	if len(out) == 0 {
		return out
	}
	// No active rules means no samples at midnight. Roll the detached
	// copy by local calendar date without acquiring the meter or database.
	now := v.now().In(v.loc)
	if now.Format(time.DateOnly) != v.day {
		yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
		for id, st := range out {
			st.Yesterday = Usage{}
			if yesterday == v.day {
				st.Yesterday = st.Today
			}
			st.Today = Usage{}
			out[id] = st
		}
	}
	return out
}
