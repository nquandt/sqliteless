// sqliteless on Azure: one SQLite database served over HTTP (Hrana + JSON)
// from a scale-to-zero Container App, durable in Azure Blob Storage.
//
//   replica = one container running `warden serve`: restore from Blob, take the
//             blob lease, serve with quicSQL behind the gateway, replicate with
//             Litestream, and on SIGTERM fence, sync and hand over
//
// Single writer: maxReplicas is fixed at 1 and revisions are single-mode. A new
// revision's replica breaks the blob lease; the old one fences, syncs, hands
// over and releases (see docs/research/07-harness-results.md).
//
// Storage access uses a user-assigned managed identity (no account keys; shared
// key access is disabled on the account).

targetScope = 'resourceGroup'

@description('Prefix for resource names. Also the database folder in Blob: db/<name>/<databaseName>.')
@minLength(3)
@maxLength(20)
param name string = 'sqliteless'

param location string = resourceGroup().location

@description('Container image, e.g. myregistry.azurecr.io/sqliteless:1.0.0 (build: image/Dockerfile).')
param image string

@description('Azure Container Registry in this resource group to pull the image from with the managed identity. Empty for a public image.')
param acrName string = ''

@description('''Who may connect.
token: quicSQL's built-in bearer tokens (appToken, readToken). Works from anywhere.
entra: Microsoft Entra ID. Container Apps built-in authentication (Easy Auth) checks
the token in front of the app, and the sqliteless gateway checks it again and maps the
app roles Database.Read / Database.Write to read-only / read-write. No shared secret.''')
@allowed(['token', 'entra'])
param auth string = 'token'

@description('Serve the database explorer web app at https://<app>/_explorer/. With auth=entra people sign in with their Entra account and need a Database.Read or Database.Write role.')
param explorer bool = false

@description('auth=token: bearer token for read-write access (principal "app"), at least 16 characters.')
@secure()
param appToken string = ''

@description('auth=token: optional bearer token for read-only access (principal "reader").')
@secure()
param readToken string = ''

@description('auth=entra: application (client) ID of the app registration that represents this database API.')
param entraClientId string = ''

@description('auth=entra: Entra tenant that issues the tokens.')
param entraTenantId string = tenant().tenantId

@description('Database name: the URL path (https://<app>/<databaseName>/) and the file name.')
param databaseName string = 'app'

@description('''Several databases in this deployment (SQLITELESS_DATABASES), e.g. ['todo', 'notes']:
each at https://<app>/<db>/, in Blob at db/<name>/<db>. Replaces databaseName, appToken and readToken.
Empty: one database (databaseName).''')
param databases array = []

@description('With databases and auth=token: the read-write token of each database, e.g. {"todo": "<token>", "notes": "<token>"}.')
@secure()
param databaseTokens object = {}

@description('''Replica size: xsmall 0.25 vCPU / 0.5 GiB, small 0.5 / 1, medium 1 / 2,
large 2 / 4. Ephemeral disk (database + recent changes) grows with vCPU: keep the
database well under it (about 4 GiB at <= 1 vCPU, 8 GiB above). See
docs/research/07-harness-results.md for cold starts by size.''')
@allowed(['xsmall', 'small', 'medium', 'large'])
param size string = 'xsmall'

@description('''Database size cap, e.g. 512Mi or 2Gi. Past it, writes that grow the database fail
("database or disk is full") instead of the replica running out of disk; warnings
start at 80%. Empty: the size's default (xsmall 512Mi, small 1Gi, medium 2Gi, large 4Gi).''')
param maxDatabaseSize string = ''

@description('''Blob prefix of the database. Empty: db/<name>/<databaseName>. Set it to start
from a copy made with `warden restore --to-prefix` (docs/setup.md, restore to a point in time).''')
param databasePrefix string = ''

@description('''How long restore history is kept in Blob (SQLITELESS_SNAPSHOT_RETENTION), e.g. 192h.
Empty: 24h. A restore reaches back at least this minus 24h; see docs/setup.md.''')
param historyRetention string = ''

@description('0 scales to zero when idle (cold start = restore from Blob). 1 keeps one replica warm.')
@allowed([0, 1])
param minReplicas int = 0

@description('Concurrent HTTP requests per replica before Container Apps would want more replicas (it never gets more than one).')
param concurrentRequests int = 100

@allowed(['Standard_LRS', 'Standard_ZRS', 'Standard_GRS', 'Standard_RAGRS', 'Standard_GZRS', 'Standard_RAGZRS'])
param storageSku string = 'Standard_LRS'

@description('Storage account name (globally unique, 3-24 lowercase letters and digits).')
@minLength(3)
@maxLength(24)
param storageAccountName string = 'st${uniqueString(resourceGroup().id, name)}'

param logRetentionDays int = 30

