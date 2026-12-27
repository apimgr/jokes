package overlay

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const fakeTorHelperEnv = "JOKES_TEST_FAKE_TOR_HELPER"

func TestTorLifecycleRecoversAndCloses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Tor launcher uses a POSIX shell")
	}

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	dataDir := filepath.Join(root, "data", "tor")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeTorHelperEnv, "1")
	t.Setenv("JOKES_TEST_FAKE_TOR_STATE", stateDir)
	t.Setenv("JOKES_TEST_FAKE_TOR_DATA", dataDir)
	t.Setenv("JOKES_TEST_TOR_AUTH_FAILURES", "1")

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "fake-tor")
	script := "#!/bin/sh\nexec " + shellQuote(testBinary) + " -test.run='^TestFakeTorProviderProcess$'\n"
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	manager, err := StartTor(context.Background(), TorConfig{
		Binary: launcher, ConfigDir: filepath.Join(root, "config"),
		DataDir: filepath.Join(root, "data"), LogDir: filepath.Join(root, "logs"),
		BackendHandler: http.NotFoundHandler(), StartupTimeout: 10 * time.Second,
		BootstrapTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartTor() error = %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = manager.Close()
		}
	})

	authFailedPID := waitForFakeTorPID(t, stateDir, 1)
	firstPID := waitForFakeTorPID(t, stateDir, 2)
	waitForTorHealthy(t, manager)
	if firstPID == authFailedPID {
		t.Fatalf("Tor reused PID %d after a control authentication failure", firstPID)
	}
	if got := manager.Address(); !validOnionAddress(got) {
		t.Fatalf("healthy Tor address = %q, want a v3 onion address", got)
	}
	firstAddress := manager.Address()

	for _, name := range []string{"control_port", "control_auth_cookie"} {
		if err := os.Remove(filepath.Join(dataDir, name)); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove stale Tor control file %s: %v", name, err)
		}
	}
	process, err := os.FindProcess(firstPID)
	if err != nil {
		t.Fatalf("find fake Tor process %d: %v", firstPID, err)
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill fake Tor process %d: %v", firstPID, err)
	}

	secondPID := waitForFakeTorPID(t, stateDir, 3)
	if secondPID == firstPID {
		t.Fatalf("restarted Tor reused the same process ID %d", firstPID)
	}
	waitForTorHealthy(t, manager)
	if manager.State() != "healthy" {
		t.Fatalf("recovered Tor state = %q, want healthy", manager.State())
	}
	if got := manager.Address(); got != firstAddress {
		t.Fatalf("Tor address after provider restart = %q, want persisted address %q", got, firstAddress)
	}

	updatedConfig := manager.configSnapshot()
	updatedConfig.ConfigDir = filepath.Dir(updatedConfig.ConfigDir)
	updatedConfig.DataDir = filepath.Dir(updatedConfig.DataDir)
	updatedConfig.VirtualPort = 81
	if err := manager.UpdateConfig(updatedConfig); err != nil {
		t.Fatalf("UpdateConfig() error = %v", err)
	}
	updatedPID := waitForFakeTorPID(t, stateDir, 4)
	waitForTorHealthy(t, manager)
	if got, err := os.ReadFile(filepath.Join(updatedConfig.ConfigDir, "tor", "torrc")); err != nil {
		t.Fatalf("read updated torrc: %v", err)
	} else if !strings.Contains(string(got), "HiddenServicePort 81 127.0.0.1:") {
		t.Fatalf("updated torrc does not include the new virtual port: %s", got)
	}

	if err := manager.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	closed = true
	waitForFakeTorMarker(t, stateDir, "stopped-"+strconv.Itoa(updatedPID))
	if manager.State() != "stopped" {
		t.Fatalf("closed Tor state = %q, want stopped", manager.State())
	}
}

