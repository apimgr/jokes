package ssl

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/go-acme/lego/v5/acme"
	"github.com/go-acme/lego/v5/certcrypto"
	"github.com/go-acme/lego/v5/certificate"
	"github.com/go-acme/lego/v5/lego"
	"github.com/go-acme/lego/v5/registration"
)

const managedCertificateRenewalWindow = 30 * 24 * time.Hour

type acmeAccount struct {
	Email        string                `json:"email"`
	Registration *acme.ExtendedAccount `json:"registration,omitempty"`
}

type legoAccountUser struct {
	email        string
	key          *ecdsa.PrivateKey
	registration *acme.ExtendedAccount
}

func (u *legoAccountUser) GetEmail() string                       { return u.email }
func (u *legoAccountUser) GetRegistration() *acme.ExtendedAccount { return u.registration }
func (u *legoAccountUser) GetPrivateKey() crypto.Signer           { return u.key }

func (m *Manager) appCertificatePaths(domain string) (string, string) {
	directory := filepath.Join(m.config.CertPath, "letsencrypt")
	name := filepath.Base(filepath.Clean(domain))
	if strings.ContainsAny(domain, `/\\`) || name == "." || name == ".." || name == string(filepath.Separator) {
		name = "invalid-domain"
	}
	directory = filepath.Join(directory, name)
	return filepath.Join(directory, "fullchain.pem"), filepath.Join(directory, "privkey.pem")
}

func (m *Manager) primaryACMEDomain(domains []string) string {
	if fqdn := strings.TrimSpace(m.config.FQDN); fqdn != "" {
		return fqdn
	}
	for _, domain := range domains {
		if domain = strings.TrimSpace(domain); domain != "" {
			return domain
		}
	}
	return ""
}

func (m *Manager) renewDNSCertificates(ctx context.Context, domains []string) error {
	var requested []string
	for _, domain := range domains {
		if domain = strings.TrimSpace(domain); domain != "" {
			requested = append(requested, domain)
		}
	}
	if len(requested) == 0 {
		return nil
	}
	primary := m.primaryACMEDomain(requested)
	selectedCert, _ := m.findExistingCerts([]string{primary})
	certPath, keyPath := m.appCertificatePaths(primary)
	if selectedCert != "" && filepath.Clean(selectedCert) != filepath.Clean(certPath) {
		return nil
	}
	cert, err := readManagedCertificate(certPath, primary)
	if err == nil && time.Until(cert.NotAfter) > managedCertificateRenewalWindow {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect managed Let's Encrypt certificate for %s: %w", primary, err)
	}
	if err := m.obtainDNSCertificate(ctx, requested); err != nil {
		return err
	}
	if _, err := os.Stat(keyPath); err != nil {
		return fmt.Errorf("managed Let's Encrypt private key missing for %s", primary)
	}
	loaded, err := loadCertificate(certPath, keyPath, requested, m.config.MinVersion)
	if err != nil {
		return err
	}
	if len(loaded.Certificates) > 0 {
		m.setActiveCertificate(&loaded.Certificates[0])
	}
	return nil
}

func (m *Manager) obtainDNSCertificate(ctx context.Context, domains []string) error {
	if len(domains) == 0 {
		return fmt.Errorf("let's Encrypt requires at least one domain")
	}
	if err := m.allowCertificateOrder(m.primaryACMEDomain(domains)); err != nil {
		return err
	}
	provider, err := NewDNSProvider(m.config.LetsEncrypt.DNSProvider, m.config.LetsEncrypt.DNSCredentials)
	if err != nil {
		return err
	}
	accountUser, err := m.loadOrCreateACMEAccount()
	if err != nil {
		return err
	}
	clientConfig := lego.NewConfig(accountUser)
	clientConfig.Certificate.Timeout = 5 * time.Minute
	clientConfig.HTTPClient, err = outbound.Client(clientConfig.HTTPClient)
	if err != nil {
		return fmt.Errorf("route ACME DNS certificate request through configured outbound network: %w", err)
	}
	if m.config.LetsEncrypt.Staging {
		clientConfig.CADirURL = letsEncryptStagingDirectory
	}
	client, err := lego.NewClient(clientConfig)
	if err != nil {
		return fmt.Errorf("initialize ACME client")
	}
	if err := client.Challenge.SetDNS01Provider(provider); err != nil {
		return fmt.Errorf("configure DNS-01 challenge provider")
	}
	if accountUser.registration == nil {
		account, registerErr := client.Registration.Register(ctx, registration.RegisterOptions{TermsOfServiceAgreed: true})
		if registerErr != nil {
			return safeACMEError("register ACME account", registerErr, m.config.LetsEncrypt.DNSCredentials)
		}
		accountUser.registration = account
		if err := m.saveACMEAccount(accountUser); err != nil {
			return err
		}
	}
	primary := m.primaryACMEDomain(domains)
	if primary == "" {
		return fmt.Errorf("let's Encrypt requires at least one domain")
	}
	_, keyPath := m.appCertificatePaths(primary)
	if err := ensurePrivateDirectory(filepath.Dir(keyPath)); err != nil {
		return err
	}
	privateKey, err := loadOrCreateCertificateKey(keyPath)
	if err != nil {
		return err
	}
	result, err := client.Certificate.Obtain(ctx, certificate.ObtainRequest{
		Domains:    domains,
		Bundle:     true,
		KeyType:    certcrypto.EC256,
		PrivateKey: privateKey,
	})
	if err != nil {
		return safeACMEError("request DNS-01 certificate", err, m.config.LetsEncrypt.DNSCredentials)
	}
	if len(result.Certificate) == 0 {
		return fmt.Errorf("acme returned an empty certificate")
	}
	certPath, _ := m.appCertificatePaths(primary)
	if err := writeSecureAtomic(certPath, result.Certificate); err != nil {
		return fmt.Errorf("store managed Let's Encrypt certificate: %w", err)
	}
	m.markDNSCertificateUpdated()
	return nil
}

