package sqlitetrack

import (
	"errors"
	"fmt"
	"strings"
)

// StorageAccount is what Litestream's Blob client needs from an Azure Storage
// connection string: it takes an account, a key and an endpoint, not the
// string itself.
type StorageAccount struct {
	Account  string
	Key      string
	Endpoint string // blob endpoint, e.g. https://<account>.blob.core.windows.net/
}

// Azurite's well-known development account (public, documented by Microsoft).
const (
	devAccount  = "devstoreaccount1"
	devKey      = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
	devEndpoint = "http://127.0.0.1:10000/devstoreaccount1"
)

// ParseConnString reads AccountName, AccountKey and the blob endpoint from an
// Azure Storage connection string. The endpoint is BlobEndpoint when given,
// else DefaultEndpointsProtocol://AccountName.blob.EndpointSuffix/ (https and
// core.windows.net by default). UseDevelopmentStorage=true means Azurite.
// Connection strings with a SAS instead of a key are refused: Litestream
// cannot use them.
func ParseConnString(cs string) (StorageAccount, error) {
	kv := map[string]string{}
	for _, part := range strings.Split(cs, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=") // values (keys, SAS) may contain '='
		if !ok {
			return StorageAccount{}, errors.New("connection string: expected key=value pairs separated by ';'")
		}
		kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	if strings.EqualFold(kv["usedevelopmentstorage"], "true") {
		return StorageAccount{Account: devAccount, Key: devKey, Endpoint: devEndpoint}, nil
	}
	a := StorageAccount{Account: kv["accountname"], Key: kv["accountkey"], Endpoint: kv["blobendpoint"]}
	if a.Key == "" {
		if kv["sharedaccesssignature"] != "" {
			return StorageAccount{}, errors.New("connection string: SharedAccessSignature is not supported; use AccountKey (or a managed identity with AZURE_STORAGE_ACCOUNT)")
		}
		return StorageAccount{}, errors.New("connection string: AccountKey is missing")
	}
	if a.Account == "" {
		return StorageAccount{}, errors.New("connection string: AccountName is missing")
	}
	if a.Endpoint == "" {
		proto := kv["defaultendpointsprotocol"]
		if proto == "" {
			proto = "https"
		}
		suffix := kv["endpointsuffix"]
		if suffix == "" {
			suffix = "core.windows.net"
		}
		a.Endpoint = fmt.Sprintf("%s://%s.blob.%s/", proto, a.Account, suffix)
	}
	return a, nil
}