// vCPU / memory of the one container (valid Consumption combinations), and
// the default database size cap: about half the size's ephemeral disk
// (1, 2, 4, 8 GiB), leaving room for the WAL and recent changes.
var sizes = {
  xsmall: { cpu: json('0.25'), memory: '0.5Gi', maxDb: '512Mi' }
  small: { cpu: json('0.5'), memory: '1Gi', maxDb: '1Gi' }
  medium: { cpu: json('1.0'), memory: '2Gi', maxDb: '2Gi' }
  large: { cpu: json('2.0'), memory: '4Gi', maxDb: '4Gi' }
}
var resources = { cpu: sizes[size].cpu, memory: sizes[size].memory }
var maxDbSize = empty(maxDatabaseSize) ? sizes[size].maxDb : maxDatabaseSize

var blobContainer = 'sqliteless'
var dbPath = '/data/${databaseName}.db'
var storageBlobDataContributor = 'ba92f5b4-2d11-453d-a403-e96b0029c9fe'
var acrPull = '7f951dda-4ed3-4680-a7ca-43fe172d538d'

resource identity 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' = {
  name: 'id-${name}'
  location: location
}

resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: storageAccountName
  location: location
  kind: 'StorageV2'
  sku: { name: storageSku }
  properties: {
    accessTier: 'Hot'
    allowBlobPublicAccess: false
    allowSharedKeyAccess: false
    minimumTlsVersion: 'TLS1_2'
    supportsHttpsTrafficOnly: true
  }
}

resource blobService 'Microsoft.Storage/storageAccounts/blobServices@2023-05-01' = {
  parent: storage
  name: 'default'
}

resource container 'Microsoft.Storage/storageAccounts/blobServices/containers@2023-05-01' = {
  parent: blobService
  name: blobContainer
  properties: { publicAccess: 'None' }
}

resource blobRole 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: storage
  name: guid(storage.id, identity.id, storageBlobDataContributor)
  properties: {
    principalId: identity.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', storageBlobDataContributor)
  }
}

resource acr 'Microsoft.ContainerRegistry/registries@2023-07-01' existing = if (!empty(acrName)) {
  name: acrName
}

resource acrRole 'Microsoft.Authorization/roleAssignments@2022-04-01' = if (!empty(acrName)) {
  scope: acr
  name: guid(resourceGroup().id, acrName, identity.id, acrPull)
  properties: {
    principalId: identity.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', acrPull)
  }
}

resource logs 'Microsoft.OperationalInsights/workspaces@2023-09-01' = {
  name: 'log-${name}'
  location: location
  properties: {
    sku: { name: 'PerGB2018' }
    retentionInDays: logRetentionDays
  }
}

resource environment 'Microsoft.App/managedEnvironments@2024-03-01' = {
  name: 'cae-${name}'
  location: location
  properties: {
    appLogsConfiguration: {
      destination: 'log-analytics'
      logAnalyticsConfiguration: {
        customerId: logs.properties.customerId
        sharedKey: logs.listKeys().primarySharedKey
      }
    }
  }
}

// Storage settings: with these set, `warden serve` runs the whole replica.
var storageEnv = [
  { name: 'AZURE_STORAGE_ACCOUNT', value: storage.name }
  { name: 'AZURE_BLOB_ENDPOINT', value: storage.properties.primaryEndpoints.blob }
  { name: 'AZURE_CLIENT_ID', value: identity.properties.clientId }
  { name: 'WARDEN_CONTAINER', value: blobContainer }
  { name: 'WARDEN_PREFIX', value: empty(databasePrefix) ? 'db/${name}/${databaseName}' : databasePrefix }
  { name: 'WARDEN_DB', value: dbPath }
  // Hold the write gate for the app to exit, within the grace period below.
  { name: 'WARDEN_DRAIN_WAIT', value: '45s' }
  { name: 'SQLITELESS_SNAPSHOT_RETENTION', value: empty(historyRetention) ? '24h' : historyRetention }
]

var useTokens = auth == 'token'
var multi = !empty(databases)
var multiSecrets = [for db in databases: { name: 'token-${db}', value: databaseTokens[db] }]
var multiTokenEnv = [for db in databases: { name: 'SQLITELESS_TOKEN_${toUpper(replace(db, '-', '_'))}', secretRef: 'token-${db}' }]
var tokenSecrets = !useTokens ? [] : multi ? multiSecrets : concat(
  [{ name: 'app-token', value: appToken }],
  empty(readToken) ? [] : [{ name: 'read-token', value: readToken }]
)
var tokenEnv = !useTokens
  ? [
      { name: 'SQLITELESS_ENTRA_CLIENT_ID', value: entraClientId }
      { name: 'SQLITELESS_ENTRA_TENANT_ID', value: entraTenantId }
    ]
  : multi ? multiTokenEnv : concat(
      [{ name: 'SQLITELESS_TOKEN', secretRef: 'app-token' }],
      empty(readToken) ? [] : [{ name: 'SQLITELESS_READ_TOKEN', secretRef: 'read-token' }]
    )

