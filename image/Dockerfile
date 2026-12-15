# sqliteless: one image, one container per Container Apps replica.
#
#   serve   with Blob storage configured: restore + lease, the gateway on :7775
#           (Entra tokens, explorer at /_explorer/) in front of quicSQL on
#           loopback, Litestream to Blob, write gate and handover on SIGTERM.
#
# The optional sidecar layout uses the same image: sqlite-init (init container),
# serve without storage (main), sqlite-run (sidecar).
#
# Build from the repository root:  docker build -f image/Dockerfile -t sqliteless .
# Behind a TLS-intercepting proxy, pass its CA:  --secret id=extra_ca,src=<ca.pem>
# Docker Hub rate limits: --build-arg GO_IMAGE=mirror.gcr.io/library/golang:1.26
#   --build-arg NODE_IMAGE=mirror.gcr.io/library/node:22
# Multi-arch (what CI publishes to ghcr.io/nquandt/sqliteless): the build stages
# run on the build machine and cross-compile, so arm64 needs no emulation:
#   docker buildx build --platform linux/amd64,linux/arm64 -f image/Dockerfile .
ARG BASE=gcr.io/distroless/static-debian12
ARG GO_IMAGE=golang:1.26
ARG NODE_IMAGE=node:22

# The database explorer: a static web app embedded into the warden binary.
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS explorer
WORKDIR /src/explorer
COPY explorer/package.json explorer/package-lock.json ./
RUN --mount=type=secret,id=extra_ca,required=false \
    if [ -f /run/secrets/extra_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/extra_ca; fi && \
    npm ci --no-audit --no-fund
COPY explorer/ ./
RUN mkdir -p ../warden/explorer && npm run build

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS=linux TARGETARCH
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
WORKDIR /src/warden
# quicSQL is the copy in quicsql/ (warden/go.mod's replace; quicsql/SQLITELESS.md).
COPY quicsql/ ../quicsql/
COPY warden/go.mod warden/go.sum ./
RUN --mount=type=secret,id=extra_ca,required=false \
    if [ -f /run/secrets/extra_ca ]; then cat /run/secrets/extra_ca >> /etc/ssl/certs/ca-certificates.crt; fi && \
    go mod download
COPY warden/ ./
COPY --from=explorer /src/warden/explorer/dist/ ./explorer/dist/
# One binary: build.sh builds quicSQL (the copy in quicsql/) into warden,
# which serve runs as `warden quicsql`. See docs/notes/image-size.md.
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH ./build.sh build -ldflags="-s -w" -o /out/warden ./cmd/warden

FROM ${BASE}
LABEL org.opencontainers.image.source=https://github.com/nquandt/sqliteless \
      org.opencontainers.image.description="Scale-to-zero SQLite: quicSQL + warden (Litestream to Azure Blob)"
COPY --from=build /out/warden /usr/local/bin/
WORKDIR /data
EXPOSE 7775 7790
ENTRYPOINT ["/usr/local/bin/warden"]
CMD ["serve"]
