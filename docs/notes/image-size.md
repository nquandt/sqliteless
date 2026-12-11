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

| | runs | seed failed | replica files failing `ltx` verify |
|---|---|---|---|
| two binaries (published) | 25 | 0 | 0 |
| one binary, disk nearly full | 11 | 1 | 2 |
| one binary, clean disk | 31 | 2 | 0 |

Every replica file was verified after each run: `ltx.NewDecoder(r).Verify()`
over each file `ReplicaClient.LTXFiles` lists, at every level. The two corrupt
files (one L1 compaction, one L0) both appeared while the sandbox disk was full,
and none appeared in 31 runs after it was cleared. The seed failures are most
likely the harness's 5 s per-request timeout expiring on a 24 MB insert, but
neither left logs to confirm it. Neither
reproduced in 21 further runs, and the logging added to catch them (the curl
exit code and replica logs on failure) has not caught one yet. Seed and
restore times match between the builds.

Before publishing it: run rollout, crash and chain on it again, and more 1 GB
runs with verification. Then switch the Dockerfile.

**Not tried, on purpose:** UPX or other executable packers. They shrink the
file but decompress it at every start, which costs more start time than the
smaller pull saves.
