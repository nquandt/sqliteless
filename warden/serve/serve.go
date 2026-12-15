// Package serve starts quicSQL for one database from a few environment
// variables, so the same image runs locally and in Container Apps without a
// config file to mount.
//
// The generated config has one database, an HTTP listener (Hrana and JSON),
// and bearer-token principals: "app" (read-write) and, optionally, "reader"
// (read-only). Tokens are stored as SHA-256 hashes, as quicSQL expects.
package serve

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Options describe the server.
type Options struct {
	DBName     string // URL path segment and quicSQL database name, e.g. "app"
	DBPath     string // /data/app.db, restored by the init container
	Listen     string // 0.0.0.0:7775
	Token      string // read-write bearer token ("app")
	ReadToken  string // optional read-only bearer token ("reader")
	Open       bool   // allow starting with no token (no auth): local development, or behind Easy Auth
	ConfigFile string // a full quicSQL config to use instead of generating one (no gateway)

	Entra          *Entra // validate Entra tokens and map app roles (replaces Token/ReadToken)
	Explorer       fs.FS  // serve the database explorer at /_explorer/ (nil: off)
	InternalListen string // quicSQL's loopback address behind the gateway (127.0.0.1:7776)

	// MemoryLimit is the container's memory limit in bytes (0: unknown). With
	// it, quicSQL's result, request and export caps and SQLite's heap limit are
	// sized to the replica, so one large query can't get the container killed.
	MemoryLimit int64
	// MaxDBBytes caps the database file (PRAGMA max_page_count): past it, writes
	// fail with "database or disk is full" instead of the replica running out
	// of disk. 0: no cap.
	MaxDBBytes int64
	// Tuning holds quicSQL's transaction, statement and concurrency limits
	// (SQLITELESS_TX_IDLE_TIMEOUT and the rest; zero fields: quicSQL's defaults).
	Tuning Tuning
	// StatusURL is warden's /status, relayed at /_sqliteless/status
	// (default http://127.0.0.1:7790/status).
	StatusURL string
	// Fence, when closed, makes the gateway refuse new writes with 503 (see
	// fence.go). The tracker closes it when a handover starts. Nil: Run makes
	// one, closed when Run is stopped.
	Fence *Fence

	// Databases, when set, are the several databases this deployment serves
	// (SQLITELESS_DATABASES), each at /<name>/; DBName, DBPath, Token,
	// ReadToken and Fence are then unused. Empty: the one database above.
	Databases []Database
	// DataDir is quicSQL's data_dir with several databases (default: the
	// parent of the first database's directory).
	DataDir string
}

// Limits are the quicSQL caps derived from MemoryLimit (zero: quicSQL defaults).
type Limits struct {
	MaxResultBytes  int64 // one result (raw values; JSON or Hrana encoding takes several times more)
	MaxRequestBytes int64 // one request body
	MaxExportBytes  int64 // /export builds the whole file in memory (/backup streams)
	SQLiteHeap      int64 // PRAGMA hard_heap_limit: SQLite's own allocations
	GoMemLimit      int64 // GOMEMLIMIT for quicSQL: the Go GC works harder near it
}

// LimitsFor sizes quicSQL's caps to a memory limit. At 512 MiB: results 16 MiB,
// requests 16 MiB, export 64 MiB, SQLite heap 64 MiB, Go soft limit 230 MiB.
// Measured: a 64 MiB result (quicSQL's default cap) took about 450 MB as JSON.
func LimitsFor(mem int64) Limits {
	if mem <= 0 {
		return Limits{}
	}
	atLeast := func(n, min int64) int64 {
		if n < min {
			return min
		}
		return n
	}
	return Limits{
		MaxResultBytes:  min(atLeast(mem/32, 4<<20), 64<<20),
		MaxRequestBytes: min(atLeast(mem/32, 4<<20), 64<<20),
		MaxExportBytes:  min(atLeast(mem/8, 16<<20), 1<<30),
		SQLiteHeap:      atLeast(mem/8, 32<<20),
		GoMemLimit:      mem * 45 / 100,
	}
}

// Tuning holds quicSQL limits an operator sets through the environment. A zero
// field leaves the key out of the config, so quicSQL's default applies.
type Tuning struct {
	TxIdleTimeout    time.Duration // tx_idle_timeout: an open transaction idle this long is rolled back (quicSQL: 30s)
	MaxTxLifetime    time.Duration // max_tx_lifetime: a Hrana stream (and its transaction) ends after this (quicSQL: 5m)
	StatementTimeout time.Duration // statement_timeout: one request's execution (quicSQL: 30s)
	MaxSessions      int           // max_sessions_per_db: open Hrana streams (quicSQL: 64)
	MaxConcurrent    int           // max_concurrent_per_db: requests in flight (quicSQL: no cap)
}

