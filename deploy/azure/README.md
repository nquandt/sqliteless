# Deploying sqliteless to Azure Container Apps

`main.bicep` creates, in one resource group:

| Resource | Notes |
| --- | --- |
| Storage account + `sqliteless` container | shared-key access **disabled**, no public blobs, TLS 1.2 |
| User-assigned identity `id-<name>` | Storage Blob Data Contributor on the account; AcrPull on the registry if `acrName` is set |
| Log Analytics workspace | Container Apps environment logs |
| Container Apps environment `cae-<name>` | Consumption plan |
| Container App `ca-<name>` | init `restore` + main `sqlite` + sidecar `warden`, EmptyDir `/data`, external HTTPS ingress, min 0 / max 1 replica |

## Deploy

Needs `az` (logged in), `git`, `openssl`.

```bash
RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

The script creates the resource group and a Basic ACR if needed, builds the
image with `az acr build`, generates a token if `SQLITELESS_TOKEN` is unset,
deploys, and prints the database URL and the token. Store the token; it is
only kept as a Container App secret.

Options: `NAME`, `ACR_NAME`, `TAG`, `SIZE` (`small` | `medium` | `large`),
`MIN_REPLICAS` (`0` or `1`).

Or deploy the template directly with an image you already have:

```bash
SQLITELESS_TOKEN=... az deployment group create -g rg-sqliteless \
  -f deploy/azure/main.bicep -p deploy/azure/main.bicepparam -p image=<registry>/sqliteless:<tag>
```

**First deploy:** role assignments can take a few minutes to take effect. If
the first replica fails in `restore` with an authorization error, wait and
re-run the deploy (or restart the revision).

## Sizes and disk

| `SIZE` | main | + sidecar | replica total |
| --- | --- | --- | --- |
| small | 0.5 vCPU / 1 GiB | 0.25 / 0.5 GiB | 0.75 vCPU / 1.5 GiB |
| medium | 1.0 / 2 GiB | 0.25 / 0.5 GiB | 1.25 / 2.5 GiB |
| large | 1.75 / 3.5 GiB | 0.25 / 0.5 GiB | 2.0 / 4 GiB |

The init container gets the main container's size; every combination is a
valid Consumption-plan total.

The database is restored to the replica's EmptyDir, which counts against the
replica's ephemeral storage. The restore needs about 1× the database size
(plus WAL). Microsoft documents the EmptyDir volume but not the exact
per-size limit: community measurements put it at roughly 1, 2, 4 and 8 GiB as
vCPU grows, and a replica that goes over is evicted. Leave headroom: under
about 1 GB on `small`, a few GB on `large`.

- https://learn.microsoft.com/azure/container-apps/storage-mounts
- https://learn.microsoft.com/en-us/azure/container-apps/containers
- https://yeongseon.github.io/azure-container-apps-practical-guide/reference/platform-limits (community)
- https://azureossd.github.io/2025/08/26/Pod-ephemeral-storage-exceeded-with-Container-Apps

## How it behaves

- **Scale to zero.** With `minReplicas = 0` the app stops after the
  Container Apps cool-down when no HTTP requests arrive. The next request
  starts a replica: about 1.6 s to ready at 100 MB, 4.7 s at 1 GB (measured locally), plus the
  platform's own container start (image pull and scheduling, typically a few
  seconds). `MIN_REPLICAS=1` removes the cold start and costs an always-on
  replica.
- **One writer.** `maxReplicas` is 1 and must stay 1. The blob lease would
  stop a second replica from writing anyway, but it would not serve.
- **Rollouts.** Single-revision mode. The new replica's init container breaks
  the lease; the old one fences writes, syncs, hands over, and stops. Writes
  in flight during the swap wait or fail with a retryable error; acknowledged
  writes are kept. `terminationGracePeriodSeconds` is 60 and the hand-over
  waits up to `WARDEN_DRAIN_WAIT` (45 s).
- **Health.** Startup and liveness probes on quicSQL `/_health`; readiness on
  the warden `/ready` (lease held, restore done, writes open).
- **Crash.** If a replica dies without a hand-over, the next one waits for
  the lease to expire (15 s) and restores from the last sync (about 1 s old).

## Tokens

`appToken` is read-write (DDL included); `readToken` is optional and
read-only. To rotate, re-deploy with a new `SQLITELESS_TOKEN`: the new
revision takes over and the old token stops working at the hand-over, so
update clients at the same time (or expect a short burst of 401s).

## Cost

On the Consumption plan you pay for replica time only while it runs; the
monthly free grant (180,000 vCPU-s, 360,000 GiB-s, 2 million requests per
subscription) covers a `small` replica for roughly 66 hours of activity a
month. Idle costs are the Blob data (GB-month), a small number of blob
transactions, and Log Analytics ingestion; while a replica runs it also
renews the lease every 2 s and uploads changes once a second when there are
writes. Check the current prices for your region in the Azure pricing pages.

## Backups

Litestream keeps the change history (LTX files) under `db/<name>/<db>/` in
the storage account, and compacts it in the background. There is no
download command yet. Turn on blob soft delete or versioning on the storage
account if you want protection against deleting the container itself.
