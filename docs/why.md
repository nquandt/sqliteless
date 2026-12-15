# Why sqliteless is built this way

The goal: the cheapest way to have "a SQL database" on Azure for workloads
that are idle most of the time, and the same thing on a laptop. Each section
says what we chose, why, and what we gave up. The research and measurements
behind it are in [research/](research/).

## The idea: state in Blob, compute on demand

Same pattern as storing OCI images in Blob Storage: Blob is the cheapest
durable storage Azure has, and it costs nothing when nobody reads it. If the
database lives in Blob and a container only exists while requests arrive, an
idle database costs roughly its storage.

What that rules out:

- **Azure SQL Database "free" / serverless.** The free offer is a monthly
  allowance of vCore-seconds; the database still has to be running to use it,
  and it pauses or bills once the allowance is used. It is not a scale-to-zero
  database you can leave alone.
- **Managed Postgres/MySQL.** Always-on compute, billed by the hour.
- **SQLite on Azure Files.** SMB does not give SQLite the byte-range locking it
  needs (corruption risk); NFS needs a VNet and a premium share with a
  minimum size, which is a fixed monthly cost. See
  [research/01-options.md](research/01-options.md).

## Why SQLite

- A database is one file: restoring it is a download, not a server recovery.
- No server process to start before it can answer; cold start is restore
  time.
- Runs in-process for tests and agents (`file:` URLs), so "local" can be
  even simpler than the cloud setup.
- Mature replication to Blob already exists (Litestream).

We also built and measured a Postgres version (Postgres 17 + WAL-G, same
lease design, [research/06-postgres-track.md](research/06-postgres-track.md)).
It works and survives rollouts, but loses more on a crash (WAL is shipped per
segment: 40-220 rows in our test against 2-3 for SQLite), uses a bigger image
and more disk, and needs more care on shutdown. It stays in the repository as
research. Turso's rewrite of SQLite (concurrent writes) was beta when we
decided, and has no self-hosted server we could rely on.

## Why Container Apps (Consumption)

| Need | Container Apps Consumption |
| --- | --- |
| Scale to zero on HTTP, wake on request | yes, built in |
| Free monthly grant | 180,000 vCPU-s, 360,000 GiB-s, 2M requests |
| Any container (our Go binary + quicSQL) | yes |
| A grace period on stop | yes, up to 600 s; we use 60 s for the hand-over |
| Local disk for the database | ephemeral EmptyDir, scales with vCPU |
| Built-in TLS, ingress, auth (Easy Auth) | yes |

Functions Flex Consumption can't run our container and only mounts SMB.
Container Instances don't start on a request. App Service doesn't scale to
zero.

## Why one writer, enforced by a blob lease

SQLite allows one writer. In the cloud the danger is two replicas writing at
once: during a rollout (old and new revision overlap), after a crash, or if
something scales out. Two writers both uploading to the same Litestream
location corrupts the history.

So every database has a lease blob. Only the lease holder writes and
replicates. `maxReplicas` is 1, but the lease, not the setting, is what makes
two writers impossible:

- **Rollout:** the new replica breaks the lease as it starts. The old one
  sees that, stops taking writes, uploads what it has, records where it
  stopped (`lease.handoff.json`), and releases. The new one restores to
  exactly that point. Measured: 0 acknowledged writes lost.
- **Crash:** the lease expires after 15 s; the next replica restores from the
  last upload (about a second old).
- **A replica that lost the lease** (network blip, zombie) stops writing on
  its next renewal check (every 2 s).

## Why one container, and why the "gate"

If the database server just exits on SIGTERM, writes acknowledged in its last
moments may never reach Blob. So `warden serve` owns the shutdown:

- It holds a SQLite write transaction (the "gate", a small child process) to
  block writes while it fences, syncs and hands over. Because SQLite itself
  enforces it, this works without changing the server, and the server keeps
  answering reads meanwhile.
- It records the hand-over only if Blob has every committed transaction; if
  the final upload can't finish in time it keeps the lease until it expires
  and logs an error, rather than tell the next replica a wrong position.
- Then it stops quicSQL, and the gate is released only when no other process
  still has the database open, so nothing can commit after the hand-over point.
- `terminationGracePeriodSeconds: 60` and `WARDEN_DRAIN_WAIT: 45s` give it
  time.

The first version ran these steps as an init container (restore), the server,
and a sidecar (replication and hand-over). One container does the same work
with less overhead: the sidecar needed its own 0.25 vCPU, which doubled the
smallest replica's cost, and the processes share CPU better than fixed
slices (a big compaction on the sidecar's quarter vCPU once delayed the final
upload past its timeout). The sidecar layout is still there (`sqlite-init`,
`sqlite-run`) for running `warden` beside a different SQLite server.

## Why restore is custom

Litestream's own restore wrote the database twice (2x disk) and took 37 s at
1 GB on our harness. warden's restore reads the same Litestream files but
decodes them in parallel and writes each page once, then seeds Litestream's
local state so it continues from that point instead of taking a fresh
snapshot. Result: 3.5-4.7 s at 1 GB with 1x disk
([research/07-harness-results.md](research/07-harness-results.md)).

## Why quicSQL and Hrana over HTTP

- **Hrana** is libSQL's remote protocol. Clients already exist
  (`@libsql/client` for JS/TS, Go, Rust, Python; Drizzle, Kysely and Prisma
  adapters), so apps use a normal SQLite client and only the URL changes
  between `file:` locally, `http://localhost` with compose and `https://` in
  Azure.
