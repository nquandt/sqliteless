package sqlitetrack

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"
	_ "modernc.org/sqlite"
)

// TestPointInTimeRestore writes A, notes the TXID and the time, writes B, and
// restores to the noted point by TXID and by time: the copies have A and not
// B, and the replica is left as it was. A copy pushed to a new replica
// restores from there too.
func TestPointInTimeRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "live.db")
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
	exec("CREATE TABLE t(v TEXT)")
	exec("INSERT INTO t VALUES ('A')")
	if _, err := ldb.Compact(ctx, 1); err != nil { // a restore plan across levels
		t.Fatal(err)
	}
	pos, err := ldb.Pos()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	at := time.Now()
	time.Sleep(20 * time.Millisecond)
	exec("INSERT INTO t VALUES ('B')")
	app.Close()
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}
	before := listing(t, rc)

	rows := func(path string) string {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		r, err := db.Query("SELECT v FROM t ORDER BY v")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var vs []string
		for r.Next() {
			var v string
			r.Scan(&v)
			vs = append(vs, v)
		}
		return strings.Join(vs, ",")
	}

	byTX := filepath.Join(dir, "bytxid.db")
	got, err := restoreCopy(ctx, rc, RestoreRequest{Output: byTX, TXID: pos.TXID}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if got != pos.TXID || rows(byTX) != "A" {
		t.Fatalf("by TXID: txid %s rows %q, want %s and A", got, rows(byTX), pos.TXID)
	}
	byTime := filepath.Join(dir, "bytime.db")
	if _, err := restoreCopy(ctx, rc, RestoreRequest{Output: byTime, Timestamp: at}, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if r := rows(byTime); r != "A" {
		t.Fatalf("by time: rows %q, want A", r)
	}
	latest := filepath.Join(dir, "latest.db")
	if _, err := restoreCopy(ctx, rc, RestoreRequest{Output: latest}, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if r := rows(latest); r != "A,B" {
		t.Fatalf("latest: rows %q, want A,B", r)
	}
	if _, err := restoreCopy(ctx, rc, RestoreRequest{Output: byTX, TXID: pos.TXID}, slog.Default()); err == nil {
		t.Fatal("restore over an existing file succeeded")
	}
	if after := listing(t, rc); after != before {
		t.Fatalf("restores changed the replica:\n%s\nvs\n%s", before, after)
	}

	// The listing names the earliest and the latest state.
	var out bytes.Buffer
	if err := listRestorePoints(ctx, rc, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "earliest  txid 0000000000000001") || !strings.Contains(out.String(), "latest ") {
		t.Fatalf("listing:\n%s", out.String())
	}

	// Push the copy to a new replica; an instance starting there gets A only.
	if err := checkEmpty(ctx, rc); err == nil {
		t.Fatal("the live replica reads as empty")
	}
	rc2 := file.NewReplicaClient(filepath.Join(dir, "replica2"))
	if err := checkEmpty(ctx, rc2); err != nil {
		t.Fatal(err)
	}
	if err := pushCopy(ctx, byTX, rc2, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(byTX + "-wal"); err == nil {
		t.Fatal("the pushed copy still has a WAL")
	}
	again := filepath.Join(dir, "again.db")
	if _, err := fastRestore(ctx, rc2, again, 4, slog.Default(), ""); err != nil {
		t.Fatal(err)
	}
	if r := rows(again); r != "A" {
		t.Fatalf("from the new replica: rows %q, want A", r)
	}
}

// listing is every file of the replica with its size and time.
func listing(t *testing.T, root *file.ReplicaClient) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(root.Path(), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		fmt.Fprintln(&b, p, fi.Size(), fi.ModTime())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}
