// Checks that every acknowledged id is present on the target.
//   node verify.mjs <sqlite|pg> <target> <acks-file>
import fs from "node:fs";
import { createClient } from "@libsql/client";
import pg from "pg";

const [track, target, acksFile] = process.argv.slice(2);
const acked = fs.readFileSync(acksFile, "utf8").trim().split("\n").filter(Boolean).map((l) => {
  const [id, ms] = l.split(" ").map(Number);
  return { id, ms };
});

let ids;
if (track === "pg") {
  const c = new pg.Client({ connectionString: target });
  await c.connect();
  ids = (await c.query("SELECT id FROM t")).rows.map((r) => Number(r.id));
  await c.end();
} else {
  const c = createClient({ url: target, authToken: process.env.AUTH_TOKEN || undefined });
  ids = (await c.execute("SELECT id FROM t")).rows.map((r) => Number(r.id));
  c.close();
}
const present = new Set(ids);
const lost = acked.filter((a) => !present.has(a.id));
const ackedSet = new Set(acked.map((a) => a.id));
const extra = ids.filter((i) => !ackedSet.has(i)).length;
const res = {
  acked: acked.length,
  present: ids.length,
  lost: lost.length,
  lost_ids: lost.slice(0, 20).map((l) => l.id),
  lost_window_ms: lost.length ? lost[lost.length - 1].ms - lost[0].ms : 0,
  unacked_but_present: extra,
};
console.log(JSON.stringify(res));
