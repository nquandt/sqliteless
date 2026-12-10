package sqlitetrack

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/benbjohnson/litestream"
	"github.com/pierrec/lz4/v4"
	"github.com/superfly/ltx"
)

// seedLitestream gives Litestream the local state it would have had if it had
// been running on this file all along, so its first sync continues at the
// restored TXID instead of writing (and uploading) a full snapshot.
//
// Litestream continues incrementally only when its latest local L0 file names
// a WAL position that matches the live WAL: same salts, and an offset it can
// trust. After a restore there is no WAL, so we write one: a header with fixed
// salts and a single commit frame that is an exact copy of page 1. The frame
// changes nothing. The local L0 file is the replica's own L0 file for the
// restored TXID, re-encoded with only its WAL fields changed to "ends after
// that one frame". Litestream accepts a position one frame past the header
// without comparing pages, and SQLite keeps the salts of a non-empty WAL whose
// checkpoint sequence is not zero, appending after our frame.
//
// It must run with nothing else holding the database open.
func seedLitestream(ctx context.Context, c Config, rc litestream.ReplicaClient, txid ltx.TXID) (err error) {
	ldb := litestream.NewDB(c.DBPath)
	dst := ldb.LTXPath(0, txid, txid)
	raw := seedRawPath(c)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	defer os.Remove(raw)
	if _, err := os.Stat(raw); err != nil {
		// The restore did not keep it: fetch it.
		if err := downloadLTX(ctx, rc, txid, raw); err != nil {
			return err
		}
	}

	dbf, err := os.Open(c.DBPath)
	if err != nil {
		return err
	}
	defer dbf.Close()
	var dbHdr [100]byte
	if _, err := io.ReadFull(dbf, dbHdr[:]); err != nil {
		return fmt.Errorf("read db header: %w", err)
	}
	pageSize := uint32(binary.BigEndian.Uint16(dbHdr[16:]))
	if pageSize == 1 {
		pageSize = 65536
	}
	fi, err := dbf.Stat()
	if err != nil {
		return err
	}
	page1 := make([]byte, pageSize)
	if _, err := dbf.ReadAt(page1, 0); err != nil {
		return fmt.Errorf("read page 1: %w", err)
	}

	const salt1, salt2, ckptSeq = 0x5157_4c31, 0x7761_7264, 1
	frameSize := int64(pageSize) + litestream.WALFrameHeaderSize

	// Rewrite the L0 file's header with our WAL position, in place, and
	// recompute its file checksum. Pages and page index are untouched (the
	// header has a fixed size, so every offset stays valid).
	hdr, err := patchL0(raw, txid, pageSize, fi.Size(), func(h *ltx.Header) {
		h.WALOffset = litestream.WALHeaderSize
		h.WALSize = frameSize
		h.WALSalt1, h.WALSalt2 = salt1, salt2
	})
	if err != nil {
		return err
	}

	// The WAL: header plus one commit frame holding page 1 as it is.
	bo := binary.LittleEndian // checksum byte order for magic 0x377f0682
	wal := make([]byte, litestream.WALHeaderSize+frameSize)
	h := wal[:litestream.WALHeaderSize]
	binary.BigEndian.PutUint32(h[0:], 0x377f0682)
	binary.BigEndian.PutUint32(h[4:], 3007000)
	binary.BigEndian.PutUint32(h[8:], pageSize)
	binary.BigEndian.PutUint32(h[12:], ckptSeq)
	binary.BigEndian.PutUint32(h[16:], salt1)
	binary.BigEndian.PutUint32(h[20:], salt2)
	s0, s1 := litestream.WALChecksum(bo, 0, 0, h[:24])
	binary.BigEndian.PutUint32(h[24:], s0)
	binary.BigEndian.PutUint32(h[28:], s1)
	fh := wal[litestream.WALHeaderSize : litestream.WALHeaderSize+litestream.WALFrameHeaderSize]
	binary.BigEndian.PutUint32(fh[0:], 1)          // page number
	binary.BigEndian.PutUint32(fh[4:], hdr.Commit) // commit frame: db size in pages
	copy(fh[8:16], h[16:24])                       // salts
	s0, s1 = litestream.WALChecksum(bo, s0, s1, fh[:8])
	s0, s1 = litestream.WALChecksum(bo, s0, s1, page1)
	binary.BigEndian.PutUint32(fh[16:], s0)
	binary.BigEndian.PutUint32(fh[20:], s1)
	copy(wal[litestream.WALHeaderSize+litestream.WALFrameHeaderSize:], page1)

	_ = os.Remove(c.DBPath + "-shm")
	if err := os.WriteFile(c.DBPath+"-wal", wal, 0o644); err != nil {
		return err
	}
	return os.Rename(raw, dst)
}

