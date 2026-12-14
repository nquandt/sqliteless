// Example parameters. With SQLITELESS_TOKEN set in the environment:
//   az deployment group create -g <rg> -p deploy/azure/main.bicepparam
// or use deploy/azure/deploy.sh, which deploys the image from GHCR.
using './main.bicep'

param name = 'sqliteless'
param image = 'ghcr.io/nquandt/sqliteless:<tag>'
param auth = 'token'
param explorer = false
param appToken = readEnvironmentVariable('SQLITELESS_TOKEN', '')
// auth = 'entra' instead (see deploy/azure/README.md):
// param entraClientId = '<app registration client id>'
// Role assignments (Database.Read / Database.Write) are made in Entra ID; deploy.sh does it.
param databaseName = 'app'
param size = 'xsmall'
param minReplicas = 0
