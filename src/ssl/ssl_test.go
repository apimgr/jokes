package ssl

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenewIfNeededSkipsDisabledAndHonorsCancellation(t *testing.T) {
	manager := NewManager(TLSManagerConfig{})
	if err := manager.RenewIfNeeded(context.Background(), nil); err != nil {
		t.Fatalf("disabled renewal returned error: %v", err)
	}
	manager = NewManager(TLSManagerConfig{LetsEncrypt: LetsEncryptConfig{Enabled: true, Staging: true}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.RenewIfNeeded(ctx, []string{"jokes.example"}); err == nil {
		t.Fatal("canceled renewal returned nil error")
	}
}

func TestRenewIfNeededSkipsValidUserManagedCertificate(t *testing.T) {
	root := t.TempDir()
	certPath, keyPath := filepath.Join(root, "cert.pem"), filepath.Join(root, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)
	manager := NewManager(TLSManagerConfig{
		Enabled:  true,
		CertPath: filepath.Join(root, "app-ssl"),
		Cert:     certPath,
		Key:      keyPath,
		FQDN:     "example.com",
		LetsEncrypt: LetsEncryptConfig{
			Enabled:   true,
			Challenge: "dns-01",
		},
	})
	if err := manager.RenewIfNeeded(context.Background(), []string{"example.com"}); err != nil {
		t.Fatalf("RenewIfNeeded() tried to renew a user-managed certificate: %v", err)
	}
}

func TestStagingUsesLetsEncryptStagingDirectory(t *testing.T) {
	manager := NewManager(TLSManagerConfig{
		Enabled:  true,
		CertPath: t.TempDir(),
		FQDN:     "jokes.example",
		LetsEncrypt: LetsEncryptConfig{
			Enabled:   true,
			Staging:   true,
			Challenge: "http-01",
		},
	})
	if err := manager.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if err := manager.ensureAutocertManager([]string{"jokes.example"}); err != nil {
		t.Fatalf("ensureAutocertManager() error = %v", err)
	}
	if manager.certManager.Client == nil || manager.certManager.Client.DirectoryURL != letsEncryptStagingDirectory {
		t.Fatalf("staging ACME directory = %#v, want %q", manager.certManager.Client, letsEncryptStagingDirectory)
	}
}

func TestListenerNegotiatesHybridAndClassicalTLSGroups(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.StartTLS()
	defer server.Close()

	for _, test := range []struct {
		name  string
		group tls.CurveID
	}{
		{name: "hybrid", group: tls.X25519MLKEM768},
		{name: "classical", group: tls.X25519},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := server.Client()
			transport, ok := client.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("TLS transport type = %T, want *http.Transport", client.Transport)
			}
			transport = transport.Clone()
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
			transport.TLSClientConfig.CurvePreferences = []tls.CurveID{test.group}
			client.Transport = transport
			defer transport.CloseIdleConnections()

			response, err := client.Get(server.URL)
			if err != nil {
				t.Fatalf("TLS request failed: %v", err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatalf("close TLS response body: %v", err)
			}
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("TLS status = %d, want %d", response.StatusCode, http.StatusNoContent)
			}
			if response.TLS == nil {
				t.Fatal("TLS response did not expose negotiated connection state")
			}
			if response.TLS.CurveID != test.group {
				t.Fatalf("negotiated TLS group = %v, want %v", response.TLS.CurveID, test.group)
			}
		})
	}
}

// writeSelfSignedCert writes a throwaway self-signed cert/key pair to the
// given paths for exercising certificate-loading code paths in tests.
func writeSelfSignedCert(t *testing.T, certPath, keyPath string) {
	t.Helper()
	writeSelfSignedCertForDomains(t, certPath, keyPath, []string{"example.com"})
}

func writeSelfSignedCertForDomains(t *testing.T, certPath, keyPath string, domains []string) {
	t.Helper()
	if len(domains) == 0 {
		t.Fatal("writeSelfSignedCertForDomains() requires at least one domain")
	}
	writeSelfSignedCertificate(t, certPath, keyPath, domains[0], domains)
}

func writeCommonNameOnlyCert(t *testing.T, certPath, keyPath, domain string) {
	t.Helper()
	writeSelfSignedCertificate(t, certPath, keyPath, domain, nil)
}

