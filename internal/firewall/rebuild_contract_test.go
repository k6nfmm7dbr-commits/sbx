package firewall

import (
	"context"
	"strings"
	"testing"
)

func TestLiveUpdateKeepsNamedObjectsAndEpoch(t *testing.T) {
	list := loadRuleNodes()
	live := Snapshot{
		"sbx_epoch_7": {}, "sbx_sys_i": {1000, 11}, "sbx_sys_o": {2000, 12},
		"sbx_n1_i": {700, 5}, "sbx_n1_o": {500, 4}, // removed
		CTActivateCounter: {300, 3},
	}
	batch := GenNFTUpdate(list[1:], live, 8)
	for _, forbidden := range []string{"delete ", "reset ", "flush table", "flush ruleset", "sbx_epoch_", "sbx_n1_", "add counter inet sbx_traffic sbx_sys_", "add counter inet sbx_traffic sbx_ct_activate"} {
		if strings.Contains(batch, forbidden) {
			t.Errorf("unexpected %q in live batch:\n%s", forbidden, batch)
		}
	}
	for _, required := range []string{
		"flush chain inet sbx_traffic sbx_in", "flush chain inet sbx_traffic sbx_out", "flush chain inet sbx_traffic sbx_ct",
		"add counter inet sbx_traffic sbx_n2_i", "add counter inet sbx_traffic sbx_n2_o",
		"add rule inet sbx_traffic sbx_in counter name sbx_sys_i",
		"add rule inet sbx_traffic sbx_ct ct state new counter name sbx_ct_activate",
	} {
		if !strings.Contains(batch, required) {
			t.Errorf("missing %q in live batch:\n%s", required, batch)
		}
	}
}

func TestBootstrapRepairIsExclusiveAndRefreshesEpoch(t *testing.T) {
	bootstrap := GenNFT(loadRuleNodes(), 7)
	legacy := strings.Replace(bootstrap, nftCreateTable,
		"table inet sbx_traffic\ndelete table inet sbx_traffic\ntable inet sbx_traffic {\n", 1)
	want := GenNFT(loadRuleNodes(), 9)
	for _, script := range []string{bootstrap, legacy} {
		got, err := repairScript(script, 9)
		if err != nil || got != want || strings.Contains(got, "delete table") || !strings.Contains(got, "create table inet sbx_traffic\ntable inet sbx_traffic {") {
			t.Fatalf("repair did not produce an exclusive fresh table: %v\n%s", err, got)
		}
	}
	if _, err := repairScript("flush ruleset\n", 9); err == nil {
		t.Fatal("repair accepted an unrecognized script")
	}
}

func TestNftIncompleteDumpDoesNotPermitMutation(t *testing.T) {
	for _, payload := range []string{
		`{"nftables":[{"counter":{"name":"sbx_n1_i","bytes":99,"packets":1}}`,
		`{"nftables":[{"counter":{"name":"sbx_n1_i","bytes":99,"packets":1}}]`,
		`{"nftables":[{"counter":{"name":"sbx_epoch_9"}},{"counter":{"name":"sbx_epoch_10"}}]}`,
	} {
		restore := swapRunCmd(func(context.Context, ...string) (int, string, string) { return 0, payload, "" })
		snap, err := NewNft("").Read(context.Background())
		restore()
		if err == nil || IsLookup(err) || snap != nil {
			t.Errorf("malformed snapshot accepted: %v %v for %q", snap, err, payload)
		}
	}
}

func TestExistingEmptyTableKeepsLookupContractAndSupportsExplicitApply(t *testing.T) {
	restore := swapRunCmd(func(context.Context, ...string) (int, string, string) {
		return 0, `{"nftables":[]}`, ""
	})
	defer restore()
	snap, err := NewNft("").Read(context.Background())
	if !IsLookup(err) || snap == nil {
		t.Fatalf("empty existing table must be LookupError with a non-nil snapshot: %v %v", snap, err)
	}
	batch := GenNFTUpdate(nil, snap, 91)
	if !strings.Contains(batch, "add counter inet sbx_traffic sbx_epoch_91") || strings.Contains(batch, "delete table") || strings.Contains(batch, "create table") {
		t.Fatalf("explicit apply did not populate the existing empty table in-place:\n%s", batch)
	}
}
