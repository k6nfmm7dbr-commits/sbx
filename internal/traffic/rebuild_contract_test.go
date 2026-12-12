package traffic

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
)

func TestLiveRuleSwitchRetainsLateBytesThroughCollectorRestart(t *testing.T) {
	env := newEnv(t, 2)
	const node = `[{"id":1,"name":"one","type":"vless","port":443}]`
	setNodes := func(raw string) {
		t.Helper()
		if err := os.WriteFile(env.cfg.NodesFile, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	push := func(rx, tx int64) {
		env.push(firewall.Snapshot{"sbx_epoch_42": {}, "sbx_n1_i": {rx, rx / 10}, "sbx_n1_o": {tx, tx / 10}})
	}
	setNodes(node)
	push(100, 80)
	env.tickOK()
	env.advance(2000)
	setNodes(`[]`)
	push(120, 90)
	uncertain := errors.New("nft acknowledgment lost after transition")
	called := false
	err := env.coll.WithFinalSample(context.Background(), func(snap firewall.Snapshot, lock *os.File) error {
		called = true
		if epoch, ok := firewall.SnapshotEpoch(snap); !ok || epoch != 42 || lock == nil {
			t.Fatalf("invalid final sample: %v, lock %v", snap, lock)
		}
		return uncertain
	})
	if !called || !errors.Is(err, uncertain) {
		t.Fatalf("want uncertain batch outcome, got %v", err)
	}
	// Simulate an old rule completing late, then a new sampler process. The
	// node disappeared from configuration, not from the kernel counter dump.
	env.coll = NewCollector(env.cfg, env.db)
	env.coll.SetBackend(env.backend)
	env.coll.SetClock(env.now)
	env.advance(2000)
	push(140, 100)
	env.tickOK()
	// Another sample without traffic must not resurrect deleted rate history.
	env.advance(2000)
	push(140, 100)
	env.tickOK()
	var nsamples int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM samples WHERE scope='node:1'`).Scan(&nsamples); err != nil || nsamples != 0 {
		t.Fatalf("retired node generated rate samples: %d %v", nsamples, err)
	}

	// IDs are normally monotonic. If an operator reuses one manually, it is
	// the same DB scope; only the new increment should be added to history.
	setNodes(node)
	env.advance(2000)
	push(170, 120)
	env.tickOK()
	var rx, tx, rxPkts, txPkts int64
	err = env.db.QueryRow(`SELECT rx,tx,rx_pkts,tx_pkts FROM totals WHERE scope='node:1'`).Scan(&rx, &tx, &rxPkts, &txPkts)
	if err != nil || rx != 170 || tx != 120 || rxPkts != 17 || txPkts != 12 {
		t.Fatalf("late bytes lost or replayed: rx=%d tx=%d rxpkts=%d txpkts=%d err=%v", rx, tx, rxPkts, txPkts, err)
	}
}

func TestFinalSampleHoldsCollectFlockThroughMutation(t *testing.T) {
	env := newEnv(t, 2)
	env.push(firewall.Snapshot{"sbx_epoch_42": {}, "sbx_n1_i": {100, 10}})
	if err := env.coll.WithFinalSample(context.Background(), func(_ firewall.Snapshot, _ *os.File) error {
		ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
		defer cancel()
		if duplicate, err := acquireCollectFileLock(ctx, env.cfg.DB); duplicate != nil {
			duplicate.Close()
			t.Fatal("another sampler could acquire the flock during mutation")
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected blocked sampler, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
