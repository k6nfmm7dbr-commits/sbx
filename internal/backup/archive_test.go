package backup

import (
	"bytes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func check(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func fixture(t *testing.T) Vault {
	dir := t.TempDir()
	t.Setenv("SBX_DIR", dir)
	t.Setenv("SBX_LOCK", filepath.Join(dir, "lock"))
	t.Setenv("SBX_LOCK_HELD", "")
	t.Setenv("SBX_CONF", filepath.Join(dir, "panel.json"))
	t.Setenv("SBX_SB_CONF", filepath.Join(dir, "config.json"))
	for k, v := range map[string]string{"panel.json": `{"token":"preserve"}`, "config.json": `{"secret":"sensitive"}`, "nodes.json": "[]"} {
		check(t, os.WriteFile(filepath.Join(dir, k), []byte(v), 0600))
	}
	db, e := database.Open(filepath.Join(dir, "traffic.db"))
	check(t, e)
	defer db.Close()
	_, e = forward.New(db.DB, nil)
	check(t, e)
	_, e = db.Exec(`INSERT INTO totals(scope,rx) VALUES('all',8);INSERT INTO node_policy(node_id,paused) VALUES('test',1);INSERT INTO sbx_forward(protocol,listen_ip,listen_port,target_ip,target_port) VALUES('tcp','0.0.0.0',5000,'192.0.2.1',8080)`)
	check(t, e)
	v, e := Open()
	check(t, e)
	return v
}
func TestScopedOffline(t *testing.T) {
	v := fixture(t)
	id, e := v.Create("m")
	check(t, e)
	check(t, v.Verify(id))
	pw := "test-password-only"
	enc, e := v.Export(id, pw)
	check(t, e)
	raw, e := crypt(bytes.Clone(enc), pw, false)
	check(t, e)
	if bytes.Contains(raw, []byte("sensitive")) || bytes.Contains(raw, []byte("192.0.2.1")) {
		t.Fatal("local data escaped")
	}
	imported, e := v.Import(bytes.Clone(enc), pw)
	check(t, e)
	enc[len(enc)-1] ^= 1
	if _, e = v.Import(enc, pw); e == nil {
		t.Fatal("tampered ciphertext accepted")
	}
	if Restore(imported, "config") == nil || Restore(imported, "forward") == nil {
		t.Fatal("nonportable scope")
	}
	path := filepath.Join(os.Getenv("SBX_DIR"), "traffic.db")
	db, e := open(path, "rw")
	check(t, e)
	_, e = db.Exec(`UPDATE totals SET rx=42;DELETE FROM node_policy;DELETE FROM sbx_forward`)
	check(t, e)
	check(t, db.Close())
	check(t, os.WriteFile(os.Getenv("SBX_SB_CONF"), []byte("{}"), 0600))
	verify := func(rx, pol, fwd int) {
		t.Helper()
		db, e := open(path, "ro")
		check(t, e)
		defer db.Close()
		var x, y, z int
		check(t, db.QueryRow(`SELECT rx,(SELECT count(*) FROM node_policy),(SELECT count(*) FROM sbx_forward) FROM totals`).Scan(&x, &y, &z))
		if x != rx || y != pol || z != fwd {
			t.Fatal(x, y, z)
		}
	}
	check(t, Restore(id, "config"))
	verify(42, 1, 0)
	b, e := os.ReadFile(os.Getenv("SBX_SB_CONF"))
	check(t, e)
	if !bytes.Contains(b, []byte("sensitive")) {
		t.Fatal("config missing")
	}
	check(t, Restore(id, "forward"))
	verify(42, 1, 1)
	check(t, Restore(imported, "db"))
	verify(8, 1, 1)
	items, e := v.List()
	check(t, e)
	if len(items) != 5 {
		t.Fatal(items)
	}
	check(t, os.WriteFile(v.path(id), []byte("corrupt"), 0600))
	if v.Verify(id) == nil || Restore(id, "db") == nil {
		t.Fatal("bad digest")
	}
	verify(8, 1, 1)
}
func TestScheduleIsolation(t *testing.T) {
	v := fixture(t)
	check(t, v.Set(6, 1))
	now := time.Now().Unix()
	for _, i := range []int64{0, 7, 14} {
		check(t, v.Tick(now+i*3600))
	}
	items, e := v.List()
	check(t, e)
	if len(items) != 1 || items[0].ID[0] != 'a' {
		t.Fatal(items)
	}
	if v.Delete("../panel.json") == nil || v.Verify("../../config.json") == nil || v.Set(1, 999) == nil {
		t.Fatal("unsafe input")
	}
	check(t, v.Delete(items[0].ID))
	check(t, os.Symlink(os.Getenv("SBX_CONF"), v.path(items[0].ID)))
	if v.Verify(items[0].ID) == nil || v.Delete(items[0].ID) == nil {
		t.Fatal("link accepted")
	}
}
