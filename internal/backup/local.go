package backup

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// This prefix is strictly local. It is never imported, downloaded, or derived
// from request fields. Do not extend the portable format to accept it.
type local struct {
	Files           [5][]byte
	Policy, Forward string
}

func paths(c *config.Config) [5]string {
	s := nodes.NewStore()
	return [5]string{c.NodesFile, s.SBConf, s.StatePath(), filepath.Join(s.CertDir(), "cert.pem"), filepath.Join(s.CertDir(), "key.pem")}
}
func lock() (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	inherited, e := nodes.InheritedLock()
	if e != nil {
		return nil, e
	}
	var n *os.File
	if !inherited {
		n, e = nodes.Lock(ctx)
		if e != nil {
			return nil, e
		}
	}
	w, e := policy.LockWriter(ctx, config.AppDir())
	release := func() {
		if w != nil {
			w.Close()
		}
		if n != nil {
			n.Close()
		}
	}
	if e != nil {
		release()
		return nil, e
	}
	for _, name := range []string{"node-transition.json", "access-transition.nft"} {
		if _, e = os.Lstat(filepath.Join(config.AppDir(), name)); !os.IsNotExist(e) {
			release()
			return nil, Invalid
		}
	}
	return release, nil
}
func capture(c *config.Config, db *sql.DB) ([]byte, error) {
	var l local
	for i, path := range paths(c) {
		if !filepath.IsAbs(path) {
			return nil, Invalid
		}
		st, e := os.Lstat(path)
		if os.IsNotExist(e) && i >= 2 {
			continue
		}
		if e != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 {
			return nil, Invalid
		}
		p, e := filepath.EvalSymlinks(path)
		if e != nil || p != path {
			return nil, Invalid
		}
		f, e := os.Open(path)
		if e != nil {
			return nil, e
		}
		l.Files[i], e = io.ReadAll(io.LimitReader(f, 4<<20+1))
		f.Close()
		if e != nil || len(l.Files[i]) > 4<<20 {
			return nil, Invalid
		}
	}
	for _, x := range []struct {
		name string
		dst  *string
	}{{"node_policy", &l.Policy}, {"sbx_forward", &l.Forward}} {
		var exists bool
		if e := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", x.name).Scan(&exists); e != nil {
			return nil, e
		}
		if !exists {
			continue
		}
		if x.name == "sbx_forward" {
			var busy bool
			if e := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sbx_forward_pending)").Scan(&busy); e != nil || busy {
				return nil, Invalid
			}
		}
		rows, e := db.Query("SELECT * FROM " + x.name)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		cols, e := rows.Columns()
		if e != nil {
			return nil, e
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		if e = enc.Encode(cols); e != nil {
			return nil, e
		}
		for rows.Next() {
			row := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range row {
				dest[i] = &row[i]
			}
			if e = rows.Scan(dest...); e != nil {
				return nil, e
			}
			if e = enc.Encode(row); e != nil {
				return nil, e
			}
			if b.Len() > 4<<20 {
				return nil, Full
			}
		}
		if e = rows.Err(); e != nil {
			return nil, e
		}
		*x.dst = b.String()
	}
	b, e := json.Marshal(l)
	return append(b, '\n'), e
}
func split(data []byte) (local, []byte, error) {
	var l local
	b, history, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || json.Unmarshal(b, &l) != nil {
		return l, nil, Invalid
	}
	if _, e := nodes.ValidateToolNodes(l.Files[0]); e != nil || !json.Valid(l.Files[1]) || (l.Files[2] != nil && !json.Valid(l.Files[2])) {
		return l, nil, Invalid
	}
	if l.Files[3] != nil || l.Files[4] != nil {
		if _, e := tls.X509KeyPair(l.Files[3], l.Files[4]); e != nil {
			return l, nil, Invalid
		}
	}
	return l, history, nil
}
func replaceRows(tx *sql.Tx, name, s string) error {
	if s == "" {
		return Invalid
	}
	rows, e := tx.Query("SELECT * FROM " + name + " LIMIT 0")
	if e != nil {
		return e
	}
	cols, e := rows.Columns()
	rows.Close()
	if e != nil {
		return e
	}
	want, _ := json.Marshal(cols)
	header, body, ok := strings.Cut(s, "\n")
	if !ok || header != string(want) {
		return Invalid
	}
	if _, e = tx.Exec("DELETE FROM " + name); e != nil {
		return e
	}
	stmt, e := tx.Prepare("INSERT INTO " + name + " VALUES (?" + strings.Repeat(",?", len(cols)-1) + ")")
	if e != nil {
		return e
	}
	defer stmt.Close()
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	for {
		var args []any
		e = dec.Decode(&args)
		if e == io.EOF {
			return nil
		}
		if e != nil || len(args) != len(cols) {
			return Invalid
		}
		if _, e = stmt.Exec(args...); e != nil {
			return e
		}
	}
}
func restoreLocal(c *config.Config, next, prev local, scope string) error {
	db, e := open(c.DB, "rw")
	if e != nil {
		return e
	}
	defer db.Close()
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if scope == "forward" {
		if e = replaceRows(tx, "sbx_forward", next.Forward); e != nil {
			return e
		}
		return tx.Commit()
	}
	if e = replaceRows(tx, "node_policy", next.Policy); e != nil {
		return e
	}
	targets := paths(c)
	for i, p := range targets {
		if next.Files[i] == nil {
			continue
		}
		if prev.Files[i] == nil {
			dir := filepath.Dir(p)
			if d, err := filepath.EvalSymlinks(dir); err != nil || d != dir {
				return Invalid
			}
		}
	}
	write := func(i int, b []byte) error {
		if b == nil {
			return fsx.RemoveDurable(targets[i])
		}
		return fsx.WriteFileAtomic(targets[i], b, 0600)
	}
	changed := []int{}
	undo := func(err error) error {
		for _, i := range changed {
			err = errors.Join(err, write(i, prev.Files[i]))
		}
		return fmt.Errorf("恢复失败，请核对回滚点：%w", err)
	}
	for i, b := range next.Files {
		if b == nil || bytes.Equal(b, prev.Files[i]) {
			continue
		}
		changed = append(changed, i)
		if e = write(i, b); e != nil {
			return undo(e)
		}
	}
	if e = tx.Commit(); e != nil {
		return undo(e)
	}
	return nil
}
