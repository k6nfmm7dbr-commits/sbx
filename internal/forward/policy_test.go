package forward

import (
	"strings"
	"testing"
	"time"
)

func TestForwardPolicy(t *testing.T) {
	db := dbForTest(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	_, err := db.Exec(`CREATE TABLE sbx_forward (id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT,protocol TEXT,listen_ip TEXT,listen_port INTEGER,target_ip TEXT,target_port INTEGER,enabled INTEGER,updated_at INTEGER);INSERT INTO sbx_forward VALUES(1,'test','tcp+udp','0.0.0.0',20012,'192.0.2.8',20001,1,0)`)
	if err != nil {
		t.Fatal(err)
	}
	a := &capApply{}
	s, e := New(db, a)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.ConfigureMeter(time.UTC); e != nil {
		t.Fatal(e)
	}
	rows, e := s.List(ctx)
	if e != nil || rows[0].Policy.Mode != "all" {
		t.Fatal(e)
	}
	r := rows[0]
	r.Policy = &Policy{Mode: "allowlist", CIDRs: []string{"192.0.2.1"}, Up: 1, Down: 2, MaxIPs: 2}
	if _, e = s.Update(ctx, r); e != nil {
		t.Fatal(e)
	}
	for _, x := range []string{"counter name up1", "counter name down1", "!= @src1 drop", "125000 bytes/second", "250000 bytes/second", "size 2"} {
		if !strings.Contains(a.script, x) {
			t.Fatal(x)
		}
	}
	r.Policy = nil
	if _, e = s.Update(ctx, r); e != nil || !strings.Contains(a.script, "!= @src1 drop") {
		t.Fatal("policy lost", e)
	}
	for _, p := range []Policy{{Mode: "allowlist"}, {Mode: "denylist", CIDRs: []string{"::1"}}, {MaxIPs: -1}, {Provinces: []string{"404"}}, {Mode: "bad"}} {
		r.Policy = &p
		if _, e = s.Update(ctx, r); e == nil {
			t.Fatal("invalid policy accepted")
		}
	}
	if len(s.Notifications(ctx)) != 0 {
		t.Fatal("traffic quota notifications must be disabled")
	}
}