func writeSelfSignedCertificate(t *testing.T, certPath, keyPath, commonName string, domains []string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey() error = %v", err)
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		DNSNames:     append([]string(nil), domains...),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate() error = %v", err)
	}

	certOut, err := os.Create(certPath)
	if err != nil {
		t.Fatalf("os.Create(cert) error = %v", err)
	}
	defer func() { _ = certOut.Close() }()
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		t.Fatalf("pem.Encode(cert) error = %v", err)
	}

	keyOut, err := os.Create(keyPath)
	if err != nil {
		t.Fatalf("os.Create(key) error = %v", err)
	}
	defer func() { _ = keyOut.Close() }()
	if err := pem.Encode(keyOut, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}); err != nil {
		t.Fatalf("pem.Encode(key) error = %v", err)
	}
}

func TestCertificateMatchesDomainAcceptsCommonNameWithoutSAN(t *testing.T) {
	root := t.TempDir()
	certPath, keyPath := filepath.Join(root, "cert.pem"), filepath.Join(root, "key.pem")
	writeCommonNameOnlyCert(t, certPath, keyPath, "example.com")

	manager := NewManager(TLSManagerConfig{Enabled: true, Cert: certPath, Key: keyPath})
	configuration, err := manager.GetTLSConfig([]string{"example.com"})
	if err != nil {
		t.Fatalf("GetTLSConfig() rejected a Common Name-only certificate: %v", err)
	}
	if configuration == nil || len(configuration.Certificates) != 1 || configuration.Certificates[0].Leaf == nil {
		t.Fatalf("GetTLSConfig() did not load the Common Name-only certificate: %#v", configuration)
	}
	if _, err := manager.GetTLSConfig([]string{"other.example.com"}); err == nil {
		t.Fatal("GetTLSConfig() accepted a Common Name-only certificate for another domain")
	}
}

func TestFindExistingCertsFollowsConfiguredLookupPriority(t *testing.T) {
	root := t.TempDir()
	systemRoot := filepath.Join(root, "system-live")
	appRoot := filepath.Join(root, "app-ssl")
	manager := NewManager(TLSManagerConfig{CertPath: appRoot, FQDN: "primary.example.com"})
	domains := []string{"alias.example.com", "primary.example.com"}

	aliasDirectory := filepath.Join(systemRoot, "alias.example.com")
	if err := os.MkdirAll(aliasDirectory, 0o700); err != nil {
		t.Fatalf("MkdirAll(alias system certificate) error = %v", err)
	}
	aliasCert := filepath.Join(aliasDirectory, "fullchain.pem")
	aliasKey := filepath.Join(aliasDirectory, "privkey.pem")
	writeSelfSignedCertForDomains(t, aliasCert, aliasKey, domains)

	managedCert, managedKey := filepath.Join(appRoot, "letsencrypt", "primary.example.com", "fullchain.pem"), filepath.Join(appRoot, "letsencrypt", "primary.example.com", "privkey.pem")
	if err := os.MkdirAll(filepath.Dir(managedCert), 0o700); err != nil {
		t.Fatalf("MkdirAll(managed certificate) error = %v", err)
	}
	writeSelfSignedCertForDomains(t, managedCert, managedKey, domains)

	cert, key := manager.findExistingCertsAt(domains, systemRoot)
	if cert != managedCert || key != managedKey {
		t.Fatalf("lookup with only an alias system certificate = (%q, %q), want app-managed FQDN certificate (%q, %q)", cert, key, managedCert, managedKey)
	}

	primaryDirectory := filepath.Join(systemRoot, "primary.example.com")
	if err := os.MkdirAll(primaryDirectory, 0o700); err != nil {
		t.Fatalf("MkdirAll(FQDN system certificate) error = %v", err)
	}
	primaryCert := filepath.Join(primaryDirectory, "fullchain.pem")
	primaryKey := filepath.Join(primaryDirectory, "privkey.pem")
	writeSelfSignedCertForDomains(t, primaryCert, primaryKey, domains)
	cert, key = manager.findExistingCertsAt(domains, systemRoot)
	if cert != primaryCert || key != primaryKey {
		t.Fatalf("lookup with FQDN system certificate = (%q, %q), want (%q, %q)", cert, key, primaryCert, primaryKey)
	}

	literalDirectory := filepath.Join(systemRoot, "domain")
	if err := os.MkdirAll(literalDirectory, 0o700); err != nil {
		t.Fatalf("MkdirAll(literal system certificate) error = %v", err)
	}
	literalCert := filepath.Join(literalDirectory, "fullchain.pem")
	literalKey := filepath.Join(literalDirectory, "privkey.pem")
	writeSelfSignedCertForDomains(t, literalCert, literalKey, domains)
	cert, key = manager.findExistingCertsAt(domains, systemRoot)
	if cert != literalCert || key != literalKey {
		t.Fatalf("lookup with literal system certificate = (%q, %q), want (%q, %q)", cert, key, literalCert, literalKey)
	}
}

