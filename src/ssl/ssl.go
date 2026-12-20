package ssl

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/go-acme/lego/v5/challenge"
	"github.com/go-acme/lego/v5/providers/dns"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

const letsEncryptStagingDirectory = "https://acme-staging-v02.api.letsencrypt.org/directory"

var (
	dnsProviderEnvironmentMu  sync.Mutex
	rfc2136UnsignedWarning    = &sync.Once{}
	credentialVariablePattern = regexp.MustCompile(`\b[A-Z][A-Z0-9_]{2,}\b`)
)

// Config contains listener certificate and ACME settings.
type Config struct {
	Enabled     bool
	CertPath    string
	Cert        string
	Key         string
	MinVersion  string
	FQDN        string
	LetsEncrypt LetsEncryptConfig
}

// LetsEncryptConfig contains ACME account and challenge settings.
type LetsEncryptConfig struct {
	Enabled        bool
	Email          string
	Challenge      string
	Staging        bool
	DNSProvider    string
	DNSCredentials map[string]string
}

// Manager resolves configured certificates and ACME TLS callbacks.
type Manager struct {
	config            Config
	certManager       *autocert.Manager
	mu                sync.Mutex
	dnsUpdated        bool
	persistedAutocert map[string][32]byte
	activeCertificate *tls.Certificate
}

// NewManager creates a TLS manager.
func NewManager(cfg Config) *Manager { return &Manager{config: cfg} }

// GetTLSConfig returns a validated TLS configuration for the HTTPS listener.
func (m *Manager) GetTLSConfig(domains []string) (*tls.Config, error) {
	if !m.config.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(m.config.Cert) != "" || strings.TrimSpace(m.config.Key) != "" {
		if m.config.Cert == "" || m.config.Key == "" {
			return nil, fmt.Errorf("server.ssl.cert and server.ssl.key must both be set")
		}
		return loadCertificate(m.config.Cert, m.config.Key, domains, m.config.MinVersion)
	}
	if certPath, keyPath := m.findExistingCerts(domains); certPath != "" {
		if m.config.LetsEncrypt.Enabled && len(domains) > 0 {
			managedCert, _ := m.appCertificatePaths(m.primaryACMEDomain(domains))
			if filepath.Clean(certPath) == filepath.Clean(managedCert) && ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
				managed, err := readManagedCertificate(certPath, m.primaryACMEDomain(domains))
				if err != nil {
					return nil, err
				}
				if !managed.NotAfter.After(time.Now()) {
					if err := m.obtainDNSCertificate(context.Background(), domains); err != nil {
						return nil, err
					}
				}
			}
			if filepath.Clean(certPath) == filepath.Clean(managedCert) && ParseChallenge(m.config.LetsEncrypt.Challenge) != "dns-01" {
				managed, err := readManagedCertificate(certPath, m.primaryACMEDomain(domains))
				if err != nil {
					return nil, err
				}
				if !managed.NotAfter.After(time.Now()) {
					if err := m.RenewIfNeeded(context.Background(), domains); err != nil {
						return nil, err
					}
				}
			}
		}
		loaded, err := loadCertificate(certPath, keyPath, domains, m.config.MinVersion)
		if err != nil {
			return nil, err
		}
		managedCert, _ := m.appCertificatePaths(m.primaryACMEDomain(domains))
		if m.config.LetsEncrypt.Enabled && filepath.Clean(certPath) == filepath.Clean(managedCert) {
			return m.useManagedCertificate(loaded), nil
		}
		return loaded, nil
	}
	if !m.config.LetsEncrypt.Enabled {
		return nil, fmt.Errorf("no matching certificate found and ACME is disabled")
	}
	if ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
		if len(domains) == 0 {
			return nil, fmt.Errorf("let's Encrypt requires at least one domain")
		}
		if err := m.obtainDNSCertificate(context.Background(), domains); err != nil {
			return nil, err
		}
		certPath, keyPath := m.appCertificatePaths(m.primaryACMEDomain(domains))
		loaded, err := loadCertificate(certPath, keyPath, domains, m.config.MinVersion)
		if err != nil {
			return nil, err
		}
		return m.useManagedCertificate(loaded), nil
	}
	if err := m.ensureAutocertManager(domains); err != nil {
		return nil, err
	}
	tlsConfig := m.certManager.TLSConfig()
	minimumVersion, err := tlsMinimumVersion(m.config.MinVersion)
	if err != nil {
		return nil, err
	}
	tlsConfig.MinVersion = minimumVersion
	getCertificate := tlsConfig.GetCertificate
	tlsConfig.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		certificate, err := getCertificate(hello)
		if err != nil {
			return nil, err
		}
		domain := m.config.FQDN
		if hello != nil && strings.TrimSpace(hello.ServerName) != "" {
			domain = hello.ServerName
		}
		if err := m.persistAutocertCertificate(domain, certificate); err != nil {
			return nil, err
		}
		m.setActiveCertificate(certificate)
		return certificate, nil
	}
	return tlsConfig, nil
}

