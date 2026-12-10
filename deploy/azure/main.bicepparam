// Example parameters. With SQLITELESS_TOKEN set in the environment:
//   az deployment group create -g <rg> -p deploy/azure/main.bicepparam
// or use deploy/azure/deploy.sh, which also builds the image in ACR.
using './main.bicep'

param name = 'sqliteless'
param image = '<registry>.azurecr.io/sqliteless:<tag>'
param acrName = '<registry>'
param auth = 'token'
param explorer = false
param appToken = readEnvironmentVariable('SQLITELESS_TOKEN', '')
// auth = 'entra' instead (see deploy/azure/README.md):
// param entraClientId = '<app registration client id>'
// Role assignments (Database.Read / Database.Write) are made in Entra ID; deploy.sh does it.
param databaseName = 'app'
param size = 'xsmall'
param minReplicas = 0
