---
name: sqliteless
description: Add a sqliteless database (scale-to-zero SQLite over HTTP, durable in Azure Blob Storage) to the user's project. Runs it locally with Docker first, wires the app to it, and optionally deploys it to Azure Container Apps. Use when the user wants SQLite for their app with sqliteless, mentions github.com/nquandt/sqliteless, or asks to bootstrap, add or deploy sqliteless.
---

# Add sqliteless to a project

sqliteless is one SQLite database served over HTTP by one container
(`ghcr.io/nquandt/sqliteless`). Locally it runs with Docker Compose next to
Azurite (a local Blob Storage); in Azure it runs on Container Apps, scales to
zero when idle, and keeps the database in Blob Storage. The app talks to it
with a libSQL client (`@libsql/client` and friends) or a plain JSON HTTP API.

Reference files (next to this file when installed; otherwise fetch them):

- `references/compose.yaml`: the local services to add
  (https://raw.githubusercontent.com/nquandt/sqliteless/main/skills/sqliteless/references/compose.yaml)
- `references/clients.md`: connection code for JS/TS, Python, C#, Go, and the JSON API
  (https://raw.githubusercontent.com/nquandt/sqliteless/main/skills/sqliteless/references/clients.md)
- `references/azure.md`: deploying to Azure and pointing the app at it
  (https://raw.githubusercontent.com/nquandt/sqliteless/main/skills/sqliteless/references/azure.md)

Work in this order and finish each step before the next. The goal of the first
pass is the user's app reading and writing its own data locally within a few
minutes. Azure is a second, separate step, only when the user asks for it.

## 1. Look at the project

Find out, without asking where you can tell from the files:

- language, framework, package manager, and how the app is started;
- whether it already has a `compose.yaml` / `docker-compose.yml`, a database,
  an ORM or migrations, and an `.env` / config pattern;
- a short database name: lowercase letters, digits, `-`, `_`, starting with a
  letter (default: the project's name, e.g. `todo`).

Check that Docker is available (`docker version` and `docker compose
version`). If it isn't, tell the user sqliteless runs locally in Docker; for
JS/TS you can still start with a local file (`DATABASE_URL=file:local.db`,
see clients.md) and switch to sqliteless later with no code changes.

Tell the user in two or three lines what you're about to add, then go ahead.

## 2. Run it locally

1. Add the two services in `references/compose.yaml` (`azurite` and
   `sqlite`) to the project's compose file, or create `compose.yaml` with
   them. Replace `todo` with the database name in all four places. Keep the
   volumes. If port 7775 is taken, map another host port (`"7785:7775"`).
2. Start it: `docker compose up -d sqlite`.
   - If pulling `ghcr.io/nquandt/sqliteless` fails (not found or denied),
     build it from source instead: in the `sqlite` service replace `image:`
     with
     `build: { context: "https://github.com/nquandt/sqliteless.git#main", dockerfile: image/Dockerfile }`
     and run `docker compose up -d --build sqlite` (takes a few minutes).
3. Wait until it answers, then check it:

   ```bash
   curl -s localhost:7775/todo/query -d '{"sql":"select 1"}'
   ```

   `{"columns":["1"],"rows":[[1]],...}` means it's up. The first start
   creates an empty database. If it doesn't answer within a minute,
   `docker compose logs sqlite` says why.
4. If the app already has a SQLite file with data the user wants to keep,
   import it once, before the app writes to sqliteless (only read, never
   changed; refused if the sqliteless database already has tables):

   ```bash
   docker compose stop sqlite
   docker compose run --rm -v "$PWD:/in:ro" sqlite import /in/<file>.db
   docker compose start sqlite
   ```

   It logs each table's row count; compare them with the file.

## 3. Connect the app

Follow `references/clients.md` for the project's language. In short:

- Configuration from the environment: `DATABASE_URL` (and `DATABASE_TOKEN`
  in Azure). Locally, from the host: `http://localhost:7775/todo/`; from
  another service in the same compose file: `http://sqlite:7775/todo/`.
- JS/TS: `@libsql/client`, `createClient({ url, authToken })`. Other
  languages: the small JSON-API helper in clients.md (no driver needed).
- Create the schema at startup with `create table if not exists ...` (or the
  project's existing migration tool, run against the same URL).
- Wrap calls in a retry for connection errors and HTTP 502/503 and use a 30 s
  timeout: in Azure the first request after idle waits for a cold start.
- Use `?` placeholders with an args array (the JSON API takes positional
  arguments only).
- If the app runs in the compose file too, add `DATABASE_URL` to its service
  and `depends_on: [sqlite]`.

Keep the change small and in the project's style: a `db` module, the schema,
and the data access the user asked for. Don't add an ORM the project doesn't
already use.

## 4. Prove it works

1. Run the app (or its tests) and create, read, update and delete real data
   through it.
2. `docker compose restart sqlite`, then read the data again: it is restored
   from (local) Blob Storage on every start, exactly as in Azure.
3. Show the user the explorer, a web UI for the database:
   http://localhost:7775/_explorer/

Then tell the user: what you added (files and services), the URL, how to
start and stop it (`docker compose up -d` / `docker compose down`; `down -v`
deletes the local data), and that Azure is one step away when they want it.

## 5. Azure (only when the user asks)

Follow `references/azure.md`. It needs the Azure CLI logged in
(`az login`) and creates billable resources (cents a month while idle, see
the repository's docs/cost-estimate.md), so confirm the subscription,
resource group and region with the user before running anything.

## Rules

- Never commit tokens or keys. Locally there is no auth
  (`SQLITELESS_OPEN=true`); Azurite's key in compose.yaml is its public
  development key, not a secret. Azure tokens go in the app's secret
  settings or an untracked `.env`.
- Don't run `docker compose down -v` or delete Azure resources without the
  user asking: they hold the data.
- One sqliteless deployment is one database with one writer, or several
  databases (`SQLITELESS_DATABASES=a,b`, each at `/<name>/` with its own
  `SQLITELESS_TOKEN_<NAME>`, lease and history; one writer each). Several app
  instances can share a database. Keep transactions short. Give each app its
  own database (separate schemas, migrations and tokens) rather than sharing
  one.
- Limits to mention when they matter: databases up to a few GB (512 MiB cap
  at the default Azure size, `xsmall`); a single result is capped (`"truncated":
  true`), so page through big tables with `limit`/`offset`; a hard crash in
  Azure can lose the last second of writes (rollouts and scale-to-zero lose
  nothing).
- More detail: https://github.com/nquandt/sqliteless (README, docs/setup.md).
