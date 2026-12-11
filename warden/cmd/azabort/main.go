// azabort reproduces an Azurite bug that corrupts committed blobs, with no
// sqliteless code involved. See docs/notes/image-size.md.
//
// Azurite stores every block in shared extent files. When a client aborts a
// block upload mid-body, FSExtentStore.appendExtent's catch closes the extent's
// fd and truncates the file with fs.truncate(path), which reopens it "r+". The
// aborted request's write stream can still have writes queued on the old fd
// number; the reopen gets that same number, and the queued writes land at
// offset 0 of the extent: the first block stored there, which belongs to some
// other, committed blob. Litestream aborts an upload whenever a replica hands
// over mid-upload (Store.Close cancels it, then the final sync uploads again),
// so the harness hits this. Real Azure Blob does not share storage this way.
//
// Run against a fresh Azurite (blob endpoint over http):
//
//	azurite-blob --blobPort 10099 --location <empty dir> --loose --disableTelemetry &
//	go run ./cmd/azabort http://127.0.0.1:10099
//
// It stores 8 "victim" blobs, then aborts 200 block uploads to another blob
// under load, and reports which victims changed (typically the first 9-60 KiB).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

type abortBody struct {
	n, sent, total int
	cancel         func()
}

func (r *abortBody) Read(p []byte) (int, error) {
	if r.sent >= r.n {
		r.cancel()
		time.Sleep(20 * time.Millisecond)
		return 0, context.Canceled
	}
	if rem := r.n - r.sent; len(p) > rem {
		p = p[:rem]
	}
	rand.Read(p)
	r.sent += len(p)
	return len(p), nil
}
func (r *abortBody) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return int64(r.total), nil
	}
	r.sent = int(off)
	return off, nil
}
func (r *abortBody) Close() error { return nil }

func bid(s string, i int) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s%028d", s, i)))
}

func main() {
	ctx := context.Background()
	cs := "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==;BlobEndpoint=" + os.Args[1] + "/devstoreaccount1;"
	c, err := azblob.NewClientFromConnectionString(cs, nil)
	if err != nil {
		panic(err)
	}
	cc := c.ServiceClient().NewContainerClient("repro")
	_, _ = cc.Create(ctx, nil)

	// Victims, stored concurrently so they land at offset 0 of several extents.
	const nv = 8
	victims := make([][]byte, nv)
	var wg sync.WaitGroup
	for v := range nv {
		victims[v] = make([]byte, 1<<20)
		rand.Read(victims[v])
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.UploadBuffer(ctx, "repro", fmt.Sprintf("victim%d", v), victims[v], nil); err != nil {
				panic(err)
			}
		}()
	}
	wg.Wait()

	// Background load: steady successful block uploads (each ends in fdatasync).
	stop := make(chan struct{})
	var bg sync.WaitGroup
	for g := range 4 {
		bg.Add(1)
		go func() {
			defer bg.Done()
			b := cc.NewBlockBlobClient(fmt.Sprintf("load%d", g))
			buf := make([]byte, 4<<20)
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				rand.Read(buf)
				_, _ = b.StageBlock(ctx, bid("L", i), readSeekNopCloser{bytes.NewReader(buf)}, nil)
			}
		}()
	}
	// Batches of 5 parallel block uploads, all cancelled mid-body.
	ab := cc.NewBlockBlobClient("aborted")
	for round := range 40 {
		actx, cancel := context.WithCancel(ctx)
		var w sync.WaitGroup
		for k := range 5 {
			w.Add(1)
			go func() {
				defer w.Done()
				body := &abortBody{n: 900<<10 + k*16<<10, total: 1 << 20, cancel: func() {}}
				if k == 4 {
					body.cancel = cancel
				}
				_, _ = ab.StageBlock(actx, bid("A", round*5+k), body, nil)
			}()
		}
		time.Sleep(30 * time.Millisecond)
		cancel()
		w.Wait()
	}
	close(stop)
	bg.Wait()

	bad := 0
	for v := range nv {
		resp, err := c.DownloadStream(ctx, "repro", fmt.Sprintf("victim%d", v), nil)
		if err != nil {
			panic(err)
		}
		got, _ := io.ReadAll(resp.Body)
		if !bytes.Equal(got, victims[v]) {
			first, last := -1, -1
			for i := range victims[v] {
				if i >= len(got) || got[i] != victims[v][i] {
					if first < 0 {
						first = i
					}
					last = i
				}
			}
			fmt.Printf("victim%d CORRUPT: bytes %d..%d differ\n", v, first, last)
			bad++
		}
	}
	fmt.Printf("RESULT %d/%d victims corrupt\n", bad, nv)
}

type readSeekNopCloser struct{ *bytes.Reader }

func (readSeekNopCloser) Close() error { return nil }
