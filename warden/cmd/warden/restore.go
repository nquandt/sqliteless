package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nquandt/sqliteless/warden/sqlitetrack"
	"github.com/superfly/ltx"
)

// restoreCmd is `warden restore`: a point-in-time copy of the database at
// WARDEN_PREFIX, from the same storage settings as serve. It never takes the
// lease and never writes to that prefix, so it is safe next to the live
// replica.
func restoreCmd(ctx context.Context, c sqlitetrack.Config, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	out := fs.String("o", "", "write the copy to this new file (must not exist)")
	ts := fs.String("timestamp", "", "restore the last state committed before this time (RFC 3339, e.g. 2026-12-14T09:30:00Z)")
	tx := fs.String("txid", "", "restore up to this TXID (hex, as --list and warden's logs print it)")
	to := fs.String("to-prefix", "", "also replicate the copy to this new, empty blob prefix (same container), to start an instance from it")
	list := fs.Bool("list", false, "list what the history holds: the earliest and latest restorable state")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: warden restore -o <file> [--timestamp <time> | --txid <hex>] [--to-prefix <prefix>]\n       warden restore --list")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if *list {
		return sqlitetrack.ListRestorePoints(ctx, c, os.Stdout)
	}
	if *out == "" || fs.NArg() > 0 {
		fs.Usage()
		os.Exit(2)
	}
	r := sqlitetrack.RestoreRequest{Output: *out, ToPrefix: *to}
	if *ts != "" && *tx != "" {
		return fmt.Errorf("give --timestamp or --txid, not both")
	}
	if *ts != "" {
		t, err := time.Parse(time.RFC3339Nano, *ts)
		if err != nil {
			return fmt.Errorf("--timestamp: %w", err)
		}
		r.Timestamp = t
	}
	if *tx != "" {
		n, err := strconv.ParseUint(strings.TrimPrefix(*tx, "0x"), 16, 64)
		if err != nil || n == 0 {
			return fmt.Errorf("--txid %q: want a hex TXID such as 000000000000002a", *tx)
		}
		r.TXID = ltx.TXID(n)
	}
	txid, err := sqlitetrack.Restore(ctx, c, r)
	if err != nil {
		return err
	}
	c.Log.Info("restored", "file", *out, "txid", txid.String(), "to_prefix", *to)
	return nil
}
