package overlay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base32"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cretz/bine/control"
)

func TestTorConfigurationValidationAndFiles(t *testing.T) {
	if err := validateTorConfig(&TorConfig{}); err == nil {
		t.Fatal("validateTorConfig accepted missing directories")
	}
	cfg := TorConfig{ConfigDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data"), LogDir: t.TempDir(), BackendHandler: http.NotFoundHandler()}
	if err := validateTorConfig(&cfg); err != nil {
		t.Fatalf("validateTorConfig(defaults) error = %v", err)
	}
	if cfg.VirtualPort != 80 || cfg.StartupTimeout != time.Minute || cfg.BootstrapTimeout != 3*time.Minute || cfg.CircuitTimeout != 60 || cfg.MaxCircuits != 32 || cfg.MaxStreamsPerCircuit != 100 || cfg.NumIntroPoints != 3 || cfg.BandwidthRate != "1 MB" || cfg.BandwidthBurst != "2 MB" || cfg.MaxMonthlyBandwidth != "100 GB" {
		t.Fatalf("Tor defaults = %#v", cfg)
	}
	for _, invalid := range []TorConfig{
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), VirtualPort: 65536},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), StartupTimeout: 9 * time.Second},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), BootstrapTimeout: 29 * time.Second},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), CircuitTimeout: 301},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), MaxCircuits: 129},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), MaxStreamsPerCircuit: 501},
		{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), NumIntroPoints: 2},
	} {
		if err := validateTorConfig(&invalid); err == nil {
			t.Errorf("validateTorConfig accepted %#v", invalid)
		}
	}
	cfg.SafeLogging = false
	cfg.UseNetwork = true
	cfg.CloseCircuitOnLimit = true
	cfg.MaxMonthlyBandwidth = "unlimited"
	cfg.ConfigDir = filepath.Join(cfg.ConfigDir, "tor")
	cfg.DataDir = filepath.Join(cfg.DataDir, "tor")
	for _, directory := range []string{cfg.ConfigDir, cfg.LogDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeTorConfig(cfg, 45678); err != nil {
		t.Fatalf("writeTorConfig() error = %v", err)
	}
	configPath := filepath.Join(cfg.ConfigDir, "torrc")
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SocksPort 127.0.0.1:auto", "SocksPolicy accept 127.0.0.1", `Log notice file "` + filepath.Join(cfg.LogDir, "tor.log") + `"`, "SafeLogging 0", "DisableNetwork 1", "HiddenServiceMaxStreamsCloseCircuit 1", "HiddenServicePort 80 127.0.0.1:45678", "ExitPolicy reject *:*"} {
		if !strings.Contains(string(contents), want) {
			t.Errorf("Tor config missing %q", want)
		}
	}
	if strings.Index(string(contents), "HiddenServiceDir") > strings.Index(string(contents), "HiddenServiceVersion") {
		t.Fatal("Tor hidden service version must follow its directory")
	}
	if strings.Contains(string(contents), "AccountingMax") {
		t.Fatal("unlimited bandwidth config emitted accounting limits")
	}
	if info, err := os.Stat(configPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("Tor config mode = %v, %v", info, err)
	}
	if torLiteral("1 GB") != "1 GB" || torLiteral("1 MB\nHiddenServiceDir /tmp") != "0" {
		t.Fatal("torLiteral did not constrain values")
	}
	if resolved, err := resolveTorBinary("sh"); err != nil || resolved == "" {
		t.Fatalf("resolveTorBinary(sh) = %q, %v", resolved, err)
	}
	if _, err := resolveTorBinary("/no/such/tor"); err == nil {
		t.Fatal("resolveTorBinary accepted a missing binary")
	}
	if manager, err := StartTor(context.Background(), TorConfig{Binary: "/no/such/tor"}); err != nil || manager.State() != "no_provider" {
		t.Fatalf("StartTor(no provider) = %#v, %v", manager, err)
	}
	if err := (*TorManager)(nil).Close(); err != nil {
		t.Fatalf("nil TorManager.Close() error = %v", err)
	}
}

