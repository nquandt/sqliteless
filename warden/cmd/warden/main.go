// Command warden keeps one database durable in Azure Blob Storage and makes
// sure only one replica writes it.
//
//	warden serve                    with Blob storage set: the whole replica in
//	                                one container (restore, serve, replicate,
//	                                hand over); without it: the server only
//	warden sqlite-init | sqlite-run (init container | sidecar, for the
//	                                optional sidecar layout)
//	warden restore -o <file> [--timestamp <RFC 3339> | --txid <hex>]
//	               [--to-prefix <new prefix>]
//	                                point-in-time copy; reads the live prefix
//	                                only (no lease, no writes there)
//	warden restore --list           what the history holds
//	warden restore|import --db <name> ...
//	                                with several databases (SQLITELESS_DATABASES):
//	                                the database to restore or import into
//	warden import [--replace] <file>
//	                                a local SQLite file becomes the first
//	                                state of the database (no instance may
//	                                run on the prefix meanwhile)
//
//	warden quicsql --config <file>  quicSQL itself, when built in (build.sh)
//
// The Postgres research commands (pg-init, pg-run, pg-wrap) are built only
// with -tags pg; see pg.go.
//
// Configuration comes from environment variables (see envConfig).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nquandt/sqliteless/warden/explorer"
	"github.com/nquandt/sqliteless/warden/serve"
	"github.com/nquandt/sqliteless/warden/sqlitetrack"
	"github.com/nquandt/sqliteless/warden/sysmem"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func boolEnv(k string, def bool) bool {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warden: %s=%q: want true or false\n", k, v)
		os.Exit(2)
	}
	return b
}

func dur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		d, err := time.ParseDuration(v)
		if err == nil {
			return d
		}
	}
	return def
}

// extra holds commands that only some builds include (the Postgres research
// track, with -tags pg), keyed by name.
var extra = map[string]func(ctx context.Context, conn, owner string, log *slog.Logger) error{}

