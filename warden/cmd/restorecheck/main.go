// restorecheck restores a Litestream replica on Azure Blob twice, with
// Litestream's restore and with warden's parallel restore, and compares them.
package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/abs"
	"github.com/nquandt/sqliteless/warden/sqlitetrack"
)

func main() {
	ctx := context.Background()
	rc := abs.NewReplicaClient()
	rc.AccountName = os.Getenv("AZURE_STORAGE_ACCOUNT")
	rc.AccountKey = os.Getenv("AZURE_STORAGE_KEY")
	rc.Endpoint = os.Getenv("AZURE_BLOB_ENDPOINT")
	rc.Bucket = "sqliteless"
	rc.Path = os.Args[1]
	must(rc.Init(ctx))

	t0 := time.Now()
	db := litestream.NewDB("/tmp/a.db")
	db.Replica = litestream.NewReplicaWithClient(db, rc)
	opt := litestream.NewRestoreOptions()
	opt.OutputPath = "/tmp/a.db"
	opt.Parallelism = 8
	ta, err := db.Replica.RestoreWithTXID(ctx, opt)
	must(err)
	fmt.Printf("litestream restore: txid %s in %.2fs\n", ta, time.Since(t0).Seconds())

	t0 = time.Now()
	tb, err := sqlitetrack.FastRestore(ctx, rc, "/tmp/b.db", 8, slog.Default())
	must(err)
	fmt.Printf("parallel restore:   txid %s in %.2fs\n", tb, time.Since(t0).Seconds())
	fmt.Printf("same bytes: %v\n", sum("/tmp/a.db") == sum("/tmp/b.db"))
}

func sum(p string) [32]byte {
	f, err := os.Open(p)
	must(err)
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	must(err)
	var s [32]byte
	copy(s[:], h.Sum(nil))
	return s
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
