# Notes: if a database outgrows the replica's disk

Not researched or built; a list of directions to explore when a database gets
close to the disk a replica has. Today the whole database is restored to the
replica's ephemeral disk (EmptyDir), whose size grows with the replica's vCPU
(about 8 GiB at the top Consumption size, by community measurement; Microsoft
doesn't publish the numbers). See also the table in
[deploy/azure/README.md](../../deploy/azure/README.md#getting-more-disk-than-the-size-gives).

## Options, roughly cheapest first

1. **Bigger `SIZE`.** Up to 4 vCPU / 8 GiB on Consumption. No design change;
   costs more per active second, and restore time grows with size.
2. **Make the database smaller.** Move large values (attachments, documents,
   big JSON) to Blob and keep references
   ([research/04](../research/04-blob-offload.md)); `VACUUM`; prune history
   tables.
3. **Split databases.** One deployment per database (per tenant, per
   project, per year). Each gets its own disk and its own cold start. No
   cross-database transactions.
4. **Azure Files over NFS for `/data`.** The only way to get a volume larger
   than the size allows. To explore:
   - needs a custom VNet on the Container Apps environment and an SSD file
     share (a small fixed monthly cost; the provisioned v2 minimum was 32 GiB);
     check whether NFS mounts are GA;
   - SQLite on NFS: byte-range locking and the WAL's shared memory with
     quicSQL and the warden gate in separate containers; latency per
     uncached page read and per commit;
   - the file survives scale-to-zero, so the init container could skip the
     restore when the file is already at the position in Blob: cold start
     would stop growing with database size;
   - keep Litestream to Blob for backups and point-in-time history.
5. **Disk as a cache (bigger change).** A SQLite VFS, or a Litestream-backed
   read path, that fetches pages from Blob on demand and keeps only hot pages
   locally. Cold start and disk become independent of size, at the cost of
   first-read latency. Litestream's read-only VFS is a starting point.
6. **Dedicated workload profiles.** More disk per node, still ephemeral;
   nodes start slowly, so not really scale to zero.
7. **Graduate.** Past what one SQLite writer should hold, move to a managed
   server (`sqlite3 .dump` or a migration tool).

## Related cost and size knobs

- A smaller replica (0.25 vCPU for the server + 0.25 for the sidecar) halves
  the compute cost for small databases; untested for restore speed.
- Merging the sidecar into the main process would allow a 0.25 vCPU replica.
- The lease renewal interval (2 s) drives most blob transactions while a
  replica runs; 5 s would cut them by 60%.
