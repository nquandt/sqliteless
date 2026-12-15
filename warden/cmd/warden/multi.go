package main

// Several databases in one deployment (SQLITELESS_DATABASES=a,b,c).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nquandt/sqliteless/warden/serve"
	"github.com/nquandt/sqliteless/warden/sqlitetrack"
)

// databaseNames reads SQLITELESS_DATABASES: nil when unset (one database,
// as always), or exits on a bad list.
func databaseNames() []string {
	v := os.Getenv(serve.EnvDatabases)
	if strings.TrimSpace(v) == "" {
		return nil
	}
	names, err := serve.DatabaseNames(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warden:", err)
		os.Exit(2)
	}
	return names
}

// prefixFor is the blob prefix of database name: a sibling of WARDEN_PREFIX,
// <parent of WARDEN_PREFIX>/<name>. With the default WARDEN_PREFIX
// (db/default/app) that is db/default/<name>, so a database named app keeps
// the layout of a one-database deployment.
func prefixFor(prefix, name string) string {
	dir := path.Dir(strings.TrimSuffix(prefix, "/"))
	if dir == "." || dir == "/" || dir == "" {
		return name
	}
	return dir + "/" + name
}

// dataDir holds the databases' directories: the directory of WARDEN_DB.
func dataDir() string { return filepath.Dir(env("WARDEN_DB", "/data/app.db")) }

// dbConfig is the tracker of database name: its own file (in its own
// directory, which also holds its lease ID and Litestream's state) and its
// own blob prefix, so its own lease and replica.
func dbConfig(c sqlitetrack.Config, name string) sqlitetrack.Config {
	c.DBPath = filepath.Join(dataDir(), name, name+".db")
	c.Prefix = prefixFor(c.Prefix, name)
	c.Log = c.Log.With("db", name)
	return c
}

// pickDB takes --db <name> (or --db=<name>) out of args, for restore and
// import. With several databases it is required; with one it is refused.
func pickDB(c sqlitetrack.Config, names []string, args []string) (sqlitetrack.Config, []string, error) {
	var name string
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--db" || a == "-db":
			if i+1 == len(args) {
				return c, nil, errors.New("--db needs a database name")
			}
			name = args[i+1]
			i++
		case strings.HasPrefix(a, "--db=") || strings.HasPrefix(a, "-db="):
			name = a[strings.Index(a, "=")+1:]
		default:
			rest = append(rest, a)
		}
	}
	switch {
	case names == nil && name != "":
		return c, nil, fmt.Errorf("--db %s: this deployment has one database (%s is not set); leave --db out", name, serve.EnvDatabases)
	case names == nil:
		return c, rest, nil
	case name == "":
		return c, nil, fmt.Errorf("this deployment has several databases (%s): name one with --db <name> (one of %s)", serve.EnvDatabases, strings.Join(names, ", "))
	case !slices.Contains(names, name):
		return c, nil, fmt.Errorf("--db %s: not one of %s (%s)", name, strings.Join(names, ", "), serve.EnvDatabases)
	}
	return dbConfig(c, name), rest, nil
}

// multiServeOptions fills o.Databases from the environment, or exits.
func multiServeOptions(o *serve.Options, names []string) {
	fail := func(msg string) {
		fmt.Fprintln(os.Stderr, "warden:", msg)
		os.Exit(2)
	}
	for _, k := range []string{"SQLITELESS_DB", "SQLITELESS_TOKEN", "SQLITELESS_READ_TOKEN"} {
		if os.Getenv(k) != "" {
			fail(fmt.Sprintf("%s and %s: set one or the other (with several databases, tokens are %s and %s)",
				serve.EnvDatabases, k, serve.EnvFor(serve.EnvToken, "<NAME>"), serve.EnvFor(serve.EnvReadToken, "<NAME>")))
		}
	}
	dbs, err := serve.DatabasesFromEnv(names, dataDir(), os.Getenv)
	if err != nil {
		fail(err.Error())
	}
	if o.Entra != nil {
		for _, d := range dbs {
			if d.Token != "" || d.ReadToken != "" {
				fail(fmt.Sprintf("SQLITELESS_ENTRA_CLIENT_ID replaces %s/%s; set one or the other",
					serve.EnvFor(serve.EnvToken, d.Name), serve.EnvFor(serve.EnvReadToken, d.Name)))
			}
		}
	}
	o.Databases, o.DataDir = dbs, dataDir()
	o.DBName, o.DBPath, o.Token, o.ReadToken = "", "", "", ""
	// Check the whole config now: a bad one stops the start before any lease
	// is taken. (In Entra mode the gateway's own tokens are made at start.)
	check := *o
	if check.Entra != nil {
		check.Databases = slices.Clone(dbs)
		for i := range check.Databases {
			check.Databases[i].Token, check.Databases[i].ReadToken = fmt.Sprintf("check-token-%04d-w", i), fmt.Sprintf("check-token-%04d-r", i)
		}
	}
	if _, err := serve.Config(check); err != nil {
		fail(err.Error())
	}
}

