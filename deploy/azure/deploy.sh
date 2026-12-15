#!/usr/bin/env bash
# Deploy sqliteless from the image published to GitHub Container Registry
# (ghcr.io/nquandt/sqliteless, built by CI). Nothing is built here.
#
#   RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
#
# Environment:
#   RESOURCE_GROUP   required
#   LOCATION         required when the resource group does not exist yet
#   NAME             resource name prefix (default: sqliteless)
#   DATABASE_NAME    database name, the URL path /<name>/ (default: app)
#   DATABASES        several databases in this deployment, comma-separated, e.g.
#                    todo,notes: each at /<db>/; replaces DATABASE_NAME. With
#                    AUTH=token each gets its own token: SQLITELESS_TOKEN_<DB>
#                    (upper case, - as _), generated if unset (printed once).
#                    With AUTH=entra the roles below apply to every database.
#   IMAGE            image to deploy (default: ghcr.io/nquandt/sqliteless:sha-<short
#                    SHA of HEAD>, the image CI published for this commit), e.g.
#                    ghcr.io/nquandt/sqliteless:latest
#   TAG              deployment name suffix (default: git short SHA)
#   AUTH             token (default): built-in bearer tokens
#                    entra: Container Apps Easy Auth with Microsoft Entra tokens
#   SQLITELESS_TOKEN AUTH=token: read-write token; generated if unset (printed once)
#   ENTRA_CLIENT_ID  AUTH=entra: app registration for the API; created if unset
#   WRITERS          AUTH=entra: who gets Database.Write, comma-separated:
#                    managed identity / app client IDs, user UPNs, group IDs
#                    (CALLERS is accepted as an alias)
#   READERS          AUTH=entra: who gets Database.Read, same forms
#   ASSIGN_ME        AUTH=entra: also give you (the signed-in user) Database.Write
#                    (default: true when EXPLORER=true)
#   EXPLORER         true: serve the database explorer at /_explorer/
#   SIZE             xsmall | small | medium | large (default: xsmall)
#   MAX_DB_SIZE      database size cap, e.g. 2Gi (default: the size's, 512Mi at xsmall)
#   MIN_REPLICAS     0 (scale to zero, default) or 1
#   DATABASE_PREFIX  blob prefix of the database (default: db/<NAME>/<DATABASE_NAME>);
#                    set it to start from a `warden restore --to-prefix` copy
#   HISTORY_RETENTION how long restore history is kept in Blob, e.g. 192h (default: 24h)
#
# Needs: az (logged in), git, openssl. AUTH=entra without ENTRA_CLIENT_ID also
# needs permission to create app registrations in Entra ID. Re-running deploys a new revision; the
# new replica takes over from the old one through the blob lease.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-sqliteless}
DATABASE_NAME=${DATABASE_NAME:-app}
DATABASES=${DATABASES:-}
SIZE=${SIZE:-xsmall}
MAX_DB_SIZE=${MAX_DB_SIZE:-}
MIN_REPLICAS=${MIN_REPLICAS:-0}
DATABASE_PREFIX=${DATABASE_PREFIX:-}
HISTORY_RETENTION=${HISTORY_RETENTION:-}
AUTH=${AUTH:-token}
EXPLORER=${EXPLORER:-false}
WRITERS=${WRITERS:-${CALLERS:-}}
READERS=${READERS:-}
ASSIGN_ME=${ASSIGN_ME:-$EXPLORER}
case $AUTH in token|entra) ;; *) echo "AUTH must be token or entra" >&2; exit 2 ;; esac

GRAPH=https://graph.microsoft.com/v1.0
# Fixed IDs so re-runs update instead of duplicating (unique within the app).
SCOPE_ID=5c0b8f3e-2a4d-4c61-9b7e-1d2f3a4b5c01
ROLE_READ_ID=5c0b8f3e-2a4d-4c61-9b7e-1d2f3a4b5c02
ROLE_WRITE_ID=5c0b8f3e-2a4d-4c61-9b7e-1d2f3a4b5c03

