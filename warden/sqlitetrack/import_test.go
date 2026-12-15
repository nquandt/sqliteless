package sqlitetrack

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"

	"github.com/nquandt/sqliteless/warden/lease"
)

// importLeaseFake is the lease for imports: busy means a running instance
// holds it. The handoff record outlives the lease, as the blob does.
type importLeaseFake struct {
	mu       sync.Mutex
	busy     bool
	taken    int
	handoff  *lease.Handoff
	released int
}

func (f *importLeaseFake) Keep(ctx context.Context, events chan<- lease.Event) { <-ctx.Done() }
func (f *importLeaseFake) Release(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released++
	return nil
}
func (f *importLeaseFake) WriteHandoff(ctx context.Context, ho lease.Handoff) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handoff = &ho
	return nil
}
func (f *importLeaseFake) ReadHandoff(ctx context.Context) (*lease.Handoff, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handoff, nil
}

type importEnv struct {
	dir  string
	fl   *importLeaseFake
	c    Config
	blob string
}

func newImportEnv(t *testing.T) *importEnv {
	dir := t.TempDir()
	e := &importEnv{dir: dir, fl: &importLeaseFake{}, blob: filepath.Join(dir, "blob")}
	e.c = Config{
		DBPath: filepath.Join(dir, "data", "app.db"),
		Prefix: "db/test/app",
		Log:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		testAcquire: func(ctx context.Context) (importLease, error) {
			e.fl.mu.Lock()
			defer e.fl.mu.Unlock()
			if e.fl.busy {
				return nil, errLeaseHeld
			}
			e.fl.taken++
			return e.fl, nil
		},
		testReplicaAt: func(prefix string) litestream.ReplicaClient {
			return file.NewReplicaClient(filepath.Join(e.blob, prefix, "ltx"))
		},
	}
	if err := os.MkdirAll(filepath.Dir(e.c.DBPath), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

// contents is what an instance starting on prefix restores: each table with
// its rows, in order.
func (e *importEnv) contents(t *testing.T, prefix string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "restored.db")
	if _, err := fastRestore(context.Background(), e.c.testReplicaAt(prefix), out, 4, e.c.Log, ""); err != nil {
		t.Fatalf("restore %s: %v", prefix, err)
	}
	return dbContents(t, out)
}

func dbContents(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity of %s: %q %v", path, ok, err)
	}
	tables, err := db.Query("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE '\\_litestream%' ESCAPE '\\' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		tables.Scan(&n)
		names = append(names, n)
	}
	tables.Close()
	var b strings.Builder
	for _, n := range names {
		r, err := db.Query(fmt.Sprintf("SELECT * FROM %q ORDER BY 1", n))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s:", n)
		for r.Next() {
			var a, v any
			r.Scan(&a, &v)
			fmt.Fprintf(&b, " %v=%v", a, v)
		}
		r.Close()
		b.WriteString("\n")
	}
	return b.String()
}

