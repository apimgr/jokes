package ssl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBINDTSIGKey(t *testing.T) {
	const contents = `key "acme.example.test." {
    algorithm hmac-sha256;
    secret "dGVzdC1zZWNyZXQ=";
};
`
	got, err := parseDNSUpdateTSIGFile(contents)
	if err != nil {
		t.Fatalf("parseDNSUpdateTSIGFile() error = %v", err)
	}
	if got.Key != "acme.example.test." || got.Secret != "dGVzdC1zZWNyZXQ=" || got.Algorithm != "hmac-sha256." || got.Nameserver != "" {
		t.Fatalf("parsed BIND key = %#v", got)
	}
}

func TestParseCertbotTSIGKey(t *testing.T) {
	const contents = `# certbot RFC2136 credentials
dns_rfc2136_server = 192.0.2.53
dns_rfc2136_name = acme.example.test.
dns_rfc2136_secret = dGVzdC1zZWNyZXQ=
dns_rfc2136_port = 5353
dns_rfc2136_algorithm = HMAC-SHA512
dns_rfc2136_sign_query = True
ignored_option = ignored
`
	got, err := parseDNSUpdateTSIGFile(contents)
	if err != nil {
		t.Fatalf("parseDNSUpdateTSIGFile() error = %v", err)
	}
	if got.Key != "acme.example.test." || got.Secret != "dGVzdC1zZWNyZXQ=" || got.Algorithm != "hmac-sha512." || got.Nameserver != "192.0.2.53:5353" {
		t.Fatalf("parsed certbot key = %#v", got)
	}
}

func TestParseCertbotTSIGKeyRejectsImplicitAndExplicitMD5(t *testing.T) {
	base := "dns_rfc2136_server = ns.example.test\ndns_rfc2136_name = acme.example.test.\ndns_rfc2136_secret = dGVzdC1zZWNyZXQ=\n"
	for name, suffix := range map[string]string{
		"implicit md5": "",
		"explicit md5": "dns_rfc2136_algorithm = HMAC-MD5\n",
	} {
		if _, err := parseDNSUpdateTSIGFile(base + suffix); err == nil || !strings.Contains(err.Error(), "MD5") {
			t.Errorf("%s error = %v, want a safe MD5 rejection", name, err)
		}
	}
}

func TestReadDNSUpdateTSIGFileRejectsNonRegularAndSymlink(t *testing.T) {
	root := t.TempDir()
	if _, err := ReadDNSUpdateTSIGFile(root); err == nil {
		t.Fatal("directory was accepted as a TSIG key file")
	}
	target := filepath.Join(root, "key.conf")
	if err := os.WriteFile(target, []byte("not a TSIG key"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "key-link.conf")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, err := ReadDNSUpdateTSIGFile(link); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("symlink read error = %v, want non-regular rejection", err)
	}
}

func TestReadDNSUpdateTSIGFileIsReadOnlyAndReportsReadableMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.conf")
	contents := []byte(`key "acme.example.test." { algorithm hmac-sha256; secret "dGVzdC1zZWNyZXQ="; };`)
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadDNSUpdateTSIGFile(path)
	if err != nil {
		t.Fatalf("ReadDNSUpdateTSIGFile() error = %v", err)
	}
	if !got.GroupOrOtherReadable {
		t.Fatal("readable mode was not reported")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(contents) {
		t.Fatal("TSIG file was modified during import")
	}
}

func TestTSIGImportErrorsDoNotExposeSecrets(t *testing.T) {
	secret := "private-secret-not-base64"
	_, err := parseDNSUpdateTSIGFile("key \"name\" { algorithm hmac-sha256; secret \"" + secret + "\"; };")
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("parse error = %v, must not expose secret", err)
	}
}
