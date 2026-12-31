package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"modernc.org/sqlite"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Keep in sync with database_check in sbx.sh. Charge logical bytes
// (including uncheckpointed pages), not filesystem allocation.
func DatabaseBudget(size int64) time.Duration {
	seconds := min(int64(7200), 600+(size+1023)/1024/2048)
	return time.Duration(seconds) * time.Second
}

func InspectFile(source, dest string) error {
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
	ctx, cancel := context.WithTimeout(context.Background(), DatabaseBudget(size))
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
	if e = InspectFile(dest, ""); e != nil {
		return e
	}
	ok = true
	return nil
}
