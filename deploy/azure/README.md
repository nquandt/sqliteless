# Deploying sqliteless to Azure Container Apps

Reference for the template and script. For a walkthrough start with
[docs/setup.md](../../docs/setup.md); for the reasoning, [docs/why.md](../../docs/why.md).

`main.bicep` creates, in one resource group:

| Resource | Notes |
| --- | --- |
| Storage account + `sqliteless` container | shared-key access **disabled**, no public blobs, TLS 1.2 |
| User-assigned identity `id-<name>` | Storage Blob Data Contributor on the account; AcrPull on the registry if `acrName` is set |
| Log Analytics workspace | Container Apps environment logs |
| Container Apps environment `cae-<name>` | Consumption plan |
| Container App `ca-<name>` | one container `sqlite` (`warden serve`: restore, gateway + quicSQL, Litestream, lease), EmptyDir `/data`, external HTTPS ingress, min 0 / max 1 replica |
| Auth config (Easy Auth) | on with `auth=entra`, off with `auth=token`; explorer files excluded when `explorer=true` |

## Deploy

Needs `az` (logged in), `git`, `openssl`.

```bash
RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

The script creates the resource group if needed, deploys the image CI published
to `ghcr.io/nquandt/sqliteless` for the current commit (`sha-<short SHA>`; nothing
is built here), generates a token if `SQLITELESS_TOKEN` is unset, deploys, and
prints the database URL and the token. Store the token; it is
only kept as a Container App secret.

Options: `NAME`, `DATABASE_NAME`, `IMAGE` (default: the GHCR image for
HEAD; e.g. `ghcr.io/nquandt/sqliteless:latest`), `TAG`, `SIZE` (`xsmall` | `small` | `medium` | `large`), `MAX_DB_SIZE`,
`MIN_REPLICAS` (`0` or `1`), `AUTH` (`token` | `entra`), `EXPLORER`
(`true`), and for Entra `WRITERS`, `READERS`, `ASSIGN_ME` and
`ENTRA_CLIENT_ID` (see [Auth](#auth)).

## Template parameters

| Parameter | Default | |
| --- | --- | --- |
| `image` | (required) | image reference, built from `image/Dockerfile` |
| `name` | `sqliteless` | resource prefix and Blob folder `db/<name>/<databaseName>` |
| `acrName` | `''` | registry in the same resource group to pull from with the identity |
| `auth` | `token` | `token` or `entra` |
| `explorer` | `false` | serve the explorer at `/_explorer/` |
| `appToken` | `''` | `auth=token`: read-write token, 16+ characters (required in that mode) |
| `readToken` | `''` | `auth=token`: optional read-only token |
| `entraClientId` | `''` | `auth=entra`: app registration representing the database API |
| `entraTenantId` | current tenant | `auth=entra`: token issuer tenant |
| `databaseName` | `app` | URL path and file name |
| `size` | `xsmall` | see below |
| `maxDatabaseSize` | the size's | database size cap, e.g. `2Gi` (see below) |
| `minReplicas` | `0` | `1` keeps a replica warm |
| `concurrentRequests` | `100` | HTTP scale rule threshold |
| `storageSku` | `Standard_LRS` | ZRS/GRS variants allowed |
| `storageAccountName` | generated | globally unique |
| `logRetentionDays` | `30` | Log Analytics retention |

Outputs: `url` (ends in `/<databaseName>/`), `storageAccount`, `containerApp`,
`fqdn`, `tokenScope` (Entra mode), `explorerUrl` (explorer on).

With `auth=entra` the template does not create the app registration or assign
roles (Bicep can't without the Microsoft Graph extension); `deploy.sh` does.

Or deploy the template directly with an image you already have:

```bash
SQLITELESS_TOKEN=... az deployment group create -g rg-sqliteless \
  -f deploy/azure/main.bicep -p deploy/azure/main.bicepparam -p image=<registry>/sqliteless:<tag>