// ConsumeDNSCertificateUpdate reports and clears whether a DNS-01 certificate
// was issued or renewed since the previous call.
func (m *Manager) ConsumeDNSCertificateUpdate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	updated := m.dnsUpdated
	m.dnsUpdated = false
	return updated
}

func (m *Manager) markDNSCertificateUpdated() {
	m.mu.Lock()
	m.dnsUpdated = true
	m.mu.Unlock()
}

func (m *Manager) ensureAutocertManager(domains []string) error {
	if m.certManager != nil {
		return nil
	}
	if !m.config.LetsEncrypt.Enabled {
		return fmt.Errorf("let's Encrypt is disabled")
	}
	challenge := strings.ToLower(strings.TrimSpace(m.config.LetsEncrypt.Challenge))
	if challenge == "" {
		challenge = "http-01"
	}
	if challenge != "http-01" && challenge != "tls-alpn-01" {
		return fmt.Errorf("unsupported Let's Encrypt challenge %q", challenge)
	}
	if len(domains) == 0 {
		return fmt.Errorf("let's Encrypt requires at least one domain")
	}
	cacheDir := filepath.Join(m.config.CertPath, "letsencrypt", "cache")
	if m.config.LetsEncrypt.Staging {
		cacheDir = filepath.Join(m.config.CertPath, "letsencrypt", "staging", "cache")
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fmt.Errorf("create ACME cache directory: %w", err)
	}
	if err := os.Chmod(cacheDir, 0o700); err != nil {
		return fmt.Errorf("secure ACME cache directory: %w", err)
	}
	acmeHTTPClient, err := outbound.Client(http.DefaultClient)
	if err != nil {
		return fmt.Errorf("route ACME request through configured outbound network: %w", err)
	}
	directoryURL := ""
	if m.config.LetsEncrypt.Staging {
		directoryURL = letsEncryptStagingDirectory
	}
	manager := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(domains...),
		Cache:      autocert.DirCache(cacheDir),
		Email:      m.config.LetsEncrypt.Email,
		Client:     &acme.Client{DirectoryURL: directoryURL, HTTPClient: acmeHTTPClient},
	}
	m.certManager = manager
	return nil
}

// RenewIfNeeded asks autocert to renew certificates inside its renewal window.
func (m *Manager) RenewIfNeeded(ctx context.Context, domains []string) error {
	if !m.config.LetsEncrypt.Enabled {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
		return m.renewDNSCertificates(ctx, domains)
	}
	if err := m.ensureAutocertManager(domains); err != nil {
		return err
	}
	for _, domain := range domains {
		domain = strings.TrimSpace(domain)
		if domain == "" {
			continue
		}
		managedCert, _ := m.appCertificatePaths(domain)
		selectedCert, _ := m.findExistingCerts([]string{domain})
		if selectedCert != "" && filepath.Clean(selectedCert) != filepath.Clean(managedCert) {
			continue
		}
		if selectedCert == managedCert {
			managed, err := readManagedCertificate(managedCert, domain)
			if err != nil {
				return err
			}
			if time.Until(managed.NotAfter) > managedCertificateRenewalWindow {
				continue
			}
		}
		certificate, err := m.certManager.GetCertificate(&tls.ClientHelloInfo{ServerName: domain})
		if err != nil {
			return fmt.Errorf("renew Let's Encrypt certificate for %s: %w", domain, err)
		}
		if err := m.persistAutocertCertificate(domain, certificate); err != nil {
			return err
		}
		m.setActiveCertificate(certificate)
	}
	return nil
}

