#!/usr/bin/env bash
# Deploy the kanban example next to a sqliteless deployment, in the same
# resource group and Container Apps environment. Run deploy/azure/deploy.sh
# first. Untested against Azure (written without access to a subscription).
#
#   RESOURCE_GROUP=rg-sqliteless ./examples/kanban/deploy-azure.sh
#
# Environment:
#   RESOURCE_GROUP    the sqliteless resource group (required)
#   NAME              the sqliteless NAME (default: sqliteless)
#   APP               the example's name (default: kanban)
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
TAG=${TAG:-$(git rev-parse --short HEAD 2>/dev/null || date +%s)}
GRAPH=https://graph.microsoft.com/v1.0
ROLE_WRITE_ID=5c0b8f3e-2a4d-4c61-9b7e-1d2f3a4b5c03 # Database.Write, see deploy/azure/deploy.sh

ACR=$(az acr list -g "$RESOURCE_GROUP" --query "[0].name" -o tsv)
DB_FQDN=$(az containerapp show -g "$RESOURCE_GROUP" -n "ca-$NAME" --query properties.configuration.ingress.fqdn -o tsv)
DATABASE_URL="https://$DB_FQDN/app/"

echo "building $ACR.azurecr.io/$APP:$TAG"
az acr build -r "$ACR" -t "$APP:$TAG" . -o none

# The app's own identity: pulls the image, and (Entra mode) signs in to the database.
az identity create -g "$RESOURCE_GROUP" -n "id-$APP" -o none
ID_RES=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query id -o tsv)
ID_CLIENT=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query clientId -o tsv)
ID_PRINCIPAL=$(az identity show -g "$RESOURCE_GROUP" -n "id-$APP" --query principalId -o tsv)
az role assignment create --assignee-object-id "$ID_PRINCIPAL" --assignee-principal-type ServicePrincipal \
  --role AcrPull --scope "$(az acr show -n "$ACR" --query id -o tsv)" -o none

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

ARGS=(-g "$RESOURCE_GROUP" -n "ca-$APP" --image "$ACR.azurecr.io/$APP:$TAG"
  --set-env-vars "${ENV_VARS[@]}")
if az containerapp show -g "$RESOURCE_GROUP" -n "ca-$APP" >/dev/null 2>&1; then
  az containerapp update "${ARGS[@]}" -o none
else
  az containerapp create "${ARGS[@]/--set-env-vars/--env-vars}" "${SECRETS[@]}" \
    --environment "cae-$NAME" --user-assigned "$ID_RES" \
    --registry-server "$ACR.azurecr.io" --registry-identity "$ID_RES" \
    --ingress external --target-port 8080 \
    --cpu 0.25 --memory 0.5Gi --min-replicas 0 --max-replicas 3 -o none
fi

echo "kanban: https://$(az containerapp show -g "$RESOURCE_GROUP" -n "ca-$APP" --query properties.configuration.ingress.fqdn -o tsv)/"