# The app registration stands for the database: v2 tokens for api://<id>, a
# delegated scope the explorer signs in with, and the two app roles.
configure_app_registration() {
  APP_OBJECT_ID=$(az ad app show --id "$ENTRA_CLIENT_ID" --query id -o tsv)
  az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json --body "{
    \"identifierUris\": [\"api://$ENTRA_CLIENT_ID\"],
    \"api\": {\"requestedAccessTokenVersion\": 2, \"oauth2PermissionScopes\": [{
      \"id\": \"$SCOPE_ID\", \"value\": \"access_as_user\", \"type\": \"User\", \"isEnabled\": true,
      \"adminConsentDisplayName\": \"Use the database as the signed-in user\",
      \"adminConsentDescription\": \"Lets the sqliteless explorer query the database with the signed-in user's role.\",
      \"userConsentDisplayName\": \"Use the database as you\",
      \"userConsentDescription\": \"Lets the sqliteless explorer query the database with your role.\"}]},
    \"appRoles\": [
      {\"id\": \"$ROLE_READ_ID\", \"value\": \"Database.Read\", \"displayName\": \"Database reader\",
       \"description\": \"Read-only queries.\", \"allowedMemberTypes\": [\"User\", \"Application\"], \"isEnabled\": true},
      {\"id\": \"$ROLE_WRITE_ID\", \"value\": \"Database.Write\", \"displayName\": \"Database writer\",
       \"description\": \"Reads, writes and schema changes.\", \"allowedMemberTypes\": [\"User\", \"Application\"], \"isEnabled\": true}]
  }" -o none
  # The explorer is part of this app: let it use the scope without a consent prompt.
  az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json --body "{
    \"api\": {\"preAuthorizedApplications\": [{\"appId\": \"$ENTRA_CLIENT_ID\", \"delegatedPermissionIds\": [\"$SCOPE_ID\"]}]}
  }" -o none 2>/dev/null || echo "note: could not pre-authorize the explorer; users may see a one-time consent prompt" >&2
  SP_ID=$(az ad sp show --id "$ENTRA_CLIENT_ID" --query id -o tsv 2>/dev/null || az ad sp create --id "$ENTRA_CLIENT_ID" --query id -o tsv)
  # Only principals with a role assignment can get a token for the database.
  az ad sp update --id "$ENTRA_CLIENT_ID" --set appRoleAssignmentRequired=true -o none
}

# resolve <client id | UPN | object id | group> -> directory object id
resolve_principal() {
  az ad sp show --id "$1" --query id -o tsv 2>/dev/null ||
    az ad user show --id "$1" --query id -o tsv 2>/dev/null ||
    az ad group show -g "$1" --query id -o tsv 2>/dev/null
}

