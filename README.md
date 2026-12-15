# sqliteless

Scale-to-zero SQLite on Azure. The database lives in Azure Blob Storage; a
small container serves it over HTTP only while something is talking to it.
One image runs the same way on a laptop (Docker Compose + Azurite) and in
Azure Container Apps (Consumption plan + Blob).

- **[Setup guide](docs/setup.md)**: local, Azure, auth, connecting apps, operations, troubleshooting
- **[Diagrams](docs/architecture.md)**: your projects and databases, what a deployment creates, cold start, rollout, crash
- **[Why it is built this way](docs/why.md)**: the design decisions and the trade-offs
- [Azure template reference](deploy/azure/README.md)
- **[Example app](examples/kanban)**: a kanban board, locally with `file:`, with sqliteless in Docker, and in Azure
- **[Cost estimate](docs/cost-estimate.md)**: a month of a team kanban board vs Azure SQL and Postgres
- [Notes: growing past the replica's disk](docs/notes/growing-storage.md)

```
            HTTPS (Hrana / JSON)                 Blob Storage
 app(s) ───────────────────────▶ Container App ◀──────────────▶  db/<name>/app/
                                 ┌──────────────────────────┐    ├─ ltx/…     (Litestream)
                                 │ one container            │    └─ lease blob (one writer)
                                 │  warden serve  :7775     │
                                 │   ├ gateway (auth, /_explorer/)
                                 │   ├ quicSQL   127.0.0.1:7776
                                 │   └ restore, lease, Litestream
                                 └──── EmptyDir /data ───────┘
```

- **The gateway** (`warden serve`) is the front door: Entra sign-in and roles, and the
  database explorer at `/_explorer/`.
- **quicSQL** serves `/data/app.db` over Hrana (the libSQL protocol, so
  `@libsql/client` and the other libSQL SDKs work) and a plain JSON
  `/<db>/query` endpoint, with bearer-token auth.
- **warden** (this repo) owns durability, in the same process:
  - on start it takes the blob lease and restores the database from Blob,
    decoding the Litestream files in parallel, before the server listens;
  - while running it keeps the lease and streams changes to Blob (Litestream,
    about once a second);
  - on stop it fences writes, syncs, stops the server, and hands the lease to
    the next replica. When another replica breaks the lease, it does the
    same and then exits (code 0): see
    [when warden exits](#when-warden-exits).
  - `warden restore` writes the database as of an earlier time or TXID to a
    new file (and optionally a new blob prefix), without touching the live
    one: see [restore to a point in time](docs/setup.md#restore-to-a-point-in-time).
  - `warden import <file>` makes an existing SQLite file the first state of
    an empty database (it checks the file and refuses while an instance
    runs): see [move an existing SQLite database in](docs/setup.md#move-an-existing-sqlite-database-in).
  - The same steps can run as an init container and a sidecar instead
    (`sqlite-init` / `sqlite-run`, see [Configuration](#configuration)).
- **One writer.** The blob lease is the lock: max one replica, and a new
  revision takes over from the old one without losing acknowledged writes.

Measured with the local harness (`harness/`, results in
[docs/research/07-harness-results.md](docs/research/07-harness-results.md)):

| | 10 MB | 100 MB | 1 GB |
| --- | --- | --- | --- |
| cold start to first query, unthrottled | 1.2 s | 1.6 s | 4.7 s |
| cold start at `xsmall` (0.25 vCPU / 0.5 GiB, the default) | 1.3 s | 3.3 s | 24 s |
| local disk used | 11 MB | 103 MB | 1027 MB |

Rollouts, scale-to-zero and restarts hand over and lose no acknowledged
writes. Only a hard crash (a node failure) can lose the last second of writes;
[why 1 s, and what it costs](docs/setup.md#durability-the-upload-interval-and-what-it-costs).

## Start here: let your agent set it up

In your own project, paste this into Claude Code (or another coding agent):

```text
Add a SQLite database to this project with sqliteless: follow https://raw.githubusercontent.com/nquandt/sqliteless/main/skills/sqliteless/SKILL.md
```

It looks at your project, adds sqliteless to your `compose.yaml` (with a local
Blob Storage, Azurite), starts it, wires your app to it with a client for your
language, and checks that data survives a restart. Ask for Azure when you want
it ("now deploy it to Azure"). You need Docker; Azure needs the `az` CLI.

To keep the skill installed in Claude Code instead:

```bash
claude plugin install sqliteless --marketplace nquandt/sqliteless
```

or, inside Claude Code:

```text
/plugin install sqliteless --marketplace nquandt/sqliteless
```

(Older Claude Code: `/plugin marketplace add nquandt/sqliteless`, then
`/plugin install sqliteless@sqliteless`.) Then just ask for it ("add
sqliteless to this project"), or run `/sqliteless:sqliteless`. The skill is
in [skills/sqliteless](skills/sqliteless/SKILL.md).

Without an agent: [run it locally](#run-it-locally), then the
[setup guide](docs/setup.md).

## What it's for

A real database for things that are mostly idle: a proof of concept, a demo,
a side project, an internal tool, an agent's scratch space. Deploy it in a
few minutes and leave it up: while nobody uses it, it scales to zero and costs
cents a month (Blob storage), so a forgotten demo doesn't run up a bill the way
an always-on database or container does.

## Good fit / not a fit

- Good: POCs and demos, side projects, internal tools, agents, per-tenant
  databases, anything idle most of the day, databases up to a few GB (start at
  `xsmall`, up to 512 MiB; see [sizes](docs/setup.md#sizes-and-limits)).
- Not a fit: one database needing several writers or many GB, steady heavy
  traffic (an always-on database is cheaper then), or zero-loss-on-crash
  requirements. Past a few GB, split the data across databases or move to a
  managed SQL server.

## Run it locally

```bash
docker compose up -d --build
```

```bash
curl -s localhost:7775/app/query -d '{"sql":"create table notes(id integer primary key, body text)"}'
```

```bash
curl -s localhost:7775/app/query -d '{"sql":"select * from notes"}'
```

`docker compose down` then `up` restores the database from Azurite, the same
path a new replica takes in Azure. `docker compose down -v` deletes it.
Local runs have no auth by default; `SQLITELESS_TOKEN=<16+ chars> docker compose up -d`
turns it on.

## Deploy to Azure

```bash
RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

It builds the image in your registry, deploys `deploy/azure/main.bicep`
(storage account, managed identity, Container Apps environment and app), and
prints the URL and the token. See [docs/setup.md](docs/setup.md).

### Auth and the explorer

quicSQL has built-in auth, but only static bearer tokens. Pick one:

- `AUTH=token` (default): a read-write token (and optionally a read-only
  one). Works from anywhere.
- `AUTH=entra`: Microsoft Entra ID. Apps use their managed identity, people
  sign in with their Microsoft account, and the app roles `Database.Read` /
  `Database.Write` decide who may read or write. No secret to store or
  rotate. Easy Auth checks tokens at the edge; the gateway in the container
  checks them again and applies the role.

`EXPLORER=true` adds a database explorer at `https://<app>/_explorer/`
(tables, data, structure, a query editor), behind the same sign-in and roles:

```bash
AUTH=entra EXPLORER=true WRITERS=<app identity client id> \
  RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

## Use it from code

Same client code locally and in the cloud; only the URL and the token change.
With `AUTH=entra`, see the managed-identity version in
[docs/setup.md](docs/setup.md#5-connect-your-app).

```js
import { createClient } from "@libsql/client";

const db = createClient({
  url: process.env.DATABASE_URL,        // http://localhost:7775/app/  or  https://<app>.azurecontainerapps.io/app/
  authToken: process.env.DATABASE_TOKEN // unset locally
});

await db.execute("insert into notes(body) values (?)", ["hello"]);
const { rows } = await db.execute("select * from notes");
```

Plain HTTP works too:

```bash
curl -s "$DATABASE_URL/query" -H "authorization: Bearer $DATABASE_TOKEN" \
  -d '{"sql":"select count(*) from notes"}'
```

Unit tests and throwaway agent work can skip the server entirely and use
`url: "file:local.db"` with the same client.

Client notes:

- The first request after an idle period waits for the cold start (a few
  seconds); set client timeouts to 30 s or more and retry on 502/503. During a
  rollout, writes are refused at once with 503 and `Retry-After`; see
  [during a handover](docs/setup.md#during-a-handover).
- Use `execute` or `batch`, not `executeMultiple`: quicSQL hides the SQLite
  error of an `executeMultiple` as `internal error`.
- Several app replicas can share one database: they all talk to the single
  sqliteless replica.
- Keep transactions short. The writer is one SQLite connection; interactive
  transactions hold it.

## Configuration

`warden serve` (the gateway on `:7775`, quicSQL behind it on `127.0.0.1:7776`):

| Variable | Default | Meaning |
| --- | --- | --- |
| `SQLITELESS_DB` | `app` | database name, the URL path |
| `SQLITELESS_DATABASES` | | several databases in one deployment, e.g. `todo,notes`: each at `/<name>/`, with its own token, lease and blob prefix; replaces `SQLITELESS_DB`, `SQLITELESS_TOKEN` and `SQLITELESS_READ_TOKEN`; see [several databases](docs/setup.md#several-databases-in-one-deployment) |
| `SQLITELESS_TOKEN_<NAME>` / `SQLITELESS_READ_TOKEN_<NAME>` | | with `SQLITELESS_DATABASES`: the tokens of database `<name>` (upper case, `-` as `_`: `todo-list` reads `SQLITELESS_TOKEN_TODO_LIST`) |
| `SQLITELESS_TOKEN` | | read-write token (16+ chars); required unless `SQLITELESS_OPEN=true` |
| `SQLITELESS_READ_TOKEN` | | optional read-only token |
| `SQLITELESS_OPEN` | | `true` serves without auth when no token is set (local runs) |
| `SQLITELESS_ENTRA_CLIENT_ID` / `SQLITELESS_ENTRA_TENANT_ID` | | Entra mode: validate tokens for this app registration and map its app roles |
| `SQLITELESS_EXPLORER` | | `true` serves the explorer at `/_explorer/` |
| `SQLITELESS_LISTEN` | `0.0.0.0:7775` | listen address |
| `SQLITELESS_QUICSQL_CONFIG` | | use your own quicSQL config file instead |
| `SQLITELESS_TX_IDLE_TIMEOUT` | `30s` | an open transaction idle this long is rolled back |
| `SQLITELESS_MAX_TX_LIFETIME` | `5m` | a stream (and its transaction) ends this long after it opened, busy or not |
| `SQLITELESS_STATEMENT_TIMEOUT` | `30s` | a request running longer fails with "statement timed out" |
| `SQLITELESS_MAX_SESSIONS` | `64` | open streams (Hrana sessions) for the database (each database, with several); past it, a new one gets 503 |
| `SQLITELESS_MAX_CONCURRENT_REQUESTS` | no cap | requests in flight for the database (each database, with several); past it, a new one gets 503 |

The last five are durations (`500ms`, `30s`, `2m`) or whole numbers, above
zero; a bad value stops the start. See
[transaction and session limits](docs/setup.md#transaction-and-session-limits).
With `SQLITELESS_QUICSQL_CONFIG` they are checked but not used: set the same
limits in your file.

Storage and durability. With `AZURE_STORAGE_ACCOUNT` (or
`AZURE_STORAGE_CONNECTION_STRING`) set, `warden serve` runs the whole replica:
restore, serve, replicate, hand over. Without it, it only serves the file.
The optional sidecar layout runs `warden sqlite-init` (init container) and
`warden sqlite-run` (sidecar) with these variables, and `warden serve` without
them:

| Variable | Default | Meaning |
| --- | --- | --- |
| `AZURE_STORAGE_ACCOUNT` | | storage account (required unless the connection string names it) |
| `AZURE_STORAGE_KEY` | | shared key; without it the managed identity is used (`AZURE_CLIENT_ID` picks a user-assigned one) |
| `AZURE_STORAGE_CONNECTION_STRING` | | instead of the two above: `AccountName`, `AccountKey` and `BlobEndpoint` (or `EndpointSuffix`) are read from it, for restore, replication and the lease; SAS connection strings are not supported |
| `AZURE_BLOB_ENDPOINT` | `https://<account>.blob.core.windows.net/` | blob endpoint (overrides the connection string's) |
| `WARDEN_CONTAINER` | `sqliteless` | blob container |
| `WARDEN_PREFIX` | `db/default/app` | blob prefix for this database; with `SQLITELESS_DATABASES` each database `<name>` lives beside it, at `<parent of WARDEN_PREFIX>/<name>` (`db/default/<name>`) |
| `WARDEN_DB` | `/data/app.db` | local database path; with `SQLITELESS_DATABASES`, `<its directory>/<name>/<name>.db` |
| `WARDEN_SYNC_INTERVAL` | `1s` | how often changes are uploaded to Blob: the most a hard crash can lose (handovers lose nothing); see [durability](docs/setup.md#durability-the-upload-interval-and-what-it-costs) |
| `SQLITELESS_SNAPSHOT_RETENTION` | `24h` | how long the restore history in Blob is kept: a restore reaches back at least this minus `SQLITELESS_SNAPSHOT_INTERVAL`; see [restore to a point in time](docs/setup.md#restore-to-a-point-in-time) |
| `SQLITELESS_SNAPSHOT_INTERVAL` | `24h` | how often a full snapshot is written to Blob (`24h`: the first check after 00:00 UTC) |
| `WARDEN_DRAIN_WAIT` | `50s` | how long a stop waits for the hand-over |
| `WARDEN_LEASE_TTL` / `WARDEN_LEASE_RENEW` | `15s` / `2s` | blob lease timing |
| `WARDEN_HEALTH_ADDR` | `:7790` | `/health` (200 only while this replica is the writer; 503 with `state` and `reason` once it hands over or loses the lease), `/ready` (serving and writable), `/status` (size, disk, memory). With several databases: `/health` and `/ready` for the replica, `/<name>/health`, `/<name>/ready` and `/<name>/status` per database |
| `SQLITELESS_MAX_DB_SIZE` | | database size cap, e.g. `512Mi`: past it, writes that add data fail with "database or disk is full"; warnings from 80% (the Azure template sets it per size). With several databases it caps each one; `SQLITELESS_MAX_DB_SIZE_<NAME>` sets one database's own |
| `SQLITELESS_MEMORY_LIMIT` | the container's (cgroup) | sizes quicSQL's result, request and export caps and SQLite's heap limit |
| `WARDEN_MEMORY_RESTART_PERCENT` | `90` | hand over and exit (the platform restarts the container) when memory stays above this share of the limit for 3 s; `0` turns it off |
| `WARDEN_EXIT_AFTER_HANDOVER` | `true` | after another replica breaks the lease: hand over, then exit with code 0 instead of waiting for a stop signal with writes fenced; after a lost lease, exit with an error. `false`: stay up (reads only) until stopped |

### When warden exits

A replica is the writer only while it holds the lease. When another replica
breaks it (a rollout, or a stale replica that restarted), warden closes the
write gate, does the final sync, records the hand-over, releases the lease
and then exits with code 0: the other replica owns the database now, and the
platform decides whether to start a replacement. A lost lease (no hand-over
possible) exits with an error. From the first step of the hand-over warden's
`/health` and `/ready` answer 503, with the reason in `/health`'s body.

- `warden serve`: the gateway and quicSQL are warden's children; warden stops
  them before it exits, so the container exits with it.
- `warden sqlite-run` beside your app (one container, a shell entrypoint):
  **stop the app and exit the container when warden exits**, with warden's
  exit code. The gate (a child process) keeps the write lock after warden
  exits until the app has closed the database, so the app cannot commit a
  write that nobody replicates, but every write fails until the app is gone.
  Have the app's health check fail too: ask warden's `/ready` (or `/health`)
  on `127.0.0.1`.
- Separate sidecar containers: warden's container exits. Make the app
  container fail its health check too (it asks warden's `/ready`), so the
  platform replaces the replica rather than keeping an app with no writer.

## Repository

- `warden/`: the Go binary (`serve`: gateway, quicSQL, lease, restore, replication)
- `explorer/`: the database explorer web app (React), embedded into `warden`
- `image/Dockerfile`: the single image (distroless, warden + quicSQL, about 70 MB)
- `compose.yaml`: the local stack
- `deploy/azure/`: Bicep and the deploy script
- `docs/setup.md`, `docs/architecture.md`, `docs/why.md`: setup guide, diagrams, design rationale
- `examples/kanban/`: example app (Node, `@libsql/client`, managed identity)
- `harness/`: rollout, crash, chain and cold-start tests against Azurite
- `docs/research/`: how we got here. The Postgres track (`warden pg-*`,
  `harness/images/pg`) is kept as research only; it is not part of the product.
