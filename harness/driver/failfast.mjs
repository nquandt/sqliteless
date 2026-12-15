// Fail fast during a handover (issue #8): constant writes, an interactive
// transaction opened before the stop, then the stop.
//
//   node failfast.mjs <url> <out-prefix> <container> [keepalive]
//
// A write is sent every 10 ms (open loop: not waiting for earlier answers). After 3 s a
// transaction opens (BEGIN IMMEDIATE) and inserts id -1; then the container
// gets `docker stop`. 1.5 s later the transaction inserts id -2 and commits.
// Writes <out-prefix>.acks ("id ms" per acknowledged write) and prints a
// summary; "pass" is true when:
//   - each write sent after the stop (from 200 ms on, until 500 ms before the
//     container is gone) got its answer within 1 s, and that answer was 503
//     (as @libsql/client reports it: SERVER_ERROR, status 503), and a raw
//     request then gets 503 with Retry-After;
//   - the transaction committed.
//
// keepalive (issue #14): no transaction; instead one more client (the web
// client, one keep-alive connection) writes one row per call in a loop with
// no retry and no pause. "pass" is true when, from the first 503 until 20 ms
// before the process exits (Docker's FinishedAt), every write of both clients
// got 503 within 1 s; the only other failures are requests sent at most 20 ms
// before the exit (residual_ms says how long), at most one of them on the
// keep-alive client; and a raw request gets 503 with Retry-After and
// Connection: close (the gateway closes the connection after it answers). Requests
// sent after the exit fail as Docker's port forward sees fit (resets).
import fs from "node:fs";
import { execFileSync, spawn } from "node:child_process";
import { createClient } from "@libsql/client";
import { createClient as createWebClient } from "@libsql/client/web";

const [url, out, container, mode] = process.argv.slice(2);
const keepalive = mode === "keepalive";
const client = createClient({ url });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const t0 = Date.now();
const now = () => Date.now() - t0;

const acks = fs.createWriteStream(out + ".acks");
const writes = []; // {start, end, outcome}
let nextId = 0, stopping = false;
let firstRefusal = null; // when the first 503 came back: the fence is closed from then on
const answered = (res) => { if (res === "http 503" && firstRefusal === null) firstRefusal = now(); };

function outcome(e) {
  const status = e?.cause?.status;
  if (status) return `http ${status}`;
  return String(e?.cause?.code ?? e?.code ?? "") + " " + String(e?.message ?? e).slice(0, 60);
}

// Open-loop load: a new write every 10 ms, whether or not earlier ones have
// answered, so a write that waits does not hold back the ones after it.
const pending = [];
async function write() {
  const id = ++nextId, start = now();
  let res = "ok";
  try {
    await client.execute({ sql: "INSERT INTO t(id, at) VALUES (?, ?)", args: [id, new Date().toISOString()] });
    acks.write(`${id} ${now()}\n`);
  } catch (e) {
    res = outcome(e);
  }
  answered(res);
  writes.push({ start, end: now(), outcome: res });
}
const load = (async () => {
  while (!stopping) {
    pending.push(write());
    await sleep(10);
  }
})();
// One client on one keep-alive connection (the web client, as in issue #14),
// writing one row per call in a loop with no retry and no pause.
const seq = []; // {start, end, outcome}
const seqClient = createWebClient({ url });
const seqLoop = (async () => {
  while (keepalive && !stopping) {
    const id = ++nextId, start = now();
    let res = "ok";
    try {
      await seqClient.execute({ sql: "INSERT INTO t(id, at) VALUES (?, ?)", args: [id, new Date().toISOString()] });
      acks.write(`${id} ${now()}\n`);
    } catch (e) {
      res = outcome(e);
    }
    answered(res);
    seq.push({ start, end: now(), outcome: res });
    if (res !== "ok" && res !== "http 503") await sleep(10); // the replica is gone
  }
})();
await sleep(3000);

// An interactive transaction, open before the stop.
const tx = keepalive ? null : await client.transaction("write");
await tx?.execute({ sql: "INSERT INTO t(id, at) VALUES (-1, 'tx')" });

const tStop = now();
const stopped = new Promise((resolve) => {
  spawn("docker", ["stop", "-t", "60", container], { stdio: "ignore" }).on("exit", () => resolve(now()));
});