func (m *Manager) useManagedCertificate(config *tls.Config) *tls.Config {
	if config == nil || len(config.Certificates) == 0 {
		return config
	}
	initial := config.Certificates[0]
	m.setActiveCertificate(&initial)
	managedConfig := config.Clone()
	managedConfig.Certificates = nil
	managedConfig.GetCertificate = nil
	managedConfig.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		m.mu.Lock()
		active := m.activeCertificate
		m.mu.Unlock()
		if active == nil {
			return nil, fmt.Errorf("managed TLS certificate is unavailable")
		}
		selected := managedConfig.Clone()
		selected.GetConfigForClient = nil
		selected.GetCertificate = nil
		selected.Certificates = []tls.Certificate{*active}
		return selected, nil
	}
	return managedConfig
}

func (m *Manager) setActiveCertificate(certificate *tls.Certificate) {
	if certificate == nil {
		return
	}
	copyOfCertificate := *certificate
	m.mu.Lock()
	m.activeCertificate = &copyOfCertificate
	m.mu.Unlock()
}

func (m *Manager) persistAutocertCertificate(domain string, certificate *tls.Certificate) error {
	if !m.config.LetsEncrypt.Enabled || ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
		return nil
	}
	if certificate == nil || len(certificate.Certificate) == 0 {
		return fmt.Errorf("autocert returned an empty certificate")
	}
	fingerprint := sha256.Sum256(certificate.Certificate[0])
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior, ok := m.persistedAutocert[domain]; ok && prior == fingerprint {
		return nil
	}
	if domain == "" {
		domain = m.config.FQDN
	}
	if domain == "" {
		return fmt.Errorf("configured FQDN is required for managed TLS certificate storage")
	}
	key, ok := certificate.PrivateKey.(crypto.Signer)
	if !ok {
		return fmt.Errorf("autocert returned an unsupported private key")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("encode managed TLS private key")
	}
	var fullchain []byte
	for _, der := range certificate.Certificate {
		fullchain = append(fullchain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	certPath, keyPath := m.appCertificatePaths(domain)
	if err := writeSecureAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})); err != nil {
		return fmt.Errorf("store managed TLS private key: %w", err)
	}
	if err := writeSecureAtomic(certPath, fullchain); err != nil {
		return fmt.Errorf("store managed TLS certificate: %w", err)
	}
	if m.persistedAutocert == nil {
		m.persistedAutocert = make(map[string][32]byte)
	}
	m.persistedAutocert[domain] = fingerprint
	return nil
}

func tlsMinimumVersion(value string) (uint16, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "TLS1.2":
		return tls.VersionTLS12, nil
	case "TLS1.3":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("server.ssl.min_version must be TLS1.2 or TLS1.3")
	}
}

// Validate checks TLS and ACME configuration before the listeners are opened.
func (m *Manager) Validate() error {
	if !m.config.LetsEncrypt.Enabled {
		return nil
	}
	challenge := ParseChallenge(m.config.LetsEncrypt.Challenge)
	if configured := strings.TrimSpace(m.config.LetsEncrypt.Challenge); configured != "" && challenge == "http-01" && !strings.EqualFold(configured, "http-01") && !strings.EqualFold(configured, "http01") && !strings.EqualFold(configured, "http") {
		return fmt.Errorf("server.ssl.letsencrypt.challenge must be http-01, tls-alpn-01, or dns-01")
	}
	if challenge == "dns-01" {
		_, err := NewDNSProvider(m.config.LetsEncrypt.DNSProvider, m.config.LetsEncrypt.DNSCredentials)
		return err
	}
	return nil
}

