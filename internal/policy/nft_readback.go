package policy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
)

type policyReadState string

const (
	policyCurrent    policyReadState = "current"
	policyDrifted    policyReadState = "drifted"
	policyMissing    policyReadState = "missing"
	policyUnreadable policyReadState = "unreadable"
	probeInterval                    = 10 * time.Second
)

type policyDump struct {
	NFT []map[string]json.RawMessage `json:"nftables"`
}

type nftIdentity struct{ Family, Table, Name, Chain string }

// A newly read reference must describe the structure we just submitted, not a
// bare or partially listed table. This is checked only after our own write;
// subsequent reads compare the full normalized contents against that reference.
func validateAppliedPolicy(dump, script string) error {
	type chainState struct {
		hook  string
		rules int
	}
	wantChains := map[string]chainState{}
	wantSets := map[string]bool{}
	var chain string
	for _, line := range strings.Split(script, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch {
		case len(fields) == 3 && fields[0] == "set":
			wantSets[fields[1]] = true
		case len(fields) == 3 && fields[0] == "chain":
			chain = fields[1]
			wantChains[chain] = chainState{}
		case chain != "" && fields[0] == "}":
			chain = ""
		case chain != "" && len(fields) >= 4 && fields[2] == "hook":
			c := wantChains[chain]
			c.hook = fields[3]
			wantChains[chain] = c
		case chain != "":
			c := wantChains[chain]
			c.rules++
			wantChains[chain] = c
		}
	}
	var doc policyDump
	if err := json.Unmarshal([]byte(dump), &doc); err != nil {
		return err // already parsed for fingerprint; retained for independent callers
	}
	gotChains := map[string]chainState{}
	foundChains := map[string]bool{}
	foundSets := map[string]bool{}
	bad := func() error { return fmt.Errorf("nft 策略应用后读回内容与预期结构不符") }
	for _, entry := range doc.NFT {
		for kind, raw := range entry {
			var v struct {
				Name, Chain, Hook, Type, Policy string
				Prio                            int
			}
			switch kind {
			case "metainfo", "table", "element":
				continue
			case "chain", "rule", "set":
				if json.Unmarshal(raw, &v) != nil {
					return bad()
				}
			default:
				return bad()
			}
			switch kind {
			case "chain":
				want, ok := wantChains[v.Name]
				if !ok || foundChains[v.Name] || v.Hook != want.hook || v.Type != "filter" || v.Policy != "accept" || v.Prio != policyPriority {
					return bad()
				}
				foundChains[v.Name] = true
				c := gotChains[v.Name]
				c.hook = v.Hook
				gotChains[v.Name] = c
			case "rule":
				c := gotChains[v.Chain]
				c.rules++
				gotChains[v.Chain] = c
			case "set":
				if !wantSets[v.Name] || foundSets[v.Name] {
					return bad()
				}
				foundSets[v.Name] = true
			}
		}
	}
	if len(foundSets) != len(wantSets) || len(foundChains) != len(wantChains) || len(gotChains) != len(wantChains) {
		return bad()
	}
	for k, v := range wantChains {
		if gotChains[k] != v {
			return bad()
		}
	}
	return nil
}

