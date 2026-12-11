# Image size and cold starts

The published image (`ghcr.io/nquandt/sqliteless`) is about 13 MB
compressed: a distroless static base (~0.7 MB) and one binary, warden, with
the explorer and quicSQL built in. It was about 17.6 MB with quicSQL as a
second binary.

## What the size costs

The size matters on a cold start only while the replica pulls the image. At
17 MB that takes a fraction of a second, and a registry in the app's region
(the ACR that `deploy.sh` creates by default) pulls fastest. Restoring the
database usually costs more, and that time grows with the database: 0.7 s at
10 MB, 1 s at 100 MB, 3.5 s at 1 GB on the harness. Scheduling the replica
also costs more than the pull. Halving the image would save something like
100–300 ms on a cold start, so we have not traded any safety for it.

## What is done

- **The Postgres research track is left out of the image.** `pg-init`,
  `pg-run` and `pg-wrap` (and pgx) build only with `-tags pg`. The harness
  builds with that tag; the image does not. This saves about 1 MB compressed.
- Binaries are stripped (`-ldflags="-s -w"`) and built with `-trimpath`.

## One binary for warden and quicSQL (published)

`warden/build.sh` builds quicSQL into warden (`warden quicsql --config ...`):
one Go runtime and one copy of the SQLite library. The image drops to about
12.9 MB compressed, from about 17.6 MB. No fork of quicSQL is needed. warden
calls quicSQL's own entry point (`quicsql.net/cli.Main`), and serve starts
`warden quicsql` as its child process, as it started `quicsql` before.

Building it takes one patch. quicSQL's driver (gosqlite.org, a fork of
modernc.org/sqlite) and modernc.org/sqlite (which Litestream uses) both
register the `database/sql` name `sqlite` at init, and two registrations of one
name panic. `build.sh` drops modernc's one registration line, in a symlinked
copy of the pinned module used through a temporary go.mod, so gosqlite.org
serves `sqlite` everywhere. The script stops if that line ever changes. The
unit tests run on both builds (`./build.sh test ./...`).

`image/Dockerfile` builds it with `./build.sh build -ldflags="-s -w" -o
/out/warden ./cmd/warden` and copies only `/out/warden`. The two-binary image
it replaced is `image/Dockerfile` at 7b988e7.

### Result: no failure is specific to the single binary

The A/B was rerun on a 4-CPU, 15 GB machine with 50+ GB of free disk
throughout (peak 21 GB used). Both images were built with the `:debug` base
(content size 18.3 MB two-binary, 13.6 MB single). `harness/tools/ab.sh`
alternates them on the 1 GB cold start, with fresh Azurite and volumes per
run, and checks every replica file with `ltxcheck` afterwards.

| 1 GB cold start | runs | restored all rows | failed | cause |
|---|---|---|---|---|
| two binaries, Azurite as shipped | 65 | 63 | 2 | Azurite corrupted an L0 file (see below); one of the two inferred, its logs lost to the old harness |
| one binary, Azurite as shipped | 65 | 60 | 5 | the same |
| two binaries, Azurite fixed | 20 | 20 | 0 | |
| one binary, Azurite fixed | 20 | 20 | 0 | |

2 of 65 against 5 of 65 is not a real difference (Fisher's exact test,
p = 0.44), and the trigger fires as often on both: with Azurite's access log
kept for every run, uploads were aborted in 9 of 10 and 10 of 10 runs
(137 and 121 aborted requests), and in all 40 runs with the fix (259 and 251).
Every failure with logs was replica B's restore stopping on a corrupt L0 file
in Blob, and each of the three captured was intact on replica A's disk.
With the emulator fixed, 40 of 40 runs restored everything and every replica
file verified.

| rollout, crash, chain (Azurite fixed) | runs | result |
|---|---|---|
| two binaries | 3 each | rollout: 0 acknowledged writes lost; crash: 6-7 lost (110-137 ms window); chain: 6000/6000 rows and B's row |
| one binary | 3 each | rollout: 0 lost; crash: 6-7 lost (110-138 ms window); chain: 6000/6000 rows and B's row |

Rollout takeover 1.1-1.3 s and crash recovery about 14 s (the 15 s lease) on
both. Crash loses the writes acknowledged after the last upload, by design.
`go vet ./...`, `go test ./...` and `./build.sh test ./...` pass.

### Corrupt replica files: an Azurite bug