func TestTorOutboundClientFailsClosedWhenSOCKSUnavailable(t *testing.T) {
	requests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	manager := &TorManager{config: TorConfig{UseNetwork: true}}
	response, err := manager.GetHTTPClient(true).Get(server.URL)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("Tor outbound client fell back to a direct connection while SOCKS was unavailable")
	}
	select {
	case <-requests:
		t.Fatal("request reached the clearnet destination without Tor")
	default:
	}
	response, err = manager.GetHTTPClient(false).Get(server.URL)
	if err != nil {
		t.Fatalf("explicit direct client error = %v", err)
	}
	_ = response.Body.Close()
	select {
	case <-requests:
	default:
		t.Fatal("explicit direct client did not reach its destination")
	}
}

func TestTorParsingControlAndCircuitHelpers(t *testing.T) {
	if parseTorSOCKSAddress("250-net/listeners/socks=127.0.0.1:9050\n250 OK\n") != "127.0.0.1:9050" {
		t.Fatal("parseTorSOCKSAddress did not accept the loopback SOCKS listener")
	}
	for _, response := range []string{"250-net/listeners/socks=0.0.0.0:9050", "250-net/listeners/socks=127.0.0.1", "250 OK"} {
		if got := parseTorSOCKSAddress(response); got != "" {
			t.Errorf("parseTorSOCKSAddress(%q) = %q", response, got)
		}
	}
	if !validOnionAddress(strings.Repeat("a", 56)+".onion") || validOnionAddress("invalid.onion") || validOnionAddress(strings.Repeat("A", 56)+".onion") {
		t.Fatal("validOnionAddress validation mismatch")
	}
	if got := torInfoValue([]*control.KeyVal{control.NewKeyVal("status/bootstrap-phase", "NOTICE BOOTSTRAP PROGRESS=100")}, "status/bootstrap-phase"); !strings.Contains(got, "PROGRESS=100") {
		t.Fatalf("torInfoValue() = %q, want bootstrap progress", got)
	}
	if id, ok := TorCircuitID(testAddr("tor:42")); !ok || id != "42" {
		t.Fatalf("TorCircuitID(tor) = %q, %t", id, ok)
	}
	for _, address := range []net.Addr{nil, testAddr("127.0.0.1:1234")} {
		if id, ok := TorCircuitID(address); ok || id != "" {
			t.Errorf("TorCircuitID(%v) = %q, %t", address, id, ok)
		}
	}
	manager := &TorManager{state: "starting"}
	manager.setUnavailable()
	if manager.State() != "unavailable" {
		t.Fatalf("setUnavailable() state = %q", manager.State())
	}
	manager.stopped = true
	manager.setUnavailable()
	if manager.State() != "unavailable" {
		t.Fatal("setUnavailable changed a stopped manager")
	}
}

func TestTorControlFilesAndProxyProtocol(t *testing.T) {
	root := t.TempDir()
	controlPath := filepath.Join(root, "control_port")
	if err := os.WriteFile(controlPath, []byte("PORT=127.0.0.1:9051\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	port, err := waitTorControlPort(context.Background(), controlPath, nil)
	if err != nil || port != 9051 {
		t.Fatalf("waitTorControlPort() = %d, %v", port, err)
	}
	if err := os.WriteFile(controlPath, []byte("ignored\nPORT=127.0.0.1:9051\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	malformedDone := make(chan struct{})
	close(malformedDone)
	if _, err := waitTorControlPort(context.Background(), controlPath, malformedDone); err == nil {
		t.Fatal("waitTorControlPort accepted extra content around the control endpoint")
	}
	if err := os.WriteFile(controlPath, []byte("PORT=127.0.0.1:70000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	if _, err := waitTorControlPort(context.Background(), controlPath, done); err == nil {
		t.Fatal("waitTorControlPort accepted an invalid port after process exit")
	}
	onionPath := filepath.Join(root, "hostname")
	onion := strings.Repeat("a", 56) + ".onion"
	if err := os.WriteFile(onionPath, []byte(onion+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := waitOnionAddress(context.Background(), onionPath, nil); err != nil || got != onion {
		t.Fatalf("waitOnionAddress() = %q, %v", got, err)
	}
	if _, err := waitOnionAddress(context.Background(), filepath.Join(root, "missing"), done); err == nil {
		t.Fatal("waitOnionAddress accepted a missing hostname after process exit")
	}

	server, client := net.Pipe()
	proxy := newProxyProtocolListener(&singleConnListener{conn: server})
	go func() {
		defer func() { _ = client.Close() }()
		_, _ = io.WriteString(client, "PROXY TCP6 2001:db8::42 2001:db8::1 443 80\r\npayload")
	}()
	connection, err := proxy.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	defer func() { _ = client.Close() }()
	if id, ok := TorCircuitID(connection.RemoteAddr()); !ok || id == "" {
		t.Fatalf("PROXY remote address = %v", connection.RemoteAddr())
	}
	payload, err := io.ReadAll(connection)
	if err != nil || string(payload) != "payload" {
		t.Fatalf("PROXY payload = %q, %v", payload, err)
	}
}

func TestVanitySearchPersistsPrivateCandidateAndReportsProgress(t *testing.T) {
	directory := t.TempDir()
	var search VanitySearch
	if err := search.Start(directory, "a", 1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var status VanityStatus
	for time.Now().Before(deadline) {
		status = search.Status()
		if len(status.Candidates) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(status.Candidates) != 1 || !strings.HasPrefix(status.Candidates[0], "a") || !validOnionAddress(status.Candidates[0]) {
		t.Fatalf("vanity search status = %+v", status)
	}
	search.Stop()
	keyDir := filepath.Join(directory, "vanity", strings.TrimSuffix(status.Candidates[0], ".onion"))
	for _, name := range []string{"hs_ed25519_secret_key", "hs_ed25519_public_key", "hostname"} {
		info, err := os.Stat(filepath.Join(keyDir, name))
		if err != nil {
			t.Fatalf("stat candidate %s: %v", name, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("candidate %s mode = %o, want 600", name, info.Mode().Perm())
		}
	}
}

func TestGeneratedVanityAddressPassesHostnameValidation(t *testing.T) {
	privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	address := onionAddress(privateKey.Public().(ed25519.PublicKey))
	decoded, decodeErr := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSuffix(address, ".onion")))
	if decodeErr != nil || len(decoded) != ed25519.PublicKeySize+3 {
		t.Fatalf("generated address %q decoded length = %d, error = %v", address, len(decoded), decodeErr)
	}
	if decoded[len(decoded)-1] != 3 {
		t.Fatalf("generated address %q version = %d, want 3", address, decoded[len(decoded)-1])
	}
	if _, err := VanityAddressFromHostname(address); err != nil {
		t.Fatalf("generated onion address %q failed validation: %v", address, err)
	}
}

func TestTorVanityCandidateResolution(t *testing.T) {
	dataDir := t.TempDir()
	vanityDir := filepath.Join(dataDir, "vanity")
	if err := os.MkdirAll(vanityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	addresses := make([]string, 2)
	for i, seed := range []byte{'a', 'b'} {
		privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
		addresses[i] = onionAddress(privateKey.Public().(ed25519.PublicKey))
		if err := os.Mkdir(filepath.Join(vanityDir, strings.TrimSuffix(addresses[i], ".onion")), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	manager := &TorManager{config: TorConfig{DataDir: dataDir}}

	resolved, err := manager.resolveCandidate(addresses[0])
	if err != nil {
		t.Fatalf("resolveCandidate(%q) error = %v", addresses[0], err)
	}
	want := filepath.Join(vanityDir, strings.TrimSuffix(addresses[0], ".onion"))
	if resolved != want {
		t.Fatalf("resolveCandidate(%q) = %q, want %q", addresses[0], resolved, want)
	}
	if _, err := manager.resolveCandidate(""); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("resolveCandidate(\"\") error = %v, want ambiguous candidate error", err)
	}
}

func TestImportVanityKeysRejectsRelativeAndMalformedPaths(t *testing.T) {
	manager := &TorManager{config: TorConfig{DataDir: t.TempDir()}, state: "running"}
	if _, err := manager.ImportVanityKeys("relative/keys"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("ImportVanityKeys(relative) error = %v, want absolute-path error", err)
	}
	if _, err := manager.ImportVanityKeys(t.TempDir()); err == nil {
		t.Fatal("ImportVanityKeys accepted a directory without Tor key files")
	}
}

func TestReplaceTorKeyDirectoryPreservesPreviousIdentity(t *testing.T) {
	parent := t.TempDir()
	site := filepath.Join(parent, "site")
	source := filepath.Join(parent, "candidate")
	writeTestTorKeyFiles(t, site, "old")
	writeTestTorKeyFiles(t, source, "new")

	backup, err := replaceTorKeyDirectory(site, source)
	if err != nil {
		t.Fatalf("replaceTorKeyDirectory() error = %v", err)
	}
	oldKey, err := os.ReadFile(filepath.Join(backup, torKeyFiles[0]))
	if err != nil || string(oldKey) != "old-"+torKeyFiles[0] {
		t.Fatalf("previous key in backup = %q, %v", oldKey, err)
	}
	newKey, err := os.ReadFile(filepath.Join(site, torKeyFiles[0]))
	if err != nil || string(newKey) != "new-"+torKeyFiles[0] {
		t.Fatalf("installed key = %q, %v", newKey, err)
	}
}

func TestReplaceTorKeyDirectoryRestoresPreviousIdentityOnFailure(t *testing.T) {
	parent := t.TempDir()
	site := filepath.Join(parent, "site")
	source := filepath.Join(parent, "candidate")
	writeTestTorKeyFiles(t, site, "old")
	writeTestTorKeyFiles(t, source, "new")

	failedInstall := false
	rename := func(old, new string) error {
		if strings.HasPrefix(filepath.Base(old), ".tor-site-stage-") && new == site && !failedInstall {
			failedInstall = true
			return os.ErrPermission
		}
		return os.Rename(old, new)
	}
	if _, err := replaceTorKeyDirectoryWithRename(site, source, rename); err == nil {
		t.Fatal("replaceTorKeyDirectoryWithRename() succeeded after injected install failure")
	}
	if !failedInstall {
		t.Fatal("injected install failure was not reached")
	}
	oldKey, err := os.ReadFile(filepath.Join(site, torKeyFiles[0]))
	if err != nil || string(oldKey) != "old-"+torKeyFiles[0] {
		t.Fatalf("previous key after rollback = %q, %v", oldKey, err)
	}
}

func writeTestTorKeyFiles(t *testing.T, directory, value string) {
	t.Helper()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range torKeyFiles {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value+"-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVanitySearchValidatesPrefixAndStops(t *testing.T) {
	var search VanitySearch
	for _, prefix := range []string{"", "ABCDEFG", "a0", "1234567"} {
		if err := search.Start(t.TempDir(), prefix, 1); err == nil {
			t.Errorf("Start(%q) unexpectedly succeeded", prefix)
		}
	}
	if err := search.Start(t.TempDir(), "aaaaaa", 1); err != nil {
		t.Fatal(err)
	}
	if !search.Stop() {
		t.Fatal("Stop() did not report the running search")
	}
	// A canceled search must finish its worker before a new search is allowed.
	deadline := time.Now().Add(time.Second)
	for search.Status().State == "running" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := search.Start(t.TempDir(), "b", 1); err != nil {
		t.Fatalf("Start() after stop = %v", err)
	}
	search.Stop()
}

func TestTorBandwidthLimitParsing(t *testing.T) {
	for value, want := range map[string]uint64{"100 GB": 100_000_000_000, "50 MB": 50_000_000, "2 TB": 2_000_000_000_000} {
		got, err := parseBandwidthLimit(value)
		if err != nil || got != want {
			t.Errorf("parseBandwidthLimit(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
	for _, value := range []string{"unlimited", "", "0 GB", "bad"} {
		if _, err := parseBandwidthLimit(value); value == "unlimited" || value == "" {
			if err != nil {
				t.Errorf("parseBandwidthLimit(%q) error = %v", value, err)
			}
		} else if err == nil {
			t.Errorf("parseBandwidthLimit(%q) unexpectedly succeeded", value)
		}
	}
}

func TestTorBandwidthWarningThresholds(t *testing.T) {
	percent, warnings := bandwidthThresholds(950, 1000, []int{80, 90})
	if percent != 95 || len(warnings) != 1 || warnings[0] != 95 {
		t.Fatalf("bandwidth threshold result = %.1f, %v", percent, warnings)
	}
	_, warnings = bandwidthThresholds(1000, 1000, nil)
	if len(warnings) != 3 || warnings[0] != 80 || warnings[1] != 90 || warnings[2] != 95 {
		t.Fatalf("bandwidth thresholds at limit = %v", warnings)
	}
	if _, warnings = bandwidthThresholds(1000, 0, nil); len(warnings) != 0 {
		t.Fatalf("unlimited bandwidth generated warnings: %v", warnings)
	}
}

func TestTorBootstrapProgressParsing(t *testing.T) {
	for _, test := range []struct {
		response string
		want     int
	}{
		{"250-status/bootstrap-phase=NOTICE PROGRESS=0 TAG=starting", 0},
		{"250-status/bootstrap-phase=NOTICE PROGRESS=73 TAG=loading", 73},
		{"250-status/bootstrap-phase=NOTICE PROGRESS=100 TAG=done", 100},
	} {
		got, ok := parseBootstrapPercent(test.response)
		if !ok || got != test.want {
			t.Errorf("parseBootstrapPercent(%q) = %d, %t", test.response, got, ok)
		}
	}
	for _, response := range []string{"250 OK", "PROGRESS=101", "PROGRESS=bad"} {
		if _, ok := parseBootstrapPercent(response); ok {
			t.Errorf("parseBootstrapPercent(%q) unexpectedly succeeded", response)
		}
	}
}

func TestI2PConfigurationAndKeyFiles(t *testing.T) {
	if err := validateI2PConfig(&I2PConfig{}); err == nil {
		t.Fatal("validateI2PConfig accepted missing configuration")
	}
	cfg := I2PConfig{ConfigDir: t.TempDir(), DataDir: t.TempDir(), LogDir: t.TempDir(), BackendHandler: http.NotFoundHandler()}
	if err := validateI2PConfig(&cfg); err != nil {
		t.Fatalf("validateI2PConfig(defaults) error = %v", err)
	}
	if cfg.VirtualPort != 80 || cfg.InboundLength != 3 || cfg.OutboundLength != 3 || cfg.InboundQuantity != 5 || cfg.OutboundQuantity != 5 || cfg.SignatureType != 7 {
		t.Fatalf("I2P defaults = %#v", cfg)
	}
	for _, address := range []string{"127.0.0.1:7656", "[::1]:7656", "localhost:7656"} {
		if err := validateLocalSAMAddress(address); err != nil {
			t.Errorf("validateLocalSAMAddress(%q) error = %v", address, err)
		}
	}
	for _, address := range []string{"", "0.0.0.0:7656", "192.0.2.4:7656", "127.0.0.1:0", "127.0.0.1:nope", "localhost"} {
		if err := validateLocalSAMAddress(address); err == nil {
			t.Errorf("validateLocalSAMAddress(%q) succeeded", address)
		}
	}
	if err := validateI2PConfig(&I2PConfig{ConfigDir: "c", DataDir: "d", LogDir: "l", BackendHandler: http.NotFoundHandler(), InboundLength: 8}); err == nil {
		t.Fatal("validateI2PConfig accepted an invalid tunnel length")
	}
	cfg.ConfigDir = filepath.Join(cfg.ConfigDir, "i2p")
	cfg.LogDir = filepath.Join(cfg.LogDir, "i2p")
	if err := os.MkdirAll(cfg.LogDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeI2PConfig(cfg, 7656); err != nil {
		t.Fatalf("writeI2PConfig() error = %v", err)
	}
	configData, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "i2pd.conf"))
	if err != nil || !strings.Contains(string(configData), "port = 7656") || !strings.Contains(string(configData), "notransit = true") {
		t.Fatalf("I2P config = %q, %v", configData, err)
	}
	if info, err := os.Stat(filepath.Join(cfg.ConfigDir, "i2pd.conf")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("I2P config mode = %v, %v", info, err)
	}
	port, err := reserveLoopbackPort()
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("reserveLoopbackPort() = %d, %v", port, err)
	}
	if _, err := resolveI2PBinary("sh"); err != nil {
		t.Fatalf("resolveI2PBinary(sh) error = %v", err)
	}
	if _, err := resolveI2PBinary("/no/such/i2pd"); err == nil {
		t.Fatal("resolveI2PBinary accepted a missing binary")
	}
}

func TestI2PSAMHelpersAndDestinationKeyValidation(t *testing.T) {
	fields := samFields("SESSION STATUS RESULT=OK MESSAGE=ready")
	if fields["RESULT"] != "OK" || fields["MESSAGE"] != "ready" || len(samFields("STATUS")) != 0 {
		t.Fatalf("samFields() = %#v", fields)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Minute))
	defer cancel()
	if deadline, ok := ctx.Deadline(); !ok || !deadlineFor(ctx).Equal(deadline) {
		t.Fatal("deadlineFor did not preserve the context deadline")
	}
	if !deadlineFor(context.Background()).After(time.Now()) {
		t.Fatal("deadlineFor did not return a future deadline")
	}
	raw := make([]byte, 387)
	if decoded, err := decodeI2PPrivateKey([]byte(base64.StdEncoding.EncodeToString(raw))); err != nil || len(decoded) != 387 {
		t.Fatalf("decodeI2PPrivateKey(valid) length=%d error=%v", len(decoded), err)
	}
	for _, invalid := range [][]byte{nil, []byte("not base64"), []byte(base64.StdEncoding.EncodeToString([]byte("short")))} {
		if _, err := decodeI2PPrivateKey(invalid); err == nil {
			t.Errorf("decodeI2PPrivateKey(%q) succeeded", invalid)
		}
	}
	if _, err := decodeI2PPrivateKey([]byte(base64.StdEncoding.EncodeToString(append(append([]byte(nil), raw[:385]...), 0xff, 0xff)))); err == nil {
		t.Fatal("decodeI2PPrivateKey accepted a certificate length beyond the key")
	}
	key := []byte(base64.StdEncoding.EncodeToString(raw))
	path := filepath.Join(t.TempDir(), "destination.key")
	if err := writeI2PKey(path, key); err != nil {
		t.Fatalf("writeI2PKey() error = %v", err)
	}
	if loaded, err := readI2PKey(path); err != nil || string(loaded) != string(key) {
		t.Fatalf("readI2PKey() = %d bytes, %v", len(loaded), err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("I2P key mode = %v, %v", info, err)
	}
	if err := writeI2PKey(filepath.Join(t.TempDir(), "bad.key"), []byte("bad")); err == nil {
		t.Fatal("writeI2PKey accepted an invalid destination key")
	}
	if _, err := readI2PKey(filepath.Join(t.TempDir(), "missing.key")); err == nil {
		t.Fatal("readI2PKey accepted a missing key")
	}
	if got := i2pAddress([]byte("destination")); !strings.HasSuffix(got, ".b32.i2p") || len(got) != 60 {
		t.Fatalf("i2pAddress() = %q", got)
	}
	if got := randomHex(12); len(got) != 24 {
		t.Fatalf("randomHex() length = %d", len(got))
	}
}

func TestI2PSAMHandshakeAndSessionCommands(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HELLO REPLY RESULT=OK VERSION=3.3\n")
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "DEST REPLY PUB=public PRIV=private\n")
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "SESSION STATUS RESULT=OK\n")
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "STREAM STATUS RESULT=OK\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, reader, err := samDial(ctx, listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	key, err := samGenerateDestination(conn, reader, 7)
	if err != nil || string(key) != "private" {
		t.Fatalf("samGenerateDestination() = %q, %v", key, err)
	}
	cfg := I2PConfig{InboundLength: 3, OutboundLength: 3, InboundQuantity: 5, OutboundQuantity: 5}
	if sessionID, err := samCreateSession(ctx, conn, reader, "test-session", key, cfg); err != nil || sessionID != "test-session" {
		t.Fatalf("samCreateSession() error = %v", err)
	}
	if err := samForward(ctx, conn, reader, "test-session", 45678); err != nil {
		t.Fatalf("samForward() error = %v", err)
	}
}

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }

type singleConnListener struct{ conn net.Conn }

func (l *singleConnListener) Accept() (net.Conn, error) { return l.conn, nil }
func (*singleConnListener) Close() error                { return nil }
func (*singleConnListener) Addr() net.Addr              { return testAddr("local") }
