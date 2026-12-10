// A small kanban board on sqliteless: a few HTTP routes over three tables.
//   npm start                      file:kanban.db, no server needed
//   docker compose up --build      with sqliteless + Azurite (see compose.yaml)
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { connect, withRetry } from "./db.mjs";

const db = connect();
const PORT = Number(process.env.PORT ?? 8080);

// Schema: idempotent, run on start. A real app would use a migration tool;
// any that speaks the libSQL client (Drizzle, Kysely, ...) works the same.
async function migrate() {
  await db.batch(
    [
      `create table if not exists columns (
         id integer primary key, name text not null, position integer not null)`,
      `create table if not exists cards (
         id integer primary key,
         column_id integer not null references columns(id),
         title text not null,
         assignee text,
         position real not null,
         created_at text not null default (datetime('now')),
         updated_at text not null default (datetime('now')))`,
      `create index if not exists cards_by_column on cards(column_id, position)`,
      `create table if not exists card_events (
         id integer primary key, card_id integer not null, kind text not null,
         detail text, at text not null default (datetime('now')))`,
      `insert into columns(id, name, position)
         select 1, 'To do', 1 where not exists (select 1 from columns)
         union all select 2, 'In progress', 2 where not exists (select 1 from columns)
         union all select 3, 'Done', 3 where not exists (select 1 from columns)`,
    ],
    "write",
  );
}

async function board() {
  // One round trip for both queries.
  const [cols, cards] = await db.batch(
    [
      "select id, name from columns order by position",
      "select id, column_id, title, assignee, position, updated_at from cards order by column_id, position",
    ],
    "read",
  );
  return cols.rows.map((c) => ({
    id: c.id,
    name: c.name,
    cards: cards.rows.filter((k) => k.column_id === c.id).map((k) => ({ ...k })),
  }));
}

async function addCard({ title, assignee, column_id = 1 }) {
  if (!title?.trim()) throw new HttpError(400, "title is required");
  // Read and write in one transaction: the position is computed by SQL.
  const [res] = await db.batch(
    [
      {
        sql: `insert into cards(column_id, title, assignee, position)
              values (?, ?, ?, coalesce((select max(position) from cards where column_id = ?), 0) + 1)
              returning id`,
        args: [column_id, title.trim(), assignee ?? null, column_id],
      },
    ],
    "write",
  );
  const id = res.rows[0].id;
  await db.execute({ sql: "insert into card_events(card_id, kind, detail) values (?, 'created', ?)", args: [id, title] });
  return { id };
}

async function moveCard(id, { column_id, position, title, assignee }) {
  const rs = await db.batch(
    [
      {
        sql: `update cards set
                column_id = coalesce(?, column_id), position = coalesce(?, position),
                title = coalesce(?, title), assignee = coalesce(?, assignee),
                updated_at = datetime('now')
              where id = ?`,
        args: [column_id ?? null, position ?? null, title ?? null, assignee ?? null, id],
      },
      {
        sql: "insert into card_events(card_id, kind, detail) values (?, 'moved', ?)",
        args: [id, column_id == null ? null : `to column ${column_id}`],
      },
    ],
    "write",
  );
  if (rs[0].rowsAffected === 0) throw new HttpError(404, "no such card");
}

async function deleteCard(id) {
  await db.batch(
    [
      { sql: "delete from cards where id = ?", args: [id] },
      { sql: "insert into card_events(card_id, kind) values (?, 'deleted')", args: [id] },
    ],
    "write",
  );
}

class HttpError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

async function body(req) {
  let s = "";
  for await (const chunk of req) s += chunk;
  return s ? JSON.parse(s) : {};
}

const server = createServer(async (req, res) => {
  const send = (status, data, type = "application/json") => {
    res.writeHead(status, { "content-type": type });
    res.end(type === "application/json" ? JSON.stringify(data) : data);
  };
  try {
    const url = new URL(req.url, "http://x");
    const card = url.pathname.match(/^\/api\/cards\/(\d+)$/);
    if (req.method === "GET" && url.pathname === "/") return send(200, await readFile(new URL("./public/index.html", import.meta.url)), "text/html");
    if (req.method === "GET" && url.pathname === "/healthz") return send(200, { ok: true });
    if (req.method === "GET" && url.pathname === "/api/board") return send(200, await withRetry(board));
    if (req.method === "POST" && url.pathname === "/api/cards") return send(201, await addCard(await body(req)));
    if (req.method === "PATCH" && card) return send(200, await moveCard(Number(card[1]), await body(req)) ?? { ok: true });
    if (req.method === "DELETE" && card) return send(200, (await deleteCard(Number(card[1]))) ?? { ok: true });
    send(404, { error: "not found" });
  } catch (e) {
    console.error(e);
    send(e.status ?? 500, { error: e.message });
  }
});

await withRetry(migrate);
server.listen(PORT, () => console.log(`kanban on http://localhost:${PORT} (database: ${process.env.DATABASE_URL ?? "file:kanban.db"})`));
