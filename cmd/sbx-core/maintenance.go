package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/backup"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
)

// Read the live WAL through SQLite, never by copying the main file alone.
func inspectDatabase(dest string) error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	return inspectFile(cfg.DB, dest)
}

func databaseBudget(size int64) time.Duration { return backup.DatabaseBudget(size) }
func inspectFile(source, dest string) error   { return backup.InspectFile(source, dest) }

// Print counts only. Do not expose client addresses or node credentials.
func checkForwardCounters() error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	uri := url.URL{Scheme: "file", Path: cfg.DB, RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	db, e := sql.Open("sqlite", uri.String())
	if e != nil {
		return e
	}
	defer db.Close()
	rows, e := db.QueryContext(ctx, "SELECT id,enabled FROM sbx_forward")
	if e != nil {
		return e
	}
	defer rows.Close()
	expected := map[string]bool{}
	n := 0
	for rows.Next() {
		var id int64
		var enabled int
		if e = rows.Scan(&id, &enabled); e != nil {
			return e
		}
		n++
		for _, d := range []string{"up", "down"} {
			expected[fmt.Sprintf("%s%d", d, id)] = enabled != 0
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	data, e := exec.CommandContext(ctx, "nft", "-j", "list", "counters", "table", "inet", "sbx_meter").Output()
	if e != nil {
		return e
	}
	var doc struct {
		Nftables []struct{ Counter *struct{ Name string } }
	}
	if e = json.Unmarshal(data, &doc); e != nil {
		return e
	}
	orphan, missing := 0, 0
	for _, obj := range doc.Nftables {
		if obj.Counter == nil {
			continue
		}
		name := obj.Counter.Name
		if _, ok := expected[name]; !ok {
			orphan++
		}
		delete(expected, name)
	}
	for _, on := range expected {
		if on {
			missing++
		}
	}
	fmt.Printf("转发规则 %d · 未关联计数器 %d · 缺失计数器 %d\n", n, orphan, missing)
	if missing+orphan != 0 {
		return errors.New("转发计数器未同步")
	}
	return nil
}
