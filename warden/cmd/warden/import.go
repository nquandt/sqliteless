package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/nquandt/sqliteless/warden/sqlitetrack"
)

// importCmd is `warden import`: a local SQLite file becomes the first state
// of the database at WARDEN_PREFIX. It refuses a database that is not empty
// (unless --replace) and runs only while no instance holds the lease.
func importCmd(ctx context.Context, c sqlitetrack.Config, args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	replace := fs.Bool("replace", false, "replace a database that is not empty; its history is kept under <prefix>-replaced-<time>")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: warden import [--replace] <file>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(2)
	}
	src := fs.Arg(0)
	res, err := sqlitetrack.Import(ctx, c, sqlitetrack.ImportRequest{Source: src, Replace: *replace})
	if err != nil {
		return err
	}
	for _, t := range res.Rows {
		c.Log.Info("table", "name", t.Table, "rows", t.Rows)
	}
	if res.MovedTo != "" {
		c.Log.Info("old history kept", "prefix", res.MovedTo, "tables", res.OldTables)
	}
	c.Log.Info("imported", "file", src, "prefix", c.Prefix, "txid", res.TXID.String(), "tables", len(res.Rows))
	return nil
}
