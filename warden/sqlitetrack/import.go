package sqlitetrack

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"

	"github.com/nquandt/sqliteless/warden/lease"
)

// ImportRequest is a one-time import of a local SQLite file as the first
// state of the database at WARDEN_PREFIX (warden import).
type ImportRequest struct {
	Source  string // the operator's file; only read, never opened by SQLite
	Replace bool   // replace a database that is not empty (its history is moved aside first)
}

// ImportResult is what an import did.
type ImportResult struct {
	TXID      ltx.TXID
	Rows      []TableRows
	MovedTo   string // with Replace: the prefix that now holds the old history
	OldTables int    // the old database's tables (-1: not read)
}

// TableRows is one table of the imported file and its row count.
type TableRows struct {
	Table string
	Rows  int64
}

// importGuard is the handoff position recorded while an import runs. An
// instance that starts meanwhile finds no backup, or a backup behind this
// position, and refuses to start, instead of starting empty and writing
// history that the import then collides with.
var importGuard = ltx.TXID(math.MaxUint64).String()

// importLease is the lease as the import needs it.
type importLease interface {
	leaseOps
	ReadHandoff(ctx context.Context) (*lease.Handoff, error)
}

func (a azureLease) ReadHandoff(ctx context.Context) (*lease.Handoff, error) {
	return a.c.ReadHandoff(ctx)
}

// errLeaseHeld is the import's refusal while an instance holds the lease.
var errLeaseHeld = errors.New("the database's lease is held: an instance is running on this prefix. Stop it (docker compose stop, or scale the container app to 0 replicas) and run the import again")

// acquireForImport takes the lease without breaking it. A running instance
// keeps it; an instance that stopped without releasing it (a crash) loses it
// within the lease's TTL, so the wait covers that.
func (c Config) acquireForImport(ctx context.Context) (importLease, error) {
	if c.testAcquire != nil {
		return c.testAcquire(ctx)
	}
	lc, err := c.leaseClient()
	if err != nil {
		return nil, err
	}
	if err := lc.Ensure(ctx); err != nil {
		return nil, err
	}
	ttl := c.LeaseTTL
	if ttl == 0 {
		ttl = 15 * time.Second
	}
	held, err := lc.Acquire(ctx, lease.NewID(), false, ttl+5*time.Second)
	if err != nil {
		if ctx.Err() == nil && strings.Contains(err.Error(), "still held") {
			return nil, errLeaseHeld
		}
		return nil, err
	}
	return azureLease{Held: held, c: lc}, nil
}

func (c Config) replicaFor(prefix string) litestream.ReplicaClient {
	if c.testReplicaAt != nil {
		return c.testReplicaAt(prefix)
	}
	return c.replicaAt(prefix)
}