Earlier notes put the corrupt files down to a full disk. They are not: they
come from Azurite, the local emulator, and happen on both images with plenty
of disk.

What the failing runs show. Replica B's restore stops with `decode page N:
invalid page header flags`, and `ltxcheck` fails one L0 file. For three such
files, the blob (saved with `ltxcheck`, `DUMP=dir`) was compared with replica
A's local copy of the same L0 file, which Litestream writes to a temp file,
fsyncs and renames, and which verifies. They have the same size and differ in
exactly the first 48 KiB (49,152 bytes) of one or two 1 MiB upload blocks.
Those 48 KiB are bytes of another L0 file, uploaded later, whose upload was
aborted: in Azurite's access log the aborted block PUTs have no status. In one
run, L0 `0x0d` (committed at 16:21:11) carried bytes 912-960 KiB of blocks 19
and 20 of L0 `0x13`, whose first upload was aborted at 16:21:16.

Why uploads are aborted. On SIGTERM warden closes the write gate and calls
Litestream's `Store.Close`, which cancels in-flight uploads (L0 files and
compactions), then syncs once more and uploads them again. Real Azure Blob
drops the uncommitted blocks of an aborted upload; nothing else changes.

The Azurite bug (3.38.0, `FSExtentStore.appendExtent`). Azurite appends the
blocks of all blobs into shared extent files. When a request is aborted, its
catch closes the extent's fd and then truncates the file with
`fs.truncate(path)`, which Node implements as `open(path, "r+")`, `ftruncate`,
`close`. The aborted request's write stream can still have 16 KiB writes queued
on the old fd number. The reopen gets that same number, so the queued writes
land at offset 0 of the extent, overwriting the first block stored there.
That block belongs to another, committed blob.

Proof without sqliteless. `warden/cmd/azabort` stores 8 blobs, then aborts 200
block uploads to another blob while other uploads keep Azurite's I/O busy.
Against Azurite 3.38.0 from npm (the same `FSExtentStore.js` as the image), 7
of 10 runs had corrupt blobs (11 of 80 in all), each damaged from byte 0, by
9-60 KiB where measured. With the abort path patched to let the stream finish on its fd before
closing it, 0 of 88 blobs in 11 runs were damaged.

The harness now applies that patch when it starts Azurite
(`harness/tools/azurite-fix.js`; `AZURITE_FIX=0` turns it off). It refuses to
start if the file has changed, so a new Azurite release means checking whether
the bug is still there.

### Harness hangs: explained

The "run hung" seen once on each machine was replica B dying in its restore
(the corrupt file above) while the harness waited on it. `sqlite_up` waited up
to 600 s for "init done" with no check that the container was still running,
and `ab.sh` kills a run after 300 s. The kill took the logs with it, and the
replica check then ran against the previous run's prefix. Fixed:

- `sqlite_up` stops waiting when the container exits, and saves its logs.
- `docker_logs_has` used `grep -q` under `set -o pipefail`. `grep -q` exits at
  the first match, `docker logs` then dies of SIGPIPE, and the check reports
  failure for a line that is there. It now reads all of its input.
- `ab.sh` keeps the logs of a run that times out, writes each run's full
  `ltxcheck` output, and with `CAPTURE=1` saves each corrupt file both from
  Blob and from replica A's volume. `KEEP_AZ=1` keeps Azurite's access log.

### Earlier notes, still true

The runs on the previous, unreliable machine (31 two-binary, 48 single-binary;
see this file's history) are superseded by the tables above.

**Seed failures** were Litestream's blocking TRUNCATE checkpoint, which runs
when the WAL passes `DefaultTruncatePageN` (121,359 pages, about 500 MB) and
holds writes for 3-5 s. Both builds hit it. Seeding has its own timeout
(`SEED_TIMEOUT`, default 60 s), and no seed failed in these 170 runs.

**For the product:** a single bulk write that grows the WAL past about 500 MB
stalls writes for a few seconds while Litestream truncates it. Ordinary app
traffic never gets near that. It may be worth a line in docs/setup.md, or a
smaller `TruncatePageN`, which gives shorter and more frequent stalls.

### Recommendation

Publish the single binary. Every failure seen came from the emulator, both
images hit it at similar rates, and with the emulator fixed both are clean.
Done: `image/Dockerfile` builds the single binary.

**Not tried, on purpose:** UPX or other executable packers. They shrink the
file but decompress it at every start, which costs more start time than the
smaller pull saves.
