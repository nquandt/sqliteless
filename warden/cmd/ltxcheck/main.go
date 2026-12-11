// ltxcheck verifies every LTX file of a Litestream replica on Azure Blob
// (Azurite in the harness): it lists each level and runs ltx's Verify over
// each file. Build it:
//
//	cd warden && CGO_ENABLED=0 go build -o ../harness/bin/ltxcheck ./cmd/ltxcheck
//
// Run it on the harness network with the replica's prefix plus /ltx:
//
//	docker run --rm --network sqlh $(common_env x) -e BUCKET=sqliteless \
//	  -v $PWD/bin/ltxcheck:/ltxcheck:ro --entrypoint /ltxcheck sqliteless-sqlite db/<RUN>/app/ltx
//
// Any line not ending in verify=<nil> is a corrupt file.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/benbjohnson/litestream/abs"
	"github.com/superfly/ltx"
)

func main() {
	ctx := context.Background()
	rc := abs.NewReplicaClient()
	rc.AccountName = os.Getenv("AZURE_STORAGE_ACCOUNT")
	rc.AccountKey = os.Getenv("AZURE_STORAGE_KEY")
	rc.Endpoint = os.Getenv("AZURE_BLOB_ENDPOINT")
	rc.Bucket = os.Getenv("BUCKET")
	rc.Path = os.Args[1]
	if err := rc.Init(ctx); err != nil {
		panic(err)
	}
	for level := 0; level <= 9; level++ {
		it, err := rc.LTXFiles(ctx, level, 0, false)
		if err != nil {
			panic(err)
		}
		n := 0
		for it.Next() {
			n++
			fi := it.Item()
			r, err := rc.OpenLTXFile(ctx, level, fi.MinTXID, fi.MaxTXID, 0, 0)
			if err != nil {
				panic(err)
			}
			verr := ltx.NewDecoder(io.Reader(r)).Verify()
			r.Close()
			fmt.Printf("L%d %s-%s size=%d verify=%v\n", level, fi.MinTXID, fi.MaxTXID, fi.Size, verr)
		}
		fmt.Fprintf(os.Stderr, "L%d: %d files, err=%v\n", level, n, it.Err())
		it.Close()
	}
}
