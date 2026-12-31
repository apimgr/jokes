package app

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/ssl"
)

func resolveDNSUpdateTSIGFilePath(configDir, configuredPath string) (string, error) {
	path, err := paths.SafeDirPath(configuredPath)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(configDir, "ssl", path)
	}
	return path, nil
}

func applyDNSUpdateTSIGFileValues(configuration *config.ServerConfig, imported ssl.DNSUpdateTSIGFileValues) []string {
	if configuration == nil {
		return nil
	}
	credentials := configuration.Server.SSL.LetsEncrypt.DNSCredentials
	if credentials == nil {
		credentials = make(map[string]string)
		configuration.Server.SSL.LetsEncrypt.DNSCredentials = credentials
	}
	changed := make([]string, 0, 4)
	for name, value := range map[string]string{
		"DNSUPDATE_TSIG_KEY":       imported.Key,
		"DNSUPDATE_TSIG_SECRET":    imported.Secret,
		"DNSUPDATE_TSIG_ALGORITHM": imported.Algorithm,
	} {
		if value != "" && credentials[name] != value {
			credentials[name] = value
			changed = append(changed, "ssl.letsencrypt.dns.credentials."+name)
		}
	}
	if imported.Nameserver != "" && strings.TrimSpace(credentials["DNSUPDATE_NAMESERVER"]) == "" {
		credentials["DNSUPDATE_NAMESERVER"] = imported.Nameserver
		changed = append(changed, "ssl.letsencrypt.dns.credentials.DNSUPDATE_NAMESERVER")
	}
	sort.Strings(changed)
	return changed
}
