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
#   AUTH             token (default): built-in bearer tokens
#                    entra: Container Apps Easy Auth with Microsoft Entra tokens
#   SQLITELESS_TOKEN AUTH=token: read-write token; generated if unset (printed once)
#   ENTRA_CLIENT_ID  AUTH=entra: app registration for the API; created if unset
#   CALLERS          AUTH=entra: comma-separated client IDs of the managed
#                    identities/apps allowed to connect
#   SIZE             small | medium | large (default: small)
#   MIN_REPLICAS     0 (scale to zero, default) or 1
#
# Needs: az (logged in), git, openssl. AUTH=entra without ENTRA_CLIENT_ID also
# needs permission to create app registrations in Entra ID. Re-running deploys a new revision; the
# new replica takes over from the old one through the blob lease.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-sqliteless}
SIZE=${SIZE:-small}
MIN_REPLICAS=${MIN_REPLICAS:-0}
AUTH=${AUTH:-token}
case $AUTH in token|entra) ;; *) echo "AUTH must be token or entra" >&2; exit 2 ;; esac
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
AUTH_PARAMS=(auth="$AUTH")
if [ "$AUTH" = token ]; then
  if [ -z "${SQLITELESS_TOKEN:-}" ]; then
    SQLITELESS_TOKEN=$(openssl rand -hex 32)
    GENERATED=1
  fi
  AUTH_PARAMS+=(appToken="$SQLITELESS_TOKEN")
else
  if [ -z "${ENTRA_CLIENT_ID:-}" ]; then
    APP_REG="sqliteless-$NAME"
    ENTRA_CLIENT_ID=$(az ad app list --display-name "$APP_REG" --query "[0].appId" -o tsv)
    if [ -z "$ENTRA_CLIENT_ID" ]; then
      echo "creating app registration $APP_REG"
      ENTRA_CLIENT_ID=$(az ad app create --display-name "$APP_REG" \
        --sign-in-audience AzureADMyOrg --query appId -o tsv)
    fi
    # v2 tokens: issuer login.microsoftonline.com/<tenant>/v2.0, audience = client ID.
    az ad app update --id "$ENTRA_CLIENT_ID" --identifier-uris "api://$ENTRA_CLIENT_ID" \
      --set api.requestedAccessTokenVersion=2 -o none
    az ad sp show --id "$ENTRA_CLIENT_ID" >/dev/null 2>&1 || az ad sp create --id "$ENTRA_CLIENT_ID" -o none
  fi
  ids=
  for c in ${CALLERS//,/ }; do ids+="\"$c\","; done
  [ -n "$ids" ] || echo "warning: CALLERS is empty; nobody can connect until you add one" >&2
  AUTH_PARAMS+=(entraClientId="$ENTRA_CLIENT_ID" "entraAllowedClientIds=[${ids%,}]")
fi

echo "deploying"
URL=$(az deployment group create -g "$RESOURCE_GROUP" -n "sqliteless-$TAG" \
  -f deploy/azure/main.bicep \
  -p name="$NAME" image="$ACR_NAME.azurecr.io/sqliteless:$TAG" acrName="$ACR_NAME" \
     size="$SIZE" minReplicas="$MIN_REPLICAS" "${AUTH_PARAMS[@]}" \
  --query properties.outputs.url.value -o tsv)

echo
echo "url:   $URL"
if [ "$AUTH" = token ]; then
  if [ -n "$GENERATED" ]; then
    echo "token: $SQLITELESS_TOKEN"
    echo "       (generated; keep it: re-running without SQLITELESS_TOKEN rotates it)"
  fi
  echo
  echo "try:   curl -s -H \"Authorization: Bearer \$SQLITELESS_TOKEN\" ${URL}query -d '{\"sql\":\"SELECT 1\"}'"
else
  echo "scope: api://$ENTRA_CLIENT_ID/.default"
  echo "       callers get a token for this scope with their managed identity"
fi
