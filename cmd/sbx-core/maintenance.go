package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"modernc.org/sqlite"
)

// Read the live WAL through SQLite, never by copying the main file alone.
func inspectDatabase(dest string) error {
	cfg, err := config.LoadStrict()
	if err != nil {
		return err
	}
	return inspectFile(cfg.DB, dest)
}

// Keep in sync with database_check in sbx.sh. Charge logical bytes
// (including uncheckpointed pages), not filesystem allocation.
func databaseBudget(size int64) time.Duration {
	seconds := min(int64(7200), 600+(size+1023)/1024/2048)
	return time.Duration(seconds) * time.Second
}

func inspectFile(source, dest string) error {
	st, e := os.Lstat(source)
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return errors.New("数据库为空或不是普通文件")
	}
	size := st.Size()
	if wal, err := os.Stat(source + "-wal"); err == nil {
		size += wal.Size()
	} else if !os.IsNotExist(err) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), databaseBudget(size))
	defer cancel()
	uri := url.URL{Scheme: "file", Path: source, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, e := sql.Open("sqlite", uri.String())
	if e != nil {
		return e
	}
	defer db.Close()
	if dest == "" {
		var result string
		if e = db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&result); e != nil {
			return e
		}
		if result != "ok" {
			return errors.New("SQLite quick_check 未通过")
		}
		return nil
	}
	if !filepath.IsAbs(dest) {
		return errors.New("备份路径必须为绝对路径")
	}
	c, e := db.Conn(ctx)
	if e != nil {
		return e
	}
	defer c.Close()
	f, e := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(dest)
		}
	}()
	target := url.URL{Scheme: "file", Path: dest}
	e = c.Raw(func(raw any) (err error) {
		src, valid := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !valid {
			return fmt.Errorf("SQLite driver does not support online backup")
		}
		b, err := src.NewBackup(target.String())
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, b.Finish()) }()
		for ctx.Err() == nil {
			more, err := b.Step(512)
			if err != nil || !more {
				return err
			}
		}
		return ctx.Err()
	})
	if e != nil {
		return e
	}
	if e = inspectFile(dest, ""); e != nil {
		return e
	}
	ok = true
	return nil
}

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
