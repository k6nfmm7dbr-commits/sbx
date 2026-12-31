// Package backup separates trusted local configuration from portable history.
// File paths and SQL statements are never supplied by uploaded archives.
package backup

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const Limit = 32 << 20

var Invalid = errors.New("备份格式、摘要、口令或参数无效")
var Full = errors.New("备份超过 32 MiB、空间不足或已达保留上限，请使用 SSH 管理")
var zone = regexp.MustCompile(`^[a-zA-Z0-9_+/-]{1,80}$`)

type preferences struct {
	Version, Interval int
	TZ                string
	Created           int64
}

func (p preferences) valid() bool {
	return p.Version == 1 && p.Interval >= 1 && p.Interval <= 86400 && zone.MatchString(p.TZ) && !strings.HasPrefix(p.TZ, "/") && p.Created > 0
}

// Name, columns and number of leading text columns. Remaining fields are integers.
var tables = []struct {
	name, columns string
	text          int
}{
	{"daily", "day,scope,rx,tx,rx_pkts,tx_pkts", 2},
	{"totals", "scope,rx,tx,rx_pkts,tx_pkts", 1},
	{"samples", "scope,ts,rx,tx,duration_ms,valid", 1},
	{"domain_daily", "day,scope,domain,rx,tx,hits", 3},
}

func open(path, mode string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode + "&_pragma=busy_timeout(3000)"}
	return sql.Open("sqlite", u.String())
}
func snapshot(dir string, c *config.Config) ([]byte, error) {
	release, e := lock()
	if e != nil {
		return nil, e
	}
	defer release()
	var estimate int64
	for _, path := range []string{c.DB, c.DB + "-wal"} {
		st, err := os.Lstat(path)
		if os.IsNotExist(err) && path != c.DB {
			continue
		}
		if err != nil || !st.Mode().IsRegular() {
			return nil, Invalid
		}
		estimate += st.Size()
	}
	if !space(dir, estimate+Limit) {
		return nil, Full
	}
	tmp, e := os.MkdirTemp(dir, ".online-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(tmp)
	path := filepath.Join(tmp, "snapshot.db")
	if e = InspectFile(c.DB, path); e != nil {
		return nil, e
	}
	db, e := open(path, "ro")
	if e != nil {
		return nil, e
	}
	defer db.Close()
	prefix, e := capture(c, db)
	if e != nil {
		return nil, e
	}
	var out bytes.Buffer
	out.Write(prefix)
	enc := json.NewEncoder(&out)
	p := preferences{1, c.Interval, c.TZ, time.Now().UnixNano()}
	if !p.valid() {
		return nil, Invalid
	}
	if e = enc.Encode(p); e != nil {
		return nil, e
	}
	for _, t := range tables {
		rows, e := db.Query("SELECT " + t.columns + " FROM " + t.name)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		values := make([]any, strings.Count(t.columns, ",")+1)
		for i := range values {
			if i < t.text {
				values[i] = new(string)
			} else {
				values[i] = new(int64)
			}
		}
		for rows.Next() {
			if e = rows.Scan(values...); e != nil {
				return nil, e
			}
			if e = enc.Encode(values); e != nil {
				return nil, e
			}
			if out.Len() > Limit {
				return nil, Full
			}
		}
		if e = rows.Err(); e != nil {
			return nil, e
		}
		out.WriteString("-\n")
	}
	return out.Bytes(), nil
}

// Exactly four bounded streams, terminated explicitly even for empty tables.
func walk(data []byte, tx *sql.Tx) (preferences, error) {
	var p preferences
	sc := bufio.NewScanner(bytes.NewReader(data))
	if !sc.Scan() || json.Unmarshal(sc.Bytes(), &p) != nil || !p.valid() {
		return p, Invalid
	}
	for _, t := range tables {
		n := strings.Count(t.columns, ",") + 1
		var stmt *sql.Stmt
		if tx != nil {
			if _, e := tx.Exec("DELETE FROM " + t.name); e != nil {
				return p, e
			}
			var e error
			stmt, e = tx.Prepare("INSERT INTO " + t.name + " (" + t.columns + ") VALUES (?" + strings.Repeat(",?", n-1) + ")")
			if e != nil {
				return p, e
			}
			defer stmt.Close()
		}
		for {
			if !sc.Scan() {
				return p, Invalid
			}
			if bytes.Equal(sc.Bytes(), []byte("-")) {
				break
			}
			var fields []json.RawMessage
			if json.Unmarshal(sc.Bytes(), &fields) != nil || len(fields) != n {
				return p, Invalid
			}
			args := make([]any, n)
			for i, v := range fields {
				if string(v) == "null" {
					return p, Invalid
				}
				if i < t.text {
					var s string
					if json.Unmarshal(v, &s) != nil || len(s) > 4096 || strings.ContainsAny(s, "\x00\r\n<>\x1b") {
						return p, Invalid
					}
					args[i] = s
				} else {
					var x int64
					if json.Unmarshal(v, &x) != nil || x < 0 || (t.name == "samples" && i == n-1 && x > 1) {
						return p, Invalid
					}
					args[i] = x
				}
			}
			if tx != nil {
				if _, e := stmt.Exec(args...); e != nil {
					return p, e
				}
			}
		}
	}
	if sc.Scan() || sc.Err() != nil {
		return p, Invalid
	}
	return p, nil
}

const magic = "SBXH1"

func crypt(data []byte, password string, seal bool) ([]byte, error) {
	if len([]rune(password)) < 12 || len(password) > 256 {
		return nil, Invalid
	}
	header := make([]byte, len(magic)+16)
	if seal {
		copy(header, magic)
		rand.Read(header[len(magic):])
	} else {
		if len(data) < len(header) || !bytes.HasPrefix(data, []byte(magic)) {
			return nil, Invalid
		}
		copy(header, data)
		data = data[len(header):]
	}
	key, e := pbkdf2.Key(sha256.New, password, header[len(magic):], 600000, 32)
	if e != nil {
		return nil, e
	}
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	a, e := cipher.NewGCMWithRandomNonce(block)
	if e != nil {
		return nil, e
	}
	if seal {
		return a.Seal(header, nil, data, header), nil
	}
	plain, e := a.Open(data[:0], nil, data, header)
	if e != nil {
		return nil, Invalid
	}
	return plain, nil
}
func Restore(id, scope string) error {
	if !Allows(id, scope) {
		return Invalid
	}
	v, e := Open()
	if e != nil {
		return e
	}
	data, e := v.read(id)
	if e != nil {
		return e
	}
	var l local
	if id[0] != 'i' {
		l, data, e = split(data)
		if e != nil {
			return e
		}
	}
	_, e = walk(data, nil)
	if e != nil {
		return e
	}
	c, e := config.LoadStrict()
	if e != nil {
		return e
	}
	for _, path := range []string{config.ConfPath(), c.DB} {
		if !regular(path) {
			return Invalid
		}
	}
	before, e := v.Create("r")
	if e != nil {
		return e
	}
	fmt.Printf("回滚命令（保持停机）：sbx --restore %s %s\n", before, scope)
	if scope != "db" {
		old, e := v.read(before)
		if e != nil {
			return e
		}
		prev, _, e := split(old)
		if e != nil {
			return e
		}
		return restoreLocal(c, l, prev, scope)
	}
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
	if _, e = walk(data, tx); e != nil {
		return e
	}
	return tx.Commit()
}
