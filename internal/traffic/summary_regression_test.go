package traffic

import (
	"fmt"
	"os"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/connection"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestResolveConnsRejectsPartialFallback(t *testing.T) {
	tcp := 7
	list := []nodes.Node{{"id": 1}}
	count := func(got []nodes.Node) (connection.CountResult, error) {
		if len(got) != 1 || nodes.IDString(got[0]) != "1" {
			t.Fatalf("unexpected fallback nodes: %v", got)
		}
		return connection.CountResult{Conns: map[string]connection.Conns{"1": {TCP: &tcp}}, Partial: true}, nil
	}
	got, status, err := resolveConns(Status{}, list, count)
	if err != nil || status != connsUnavailable || got != nil {
		t.Fatalf("fallback leaked partial counts: counts=%v status=%q err=%v", got, status, err)
	}
	mustNotCount := func([]nodes.Node) (connection.CountResult, error) {
		t.Fatal("must use collector status after an attempted refresh")
		return connection.CountResult{}, nil
	}
	st := Status{ConnsFailed: true}
	got, status, err = resolveConns(st, list, mustNotCount)
	if err != nil || status != connsUnavailable || got != nil {
		t.Fatalf("first collector failure: counts=%v status=%q err=%v", got, status, err)
	}
	st.Conns = map[string]connection.Conns{"1": {TCP: &tcp}}
	got, status, err = resolveConns(st, list, mustNotCount)
	if err != nil || status != connsStale || got["1"].TCP == nil || *got["1"].TCP != 7 {
		t.Fatalf("last complete counts not retained: counts=%v status=%q err=%v", got, status, err)
	}
	st.ConnsFailed = false
	if _, status, err := resolveConns(st, list, mustNotCount); status != "" || err != nil {
		t.Fatalf("recovery still marked degraded: status=%q err=%v", status, err)
	}
}

func TestCollectorRetainsCompleteConnsWhenRefreshFails(t *testing.T) {
	env := newEnv(t, 2)
	if err := os.WriteFile(env.cfg.NodesFile, []byte(`[`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed the last complete sample without relying on the host's /proc state.
	tcp := 7
	env.coll.lastConns = map[string]connection.Conns{"1": {TCP: &tcp}}
	env.coll.hasConns = true
	env.push(map[string][2]int64{"sbx_n1_i": {0, 0}, "sbx_n1_o": {0, 0}})
	env.tickOK()
	st := env.coll.Snapshot()
	if st.Error != "" || !st.ConnsFailed || !env.coll.StatusLite().ConnsFailed ||
		st.Conns["1"].TCP == nil || *st.Conns["1"].TCP != 7 {
		t.Fatalf("successful traffic sample should retain stale connections: %+v", st)
	}
}

func TestHistoryNodesExcludeActiveBeforeAggregation(t *testing.T) {
	env := newEnv(t, 2)
	// If active rows ever reach SUM(), SQLite raises integer overflow.
	if _, err := env.db.Exec(`INSERT INTO daily(day,scope,rx,tx,rx_pkts,tx_pkts) VALUES
		('2026-01-01','node:1',9223372036854775807,0,0,0),
		('2026-01-02','node:1',1,0,0,0),
		('2026-01-01','node:2',5,7,2,3),
		('2026-01-03','node:2',11,13,4,5),
		('2026-01-03','node:10',1,1,1,1),
		('2026-01-02','node:3',0,0,0,0),
		('2026-01-04','system',9,9,9,9)`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`INSERT INTO meta(k,v) VALUES ('node_name:2','归档名')`); err != nil {
		t.Fatal(err)
	}
	history, err := qHistoryNodes(env.db.DB, []nodes.Node{{"id": 1}, {"id": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || history[0].ID != "10" || history[1].ID != "2" || history[2].ID != "3" {
		t.Fatalf("unexpected ordering or excluded scopes: %+v", history)
	}
	want := HistoryNode{ID: "2", Name: "归档名", DayFirst: "2026-01-01", DayLast: "2026-01-03", Days: 2,
		Total: Counters{Rx: 16, Tx: 20, RxPkts: 6, TxPkts: 8}}
	if history[1] != want {
		t.Fatalf("got %+v, want %+v", history[1], want)
	}
}

func BenchmarkHistoryNodes(b *testing.B) {
	db, err := database.Open(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	// 101 scopes, 1000 daily rows each. Vary the fraction of active nodes to
	// validate both sparse and dense deleted-node histories.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1000
	)
	INSERT INTO daily(day,scope,rx,tx,rx_pkts,tx_pkts)
	SELECT date('2020-01-01', '+' || d.i || ' days'), 'node:' || s.i, 1, 2, 3, 4
	FROM n s CROSS JOIN n d WHERE s.i <= 101`); err != nil {
		b.Fatal(err)
	}
	const legacySQL = `SELECT scope, MIN(day), MAX(day), COUNT(*),
		SUM(rx), SUM(tx), SUM(rx_pkts), SUM(tx_pkts)
		FROM daily WHERE scope LIKE 'node:%' GROUP BY scope`
	for _, activeCount := range []int{100, 50, 0} {
		active := make([]nodes.Node, activeCount)
		for i := range active {
			active[i] = nodes.Node{"id": i + 1}
		}
		b.Run(fmt.Sprintf("active_%d/indexed", activeCount), func(b *testing.B) {
			for b.Loop() {
				history, err := qHistoryNodes(db.DB, active)
				if err != nil || len(history) != 101-activeCount {
					b.Fatalf("unexpected history size %d, err=%v", len(history), err)
				}
			}
		})
	}
	b.Run("legacy_aggregation", func(b *testing.B) {
		for b.Loop() {
			func() {
				rows, err := db.Query(legacySQL)
				if err != nil {
					b.Fatal(err)
				}
				defer rows.Close()
				var h HistoryNode
				for rows.Next() {
					if err := rows.Scan(&h.ID, &h.DayFirst, &h.DayLast, &h.Days, &h.Total.Rx, &h.Total.Tx, &h.Total.RxPkts, &h.Total.TxPkts); err != nil {
						b.Fatal(err)
					}
				}
				if err := rows.Err(); err != nil {
					b.Fatal(err)
				}
			}()
		}
	})
}