// NewDNSProvider constructs the selected lego provider using only its configured
// credentials, restoring the process environment before returning.
func NewDNSProvider(name string, credentials map[string]string) (provider challenge.Provider, err error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("dns provider name is required")
	}
	credentials, err = normalizeRFC2136Nameserver(credentials)
	if err != nil {
		return nil, err
	}
	dnsProviderEnvironmentMu.Lock()
	defer dnsProviderEnvironmentMu.Unlock()
	previous := make(map[string]*string, len(credentials))
	defer func() {
		var restoreErr error
		for variable, old := range previous {
			var err error
			if old == nil {
				err = os.Unsetenv(variable)
			} else {
				err = os.Setenv(variable, *old)
			}
			if err != nil {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("restore DNS provider environment variable %s", variable))
			}
		}
		if restoreErr != nil {
			provider = nil
			err = errors.Join(err, restoreErr)
		}
	}()
	for variable, value := range credentials {
		old, exists := os.LookupEnv(variable)
		if exists {
			oldCopy := old
			previous[variable] = &oldCopy
		} else {
			previous[variable] = nil
		}
		if setErr := os.Setenv(variable, value); setErr != nil {
			return nil, fmt.Errorf("set DNS credential variable %s", variable)
		}
	}
	if isUnsignedRFC2136(name) {
		rfc2136UnsignedWarning.Do(func() { log.Printf("WARN rfc2136: unsigned update") })
	}
	provider, err = dns.NewDNSChallengeProviderByName(name)
	if err != nil {
		variable := credentialVariablePattern.FindString(err.Error())
		if variable != "" {
			return nil, fmt.Errorf("dns provider %q rejected credential variable %s", name, variable)
		}
		return nil, fmt.Errorf("dns provider %q validation failed", name)
	}
	return provider, nil
}

func normalizeRFC2136Nameserver(credentials map[string]string) (map[string]string, error) {
	result := make(map[string]string, len(credentials))
	for key, value := range credentials {
		result[key] = value
	}
	for _, key := range []string{"DNSUPDATE_NAMESERVER", "RFC2136_NAMESERVER"} {
		value, ok := result[key]
		if !ok {
			continue
		}
		nameserver, err := parseNameserver(value)
		if err != nil {
			return nil, err
		}
		result[key] = nameserver
	}
	return result, nil
}

func parseNameserver(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("RFC 2136 nameserver is empty")
	}
	host, port := "", "53"
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
	} else if strings.Count(value, ":") > 1 {
		return "", errors.New("IPv6 RFC 2136 nameservers must be bracketed")
	} else if strings.Contains(value, ":") {
		parsedHost, parsedPort, err := net.SplitHostPort(value)
		if err != nil {
			return "", errors.New("RFC 2136 nameserver must be host or host:port")
		}
		host = parsedHost
		if parsedPort != "" {
			port = parsedPort
		}
	} else {
		host = value
	}
	if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, " \t\r\n") {
		return "", errors.New("RFC 2136 nameserver host is invalid")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", errors.New("RFC 2136 nameserver port is invalid")
	}
	return net.JoinHostPort(host, strconv.Itoa(portNumber)), nil
}

func isUnsignedRFC2136(name string) bool {
	if !strings.EqualFold(strings.TrimSpace(name), "rfc2136") && !strings.EqualFold(strings.TrimSpace(name), "dnsupdate") {
		return false
	}
	key := strings.TrimSpace(os.Getenv("DNSUPDATE_TSIG_KEY"))
	secret := strings.TrimSpace(os.Getenv("DNSUPDATE_TSIG_SECRET"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("RFC2136_TSIG_KEY"))
	}
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("RFC2136_TSIG_SECRET"))
	}
	return key == "" && secret == ""
}

// GetHTTPHandler serves HTTP-01 challenges on the application's HTTP listener.
func (m *Manager) GetHTTPHandler(fallback http.Handler) http.Handler {
	if m.config.LetsEncrypt.Enabled && ParseChallenge(m.config.LetsEncrypt.Challenge) == "http-01" && m.certManager == nil {
		if err := m.ensureAutocertManager([]string{m.config.FQDN}); err != nil {
			return fallback
		}
	}
	if m.certManager != nil && ParseChallenge(m.config.LetsEncrypt.Challenge) == "http-01" {
		return m.certManager.HTTPHandler(fallback)
	}
	return fallback
}