// Import makes a checked private copy of r.Source and replicates it as the
// first state of the database at c.Prefix. It refuses a prefix that is not
// empty (see isEmptyDB) unless r.Replace, and refuses while an instance holds
// the lease. It returns once Blob has the imported state.
func Import(ctx context.Context, c Config, r ImportRequest) (*ImportResult, error) {
	res := &ImportResult{OldTables: -1}
	work, err := os.MkdirTemp(filepath.Dir(c.DBPath), ".warden-import-")
	if err != nil {
		work, err = os.MkdirTemp("", "warden-import-")
		if err != nil {
			return nil, err
		}
	}
	defer os.RemoveAll(work)

	// 1. A checked private copy, before anything touches Blob.
	cp := filepath.Join(work, "import.db")
	if err := privateCopy(r.Source, cp); err != nil {
		return nil, err
	}
	if err := checkCopy(ctx, cp); err != nil {
		return nil, err
	}
	if res.Rows, err = rowCounts(ctx, cp); err != nil {
		return nil, err
	}

	// 2. The lease: no instance may run on the prefix while the import does.
	held, err := c.acquireForImport(ctx)
	if err != nil {
		return nil, err
	}
	events := make(chan lease.Event, 1)
	kctx, stopKeep := context.WithCancel(context.Background())
	defer stopKeep()
	go held.Keep(kctx, events)
	go func() {
		select {
		case ev := <-events:
			c.Log.Warn("lease event during the import: an instance tried to start; it refuses to start until the import has finished", "event", ev.String())
		case <-kctx.Done():
		}
	}()
	defer func() {
		stopKeep()
		if err := held.Release(context.Background()); err != nil {
			c.Log.Warn("release", "err", err)
		}
	}()

	// 3. Is the database empty?
	rc := c.replicaFor(c.Prefix)
	if err := rc.Init(ctx); err != nil {
		return nil, fmt.Errorf("replica client: %w", err)
	}
	files, err := allLTXFiles(ctx, rc)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 {
		n, err := userTables(ctx, rc, work, c.Log)
		if err != nil {
			return nil, fmt.Errorf("read the current database: %w", err)
		}
		res.OldTables = n
		if n > 0 && !r.Replace {
			return nil, fmt.Errorf("the database at %q is not empty (%d tables); refusing to import over it. Use --replace to replace it (its history is kept under a new prefix)", c.Prefix, n)
		}
	}

	// From here on an instance that starts finds the guard and refuses.
	old, err := held.ReadHandoff(ctx)
	if err != nil {
		return nil, fmt.Errorf("read handoff: %w", err)
	}
	if err := held.WriteHandoff(ctx, lease.Handoff{Owner: "warden import (in progress)", Position: importGuard, At: time.Now()}); err != nil {
		return nil, fmt.Errorf("write handoff: %w", err)
	}
	restoreHandoff := func() {
		ho := lease.Handoff{Position: "0", At: time.Now()}
		if old != nil {
			ho = *old
		}
		if err := held.WriteHandoff(context.Background(), ho); err != nil {
			c.Log.Error("cannot put the handoff record back; an instance refuses to start until an import succeeds", "err", err)
		}
	}

	// 4. Move the old history aside (an empty database's too: it costs little
	// and keeps every earlier state restorable).
	if len(files) > 0 {
		res.MovedTo = fmt.Sprintf("%s-replaced-%s", c.Prefix, time.Now().UTC().Format("20060102T150405Z"))
		dst := c.replicaFor(res.MovedTo)
		if err := checkEmpty(ctx, dst); err != nil {
			restoreHandoff()
			return nil, fmt.Errorf("prefix %q: %w", res.MovedTo, err)
		}
		if err := copyLTXFiles(ctx, rc, dst, files); err != nil {
			restoreHandoff()
			return nil, fmt.Errorf("keep the old history under %q: %w", res.MovedTo, err)
		}
		c.Log.Info("old history kept", "prefix", res.MovedTo, "files", len(files))
		if err := rc.DeleteLTXFiles(ctx, files); err != nil {
			return nil, fmt.Errorf("delete the old history at %q (a copy is under %q; run the import again): %w", c.Prefix, res.MovedTo, err)
		}
		if err := checkEmpty(ctx, rc); err != nil {
			return nil, fmt.Errorf("delete the old history at %q (a copy is under %q; run the import again): %w", c.Prefix, res.MovedTo, err)
		}
	}

	// 5. Push, as a fresh instance's first sync would.
	if err := pushCopy(ctx, cp, rc, c.Log); err != nil {
		return nil, fmt.Errorf("replicate the import (run it again; the prefix is left empty or partly written, and instances refuse to start until an import succeeds): %w", err)
	}
	files, err = allLTXFiles(ctx, rc)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.MaxTXID > res.TXID {
			res.TXID = f.MaxTXID
		}
	}
	if res.TXID == 0 {
		return nil, errors.New("replicate the import: the replica holds nothing afterwards")
	}
	if err := held.WriteHandoff(ctx, lease.Handoff{Owner: "warden import", Position: res.TXID.String(), At: time.Now(), Clean: true}); err != nil {
		return nil, fmt.Errorf("write handoff: %w", err)
	}
	return res, nil
}