// The environment variables TuningFromEnv reads.
const (
	EnvTxIdleTimeout    = "SQLITELESS_TX_IDLE_TIMEOUT"
	EnvMaxTxLifetime    = "SQLITELESS_MAX_TX_LIFETIME"
	EnvStatementTimeout = "SQLITELESS_STATEMENT_TIMEOUT"
	EnvMaxSessions      = "SQLITELESS_MAX_SESSIONS"
	EnvMaxConcurrent    = "SQLITELESS_MAX_CONCURRENT_REQUESTS"
)

// TuningFromEnv reads the quicSQL limits from getenv (os.Getenv). Durations
// are Go durations (30s, 2m, 500ms); counts are whole numbers. Each must be
// above zero; an unset variable keeps quicSQL's default.
func TuningFromEnv(getenv func(string) string) (Tuning, error) {
	var t Tuning
	durs := []struct {
		name string
		dst  *time.Duration
	}{
		{EnvTxIdleTimeout, &t.TxIdleTimeout},
		{EnvMaxTxLifetime, &t.MaxTxLifetime},
		{EnvStatementTimeout, &t.StatementTimeout},
	}
	for _, d := range durs {
		v := strings.TrimSpace(getenv(d.name))
		if v == "" {
			continue
		}
		n, err := time.ParseDuration(v)
		if err != nil || n <= 0 {
			return Tuning{}, fmt.Errorf("%s=%q: want a duration above zero, such as 30s or 2m", d.name, v)
		}
		*d.dst = n
	}
	ints := []struct {
		name string
		dst  *int
	}{
		{EnvMaxSessions, &t.MaxSessions},
		{EnvMaxConcurrent, &t.MaxConcurrent},
	}
	for _, c := range ints {
		v := strings.TrimSpace(getenv(c.name))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Tuning{}, fmt.Errorf("%s=%q: want a whole number above zero", c.name, v)
		}
		*c.dst = n
	}
	return t, nil
}

// pageSize reads the page size from a SQLite file's header (4096 if unknown).
func pageSize(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 4096
	}
	defer f.Close()
	b := make([]byte, 2)
	if _, err := f.ReadAt(b, 16); err != nil {
		return 4096
	}
	n := int64(b[0])<<8 | int64(b[1])
	switch {
	case n == 1:
		return 65536
	case n >= 512 && n&(n-1) == 0:
		return n
	}
	return 4096
}

