//go:build quicsql

// quicSQL built into warden, so the published image ships one Go binary (one
// runtime, one SQLite library) instead of two. Build it with build.sh, not a
// bare `go build -tags quicsql`: quicSQL's driver (gosqlite.org, a fork of
// modernc.org/sqlite) and modernc.org/sqlite (used by Litestream) both register
// the database/sql name "sqlite" at init, and build.sh drops modernc's
// registration so gosqlite.org serves that name for both.
package main

import (
	"quicsql.net/cli"
	_ "quicsql.net/extensions" // the extension bundle the stock quicsql binary ships

	"github.com/nquandt/sqliteless/warden/serve"
)

// quicsqlVersion is the upstream quicSQL release that the copy in ../quicsql
// is based on, marked as carrying sqliteless's divergences
// (quicsql/SQLITELESS.md).
const quicsqlVersion = "v0.6.0+sqliteless"

func init() {
	serve.BuiltinQuicSQL = true
	quicsqlMain = func() { cli.Main(cli.Options{Program: "quicsql", Version: quicsqlVersion}) }
}
