# Sidecar model, and databases of a few GB

Research notes, 2026-12-10. Follows `02-engine-and-writer.md`.
This replaces the "embed Litestream in a Go front" idea from 02.

## Target

- Databases up to **a few GB**. Larger ones get partitioned, sharded, or moved to
  a real SQL server.
- The database layer runs as a **sidecar**, not in-process. The app is any
  container in any language, and it opens a plain SQLite file with whatever
  driver it likes (`bun:sqlite`, `better-sqlite3`, `database/sql`, `rusqlite`,
  EF Core, ...). The same pair runs locally with `docker compose` + Azurite.

## Shape of one replica

```
Container App replica (minReplicas 0, maxReplicas 1)
┌───────────────────────────────────────────────────────────┐
│ init: warden init   → lease (break if held), restore      │
│                                                           │
│ app  (any language)      sidecar: warden                  │
│   opens /data/app.db ◄──► holds lease, renews every 5 s   │
│   WAL mode               runs Litestream → abs://...      │
│                          holds the "gate" (see below)     │
│                                                           │
│ /data = replica-scoped ephemeral volume (shared, local)   │
└───────────────────────────────────────────────────────────┘
```

`warden` is the sidecar we build: a lease manager wrapped around Litestream
(Litestream as a library or as a child process; either way it's one container).

## The gate: fencing an app we don't control

In-process, the front could refuse writes itself. A sidecar can't call into the
app, so it needs another way to stop app writes when it doesn't hold the lease.

The app and the sidecar share a **local** volume (same kernel), so SQLite's own
file locks work between them. The sidecar uses SQLite's write lock as a gate:

- **Gate closed:** the sidecar holds an open write transaction
  (`BEGIN IMMEDIATE`). Every app write gets `SQLITE_BUSY` (after its
  `busy_timeout`). Reads still work in WAL mode.
- **Gate open:** the sidecar commits/rolls back that transaction and the app
  writes normally.

The sidecar opens the gate only while it holds the lease, and closes it (waiting
for the app's current transaction to finish) before it syncs for the last time
or lets the lease go.

Requirements on the app, all ordinary SQLite settings:

- `journal_mode=WAL` (the sidecar can set it on the file before the app starts).
- A `busy_timeout` of a few seconds, so a short gate close looks like a slow
  write and not an error.
- Don't open the file before it exists (the init step creates it; see below).

## Lifecycle

### Cold start (scale from zero)

1. **Init container** (`warden init`): acquire the lease, restore the database
   from Blob into `/data`, set WAL mode, write the lease ID to `/data`, exit.
   Lease duration here is 60 s so it can't lapse before the sidecar takes over.
2. App and sidecar start together. The sidecar renews the lease with the same
   lease ID (an Azure lease ID is a value we choose, so it can be handed over),
   starts Litestream, opens the gate.

### Rollout

Container Apps won't SIGTERM the old replica until the new one is healthy, and
the new replica can't be healthy until its init container finishes. So the new
replica must **ask** for the lease instead of waiting for it:

1. New replica's init **breaks** the lease (Azure lease break, break period
   ~15 s).
2. Old sidecar's next renewal fails. It closes the gate, runs a final
   Litestream sync, writes the last TXID into the lease blob's metadata, and
   releases the lease. Old app keeps serving **reads**; writes get
   `SQLITE_BUSY` / retry.
3. New init acquires the lease, restores up to at least that TXID, exits.
4. New app starts, becomes healthy, traffic moves, old replica gets SIGTERM.

Writes pause for the length of the handoff + restore; no write is lost.

### SIGTERM, idle scale-in, crash

- **SIGTERM** (all containers get it at once): close the gate, final sync,
  release lease.
- **Crash without SIGTERM:** the lease expires in 15 s. Writes acknowledged
  but not yet synced (~1 s window) are lost.
- **Renewal fails (lost lease, network):** close the gate at once. The app is
  now read-only until the replica restarts.

## A few GB: the cold start is the restore

With a sidecar, the database must be on local disk before the app opens it,
so every cold start downloads the whole database.

| DB size | Download at ~60 MB/s | at ~200 MB/s |
| --- | --- | --- |
| 100 MB | ~2 s | <1 s |
| 1 GB | ~17 s | ~5 s |
| 3 GB | ~50 s | ~15 s |

60 MB/s is an old per-blob figure; parallel ranged downloads (the Azure SDK does
this) go faster, but a 0.25–1 vCPU replica's network is the likely limit. To
measure.

Ways to shrink it, in order of payoff:

1. **Fresh snapshot.** Keep the restore to one snapshot + a few LTX files, not a
   long replay. Snapshot on a schedule and at shutdown when many LTX files have
   piled up.
2. **Compress the snapshot.** SQLite files usually compress 2–4×. Check what
   Litestream v0.5 does already.
3. **Parallel ranged download** of the snapshot.
4. **Reads before the restore finishes (later).** Litestream now has a
   **writable VFS** (experimental) that serves pages from Blob on demand, so a
   cold instance can answer before the full file is local. It's a SQLite
   loadable extension, though, so the app would load it in-process. That
   conflicts with the sidecar model, so it stays an opt-in for apps that can
   load an extension.
5. **Keep one replica warm** (`minReplicas: 1`) when a 30–60 s cold start is
   not OK. That's a fixed monthly cost, so it's an opt-in per app, not the
   default.

### Disk and memory on Container Apps (Consumption)

- Replica storage is a **replica-scoped ephemeral volume**, and its size
  **depends on the replica's vCPU**. From memory it runs from about 1 GiB at
  0.25 vCPU to about 8 GiB at 2+ vCPU. To verify on the storage-mounts page.
- Disk needed ≈ DB + WAL + restore temp space, so plan on **2× the DB size**.
  A 3 GB database probably needs the largest Consumption size, which also
  raises the cost of every wake (a 2 vCPU replica uses the free grant 8× faster
  than 0.25 vCPU). Shorten the scale-down cooldown to compensate.
- SQLite needs little RAM; size memory for the app plus page cache.

**Azure Files as extra disk: not for the database.** WAL mode needs the
`-shm` file to be memory-mapped by processes on the same host, and the gate
needs real locks between app and sidecar. SMB breaks the locks (`nobrl` just
turns them off, which would silently disable the gate), and every page read
becomes a network round trip. NFS needs a VNet and a premium share (fixed
cost). Azure Files could hold SQLite temp files (`SQLITE_TMPDIR`) or download
scratch space, but those don't save enough to be worth it. Better ways to free
disk: keep large binary values in Blob Storage with only a reference in SQLite,
`VACUUM` on a schedule, and split big tenants into their own database files.

If a few GB doesn't fit on the Consumption disk, the options are a dedicated
workload profile (fixed cost, so not scale to zero), the lazy-VFS route, or
partitioning the database.

## Same box locally, in the cloud, and for agents

The app's only database setting is a file path (`DATABASE_PATH=/data/app.db`).
It never knows about Blob, leases or Litestream. So the same app image runs
three ways:

| Mode | What runs | Use |
| --- | --- | --- |
| Plain local | app only, file on disk (or in-proc SQLite in tests) | everyday dev, tests, agents |
| Local cloud-like | app + `warden` + Azurite in `docker compose` | test restore, handoff, gate |
| Azure | app + `warden` (init + sidecar) in Container Apps | production |

For an agent, standing up the stack is "start the app container with an
empty volume": no database server, no migrations service, no credentials.
To work against real data, one command copies a database down:
`warden restore --from abs://.../acme/app --to ./data/app.db` (read-only SAS),
and the agent works on its own copy with nothing to tear down.

## What warden needs to do (v1)

- `warden init`: break or acquire the lease, restore, prepare the file
  (WAL mode), write the lease ID.
- `warden run`: renew the lease, run Litestream, own the gate, handle
  SIGTERM, record the last TXID on release.
- `warden snapshot` / retention: the scheduled snapshot + LTX cleanup
  (Litestream v0.5 retention, plus blob soft delete as the safety net).
- Health endpoint for the sidecar: "lease held, gate open, last sync age".

## To verify

- Container Apps replica storage size per vCPU (storage-mounts page).
- Azure lease **release** while the lease is in the *breaking* state (if not
  allowed, the new replica waits out the break period).
- Litestream v0.5: running alongside an app that holds its own connections
  (it is designed for this), checkpoint behaviour while the gate is closed, and
  snapshot compression.
- Real restore throughput from Blob on 0.5, 1 and 2 vCPU replicas.
- Litestream writable VFS: maturity and Azure (`abs://`) support.

(The Litestream, fly.io and Microsoft Learn pages were not reachable from the
research machine; the points above come from search results.)
