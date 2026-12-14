// SQLite errors reach the client through `execute` and `batch` (issue #11).
//
//   node errors.mjs <url>
//
// A schema setup that runs again must see the real SQLite message and code to
// tell a harmless repeat ("duplicate column name") from a real failure.
// quicSQL hides the error of a Hrana `sequence` (executeMultiple) as "internal
// error", so the docs tell apps to use execute or batch; this pins that those
// two keep working. executeMultiple is only reported, not checked.
import { createClient } from "@libsql/client";

const [url] = process.argv.slice(2);
const c = createClient({ url });
const tag = `e${Date.now()}`;

async function err(fn) {
  try {
    await fn();
    return null;
  } catch (e) {
    return { message: e.message, code: e.code ?? null };
  }
}
const checks = {};
const ok = (name, e, want) =>
  (checks[name] = { ...e, pass: !!e && e.message.includes(want) && /^SQLITE_/.test(e.code ?? "") });

await c.execute(`CREATE TABLE ${tag} (a)`);
await c.execute(`ALTER TABLE ${tag} ADD COLUMN b`);
ok("execute", await err(() => c.execute(`ALTER TABLE ${tag} ADD COLUMN b`)), "duplicate column name: b");

const steps = [`CREATE TABLE ${tag}_b (a)`, `ALTER TABLE ${tag}_b ADD COLUMN b`];
await c.batch(steps, "write");
ok("batch", await err(() => c.batch(steps, "write")), "already exists");

// constraint errors carry the extended code
await c.execute(`CREATE TABLE ${tag}_u (a UNIQUE)`);
await c.execute(`INSERT INTO ${tag}_u VALUES (1)`);
ok("constraint", await err(() => c.execute(`INSERT INTO ${tag}_u VALUES (1)`)), "UNIQUE constraint failed");
checks.constraint.pass &&= checks.constraint.code === "SQLITE_CONSTRAINT_UNIQUE";

// executeMultiple (Hrana sequence): report what the client sees today.
const seq = `CREATE TABLE ${tag}_s (a); ALTER TABLE ${tag}_s ADD COLUMN b;`;
await c.executeMultiple(seq);
const seqErr = await err(() => c.executeMultiple(seq));

const pass = Object.values(checks).every((x) => x.pass);
console.log(JSON.stringify({ pass, ...checks, executeMultiple: seqErr }));
c.close();