func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "present.txt")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if !fileExists(existing) {
		t.Error("fileExists() = false for existing file, want true")
	}
	if fileExists(filepath.Join(dir, "missing.txt")) {
		t.Error("fileExists() = true for missing file, want false")
	}
}

func TestCertificateExpiryReadsPublicCertificateOnly(t *testing.T) {
	root := t.TempDir()
	certPath := filepath.Join(root, "cert.pem")
	keyPath := filepath.Join(root, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)
	manager := NewManager(TLSManagerConfig{Cert: certPath, Key: keyPath})
	expiry, ok := manager.CertificateExpiry([]string{"example.com"})
	if !ok || time.Until(expiry) <= 0 {
		t.Fatalf("CertificateExpiry() = %s, %t; want a future expiry", expiry, ok)
	}
	if _, ok := manager.CertificateExpiry([]string{"other.example"}); ok {
		t.Fatal("CertificateExpiry() matched an unrelated domain")
	}
	if _, ok := (*Manager)(nil).CertificateExpiry([]string{"example.com"}); ok {
		t.Fatal("nil Manager returned a certificate expiry")
	}
}

func TestFindExistingCertsLocalFormat(t *testing.T) {
	dir := t.TempDir()
	domain := "example.com"
	domainDir := filepath.Join(dir, "local", domain)
	if err := os.MkdirAll(domainDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	certPath, keyPath := filepath.Join(domainDir, "cert.pem"), filepath.Join(domainDir, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)

	m := NewManager(TLSManagerConfig{CertPath: dir})
	cert, key := m.findExistingCerts([]string{domain})

	wantCert := filepath.Join(domainDir, "cert.pem")
	wantKey := filepath.Join(domainDir, "key.pem")
	if cert != wantCert || key != wantKey {
		t.Errorf("findExistingCerts() = (%q, %q), want (%q, %q)", cert, key, wantCert, wantKey)
	}
}

func TestFindExistingCertsSkipsInvalidHigherPriorityCertificate(t *testing.T) {
	dir := t.TempDir()
	domain := "example.com"
	managedDir := filepath.Join(dir, "letsencrypt", domain)
	localDir := filepath.Join(dir, "local", domain)
	for _, path := range []string{managedDir, localDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v", path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(managedDir, "fullchain.pem"), []byte("invalid certificate"), 0o600); err != nil {
		t.Fatalf("WriteFile(managed certificate) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "privkey.pem"), []byte("invalid key"), 0o600); err != nil {
		t.Fatalf("WriteFile(managed key) error = %v", err)
	}
	localCert, localKey := filepath.Join(localDir, "cert.pem"), filepath.Join(localDir, "key.pem")
	writeSelfSignedCert(t, localCert, localKey)

	manager := NewManager(TLSManagerConfig{CertPath: dir})
	cert, key := manager.findExistingCerts([]string{domain})
	if cert != localCert || key != localKey {
		t.Fatalf("findExistingCerts() = (%q, %q), want valid local pair (%q, %q)", cert, key, localCert, localKey)
	}
}

func TestGetTLSConfigFallsBackFromInvalidManualCertificate(t *testing.T) {
	dir := t.TempDir()
	domain := "example.com"
	localDir := filepath.Join(dir, "local", domain)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	certPath := filepath.Join(dir, "manual-cert.pem")
	keyPath := filepath.Join(dir, "manual-key.pem")
	if err := os.WriteFile(certPath, []byte("invalid certificate"), 0o600); err != nil {
		t.Fatalf("WriteFile(manual cert) error = %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("invalid key"), 0o600); err != nil {
		t.Fatalf("WriteFile(manual key) error = %v", err)
	}
	localCert, localKey := filepath.Join(localDir, "cert.pem"), filepath.Join(localDir, "key.pem")
	writeSelfSignedCert(t, localCert, localKey)

	manager := NewManager(TLSManagerConfig{Enabled: true, CertPath: dir, Cert: certPath, Key: keyPath})
	configuration, err := manager.GetTLSConfig([]string{domain})
	if err != nil {
		t.Fatalf("GetTLSConfig() error = %v", err)
	}
	if len(configuration.Certificates) != 1 || configuration.Certificates[0].Leaf == nil || !certificateMatchesDomain(configuration.Certificates[0].Leaf, domain) {
		t.Fatalf("GetTLSConfig() did not return the valid automatic fallback certificate: %#v", configuration)
	}
}

func TestGetTLSConfigAcceptsCertificateAndKeyInOneFile(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)
	certificate, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("ReadFile(cert) error = %v", err)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("ReadFile(key) error = %v", err)
	}
	combinedPath := filepath.Join(dir, "combined.pem")
	if err := os.WriteFile(combinedPath, append(certificate, key...), 0o600); err != nil {
		t.Fatalf("WriteFile(combined cert and key) error = %v", err)
	}

	manager := NewManager(TLSManagerConfig{Enabled: true, Cert: combinedPath})
	configuration, err := manager.GetTLSConfig([]string{"example.com"})
	if err != nil {
		t.Fatalf("GetTLSConfig() error = %v", err)
	}
	if len(configuration.Certificates) != 1 || configuration.Certificates[0].Leaf == nil {
		t.Fatalf("GetTLSConfig() certificates = %#v", configuration.Certificates)
	}
}

func TestFindExistingCertsNotFound(t *testing.T) {
	m := NewManager(TLSManagerConfig{})
	cert, key := m.findExistingCerts([]string{"nonexistent-domain-for-test.invalid"})
	if cert != "" || key != "" {
		t.Errorf("findExistingCerts() = (%q, %q), want (\"\", \"\")", cert, key)
	}
}

func TestGetTLSConfigDisabled(t *testing.T) {
	m := NewManager(TLSManagerConfig{Enabled: false})
	cfg, err := m.GetTLSConfig([]string{"example.com"})
	if err != nil {
		t.Fatalf("GetTLSConfig() error = %v, want nil", err)
	}
	if cfg != nil {
		t.Errorf("GetTLSConfig() = %v, want nil when disabled", cfg)
	}
}

func TestGetTLSConfigNoCertsAvailable(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(TLSManagerConfig{Enabled: true, CertPath: dir})
	cfg, err := m.GetTLSConfig([]string{"example.com"})
	if err == nil {
		t.Fatal("GetTLSConfig() error = nil, want error when no certs and Let's Encrypt disabled")
	}
	if !strings.Contains(err.Error(), "/etc/letsencrypt/live/domain") || !strings.Contains(err.Error(), filepath.Join(dir, "local", "example.com")) {
		t.Fatalf("GetTLSConfig() error = %q, want searched certificate paths", err)
	}
	if cfg != nil {
		t.Errorf("GetTLSConfig() = %v, want nil", cfg)
	}
}

func TestGetTLSConfigManualCerts(t *testing.T) {
	dir := t.TempDir()
	domain := "example.com"
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)

	m := NewManager(TLSManagerConfig{Enabled: true, Cert: certPath, Key: keyPath})
	cfg, err := m.GetTLSConfig([]string{domain})
	if err != nil {
		t.Fatalf("GetTLSConfig() error = %v, want nil", err)
	}
	if cfg == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("GetTLSConfig() = %v, want config with one certificate", cfg)
	}
}

