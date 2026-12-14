package sqlitetrack

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"
)

func TestMonitorLevels(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.db")
	if err := os.WriteFile(db, make([]byte, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Config{DBPath: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	c.MaxDBBytes = 10_000
	if s := newMonitor(c).check(); s.Level != "ok" || s.DBBytes != 900 {
		t.Errorf("small db: %+v", s)
	}
	c.MaxDBBytes = 1_100 // 82%
	if s := newMonitor(c).check(); s.Level != "warn" || !strings.Contains(s.Messages[0], "limit") {
		t.Errorf("82%%: %+v", s)
	}
	os.WriteFile(db+"-wal", make([]byte, 200), 0o644) // the WAL doesn't count against the cap
	if s := newMonitor(c).check(); s.Level != "warn" || s.WALBytes != 200 {
		t.Errorf("wal: %+v", s)
	}
	c.MaxDBBytes = 900 // at the cap
	if s := newMonitor(c).check(); s.Level != "critical" || !strings.Contains(s.Messages[0], "reached") {
		t.Errorf("full: %+v", s)
	}
}

// TestMonitorStopsBeforeStoreClose is the panic after a clean handover: the
// monitor's size check read through Litestream's *sql.DB, which Store.Close
// sets to nil, and the next tick (15 s on the fleet) dereferenced it and
// killed warden with exit 2. handOver stops the monitor before closing the
// store; a check that runs anyway must fall back to the file's size.
func TestMonitorStopsBeforeStoreClose(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	app, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	for _, q := range []string{"PRAGMA journal_mode=WAL", "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)"} {
		if _, err := app.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	ldb := litestream.NewDB(path)
	ldb.Replica = litestream.NewReplicaWithClient(ldb, file.NewReplicaClient(filepath.Join(dir, "replica")))
	store := litestream.NewStore([]*litestream.DB{ldb}, litestream.DefaultCompactionLevels)
	store.CompactionMonitorEnabled = false
	if err := store.Open(ctx); err != nil {
		t.Fatal(err)
	}

	c := Config{DBPath: path, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MonitorInterval: 5 * time.Millisecond}
	mon, stop := startMonitor(c, ldb)
	time.Sleep(30 * time.Millisecond) // a few checks against the open DB
	if n, err := mon.size(); err != nil || n == 0 {
		t.Fatalf("size while open: %d, %v", n, err)
	}

	// The handover: stop the monitor, then close the store.
	stop()
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if ldb.SQLDB() != nil {
		t.Fatal("litestream kept its *sql.DB after Close; this test no longer reproduces the panic")
	}
	time.Sleep(30 * time.Millisecond) // past several ticks of a monitor that kept running
	if _, err := mon.size(); !errors.Is(err, errDBClosed) {
		t.Fatalf("size after close: %v, want errDBClosed", err)
	}
	if s := mon.check(); s.DBBytes == 0 { // a late check: the file's size, no panic
		t.Fatalf("check after close: %+v", s)
	}
	stop() // again, as Run's deferred stop does
}
