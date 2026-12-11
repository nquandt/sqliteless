#!/usr/bin/env bash
# Seed 1 GB into replica A and time every chunk (no client timeout); sample
# the container's CPU/memory each second. Usage: seedlat.sh <image-tag> <label>
S=${OUT_DIR:-/tmp/sqliteless-ab}; mkdir -p "$S"
cd /home/user/sqliteless/harness
source lib.sh
TRACK=sqlite; PA=17775
docker rm -f azurite $(docker ps -aq) >/dev/null 2>&1; docker volume prune -af >/dev/null 2>&1
azurite_up
docker tag sqliteless-sqlite:$1 sqliteless-sqlite:latest
export RUN="lat-$2-$(date +%s)"
sqlite_up ra $PA >/dev/null || { echo "up failed"; exit 1; }
curl -sf "http://127.0.0.1:$PA/app/query" -d '{"sql":"CREATE TABLE pad(id INTEGER PRIMARY KEY, b BLOB)"}' >/dev/null
( while docker inspect ra >/dev/null 2>&1; do docker stats --no-stream --format '{{.CPUPerc}} {{.MemUsage}}' ra 2>/dev/null | sed "s/^/$(date +%s%3N) /"; done ) > $S/lat-$2.stats &
sp=$!
rows=262144; i=1; : > $S/lat-$2.tsv
while [ $i -le $rows ]; do
  to=$(( i + 5999 )); [ $to -gt $rows ] && to=$rows
  t0=$(date +%s%3N)
  code=$(curl -s -o /dev/null -w '%{http_code}' -m 120 "http://127.0.0.1:$PA/app/query" -d "{\"sql\":\"WITH RECURSIVE c(x) AS (SELECT $i UNION ALL SELECT x+1 FROM c WHERE x < $to) INSERT INTO pad SELECT x, randomblob(4000) FROM c\"}")
  echo -e "$i\t$(( $(date +%s%3N) - t0 ))\t$code\t$t0" >> $S/lat-$2.tsv
  i=$(( to + 1 ))
done
docker logs ra > $S/lat-$2.log 2>&1
kill $sp 2>/dev/null
replica_rm ra; docker rm -f azurite >/dev/null 2>&1
sort -t$'\t' -k2 -n $S/lat-$2.tsv | awk -F'\t' -v l=$2 '{a[NR]=$2; if($3!=200) bad++} END{printf "%s n=%d p50=%d p90=%d p99=%d max=%d non200=%d\n", l, NR, a[int(NR*.5)], a[int(NR*.9)], a[int(NR*.99)], a[NR], bad}'