func TestGetTLSConfigRejectsCertificateForAnotherDomain(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeSelfSignedCert(t, certPath, keyPath)
	manager := NewManager(TLSManagerConfig{Enabled: true, Cert: certPath, Key: keyPath})
	if _, err := manager.GetTLSConfig([]string{"other.example.com"}); err == nil {
		t.Fatal("GetTLSConfig() accepted a certificate for a different domain")
	}
}

func TestTLSMinimumVersion(t *testing.T) {
	for _, test := range []struct {
		value   string
		want    uint16
		wantErr bool
	}{
		{value: "TLS1.2", want: tls.VersionTLS12},
		{value: "TLS1.3", want: tls.VersionTLS13},
		{value: "TLS1.0", wantErr: true},
	} {
		got, err := tlsMinimumVersion(test.value)
		if (err != nil) != test.wantErr {
			t.Errorf("tlsMinimumVersion(%q) error = %v", test.value, err)
		}
		if err == nil && got != test.want {
			t.Errorf("tlsMinimumVersion(%q) = %d, want %d", test.value, got, test.want)
		}
	}
}

func TestGetTLSConfigLetsEncrypt(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(TLSManagerConfig{
		Enabled:  true,
		CertPath: dir,
		LetsEncrypt: LetsEncryptConfig{
			Enabled: true,
			Email:   "admin@example.com",
		},
	})

	cfg, err := m.GetTLSConfig([]string{"example.com"})
	if err != nil {
		t.Fatalf("GetTLSConfig() error = %v, want nil", err)
	}
	if cfg == nil {
		t.Fatal("GetTLSConfig() = nil, want a Let's Encrypt-backed config")
	}
	if _, err := os.Stat(filepath.Join(dir, "letsencrypt", "cache")); err != nil {
		t.Errorf("autocert cache dir not created: %v", err)
	}
}

