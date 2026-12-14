#!/usr/bin/env bash
# Deploy the kanban example next to a sqliteless deployment, in the same
# resource group and Container Apps environment. Run deploy/azure/deploy.sh
# first. Untested against Azure (written without access to a subscription).
#
#   RESOURCE_GROUP=rg-sqliteless ./examples/kanban/deploy-azure.sh
#
# The image goes to GitHub Container Registry, ghcr.io/<owner>/<APP>:<TAG>,
# the same registry the sqliteless image uses. No Azure Container Registry is
# created or used.
#
# Before the first run, log in to ghcr.io with a token that can push packages
# (a PAT with write:packages, or GITHUB_TOKEN in CI). Do not paste the token
# into a shell history or a script:
#
#   echo "$GHCR_TOKEN" | docker login ghcr.io -u <github-user> --password-stdin
#
# Container Apps pulls the image without credentials, so the package must be
# public: GitHub > your profile > Packages > kanban > Package settings >
# Change visibility > Public. A private package needs a registry login on the
# Container App, which this script does not set up.
#
# Environment:
#   RESOURCE_GROUP    the sqliteless resource group (required)
#   NAME              the sqliteless NAME (default: sqliteless)
#   APP               the example's name (default: kanban)
#   GHCR_OWNER        the GitHub user or org that owns the image (default: nquandt)
#   TAG               the image tag (default: short git SHA)
#   SQLITELESS_TOKEN  set if sqliteless runs with AUTH=token; otherwise the
#                     example uses Entra: a managed identity with Database.Write
#
# The board itself has no login: anyone with its URL can use it. Put Container
# Apps authentication in front of it (Portal: the app > Authentication >
# Add identity provider > Microsoft) before you share it.
set -euo pipefail
cd "$(dirname "$0")"

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-sqliteless}
APP=${APP:-kanban}
GHCR_OWNER=${GHCR_OWNER:-nquandt}
TAG=${TAG:-$(git rev-parse --short HEAD 2>/dev/null || date +%s)}
IMAGE="ghcr.io/$GHCR_OWNER/$APP:$TAG"
GRAPH=https://graph.microsoft.com/v1.0
ROLE_WRITE_ID=5c0b8f3e-2a4d-4c61-9b7e-1d2f3a4b5c03 # Database.Write, see deploy/azure/deploy.sh

DB_FQDN=$(az containerapp show -g "$RESOURCE_GROUP" -n "ca-$NAME" --query properties.configuration.ingress.fqdn -o tsv)
DATABASE_URL="https://$DB_FQDN/app/"

# Container Apps runs linux/amd64; --platform makes the image right from a laptop on Apple Silicon.
echo "building and pushing $IMAGE"
docker buildx build --platform linux/amd64 --push -t "$IMAGE" .

# The app's own identity: signs in to the database (Entra mode). It needs no registry role.
az identity create -g "$RESOURCE_GROUP" -n "id-$APP" -o none
ID_RES=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query id -o tsv)
ID_CLIENT=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query clientId -o tsv)
ID_PRINCIPAL=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query principalId -o tsv)

ENV_VARS=(DATABASE_URL="$DATABASE_URL" AZURE_CLIENT_ID="$ID_CLIENT")
SECRETS=()
if [ -n "${SQLITELESS_TOKEN:-}" ]; then
  SECRETS=(--secrets "db-token=$SQLITELESS_TOKEN")
  ENV_VARS+=(DATABASE_TOKEN=secretref:db-token)
else
  DB_APP_ID=$(az ad app list --display-name "sqliteless-$NAME" --query "[0].appId" -o tsv)
  DB_SP=$(az ad sp show --id "$DB_APP_ID" --query id -o tsv)
  ENV_VARS+=(DATABASE_SCOPE="api://$DB_APP_ID/.default")
  echo "granting Database.Write to id-$APP"
  az rest --method POST --uri "$GRAPH/servicePrincipals/$DB_SP/appRoleAssignedTo" \
    --headers Content-Type=application/json \
    --body "{\"principalId\": \"$ID_PRINCIPAL\", \"resourceId\": \"$DB_SP\", \"appRoleId\": \"$ROLE_WRITE_ID\"}" \
    -o none 2>/dev/null || echo "(role already assigned, or you lack permission to assign it)"
fi

ARGS=(-g "$RESOURCE_GROUP" -n "ca-$APP" --image "$IMAGE"
  --set-env-vars "${ENV_VARS[@]}")
if az containerapp show -g "$RESOURCE_GROUP" -n "ca-$APP" >/dev/null 2>&1; then
  # An earlier version of this script pulled from an Azure Container Registry and
  # stored it on the app. Remove those entries (the registry itself is not touched).
  OLD_REGS=$(az containerapp show -g "$RESOURCE_GROUP" -n "ca-$APP" \
    --query "properties.configuration.registries[?ends_with(server, 'azurecr.io')].server" -o tsv)
  for OLD in $OLD_REGS; do
    echo "removing old registry entry $OLD from ca-$APP"
    az containerapp registry remove -g "$RESOURCE_GROUP" -n "ca-$APP" --server "$OLD" -o none
  done
  az containerapp update "${ARGS[@]}" -o none
else
  az containerapp create "${ARGS[@]/--set-env-vars/--env-vars}" "${SECRETS[@]}" \
    --environment "cae-$NAME" --user-assigned "$ID_RES" \
    --ingress external --target-port 8080 \
    --cpu 0.25 --memory 0.5Gi --min-replicas 0 --max-replicas 3 -o none
fi

echo "kanban: https://$(az containerapp show -g "$RESOURCE_GROUP" -n "ca-$APP" --query properties.configuration.ingress.fqdn -o tsv)/"