// seedRawPath is where the restore keeps a copy of the newest L0 file. It is
// in Litestream's L0 directory, so the seeded file is a rename away.
func seedRawPath(c Config) string {
	return filepath.Join(litestream.NewDB(c.DBPath).LTXLevelDir(0), "seed.ltx.raw")
}

func downloadLTX(ctx context.Context, rc litestream.ReplicaClient, txid ltx.TXID, path string) error {
	r, err := rc.OpenLTXFile(ctx, 0, txid, txid, 0, 0)
	if err != nil {
		return fmt.Errorf("open replica L0 %s: %w", txid, err)
	}
	defer r.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return fmt.Errorf("download replica L0 %s: %w", txid, err)
	}
	return f.Close()
}

// patchL0 edits the header of the LTX file at path and rewrites its file
// checksum (CRC64-ISO of everything before the checksum itself).
func patchL0(path string, txid ltx.TXID, pageSize uint32, dbSize int64, edit func(*ltx.Header)) (ltx.Header, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return ltx.Header{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ltx.Header{}, err
	}
	if fi.Size() < ltx.HeaderSize+ltx.TrailerSize {
		return ltx.Header{}, fmt.Errorf("L0 %s: short file (%d bytes)", txid, fi.Size())
	}
	b := make([]byte, ltx.HeaderSize)
	if _, err := f.ReadAt(b, 0); err != nil {
		return ltx.Header{}, err
	}
	var hdr ltx.Header
	if err := hdr.UnmarshalBinary(b); err != nil {
		return ltx.Header{}, fmt.Errorf("L0 %s header: %w", txid, err)
	}
	if hdr.MinTXID != txid || hdr.MaxTXID != txid {
		return ltx.Header{}, fmt.Errorf("replica L0 covers %s-%s, want %s", hdr.MinTXID, hdr.MaxTXID, txid)
	}
	if hdr.PageSize != pageSize || int64(hdr.Commit)*int64(pageSize) != dbSize {
		return ltx.Header{}, fmt.Errorf("replica L0 (page size %d, %d pages) does not match the restored file (page size %d, %d bytes)",
			hdr.PageSize, hdr.Commit, pageSize, dbSize)
	}
	edit(&hdr)
	if err := hdr.Validate(); err != nil {
		return ltx.Header{}, fmt.Errorf("patched L0 header: %w", err)
	}
	if b, err = hdr.MarshalBinary(); err != nil {
		return ltx.Header{}, err
	}
	if _, err := f.WriteAt(b, 0); err != nil {
		return ltx.Header{}, err
	}
	sumv, err := ltxFileChecksum(f, fi.Size(), hdr.PageSize)
	if err != nil {
		return ltx.Header{}, fmt.Errorf("L0 %s checksum: %w", txid, err)
	}
	sum := make([]byte, ltx.ChecksumSize)
	binary.BigEndian.PutUint64(sum, uint64(sumv))
	if _, err := f.WriteAt(sum, fi.Size()-ltx.ChecksumSize); err != nil {
		return ltx.Header{}, err
	}
	return hdr, f.Sync()
}

// ltxFileChecksum computes an LTX file's checksum the way ltx.Decoder does:
// CRC64-ISO over the header, each page header and size, the *decompressed*
// page data, the page index and the trailer up to the checksum itself. Only
// the block page format (what Litestream 0.5 writes) is supported.
func ltxFileChecksum(f *os.File, size int64, pageSize uint32) (ltx.Checksum, error) {
	br := bufio.NewReaderSize(io.NewSectionReader(f, 0, size-ltx.ChecksumSize), 1<<20)
	h := ltx.NewHasher()
	hdr := make([]byte, ltx.HeaderSize)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return 0, err
	}
	h.Write(hdr)
	ph := make([]byte, ltx.PageHeaderSize)
	szb := make([]byte, 4)
	page := make([]byte, pageSize)
	var comp []byte
	for {
		if _, err := io.ReadFull(br, ph); err != nil {
			return 0, err
		}
		h.Write(ph)
		var p ltx.PageHeader
		if err := p.UnmarshalBinary(ph); err != nil {
			return 0, err
		}
		if p.IsZero() {
			break
		}
		if p.Flags&ltx.PageHeaderFlagSize == 0 {
			return 0, errors.New("old lz4-frame page format")
		}
		if _, err := io.ReadFull(br, szb); err != nil {
			return 0, err
		}
		h.Write(szb)
		n := binary.BigEndian.Uint32(szb)
		if cap(comp) < int(n) {
			comp = make([]byte, n)
		}
		comp = comp[:n]
		if _, err := io.ReadFull(br, comp); err != nil {
			return 0, err
		}
		if _, err := lz4.UncompressBlock(comp, page); err != nil {
			return 0, err
		}
		h.Write(page)
	}
	if _, err := io.Copy(h, br); err != nil { // page index + post-apply checksum
		return 0, err
	}
	return ltx.ChecksumFlag | ltx.Checksum(h.Sum64()), nil
}
