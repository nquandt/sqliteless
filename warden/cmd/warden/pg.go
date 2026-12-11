//go:build pg

// The Postgres research track (docs/research), kept out of the published image:
// build with -tags pg to get pg-init, pg-run and pg-wrap.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/nquandt/sqliteless/warden/pgtrack"
)

func init() {
	for _, name := range []string{"pg-init", "pg-run", "pg-wrap"} {
		extra[name] = runPG
	}
}

func runPG(ctx context.Context, conn, owner string, log *slog.Logger) error {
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
	switch os.Args[1] {
	case "pg-wrap":
		if len(os.Args) < 3 {
			return errors.New("usage: warden pg-wrap <postgres command...>")
		}
		return pgtrack.Wrap(c, dur("WARDEN_STOP_WAIT", 50*time.Second), os.Args[2:])
	case "pg-init":
		return pgtrack.Init(ctx, c)
	default:
		return pgtrack.Run(ctx, c)
	}
}