```

**First deploy:** role assignments can take a few minutes to take effect. If
the first replica fails to restore with an authorization error, wait and
re-run the deploy (or restart the revision).

## Sizes and disk

| `SIZE` | replica | database cap (`maxDatabaseSize` default) |
| --- | --- | --- |
| xsmall (default) | 0.25 vCPU / 0.5 GiB | 512 MiB |
| small | 0.5 vCPU / 1 GiB | 1 GiB |
| medium | 1.0 / 2 GiB | 2 GiB |
| large | 2.0 / 4 GiB | 4 GiB |

The replica is one container. xsmall is the smallest Consumption size and
handles a small team's app comfortably; cold starts by size are in
[07-harness-results.md](../../docs/research/07-harness-results.md#replica-sizes).

The database is restored to the replica's EmptyDir, which counts against the
replica's ephemeral storage. The restore needs about 1× the database size
(plus WAL). Microsoft documents the EmptyDir volume but not the exact
per-size limit: community measurements put it at roughly 1, 2, 4 and 8 GiB as
vCPU grows, and a replica that goes over is evicted. The cap keeps the
database to about half of that: past it, writes that add data fail with
"database or disk is full" instead, and warden warns from 80% (logs,
`/_sqliteless/status`, the explorer). See
[Sizes and limits](../../docs/setup.md#sizes-and-limits).

- https://learn.microsoft.com/azure/container-apps/storage-mounts
- https://learn.microsoft.com/en-us/azure/container-apps/containers
- https://yeongseon.github.io/azure-container-apps-practical-guide/reference/platform-limits (community)
- https://azureossd.github.io/2025/08/26/Pod-ephemeral-storage-exceeded-with-Container-Apps

### Getting more disk than the size gives

Future directions are collected in [docs/notes/growing-storage.md](../../docs/notes/growing-storage.md).

Container Apps can't give a replica a bigger *local* disk independent of its
vCPU. The options, from least to most change:

| Option | Disk | Fixed monthly cost | Trade-off |
| --- | --- | --- | --- |
| Bigger `SIZE` (up to 4 vCPU / 8 GiB on Consumption) | about 8 GiB, community-measured | none (billed only while active) | higher per-second price while active; restore time grows with size |
| Make the database smaller | same disk, less data | none | move large values (files, blobs, JSON documents) to Blob and keep a reference ([research/04](../../docs/research/04-blob-offload.md)); `VACUUM` |
| Split into several databases | each gets its own replica and disk | none | one deployment per database; no cross-database transactions. (Several databases in one deployment, `SQLITELESS_DATABASES`, share one replica's disk, so they do not help here.) |
| **Azure Files NFS mount** for `/data` | the share size, independent of vCPU | an SSD share; the provisioned v2 minimum is 32 GiB (Microsoft quoted about $3.20/month in West US 2) | needs a custom VNet for the environment; no encryption in transit; every uncached page read and every commit goes over the network; SQLite on NFS needs testing (locking, WAL shared memory) |
| Azure Files SMB mount | the share size | none on standard (pay per GB) | not for the live database: SQLite needs byte-range locks that SMB mounts often disable (`nobrl`), and the write gate depends on them |
| Dedicated workload profile (D4 and up) | more per node, still ephemeral | billed per node while nodes run | node start is slow, so it is not really scale to zero |

The NFS mount is the only way to get a larger volume regardless of compute
size. It also changes the design for the better in one way: the file
survives scale-to-zero, so the restore could be skipped when the file on the
share is already at the position in Blob, making cold start independent of
database size. It is not built yet. It would need a VNet in the Bicep, the
share, an init path that trusts an up-to-date file, and a harness run on
NFS. Check Microsoft's current storage-mounts page for whether NFS mounts are
GA or still in preview.

- https://learn.microsoft.com/azure/container-apps/storage-mounts
- https://azureossd.github.io/2025/10/17/Setting-up-a-NFS-volume-with-Azure-Container-Apps
- https://techcommunity.microsoft.com/blog/azurestorageblog/lower-costs-and-boost-flexibility-with-azure-files-provisioned-v2/4443621

## How it behaves

- **Scale to zero.** With `minReplicas = 0` the app stops after the
  Container Apps cool-down when no HTTP requests arrive. The next request
  starts a replica: about 1.6 s to ready at 100 MB, 4.7 s at 1 GB (measured locally), plus the
  platform's own container start (image pull and scheduling, typically a few
  seconds). `MIN_REPLICAS=1` removes the cold start and costs an always-on
  replica.
- **One writer.** `maxReplicas` is 1 and must stay 1. The blob lease would
  stop a second replica from writing anyway, but it would not serve.
- **Rollouts.** Single-revision mode. The new replica breaks the lease as it
  starts; the old one fences writes, syncs, hands over, and stops. Writes
  in flight during the swap wait or fail with a retryable error; acknowledged
  writes are kept. `terminationGracePeriodSeconds` is 60 and the hand-over
  waits up to `WARDEN_DRAIN_WAIT` (45 s).
- **Health.** Readiness on `/ready` (port 7790: lease held, restore done,
  writes open); liveness on the gateway's `/_health`, with a 60 s initial
  delay and 100 s of failures allowed, because the gateway only listens once
  the restore is done (about 25 s per GiB at xsmall).
- **Crash.** If a replica dies without a hand-over, the next one waits for
  the lease to expire (15 s) and restores from the last sync (about 1 s old).

## Auth

**`auth=token`** (default). quicSQL checks static bearer tokens: `appToken`
(principal `app`, read-write including DDL) and optional `readToken`
(principal `reader`, read-only; writes get `403`). Only their SHA-256 hashes
are written to the server config. To rotate, redeploy with a new
`SQLITELESS_TOKEN`; the old token stops working when the new revision takes
over, so update callers at the same time.

**`auth=entra`**. Three checks, any of which is enough to keep a caller out:

1. Entra issues tokens for the database only to principals with a
   `Database.Read` or `Database.Write` app role (assignment required on the
   service principal; set by `deploy.sh`).
2. Easy Auth returns `401` unless the request carries an access token issued
   by `entraTenantId` (v2 issuer `https://login.microsoftonline.com/<tenant>/v2.0`)
   with audience `entraClientId` or `api://<entraClientId>`.