var dataMount = [{ volumeName: 'data', mountPath: '/data' }]

resource app 'Microsoft.App/containerApps@2024-03-01' = {
  name: 'ca-${name}'
  location: location
  identity: {
    type: 'UserAssigned'
    userAssignedIdentities: { '${identity.id}': {} }
  }
  dependsOn: [blobRole, acrRole, container]
  properties: {
    managedEnvironmentId: environment.id
    configuration: {
      activeRevisionsMode: 'Single'
      ingress: {
        external: true
        targetPort: 7775
        transport: 'http'
        allowInsecure: false
        traffic: [{ latestRevision: true, weight: 100 }]
      }
      secrets: tokenSecrets
      registries: empty(acrName) ? [] : [{ server: acr!.properties.loginServer, identity: identity.id }]
    }
    template: {
      // On SIGTERM the container fences writes, syncs the last ones to Blob,
      // records the handover and releases the lease (WARDEN_DRAIN_WAIT).
      terminationGracePeriodSeconds: 60
      containers: [
        {
          name: 'sqlite'
          image: image
          args: ['serve']
          env: concat(storageEnv, [
            multi ? { name: 'SQLITELESS_DATABASES', value: join(databases, ',') } : { name: 'SQLITELESS_DB', value: databaseName }
            { name: 'SQLITELESS_EXPLORER', value: string(explorer) }
            { name: 'SQLITELESS_MAX_DB_SIZE', value: maxDbSize }
          ], tokenEnv)
          resources: resources
          volumeMounts: dataMount
          probes: [
            {
              // Not ready while restoring, while another replica still holds the
              // lease, or while handing over.
              type: 'Readiness'
              httpGet: { path: '/ready', port: 7790 }
              periodSeconds: 1
              failureThreshold: 2
            }
            {
              // The server only listens once the restore is done: give a large
              // database time (about 25 s per GiB at xsmall, measured).
              type: 'Liveness'
              httpGet: { path: '/_health', port: 7775 }
              initialDelaySeconds: 60
              periodSeconds: 10
              failureThreshold: 10
            }
          ]
        }
      ]
      volumes: [{ name: 'data', storageType: 'EmptyDir' }]
      scale: {
        minReplicas: minReplicas
        maxReplicas: 1
        rules: [
          {
            name: 'http'
            http: { metadata: { concurrentRequests: string(concurrentRequests) } }
          }
        ]
      }
    }
  }
}

// The explorer's static files (fixed names, see explorer/vite.config.ts) and its
// sign-in settings must load before anyone has a token.
var explorerPaths = [
  '/_explorer'
  '/_explorer/'
  '/_explorer/index.html'
  '/_explorer/assets/app.js'
  '/_explorer/assets/app.css'
  '/_explorer/icon.svg'
  '/_explorer/manifest.webmanifest'
  '/_sqliteless/config'
]

// Built-in authentication (Easy Auth): rejects requests without a valid Entra
// access token for entraClientId before they reach the replica. Who may do
// what is decided by app roles, checked by the gateway in the container and by
// Entra itself (the service principal requires a role assignment).
// Always deployed, and disabled for auth=token, so switching back from entra
// turns it off. Probes go straight to the containers and are not affected.
resource easyAuth 'Microsoft.App/containerApps/authConfigs@2024-03-01' = {
  parent: app
  name: 'current'
  properties: {
    platform: { enabled: !useTokens }
    globalValidation: {
      unauthenticatedClientAction: 'Return401'
      excludedPaths: explorer ? explorerPaths : []
    }
    identityProviders: useTokens ? {} : {
      azureActiveDirectory: {
        enabled: true
        registration: {
          clientId: entraClientId
          openIdIssuer: '${az.environment().authentication.loginEndpoint}${entraTenantId}/v2.0'
        }
        validation: {
          allowedAudiences: [entraClientId, 'api://${entraClientId}']
        }
      }
    }
  }
}

@description('Base URL for clients: libSQL (https) and the JSON API (<url>query).')
output url string = 'https://${app.properties.configuration.ingress.fqdn}/${multi ? databases[0] : databaseName}/'
output storageAccount string = storage.name
output containerApp string = app.name
@description('auth=entra: the scope apps request a token for with their managed identity.')
output tokenScope string = useTokens ? '' : 'api://${entraClientId}/.default'
@description('The explorer, when enabled.')
output explorerUrl string = explorer ? 'https://${app.properties.configuration.ingress.fqdn}/_explorer/' : ''
output fqdn string = app.properties.configuration.ingress.fqdn
