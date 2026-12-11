# Image size and cold starts

The published image (`ghcr.io/nquandt/sqliteless`) is about 17–18 MB
compressed: a distroless static base (~0.7 MB), the warden binary (with the
explorer built in) and the quicSQL binary.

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

## One binary for warden and quicSQL (built, opt-in, not published yet)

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

To build that image, edit `image/Dockerfile`: replace the two `go build` lines
with `./build.sh build -ldflags="-s -w" -o /out/warden ./cmd/warden`, and copy
only `/out/warden`.

### Evidence so far (1 GB cold start on the harness)

| | runs | seed failed | run hung | replica files failing `ltx` verify |
|---|---|---|---|---|
| two binaries (published) | 31 | 0 | 1 | 0 |
| one binary, disk nearly full | 11 | 1 | 0 | 2 |
| one binary, clean disk | 37 | 2 | 0 | 0 |

Every replica file was verified after each run: `ltx.NewDecoder(r).Verify()`
over each file `ReplicaClient.LTXFiles` lists, at every level.

**Seed failures are explained, and both builds have the cause.** Litestream
runs a blocking TRUNCATE checkpoint when the WAL passes `DefaultTruncatePageN`
(121,359 pages, about 500 MB): `INFO forcing truncate checkpoint ...
wal_size=620060032`. Writes wait behind it for 3-5 s. Each seed request was
timed with no client timeout, 4 runs per build. Every request slower than
3 s started within 1-3 s of a forced checkpoint. The two-binary build had
requests of 3.6 s and 5.06 s. The single binary had none over 1.5 s in those
runs, because whether the WAL passes 500 MB during a seed is a matter of
timing. The harness gave each seed request 5 s (`Q_TIMEOUT`), so either
build could fail. Seeding now has its own timeout (`SEED_TIMEOUT`, default
60 s).

**Corrupt replica files appeared only while the sandbox disk was full.** Both
were seen under Azurite, the local emulator: one L1 compaction and one L0.
There were none in 37 runs on a clean disk.

**The test machine is not reliable.** During these runs the sandbox restarted
once, and the Docker daemon died more than once. A two-binary run hung until
the 300 s outer timeout killed it, with no output. Run the comparison on a
machine with headroom before reading anything into one or two failures.

**For the product:** a single bulk write that grows the WAL past about 500 MB
stalls writes for a few seconds while Litestream truncates it. Ordinary app
traffic never gets near that. It may be worth a line in docs/setup.md, or a
smaller `TruncatePageN`, which gives shorter and more frequent stalls.

Before publishing the single binary, on a reliable machine:
1. Alternate the two images over 20+ verified 1 GB cold starts each.
2. Run rollout, crash and chain on the single binary.
3. Require zero failures that the two-binary image does not also show.

Then switch the Dockerfile.

**Not tried, on purpose:** UPX or other executable packers. They shrink the
file but decompress it at every start, which costs more start time than the
smaller pull saves.
