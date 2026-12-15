# Test harness: SQLite track vs Postgres track

Runs both scale-to-zero designs locally, with Docker and Azurite standing in
for Container Apps and Azure Blob Storage, and measures what matters:
cold start, rollout handoff, crash loss.

## What a "replica" is here

A Container Apps replica is one or more containers that share a network
namespace and a replica-scoped volume. The harness does the same with plain
`docker run`, plus a `<name>-pod` container that only holds the network
namespace, so the namespace outlives the containers the way a Container Apps
pod's does.

The SQLite track runs the product's layout by default: one container,
`warden serve` with Blob configured, which restores, serves, replicates and
hands over in one process. `LAYOUT=sidecar` runs the older three-container
layout below, which the Postgres track always uses:

| Role | SQLite track (`sqliteless-sqlite`) | Postgres track (`sqliteless-pg`) |
| --- | --- | --- |
| init | `warden sqlite-init`: lease, Litestream restore, prime Litestream | `warden pg-init`: lease, `wal-g backup-fetch`, recovery config |
| main | quicSQL (Hrana + JSON over HTTP, port 7775) | `warden pg-wrap` running postgres 17, `archive_command = wal-g wal-push %p` |
| sidecar | `warden sqlite-run`: lease, Litestream to Blob, write gate | `warden pg-run`: lease, base backups, read-only fence |

Both share `warden/lease`: an Azure blob lease per database. A new replica
**breaks** the lease to ask for a handoff; the old one fences writes, syncs,
records its position in `<prefix>/lease.handoff.json`, and releases.

A stop must not let the server accept a write after the handover position:

- SQLite: the gate is a child process holding `BEGIN IMMEDIATE`; it stays until
  no other process has the database open, so quicSQL cannot commit a queued
  write after the handoff position. In one container warden also stops
  quicSQL itself before letting the gate go.
- Postgres: `warden pg-wrap` is the main container's PID 1. On SIGTERM it waits
  for the sidecar's `.warden-released` marker (up to `WARDEN_STOP_WAIT`, 50 s)
  before it asks Postgres for a fast shutdown, so the fence, the WAL switch and
  the archive wait still have a server to talk to.

## Run it

Needs Docker, Go 1.26 (auto-downloaded toolchain), Node 22, `psql`, `curl`.

```bash
cd harness
./build.sh                 # product image (image/Dockerfile, :debug base) + pg research image
(cd driver && npm install)
./run.sh sqlite rollout    # or: crash | chain | coldstart <MB> | all
LAYOUT=sidecar ./run.sh sqlite rollout              # three-container layout
RES_MAIN="--cpus 0.25 --memory 512m" ./run.sh sqlite rollout   # replica size
Q_TIMEOUT=180 ./run.sh sqlite coldstart 1000        # slow seeding at small sizes
./run.sh pg rollout
./run.sh sqlite failfast   # writes during a stop: refused at once with 503
./run.sh sqlite keepalive  # as failfast, plus one keep-alive client: 503 until the exit, not resets
./run.sh sqlite errors     # SQLite errors reach @libsql/client (execute, batch)
./run.sh sqlite import     # warden import: a WAL-mode file into an empty prefix; refusals; --replace
```

Results append to `results/<track>.jsonl`; container logs go to `results/logs/`.

Azurite 3.38.0 corrupts committed blobs when a client aborts an upload, which
Litestream does on every handoff that catches one in flight. The harness
patches that when it starts Azurite (`tools/azurite-fix.js`, on unless
`AZURITE_FIX=0`); see docs/notes/image-size.md. `tools/ab.sh` compares two
builds of the product image (`CAPTURE=1` saves corrupt replica
files, `KEEP_AZ=1` keeps Azurite's access log for each run).

Azurite runs over HTTPS with Azure-style host names
(`devstoreaccount1.blob.azurite:10000`), because WAL-G only builds
`https://<account>.blob.<suffix>` URLs. `certs/` holds a throwaway dev cert;
containers trust it through `SSL_CERT_DIR`.

## Scenarios

- **rollout**: a writer inserts one row every ~20 ms against replica A. Replica B
  starts (its init breaks the lease), A hands over, B restores and serves,
  "ingress" moves to B, A gets SIGTERM. Every acknowledged id must be on B.
- **crash**: same writer, then A is SIGKILLed. B waits for the lease to expire
  (15 s), restores, serves. Lost acknowledged writes = the durability window.
- **chain**: A writes, stops; B restores and writes more, stops; C restores
  and must have everything (checks that a restored replica keeps replicating).
- **multidb** (sqlite): one replica serves two databases (`SQLITELESS_DATABASES=one,two`),
  each with its own token. Tokens do not cross (403), and one's tables are not
  in two. B starts with `two` only: A hands over `two` alone and keeps serving
  `one` (no failed request on `one`; `two` on A answers 503). C starts with
  both: A and B hand over and exit by themselves. Every acknowledged write of
  each database is on C. `restore --db` and `import --db` pick the database
  (import is refused: the lease is held).
- **pitr** (SQLite only): write A, note the time and the TXID, write B, then
  `warden restore` to each point: by time into a new prefix that a new
  replica starts from, by TXID into a file served on its own. Both copies must
  have A and not B; the live replica must still be the writer and have both.
- **failfast** (SQLite, single container): a write every 10 ms (not waiting
  for earlier answers) and an interactive transaction open on A, then A gets
  SIGTERM. Each write sent from 200 ms after the stop gets 503 within 1 s (a
  raw request shows `Retry-After`), the transaction commits, and B (restored)
  has every acknowledged write and the transaction's rows.
- **errors** (SQLite): `execute` and `batch` pass the SQLite message and code
  (`duplicate column name`, `already exists`, `SQLITE_CONSTRAINT_UNIQUE`) to
  `@libsql/client`. `executeMultiple` is only reported: quicSQL hides its
  errors as `internal error`.
- **coldstart MB**: seed MB of incompressible rows, stop A cleanly, time B's
  init (lease + restore) and time to first query.

The writer (`driver/writer.mjs`) uses `@libsql/client` against quicSQL's Hrana
endpoint, and `pg` against Postgres, so both tracks are tested through real
client libraries.