func TestFakeTorProviderProcess(t *testing.T) {
	if os.Getenv(fakeTorHelperEnv) != "1" {
		return
	}

	stateDir := os.Getenv("JOKES_TEST_FAKE_TOR_STATE")
	dataDir := os.Getenv("JOKES_TEST_FAKE_TOR_DATA")
	if stateDir == "" || dataDir == "" {
		t.Fatal("fake Tor helper paths are missing")
	}
	counterPath := filepath.Join(stateDir, "starts")
	count := 0
	if existing, err := os.ReadFile(counterPath); err == nil {
		count, err = strconv.Atoi(strings.TrimSpace(string(existing)))
		if err != nil {
			t.Fatalf("parse fake Tor start count: %v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("read fake Tor start count: %v", err)
	}
	count++
	if err := os.WriteFile(counterPath, []byte(strconv.Itoa(count)), 0o600); err != nil {
		t.Fatalf("write fake Tor start count: %v", err)
	}
	pid := os.Getpid()
	if err := os.WriteFile(filepath.Join(stateDir, fmt.Sprintf("pid-%d", count)), []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatalf("write fake Tor pid: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(dataDir, "site"), 0o700); err != nil {
		t.Fatalf("create fake Tor data directory: %v", err)
	}
	control, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on fake Tor control port: %v", err)
	}
	port := control.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(filepath.Join(dataDir, "control_port"), []byte(fmt.Sprintf("PORT=127.0.0.1:%d\n", port)), 0o600); err != nil {
		t.Fatalf("write fake Tor control port: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "control_auth_cookie"), []byte(strings.Repeat("c", 32)), 0o600); err != nil {
		t.Fatalf("write fake Tor control cookie: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "site", "hostname"), []byte(strings.Repeat("a", 56)+".onion\n"), 0o600); err != nil {
		t.Fatalf("write fake Tor onion hostname: %v", err)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	go func() {
		<-stop
		_ = os.WriteFile(filepath.Join(stateDir, "stopped-"+strconv.Itoa(pid)), []byte("stopped"), 0o600)
		_ = control.Close()
	}()
	for {
		connection, acceptErr := control.Accept()
		if acceptErr != nil {
			return
		}
		go serveFakeTorControl(connection)
	}
}

func serveFakeTorControl(connection net.Conn) {
	defer func() { _ = connection.Close() }()
	reader := bufio.NewReader(connection)
	cookie, _ := os.ReadFile(filepath.Join(os.Getenv("JOKES_TEST_FAKE_TOR_DATA"), "control_auth_cookie"))
	startData, _ := os.ReadFile(filepath.Join(os.Getenv("JOKES_TEST_FAKE_TOR_STATE"), "starts"))
	startNumber, _ := strconv.Atoi(strings.TrimSpace(string(startData)))
	authFailures, _ := strconv.Atoi(os.Getenv("JOKES_TEST_TOR_AUTH_FAILURES"))
	var clientNonce []byte
	serverNonce := []byte(strings.Repeat("s", 32))
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(command, "PROTOCOLINFO"):
			_, _ = fmt.Fprintf(connection, "250-PROTOCOLINFO 1\r\n250-AUTH METHODS=SAFECOOKIE COOKIEFILE=%q\r\n250-VERSION Tor=\"fake\"\r\n250 OK\r\n", filepath.Join(os.Getenv("JOKES_TEST_FAKE_TOR_DATA"), "control_auth_cookie"))
		case strings.HasPrefix(command, "AUTHCHALLENGE SAFECOOKIE "):
			fields := strings.Fields(command)
			if len(fields) != 3 {
				_, _ = connection.Write([]byte("512 malformed challenge\r\n"))
				continue
			}
			clientNonce, _ = hex.DecodeString(fields[2])
			serverHash := torTestCookieHash(cookie, clientNonce, serverNonce, "Tor safe cookie authentication server-to-controller hash")
			_, _ = fmt.Fprintf(connection, "250 AUTHCHALLENGE SERVERHASH=%s SERVERNONCE=%s\r\n", hex.EncodeToString(serverHash), hex.EncodeToString(serverNonce))
		case strings.HasPrefix(command, "AUTHENTICATE"):
			fields := strings.Fields(command)
			if len(fields) != 2 {
				_, _ = connection.Write([]byte("515 missing authentication response\r\n"))
				continue
			}
			got, _ := hex.DecodeString(fields[1])
			want := torTestCookieHash(cookie, clientNonce, serverNonce, "Tor safe cookie authentication controller-to-server hash")
			if !hmac.Equal(got, want) {
				_, _ = connection.Write([]byte("515 authentication failed\r\n"))
				continue
			}
			if startNumber <= authFailures {
				_, _ = connection.Write([]byte("515 authentication failed\r\n"))
				continue
			}
			_, _ = connection.Write([]byte("250 OK\r\n"))
		case strings.HasPrefix(command, "SETEVENTS"), strings.HasPrefix(command, "SETCONF "):
			_, _ = connection.Write([]byte("250 OK\r\n"))
		case strings.HasPrefix(command, "GETINFO status/bootstrap-phase"):
			_, _ = connection.Write([]byte("650 STATUS_CLIENT NOTICE BOOTSTRAP PROGRESS=100 TAG=done SUMMARY=Done\r\n650 HS_DESC UPLOADED aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.onion NO_AUTH hsdir\r\n250-status/bootstrap-phase=NOTICE BOOTSTRAP PROGRESS=100 TAG=done SUMMARY=Done\r\n250 OK\r\n"))
		case strings.HasPrefix(command, "GETINFO net/listeners/socks"):
			_, _ = connection.Write([]byte("250-net/listeners/socks=127.0.0.1:9050\r\n250 OK\r\n"))
		case strings.HasPrefix(command, "GETINFO status/circuit-established"):
			_, _ = connection.Write([]byte("250-status/circuit-established=1\r\n250 OK\r\n"))
		case strings.HasPrefix(command, "GETINFO accounting/bytes"):
			_, _ = connection.Write([]byte("250-accounting/bytes=0 0\r\n250 OK\r\n"))
		case strings.HasPrefix(command, "SIGNAL SHUTDOWN"):
			_, _ = connection.Write([]byte("250 OK\r\n"))
			if process, err := os.FindProcess(os.Getpid()); err == nil {
				_ = process.Signal(syscall.SIGTERM)
			}
		case strings.HasPrefix(command, "QUIT"):
			_, _ = connection.Write([]byte("250 closing connection\r\n"))
			return
		default:
			_, _ = connection.Write([]byte("552 unknown command\r\n"))
		}
	}
}

func torTestCookieHash(cookie, clientNonce, serverNonce []byte, label string) []byte {
	mac := hmac.New(sha256.New, []byte(label))
	mac.Write(cookie)
	mac.Write(clientNonce)
	mac.Write(serverNonce)
	return mac.Sum(nil)
}

func waitForTorHealthy(t *testing.T, manager *TorManager) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if manager.State() == "healthy" {
			return
		}
		if manager.State() == "stopped" {
			t.Fatal("Tor manager stopped before becoming healthy")
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("Tor did not become healthy before timeout; state=%q", manager.State())
}

func waitForFakeTorPID(t *testing.T, stateDir string, start int) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	path := filepath.Join(stateDir, fmt.Sprintf("pid-%d", start))
	for time.Now().Before(deadline) {
		if contents, err := os.ReadFile(path); err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(contents)))
			if parseErr != nil || pid <= 0 {
				t.Fatalf("invalid fake Tor pid %q: %v", contents, parseErr)
			}
			return pid
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("fake Tor process %d did not start", start)
	return 0
}

func waitForFakeTorMarker(t *testing.T, stateDir, marker string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(stateDir, marker)); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("fake Tor process did not write shutdown marker %q", marker)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
