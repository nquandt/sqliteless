#!/usr/bin/env bash
# Build the image in Azure Container Registry and deploy sqliteless.
#
#   RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
#
# Environment:
#   RESOURCE_GROUP   required
#   LOCATION         required when the resource group does not exist yet
#   NAME             resource name prefix (default: sqliteless)
#   ACR_NAME         registry to create/use (default: acr<name><hash>)
#   TAG              image tag (default: git short SHA)
#   SQLITELESS_TOKEN read-write token; generated if unset (printed once)
#   SIZE             small | medium | large (default: small)
#   MIN_REPLICAS     0 (scale to zero, default) or 1
#
# Needs: az (logged in), git, openssl. Re-running deploys a new revision; the
# new replica takes over from the old one through the blob lease.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-sqliteless}
SIZE=${SIZE:-small}
MIN_REPLICAS=${MIN_REPLICAS:-0}
TAG=${TAG:-$(git rev-parse --short HEAD 2>/dev/null || date +%s)}

if ! az group show -n "$RESOURCE_GROUP" >/dev/null 2>&1; then
  : "${LOCATION:?set LOCATION to create resource group $RESOURCE_GROUP}"
  az group create -n "$RESOURCE_GROUP" -l "$LOCATION" -o none
fi
RG_ID=$(az group show -n "$RESOURCE_GROUP" --query id -o tsv)
ACR_NAME=${ACR_NAME:-acr${NAME//[^a-z0-9]/}$(printf %s "$RG_ID" | sha256sum | cut -c1-6)}

if ! az acr show -n "$ACR_NAME" -g "$RESOURCE_GROUP" >/dev/null 2>&1; then
  echo "creating registry $ACR_NAME"
  az acr create -n "$ACR_NAME" -g "$RESOURCE_GROUP" --sku Basic -o none
fi
echo "building $ACR_NAME.azurecr.io/sqliteless:$TAG"
az acr build -r "$ACR_NAME" -t "sqliteless:$TAG" -f image/Dockerfile . -o none

GENERATED=
if [ -z "${SQLITELESS_TOKEN:-}" ]; then
  SQLITELESS_TOKEN=$(openssl rand -hex 32)
  GENERATED=1
fi

echo "deploying"
URL=$(az deployment group create -g "$RESOURCE_GROUP" -n "sqliteless-$TAG" \
  -f deploy/azure/main.bicep \
  -p name="$NAME" image="$ACR_NAME.azurecr.io/sqliteless:$TAG" acrName="$ACR_NAME" \
     appToken="$SQLITELESS_TOKEN" size="$SIZE" minReplicas="$MIN_REPLICAS" \
  --query properties.outputs.url.value -o tsv)

echo
echo "url:   $URL"
if [ -n "$GENERATED" ]; then
  echo "token: $SQLITELESS_TOKEN"
  echo "       (generated; keep it: re-running without SQLITELESS_TOKEN rotates it)"
fi
echo
echo "try:   curl -s -H \"Authorization: Bearer \$SQLITELESS_TOKEN\" ${URL}query -d '{\"sql\":\"SELECT 1\"}'"
