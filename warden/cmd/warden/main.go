// Command warden keeps one database durable in Azure Blob Storage and makes
// sure only one replica writes it.
//
//	warden sqlite-init | sqlite-run
//	warden pg-init     | pg-run | pg-wrap <postgres command...>
//
// Configuration comes from environment variables (see envConfig).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nquandt/sqliteless/warden/pgtrack"
	"github.com/nquandt/sqliteless/warden/sqlitetrack"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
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

// Azurite's well-known development account, used when nothing is set.
const (
	devAccount = "devstoreaccount1"
	devKey     = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: warden sqlite-init|sqlite-run|pg-init|pg-run|pg-wrap")
		os.Exit(2)
	}
	owner := env("WARDEN_OWNER", hostname())
	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("owner", owner, "cmd", os.Args[1])

	account := env("AZURE_STORAGE_ACCOUNT", devAccount)
	key := env("AZURE_STORAGE_KEY", devKey)
	endpoint := env("AZURE_BLOB_ENDPOINT", "https://"+account+".blob.azurite:10000")
	conn := env("AZURE_STORAGE_CONNECTION_STRING",
		fmt.Sprintf("DefaultEndpointsProtocol=%s;AccountName=%s;AccountKey=%s;BlobEndpoint=%s;",
			strings.SplitN(endpoint, ":", 2)[0], account, key, endpoint))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	var err error
	switch os.Args[1] {
	case "sqlite-gate":
		err = sqlitetrack.HoldGate(os.Args[2])
	case "sqlite-init", "sqlite-run":
		c := sqlitetrack.Config{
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
		}
		if os.Args[1] == "sqlite-init" {
			err = sqlitetrack.Init(ctx, c)
		} else {
			err = sqlitetrack.Run(ctx, c)
		}
	case "pg-init", "pg-run", "pg-wrap":
		c := pgtrack.Config{
			PGData:      env("PGDATA", "/var/lib/postgresql/data"),
			PGConn:      env("WARDEN_PG", "postgres://postgres:postgres@127.0.0.1:5432/postgres?sslmode=disable"),
			ConnString:  conn,
			Container:   env("WARDEN_CONTAINER", "sqliteless"),
			Prefix:      env("WARDEN_PREFIX", "pg/default/app"),
			Owner:       owner,
			LeaseTTL:    dur("WARDEN_LEASE_TTL", 15*time.Second),
			LeaseRenew:  dur("WARDEN_LEASE_RENEW", 2*time.Second),
			BackupEvery: dur("WARDEN_BACKUP_EVERY", 10*time.Minute),
			HealthAddr:  env("WARDEN_HEALTH_ADDR", ":7790"),
			Log:         log,
		}
		if os.Args[1] == "pg-wrap" {
			if len(os.Args) < 3 {
				err = errors.New("usage: warden pg-wrap <postgres command...>")
			} else {
				err = pgtrack.Wrap(c, dur("WARDEN_STOP_WAIT", 50*time.Second), os.Args[2:])
			}
		} else if os.Args[1] == "pg-init" {
			err = pgtrack.Init(ctx, c)
		} else {
			err = pgtrack.Run(ctx, c)
		}
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}
