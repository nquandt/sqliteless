# Deploying sqliteless to Azure

What gets created, in one resource group: a storage account (the database
lives there), a Container Apps environment and app (serves it, scales to zero
when idle), a managed identity, and a Log Analytics workspace. Idle, it costs
cents a month; active time at the default size (`xsmall`, 0.25 vCPU) mostly
fits in the Container Apps free grant. Details: docs/cost-estimate.md in the
repository.

## Before running anything

1. The Azure CLI is installed and logged in: `az account show`. If not, ask
   the user to run `az login` (it opens a browser).
2. Confirm with the user, showing the values you'll use:
   - the subscription (`az account show --query name -o tsv`);
   - the resource group name (default `rg-<project>`, new or existing);
   - the region (e.g. `eastus`, `westeurope`);
   - the name prefix `NAME` (3-20 lowercase letters, digits and `-`; default
     the project name) and the database name (same as locally).
3. The deploy script needs bash, git and openssl. On Windows, run it in WSL
   or Git Bash.

## Deploy

```bash
git clone --depth 1 https://github.com/nquandt/sqliteless "${TMPDIR:-/tmp}/sqliteless"
cd "${TMPDIR:-/tmp}/sqliteless"
RESOURCE_GROUP=rg-todo LOCATION=eastus NAME=todo DATABASE_NAME=todo \
  IMAGE=ghcr.io/nquandt/sqliteless:latest \
  ./deploy/azure/deploy.sh
```

- `IMAGE` uses the published image: no container registry, no build. Without
  it the script creates a registry (about $5 a month) and builds the image
  there, which is also the fallback if the published image can't be pulled.
- It takes a few minutes and ends with:

  ```text
  url:   https://ca-todo.<id>.<region>.azurecontainerapps.io/todo/
  token: <64 hex characters>
  ```

The token is shown once. Put it straight into the app's secret configuration
(or an untracked `.env` for local runs against Azure) as `DATABASE_TOKEN`, and
the URL as `DATABASE_URL`. Don't paste it into tracked files or commit it.

**Re-running the script rotates the token** unless you pass the current one:
`SQLITELESS_TOKEN=<token> ./deploy/azure/deploy.sh` (same other variables).

Check it (the first request after deploy or idle takes a few seconds):

```bash
curl -s -H "Authorization: Bearer $DATABASE_TOKEN" "${DATABASE_URL}query" -d '{"sql":"select 1"}'
```

## Point the app at it

- The app's code doesn't change: only `DATABASE_URL` and `DATABASE_TOKEN`.
- The Azure database starts empty; the app's startup schema creates the
  tables. To bring an existing SQLite file in (the local database, or one
  restored from the app's own Litestream replica), use `warden import` once,
  with the app stopped: see "Move an existing SQLite database in" in
  docs/setup.md, section 6. Shared-key access is off, so it runs on the
  user's machine signed in with `az login` (Storage Blob Data Contributor
  on the storage account).
- Hosting the app itself is up to the user (Container Apps, App Service,
  Static Web Apps + API, anywhere with HTTPS out). On Container Apps, store
  the token as a secret and reference it from the `DATABASE_TOKEN` env var.
  `examples/kanban/deploy-azure.sh` in the repository is an example.

## Options worth knowing

| Variable | What it does |
| --- | --- |
| `EXPLORER=true` | the database explorer at `https://<app>/_explorer/` (sign in with the token) |
| `SIZE=small` | 0.5 vCPU / 1 GiB, database cap 1 GiB (default `xsmall`: 0.25 / 0.5 GiB, 512 MiB) |
| `MIN_REPLICAS=1` | always warm, no cold start, billed all the time |
| `AUTH=entra` | Microsoft Entra ID tokens and app roles instead of a shared token; apps use their managed identity (`WRITERS=<client id>`). See docs/setup.md, section 4 |
| `HISTORY_RETENTION=192h` | how long Blob keeps the restore history (default `24h`, which just after the daily snapshot reaches back almost nothing); a restore reaches back this minus 24 h |
| `DATABASES=todo,notes` | several databases in one deployment (one per app), each at `https://<app>/<db>/` with its own token (`SQLITELESS_TOKEN_<DB>`, generated and printed once if unset); pass them all again on a re-run. See "Several databases in one deployment" in docs/setup.md |
| `DATABASE_PREFIX=db/<name>/app-r1` | start from a copy made with `warden restore --to-prefix`; keep it set on later deploys |

To go back to an earlier state (a bad write or migration), use
`warden restore` in the app's container; it never touches the live database.
See "Restore to a point in time" in docs/setup.md, section 6. `GET <url>backup`
gives a copy of the current state only.

To update sqliteless later, re-run with a pinned image tag (for example
`IMAGE=ghcr.io/nquandt/sqliteless:sha-1a2b3c4`): re-running with the same
`latest` string doesn't pull a newer image.

## Remove it (only when the user asks)

```bash
az group delete -n rg-todo
```

This deletes the database too. If they might want the data, download a copy
first: `curl -s -H "Authorization: Bearer $DATABASE_TOKEN" "${DATABASE_URL}backup" -o todo.db`.