func (o Options) internalListen() string {
	if o.InternalListen != "" {
		return o.InternalListen
	}
	return "127.0.0.1:7776"
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// Config renders the quicSQL YAML for o.
func Config(o Options) (string, error) {
	if o.Multi() {
		for _, d := range o.Databases {
			if d.Token != "" || d.ReadToken != "" {
				o.Open = false // as with one database, a token always means auth
			}
		}
		if err := checkMulti(o); err != nil {
			return "", err
		}
		if o.Entra != nil && (o.Entra.ClientID == "" || o.Entra.TenantID == "") {
			return "", errors.New("Entra mode needs SQLITELESS_ENTRA_CLIENT_ID and SQLITELESS_ENTRA_TENANT_ID")
		}
		if o.Entra != nil {
			o.Open = false
		}
		dir := o.DataDir
		if dir == "" {
			dir = filepath.Dir(filepath.Dir(o.Databases[0].Path))
		}
		return render(o, dir, o.Databases), nil
	}
	if !nameRE.MatchString(o.DBName) {
		return "", fmt.Errorf("database name %q: use lowercase letters, digits, - and _", o.DBName)
	}
	if o.Entra != nil && (o.Entra.ClientID == "" || o.Entra.TenantID == "") {
		return "", errors.New("Entra mode needs SQLITELESS_ENTRA_CLIENT_ID and SQLITELESS_ENTRA_TENANT_ID")
	}
	if o.Token == "" && !o.Open {
		return "", errors.New("set SQLITELESS_TOKEN (or SQLITELESS_OPEN=true for local development)")
	}
	if o.Token != "" {
		o.Open = false // a token always means auth
	} else if o.ReadToken != "" {
		return "", errors.New("SQLITELESS_READ_TOKEN needs SQLITELESS_TOKEN too")
	}
	if o.ReadToken != "" && o.ReadToken == o.Token {
		return "", errors.New("SQLITELESS_READ_TOKEN must differ from SQLITELESS_TOKEN")
	}
	for _, t := range []string{o.Token, o.ReadToken} {
		if t != "" && (len(t) < 16 || strings.HasPrefix(t, "st_")) {
			return "", errors.New("tokens must be at least 16 characters and must not start with st_")
		}
	}
	one := Database{Name: o.DBName, Path: o.DBPath, Token: o.Token, ReadToken: o.ReadToken}
	return render(o, filepath.Dir(o.DBPath), []Database{one}), nil
}

// render writes the config of checked options: dbs is the one database of a
// single-database deployment, or all of them.
func render(o Options, dataDir string, dbs []Database) string {
	var b strings.Builder
	fmt.Fprintf(&b, "server:\n  data_dir: %s\n", q(dataDir))
	if o.Open {
		fmt.Fprintf(&b, "listeners:\n  - {name: h1, transport: h1, address: %s}\n", q(o.Listen))
	} else {
		fmt.Fprintf(&b, "listeners:\n  - {name: h1, transport: h1, address: %s, auth: [bearer]}\n", q(o.Listen))
		b.WriteString("auth:\n  principals:\n")
		for _, d := range dbs {
			rw, ro := principals(o, d.Name)
			fmt.Fprintf(&b, "    - {name: %s, methods: [{bearer: {token_hash: %s}}]}\n", rw, q(hash(d.Token)))
			if d.ReadToken != "" {
				fmt.Fprintf(&b, "    - {name: %s, methods: [{bearer: {token_hash: %s}}]}\n", ro, q(hash(d.ReadToken)))
			}
		}
	}
	b.WriteString("databases:\n")
	lim := LimitsFor(o.MemoryLimit)
	for _, d := range dbs {
		fmt.Fprintf(&b, "  - name: %s\n    backend: file\n    path: %s\n", d.Name, q(d.Path))
		// rw: never create an empty file; the init container restores it first.
		b.WriteString("    mode: rw\n    pragmas_preset: recommended\n")
		var pragmas []string
		if lim.SQLiteHeap > 0 {
			// SQLite's heap limit is per process: with several databases they
			// share it.
			pragmas = append(pragmas, fmt.Sprintf("hard_heap_limit: %d", lim.SQLiteHeap))
		}
		maxDB := o.MaxDBBytes
		if d.MaxDBBytes > 0 {
			maxDB = d.MaxDBBytes
		}
		if maxDB > 0 {
			pages := maxDB / pageSize(d.Path)
			if pages < 1 {
				pages = 1
			}
			pragmas = append(pragmas, fmt.Sprintf("max_page_count: %d", pages))
		}
		if len(pragmas) > 0 {
			fmt.Fprintf(&b, "    pragmas: {%s}\n", strings.Join(pragmas, ", "))
		}
		b.WriteString("    pool: {max_open: 8, tx_lock: immediate, busy_timeout: 20s}\n")
		if !o.Open {
			rw, ro := principals(o, d.Name)
			fmt.Fprintf(&b, "    grants:\n      - {principal: %s, level: read-write}\n", rw)
			if d.ReadToken != "" {
				fmt.Fprintf(&b, "      - {principal: %s, level: read-only}\n", ro)
			}
		}
	}
	// quicSQL's limits are server-wide; the session and concurrency caps
	// count per database.
	var limits []string
	if lim.MaxResultBytes > 0 {
		limits = append(limits, fmt.Sprintf("max_result_bytes: %d", lim.MaxResultBytes),
			fmt.Sprintf("max_request_bytes: %d", lim.MaxRequestBytes),
			fmt.Sprintf("max_export_bytes: %d", lim.MaxExportBytes))
	}
	t := o.Tuning
	for _, d := range []struct {
		key string
		v   time.Duration
	}{
		{"tx_idle_timeout", t.TxIdleTimeout},
		{"max_tx_lifetime", t.MaxTxLifetime},
		{"statement_timeout", t.StatementTimeout},
	} {
		if d.v > 0 {
			limits = append(limits, fmt.Sprintf("%s: %s", d.key, d.v))
		}
	}
	if t.MaxSessions > 0 {
		limits = append(limits, fmt.Sprintf("max_sessions_per_db: %d", t.MaxSessions))
	}
	if t.MaxConcurrent > 0 {
		limits = append(limits, fmt.Sprintf("max_concurrent_per_db: %d", t.MaxConcurrent))
	}
	if len(limits) > 0 {
		b.WriteString("limits:\n")
		for _, l := range limits {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}
	return b.String()
}

// Exec writes the config and replaces this process with quicSQL, so quicSQL
// receives the container's signals itself.
func Exec(o Options) error {
	path := o.ConfigFile
	if path == "" {
		cfg, err := Config(o)
		if err != nil {
			return err
		}
		path = filepath.Join(os.TempDir(), "quicsql.yaml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			return err
		}
	}
	bin, args, err := QuicSQL(path)
	if err != nil {
		return err
	}
	return syscall.Exec(bin, args, os.Environ())
}

// BuiltinQuicSQL is set when quicSQL is compiled into this binary (warden
// quicsql), as in the published image.
var BuiltinQuicSQL bool

// QuicSQL returns the program and argv that run quicSQL with the config at
// path: this binary's built-in quicSQL when there is one, else quicsql on PATH.
func QuicSQL(path string) (string, []string, error) {
	if BuiltinQuicSQL {
		self, err := os.Executable()
		if err != nil {
			return "", nil, err
		}
		return self, []string{"warden", "quicsql", "--config", path}, nil
	}
	bin, err := exec.LookPath("quicsql")
	if err != nil {
		return "", nil, err
	}
	return bin, []string{"quicsql", "--config", path}, nil
}

func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// q quotes a YAML scalar.
func q(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
