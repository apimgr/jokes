package ssl

import (
	"bytes"
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestManagedDNSCertificatePathsSeparateStagingAndRejectTraversal(t *testing.T) {
	root := t.TempDir()
	production := NewManager(Config{CertPath: root})
	certPath, keyPath := production.appCertificatePaths("api.example.com")
	wantProduction := filepath.Join(root, "letsencrypt", "api.example.com")
	if filepath.Dir(certPath) != wantProduction || filepath.Dir(keyPath) != wantProduction {
		t.Fatalf("production certificate paths = %q, %q", certPath, keyPath)
	}
	staging := NewManager(Config{CertPath: root, LetsEncrypt: LetsEncryptConfig{Staging: true}})
	stagingCert, stagingKey := staging.appCertificatePaths("api.example.com")
	if filepath.Dir(stagingCert) != filepath.Join(root, "letsencrypt", "staging", "api.example.com") || filepath.Dir(stagingKey) != filepath.Dir(stagingCert) {
		t.Fatalf("staging certificate paths = %q, %q", stagingCert, stagingKey)
	}
	traversalCert, _ := production.appCertificatePaths("../../outside")
	if filepath.Dir(traversalCert) != filepath.Join(root, "letsencrypt", "invalid-domain") {
		t.Fatalf("traversal escaped managed certificate directory: %q", traversalCert)
	}
}

func TestWriteSecureAtomicCreatesOwnerOnlyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "letsencrypt", "account.json")
	if err := writeSecureAtomic(path, []byte(`{"registration":"test"}`)); err != nil {
		t.Fatalf("writeSecureAtomic() error = %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat() error = %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("ACME state mode = %v, want regular mode 0600", info.Mode())
	}
	if _, err := readSecureFile(path, 1024); err != nil {
		t.Fatalf("readSecureFile() error = %v", err)
	}
}

func TestLoadOrCreateACMEAccountPersistsOwnerOnlyKey(t *testing.T) {
	manager := NewManager(Config{CertPath: t.TempDir(), LetsEncrypt: LetsEncryptConfig{Email: "ops@example.com"}})
	first, err := manager.loadOrCreateACMEAccount()
	if err != nil {
		t.Fatalf("loadOrCreateACMEAccount() error = %v", err)
	}
	if first.key == nil || first.GetEmail() != "ops@example.com" {
		t.Fatal("new ACME account is missing its key or configured email")
	}
	keyPath := filepath.Join(manager.config.CertPath, "letsencrypt", "account.key")
	info, err := os.Lstat(keyPath)
	if err != nil {
		t.Fatalf("Lstat(account.key) error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ACME account key mode = %v, want 0600", info.Mode().Perm())
	}
	second, err := manager.loadOrCreateACMEAccount()
	if err != nil {
		t.Fatalf("reload ACME account error = %v", err)
	}
	firstKey, err := first.key.Bytes()
	if err != nil {
		t.Fatalf("encode first ACME account key: %v", err)
	}
	secondKey, err := second.key.Bytes()
	if err != nil {
		t.Fatalf("encode reloaded ACME account key: %v", err)
	}
	if !bytes.Equal(secondKey, firstKey) {
		t.Fatal("ACME account key changed after reload")
	}
}

func TestNewDNSProviderRestoresEnvironmentAfterConstruction(t *testing.T) {
	t.Setenv("CF_DNS_API_TOKEN", "ambient-token")
	if _, err := NewDNSProvider("cloudflare", map[string]string{"CF_DNS_API_TOKEN": "configured-token"}); err != nil {
		t.Fatalf("NewDNSProvider() error = %v", err)
	}
	if got := os.Getenv("CF_DNS_API_TOKEN"); got != "ambient-token" {
		t.Fatalf("CF_DNS_API_TOKEN after provider construction = %q, want prior environment value", got)
	}
}

