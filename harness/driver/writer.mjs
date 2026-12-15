// Writes rows with increasing ids, one at a time, and logs every id the
// server acknowledged. The target is re-read from a file before each write,
// so the harness can move "traffic" from replica A to replica B the way
// Container Apps ingress does.
//
//   node writer.mjs <sqlite|pg> <target-file> <out-prefix> [interval-ms]
//
// target-file holds a base URL (sqlite: http://127.0.0.1:17775/app/) or a
// Postgres URL. Runs until SIGTERM/SIGINT, then writes <out-prefix>.acks
// (one "id ms" per line) and <out-prefix>.json (summary). AUTH_TOKEN, if set,
// is the sqlite bearer token.
import fs from "node:fs";
import { createClient } from "@libsql/client";
import pg from "pg";

const [track, targetFile, out, intervalArg] = process.argv.slice(2);
const interval = Number(intervalArg ?? 20);
const TIMEOUT = 3000;

let stopping = false;
process.on("SIGTERM", () => (stopping = true));
process.on("SIGINT", () => (stopping = true));

const acks = fs.createWriteStream(out + ".acks");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const withTimeout = (p) =>
  Promise.race([p, new Promise((_, rej) => setTimeout(() => rej(new Error("timeout")), TIMEOUT))]);

let target = "", client = null;
async function connect(t) {
  if (client) { try { await (track === "pg" ? client.end() : client.close()); } catch {} }
  client = null;
  if (track === "pg") {
    const c = new pg.Client({ connectionString: t, connectionTimeoutMillis: TIMEOUT, statement_timeout: TIMEOUT });
    c.on("error", () => {});
    await withTimeout(c.connect());
    client = c;
  } else {
    client = createClient({ url: t, authToken: process.env.AUTH_TOKEN || undefined });
  }
}

async function insert(id, at) {
  if (track === "pg") {
    await withTimeout(client.query("INSERT INTO t(id, at) VALUES ($1, $2)", [id, at]));
  } else {
    await withTimeout(client.execute({ sql: "INSERT INTO t(id, at) VALUES (?, ?)", args: [id, at] }));
  }
}

const start = Date.now();
let id = 0, ok = 0, failed = 0, lastAck = null, maxGap = 0, gapAt = null;
const errors = {};
while (!stopping) {
  const t = fs.readFileSync(targetFile, "utf8").trim();
  try {
    if (t !== target || !client) { target = t; await connect(t); }
    id++;
    const now = Date.now();
    await insert(id, new Date(now).toISOString());
    const ackAt = Date.now();
    acks.write(`${id} ${ackAt - start}\n`);
    ok++;
    if (lastAck !== null && ackAt - lastAck > maxGap) { maxGap = ackAt - lastAck; gapAt = lastAck - start; }
    lastAck = ackAt;
  } catch (e) {
    failed++;
    const k = String(e.message ?? e).slice(0, 80);
    errors[k] = (errors[k] ?? 0) + 1;
    if (track === "pg") client = null; // reconnect next time
    await sleep(100);
  }
  await sleep(interval);
}
acks.end();
const summary = { track, attempts: id, acked: ok, failed, max_gap_ms: maxGap, max_gap_at_ms: gapAt, errors };
fs.writeFileSync(out + ".json", JSON.stringify(summary));
console.log(JSON.stringify(summary));
process.exit(0);
