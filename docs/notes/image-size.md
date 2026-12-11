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

## What was done

- **The Postgres research track is left out of the image.** `pg-init`,
  `pg-run` and `pg-wrap` (and pgx) build only with `-tags pg`. The harness
  builds with that tag; the image does not. This saves about 1 MB compressed.
- Binaries are stripped (`-ldflags="-s -w"`) and built with `-trimpath`.

## What was tried and not shipped

**One binary for warden and quicSQL (`warden quicsql ...`).** This shares one
Go runtime and one copy of the SQLite library, and saves about 4.5 MB
compressed. It needs a patch to build: quicSQL's driver (gosqlite.org, a fork
of modernc.org/sqlite) and modernc.org/sqlite (which Litestream uses) both
register the `database/sql` name `sqlite` at init. The patch drops modernc's
registration through a temporary `replace` of the module.

It built and passed every unit test and harness scenario, but 2 of 11 1 GB
cold-start runs uploaded an LTX file that fails `ltx` verification ("invalid
page header flags"): once an L1 compaction, once an L0. The two-binary image
had 0 failures in 8 runs interleaved with those. The disk was close to full
during those runs. Afterwards, on a clean disk, the single binary passed 6 of
6. So disk pressure under the Azurite emulator may be the cause. Still, the
difference between the two images was never explained, and corrupt replica
files are the one failure this project cannot accept. The saving was worth
at most a few hundred milliseconds per cold start.

If this is tried again, first verify every replica file after each run, with
`ltx.NewDecoder(r).Verify()` over each file `ReplicaClient.LTXFiles` lists at
every level. Do that for many runs on both images with plenty of free disk, and
find the cause before shipping.

**Not tried, on purpose:** UPX or other executable packers. They shrink the
file but decompress it at every start, which costs more start time than the
smaller pull saves.
