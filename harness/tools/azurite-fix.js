// Patch Azurite's extent store before it starts (harness/lib.sh runs this in
// the Azurite container unless AZURITE_FIX=0). See docs/notes/image-size.md.
//
// Bug (Azurite 3.38.0, FSExtentStore.appendExtent): when a client aborts a
// block upload, the catch closes the extent's fd and then truncates the file
// with fs.truncate(path), which reopens it "r+". The aborted request's write
// stream can still have writes queued on the old fd number; the reopen gets
// that number, and the queued writes land at offset 0 of the extent,
// overwriting the first block stored there, which belongs to another,
// committed blob. Litestream aborts uploads on every handoff that catches one
// in flight, so without this the harness sees corrupt replica files that real
// Azure Blob would never produce. Fix: let the stream finish on its fd first.
const fs = require("fs");
const f = "/opt/azurite/dist/src/common/persistence/FSExtentStore.js";
const old = `                    try {
                        appendExtent.fd = undefined;
                        await closeAsync(fd);`;
const fix = `                    try {
                        // harness fix: let the write stream's queued writes finish on this fd before closing it
                        await new Promise(r => { if (ws.writableFinished || ws.destroyed) return r(); ws.once("finish", r); ws.once("error", r); if (!ws.writableEnded) ws.end(); setTimeout(r, 5000); });
                        appendExtent.fd = undefined;
                        await closeAsync(fd);`;
const s = fs.readFileSync(f, "utf8");
if (s.includes("harness fix:")) process.exit(0);
if (s.split(old).length !== 2) {
  console.error("azurite-fix.js: FSExtentStore.js changed; update the patch (or run with AZURITE_FIX=0)");
  process.exit(1);
}
fs.writeFileSync(f, s.replace(old, fix));
console.error("azurite-fix.js: patched FSExtentStore.appendExtent abort path");