func TestLetsEncryptHostPolicyAcceptsOnlyDNSVerifiedCustomDomains(t *testing.T) {
	manager := NewManager(TLSManagerConfig{
		Enabled:  true,
		CertPath: t.TempDir(),
		CustomDomainAllowed: func(host string) bool {
			return strings.EqualFold(host, "custom.example.com")
		},
		LetsEncrypt: LetsEncryptConfig{Enabled: true, Challenge: "http-01"},
	})
	if _, err := manager.GetTLSConfig([]string{"configured.example.com"}); err != nil {
		t.Fatalf("GetTLSConfig() error = %v", err)
	}
	if err := manager.certManager.HostPolicy(context.Background(), "custom.example.com"); err != nil {
		t.Fatalf("HostPolicy rejected accepted custom domain: %v", err)
	}
	if err := manager.certManager.HostPolicy(context.Background(), "other.example.com"); err == nil {
		t.Fatal("HostPolicy accepted unverified custom domain")
	}
}

func TestCertificateOrderRateLimitsPerHostAndOverall(t *testing.T) {
	manager := NewManager(TLSManagerConfig{CertPath: t.TempDir()})
	for index := 0; index < certificateOrdersPerWindow; index++ {
		host := fmt.Sprintf("host-%d.example.com", index)
		if err := manager.allowCertificateOrder(host); err != nil {
			t.Fatalf("allowCertificateOrder(%q) error = %v", host, err)
		}
	}
	if err := manager.allowCertificateOrder("next.example.com"); err == nil {
		t.Fatal("overall certificate order limit was not enforced")
	}
	if err := manager.allowCertificateOrder("host-0.example.com"); err == nil {
		t.Fatal("per-host certificate order limit was not enforced")
	}
}

func TestLetsEncryptDNSChallengeDoesNotAcceptCustomDomains(t *testing.T) {
	manager := NewManager(TLSManagerConfig{
		Enabled:             true,
		CertPath:            t.TempDir(),
		CustomDomainAllowed: func(string) bool { return true },
		LetsEncrypt:         LetsEncryptConfig{Enabled: true, Challenge: "dns-01"},
	})
	if err := manager.autocertHostPolicy([]string{"configured.example.com"})(context.Background(), "custom.example.com"); err == nil {
		t.Fatal("DNS-01 HostPolicy accepted custom domain")
	}
}

func TestPersistAutocertCertificateUsesManagedDirectory(t *testing.T) {
	root := t.TempDir()
	sourceCert := filepath.Join(root, "source-cert.pem")
	sourceKey := filepath.Join(root, "source-key.pem")
	writeSelfSignedCert(t, sourceCert, sourceKey)
	certificate, err := tls.LoadX509KeyPair(sourceCert, sourceKey)
	if err != nil {
		t.Fatalf("LoadX509KeyPair() error = %v", err)
	}
	manager := NewManager(TLSManagerConfig{
		Enabled:  true,
		CertPath: root,
		FQDN:     "example.com",
		LetsEncrypt: LetsEncryptConfig{
			Enabled:   true,
			Challenge: "tls-alpn-01",
		},
	})
	if err := manager.persistAutocertCertificate("example.com", &certificate); err != nil {
		t.Fatalf("persistAutocertCertificate() error = %v", err)
	}
	certPath, keyPath := manager.appCertificatePaths("example.com")
	for _, path := range []string{certPath, keyPath} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat(%q) error = %v", path, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("managed TLS file %q mode = %v, want regular mode 0600", path, info.Mode())
		}
	}
	loaded, err := loadCertificate(certPath, keyPath, []string{"example.com"}, "TLS1.2")
	if err != nil {
		t.Fatalf("loadCertificate() for persisted pair error = %v", err)
	}
	if err := manager.ensureAutocertManager([]string{"example.com"}); err != nil {
		t.Fatalf("ensureAutocertManager() error = %v", err)
	}
	managed := manager.useManagedCertificate(loaded)
	selected, err := managed.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("managed certificate selection error = %v", err)
	}
	if selected == nil || len(selected.Certificates) != 1 {
		t.Fatalf("managed certificate selection = %#v, want one active certificate", selected)
	}
	challengeHello := &tls.ClientHelloInfo{SupportedProtos: []string{"acme-tls/1"}}
	challengeConfig, err := managed.GetConfigForClient(challengeHello)
	if err != nil {
		t.Fatalf("TLS-ALPN challenge config error = %v", err)
	}
	if challengeConfig.GetCertificate == nil {
		t.Fatal("TLS-ALPN config has no autocert certificate callback")
	}
	if !manager.isTLSALPNHello(challengeHello) {
		t.Fatal("TLS-ALPN ClientHello was not recognized as a challenge")
	}
	protocolFound := false
	for _, protocol := range challengeConfig.NextProtos {
		if protocol == "acme-tls/1" {
			protocolFound = true
			break
		}
	}
	if !protocolFound {
		t.Fatalf("TLS-ALPN challenge config protocols = %v, missing acme-tls/1", challengeConfig.NextProtos)
	}
}