func (m *Manager) loadOrCreateACMEAccount() (*legoAccountUser, error) {
	directory := filepath.Join(m.config.CertPath, "letsencrypt")
	if m.config.LetsEncrypt.Staging {
		directory = filepath.Join(directory, "staging")
	}
	if err := ensurePrivateDirectory(directory); err != nil {
		return nil, err
	}
	keyPath := filepath.Join(directory, "account.key")
	keyData, err := readSecureFile(keyPath, 1<<20)
	var key *ecdsa.PrivateKey
	if errors.Is(err, os.ErrNotExist) {
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err == nil {
			var der []byte
			der, err = x509.MarshalPKCS8PrivateKey(key)
			if err == nil {
				keyData = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
				err = writeSecureAtomic(keyPath, keyData)
			}
		}
	} else if err == nil {
		block, _ := pem.Decode(keyData)
		if block == nil {
			err = fmt.Errorf("invalid ACME account key")
		} else {
			parsed, parseErr := x509.ParsePKCS8PrivateKey(block.Bytes)
			if parseErr != nil {
				err = fmt.Errorf("invalid ACME account key")
			} else if ecdsaKey, ok := parsed.(*ecdsa.PrivateKey); !ok || ecdsaKey.Curve != elliptic.P256() {
				err = fmt.Errorf("invalid ACME account key type")
			} else {
				key = ecdsaKey
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("load ACME account key: %w", err)
	}
	user := &legoAccountUser{email: strings.TrimSpace(m.config.LetsEncrypt.Email), key: key}
	accountPath := filepath.Join(directory, "account.json")
	accountData, err := readSecureFile(accountPath, 1<<20)
	if err == nil {
		var account acmeAccount
		if json.Unmarshal(accountData, &account) != nil || account.Registration == nil || strings.TrimSpace(account.Registration.Location) == "" {
			return nil, fmt.Errorf("invalid ACME account state")
		}
		user.email = account.Email
		user.registration = account.Registration
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("load ACME account state: %w", err)
	}
	return user, nil
}

func (m *Manager) saveACMEAccount(user *legoAccountUser) error {
	directory := filepath.Join(m.config.CertPath, "letsencrypt")
	if m.config.LetsEncrypt.Staging {
		directory = filepath.Join(directory, "staging")
	}
	path := filepath.Join(directory, "account.json")
	data, err := json.Marshal(acmeAccount{Email: user.email, Registration: user.registration})
	if err != nil {
		return fmt.Errorf("encode ACME account state")
	}
	if err := writeSecureAtomic(path, data); err != nil {
		return fmt.Errorf("store ACME account state: %w", err)
	}
	return nil
}

func loadOrCreateCertificateKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := readSecureFile(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		key, generateErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if generateErr != nil {
			return nil, fmt.Errorf("generate certificate private key")
		}
		der, marshalErr := x509.MarshalPKCS8PrivateKey(key)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode certificate private key")
		}
		if writeErr := writeSecureAtomic(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); writeErr != nil {
			return nil, fmt.Errorf("store certificate private key: %w", writeErr)
		}
		return key, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load certificate private key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("invalid certificate private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid certificate private key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("invalid certificate private key type")
	}
	return key, nil
}

func readManagedCertificate(path, domain string) (*x509.Certificate, error) {
	data, err := readSecureFile(path, 4<<20)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("invalid managed certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !certificateMatchesDomain(cert, domain) {
		return nil, fmt.Errorf("managed certificate does not match %s", domain)
	}
	return cert, nil
}

func ensurePrivateDirectory(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create private ACME directory")
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("secure private ACME directory")
	}
	return nil
}

func readSecureFile(path string, max int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > max {
		return nil, fmt.Errorf("invalid private ACME file permissions or size")
	}
	return os.ReadFile(path)
}

func writeSecureAtomic(path string, data []byte) error {
	if err := ensurePrivateDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".acme-state-*")
	if err != nil {
		return fmt.Errorf("create temporary ACME state")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secure temporary ACME state")
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary ACME state")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary ACME state")
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary ACME state")
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("install ACME state")
	}
	if directory, err := os.Open(filepath.Dir(path)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func safeACMEError(operation string, cause error, credentials map[string]string) error {
	message := cause.Error()
	for _, secret := range credentials {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	if variable := credentialVariablePattern.FindString(message); variable != "" && strings.Contains(variable, "_") {
		return fmt.Errorf("%s: provider rejected credential variable %s", operation, variable)
	}
	for _, code := range []string{"REFUSED", "NOTAUTH", "NOTZONE", "BADSIG", "BADKEY", "BADTIME", "timeout", "timed out"} {
		if strings.Contains(strings.ToLower(message), strings.ToLower(code)) {
			return fmt.Errorf("%s failed: %s", operation, strings.ToLower(code))
		}
	}
	return fmt.Errorf("%s failed", operation)
}

var _ registration.User = (*legoAccountUser)(nil)