// quicsqlMain runs quicSQL when it is built in (-tags quicsql, see quicsql.go).
var quicsqlMain func()

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: warden serve|sqlite-init|sqlite-run|restore|import")
		os.Exit(2)
	}
	if os.Args[1] == "quicsql" && quicsqlMain != nil {
		// quicSQL itself, started by serve as a child process. Dispatch before
		// any of warden's own setup (logging, GOMEMLIMIT).
		os.Args = append([]string{"quicsql"}, os.Args[2:]...)
		quicsqlMain()
		return
	}
	owner := env("WARDEN_OWNER", hostname())
	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("owner", owner, "cmd", os.Args[1])

	// Storage: AZURE_STORAGE_ACCOUNT, and either AZURE_STORAGE_KEY or nothing
	// (then managed identity through Azure's default credential chain; set
	// AZURE_CLIENT_ID for a user-assigned identity). AZURE_BLOB_ENDPOINT
	// overrides the endpoint (Azurite, sovereign clouds). Or
	// AZURE_STORAGE_CONNECTION_STRING (with AccountKey): its account, key and
	// blob endpoint fill in whichever of the above are unset, for the lease
	// and for Litestream's restore and replication alike.
	account := os.Getenv("AZURE_STORAGE_ACCOUNT")
	key := os.Getenv("AZURE_STORAGE_KEY")
	defaultEndpoint := "https://" + account + ".blob.core.windows.net/"
	conn := os.Getenv("AZURE_STORAGE_CONNECTION_STRING")
	if conn != "" {
		cs, err := sqlitetrack.ParseConnString(conn)
		if err != nil {
			fmt.Fprintln(os.Stderr, "warden: AZURE_STORAGE_CONNECTION_STRING:", err)
			os.Exit(2)
		}
		if account != "" && account != cs.Account {
			fmt.Fprintf(os.Stderr, "warden: AZURE_STORAGE_ACCOUNT %q and the connection string's AccountName %q differ\n", account, cs.Account)
			os.Exit(2)
		}
		account = cs.Account
		if key == "" {
			key = cs.Key
		}
		defaultEndpoint = cs.Endpoint
	}
	endpoint := env("AZURE_BLOB_ENDPOINT", defaultEndpoint)
	if conn == "" && key != "" {
		conn = fmt.Sprintf("DefaultEndpointsProtocol=%s;AccountName=%s;AccountKey=%s;BlobEndpoint=%s;",
			strings.SplitN(endpoint, ":", 2)[0], account, key, endpoint)
	}
	if account == "" && conn == "" && (os.Args[1] == "sqlite-init" || os.Args[1] == "sqlite-run" || os.Args[1] == "restore" || os.Args[1] == "import") {
		fmt.Fprintln(os.Stderr, "warden: set AZURE_STORAGE_ACCOUNT (and AZURE_STORAGE_KEY, or use a managed identity)")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Limits: the container's memory (cgroup, or SQLITELESS_MEMORY_LIMIT) and
	// the database's size cap (SQLITELESS_MAX_DB_SIZE, e.g. 512Mi).
	memLimit := sysmem.Limit()
	if v := os.Getenv("SQLITELESS_MEMORY_LIMIT"); v != "" {
		memLimit = mustSize("SQLITELESS_MEMORY_LIMIT", v)
	}
	maxDB := mustSize("SQLITELESS_MAX_DB_SIZE", os.Getenv("SQLITELESS_MAX_DB_SIZE"))
	restartPct := 90.0
	if v := os.Getenv("WARDEN_MEMORY_RESTART_PERCENT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			restartPct = f
		}
	}
	// warden's own heap: the Go GC works harder as it nears this (quicSQL gets
	// its own share, see serve.LimitsFor).
	if memLimit > 0 && os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(memLimit * 15 / 100)
	}

	sqliteConfig := func() sqlitetrack.Config {
		return sqlitetrack.Config{
			DBPath:       env("WARDEN_DB", "/data/app.db"),
			Account:      account,
			AccountKey:   key,
			Endpoint:     endpoint,
			ConnString:   conn,
			Container:    env("WARDEN_CONTAINER", "sqliteless"),
			Prefix:       env("WARDEN_PREFIX", "db/default/app"),
			Owner:        owner,
			LeaseTTL:     dur("WARDEN_LEASE_TTL", 15*time.Second),
			LeaseRenew:   dur("WARDEN_LEASE_RENEW", 2*time.Second),
			SyncInterval: dur("WARDEN_SYNC_INTERVAL", time.Second),
			HealthAddr:   env("WARDEN_HEALTH_ADDR", ":7790"),
			DrainWait:    dur("WARDEN_DRAIN_WAIT", 50*time.Second),
			L0Retention:  dur("WARDEN_L0_RETENTION", time.Minute),
			Log:          log,

			SnapshotInterval:  mustDur("SQLITELESS_SNAPSHOT_INTERVAL", 24*time.Hour),
			SnapshotRetention: mustDur("SQLITELESS_SNAPSHOT_RETENTION", 24*time.Hour),

			MaxDBBytes:      maxDB,
			MemoryLimit:     memLimit,
			MemoryRestartAt: restartPct / 100,

			ExitAfterHandover: boolEnv("WARDEN_EXIT_AFTER_HANDOVER", true),
		}
	}

	// Several databases (SQLITELESS_DATABASES), or nil: one, as always.
	names := databaseNames()

	var err error
	switch os.Args[1] {
	case "serve":
		o := serveOptions(log)
		o.MemoryLimit, o.MaxDBBytes = memLimit, maxDB
		if names != nil {
			multiServeOptions(&o, names)
		}
		switch {
		case account == "" && conn == "":
			// Server only: the sidecar layout (or a local file with no Blob).
			err = serve.Run(ctx, o, log)
		case names != nil:
			err = runMany(ctx, o, sqliteConfig(), log)
		default:
			// Single container: restore, serve, replicate, hand over.
			err = runAll(ctx, o, sqliteConfig(), log)
		}
	case "restore", "import":
		c, args, perr := pickDB(sqliteConfig(), names, os.Args[2:])
		switch {
		case perr != nil:
			err = perr
		case os.Args[1] == "restore":
			err = restoreCmd(ctx, c, args)
		default:
			err = importCmd(ctx, c, args)
		}
	case "sqlite-gate":
		err = sqlitetrack.HoldGate(os.Args[2])
	case "sqlite-init", "sqlite-run":
		if names != nil {
			err = fmt.Errorf("%s: several databases (%s) run in one container only (warden serve)", os.Args[1], serve.EnvDatabases)
			break
		}
		c := sqliteConfig()
		if os.Args[1] == "sqlite-init" {
			err = sqlitetrack.Init(ctx, c)
		} else {
			err = sqlitetrack.Run(ctx, c)
		}
	default:
		if run, ok := extra[os.Args[1]]; ok {
			err = run(ctx, conn, owner, log)
		} else {
			err = fmt.Errorf("unknown command %q", os.Args[1])
		}
	}
	if err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