func (m *Manager) findExistingCerts(domains []string) (string, string) {
	if len(domains) == 0 {
		return "", ""
	}
	literalCert := filepath.Join("/etc/letsencrypt/live", "domain", "fullchain.pem")
	literalKey := filepath.Join("/etc/letsencrypt/live", "domain", "privkey.pem")
	if fileExists(literalCert) && fileExists(literalKey) {
		return literalCert, literalKey
	}
	for _, domain := range domains {
		cert, key := filepath.Join("/etc/letsencrypt/live", domain, "fullchain.pem"), filepath.Join("/etc/letsencrypt/live", domain, "privkey.pem")
		if fileExists(cert) && fileExists(key) {
			return cert, key
		}
	}
	fqdn := m.config.FQDN
	if fqdn == "" {
		fqdn = domains[0]
	}
	candidates := [][2]string{
		{filepath.Join(m.config.CertPath, "letsencrypt", fqdn, "fullchain.pem"), filepath.Join(m.config.CertPath, "letsencrypt", fqdn, "privkey.pem")},
		{filepath.Join(m.config.CertPath, "local", fqdn, "cert.pem"), filepath.Join(m.config.CertPath, "local", fqdn, "key.pem")},
	}
	if m.config.LetsEncrypt.Staging {
		candidates = append([][2]string{{filepath.Join(m.config.CertPath, "letsencrypt", "staging", fqdn, "fullchain.pem"), filepath.Join(m.config.CertPath, "letsencrypt", "staging", fqdn, "privkey.pem")}}, candidates...)
	}
	for _, pair := range candidates {
		if fileExists(pair[0]) && fileExists(pair[1]) {
			return pair[0], pair[1]
		}
	}
	return "", ""
}

// CertificateExpiry reports the selected certificate expiry for the configured
// domain without reading or exposing the private key.
func (m *Manager) CertificateExpiry(domains []string) (time.Time, bool) {
	if m == nil || len(domains) == 0 {
		return time.Time{}, false
	}
	certPath := strings.TrimSpace(m.config.Cert)
	if certPath == "" {
		certPath, _ = m.findExistingCerts(domains)
	}
	if certPath == "" {
		return time.Time{}, false
	}
	contents, err := os.ReadFile(certPath)
	if err != nil {
		return time.Time{}, false
	}
	block, _ := pem.Decode(contents)
	if block == nil || block.Type != "CERTIFICATE" {
		return time.Time{}, false
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	for _, domain := range domains {
		if certificateMatchesDomain(certificate, domain) {
			return certificate.NotAfter, true
		}
	}
	return time.Time{}, false
}

// ChallengeServer serves HTTP-01 tokens on the application's HTTP listener.
type ChallengeServer struct {
	tokens map[string]string
	mu     sync.RWMutex
}

// NewChallengeServer creates the HTTP-01 token handler.
func NewChallengeServer() *ChallengeServer { return &ChallengeServer{tokens: make(map[string]string)} }

// SetToken registers an HTTP-01 token response.
func (cs *ChallengeServer) SetToken(token, authorization string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.tokens[token] = authorization
}

// ClearToken removes an HTTP-01 token response.
func (cs *ChallengeServer) ClearToken(token string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.tokens, token)
}

// ServeHTTP handles challenge paths and returns whether the path was consumed.
func (cs *ChallengeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) bool {
	const prefix = "/.well-known/acme-challenge/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return false
	}
	cs.mu.RLock()
	authorization, ok := cs.tokens[strings.TrimPrefix(r.URL.Path, prefix)]
	cs.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return true
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(authorization))
	return true
}

// ParseChallenge normalizes documented challenge aliases.
func ParseChallenge(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "tls-alpn-01", "tlsalpn01", "tls-alpn", "tls":
		return "tls-alpn-01"
	case "dns-01", "dns01", "dns":
		return "dns-01"
	default:
		return "http-01"
	}
}

func loadCertificate(certPath, keyPath string, domains []string, minimum string) (*tls.Config, error) {
	certificate, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load configured TLS certificate: %w", err)
	}
	if len(certificate.Certificate) == 0 {
		return nil, fmt.Errorf("tls certificate contains no leaf certificate")
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse TLS certificate: %w", err)
	}
	if len(domains) == 0 {
		return nil, fmt.Errorf("configured FQDN is required for TLS")
	}
	for _, domain := range domains {
		if !certificateMatchesDomain(leaf, domain) {
			return nil, fmt.Errorf("tls certificate does not match configured FQDN")
		}
	}
	if now := time.Now(); leaf.NotAfter.Before(now) || leaf.NotBefore.After(now) {
		return nil, fmt.Errorf("tls certificate is outside its validity period")
	}
	certificate.Leaf = leaf
	minimumVersion, err := tlsMinimumVersion(minimum)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: minimumVersion}, nil
}

func certificateMatchesDomain(cert *x509.Certificate, domain string) bool {
	if strings.HasPrefix(domain, "*.") {
		for _, name := range cert.DNSNames {
			if strings.EqualFold(name, domain) {
				return true
			}
		}
		return false
	}
	return cert.VerifyHostname(domain) == nil
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }
