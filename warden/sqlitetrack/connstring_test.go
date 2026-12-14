package sqlitetrack

import (
	"strings"
	"testing"
)

func TestParseConnString(t *testing.T) {
	const key = "a2V5LWJ5dGVz+/="
	cases := []struct {
		name, cs string
		want     StorageAccount
	}{
		{"azure, suffix", "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=" + key + ";EndpointSuffix=core.windows.net",
			StorageAccount{"acct", key, "https://acct.blob.core.windows.net/"}},
		{"defaults, odd case and spaces", " accountname=acct ; ACCOUNTKEY=" + key + ";",
			StorageAccount{"acct", key, "https://acct.blob.core.windows.net/"}},
		{"sovereign suffix", "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=" + key + ";EndpointSuffix=core.chinacloudapi.cn",
			StorageAccount{"acct", key, "https://acct.blob.core.chinacloudapi.cn/"}},
		{"blob endpoint wins", "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=" + key + ";BlobEndpoint=http://azurite:10000/devstoreaccount1;",
			StorageAccount{"devstoreaccount1", key, "http://azurite:10000/devstoreaccount1"}},
		{"development storage", "UseDevelopmentStorage=true",
			StorageAccount{devAccount, devKey, devEndpoint}},
	}
	for _, c := range cases {
		got, err := ParseConnString(c.cs)
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
	for _, bad := range []string{
		"AccountName=acct;SharedAccessSignature=sv=2020&sig=x",
		"AccountName=acct",
		"AccountKey=" + key,
		"not a connection string",
	} {
		if _, err := ParseConnString(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		} else if strings.Contains(err.Error(), key) {
			t.Errorf("%q: error leaks the key: %v", bad, err)
		}
	}
}