3. The gateway in the container validates the token again with Entra's
   signing keys and maps the role: `Database.Write` → read-write,
   `Database.Read` → read-only, none → `403`. It then calls quicSQL on
   loopback with an internal token generated at startup.

`deploy.sh` with `AUTH=entra` creates and configures the app registration
(roles, the explorer's `access_as_user` scope, v2 tokens, assignment
required), adds the explorer's redirect URI, and assigns roles from
`WRITERS`/`READERS` (and you, with `EXPLORER=true`). Apps request
`api://<client id>/.default` with their managed identity. Health probes reach
the containers directly and need no token.

**Explorer** (`explorer=true`). Served by the gateway at `/_explorer/`. Its
static files and `/_sqliteless/config` (the public sign-in settings) are
excluded from Easy Auth so the page can load before sign-in; every data call
still needs a token and a role.

## Cost

On the Consumption plan you pay for replica time only while it runs; the
monthly free grant (180,000 vCPU-s, 360,000 GiB-s, 2 million requests per
subscription) covers a `small` replica for roughly 66 hours of activity a
month. Idle costs are the Blob data (GB-month), a small number of blob
transactions, and Log Analytics ingestion; while a replica runs it also
renews the lease every 2 s and uploads changes once a second when there are
writes. Check the current prices for your region in the Azure pricing pages.

## Backups

Litestream keeps the database and its recent change history (LTX files)
under `db/<name>/<databaseName>/` in the storage account. For a standalone
copy, `GET <url>backup` returns a consistent SQLite file (the read-only token
is enough; the server needs temporary disk about the database's size):

```bash
curl -s -H "Authorization: Bearer $TOKEN" "${URL}backup" -o app.db
```

Turn on blob soft delete or versioning on the storage account if you want
protection against deleting the container itself.