- It runs over **HTTP**, which Container Apps ingress can scale to zero on.
  TCP protocols (Postgres wire) need a custom VNet for external TCP ingress,
  and no scale-to-zero story.
- **quicSQL** serves Hrana and a plain JSON API from one small Go binary, has
  token auth with read-only/read-write grants, and a consistent `/backup`
  endpoint. libSQL's own server (sqld) has its own storage layer whose backup
  ("bottomless") targets S3, not Azure.

Whether to keep quicSQL pinned, fork it, or build the server into `warden`:
[notes/quicsql-dependency.md](notes/quicsql-dependency.md). Since #18 the
repository carries quicSQL as a copy in `quicsql/`, with every divergence
from upstream logged in `quicsql/SQLITELESS.md`.

## Why Entra auth is in the container, with Easy Auth in front

quicSQL's auth is static bearer tokens; it can't validate Entra ID tokens.
Easy Auth (Container Apps built-in authentication) can validate them, but on
its own it only answers "is this a valid token for this app?". It can't tell
quicSQL whether the caller may write. So `AUTH=entra` uses both:

- **Easy Auth** at the edge rejects anything without a valid token for the
  database before it reaches (or wakes) the replica.
- **The sqliteless gateway** (`warden serve`, in front of quicSQL inside the
  container) validates the token again against Entra's signing keys, reads
  its app roles, and swaps it for an internal quicSQL token: `Database.Write`
  gets read-write, `Database.Read` read-only, no role gets `403`. The gateway
  doesn't trust headers set by Easy Auth, so it is safe on its own as well.
- **Entra** only issues tokens for the database to principals that have one
  of the roles (assignment required on the service principal).

App roles are what you'd expect from RBAC: assign them to people, groups and
managed identities in the Entra admin center, and the explorer and the API
honour them the same way.

Entra mode is not the default because only Azure identities and people in
your tenant can call; a laptop script, CI in another cloud or a quick `curl`
need extra setup; tokens expire hourly, so clients need a small fetch hook;
and local runs stay open or token-based. Tokens work everywhere with zero
setup.

## Why the explorer lives in the same container

The point is "deploy and you already have a database viewer": same URL, same
sign-in, same permissions, nothing to install or connect. It is a small static
web app (React, about 140 kB gzipped, mostly the Microsoft sign-in library)
embedded in the `warden` binary and served by the gateway at `/_explorer/`,
so it costs nothing when the app is scaled to zero and adds no container.
It signs in with MSAL (authorization code + PKCE), so the app registration
needs no client secret. It talks to the same JSON API as everything else, so
it can't do anything the caller's role doesn't allow. Off by default in
Azure; on by default locally.

## One public port

A Container App's HTTPS address (its FQDN) maps to exactly one target port in
the replica. Container Apps already runs Envoy in front of that port (TLS,
routing, scale-on-request), so we don't add another proxy (Caddy, Nginx,
Envoy) inside the container. The gateway, `warden serve`, is that one port,
`:7775`, and routes by path:

| Path | Goes to |
| --- | --- |
| `/<db>/…` (Hrana `/v2/pipeline`, JSON `/query`, `/backup`) | quicSQL on `127.0.0.1:7776` (with the caller's role in Entra mode) |
| `/_explorer/…` | the explorer's static files, embedded in the binary |
| `/_sqliteless/config`, `/_sqliteless/whoami` | the gateway itself |
| `/_health` | quicSQL (probes) |

Everything else in the replica stays private: quicSQL listens on loopback,
and warden's `:7790` (`/health`, `/ready`) is only used by the platform's
probes, which reach containers directly and not through ingress. Container
Apps can map extra TCP ports (`additionalPortMappings`), but nothing here
needs one.

## Why managed identity for storage

The storage account has shared-key access turned off. The app's
user-assigned identity has Storage Blob Data Contributor on it, and the
registry pull uses the same identity. No storage key exists to leak, and
nothing needs rotating. Locally, Azurite's well-known development key is used
instead.

## What it costs

Idle (scaled to zero): Blob storage for the database and its change history,
a few blob operations, Log Analytics for whatever was logged, and the
registry (ACR Basic is a fixed monthly fee; a public registry avoids it).
Active: replica time, mostly inside the free grant for light use (an
`xsmall` replica, 0.25 vCPU / 0.5 GiB, gets about 200 hours a month free).
While active, warden renews
the lease every 2 s and uploads changes about once a second when there are
writes, which are small transaction costs.

## Limits we accept

- **One writer, one replica per database.** Throughput is one SQLite writer
  at a time, shared by all app replicas over
  HTTP.
- **Crash loss up to about a second** of acknowledged writes, and only on a
  crash that skips the handover (a node failure, a platform kill). Rollouts,
  scale-in, and warden's own memory-pressure restarts lose nothing. The likely
  crash at small sizes, running out of memory, is guarded against: quicSQL's
  result, request and export caps and SQLite's heap limit are sized to the
  container, and warden hands over and restarts before the limit if memory
  still climbs. The interval is a trade between that window and Blob
  writes for apps that write constantly
  ([setup: durability](setup.md#durability-the-upload-interval-and-what-it-costs)).
- **Size up to a few GB**, bounded by the replica's ephemeral disk and the
  cold start (restore time grows with size). A cap per size (512 MiB at
  `xsmall`) makes a full database fail writes with a clear error rather than
  get the replica evicted, and warnings start at 80%. Beyond a few GB: split
  into several databases, or move to a managed server.
- **Cold start of seconds** after idle, plus the platform's container start.
  `minReplicas: 1` trades that for an always-on replica.
- **Crash recovery takes about 15 s** (lease expiry).
