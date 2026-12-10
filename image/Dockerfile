# sqliteless: one image, three roles in a Container Apps replica.
#
#   init container:  sqlite-init   lease + restore the database from Blob
#   main container:  serve         quicSQL (Hrana + JSON over HTTP, :7775)
#   sidecar:         sqlite-run    lease, Litestream to Blob, write gate
#
# Build from the repository root:  docker build -f image/Dockerfile -t sqliteless .
# Behind a TLS-intercepting proxy, pass its CA:  --secret id=extra_ca,src=<ca.pem>
ARG BASE=gcr.io/distroless/static-debian12

FROM golang:1.26 AS build
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
WORKDIR /src/warden
COPY warden/go.mod warden/go.sum ./
RUN --mount=type=secret,id=extra_ca,required=false \
    if [ -f /run/secrets/extra_ca ]; then cat /run/secrets/extra_ca >> /etc/ssl/certs/ca-certificates.crt; fi && \
    go mod download
COPY warden/ ./
# quicSQL is pinned as a Go tool in warden/go.mod (checksums in go.sum).
RUN go build -ldflags="-s -w" -o /out/warden ./cmd/warden && \
    go build -ldflags="-s -w" -o /out/quicsql quicsql.net/cmd/quicsql

FROM ${BASE}
COPY --from=build /out/quicsql /out/warden /usr/local/bin/
WORKDIR /data
EXPOSE 7775 7790
ENTRYPOINT ["/usr/local/bin/warden"]
CMD ["serve"]
