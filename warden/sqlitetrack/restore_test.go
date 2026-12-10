package sqlitetrack

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"
	"github.com/superfly/ltx"
	_ "modernc.org/sqlite"
)

// TestFastRestoreMatchesLitestream replicates a database that grows, shrinks
// (VACUUM) and grows again to a file replica, then checks that fastRestore
// and Litestream's restore produce the same bytes, and that a seeded restore
// continues replicating without a snapshot.
func TestFastRestoreMatchesLitestream(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	rc := file.NewReplicaClient(filepath.Join(dir, "replica"))

	ldb := litestream.NewDB(src)
	ldb.MonitorInterval = 0
	ldb.Replica = litestream.NewReplicaWithClient(ldb, rc)
	ldb.Replica.MonitorEnabled = false
	store := litestream.NewStore([]*litestream.DB{ldb}, litestream.DefaultCompactionLevels)
	store.CompactionMonitorEnabled = false
	if err := store.Open(ctx); err != nil {
		t.Fatal(err)
	}
	app, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	app.SetMaxOpenConns(1)
	exec := func(q string) {
		t.Helper()
		if _, err := app.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := ldb.SyncAndWait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA journal_mode=WAL")
	exec("CREATE TABLE pad(id INTEGER PRIMARY KEY, b BLOB)")
	for i := 0; i < 5; i++ {
		exec(fmt.Sprintf("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 400) INSERT INTO pad SELECT x + %d, randomblob(3000) FROM c", i*400))
	}
	if _, err := ldb.Compact(ctx, 1); err != nil {
		t.Fatal(err)
	}
	exec("DELETE FROM pad WHERE id > 300")
	exec("VACUUM")
	exec("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 50) INSERT INTO pad SELECT x + 5000, randomblob(100) FROM c")
	app.Close()
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}

	a := filepath.Join(dir, "a.db")
	rdb := litestream.NewDB(a)
	rdb.Replica = litestream.NewReplicaWithClient(rdb, rc)
	opt := litestream.NewRestoreOptions()
	opt.OutputPath = a
	ta, err := rdb.Replica.RestoreWithTXID(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(dir, "b.db")
	c := Config{DBPath: b}
	if err := os.MkdirAll(filepath.Dir(seedRawPath(c)), 0o755); err != nil {
		t.Fatal(err)
	}
	tb, err := fastRestore(ctx, rc, b, 4, slog.Default(), seedRawPath(c))
	if err != nil {
		t.Fatal(err)
	}
	ab, _ := os.ReadFile(a)
	bb, _ := os.ReadFile(b)
	if ta != tb || !bytes.Equal(ab, bb) {
		t.Fatalf("restores differ: txid %s vs %s, %d vs %d bytes", ta, tb, len(ab), len(bb))
	}

	// Seed Litestream on the restored copy and keep writing: no snapshot, and
	// a third restore sees the new rows.
	if _, err := os.Stat(seedRawPath(c)); err != nil {
		t.Fatalf("restore kept no L0 copy: %v", err)
	}
	if err := seedLitestream(ctx, c, rc, tb); err != nil {
		t.Fatal(err)
	}
	sdb := litestream.NewDB(b)
	sdb.MonitorInterval = 0
	sdb.Replica = litestream.NewReplicaWithClient(sdb, rc)
	sdb.Replica.MonitorEnabled = false
	s2 := litestream.NewStore([]*litestream.DB{sdb}, litestream.DefaultCompactionLevels)
	s2.CompactionMonitorEnabled = false
	if err := s2.Open(ctx); err != nil {
		t.Fatal(err)
	}
	app2, _ := sql.Open("sqlite", b)
	if _, err := app2.Exec("INSERT INTO pad VALUES (9999, x'01')"); err != nil {
		t.Fatal(err)
	}
	if err := sdb.SyncAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	pos, _ := sdb.Pos()
	if pos.TXID != tb+1 {
		t.Fatalf("after one write the position is %s, want %s (a snapshot would add more)", pos.TXID, tb+1)
	}
	files, _ := litestream.FindLTXFiles(ctx, rc, 0, false, func(*ltx.FileInfo) (bool, error) { return true, nil })
	for _, f := range files {
		if f.MinTXID == tb+1 && f.Size > 64<<10 {
			t.Fatalf("L0 %s is %d bytes: looks like a snapshot", f.MinTXID, f.Size)
		}
	}
	app2.Close()
	if err := s2.Close(ctx); err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(dir, "d.db")
	if _, err := fastRestore(ctx, rc, d, 4, slog.Default(), ""); err != nil {
		t.Fatal(err)
	}
	chk, _ := sql.Open("sqlite", d)
	defer chk.Close()
	var n int
	var ic string
	chk.QueryRow("SELECT count(*) FROM pad").Scan(&n)
	chk.QueryRow("PRAGMA integrity_check").Scan(&ic)
	if n != 351 || ic != "ok" {
		t.Fatalf("third restore: %d rows (want 351), integrity %s", n, ic)
	}
}
