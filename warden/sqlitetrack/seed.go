package sqlitetrack

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/benbjohnson/litestream"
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
	r, err := rc.OpenLTXFile(ctx, 0, txid, txid, 0, 0)
	if err != nil {
		return fmt.Errorf("open replica L0 %s: %w", txid, err)
	}
	defer r.Close()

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

	// Re-encode the replica's L0 file with our WAL position.
	dec := ltx.NewDecoder(r)
	if err := dec.DecodeHeader(); err != nil {
		return fmt.Errorf("decode L0 header: %w", err)
	}
	hdr := dec.Header()
	if hdr.MinTXID != txid || hdr.MaxTXID != txid {
		return fmt.Errorf("replica L0 covers %s-%s, want %s", hdr.MinTXID, hdr.MaxTXID, txid)
	}
	if hdr.PageSize != pageSize || int64(hdr.Commit)*int64(pageSize) != fi.Size() {
		return fmt.Errorf("replica L0 (page size %d, %d pages) does not match the restored file (page size %d, %d bytes)",
			hdr.PageSize, hdr.Commit, pageSize, fi.Size())
	}
	hdr.WALOffset = litestream.WALHeaderSize
	hdr.WALSize = frameSize
	hdr.WALSalt1, hdr.WALSalt2 = salt1, salt2

	ldb := litestream.NewDB(c.DBPath)
	dst := ldb.LTXPath(0, txid, txid)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(tmp)
		}
	}()
	enc, err := ltx.NewEncoder(out)
	if err != nil {
		return err
	}
	if err := enc.EncodeHeader(hdr); err != nil {
		return fmt.Errorf("encode L0 header: %w", err)
	}
	buf := make([]byte, pageSize)
	for {
		var ph ltx.PageHeader
		if err := dec.DecodePage(&ph, buf); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("decode L0 page: %w", err)
		}
		if err := enc.EncodePage(ltx.PageHeader{Pgno: ph.Pgno}, buf); err != nil {
			return fmt.Errorf("encode L0 page: %w", err)
		}
	}
	if err := dec.Close(); err != nil {
		return fmt.Errorf("verify replica L0: %w", err)
	}
	enc.SetPostApplyChecksum(dec.Trailer().PostApplyChecksum)
	if err := enc.Close(); err != nil {
		return fmt.Errorf("close L0: %w", err)
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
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
	return os.Rename(tmp, dst)
}