func TestNewDNSProviderRejectsInvalidEnvironmentNameWithoutLeakingCredential(t *testing.T) {
	_, err := NewDNSProvider("rfc2136", map[string]string{"INVALID=DNS_VARIABLE": "not-a-secret"})
	if err == nil || !strings.Contains(err.Error(), "set DNS credential variable INVALID=DNS_VARIABLE") {
		t.Fatalf("NewDNSProvider() error = %v, want a name-only environment setup error", err)
	}
	if strings.Contains(err.Error(), "not-a-secret") {
		t.Fatal("NewDNSProvider() included a credential value in its error")
	}
}

func TestUnsignedRFC2136ProviderWarnsOnceAcrossAliases(t *testing.T) {
	t.Setenv("DNSUPDATE_TSIG_KEY", "")
	t.Setenv("DNSUPDATE_TSIG_SECRET", "")
	t.Setenv("RFC2136_TSIG_KEY", "")
	t.Setenv("RFC2136_TSIG_SECRET", "")
	previousOnce := rfc2136UnsignedWarning
	rfc2136UnsignedWarning = &sync.Once{}
	t.Cleanup(func() { rfc2136UnsignedWarning = previousOnce })
	previousWriter, previousFlags, previousPrefix := log.Writer(), log.Flags(), log.Prefix()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})

	for _, testCase := range []struct {
		name        string
		credentials map[string]string
	}{
		{"rfc2136", map[string]string{"DNSUPDATE_NAMESERVER": "127.0.0.1:5300"}},
		{"dnsupdate", map[string]string{"RFC2136_NAMESERVER": "127.0.0.1:5300"}},
	} {
		if _, err := NewDNSProvider(testCase.name, testCase.credentials); err != nil {
			t.Fatalf("NewDNSProvider(%q) error = %v", testCase.name, err)
		}
	}
	if got := strings.Count(output.String(), "WARN rfc2136: unsigned update"); got != 1 {
		t.Fatalf("unsigned warning count = %d, want 1; log = %q", got, output.String())
	}
}

func TestRFC2136ProviderSendsSignedInsertAndRemove(t *testing.T) {
	const keyName = "acme.example.test."
	const secret = "dGVzdC1zZWNyZXQ="
	address, updates := startRFC2136TestServer(t, map[string]string{keyName: secret})

	provider, err := NewDNSProvider("rfc2136", map[string]string{
		"DNSUPDATE_NAMESERVER":        address,
		"DNSUPDATE_ZONES":             "example.test",
		"DNSUPDATE_TSIG_KEY":          keyName,
		"DNSUPDATE_TSIG_SECRET":       secret,
		"DNSUPDATE_TSIG_ALGORITHM":    dns.HmacSHA256,
		"DNSUPDATE_DNS_TIMEOUT":       "2",
		"DNSUPDATE_SEQUENCE_INTERVAL": "0",
	})
	if err != nil {
		t.Fatalf("construct RFC2136 provider: %v", err)
	}
	ctx := context.Background()
	if err := provider.Present(ctx, "www.example.test", "token", "key-authorization"); err != nil {
		t.Fatalf("present challenge: %v", err)
	}
	if err := provider.CleanUp(ctx, "www.example.test", "token", "key-authorization"); err != nil {
		t.Fatalf("remove challenge: %v", err)
	}

	got := <-updates
	if got.action != "insert" || got.owner != "_acme-challenge.www.example.test." || got.class != dns.ClassINET || got.value == "" {
		t.Fatalf("insert update = %#v", got)
	}
	removed := <-updates
	if removed.action != "remove" || removed.owner != got.owner || removed.value != got.value || removed.class != dns.ClassNONE {
		t.Fatalf("remove update = %#v, want deletion of only inserted challenge", removed)
	}
}