// runMany is runAll for several databases: one quicSQL serves every file, and
// each database has a tracker of its own (lease, Litestream replica, write
// gate, limits monitor), under its own prefix.
//
//   - A stop (SIGTERM), a lost lease, the memory watchdog, a failed handover
//     or the server dying: every database hands over, quicSQL stops once all
//     of them have, and the process exits, as with one database.
//   - A lease break on one database (another replica asks for it): that
//     database hands over alone. quicSQL keeps serving the others; the
//     gateway refuses every request to the one handed over, and its write
//     gate stays shut until quicSQL stops, so no write can commit there after
//     the handover position. When every database has been handed over the
//     process exits (0).
//
// /health and /ready on the health port cover all databases; each database
// has its own at /<db>/health, /<db>/ready and /<db>/status.
func runMany(ctx context.Context, o serve.Options, base sqlitetrack.Config, log *slog.Logger) error {
	n := len(o.Databases)
	cs := make([]sqlitetrack.Config, n)
	for i := range o.Databases {
		d := &o.Databases[i]
		d.Fence = &serve.Fence{}
		c := dbConfig(base, d.Name)
		c.DBPath = d.Path
		if d.MaxDBBytes > 0 {
			c.MaxDBBytes = d.MaxDBBytes
		}
		if i > 0 {
			c.MemoryRestartAt = 0 // one watchdog for the replica's memory
		}
		cs[i] = c
	}

	// Restore every database (each takes its own lease) at once.
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := os.MkdirAll(filepath.Dir(cs[i].DBPath), 0o755); err != nil {
				errs[i] = err
				return
			}
			if err := sqlitetrack.Init(ctx, cs[i]); err != nil {
				errs[i] = fmt.Errorf("restore %s: %w", o.Databases[i].Name, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}

	// The health port: one mux for every tracker, and the replica-wide view.
	h := &replicaHealth{owner: base.Owner, names: o.DatabaseList(), states: map[string][2]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", h.serveHealth)
	mux.HandleFunc("/ready", h.serveReady)
	if base.HealthAddr != "" {
		ln, err := net.Listen("tcp", base.HealthAddr)
		if err != nil {
			log.Error("health listener", "addr", base.HealthAddr, "err", err)
		} else {
			hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
			go func() { _ = hs.Serve(ln) }()
			defer hs.Close()
		}
	}

	sctx, stopServe := context.WithCancel(context.Background())
	defer stopServe()
	srv, serveErr := serve.Start(sctx, o, log)
	defer srv.Close()
	serveDone := make(chan struct{})
	go func() {
		if serveErr == nil {
			serveErr = srv.Wait()
		}
		close(serveDone)
	}()

	rctx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	var serverDied atomic.Bool
	go func() {
		select {
		case <-serveDone:
			if sctx.Err() == nil {
				log.Error("server exited; handing over every database", "err", serveErr)
				serverDied.Store(true)
				stopRun()
			}
		case <-rctx.Done():
		}
	}()

	// quicSQL stops once: when every tracker still running has handed over
	// (each calls StopApp from its release), so one database's quick handover
	// does not cut the others' drain short.
	var (
		bmu     sync.Mutex
		pending = n
		allIn   = make(chan struct{})
		arrived = make([]bool, n)
	)
	arrive := func(i int) {
		bmu.Lock()
		defer bmu.Unlock()
		if !arrived[i] {
			arrived[i] = true
			if pending--; pending == 0 {
				close(allIn)
			}
		}
	}
	stopServer := sync.OnceFunc(func() { stopServe(); <-serveDone })

	errs = make([]error, n)
	for i := range cs {
		c := &cs[i]
		name := o.Databases[i].Name
		fence := o.Databases[i].Fence
		c.Fence = func() { fence.Close(time.Second) }
		c.HealthAddr, c.HealthMux, c.HealthPrefix = "", mux, "/"+name
		c.OnState = func(s, why string) { h.set(name, s, why) }
		c.SharedServer = true
		c.StopApp = func() {
			stopRun() // the replica is going: every database hands over
			arrive(i)
			<-allIn
			stopServer()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := sqlitetrack.Run(rctx, *c)
			errs[i] = err
			if err != nil {
				stopRun()
			} else if rctx.Err() == nil {
				fence.Retire()
				log.Info("handed over after a lease break; the other databases keep serving", "db", name)
			}
			arrive(i)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err == nil && ctx.Err() == nil && !serverDied.Load() && !base.ExitAfterHandover {
		// Every database was handed over after a lease break: wait for the stop.
		<-ctx.Done()
	}
	stopServer()
	err := errors.Join(errs...)
	if err == nil && serverDied.Load() {
		err = fmt.Errorf("server exited: %v", serveErr)
	}
	if err == nil && ctx.Err() == nil {
		log.Info("exit: every database was handed over after a lease break; other replicas own them")
	}
	return err
}

// replicaHealth is /health and /ready for several databases: the replica is
// healthy and ready while every database it has not handed over is serving,
// and at least one is. A database handed over after a lease break does not
// count against it (another replica serves that one); one that is draining,
// lost its lease or failed does.
type replicaHealth struct {
	owner  string
	names  []string
	mu     sync.Mutex
	states map[string][2]string // name: state, reason
}

func (h *replicaHealth) set(name, state, why string) {
	h.mu.Lock()
	h.states[name] = [2]string{state, why}
	h.mu.Unlock()
}

func (h *replicaHealth) check() (ok bool, dbs map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dbs = map[string]any{}
	serving, bad := 0, 0
	for _, n := range h.names {
		st, ok := h.states[n]
		if !ok {
			st = [2]string{"starting", ""}
		}
		e := map[string]any{"state": st[0]}
		if st[1] != "" {
			e["reason"] = st[1]
		}
		dbs[n] = e
		switch st[0] {
		case "serving":
			serving++
		case "handed-over":
		default:
			bad++
		}
	}
	return serving > 0 && bad == 0, dbs
}

func (h *replicaHealth) serveHealth(w http.ResponseWriter, r *http.Request) {
	ok, dbs := h.check()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": ok, "owner": h.owner, "databases": dbs})
}

func (h *replicaHealth) serveReady(w http.ResponseWriter, r *http.Request) {
	if ok, _ := h.check(); !ok {
		http.Error(w, "not serving every database", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}