// serveOptions reads the server's settings from the environment.
func serveOptions(log *slog.Logger) serve.Options {
	o := serve.Options{
		DBName:         env("SQLITELESS_DB", "app"),
		DBPath:         env("WARDEN_DB", "/data/app.db"),
		Listen:         env("SQLITELESS_LISTEN", "0.0.0.0:7775"),
		InternalListen: os.Getenv("SQLITELESS_INTERNAL_LISTEN"),
		Token:          os.Getenv("SQLITELESS_TOKEN"),
		ReadToken:      os.Getenv("SQLITELESS_READ_TOKEN"),
		Open:           os.Getenv("SQLITELESS_OPEN") == "true",
		ConfigFile:     os.Getenv("SQLITELESS_QUICSQL_CONFIG"),
	}
	tuning, err := serve.TuningFromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warden:", err)
		os.Exit(2)
	}
	o.Tuning = tuning
	if id := os.Getenv("SQLITELESS_ENTRA_CLIENT_ID"); id != "" {
		if o.Token != "" || o.ReadToken != "" {
			fmt.Fprintln(os.Stderr, "warden: SQLITELESS_ENTRA_CLIENT_ID replaces SQLITELESS_TOKEN/SQLITELESS_READ_TOKEN; set one or the other")
			os.Exit(2)
		}
		o.Open = false
		o.Entra = &serve.Entra{
			ClientID: id,
			TenantID: os.Getenv("SQLITELESS_ENTRA_TENANT_ID"),
			Issuer:   os.Getenv("SQLITELESS_ENTRA_ISSUER"),
			KeysURL:  os.Getenv("SQLITELESS_ENTRA_KEYS_URL"),
		}
	}
	if os.Getenv("SQLITELESS_EXPLORER") == "true" {
		if o.Explorer = explorer.Files(); o.Explorer == nil {
			log.Warn("SQLITELESS_EXPLORER=true but this binary was built without the explorer")
		}
	}
	return o
}

// runAll is the single-container mode: one process does what the init
// container, the main container and the sidecar do in the sidecar layout.
//
//  1. restore the database from Blob and take the lease (sqlite-init);
//  2. start the gateway and quicSQL;
//  3. keep the lease and replicate (sqlite-run) until SIGTERM or a lease
//     break, then close the write gate, sync, record the handover, stop the
//     server, and let the gate go.
//
// The server runs on its own context, so it keeps answering reads while the
// tracker hands over; the tracker stops quicSQL (StopApp) before releasing the
// gate. The gateway stops last, when runAll returns.
// If the server dies on its own, the tracker hands over and the process exits
// with an error, so the platform restarts the replica. After a lease-break
// handover (WARDEN_EXIT_AFTER_HANDOVER) the tracker stops the server and
// returns nil: the process exits 0.
func runAll(ctx context.Context, o serve.Options, c sqlitetrack.Config, log *slog.Logger) error {
	c.DBPath = o.DBPath
	if err := sqlitetrack.Init(ctx, c); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if ctx.Err() != nil {
		return nil
	}

	// The gateway refuses new writes from the first step of a handover.
	fence := &serve.Fence{}
	o.Fence = fence
	c.Fence = func() { fence.Close(time.Second) }
	sctx, stopServe := context.WithCancel(context.Background())
	defer stopServe()
	serveDone := make(chan struct{})
	var serverDied atomic.Bool
	// The gateway outlives quicSQL: it answers clients (503 once the fence is
	// closed) until runAll returns, just before the process exits.
	srv, serveErr := serve.Start(sctx, o, log)
	defer srv.Close()
	go func() {
		if serveErr == nil {
			serveErr = srv.Wait()
		}
		close(serveDone)
	}()

	rctx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	go func() {
		select {
		case <-serveDone:
			if sctx.Err() == nil {
				log.Error("server exited; handing over", "err", serveErr)
				serverDied.Store(true)
				stopRun()
			}
		case <-rctx.Done():
		}
	}()

	c.StopApp = func() {
		stopServe()
		<-serveDone
	}
	err := sqlitetrack.Run(rctx, c)
	stopServe()
	<-serveDone
	if err == nil && serverDied.Load() {
		err = fmt.Errorf("server exited: %v", serveErr)
	}
	if err == nil && ctx.Err() == nil {
		log.Info("exit: handed over after a lease break; another replica owns the database")
	}
	return err
}

// mustDur reads a positive duration, or exits.
func mustDur(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		fmt.Fprintf(os.Stderr, "warden: %s=%q: want a positive duration such as 24h or 168h\n", name, v)
		os.Exit(2)
	}
	return d
}

func mustSize(name, v string) int64 {
	n, err := sysmem.ParseSize(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warden: %s: %v\n", name, err)
		os.Exit(2)
	}
	return n
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}
