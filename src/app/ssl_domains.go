package app

import "strings"

// configuredTLSDomains returns every configured DOMAIN entry, followed by the
// server's resolved FQDN when it was not already listed.
func configuredTLSDomains(serverFQDN, domainEnvironment string) []string {
	var domains []string
	seen := make(map[string]struct{})
	for _, source := range []string{domainEnvironment, serverFQDN} {
		for _, candidate := range strings.Split(source, ",") {
			domain := strings.ToLower(strings.TrimSpace(candidate))
			if domain == "" {
				continue
			}
			key := strings.ToLower(domain)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			domains = append(domains, domain)
		}
	}
	return domains
}