// privateCopy copies a database file, and its -wal if there is one, to dst.
// The source is only read. A file that is not SQLite is refused.
func privateCopy(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	hdr := make([]byte, 16)
	if _, err := io.ReadFull(f, hdr); err != nil || !bytes.Equal(hdr, []byte("SQLite format 3\x00")) {
		return fmt.Errorf("%s is not a SQLite database", src)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := copyFile(f, dst); err != nil {
		return err
	}
	w, err := os.Open(src + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer w.Close()
	return copyFile(w, dst+"-wal")
}

func copyFile(r io.Reader, dst string) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// checkCopy folds a WAL into the copy (rollback journal mode, one file) and
// runs the full integrity check.
func checkCopy(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return fmt.Errorf("open the copy: %w", err)
	}
	if mode != "delete" {
		return fmt.Errorf("checkpoint the copy: journal mode is %q", mode)
	}
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		if s != "ok" {
			problems = append(problems, s)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if len(problems) > 0 {
		if len(problems) > 5 {
			problems = append(problems[:5], "...")
		}
		return fmt.Errorf("integrity check failed: %s", strings.Join(problems, "; "))
	}
	return nil
}

// rowCounts is every table of the file (not SQLite's own) with its rows.
func rowCounts(ctx context.Context, path string) ([]TableRows, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite\\_%' ESCAPE '\\' ORDER BY name")
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	out := make([]TableRows, 0, len(names))
	for _, n := range names {
		var cnt int64
		q := `SELECT count(*) FROM "` + strings.ReplaceAll(n, `"`, `""`) + `"`
		if err := db.QueryRowContext(ctx, q).Scan(&cnt); err != nil {
			return nil, fmt.Errorf("count rows of %q: %w", n, err)
		}
		out = append(out, TableRows{Table: n, Rows: cnt})
	}
	return out, nil
}

// userTables restores the latest state into a scratch file and counts its
// schema objects (tables, indexes, views, triggers), but not SQLite's own nor
// Litestream's (_litestream_seq, _litestream_lock, which every instance
// creates): 0 is an empty database.
func userTables(ctx context.Context, rc litestream.ReplicaClient, work string, log *slog.Logger) (int, error) {
	path := filepath.Join(work, "current.db")
	if _, err := fastRestore(ctx, rc, path, 8, log, ""); err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
		WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT LIKE '\_litestream\_%' ESCAPE '\'`).Scan(&n)
	return n, err
}

// allLTXFiles lists every LTX file of a replica, at every level.
func allLTXFiles(ctx context.Context, rc litestream.ReplicaClient) ([]*ltx.FileInfo, error) {
	var out []*ltx.FileInfo
	for level := 0; level <= litestream.SnapshotLevel; level++ {
		itr, err := rc.LTXFiles(ctx, level, 0, false)
		if err != nil {
			return nil, err
		}
		for itr.Next() {
			fi := *itr.Item()
			out = append(out, &fi)
		}
		err = itr.Err()
		itr.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// copyLTXFiles copies files from one replica to another, as they are (the
// LTX header keeps each file's time, so restores by time work there too).
func copyLTXFiles(ctx context.Context, src, dst litestream.ReplicaClient, files []*ltx.FileInfo) error {
	if err := dst.Init(ctx); err != nil {
		return err
	}
	for _, f := range files {
		rd, err := src.OpenLTXFile(ctx, f.Level, f.MinTXID, f.MaxTXID, 0, 0)
		if err != nil {
			return err
		}
		_, err = dst.WriteLTXFile(ctx, f.Level, f.MinTXID, f.MaxTXID, rd)
		rd.Close()
		if err != nil {
			return err
		}
	}
	got, err := allLTXFiles(ctx, dst)
	if err != nil {
		return err
	}
	if len(got) != len(files) {
		return fmt.Errorf("copied %d files, the copy holds %d", len(files), len(got))
	}
	return nil
}
