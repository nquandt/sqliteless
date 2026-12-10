# "Cloud SQLite": a standalone, scale-to-zero SQLite server

Research notes, 2026-12-10. Follows `04-blob-offload.md`.

Change of direction: the main shape is a **standalone Container App that owns
SQLite databases and serves SQL over the network**, so several replicas of a
business app can share one database. The sidecar from `03` stays possible as a
second way to deploy the same binary.

## Shape

```
business app replicas (any number, any language)
   │  libSQL client  (url = https://sql.<env>/acme/app , token)
   ▼
Container App "sqld-ish" (min 0, max 1 per shard)       ← the server we build
   ├─ one SQLite file per database (namespace = project/db)
   ├─ lease per database in Blob (same rules as 02)
   ├─ Litestream per database → abs://.../db/<project>/<name>/
   └─ local ephemeral disk = working copy
```

- The server is the only writer, so the write gate from `03` isn't needed:
  the server simply refuses writes to a database whose lease it doesn't hold.
- Litestream can run in-process again (the server is ours, in Go), which keeps
  "stop writes → final sync → release lease" in one place.
- The rollout handoff from `02` applies as written: the new replica is ready
  as soon as its HTTP server is up, queues requests per database until it holds
  that database's lease, and the old replica drains on SIGTERM.

## Protocol: Hrana over HTTP (libSQL's remote protocol)

| Option | Clients that exist | Scale to zero on ACA | Verdict |
| --- | --- | --- | --- |
| **Hrana 3 over HTTP** (`POST /v3/pipeline`, baton for streams) | `@libsql/client` (TS/JS), libSQL Go/Rust/Python clients, Drizzle, Kysely, Prisma adapter; other hosts (for example bunny.net) speak it too | yes, HTTP ingress + HTTP scale rule | **v1** |
| Hrana over WebSocket | same clients | yes (WebSocket rides HTTP ingress) | v2, for long interactive transactions |
| Postgres wire protocol in front of SQLite | every Postgres client | TCP ingress: **external TCP needs a custom VNet**; TCP scale rule exists, scale to zero unproven | no: clients and ORMs expect the Postgres dialect |
| Custom TCP / UDP / QUIC | none | UDP not supported by ACA ingress | no |

Hrana is the reason this feels like "cloud SQLite": the same libSQL client
takes a `file:` URL or an `https://` URL.

```ts
// local, in-process SQLite, no server at all
createClient({ url: "file:./data/app.db" })
// cloud
createClient({ url: "https://sql.example.com/acme/app", authToken })
```

So locally (and for agents) the app runs on a plain file with **no container
at all**, and in Azure it points at the server. Same SQL, same client.

### What the server implements (v1)

- `POST /v3/pipeline` (and `/v2/pipeline`): `execute`, `batch` (with
  conditions, used for transactions), `sequence`, `describe`, `store_sql`,
  `close_sql`, `get_autocommit`, `close`.
- Batons: a signed token that pins a stream (connection) across requests, so
  an interactive transaction can span several HTTP calls. Streams time out
  after a few seconds idle so one client can't hold the write lock.
- `GET /v3` / `GET /health`, and per-database routing by path or host.
- Auth: a JWT per request, scoped like the registry tokens: database prefix
  (`acme/*`) and `read` or `write`.

The spec is `docs/HRANA_3_SPEC.md` in the libSQL repo; to read in full before
building. sqld is the reference implementation to test clients against.

## Why not just run sqld?

sqld already serves Hrana, has namespaces and JWT auth. What it lacks here:

- Its backup ("bottomless") targets S3, not Azure Blob.
- Nothing like the lease + handoff for rollouts and scale from zero.
- Its own WAL handling; running Litestream over sqld's files is unverified.
- Release cadence has slowed as Turso moves to its Rust rewrite.

Worth a one-day spike: sqld + Litestream on its data dir, behind a lease
wrapper. If it works, we only build the wrapper. If not, we build our own
server (Go, `modernc.org/sqlite` or `mattn/go-sqlite3`, embedded Litestream).

## Scaling, honestly

- **One writer per database** stays true. A single Go process on SQLite
  handles thousands of reads and hundreds to thousands of writes per second,
  well past the target workload.
- **More databases than one replica can hold:** run several server apps
  (shards), each with `maxReplicas: 1`, and map database → shard in config.
  ACA ingress can't route a request to a chosen replica inside one app, so
  sharding is by app, not by replica.
- **Read scaling (later):** read-only replicas that follow Litestream from Blob
  (the Litestream VFS, or restore + poll), a few seconds behind.
- **Round trips:** same-region HTTP adds a few ms per call. Use `batch` for
  multi-statement work instead of an interactive transaction per statement.
- **Cold start:** the first request after idle waits for the container and the
  restore (seconds, up to tens of seconds for a few-GB database). Clients need
  a timeout that allows it.

## Network exposure

- Business apps in the same Container Apps environment call it over **internal
  ingress**: not reachable from the internet, no VNet needed, no extra cost.
- External HTTPS ingress, with JWT auth, for clients outside Azure (CI, local
  tools, agents working on a cloud database).

## Two deploy shapes, one binary

| Shape | When |
| --- | --- |
| Standalone server (this doc) | many app replicas, or several apps, share a database |
| Sidecar serving `localhost` (03) | one app owns its database and wants zero network hops |

Both use the same lease, restore and Litestream code. The sidecar shape just
listens on localhost, or hands the app the file directly with the write gate.

## Decisions

1. Spike sqld + Litestream first, or go straight to our own Hrana server?
2. v1 protocol: Hrana HTTP only, WebSocket later. OK?
3. Database routing: by path (`/acme/app`) or by host (`acme-app.sql...`)?
   Path is simpler with one ingress hostname.
