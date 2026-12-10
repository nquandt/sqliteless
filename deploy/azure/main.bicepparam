// Example parameters. With SQLITELESS_TOKEN set in the environment:
//   az deployment group create -g <rg> -p deploy/azure/main.bicepparam
// or use deploy/azure/deploy.sh, which also builds the image in ACR.
using './main.bicep'

param name = 'sqliteless'
param image = '<registry>.azurecr.io/sqliteless:<tag>'
param acrName = '<registry>'
param appToken = readEnvironmentVariable('SQLITELESS_TOKEN')
param databaseName = 'app'
param size = 'small'
param minReplicas = 0
