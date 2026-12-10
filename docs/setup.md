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

This starts four containers from one image, the same roles a replica has in
Azure:

| Service | Azure equivalent | Does |
| --- | --- | --- |
| `azurite` | Blob Storage | local blob emulator |
| `restore` | init container | takes the lease, restores `/data/app.db` from Blob, exits |
| `sqlite` | main container | quicSQL on `localhost:7775`, database `app` |
| `warden` | sidecar | keeps the lease, streams changes to Blob, hands over on stop |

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

quicSQL's own auth is static bearer tokens; it cannot validate Entra ID
(JWT) tokens. So there are two modes, picked with `AUTH`:

| | `token` (default) | `entra` (Easy Auth) |
| --- | --- | --- |
| Who checks | quicSQL, inside the container | Container Apps built-in authentication, before the container |
| Credential | a long random string you store | the caller's managed identity; no secret anywhere |
| Callers | anything with the token: Azure, other clouds, laptops, CI | Azure resources with a managed identity, or Entra app registrations |
| Read-only callers | yes (`readToken`) | no, every allowed caller is read-write |
| Rotation | redeploy with a new token, update callers | nothing to rotate; add or remove caller IDs |
| Client code | `authToken: "..."` | fetch a token (cached, about 1 h) and send it as the bearer |
| Same locally | yes | no (local stays token/open) |
| Needs Entra rights | no | to create the app registration (once) |

Use `entra` when every caller runs in Azure with a managed identity: there
is no secret to leak or rotate. Use `token` for anything else, or when you
want a read-only credential.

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

1. The resource group and a Basic container registry are created if missing.
2. `az acr build` builds `image/Dockerfile` in the registry (no local Docker
   needed).
3. A 64-character token is generated (or `SQLITELESS_TOKEN` is used).
4. `main.bicep` deploys a storage account (shared keys off), a managed
   identity with Blob and registry access, a Log Analytics workspace, a
   Container Apps environment, and the app.
5. The script prints the URL (`https://ca-sqliteless.<env>.<region>.azurecontainerapps.io/app/`)
   and the token. **Save the token**: it exists only as a Container App
   secret afterwards.

Check it:

```bash
curl -s -H "Authorization: Bearer $SQLITELESS_TOKEN" "${URL}query" -d '{"sql":"select 1"}'
```

The first call after deploy or idle takes a few seconds (cold start). If it
fails with a storage authorization error in the `restore` container, the role
assignment was still propagating: wait a few minutes and run the script
again.

Options: `NAME` (resource prefix, also the Blob folder), `SIZE`
(`small`/`medium`/`large`), `MIN_REPLICAS` (`0` scale to zero, `1` always
warm), `TAG`, `ACR_NAME`. A read-only token is a template parameter
(`readToken`); pass it with `az deployment group create` (see the deploy
README).

## 4. Deploy with Entra ID (Easy Auth)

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
AUTH=entra CALLERS=<client id>[,<client id>...] \
  RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

In addition to the token deployment, the script:

1. Creates an app registration `sqliteless-<NAME>` that stands for the
   database API (skipped if `ENTRA_CLIENT_ID` is set or it already exists),
   with identifier URI `api://<client id>`, v2 access tokens, and a service
   principal so tokens can be issued for it. This needs permission to create
   app registrations (by default every user can, unless your tenant turned it
   off; otherwise ask an admin to create it and pass `ENTRA_CLIENT_ID`).
2. Deploys the app with quicSQL's own auth off and Container Apps
   authentication on:
   - requests without a valid token get `401` before they reach the container;
   - the token must be issued by your tenant for `api://<client id>`;
   - its caller (`appid`/`azp` claim) must be in `CALLERS`. With an empty
     `CALLERS` nobody gets in (the template fails closed rather than
     admitting every app in the tenant).
3. Prints the scope callers ask for: `api://<client id>/.default`.

To add or remove a caller later, run the script again with the new `CALLERS`
(and the same `ENTRA_CLIENT_ID`). Switching back to `AUTH=token` turns Easy
Auth off again.

### 4.3 Calling it yourself

Your own `az login` is not a managed identity. Options, safest first:

- Run ad-hoc queries from a caller that has an identity (a job, a
  Container Apps console).
- Create an app registration for yourself, add its client ID to `CALLERS`,
  and sign in as it (`az login --service-principal`).
- Deploy a second, token-mode database for development.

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
  retry `502`/`503`/connection errors with backoff; during a rollout
  hand-over, writes pause for up to a few seconds.
- **Short transactions.** There is one writer connection. Prefer single
  statements or `batch`; avoid holding interactive transactions across
  network calls.
- **Many app replicas, one database.** Scale your app freely; it is the
  database that stays at one replica.
- **Migrations.** Run them from your app's startup or a job, as for any SQLite
  database (`create table if not exists`, or your migration tool over the
  libSQL client).

## 6. Operate it

**Deploy a new version.** Run `deploy.sh` again (new `TAG`). The new replica's
init container breaks the blob lease; the old replica stops taking writes,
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
free disk about the size of the database. Turn on blob soft delete or
versioning on the storage account to protect against deleting the container.

**Logs.** Logs go to the Log Analytics workspace `log-<name>`:

```kusto
ContainerAppConsoleLogs_CL
| where ContainerAppName_s == "ca-sqliteless"
| project TimeGenerated, ContainerName_s, Log_s
| order by TimeGenerated desc
```

`restore` logs the restore time and size, `warden` logs lease events and
hand-overs (`handed over … total_ms=…`).

**Rotate the token (token mode).** Redeploy with a new `SQLITELESS_TOKEN`.
The old token stops working when the new revision takes over, so update
callers at the same time.

**Size.** The restored database lives on the replica's ephemeral disk. Keep it
well under the size's limit (see the deploy README); pick `medium` or `large`
beyond about 1 GB. Past a few GB, split into several databases (one
deployment each, different `NAME`).

**Remove it.**

```bash
az group delete -n rg-sqliteless
```

The app registration (Entra mode) is not in the resource group; delete it with
`az ad app delete --id <client id>`.

## 7. Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| `restore` fails with `AuthorizationPermissionMismatch` on first deploy | role assignment still propagating | wait a few minutes, rerun `deploy.sh` |
| `401` with a token (token mode) | wrong or old token | check the Container App secret `app-token` |
| `401` in Entra mode | token for the wrong scope, wrong tenant, or caller not in `CALLERS` | request `api://<client id>/.default`; decode the token and compare `aud`, `iss`, `azp`/`appid` |
| `403` on writes | using the read-only token | use the read-write token |
| first request times out | cold start of a large database | raise the client timeout; `MIN_REPLICAS=1`; bigger `SIZE` |
| replica restarts with storage-exceeded events | database too big for the size's ephemeral disk | larger `SIZE`, or split the database |
| new revision stuck in `restore` | old replica did not hand over (crashed) | it takes the lease after it expires (15 s); check `warden` logs |
| `sqlite` exits: `set SQLITELESS_TOKEN` | deployed with `auth=token` and no `appToken` | pass a token |
