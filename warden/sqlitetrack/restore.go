package sqlitetrack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
	"golang.org/x/sync/errgroup"
)

// fastRestore rebuilds the database from Litestream's restore plan by writing
// every plan file's pages straight into the output file, newest version of a
// page wins, with the files decoded in parallel.
//
// Litestream's own restore merges the plan into one LTX stream (compressing
// and checksumming every page) and then decodes that stream, on one core.
// Here each page is decompressed once and each file's checksum is still
// checked by its decoder; every page of the result must come from some file,
// and when the plan carries database checksums the result must match the last
// file's post-apply checksum.
//
// If keepLast is set and the plan ends with a single-TXID L0 file, a raw copy
// of that file is written there as it streams by (seeding needs it).
func fastRestore(ctx context.Context, rc litestream.ReplicaClient, path string, parallel int, log *slog.Logger, keepLast string) (ltx.TXID, error) {
	plan, err := litestream.CalcRestorePlan(ctx, rc, 0, time.Time{}, log)
	if err != nil {
		return 0, err
	}
	if len(plan) == 0 {
		return 0, litestream.ErrNoSnapshots
	}
	last := plan[len(plan)-1]

	// The last file's header gives the final size and page size; its trailer
	// gives the checksum the result must have.
	final, err := readLTXHeader(ctx, rc, last)
	if err != nil {
		return 0, err
	}
	pageSize, commit := final.PageSize, final.Commit

	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	defer func() { f.Close(); os.Remove(tmp) }()
	if err := f.Truncate(int64(commit) * int64(pageSize)); err != nil {
		return 0, err
	}

	// owner[pgno] is 1 + the plan index of the newest file that wrote the
	// page. A page is written under its stripe's lock only by a newer file.
	owner := make([]int32, commit+1)
	var stripes [1024]sync.Mutex
	var wantChecksum ltx.Checksum

	order := make([]int, len(plan)) // biggest first, for balance
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return plan[order[a]].Size > plan[order[b]].Size })

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for _, idx := range order {
		info, me := plan[idx], int32(idx+1)
		g.Go(func() error {
			r, err := rc.OpenLTXFile(gctx, info.Level, info.MinTXID, info.MaxTXID, 0, 0)
			if err != nil {
				return fmt.Errorf("open L%d %s-%s: %w", info.Level, info.MinTXID, info.MaxTXID, err)
			}
			defer r.Close()
			var src io.Reader = r
			if idx == len(plan)-1 && keepLast != "" && info.Level == 0 && info.MinTXID == info.MaxTXID {
				kf, err := os.Create(keepLast)
				if err != nil {
					return err
				}
				defer kf.Close()
				src = io.TeeReader(r, kf)
			}
			dec := ltx.NewDecoder(src)
			if err := dec.DecodeHeader(); err != nil {
				return err
			}
			if dec.Header().PageSize != pageSize {
				return fmt.Errorf("L%d %s-%s: page size %d, want %d", info.Level, info.MinTXID, info.MaxTXID, dec.Header().PageSize, pageSize)
			}
			buf := make([]byte, pageSize)
			for {
				var ph ltx.PageHeader
				if err := dec.DecodePage(&ph, buf); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					return fmt.Errorf("decode L%d %s-%s: %w", info.Level, info.MinTXID, info.MaxTXID, err)
				}
				if ph.Pgno > commit {
					continue // the database shrank later
				}
				mu := &stripes[ph.Pgno%uint32(len(stripes))]
				mu.Lock()
				if owner[ph.Pgno] < me {
					owner[ph.Pgno] = me
					if _, err := f.WriteAt(buf, int64(ph.Pgno-1)*int64(pageSize)); err != nil {
						mu.Unlock()
						return err
					}
				}
				mu.Unlock()
			}
			if err := dec.Close(); err != nil { // verifies the file checksum
				return fmt.Errorf("verify L%d %s-%s: %w", info.Level, info.MinTXID, info.MaxTXID, err)
			}
			if idx == len(plan)-1 {
				wantChecksum = dec.Trailer().PostApplyChecksum
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	lockPgno := ltx.LockPgno(pageSize) // SQLite never writes it
	for pgno := uint32(1); pgno <= commit; pgno++ {
		if owner[pgno] == 0 && pgno != lockPgno {
			return 0, fmt.Errorf("page %d is in no plan file", pgno)
		}
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}

	// Litestream 0.5 writes LTX files without database checksums (the
	// no-checksum flag; each file still has its own checksum, which the
	// decoders verified). When the plan does carry one, check it.
	if !final.NoChecksum() && wantChecksum != 0 {
		checksums := make([]ltx.Checksum, commit)
		if _, err := ltx.ChecksumPages(tmp, pageSize, commit, uint32(parallel), checksums); err != nil {
			return 0, fmt.Errorf("checksum restored file: %w", err)
		}
		var got ltx.Checksum
		for _, c := range checksums {
			got ^= c
		}
		got |= ltx.ChecksumFlag
		if got != wantChecksum {
			return 0, fmt.Errorf("restored file checksum %s, want %s (TXID %s)", got, wantChecksum, last.MaxTXID)
		}
	}

	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	return last.MaxTXID, nil
}

func readLTXHeader(ctx context.Context, rc litestream.ReplicaClient, info *ltx.FileInfo) (ltx.Header, error) {
	r, err := rc.OpenLTXFile(ctx, info.Level, info.MinTXID, info.MaxTXID, 0, ltx.HeaderSize)
	if err != nil {
		return ltx.Header{}, err
	}
	defer r.Close()
	b := make([]byte, ltx.HeaderSize)
	if _, err := io.ReadFull(r, b); err != nil {
		return ltx.Header{}, err
	}
	var h ltx.Header
	if err := h.UnmarshalBinary(b); err != nil {
		return ltx.Header{}, err
	}
	return h, nil
}

// FastRestore is fastRestore, exported for tools that compare restores.
func FastRestore(ctx context.Context, rc litestream.ReplicaClient, path string, parallel int, log *slog.Logger) (ltx.TXID, error) {
	return fastRestore(ctx, rc, path, parallel, log, "")
}
