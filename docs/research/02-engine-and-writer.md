# Engine choice, and solving the single writer through restarts and rollouts

Research notes, 2026-12-10. Follows `01-options.md`.

## Engine: what can run in a container and scale to zero

Anything that runs in a local container can be the engine. What matters for
scale to zero is how much state must come back from Blob before the first
query, and how cleanly the engine stops.

| Engine | Restore on cold start | Backup tool to Azure Blob | Fit |
| --- | --- | --- | --- |
| **SQLite + Litestream** | snapshot + recent LTX files; seconds for MB-sized DBs | Litestream (`abs://`), native | Best. One file, no server process, fast start. |
| libSQL server (sqld) | its own storage | "bottomless" is S3 only | Good wire protocol (Hrana), weak Azure story. Litestream on sqld's storage is unverified. |
| Turso (Rust rewrite) | — | — | Beta. Adds concurrent writes (MVCC), but no self-hosted server to rely on yet. Watch, don't build on it. |
| Postgres + WAL-G | base backup + WAL replay; tens of seconds and up | WAL-G supports Azure Blob | Works with the same lease pattern below. Bigger image, slower start, needs a clean shutdown checkpoint. |
| PGlite (Postgres in WASM) | load a data-dir dump | none; whole-dir snapshot | One connection, in-process. Postgres dialect with the SQLite hosting shape. Niche. |
| Neon (self-hosted) | — | — | Real serverless Postgres, but its pageserver and safekeepers are always on. Not scale to zero. |

**Choice: SQLite + Litestream.** Postgres stays possible later with the same
front and lease logic (swap Litestream for WAL-G), so nothing below locks it
out.

To get the Turso-like client side without the Turso server, the front can
speak **Hrana** (libSQL's HTTP protocol). Then `@libsql/client`, the Go, Rust
and Python libSQL clients, and Drizzle/Prisma adapters work against it.

## The two problems

1. **Two writers.** Container Apps can briefly run two replicas of a
   `maxReplicas: 1` app: during a rollout, a restart, or a node move. Two
   processes that both restore, write and replicate will fork the database in
   Blob.
2. **Rollouts.** In single-revision mode, Container Apps keeps the old replica
   running until the new one is healthy, and only then sends it SIGTERM. So the
   new replica is up, and taking traffic, before the old one has stopped
   writing.

## The fix: a lease per database, plus a SIGTERM handoff

One blob per database holds the writer lease: `db/<project>/<name>/lease`.

- Lease duration **15 s**, renewed every **5 s**.
- A process may write to a database **only while it holds that lease**, and
  stops all writes if a renewal fails or 10 s pass since the last good renewal
  (a margin before expiry, so a paused process can't write after it lost the
  lease).
- Lease state on Blob is strongly consistent, so two holders at once is not
  possible.

### Lifecycle of one database inside the front

```
cold start / first request for db
  → acquire lease (wait/retry if held)
  → litestream restore (snapshot + LTX up to latest TXID)
  → open SQLite, start replication, serve
  → renew lease every 5 s

SIGTERM, or idle timeout
  → stop accepting writes (queue or 503 Retry-After)
  → finish in-flight transactions
  → checkpoint, final Litestream sync, confirm the last TXID is in Blob
  → write the last TXID into the lease blob's metadata
  → release lease, exit

lease renewal fails
  → stop writes at once, close the DB, drop local state
```

### Rollout, step by step (single revision, maxReplicas 1)

1. New replica B starts. Its readiness probe passes as soon as the HTTP
   server is up. It does **not** need the lease to be ready.
2. Traffic moves to B. B tries to take the lease; A still holds it, so B holds
   requests in a short queue (for example 10 s) instead of failing them.
3. Container Apps sends SIGTERM to A, because B is healthy.
4. A drains, does its final sync, writes the last TXID, and releases the lease
   (about 1–2 s for a small DB).
5. B takes the lease, restores **up to at least that TXID**, and serves the
   queued requests.

Write pause during a deploy: about the drain + restore time, a few seconds.
No write is lost, because A finishes its sync before it lets go.

### Crashes and stuck replicas

- **A dies without SIGTERM:** the lease expires within 15 s. B then takes it
  and restores from Blob. Writes A acknowledged but had not synced are lost
  (the async window, about 1 s). Turning on "sync before ack" closes that
  window at about 20–50 ms per commit.
- **A hangs and keeps the lease:** B can **break** the lease (Azure lease
  break with a break period). A's next renewal fails, so A stops writing. B
  waits out the break period, then acquires.
- **A zombie A wakes after losing the lease:** it stops writes on the first
  failed renewal, and the 10 s margin means it stops before B can take over.
  For extra safety, Litestream uploads can be fenced: B writes a new
  generation, and restore only follows the generation named in the lease blob.

### Scale from zero

No handoff. The lease is free or expired, the first request acquires it and
restores. The cold start is container start + restore.

### Many databases in one front (design B)

The same lease per database. Several replicas can run, each holding the
leases of the databases it opened. A request for a database another replica
holds gets a short wait (or a `307` to the holder, if replicas get stable
addresses later). Idle databases release their lease and close after a
timeout, so a replica holds only the active ones.

## Container Apps settings this depends on

- Single revision mode, `minReplicas: 0`, `maxReplicas: 1` (design A) or a
  small number (design B).
- `terminationGracePeriodSeconds` set well above the drain + final sync time
  (for example 60 s; Container Apps allows up to 600).
- Readiness probe = HTTP server up. Not "lease held".
- HTTP scale rule with a short `cooldownPeriod`, so idle time costs little.

## Why embed Litestream instead of running it as a sidecar

Litestream is a Go package. If the front is Go, Litestream runs inside the
same process. Then one place controls the order: stop writes, sync, confirm
TXID, release lease. A sidecar would need its own signal handling and an IPC
to report "synced up to TXID n". This is the main argument for writing the
front in Go. (To verify: how stable Litestream v0.5's Go API is for embedding.)

## Local development

The same binary runs on a laptop against **Azurite** (the local Azure Storage
emulator), which supports blob leases. `docker compose up` gives you the
front + Azurite, with the same restore, lease and replication paths as in
Azure.

## Still open

1. Hrana from day one, or a small JSON API first?
2. Async replication by default with a per-request "sync" option, or sync
   always?
3. One front per project (design A) or one shared front (design B) for v1?
