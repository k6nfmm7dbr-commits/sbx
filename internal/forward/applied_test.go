package forward

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetireOnlyOwnedCounters(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("TESTDIR", dir)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("nft", `#!/bin/sh
case "$1" in
-j) /bin/cat "$TESTDIR/sample";;
-f) /bin/cat >"$TESTDIR/deleted";;
*) exit 1;;
esac
`)
	pair := func(id string, n int) string {
		return fmt.Sprintf(`{"counter":{"family":"inet","table":"sbx_meter","name":"up%s","bytes":%d}},{"counter":{"family":"inet","table":"sbx_meter","name":"down%s","bytes":3}}`, id, n, id)
	}
	sample := func(n int) {
		write("sample", `{"nftables":[`+strings.Join([]string{pair("1", n), pair("2", 2), pair("01", 3), pair("3", 4), strings.ReplaceAll(pair("1", 5), "sbx_meter", "foreign"), `{"counter":{"family":"inet","table":"sbx_meter","name":"up4","bytes":2}}`}, ",")+`]}`)
	}
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	s, e := New(db, NftApplyFunc(func(context.Context, string) error { return nil }))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.ConfigureMeter(time.UTC); e != nil {
		t.Fatal(e)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s.meter.now = func() time.Time { return now }
	ctx := t.Context()
	r := Rule{Protocol: "tcp", ListenIP: "0.0.0.0", ListenPort: 20000, TargetIP: "192.0.2.8", TargetPort: 22}
	if _, e = s.Create(ctx, r); e != nil {
		t.Fatal(e)
	}
	r.ListenPort++
	if _, e = s.Create(ctx, r); e != nil {
		t.Fatal(e)
	}
	if e = s.SetEnabled(ctx, 1, true); e != nil {
		t.Fatal(e)
	}
	sample(10)
	s.tick(ctx)
	now = now.Add(time.Second)
	sample(20)
	s.tick(ctx)
	if s.Summary()[1].RateUp != 10 {
		t.Fatal(s.Summary())
	}
	now = now.Add(time.Second)
	sample(30)
	if e = s.SetEnabled(ctx, 1, false); e != nil {
		t.Fatal(e)
	}
	if got := s.Summary()[1]; got.RateUp != 0 || got.Total.Up != 30 {
		t.Fatal(got)
	}
	s.tick(ctx)
	now = now.AddDate(0, 0, 1)
	if got := s.Summary()[1]; got.Today.Up != 0 || got.Yesterday.Up != 30 {
		t.Fatal(got)
	}
	if e = s.Delete(ctx, 1); e != nil {
		t.Fatal(e)
	}
	sample(33)
	s.tick(ctx)
	raw, e := os.ReadFile(filepath.Join(dir, "deleted"))
	if e != nil || string(raw) != "add chain inet sbx_meter match1\nflush chain inet sbx_meter match1\ndelete chain inet sbx_meter match1\ndelete counter inet sbx_meter up1\ndelete counter inet sbx_meter down1\n" {
		t.Fatal(string(raw), e)
	}
	days, e := s.HistoryPage(ctx, 1, "", 0)
	if e != nil || len(days) != 2 || days[0].Up != 3 || days[1].Up != 30 {
		t.Fatal(days, e)
	}
	if _, ok := s.Summary()[3]; ok {
		t.Fatal("foreign counter recorded")
	}
}

func TestGateRetentionAndFallback(t *testing.T) {
	var scripts []string
	run := NftApplyFunc(func(_ context.Context, script string) error {
		scripts = append(scripts, script)
		if len(scripts) == 2 {
			return errors.New("unsupported")
		}
		return nil
	})
	a := trackedApply{meter: &Meter{}, applier: run}
	r := Rule{ID: 1, Enabled: true, Protocol: "tcp", ListenIP: "0.0.0.0", ListenPort: 80, TargetIP: "192.0.2.1", TargetPort: 8080, Policy: &Policy{MaxIPs: 5}}
	b := r
	b.ID = 2
	b.ListenPort = 81
	if err := a.Apply(t.Context(), []Rule{r, b}); err != nil {
		t.Fatal(err)
	}
	b.Policy = &Policy{MaxIPs: 9}
	if err := a.Apply(t.Context(), []Rule{r, b}); err != nil {
		t.Fatal(err)
	}
	if len(scripts) != 3 || !strings.Contains(scripts[2], "delete table inet sbx_gate") {
		t.Fatal(scripts)
	}
	s := scripts[1]
	if strings.Contains(s, "set inet sbx_gate users1") || !strings.Contains(s, "update @users1") || !strings.Contains(s, "delete set inet sbx_gate users2") || !strings.Contains(s, "size 9;") || strings.Contains(s, "destroy ") {
		t.Fatal(s)
	}
}

func TestConntrackCoalescing(t *testing.T) {
	var c onlineCache
	var calls atomic.Int32
	var wg sync.WaitGroup
	ready := make(chan struct{})
	release := make(chan struct{})
	read := func(context.Context, []Rule) (map[int64][]OnlineIP, error) {
		if calls.Add(1) == 1 {
			close(ready)
			<-release
		}
		return map[int64][]OnlineIP{1: {{IP: "192.0.2.1"}}}, nil
	}
	rules := []Rule{{ID: 1}}
	for range 10 {
		wg.Go(func() {
			v, e := c.read(t.Context(), rules, read)
			if e != nil || v[1][0].IP != "192.0.2.1" {
				t.Error(v, e)
				return
			}
			v[1][0].IP = "modified"
		})
	}
	<-ready
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	rules[0].TargetIP = "192.0.2.20"
	_, _ = c.read(t.Context(), rules, read)
	if calls.Load() != 2 {
		t.Fatal("stale cache")
	}
}
