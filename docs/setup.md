# Setting up sqliteless

From nothing to an app talking to a scale-to-zero SQLite database in Azure.
For why it is built this way, see [why.md](why.md). For the template's
parameters, see [deploy/azure/README.md](../deploy/azure/README.md).

1. [Run it locally](#1-run-it-locally)
2. [Pick an auth mode](#2-pick-an-auth-mode)
3. [Deploy with tokens](#3-deploy-with-tokens)
4. [Deploy with Entra ID (Easy Auth)](#4-deploy-with-entra-id-easy-auth)
5. [Connect your app](#5-connect-your-app)
6. [Operate it](#6-operate-it)
7. [Troubleshooting](#7-troubleshooting)

## 1. Run it locally

You need Docker with Compose.

```bash
docker compose up -d --build
```

This starts two containers, the same shape as in Azure:

| Service | Azure equivalent | Does |
| --- | --- | --- |
| `azurite` | Blob Storage | local blob emulator |
| `sqlite` | the Container App's one container | takes the lease and restores `/data/app.db` from Blob, then serves it on `localhost:7775` (database `app`), streams changes to Blob, and hands over on stop |

Try it:

```bash
curl -s localhost:7775/app/query -d '{"sql":"create table notes(id integer primary key, body text)"}'
```

```bash
curl -s localhost:7775/app/query -d '{"sql":"insert into notes(body) values (?)","args":["hello"]}'
```

```bash
docker compose down && docker compose up -d
```

```bash
curl -s localhost:7775/app/query -d '{"sql":"select * from notes"}'
```

The row survives because the second `up` restored it from Azurite, exactly as
a new replica in Azure does. `docker compose down -v` wipes both the local
copy and Azurite.

Local runs have no auth. To try token auth locally:

```bash
SQLITELESS_TOKEN=local-token-0123456789 docker compose up -d
```

For unit tests you usually don't need the server at all: `@libsql/client`
with `url: "file:test.db"` runs the same SQL in-process.

## 2. Pick an auth mode

quicSQL's own auth is static bearer tokens. For Microsoft Entra ID, the
sqliteless gateway in the container validates Entra access tokens itself and
maps app roles to quicSQL's read-only/read-write, with Container Apps
built-in authentication (Easy Auth) in front as a first check. Pick with
`AUTH`:

| | `token` (default) | `entra` |
| --- | --- | --- |
| Who checks | quicSQL, inside the container | Easy Auth at the edge, then the gateway in the container |
| Credential | a long random string you store | the caller's own identity: managed identity for apps, Entra sign-in for people; no secret anywhere |
| Callers | anything with the token: Azure, other clouds, laptops, CI | Azure resources with a managed identity, app registrations, and people in your tenant |
| Read-only access | yes (`readToken`) | yes, the `Database.Read` role |
| Granting and revoking | redeploy with a new token, update callers | assign or remove an app role (users, groups, identities) |
| Explorer | asks for the token | sign in with Microsoft |
| Client code | `authToken: "..."` | fetch a token (cached, about 1 h) and send it as the bearer |
| Same locally | yes | no (local stays open or token) |
| Needs Entra rights | no | to create the app registration and assign its roles |

Use `entra` for teams on Azure: no secret to leak or rotate, per-person and
per-app access, and the explorer behind your normal Microsoft sign-in. Use
`token` for callers outside Azure, or to get going without touching Entra.

## 3. Deploy with tokens

You need the Azure CLI (logged in, with Contributor and User Access
Administrator, or Owner, on the resource group, because the template assigns
roles), `git` and `openssl`.

```bash
az login
```

```bash
RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

What happens:

1. The resource group is created if missing.
2. The image is the one CI published to GitHub Container Registry for the
   commit (`ghcr.io/nquandt/sqliteless:sha-<short SHA>`; no local Docker and no
   registry to pay for). To use another, set `IMAGE`, e.g.
   `IMAGE=ghcr.io/nquandt/sqliteless:latest`.
3. A 64-character token is generated (or `SQLITELESS_TOKEN` is used).
4. `main.bicep` deploys a storage account (shared keys off), a managed
   identity with Blob access, a Log Analytics workspace, a
   Container Apps environment, and the app.
5. The script prints the URL (`https://ca-sqliteless.<env>.<region>.azurecontainerapps.io/app/`)
   and the token. **Save the token**: it exists only as a Container App
   secret afterwards.

Check it:

```bash
curl -s -H "Authorization: Bearer $SQLITELESS_TOKEN" "${URL}query" -d '{"sql":"select 1"}'
```

The first call after deploy or idle takes a few seconds (cold start). If it
fails to restore with a storage authorization error, the role
assignment was still propagating: wait a few minutes and run the script
again.

Options: `NAME` (resource prefix, also the Blob folder), `SIZE`
(`small`/`medium`/`large`), `MIN_REPLICAS` (`0` scale to zero, `1` always
warm), `TAG`. A read-only token is a template parameter
(`readToken`); pass it with `az deployment group create` (see the deploy
README).

## 4. Deploy with Entra ID

### 4.1 Give each calling app a managed identity

A user-assigned identity is easiest because its client ID is known before the
app exists:

```bash
az identity create -g rg-myapp -n id-myapp --query clientId -o tsv
```

Attach it to the calling app (Container App shown; App Service and Functions
have the same `identity assign` command) and tell the SDK which identity to
use:

```bash
az containerapp identity assign -g rg-myapp -n myapp --user-assigned id-myapp
```

```bash
az containerapp update -g rg-myapp -n myapp --set-env-vars AZURE_CLIENT_ID=<client id from above>
```

### 4.2 Deploy

```bash
AUTH=entra EXPLORER=true \
  WRITERS=<app client id>,alice@contoso.com READERS=<group object id> \
  RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

`WRITERS` and `READERS` take managed identity or app client IDs, user names
(UPNs) or object IDs, and group object IDs. With `EXPLORER=true` you (the
signed-in `az` user) also get `Database.Write`, unless `ASSIGN_ME=false`.

In addition to the token deployment, the script:

1. Creates the app registration `sqliteless-<NAME>` that stands for the
   database (skipped if `ENTRA_CLIENT_ID` is set or it already exists) and
   sets it up:
   - identifier URI `api://<client id>` and v2 access tokens;
   - app roles `Database.Read` (read-only) and `Database.Write` (reads,
     writes, schema changes), assignable to users, groups and applications;
   - a delegated scope `access_as_user` that the explorer signs in with,
     pre-authorized so people don't see a consent prompt;
   - **assignment required** on its service principal: Entra issues tokens
     for the database only to principals with one of the roles.
2. Deploys the app with `auth=entra`:
   - Easy Auth rejects requests without a valid token for the database
     (`401`) before they reach the replica;
   - the gateway in the container validates the token again (signature,
     tenant, audience, expiry) and maps the role: `Database.Write` gets
     read-write, `Database.Read` read-only, no role gets `403`.
3. With `EXPLORER=true`, registers `https://<app>/_explorer/` as the sign-in
   redirect.
4. Assigns the roles.
5. Prints the URL, the scope apps request (`api://<client id>/.default`) and
   the explorer URL.

Creating app registrations is allowed for every user by default, unless your
tenant turned it off; assigning roles needs you to own the app registration
(the script's creator does) or an admin role. Otherwise ask an admin to run
the script, or to create the registration and pass `ENTRA_CLIENT_ID`.

To grant or revoke access later: re-run the script with new
`WRITERS`/`READERS` (it only adds), or manage it in the Entra admin center
under *Enterprise applications → sqliteless-&lt;name&gt; → Users and groups*.
Assigning roles to groups needs Microsoft Entra ID P1 or higher; on the free
tier assign users directly. Switching back to `AUTH=token` turns Easy Auth
off again.

### 4.3 The explorer

With `EXPLORER=true` (or `explorer=true` in the template), the app serves a
database explorer at `https://<app>/_explorer/`:

- a list of tables and views, with paged data and structure (columns,
  indexes, definition);
- query tabs with results, timing, CSV download and history (kept in your
  browser);
- the same permissions as the API: readers can browse and run `select`s,
  writers can change data and schema.

In Entra mode you sign in with your Microsoft account; the explorer gets a
token for `access_as_user` and calls the same API your app uses. Nothing to
connect or configure. In token mode it asks for the token. Locally it is on
by default at http://localhost:7775/_explorer/ (no sign-in).

It is off by default in Azure. Turning it off removes the page, not any
access: whoever has a role can still query the API.

### 4.4 Calling it yourself from a terminal

Your own `az login` token is for the Azure CLI, not for the database. Use the
explorer, or a managed identity (a job or a Container Apps console), or
token mode for a development database.

## 5. Connect your app

The database URL is the `url` output, ending in `/app/`. Both the libSQL
protocol (Hrana, used by `@libsql/client` and other libSQL SDKs) and a plain
JSON API are served there.

### JavaScript / TypeScript, token mode

```js
import { createClient } from "@libsql/client";

export const db = createClient({
  url: process.env.DATABASE_URL,         // http://localhost:7775/app/ locally
  authToken: process.env.DATABASE_TOKEN, // unset locally
});

await db.execute({ sql: "insert into notes(body) values (?)", args: ["hi"] });
const { rows } = await db.execute("select * from notes");
```

### JavaScript / TypeScript, Entra mode

The client takes a custom `fetch`; add a fresh token to every request.
`@azure/identity` caches the token and refreshes it before it expires.

```js
import { createClient } from "@libsql/client";
import { DefaultAzureCredential } from "@azure/identity";

const credential = new DefaultAzureCredential(); // uses AZURE_CLIENT_ID
const scope = process.env.DATABASE_SCOPE;        // api://<client id>/.default

export const db = createClient({
  url: process.env.DATABASE_URL,
  fetch: async (request) => {
    const r = new Request(request);
    if (scope) {
      const { token } = await credential.getToken(scope);
      r.headers.set("authorization", `Bearer ${token}`);
    }
    return fetch(r);
  },
});
```

Leave `DATABASE_SCOPE` unset locally and the same code talks to the open local
server.

### Any language: the JSON API

```
POST <url>query
Authorization: Bearer <token>
{"sql": "select * from notes where id = ?", "args": [1]}
{"statements": [{"sql": "..."}, {"sql": "...", "args": [...]}]}   # one transaction
```

A batch is all-or-nothing. A failing statement returns an `error` object (with
`failed_index` for batches) and, for SQL errors, still HTTP 200, so check the
body, not only the status.

Python, Entra mode:

```python
import os, requests
from azure.identity import DefaultAzureCredential

cred = DefaultAzureCredential()
def query(sql, *args):
    token = cred.get_token(os.environ["DATABASE_SCOPE"]).token
    r = requests.post(os.environ["DATABASE_URL"] + "query", timeout=30,
                      headers={"Authorization": f"Bearer {token}"},
                      json={"sql": sql, "args": list(args)})
    r.raise_for_status()
    body = r.json()
    if "error" in body:
        raise RuntimeError(body["error"]["message"])
    return body["rows"]
```

### Client rules

- **Timeouts and retries.** The first request after idle waits for a cold
  start (a few seconds, longer for big databases). Use a 30 s timeout and
  retry `502`/`503`/connection errors with backoff. During a rollout
  hand-over, writes are refused with `503` at once (see below).
- **Short transactions.** There is one writer connection. Prefer single
  statements or `batch`; avoid holding interactive transactions across
  network calls.
- **Many app replicas, one database.** Scale your app freely; it is the
  database that stays at one replica.
- **Migrations.** Run them from your app's startup or a job, as for any SQLite
  database (`create table if not exists`, or your migration tool over the
  libSQL client).

### During a handover

When a replica stops or hands over (rollout, scale to zero, restart), it
closes its write fence first. From that moment:

- A new write gets `503` with `Retry-After: 2` at once. It was not run, so it
  is safe to send again. `@libsql/client` reports it as `SERVER_ERROR`
  ("Server returned HTTP status 503"). The JSON API body is
  `{"error":{"message":"this replica is handing over: ..."}}`.
- Reads still work until the replica stops.
- A transaction that is already open can still run its statements and
  commit. Requests on an open Hrana stream (with a baton) pass the fence.
- A write that was already running finishes normally.
- A request that quicSQL does not answer before it stops (for example a
  write that waits behind the closed write gate) also gets `503` with
  `Retry-After`, with the message `this replica is stopping: ...`. The
  write gate holds every write from the start of the handover, so such a
  write did not commit.
- Each answer carries `Connection: close`: the gateway closes the
  connection after it answers, so a client that keeps one connection (the
  libSQL web client does) opens a new one for its next request.

The gateway answers like this until the process exits. Only a request that
is on its way at that moment gets a reset (`ECONNRESET`, "socket hang up",
`fetch failed`): its connection was not accepted, or not answered, before
the process exited. That is the last millisecond or so of the stop; in the
harness (`./run.sh sqlite keepalive`) a client writing in a loop on one
connection gets hundreds of `503`s and then one reset. After the exit,
connections fail (reset or refused) until ingress sends traffic to the new
replica; how they fail depends on the platform's proxy.

Retry `503`, resets and refused connections with backoff: wait about
`Retry-After`, then 1, 2, 4 s, up to 30 s in total. A `503` is proof that
the write did not commit. A reset is not: the write may or may not have
committed. Make writes you retry after a reset idempotent
(`insert ... on conflict do nothing`, a client-made id) where that matters.

What counts as a write: any statement that is not `SELECT`, `VALUES`,
`EXPLAIN`, `WITH ... SELECT`, a `PRAGMA` with no value, or `BEGIN`
(deferred), `COMMIT`, `ROLLBACK`, `SAVEPOINT`, `RELEASE`. So
`BEGIN IMMEDIATE` (`transaction("write")`) is refused too.

Limits: the fence only knows streams by their baton. A client that keeps a
Hrana stream open without a transaction (not `@libsql/client`, which only
keeps one open for `transaction()`) passes the fence, and its write waits
until the replica stops, as before. In the sidecar layout the gateway sees
the stop only when its own container gets SIGTERM.

### SQLite errors: use `execute` and `batch`, not `executeMultiple`

`execute` and `batch` return SQLite's message and code (for example
`SQLITE_ERROR`, "duplicate column name: b"). `executeMultiple` (a Hrana
`sequence`) does not: quicSQL hides its errors as `internal error`, with no
code. It works when nothing fails, but the app cannot tell a harmless repeat
from a real failure.

A schema setup that runs on every start, written so it can run again:

```js
// Tables and indexes: one batch, all or nothing.
await db.batch([
  `create table if not exists notes (id integer primary key, body text not null)`,
  `create index if not exists notes_body on notes(body)`,
], "write");

// Added columns: one execute each, ignoring only the repeat.
for (const sql of [`alter table notes add column done integer not null default 0`]) {
  try {
    await db.execute(sql);
  } catch (e) {
    if (!/duplicate column name/.test(e.message)) throw e;
  }
}
```

`harness/run.sh sqlite errors` checks that `execute` and `batch` keep
returning the real error.

## 6. Operate it

**Deploy a new version.** Run `deploy.sh` again (new `TAG`). The new replica
breaks the blob lease as it starts; the old replica stops taking writes,
uploads its last changes, hands over and exits. Acknowledged writes are never
lost in a rollout.

**Scale to zero.** With `MIN_REPLICAS=0` the app stops after a few minutes
without requests (the Container Apps cool-down) and the replica's disk is
discarded; Blob holds everything. `MIN_REPLICAS=1` keeps it warm (no cold
start, billed all the time).

**Backups.** Blob holds the database and its recent change history. For a
point-in-time copy you can open locally, download it (read-only token is
enough):

```bash
curl -s -H "Authorization: Bearer $TOKEN" "${URL}backup" -o app-$(date +%F).db
```

The server makes a consistent copy in its temp directory first, so it needs
free disk about the size of the database. To go back to an earlier state, see
[restore to a point in time](#restore-to-a-point-in-time). Turn on blob soft
delete or versioning on the storage account to protect against deleting the
container.

**Logs.** Logs go to the Log Analytics workspace `log-<name>`:

```kusto
ContainerAppConsoleLogs_CL
| where ContainerAppName_s == "ca-sqliteless"
| project TimeGenerated, ContainerName_s, Log_s
| order by TimeGenerated desc
```

The `sqlite` container logs the restore time and size (`init done`), lease
events, and hand-overs (`handed over … total_ms=…`).

**Rotate the token (token mode).** Redeploy with a new `SQLITELESS_TOKEN`.
The old token stops working when the new revision takes over, so update
callers at the same time.

### Sizes and limits

Start at `xsmall` and move up a size when the warnings below tell you to
(`SIZE=small ./deploy/azure/deploy.sh`, a normal rollout, nothing lost):

| `SIZE` | vCPU / memory | Database cap (default) | Cold start, 100 MB | Good for |
| --- | --- | --- | --- | --- |
| `xsmall` | 0.25 / 0.5 GiB | 512 MiB | 3.3 s | POCs, demos, a small team's tool |
| `small` | 0.5 / 1 GiB | 1 GiB | 1.8 s | databases near 1 GB, steadier writes |
| `medium` | 1 / 2 GiB | 2 GiB | | a few GB |
| `large` | 2 / 4 GiB | 4 GiB | | the top end; past it, split the data or move to a managed server |

The database lives on the replica's ephemeral disk (about 1, 2, 4 and 8 GiB by
size), and the cap keeps it to about half of that.

**What protects the replica**

- **Size cap** (`MAX_DB_SIZE`, default per size). Past it, writes that add data
  fail with `database or disk is full`; reads, updates in place and deletes
  still work. Without a cap, a full disk gets the replica evicted, and every
  new replica would fail to restore.
- **Memory caps.** quicSQL's limits are sized to the container: at `xsmall` a
  single result is capped at 16 MiB of data (`"truncated": true` in the
  response), a request body at 16 MiB, `/export` at 64 MiB (use `/backup`,
  which streams), SQLite's own heap at 64 MiB. Page through big tables with
  `limit`/`offset` (the explorer does).
- **Memory watchdog.** If memory stays above 90% of the limit for 3 s, warden
  hands over (every acknowledged write is kept) and exits; the platform
  restarts the container, which restores and serves again. That replaces an
  out-of-memory kill, which would lose up to a second of writes.

**Warnings.** warden checks every 15 s and logs a `limits:` warning when the
database passes 80% of its cap (critical at 95%), when free disk falls below
the database's size, or when memory passes 70%. The same is at
`GET /_sqliteless/status` (any token or role that can read the database), and
the explorer shows it as a banner:

```bash
curl -s -H "Authorization: Bearer $TOKEN" "https://<app>/_sqliteless/status"
```

To be told without looking, add a Log Analytics alert on
`Log_s has "limits:"`.

### Transaction and session limits

The database has one writer. A client that opens a write transaction and then
waits (a slow app, a network round trip per statement) blocks every other
writer until it commits, or until quicSQL rolls it back. These settings bound
that, and how many clients one replica serves:

| Variable | Default | What it does |
| --- | --- | --- |
| `SQLITELESS_TX_IDLE_TIMEOUT` | `30s` | A transaction idle this long between requests is rolled back. The client's next request on it fails with `invalid or expired baton` (400). |
| `SQLITELESS_MAX_TX_LIFETIME` | `5m` | A stream, and its transaction, ends this long after it opened, even while busy. Rolled back the same way. |
| `SQLITELESS_STATEMENT_TIMEOUT` | `30s` | A request that runs longer is stopped with the error `statement timed out`. |
| `SQLITELESS_MAX_SESSIONS` | `64` | Open streams (Hrana sessions) on the database. Past it, a new stream gets `too many open sessions` (503). Raise it for an app with many replicas or a large pool. |
| `SQLITELESS_MAX_CONCURRENT_REQUESTS` | no cap | Requests in flight on the database. Past it, a new request gets `database busy: too many concurrent requests` (503). |

Durations are Go durations (`500ms`, `10s`, `2m`); the two counts are whole
numbers. Each must be above zero. A bad value stops warden at start with a
message that names the variable. Unset, quicSQL's default applies.

quicSQL looks for idle and expired transactions every 15 s (a fixed interval).
So a transaction can hold the writer for up to 15 s past its idle time or
lifetime before it is rolled back. A setting below 15 s still bounds the wait,
but not to the exact value.

For an app with interactive write transactions, a short idle time and lifetime
keep one slow caller from blocking the others:

```bash
az containerapp update -g rg-myapp -n myapp \
  --set-env-vars SQLITELESS_TX_IDLE_TIMEOUT=5s SQLITELESS_MAX_TX_LIFETIME=30s
```

With `SQLITELESS_QUICSQL_CONFIG`, warden does not write the quicSQL config, so
these settings are not used (a bad value still stops the start). Set
`tx_idle_timeout`, `max_tx_lifetime`, `statement_timeout`,
`max_sessions_per_db` and `max_concurrent_per_db` under `limits:` in your file.

### Restore to a point in time

`warden restore` writes the database as it was at an earlier time or TXID into
a new file. It reads the live database's history in Blob and nothing else: it
takes no lease, writes nothing under the live prefix, and refuses to overwrite
an existing file. The live replica keeps serving. It uses the same storage
settings as `warden serve` (`AZURE_*`, `WARDEN_CONTAINER`, `WARDEN_PREFIX`).

```text
warden restore --list
warden restore -o <new file> [--timestamp <RFC 3339 time> | --txid <hex TXID>] [--to-prefix <new prefix>]
```

- `--timestamp`: the last state committed before that time, e.g.
  `2026-12-14T09:30:00Z`.
- `--txid`: the state right after that Litestream transaction. TXIDs are
  hex, as `--list`, `/health` (`replica_txid`) and the logs print them. One
  TXID covers every commit of one upload (`WARDEN_SYNC_INTERVAL`), not one
  SQLite transaction.
- Neither: the latest state.
- `--to-prefix`: also write the copy to a new, empty blob prefix in the same
  container, so an instance can start from it. It refuses a prefix that holds
  a database.
- `--list` prints the history: files per level, snapshots, and the earliest
  and latest restorable state.

The copy gets a quick integrity check. It needs free disk about the size of
the database where it is written.

**In Azure.** Shared-key access is off on the storage account, so run it in
the app's container, which has the managed identity and the settings:

```bash
az containerapp exec -n ca-sqliteless -g rg-sqliteless --container sqlite \
  --command "warden restore --list"
az containerapp exec -n ca-sqliteless -g rg-sqliteless --container sqlite \
  --command "warden restore -o /data/restore.db --timestamp 2026-12-14T09:30:00Z --to-prefix db/sqliteless/app-r1"
```

The live database is at `db/<name>/<databaseName>` (`db/sqliteless/app` by
default). The file in `/data` goes away with the replica; the new prefix stays.

**Locally, or with a key.** The image's entrypoint is `warden`, so:

```bash
docker run --rm -v "$PWD:/out" -e AZURE_STORAGE_CONNECTION_STRING \
  -e WARDEN_PREFIX=db/sqliteless/app ghcr.io/nquandt/sqliteless:latest \
  restore -o /out/restore.db --timestamp 2026-12-14T09:30:00Z
```

With `docker compose` (Azurite):
`docker compose run --rm -v "$PWD:/out" sqlite restore -o /out/restore.db --timestamp <time>`.

**Look at the copy.** Without storage settings `warden serve` only serves the
file, with no lease and no Blob:

```bash
docker run --rm -p 7775:7775 -v "$PWD:/data" -e WARDEN_DB=/data/restore.db \
  -e SQLITELESS_OPEN=true ghcr.io/nquandt/sqliteless:latest
```

**Start an instance from the copy.** Restore with `--to-prefix`, then deploy
with that prefix. The new replica restores the copy and replicates from there
on; the old prefix is left as it was.

```bash
DATABASE_PREFIX=db/sqliteless/app-r1 RESOURCE_GROUP=rg-sqliteless ./deploy/azure/deploy.sh
```

Keep `DATABASE_PREFIX` set on later deploys, or they go back to the old
prefix. Writes the old revision takes during the switch stay in the old
prefix. Elsewhere, set `WARDEN_PREFIX` to the new prefix.

**How far back.** Litestream keeps, under `<prefix>/ltx`:

- a full snapshot every `SQLITELESS_SNAPSHOT_INTERVAL` (default `24h`). With
  `24h` it is taken at the first check after 00:00 UTC, or when a replica
  starts if there is none since then, and only if the database changed;
- the changes, merged into 30-second, 5-minute and hourly files. The
  per-transaction files are kept for about a minute after they are merged
  (`WARDEN_L0_RETENTION`, `1m`).

Each time a snapshot is due (and each time a replica starts), snapshots older
than `SQLITELESS_SNAPSHOT_RETENTION` (default `24h`) are deleted, except the
newest, and so are the change files before them. A restore needs a snapshot
at or before its target, so it reaches back to the oldest snapshot left.
With the defaults that is anywhere from 24 hours down to almost nothing:
just after the daily snapshot the previous one is deleted, so only states
since that snapshot remain. `warden restore --list` shows the
current earliest point.

To keep at least N of history, set `SQLITELESS_SNAPSHOT_RETENTION` to N plus
the snapshot interval: `192h` keeps at least 7 days (`HISTORY_RETENTION=192h`
with `deploy.sh`). Blob then holds a snapshot a day and all the changes in
that time, a few times over (once per merge level).

Precision: within the last minute or so, any transaction. Before that, the
30-second files: a `--timestamp` restore gives the state at the last
30-second boundary before the time, and a `--txid` that falls inside a
30-second file fails with the nearest TXIDs it can restore.

### Move an existing SQLite database in

`warden import` makes a local SQLite file the first state of a sqliteless
database. Run it once, before the app writes to sqliteless. It uses the same
storage settings as `warden serve` (`AZURE_*`, `WARDEN_CONTAINER`,
`WARDEN_PREFIX`).

```text
warden import [--replace] <file>
```

What it does, in order:

1. Copies the file, and its `-wal` if there is one, to a private copy. It
   only reads your file and never opens it with SQLite, so it never changes
   it (a read-only mount is fine). Stop whatever writes the file first: a
   copy taken during a write is not consistent.
2. Folds the `-wal` into the copy and runs `PRAGMA integrity_check`. A file
   that is not SQLite, or that fails the check, is refused.
3. Takes the database's lease without breaking it. If an instance holds the
   lease, the import is refused: stop the instance first. A crashed
   instance's lease runs out within `WARDEN_LEASE_TTL` (15 s), and the
   import waits that long before it gives up.
4. Refuses if the database is not empty, unless `--replace`.
5. Uploads the copy to Blob, the way a new database's first upload does, and
   records it as the last handover. It answers only once Blob has it, so an
   instance started right after restores it.
6. Logs each table's row count (`msg=table name=... rows=...`). Compare them
   with the source.

**Empty** means: the prefix has no history at all, or its latest state has
no tables, indexes, views or triggers (Litestream's own `_litestream_*`
tables don't count). So a database that an instance started on but nobody
wrote to counts as empty, and the usual order works: deploy, stop, import,
start.

**`--replace`** imports over a database that is not empty. Nothing is
deleted for good: the import first copies the old history to
`<prefix>-replaced-<UTC time>` (the import logs the name), then clears the
prefix. Get the old data back with `WARDEN_PREFIX=<that prefix> warden restore`.
An empty database's history is moved aside the same way. Delete the copy in
the storage account when you no longer need it.

**Why the instance must be stopped.** An import under a running writer would
lose either the import or the writer's changes. So the import never breaks
the lease, and while it runs it records a handover position that no restore
can reach. An instance that starts during the import then refuses to start
(`restored TXID ... is behind handoff TXID ffffffffffffffff`, or `no backup
found, but a handoff ... exists`) instead of starting empty. It starts
normally once the import is done. If an import fails after it changed Blob,
the error says so; run it again.

**Locally, with `docker compose`.** Stop the instance, import, start it:

```bash
docker compose stop sqlite
docker compose run --rm -v "$PWD/app.db:/in/app.db:ro" sqlite import /in/app.db
docker compose start sqlite
```

If the file has a `-wal` next to it, mount the directory instead
(`-v "$PWD:/in:ro"`).

**In Azure.** Shared-key access is off on the storage account, and
`az containerapp exec` cannot upload a file into the container. Run warden
on your machine instead, signed in with `az login`: warden uses Azure's
default credential chain, which picks up the Azure CLI's sign-in. Your
account needs **Storage Blob Data Contributor** on the storage account
(being Owner is not enough for blob data):

```bash
az role assignment create --assignee "$(az ad signed-in-user show --query id -o tsv)" \
  --role "Storage Blob Data Contributor" \
  --scope "$(az storage account show -n <storage account> --query id -o tsv)"
```

The Azure CLI isn't in the image, so build warden itself (Go; quicSQL is not
needed for an import):

```bash
cd warden && go build -o warden ./cmd/warden
```

Stop the app, so no replica holds the lease: deactivate its revision (or let
it scale to zero with no traffic). Then import and start it again:

```bash
az containerapp revision list -n ca-sqliteless -g rg-sqliteless --query "[?properties.active].name" -o tsv
az containerapp revision deactivate -n ca-sqliteless -g rg-sqliteless --revision <revision>
AZURE_STORAGE_ACCOUNT=<storage account> WARDEN_PREFIX=db/sqliteless/app \
  WARDEN_DB=/tmp/warden-import/app.db ./warden import ./app.db
az containerapp revision activate -n ca-sqliteless -g rg-sqliteless --revision <revision>
```

If a replica still runs, the import says so and changes nothing. `WARDEN_DB`
only says where the import keeps its working copy. With a service principal
instead of `az login`, the image works too: pass `AZURE_TENANT_ID`,
`AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` to `docker run ... import`.

**From the app's own Litestream replica.** Restore it to a file with your
Litestream, then import that file:

```bash
litestream restore -o app.db <your replica URL>
```

The restored file may hold Litestream's `_litestream_seq` and
`_litestream_lock` tables; they are harmless.

### Several databases in one deployment

One deployment can serve several databases, one per app. Each has its own
URL, tokens (or Entra roles), blob prefix, lease and restore history; they
share the replica's CPU, memory and disk. A scaled-to-zero deployment wakes
once for all of them, instead of one replica per app.

List them in `SQLITELESS_DATABASES`, and give each its own tokens:

```bash
SQLITELESS_DATABASES=todo,notes
SQLITELESS_TOKEN_TODO=<16+ chars>
SQLITELESS_TOKEN_NOTES=<16+ chars>
SQLITELESS_READ_TOKEN_NOTES=<16+ chars>   # optional
```

- **Names**: lowercase letters, digits and `-`, starting with a letter, at most
  32 characters. A name is a URL path segment, a file name, a blob prefix and
  part of a variable name (upper case, `-` as `_`: `todo-list` reads
  `SQLITELESS_TOKEN_TODO_LIST`). quicSQL's endpoint names (`query`, `v2`,
  `v3`, `export`, `backup`, `changeset`, `blob`, `changes`) are refused.
- `SQLITELESS_DATABASES` replaces `SQLITELESS_DB`, `SQLITELESS_TOKEN` and
  `SQLITELESS_READ_TOKEN`: set one form or the other. Every database needs
  its own read-write token (unless `SQLITELESS_OPEN=true` and no token at
  all), and no token may serve two databases. A bad setting stops the start
  with a message that names it.
- Without `SQLITELESS_DATABASES` nothing changes: one database, the same
  variables, URLs and blob layout as before.

**URLs.** Each database is at `/<name>/`:
`https://<app>/todo/` for the todo app, `https://<app>/notes/` for the notes
app. Use the full URL with the database and the trailing slash: with several
databases, the short forms (`/v2/pipeline`, `/query` with no database) are
refused with 404. A database's token works on that database only; on another
one quicSQL answers 403. The gateway's own endpoints name the database with
`?db=`: `GET /_sqliteless/status?db=todo`.

**Entra.** The existing roles `Database.Read` and `Database.Write` still apply,
to every database. For one database only, define and assign
`Database.<name>.Read` and `Database.<name>.Write` (e.g. `Database.todo.Write`)
on the same app registration. `SQLITELESS_TOKEN_<NAME>` must not be set in
Entra mode.

**Limits.** Each setting applies to each database: `SQLITELESS_MAX_SESSIONS`
and `SQLITELESS_MAX_CONCURRENT_REQUESTS` count per database, and
`SQLITELESS_MAX_DB_SIZE` caps each one (`SQLITELESS_MAX_DB_SIZE_<NAME>` sets
one database's own cap). The transaction and statement timeouts are the same
for all. Memory is shared: the replica's memory caps (results, requests,
SQLite's heap) and the memory watchdog are for the whole replica, and the disk
holds every database, so keep the size caps together to about half the disk.

**Blob layout.** Database `<name>` lives beside `WARDEN_PREFIX`, at
`<parent of WARDEN_PREFIX>/<name>`: with `WARDEN_PREFIX=db/myapp/app` the
todo database is `db/myapp/todo` (its `ltx/` history, `lease` and
`lease.handoff.json`). On the replica's disk it is `/data/todo/todo.db`. So a
database named like the last part of `WARDEN_PREFIX` (`app` here) is the
database a one-database deployment used: to add databases to a deployment,
list its database first (`SQLITELESS_DATABASES=app,todo`) and give it its
token as `SQLITELESS_TOKEN_APP`. Clients keep their URL (`/app/`).

**Handovers.** A rollout replaces the whole replica: the new one takes every
database's lease, the old one hands each over (fence, final upload, record,
release) and exits once all are done. A lease break on one database only (an
instance started with just that database) hands over that database alone:
the replica keeps serving the others, and answers every request to the one
it gave up with 503 and `Retry-After`. Its write gate stays shut until the
replica stops, so no write can commit there after the handover. When every
database has been handed over, the replica exits. A stop, a lost lease, the
memory watchdog or a failed handover on any database hands over all of them
and exits, as with one database.

**Health.** On the health port, `/health` and `/ready` are for the replica:
200 while every database it has not handed over is serving, and at least one
is. A database being handed over, or with a lost lease, makes them 503. Each
database has its own `/<name>/health`, `/<name>/ready` and `/<name>/status`.
The Container Apps probes stay as they are.

**Restore and import.** Name the database with `--db`, with the same settings
as the deployment (`SQLITELESS_DATABASES`, `WARDEN_PREFIX`):

```bash
warden restore --db todo --list
warden restore --db todo -o todo-before.db --timestamp 2026-12-14T09:30:00Z
warden import --db notes notes.db
```

Or set `WARDEN_PREFIX` to the database's own prefix (`db/myapp/todo`) and
leave `SQLITELESS_DATABASES` out. Either way only that database is read or
written; an import is refused while the deployment runs (the database's
lease is held), so stop it first, as with one database.

**On Azure.** `DATABASES=todo,notes ./deploy/azure/deploy.sh` deploys them
(it replaces `DATABASE_NAME`). With `AUTH=token` it generates a token per
database and prints each once as `SQLITELESS_TOKEN_<NAME>=...`; pass them all
again on a re-run, or they rotate. With `AUTH=entra`, `WRITERS` and `READERS`
get the roles for every database; per-database roles you add to the app
registration yourself.

**Explorer.** It lists the databases; pick one at the top. In token mode it
asks for that database's token.

**Not supported**: several writers for one database, and the sidecar layout
(`warden sqlite-init` / `sqlite-run`) with several databases.

### Durability: the upload interval, and what it costs

**How writes reach Blob.** A write is acknowledged as soon as SQLite commits
it on the replica's local disk. warden then uploads the new changes to Blob in
the background, once per `WARDEN_SYNC_INTERVAL` (default `1s`). It only
uploads when something changed: a quiet second costs nothing.

**When this matters, and when it doesn't.** Almost every way a replica stops
goes through the handover: warden blocks new writes, uploads everything that is
left, and only then lets the next replica start from it. That covers

- deploying a new version (rollout),
- scaling to zero after the cool-down,
- warden's own restart when memory nears the limit,
- an ordinary stop or restart of the container.

None of these lose an acknowledged write, at any interval (measured: 0 lost
in every rollout test).

The interval only matters for a **hard crash** that skips the handover: the
node under the replica fails, or the platform kills the container without
notice. Then the writes since the last upload are lost: at most about one
interval's worth, and usually none for a light app, because between its
writes there is nothing waiting to upload. (Out-of-memory kills, the likeliest
hard crash at small sizes, are headed off by the memory caps and watchdog
above.) A replica that crashes like this comes back by itself after the lease
expires (about 15 s), from the last upload.

**What it costs.** Each upload is one Blob write operation, about $0.05 per
10,000. Uploads happen at most once per interval, and only when something
changed, so the cost depends on how *continuously* your app writes, not on how
much:

| How the app writes | Uploads in a month | Cost at `1s` |
| --- | --- | --- |
| A team's kanban board: ~3,500 writes a month, spread over the day | at most ~3,500 | about $0.02 |
| Writes every few minutes, 9 hours a day | a few thousand | a few cents |
| At least one write every second, 9 hours a day (198 h) | ~713,000 | about $3.60 |

Only the last row, an app that never stops writing (an agent logging every
step, a job queue, telemetry), gets anywhere near dollars. Changing the
interval changes that row:

| `WARDEN_SYNC_INTERVAL` | Writes lost in a hard crash, at most | Steady writing, 198 h a month |
| --- | --- | --- |
| `250ms` | about 0.25 s | about $14 |
| **`1s` (default)** | about 1 s | about $3.60 |
| `5s` | about 5 s | about $0.70 |

**Our recommendation: keep `1s`.** For most apps it costs cents, and the
only thing a longer interval buys is a cheaper bill for a constant writer, in
exchange for more loss in a rare event. If you run a constant writer and that
trade suits you (a demo, a scratch database), set `WARDEN_SYNC_INTERVAL=5s`;
if you need no loss even on a hard crash, a managed database with synchronous
replication is the better tool.

**Remove it.**

```bash
az group delete -n rg-sqliteless
```

The app registration (Entra mode) is not in the resource group; delete it with
`az ad app delete --id <client id>`.

## 7. Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| restore fails with `AuthorizationPermissionMismatch` on first deploy | role assignment still propagating | wait a few minutes, rerun `deploy.sh` |
| `401` with a token (token mode) | wrong or old token | check the Container App secret `app-token` |
| `401` in Entra mode | token for the wrong scope or tenant | apps request `api://<client id>/.default`; decode the token and compare `aud` and `iss` |
| `403` in Entra mode, or sign-in error AADSTS50105 / AADSTS501051 | no `Database.Read`/`Database.Write` role | assign one (`WRITERS`/`READERS`, or the Entra admin center) |
| explorer: `AADSTS50011` redirect URI mismatch | deployed without `EXPLORER=true` through the script, or the app's URL changed | re-run `deploy.sh` with `EXPLORER=true` |
| `403` on writes | using the read-only token | use the read-write token |
| first request times out | cold start of a large database | raise the client timeout; `MIN_REPLICAS=1`; bigger `SIZE` |
| replica restarts with storage-exceeded events | database too big for the size's ephemeral disk | larger `SIZE`, or split the database |
| writes fail: `database or disk is full (13)` | the database reached its cap (`MAX_DB_SIZE`) | larger `SIZE` (its cap is bigger), a higher `MAX_DB_SIZE` within the disk, or delete data |
| a result has `"truncated": true` | it passed the result cap (16 MiB of data at `xsmall`) | page with `limit`/`offset`, select fewer columns, or a larger `SIZE` |
| container restarts, log says `memory near the limit: handed over` | memory stayed above 90% (big results at once) | page results; larger `SIZE` if it repeats |
| new revision not ready for 15 s or more | old replica did not hand over (crashed) | it takes the lease after it expires (15 s); check the old replica's logs |
| `sqlite` exits: `set SQLITELESS_TOKEN` | deployed with `auth=token` and no `appToken` | pass a token |
