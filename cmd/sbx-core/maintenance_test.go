package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOnlineBackupWAL(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "live.db")
	dst := filepath.Join(dir, "copy.db")
	db, e := sql.Open("sqlite", src)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, e = db.Exec("PRAGMA journal_mode=WAL;CREATE TABLE sample(n INTEGER);INSERT INTO sample VALUES(73)"); e != nil {
		t.Fatal(e)
	}
	if e = inspectFile(src, dst); e != nil {
		t.Fatal(e)
	}
	if e = inspectFile(src, dst); e == nil {
		t.Fatal("would overwrite")
	}
	info, e := os.Stat(dst)
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal(e)
	}
	if _, e = db.Exec("DELETE FROM sample"); e != nil {
		t.Fatal(e)
	}
	copyDB, e := sql.Open("sqlite", dst)
	if e != nil {
		t.Fatal(e)
	}
	defer copyDB.Close()
	var n int
	if e = copyDB.QueryRow("SELECT n FROM sample").Scan(&n); e != nil || n != 73 {
		t.Fatal(e, n)
	}
	if e = os.WriteFile(filepath.Join(dir, "broken"), []byte("broken file"), 0600); e != nil {
		t.Fatal(e)
	}
	if inspectFile(filepath.Join(dir, "broken"), "") == nil {
		t.Fatal("accepted broken database")
	}
}
