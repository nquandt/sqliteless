#!/usr/bin/env bash
# Build the two harness images. The SQLite track uses the product image
# (image/Dockerfile) on distroless :debug, which adds busybox for the harness.
# Behind a TLS-intercepting proxy: EXTRA_CA=/path/to/ca.pem ./build.sh
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p bin certs
# Throwaway TLS cert for Azurite (Azure-style host names over HTTPS).
if [ ! -f certs/azurite.crt ]; then
  openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -keyout certs/azurite.key -out certs/azurite.crt \
    -subj "/CN=devstoreaccount1.blob.azurite" \
    -addext "subjectAltName=DNS:devstoreaccount1.blob.azurite,DNS:azurite,DNS:localhost,IP:127.0.0.1" 2>/dev/null
fi
# The Postgres track needs the pg-* commands, which the product build leaves out.
(cd ../warden && CGO_ENABLED=0 go build -trimpath -tags pg -o ../harness/bin/warden ./cmd/warden)
if [ ! -x bin/wal-g ]; then
  curl -sSL https://github.com/wal-g/wal-g/releases/download/v3.0.11/wal-g-pg-24.04-amd64.tar.gz | tar xz -C bin
  mv bin/wal-g-pg-24.04-amd64 bin/wal-g
fi
docker build -q ${EXTRA_CA:+--secret id=extra_ca,src=$EXTRA_CA} \
  ${GO_IMAGE:+--build-arg GO_IMAGE=$GO_IMAGE} ${NODE_IMAGE:+--build-arg NODE_IMAGE=$NODE_IMAGE} \
  --build-arg BASE=gcr.io/distroless/static-debian12:debug -t sqliteless-sqlite -f ../image/Dockerfile ..
docker build -q -t sqliteless-pg -f images/pg/Dockerfile .
