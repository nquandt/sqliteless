# Test harness: SQLite track vs Postgres track

Runs both scale-to-zero designs locally, with Docker and Azurite standing in
for Container Apps and Azure Blob Storage, and measures what matters:
cold start, rollout handoff, crash loss.

## What a "replica" is here

Container Apps runs a replica as an init container, a main container and a
sidecar that share a network namespace and a replica-scoped volume. The
harness does the same with plain `docker run`:

| Role | SQLite track (`sqliteless-sqlite`) | Postgres track (`sqliteless-pg`) |
| --- | --- | --- |
| init | `warden sqlite-init`: lease, Litestream restore, prime Litestream | `warden pg-init`: lease, `wal-g backup-fetch`, recovery config |
| main | quicSQL (Hrana + JSON over HTTP, port 7775) | postgres 17, `archive_command = wal-g wal-push %p` |
| sidecar | `warden sqlite-run`: lease, Litestream to Blob, write gate | `warden pg-run`: lease, base backups, read-only fence |

Both share `warden/lease`: an Azure blob lease per database. A new replica
**breaks** the lease to ask for a handoff; the old one fences writes, syncs,
records its position in `<prefix>/lease.handoff.json`, and releases.

## Run it

Needs Docker, Go 1.26 (auto-downloaded toolchain), Node 22, `psql`, `curl`.

```bash
cd harness
./build.sh                 # warden + quicSQL + WAL-G binaries, both images
(cd driver && npm install)
./run.sh sqlite rollout    # or: crash | coldstart <MB> | all
./run.sh pg rollout
```

Results append to `results/<track>.jsonl`; container logs go to `results/logs/`.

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
- **coldstart MB**: seed MB of incompressible rows, stop A cleanly, time B's
  init (lease + restore) and time to first query.

The writer (`driver/writer.mjs`) uses `@libsql/client` against quicSQL's Hrana
endpoint, and `pg` against Postgres, so both tracks are tested through real
client libraries.
