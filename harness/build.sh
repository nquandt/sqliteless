#!/usr/bin/env bash
# Build host binaries and the two harness images.
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p bin certs
# Throwaway TLS cert for Azurite (Azure-style host names over HTTPS).
if [ ! -f certs/azurite.crt ]; then
  openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -keyout certs/azurite.key -out certs/azurite.crt \
    -subj "/CN=devstoreaccount1.blob.azurite" \
    -addext "subjectAltName=DNS:devstoreaccount1.blob.azurite,DNS:azurite,DNS:localhost,IP:127.0.0.1" 2>/dev/null
fi
(cd ../warden && CGO_ENABLED=0 go build -trimpath -o ../harness/bin/warden ./cmd/warden)
[ -x bin/quicsql ] || GOBIN=$PWD/bin CGO_ENABLED=0 go install quicsql.net/cmd/quicsql@v0.6.0
if [ ! -x bin/wal-g ]; then
  curl -sSL https://github.com/wal-g/wal-g/releases/download/v3.0.11/wal-g-pg-24.04-amd64.tar.gz | tar xz -C bin
  mv bin/wal-g-pg-24.04-amd64 bin/wal-g
fi
docker build -q -t sqliteless-sqlite -f images/sqlite/Dockerfile .
docker build -q -t sqliteless-pg -f images/pg/Dockerfile .