# assign_role <comma-separated principals> <role id> <role name>
assign_role() {
  local p id out
  for p in ${1//,/ }; do
    if ! id=$(resolve_principal "$p") || [ -z "$id" ]; then
      echo "warning: $p not found in Entra ID; skipped" >&2
      continue
    fi
    if out=$(az rest --method POST --uri "$GRAPH/servicePrincipals/$SP_ID/appRoleAssignedTo" \
      --headers Content-Type=application/json \
      --body "{\"principalId\": \"$id\", \"resourceId\": \"$SP_ID\", \"appRoleId\": \"$2\"}" -o none 2>&1); then
      echo "granted $3 to $p"
    elif grep -qi "already exists" <<<"$out"; then
      echo "$p already has $3"
    else
      echo "warning: could not grant $3 to $p: $out" >&2
    fi
  done
}
TAG=${TAG:-$(git rev-parse --short HEAD 2>/dev/null || date +%s)}

if ! az group show -n "$RESOURCE_GROUP" >/dev/null 2>&1; then
  : "${LOCATION:?set LOCATION to create resource group $RESOURCE_GROUP}"
  az group create -n "$RESOURCE_GROUP" -l "$LOCATION" -o none
fi
RG_ID=$(az group show -n "$RESOURCE_GROUP" --query id -o tsv)
IMAGE=${IMAGE:-ghcr.io/nquandt/sqliteless:sha-$(git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)}
echo "using image $IMAGE"

GENERATED=
AUTH_PARAMS=(auth="$AUTH")
DB_TOKENS=()
if [ -n "$DATABASES" ]; then
  dbs_json=$(printf '%s' "$DATABASES" | tr -d ' ' | sed 's/,/","/g')
  AUTH_PARAMS+=(databases="[\"$dbs_json\"]")
fi
if [ "$AUTH" = token ] && [ -n "$DATABASES" ]; then
  toks=
  for db in $(printf '%s' "$DATABASES" | tr ',' ' '); do
    var=SQLITELESS_TOKEN_$(printf '%s' "$db" | tr 'a-z-' 'A-Z_')
    tok=${!var:-}
    if [ -z "$tok" ]; then tok=$(openssl rand -hex 32); DB_TOKENS+=("$var=$tok"); fi
    toks="${toks:+$toks,}\"$db\":\"$tok\""
  done
  AUTH_PARAMS+=(databaseTokens="{$toks}")
elif [ "$AUTH" = token ]; then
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
  fi
  configure_app_registration
  AUTH_PARAMS+=(entraClientId="$ENTRA_CLIENT_ID")
fi
AUTH_PARAMS+=(explorer="$EXPLORER")

echo "deploying"
URL=$(az deployment group create -g "$RESOURCE_GROUP" -n "sqliteless-$TAG" \
  -f deploy/azure/main.bicep \
  -p name="$NAME" databaseName="$DATABASE_NAME" image="$IMAGE" \
     size="$SIZE" maxDatabaseSize="$MAX_DB_SIZE" minReplicas="$MIN_REPLICAS" "${AUTH_PARAMS[@]}" \
     databasePrefix="$DATABASE_PREFIX" historyRetention="$HISTORY_RETENTION" \
  --query properties.outputs.url.value -o tsv)

if [ "$AUTH" = entra ]; then
  FQDN=$(az deployment group show -g "$RESOURCE_GROUP" -n "sqliteless-$TAG" --query properties.outputs.fqdn.value -o tsv)
  if [ "$EXPLORER" = true ]; then
    az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json \
      --body "{\"spa\": {\"redirectUris\": [\"https://$FQDN/_explorer/\"]}}" -o none
  fi
  [ "$ASSIGN_ME" = true ] && WRITERS="${WRITERS:+$WRITERS,}$(az ad signed-in-user show --query id -o tsv)"
  [ -n "$WRITERS" ] && assign_role "$WRITERS" "$ROLE_WRITE_ID" Database.Write
  [ -n "$READERS" ] && assign_role "$READERS" "$ROLE_READ_ID" Database.Read
  [ -n "$WRITERS$READERS" ] || echo "warning: nobody has a role yet; set WRITERS/READERS and re-run" >&2
fi

echo
echo "url:   $URL"
if [ -n "$DATABASES" ]; then
  echo "databases: ${URL%/*/}/<db>/ for each of $DATABASES"
  for t in "${DB_TOKENS[@]}"; do
    echo "token: $t"
  done
  [ ${#DB_TOKENS[@]} = 0 ] || echo "       (generated; keep them: re-running without them rotates them)"
elif [ "$AUTH" = token ]; then
  if [ -n "$GENERATED" ]; then
    echo "token: $SQLITELESS_TOKEN"
    echo "       (generated; keep it: re-running without SQLITELESS_TOKEN rotates it)"
  fi
  echo
  echo "try:   curl -s -H \"Authorization: Bearer \$SQLITELESS_TOKEN\" ${URL}query -d '{\"sql\":\"SELECT 1\"}'"
else
  echo "scope: api://$ENTRA_CLIENT_ID/.default"
  echo "       apps get a token for this scope with their managed identity"
fi
if [ "$EXPLORER" = true ]; then echo "explorer: ${URL%/*/}/_explorer/"; fi