func TestRFC2136ProviderRejectsWrongTSIGKey(t *testing.T) {
	const keyName = "acme.example.test."
	const expectedSecret = "dGVzdC1zZWNyZXQ="
	address, _ := startRFC2136TestServer(t, map[string]string{keyName: expectedSecret})
	provider, err := NewDNSProvider("dnsupdate", map[string]string{
		"DNSUPDATE_NAMESERVER":     address,
		"DNSUPDATE_ZONES":          "example.test",
		"DNSUPDATE_TSIG_KEY":       keyName,
		"DNSUPDATE_TSIG_SECRET":    "d3Jvbmctc2VjcmV0",
		"DNSUPDATE_TSIG_ALGORITHM": dns.HmacSHA256,
	})
	if err != nil {
		t.Fatalf("construct RFC2136 provider: %v", err)
	}
	err = provider.Present(context.Background(), "www.example.test", "token", "key-authorization")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "bad signature") {
		t.Fatalf("wrong TSIG key error = %v, want a bad-signature rejection", err)
	}
}

func TestRFC2136ProviderSupportsUnsignedAndLegacyEnvironmentNames(t *testing.T) {
	address, updates := startRFC2136TestServer(t, nil)
	provider, err := NewDNSProvider("dnsupdate", map[string]string{
		"RFC2136_NAMESERVER": address,
		"RFC2136_ZONES":      "example.test",
	})
	if err != nil {
		t.Fatalf("construct provider with legacy RFC2136 environment names: %v", err)
	}
	if err := provider.Present(context.Background(), "www.example.test", "token", "key-authorization"); err != nil {
		t.Fatalf("unsigned update: %v", err)
	}
	if got := <-updates; got.action != "insert" {
		t.Fatalf("unsigned update action = %q, want insert", got.action)
	}
	if nameserver, err := parseNameserver("ns.example.test"); err != nil || nameserver != "ns.example.test:53" {
		t.Fatalf("nameserver default port = %q, %v; want ns.example.test:53", nameserver, err)
	}
}

type rfc2136Update struct {
	action string
	owner  string
	value  string
	class  uint16
}

func startRFC2136TestServer(t *testing.T, secrets map[string]string) (string, <-chan rfc2136Update) {
	t.Helper()
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for RFC2136 test server: %v", err)
	}
	updates := make(chan rfc2136Update, 8)
	server := &dns.Server{
		PacketConn: packet,
		TsigSecret: secrets,
		MsgAcceptFunc: func(header dns.Header) dns.MsgAcceptAction {
			if int(header.Bits>>11)&0xF == dns.OpcodeUpdate {
				return dns.MsgAccept
			}
			return dns.DefaultMsgAcceptFunc(header)
		},
		Handler: dns.HandlerFunc(func(writer dns.ResponseWriter, request *dns.Msg) {
			if request.Opcode == dns.OpcodeUpdate {
				if writer.TsigStatus() != nil {
					response := new(dns.Msg).SetReply(request)
					response.SetTsig("acme.example.test.", dns.HmacSHA256, 300, time.Now().Unix())
					response.IsTsig().Error = dns.RcodeBadSig
					if err := writer.WriteMsg(response); err != nil {
						t.Errorf("write BADSIG response: %v", err)
					}
					return
				}
				for _, record := range request.Ns {
					text, isTXT := record.(*dns.TXT)
					if !isTXT {
						continue
					}
					if record.Header().Class != dns.ClassINET && record.Header().Class != dns.ClassNONE {
						continue
					}
					action := "remove"
					if record.Header().Class == dns.ClassINET {
						action = "insert"
					}
					value := ""
					if len(text.Txt) > 0 {
						value = text.Txt[0]
					}
					updates <- rfc2136Update{action: action, owner: text.Hdr.Name, value: value, class: text.Hdr.Class}
				}
			}
			response := new(dns.Msg).SetReply(request)
			_ = writer.WriteMsg(response)
		}),
	}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.ShutdownContext(ctx)
	})
	return packet.LocalAddr().String(), updates
}