// Fingerprint the actual owned table, not the existence of a named object or a
// userspace generation token. Ignore only non-semantic dump metadata, handles,
// and ordering of named objects/set elements. Rule order within a chain and
// expression order within a rule are part of the policy. nft -s omits runtime
// counter and limit state; nft -nn avoids name resolution.
func policyFingerprint(dump string) ([32]byte, error) {
	var doc policyDump
	bad := func() ([32]byte, error) { return [32]byte{}, fmt.Errorf("invalid nft policy JSON readback") }
	if json.Unmarshal([]byte(dump), &doc) != nil || doc.NFT == nil {
		return bad()
	}
	var objects []string
	rules := make(map[string][]string)
	tables := 0
	for _, entry := range doc.NFT {
		if len(entry) != 1 {
			return bad()
		}
		for kind, raw := range entry {
			if kind == "metainfo" {
				continue
			}
			var id nftIdentity
			var values map[string]any
			d := json.NewDecoder(strings.NewReader(string(raw)))
			d.UseNumber()
			if json.Unmarshal(raw, &id) != nil || d.Decode(&values) != nil || values == nil || id.Family != "inet" {
				return bad()
			}
			if kind == "table" && id.Name == PolicyTable {
				tables++
			} else if kind == "table" || id.Table != PolicyTable {
				return bad()
			}
			delete(values, "handle")
			if kind == "set" || kind == "map" || kind == "element" {
				// Element representation (addresses/ranges) is supplied by the
				// same nft reader; only iteration order can differ harmlessly.
				if elems, ok := values["elem"].([]any); ok {
					canonical := make([]string, 0, len(elems))
					for _, item := range elems {
						b, _ := json.Marshal(item)
						canonical = append(canonical, string(b))
					}
					sort.Strings(canonical)
					if len(canonical) == 0 {
						delete(values, "elem")
					} else {
						values["elem"] = canonical
					}
				}
				if flags, ok := values["flags"].([]any); ok {
					sort.Slice(flags, func(i, j int) bool { return fmt.Sprint(flags[i]) < fmt.Sprint(flags[j]) })
				}
			}
			b, _ := json.Marshal(values)
			if kind == "rule" {
				if id.Chain == "" || values["expr"] == nil {
					return bad()
				}
				rules[id.Chain] = append(rules[id.Chain], string(b))
			} else {
				objects = append(objects, kind+":"+string(b))
			}
		}
	}
	if tables != 1 {
		return bad()
	}
	sort.Strings(objects)
	b, _ := json.Marshal(struct {
		Objects []string
		Rules   map[string][]string
	}{objects, rules})
	return sha256.Sum256(b), nil
}

func confirmsPolicyTableAbsent(dump string) bool {
	var doc policyDump
	if json.Unmarshal([]byte(dump), &doc) != nil || doc.NFT == nil {
		return false
	}
	for _, entry := range doc.NFT {
		if len(entry) != 1 {
			return false
		}
		if _, ok := entry["metainfo"]; ok {
			continue
		}
		var id nftIdentity
		if json.Unmarshal(entry["table"], &id) != nil || id.Family == "" || id.Name == "" || id.Family == "inet" && id.Name == PolicyTable {
			return false
		}
	}
	return true
}

func (s *Service) readPolicy(ctx context.Context, appliedScript string) (policyReadState, [32]byte, error) {
	// Unit tests that only exercise write/transaction logic do not use netlink.
	// A command hook enables complete readback testing along the production path.
	run := s.nftRead
	if run == nil && s.nftApply != nil {
		if appliedScript != "" || s.tableProbe == nil && s.enforcementInitialized || s.tableProbe != nil && s.tableProbe() {
			return policyCurrent, [32]byte{}, nil
		}
		return policyMissing, [32]byte{}, nil
	}
	if run == nil {
		run = firewall.RunCmd
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rc, out, detail := run(ctx, "nft", "-j", "-nn", "-s", "list", "table", "inet", PolicyTable)
	if rc == 0 {
		hash, err := policyFingerprint(out)
		if err != nil {
			return policyUnreadable, [32]byte{}, err
		}
		if appliedScript != "" {
			if err = validateAppliedPolicy(out, appliedScript); err != nil {
				return policyDrifted, [32]byte{}, err
			}
		}
		return policyCurrent, hash, nil
	}
	// A list failure is not evidence of absence: permissions, timeouts and
	// malformed responses must never be mistaken for a deleted table.
	if rc, out, _ = run(ctx, "nft", "-j", "list", "tables"); rc == 0 && confirmsPolicyTableAbsent(out) {
		return policyMissing, [32]byte{}, nil
	}
	if strings.TrimSpace(detail) == "" {
		detail = "nft list table failed"
	}
	return policyUnreadable, [32]byte{}, fmt.Errorf("无法读取 nft 策略表: %s", strings.TrimSpace(detail))
}

func (s *Service) verifyPolicy(ctx context.Context, force bool) (policyReadState, error) {
	now := s.now()
	if !force && s.policyReadState != "" && now.Sub(s.lastProbeAt) < probeInterval {
		return s.policyReadState, s.policyReadError
	}
	state, hash, err := s.readPolicy(ctx, "")
	if state == policyCurrent && (!s.policyHasReference || s.policyReference != hash) {
		state = policyDrifted
	}
	s.lastProbeAt, s.policyReadState, s.policyReadError = now, state, err
	return state, err
}

// SetTableProbe is a legacy write-only test hook; production always reads JSON.
func (s *Service) SetTableProbe(fn func() bool) { s.tableProbe = fn }
