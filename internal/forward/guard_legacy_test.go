package forward

import (
	"context"
	"errors"
	"testing"
)

// Legacy databases (before forwarding policies existed) have no policy column
// until forward.New migrates them. The node CLI guard must still be able to
// check port conflicts on such a database during an upgrade.
func TestCheckDatabaseLegacyForwardSchema(t *testing.T) {
	db := dbForTest(t)
	_, err := db.Exec(`CREATE TABLE sbx_forward (id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT,protocol TEXT,listen_ip TEXT,listen_port INTEGER,target_ip TEXT,target_port INTEGER,enabled INTEGER,updated_at INTEGER);
INSERT INTO sbx_forward VALUES(1,'legacy','tcp+udp','0.0.0.0',20012,'192.0.2.8',20001,1,0);
INSERT INTO sbx_forward VALUES(2,'dormant','tcp','0.0.0.0',20013,'192.0.2.9',20001,0,0)`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = CheckDatabase(ctx, db, []byte(`[{"id":1,"type":"socks","port":20012}]`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("enabled legacy rule conflict not detected: %v", err)
	}
	if err = CheckDatabase(ctx, db, []byte(`[{"id":1,"type":"socks","port":20013}]`)); err != nil {
		t.Fatalf("disabled legacy rule must not conflict: %v", err)
	}
	if err = CheckDatabase(ctx, db, []byte(`[{"id":1,"type":"socks","port":20014}]`)); err != nil {
		t.Fatalf("free port rejected: %v", err)
	}
}
