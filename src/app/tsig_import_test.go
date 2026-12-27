package app

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/ssl"
)

func TestResolveDNSUpdateTSIGFilePath(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	absolutePath := filepath.Join(t.TempDir(), "dns.conf")
	tests := []struct {
		name string
		path string
		want string
		bad  bool
	}{
		{name: "relative", path: "dns.conf", want: filepath.Join(configDir, "ssl", "dns.conf")},
		{name: "absolute", path: absolutePath, want: absolutePath},
		{name: "traversal", path: "../dns.conf", bad: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveDNSUpdateTSIGFilePath(configDir, test.path)
			if test.bad {
				if err == nil {
					t.Fatal("path traversal was accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveDNSUpdateTSIGFilePath() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("resolved path = %q, want %q", got, test.want)
			}
		})
	}
}

func TestApplyDNSUpdateTSIGFileValuesPreservesConfiguredNameserver(t *testing.T) {
	configuration := &config.ServerConfig{}
	configuration.Server.SSL.LetsEncrypt.DNSCredentials = map[string]string{
		"DNSUPDATE_NAMESERVER": "configured.example.test:5300",
		"DNSUPDATE_TSIG_KEY":   "old-key",
	}
	changed := applyDNSUpdateTSIGFileValues(configuration, ssl.DNSUpdateTSIGFileValues{
		Key: "file-key", Secret: "file-secret", Algorithm: "hmac-sha512.", Nameserver: "file.example.test:53",
	})
	wantChanged := []string{
		"ssl.letsencrypt.dns_credentials.DNSUPDATE_TSIG_ALGORITHM",
		"ssl.letsencrypt.dns_credentials.DNSUPDATE_TSIG_KEY",
		"ssl.letsencrypt.dns_credentials.DNSUPDATE_TSIG_SECRET",
	}
	if !reflect.DeepEqual(changed, wantChanged) {
		t.Fatalf("changed keys = %#v, want %#v", changed, wantChanged)
	}
	credentials := configuration.Server.SSL.LetsEncrypt.DNSCredentials
	if credentials["DNSUPDATE_NAMESERVER"] != "configured.example.test:5300" {
		t.Errorf("explicit nameserver was replaced: %q", credentials["DNSUPDATE_NAMESERVER"])
	}
	if credentials["DNSUPDATE_TSIG_KEY"] != "file-key" || credentials["DNSUPDATE_TSIG_SECRET"] != "file-secret" || credentials["DNSUPDATE_TSIG_ALGORITHM"] != "hmac-sha512." {
		t.Errorf("TSIG values = %#v", credentials)
	}
}

func TestApplyDNSUpdateTSIGFileValuesImportsCertbotNameserverWhenUnset(t *testing.T) {
	configuration := &config.ServerConfig{}
	changed := applyDNSUpdateTSIGFileValues(configuration, ssl.DNSUpdateTSIGFileValues{
		Key: "file-key", Secret: "file-secret", Algorithm: "hmac-sha256.", Nameserver: "ns.example.test:53",
	})
	credentials := configuration.Server.SSL.LetsEncrypt.DNSCredentials
	if credentials["DNSUPDATE_NAMESERVER"] != "ns.example.test:53" {
		t.Fatalf("imported nameserver = %q", credentials["DNSUPDATE_NAMESERVER"])
	}
	if len(changed) != 4 {
		t.Fatalf("changed key count = %d, want 4 (%v)", len(changed), changed)
	}
}