func TestHTTPHandlerFallback(t *testing.T) {
	m := NewManager(TLSManagerConfig{})
	called := false
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	handler, err := m.HTTPHandler(nil, fallback)
	if err != nil {
		t.Fatalf("HTTPHandler() error = %v, want nil", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if !called {
		t.Error("HTTPHandler() did not delegate to fallback when certManager is nil")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestHTTPHandlerReturnsACMESetupErrors(t *testing.T) {
	manager := NewManager(TLSManagerConfig{
		FQDN:        "",
		LetsEncrypt: LetsEncryptConfig{Enabled: true, Challenge: "http-01"},
	})
	if err := manager.Validate(); err != nil {
		t.Fatalf("Validate() error = %v, want nil before listener setup", err)
	}
	if _, err := manager.HTTPHandler(nil, http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), "requires at least one domain") {
		t.Fatalf("HTTPHandler() error = %v, want missing-domain error", err)
	}
}

func TestChallengeServerSetGetClear(t *testing.T) {
	cs := NewChallengeServer()
	token := "abc123"
	auth := "abc123.keyauth"

	cs.SetToken(token, auth)

	req := httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/"+token, nil)
	rec := httptest.NewRecorder()
	handled := cs.ServeHTTP(rec, req)

	if !handled {
		t.Fatal("ServeHTTP() = false for known token, want true")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != auth {
		t.Errorf("body = %q, want %q", got, auth)
	}

	cs.ClearToken(token)
	req2 := httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/"+token, nil)
	rec2 := httptest.NewRecorder()
	handled2 := cs.ServeHTTP(rec2, req2)

	if !handled2 {
		t.Fatal("ServeHTTP() = false after clear for challenge path, want true (still handled as 404)")
	}
	if rec2.Code != http.StatusNotFound {
		t.Errorf("status after clear = %d, want %d", rec2.Code, http.StatusNotFound)
	}
}

func TestChallengeServerUnknownToken(t *testing.T) {
	cs := NewChallengeServer()
	req := httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/unknown", nil)
	rec := httptest.NewRecorder()

	handled := cs.ServeHTTP(rec, req)
	if !handled {
		t.Fatal("ServeHTTP() = false for challenge path with unknown token, want true")
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestChallengeServerNonChallengePath(t *testing.T) {
	cs := NewChallengeServer()
	req := httptest.NewRequest(http.MethodGet, "/some/other/path", nil)
	rec := httptest.NewRecorder()

	handled := cs.ServeHTTP(rec, req)
	if handled {
		t.Error("ServeHTTP() = true for non-challenge path, want false")
	}
}

func TestParseChallenge(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"http-01 exact", "http-01", "http-01"},
		{"http01 no dash", "http01", "http-01"},
		{"http short", "http", "http-01"},
		{"tls-alpn-01 exact", "tls-alpn-01", "tls-alpn-01"},
		{"tlsalpn01 no dash", "tlsalpn01", "tls-alpn-01"},
		{"tls-alpn short", "tls-alpn", "tls-alpn-01"},
		{"tls short", "tls", "tls-alpn-01"},
		{"dns-01 exact", "dns-01", "dns-01"},
		{"dns01 no dash", "dns01", "dns-01"},
		{"dns short", "dns", "dns-01"},
		{"uppercase", "HTTP-01", "http-01"},
		{"whitespace", "  http-01  ", "http-01"},
		{"empty defaults to http-01", "", "http-01"},
		{"unknown defaults to http-01", "carrier-pigeon-01", "http-01"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseChallenge(tt.input); got != tt.want {
				t.Errorf("ParseChallenge(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}