// source writes a database with the given statements. With wal, the file is
// left in WAL mode with the last statement only in its -wal (as a copy taken
// while an app had it open), not checkpointed into the main file.
func source(t *testing.T, path string, wal bool, stmts ...string) {
	t.Helper()
	work := path
	if wal {
		work = filepath.Join(t.TempDir(), "live.db")
	}
	db, err := sql.Open("sqlite", work)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if wal {
		stmts = append([]string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0"}, stmts...)
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if wal {
		// Copy the file and its WAL while the database is open: the copy is a
		// WAL-mode database whose last writes are only in the -wal.
		for _, sfx := range []string{"", "-wal"} {
			b, err := os.ReadFile(work + sfx)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+sfx, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	db.Close()
}

func fileState(t *testing.T, path string) string {
	t.Helper()
	var b strings.Builder
	for _, sfx := range []string{"", "-wal", "-shm", "-journal"} {
		fi, err := os.Stat(path + sfx)
		if err != nil {
			fmt.Fprintf(&b, "%s: none\n", sfx)
			continue
		}
		data, _ := os.ReadFile(path + sfx)
		h := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s: %d %s %s %s\n", sfx, fi.Size(), fi.Mode(), fi.ModTime(), hex.EncodeToString(h[:8]))
	}
	return b.String()
}

var firstStmts = []string{
	"CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT)",
	"CREATE INDEX users_name ON users(name)",
	"CREATE TABLE \"order items\"(id INTEGER PRIMARY KEY, sku TEXT)",
	"INSERT INTO users(name) VALUES ('ann'), ('bob'), ('cy')",
	"INSERT INTO \"order items\"(sku) VALUES ('x1'), ('x2')",
	"INSERT INTO users(name) VALUES ('dee')", // with wal: only in the -wal
}

const firstContents = "order items: 1=x1 2=x2\nusers: 1=ann 2=bob 3=cy 4=dee\n"

// TestImport imports a WAL-mode file (with a -wal) into an empty database,
// refuses a second import, replaces with --replace (the old history stays
// restorable under another prefix), and leaves the operator's file as it was.
func TestImport(t *testing.T) {
	ctx := context.Background()
	e := newImportEnv(t)
	src := filepath.Join(e.dir, "src", "old.db")
	os.MkdirAll(filepath.Dir(src), 0o755)
	source(t, src, true, firstStmts...)
	if _, err := os.Stat(src + "-wal"); err != nil {
		t.Fatal("the source has no -wal:", err)
	}
	before := fileState(t, src)

	// Into an empty database.
	res, err := Import(ctx, e.c, ImportRequest{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Rows) != "[{order items 2} {users 4}]" {
		t.Fatalf("row counts %v", res.Rows)
	}
	if res.MovedTo != "" || res.TXID == 0 {
		t.Fatalf("result %+v", res)
	}
	if got := e.contents(t, e.c.Prefix); got != firstContents {
		t.Fatalf("restored after the import:\n%s\nwant:\n%s", got, firstContents)
	}
	if e.fl.handoff == nil || e.fl.handoff.Position != res.TXID.String() || !e.fl.handoff.Clean {
		t.Fatalf("handoff %+v, want position %s", e.fl.handoff, res.TXID)
	}
	if e.fl.taken != 1 || e.fl.released != 1 {
		t.Fatalf("lease taken %d released %d", e.fl.taken, e.fl.released)
	}
	if after := fileState(t, src); after != before {
		t.Fatalf("the source changed:\n%s\nvs\n%s", before, after)
	}
	if ents, _ := os.ReadDir(filepath.Dir(e.c.DBPath)); len(ents) != 0 {
		t.Fatalf("the import left files behind: %v", ents)
	}

	// A second import is refused and changes nothing.
	src2 := filepath.Join(e.dir, "src", "new.db")
	source(t, src2, false, "CREATE TABLE things(id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO things(v) VALUES ('new')")
	blobBefore := listing(t, file.NewReplicaClient(e.blob))
	ho := *e.fl.handoff
	if _, err := Import(ctx, e.c, ImportRequest{Source: src2}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("import over a database with tables: %v", err)
	}
	if got := listing(t, file.NewReplicaClient(e.blob)); got != blobBefore {
		t.Fatal("a refused import changed Blob")
	}
	if *e.fl.handoff != ho || e.fl.released != 2 {
		t.Fatalf("a refused import changed the handoff (%+v) or kept the lease (released %d)", e.fl.handoff, e.fl.released)
	}

	// --replace: the new file replaces it; the old history moves aside.
	res, err = Import(ctx, e.c, ImportRequest{Source: src2, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.MovedTo == "" || !strings.HasPrefix(res.MovedTo, e.c.Prefix+"-replaced-") || res.OldTables != 3 {
		t.Fatalf("result %+v", res)
	}
	if got := e.contents(t, e.c.Prefix); got != "things: 1=new\n" {
		t.Fatalf("restored after --replace:\n%s", got)
	}
	if got := e.contents(t, res.MovedTo); got != firstContents {
		t.Fatalf("the old history under %s:\n%s", res.MovedTo, got)
	}
	if e.fl.handoff.Position != res.TXID.String() {
		t.Fatalf("handoff %+v after --replace, want %s", e.fl.handoff, res.TXID)
	}
	if after := fileState(t, src); after != before {
		t.Fatal("the first source changed")
	}
}

// TestImportOverEmptyDatabase: a database with history but no tables (an
// instance started and nothing was written) counts as empty. The import
// goes ahead, and the old history is moved aside all the same.
func TestImportOverEmptyDatabase(t *testing.T) {
	ctx := context.Background()
	e := newImportEnv(t)
	blank := filepath.Join(e.dir, "blank.db")
	if err := setJournalMode(ctx, blank, "WAL"); err != nil {
		t.Fatal(err)
	}
	if err := pushCopy(ctx, blank, e.c.testReplicaAt(e.c.Prefix), e.c.Log); err != nil {
		t.Fatal(err)
	}
	e.fl.handoff = &lease.Handoff{Owner: "instance", Position: "0000000000000001", Clean: true}
	src := filepath.Join(e.dir, "src.db")
	source(t, src, false, firstStmts...)
	res, err := Import(ctx, e.c, ImportRequest{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	if res.OldTables != 0 || res.MovedTo == "" {
		t.Fatalf("result %+v", res)
	}
	if got := e.contents(t, e.c.Prefix); got != firstContents {
		t.Fatalf("restored:\n%s", got)
	}
}

// TestImportRefusals: a file that fails the integrity check, a file that is
// not SQLite, and a running instance (the lease is held) are refused before
// anything reaches Blob.
func TestImportRefusals(t *testing.T) {
	ctx := context.Background()
	e := newImportEnv(t)

	// Corrupt an index page: the file opens, the integrity check fails.
	bad := filepath.Join(e.dir, "bad.db")
	stmts := []string{"PRAGMA page_size=4096", "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)", "CREATE INDEX t_v ON t(v)"}
	for i := 0; i < 400; i++ {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO t(v) VALUES ('%s-%d')", strings.Repeat("v", 40), i))
	}
	source(t, bad, false, stmts...)
	var root int
	func() {
		db, _ := sql.Open("sqlite", bad)
		defer db.Close()
		if err := db.QueryRow("SELECT rootpage FROM sqlite_schema WHERE name='t_v'").Scan(&root); err != nil {
			t.Fatal(err)
		}
	}()
	f, err := os.OpenFile(bad, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Swap two cells' pointers in the index's root page: still a b-tree page,
	// but its keys are out of order.
	page := make([]byte, 4096)
	off := int64(root-1) * 4096
	if _, err := f.ReadAt(page, off); err != nil {
		t.Fatal(err)
	}
	hdr := 12
	if page[0] == 0x0a {
		hdr = 8
	}
	a, b := hdr, hdr+2
	page[a], page[a+1], page[b], page[b+1] = page[b], page[b+1], page[a], page[a+1]
	if _, err := f.WriteAt(page, off); err != nil {
		t.Fatal(err)
	}
	f.Close()
	badState := fileState(t, bad)
	if _, err := Import(ctx, e.c, ImportRequest{Source: bad}); err == nil || !strings.Contains(err.Error(), "integrity check failed") {
		t.Fatalf("corrupt file: %v", err)
	}
	if fileState(t, bad) != badState {
		t.Fatal("the corrupt source changed")
	}

	text := filepath.Join(e.dir, "notes.txt")
	os.WriteFile(text, []byte("hello, this is not a database\n"), 0o644)
	if _, err := Import(ctx, e.c, ImportRequest{Source: text}); err == nil || !strings.Contains(err.Error(), "not a SQLite database") {
		t.Fatalf("text file: %v", err)
	}
	if _, err := Import(ctx, e.c, ImportRequest{Source: filepath.Join(e.dir, "missing.db")}); err == nil {
		t.Fatal("missing file imported")
	}

	good := filepath.Join(e.dir, "good.db")
	source(t, good, false, firstStmts...)
	e.fl.busy = true
	if _, err := Import(ctx, e.c, ImportRequest{Source: good}); err == nil || !strings.Contains(err.Error(), "lease is held") {
		t.Fatalf("import while an instance runs: %v", err)
	}
	if e.fl.taken != 0 || e.fl.handoff != nil {
		t.Fatalf("lease taken %d, handoff %+v", e.fl.taken, e.fl.handoff)
	}
	if _, err := os.Stat(e.blob); err == nil {
		t.Fatal("a refused import wrote to Blob")
	}

	e.fl.busy = false
	if _, err := Import(ctx, e.c, ImportRequest{Source: good}); err != nil {
		t.Fatal(err)
	}
}
