package policy

import (
	"context"
	"strings"
	"testing"
	"time"
)

const nftPolicyFixture = `{"nftables":[{"metainfo":{"json_schema_version":1}},{"table":{"family":"inet","name":"sbx_policy","handle":1}},{"set":{"family":"inet","table":"sbx_policy","name":"paused_ports","type":"inet_service","flags":["interval"],"elem":[31001],"handle":2}},{"chain":{"family":"inet","table":"sbx_policy","name":"policy_in","type":"filter","hook":"input","prio":200,"policy":"accept"}},{"chain":{"family":"inet","table":"sbx_policy","name":"policy_out","type":"filter","hook":"output","prio":200,"policy":"accept"}},{"rule":{"family":"inet","table":"sbx_policy","chain":"policy_in","handle":4,"expr":[{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"dport"}},"right":"@paused_ports"}},{"drop":null}]}},{"rule":{"family":"inet","table":"sbx_policy","chain":"policy_in","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"udp","field":"dport"}},"right":"@paused_ports"}},{"drop":null}]}},{"rule":{"family":"inet","table":"sbx_policy","chain":"policy_out","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"tcp","field":"sport"}},"right":"@paused_ports"}},{"drop":null}]}},{"rule":{"family":"inet","table":"sbx_policy","chain":"policy_out","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"udp","field":"sport"}},"right":"@paused_ports"}},{"drop":null}]}}]}`

func TestPolicyReadbackRepairsDriftAndDistinguishesMissingFromUnreadable(t *testing.T) {
	p := newTestService(t)
	seedNode(t, p, 1, "vless", 31001)
	ctx := context.Background()
	if err := p.UpsertConfig(ctx, Config{NodeID: "1", Paused: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p.SetClock(func() time.Time { return now })
	var dump string
	var readFailure, missing bool
	applies := 0
	p.SetNFTApply(func(context.Context, string) error {
		applies++
		dump, missing = nftPolicyFixture, false
		return nil
	})
	p.nftRead = func(_ context.Context, args ...string) (int, string, string) {
		if readFailure {
			return 1, "", "injected read failure"
		}
		if missing {
			if args[len(args)-1] == "tables" {
				return 0, `{"nftables":[{"table":{"family":"inet","name":"another_table"}}]}`, ""
			}
			return 1, "", "not found"
		}
		return 0, dump, ""
	}
	step := func() error {
		now = now.Add(probeInterval)
		return p.Reconcile(ctx)
	}
	if err := step(); err != nil || applies != 1 || p.policyReadState != policyCurrent {
		t.Fatalf("first confirmation: %v, state %s, applies %d", err, p.policyReadState, applies)
	}
	dump = strings.Replace(dump, `"handle":1`, `"handle":18`, 1)
	if err := step(); err != nil || applies != 1 {
		t.Fatalf("handle-only change forced apply: %v, %d", err, applies)
	}
	readFailure = true
	if err := step(); err == nil || applies != 1 || p.policyReadState != policyUnreadable || p.ProvinceStatus("1", []string{"广东"}) != "unreadable" {
		t.Fatalf("unreadable conflated with deletion or success: %v, state %s, applies %d", err, p.policyReadState, applies)
	}
	readFailure = false
	dump = strings.Replace(dump, `"elem":[31001]`, `"elem":[]`, 1)
	if err := step(); err != nil || applies != 2 || p.policyReadState != policyCurrent {
		t.Fatalf("set drift not repaired: %v, state %s, applies %d", err, p.policyReadState, applies)
	}
	missing = true
	if err := step(); err != nil || applies != 3 || p.policyReadState != policyCurrent {
		t.Fatalf("confirmed deletion not repaired: %v, state %s, applies %d", err, p.policyReadState, applies)
	}
}

func TestPostApplyReadbackRejectsIncompletePolicy(t *testing.T) {
	p := newTestService(t)
	seedNode(t, p, 1, "vless", 31001)
	ctx := context.Background()
	if err := p.UpsertConfig(ctx, Config{NodeID: "1", Paused: true}); err != nil {
		t.Fatal(err)
	}
	p.nftRead = func(context.Context, ...string) (int, string, string) {
		return 0, `{"nftables":[{"table":{"family":"inet","name":"sbx_policy"}}]}`, ""
	}
	if err := p.Reconcile(ctx); err == nil || p.policyHasReference || p.policyReadState != policyDrifted {
		t.Fatalf("bare table accepted: err %v, state %s", err, p.policyReadState)
	}
}