// A raw request, to see the refusal's status and Retry-After header. In
// keep-alive mode as soon as the fence is closed: a stop can take only 70 ms.
if (keepalive) {
  while (firstRefusal === null && now() - tStop < 2000) await sleep(1);
} else {
  await sleep(700);
}
let probe;
{
  const s = now();
  try {
    const r = await fetch(new URL("v2/pipeline", url), {
      method: "POST", headers: { "content-type": "application/json" },
      body: JSON.stringify({ baton: null, requests: [{ type: "execute", stmt: { sql: "INSERT INTO t(id, at) VALUES (-3, 'probe')" } }, { type: "close" }] }),
    });
    probe = { status: r.status, retry_after: r.headers.get("retry-after"), connection: r.headers.get("connection"), ms: now() - s, body: (await r.text()).slice(0, 120) };
  } catch (e) {
    probe = { error: String(e.cause?.code ?? e.message), ms: now() - s };
  }
}
await sleep(800);
let txCommitted = false, txError = null, txMs = 0;
if (tx) {
  const s = now();
  try {
    await tx.execute({ sql: "INSERT INTO t(id, at) VALUES (-2, 'tx')" });
    await tx.commit();
    txCommitted = true;
  } catch (e) {
    txError = outcome(e);
  }
  txMs = now() - s;
}

const tExit = await stopped;
// When the process exited, by Docker's clock (the same host clock).
const exitedAt = Date.parse(execFileSync("docker", ["inspect", "-f", "{{.State.FinishedAt}}", container]).toString().trim()) - t0;
await sleep(500);
stopping = true;
await load;
await seqLoop;
await Promise.all(pending);
acks.end();

const window = writes.filter((w) => w.start >= tStop + 200 && w.end <= tExit - 500);
const slow = window.filter((w) => w.end - w.start > 1000);
const byOutcome = (ws) => ws.reduce((m, w) => ((m[w.outcome] = (m[w.outcome] ?? 0) + 1), m), {});
const inflight = writes.filter((w) => w.start < tStop + 200 && w.end > tStop);
const fails = (ws) => ws.filter((w) => w.outcome !== "ok" && w.outcome !== "http 503" && w.end > tStop && w.start < exitedAt + 100)
  .map((w) => [w.start - exitedAt, w.end - exitedAt, w.outcome]);
const summary = {
  writes: writes.length,
  acked: writes.filter((w) => w.outcome === "ok").length,
  stop_ms: tExit - tStop,
  after_stop: { writes: window.length, outcomes: byOutcome(window), max_ms: Math.max(0, ...window.map((w) => w.end - w.start)), over_1s: slow.length },
  in_flight_at_stop: { writes: inflight.length, outcomes: byOutcome(inflight), max_ms: Math.max(0, ...inflight.map((w) => w.end - w.start)) },
  last_ms: { outcomes: byOutcome(writes.filter((w) => w.end > tExit - 500)) },
  // other failures (not 503) by when they ended, relative to the container's exit
  other_failures_ms: writes.filter((w) => w.outcome !== "ok" && w.outcome !== "http 503" && w.end > tStop)
    .map((w) => w.end - tExit).sort((a, b) => a - b).filter((_, i, a) => i === 0 || i === a.length - 1),
  exited_ms: exitedAt - tStop,
  // failures that are not 503, ms relative to the process's exit: [sent, ended, outcome]
  load_failures: fails(writes),
  seq: { outcomes: byOutcome(seq.filter((w) => w.end > tStop && w.start < exitedAt)), failures: fails(seq) },
  probe,
  tx: { committed: txCommitted, ms: txMs, error: txError },
};
// Keep-alive mode (issue #14): until the process exits, a request gets an
// answer, not a reset; the only exception is a request still on its way when
// the gateway stops, just before the exit. residual_ms is how long before the
// exit the earliest such request was sent.
const RESIDUAL_MAX = 20;
const cut = [...writes, ...seq].filter((w) => w.start > tStop && w.start < exitedAt && w.outcome !== "ok" && w.outcome !== "http 503");
summary.residual_ms = Math.max(0, ...cut.map((w) => exitedAt - w.start));
const tight = [...writes, ...seq].filter((w) => firstRefusal !== null && w.start >= firstRefusal && w.start < exitedAt - RESIDUAL_MAX);
summary.until_exit = { from_ms: firstRefusal === null ? null : firstRefusal - tStop, writes: tight.length, outcomes: byOutcome(tight), seq_cut: cut.filter((w) => seq.includes(w)).length };
if (keepalive) summary.pass = probe.status === 503 && !!probe.retry_after && probe.connection === "close" && probe.ms < 1000 && slow.length === 0 &&
  tight.length > 0 && tight.every((w) => w.end - w.start <= 1000) && tight.every((w) => w.outcome === "http 503") && summary.until_exit.seq_cut <= 1 &&
  summary.residual_ms <= RESIDUAL_MAX;
else summary.pass = txCommitted && probe.status === 503 && !!probe.retry_after && probe.ms < 1000 && window.length > 0 && slow.length === 0 &&
  window.every((w) => w.outcome === "http 503");
console.log(JSON.stringify(summary));
client.close();
process.exit(0);
