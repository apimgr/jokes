package overlay

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeI2PSAMRouter struct {
	listener        net.Listener
	mu              sync.Mutex
	online          bool
	active          map[net.Conn]int
	nextID          int
	creates         []int
	forwards        []int
	forwardCommands []string
	sessionIDs      []string
	forwardIDs      []string
	duplicateIDOnce bool
}

func TestI2PModelAStartupFailureRemainsRecoverable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake i2pd executable uses a POSIX shell")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "fake-i2pd")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	service, err := StartI2P(context.Background(), I2PConfig{
		Enabled: true, Binary: binary, SAMAddress: "127.0.0.1:7656",
		ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data"), LogDir: filepath.Join(root, "logs"),
		BackendHandler: http.NotFoundHandler(), BootstrapTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartI2P() must preserve a recoverable manager after provider startup failure: %v", err)
	}
	t.Cleanup(func() { _ = service.Close() })
	if service.Provider() != I2PProviderI2PD {
		t.Fatalf("provider = %q, want managed i2pd", service.Provider())
	}
	waitI2PState(t, service, "error", 3*time.Second)
	if message := service.LastError(); message == "" || !strings.Contains(message, "i2pd exited before SAM was ready (exit status 7)") {
		t.Fatalf("failed Model-A startup diagnostic = %q, want child exit status", message)
	}
}

func TestSAMSessionBuildTimeoutIsRetryableOnceByCaller(t *testing.T) {
	control, peer := net.Pipe()
	defer func() { _ = control.Close() }()
	defer func() { _ = peer.Close() }()
	reader := bufio.NewReader(control)
	go func() {
		_, _ = io.Copy(io.Discard, peer)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := samCreateSession(ctx, control, reader, "site-1", []byte("private"), I2PConfig{})
	if !errors.Is(err, errI2PSessionBuildTimeout) {
		t.Fatalf("samCreateSession() error = %v, want timeout sentinel", err)
	}
}

func TestSAMControlSocketLossIsReported(t *testing.T) {
	control, peer := net.Pipe()
	defer func() { _ = control.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lost := make(chan error, 1)
	monitorSAMSocket(ctx, control, "control", lost)
	_ = peer.Close()
	select {
	case err := <-lost:
		if err == nil || !strings.Contains(err.Error(), "I2P SAM control socket lost") {
			t.Fatalf("socket-loss error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("closed SAM control socket was not detected")
	}
}

func newFakeI2PSAMRouter(t *testing.T) *fakeI2PSAMRouter {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	router := &fakeI2PSAMRouter{listener: listener, online: true, active: make(map[net.Conn]int)}
	t.Cleanup(func() { _ = listener.Close() })
	go router.accept()
	return router
}

func (router *fakeI2PSAMRouter) accept() {
	for {
		conn, err := router.listener.Accept()
		if err != nil {
			return
		}
		router.mu.Lock()
		if !router.online {
			router.mu.Unlock()
			_ = conn.Close()
			continue
		}
		router.nextID++
		id := router.nextID
		router.active[conn] = id
		router.mu.Unlock()
		go router.serve(conn, id)
	}
}

func (router *fakeI2PSAMRouter) serve(conn net.Conn, id int) {
	defer func() {
		router.mu.Lock()
		delete(router.active, conn)
		router.mu.Unlock()
		_ = conn.Close()
	}()
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimSpace(line)
		if strings.HasPrefix(command, "HELLO VERSION") {
			if _, err := io.WriteString(conn, "HELLO REPLY RESULT=OK VERSION=3.3\n"); err != nil {
				return
			}
			continue
		}
		switch {
		case command == "QUIT":
			return
		case strings.HasPrefix(command, "DEST GENERATE"):
			key := fakeI2PPrivateKey()
			if _, err := fmt.Fprintf(conn, "DEST REPLY PUB=%s PRIV=%s\n", key, key); err != nil {
				return
			}
		case strings.HasPrefix(command, "SESSION CREATE"):
			router.mu.Lock()
			router.creates = append(router.creates, id)
			router.sessionIDs = append(router.sessionIDs, samFields(command)["ID"])
			duplicate := router.duplicateIDOnce
			router.duplicateIDOnce = false
			router.mu.Unlock()
			if duplicate {
				if _, err := io.WriteString(conn, "SESSION STATUS RESULT=DUPLICATED_ID\n"); err != nil {
					return
				}
				continue
			}
			if _, err := io.WriteString(conn, "SESSION STATUS RESULT=OK\n"); err != nil {
				return
			}
		case strings.HasPrefix(command, "STREAM FORWARD"):
			router.mu.Lock()
			router.forwards = append(router.forwards, id)
			router.forwardCommands = append(router.forwardCommands, command)
			router.forwardIDs = append(router.forwardIDs, samFields(command)["ID"])
			router.mu.Unlock()
			if _, err := io.WriteString(conn, "STREAM STATUS RESULT=OK\n"); err != nil {
				return
			}
			port, _ := strconv.Atoi(samFields(command)["PORT"])
			backend, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second)
			if err == nil {
				_ = backend.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = io.WriteString(backend, "GET /probe HTTP/1.1\r\nHost: test.b32.i2p\r\nConnection: close\r\n\r\n")
				_, _ = io.Copy(io.Discard, backend)
				_ = backend.Close()
			}
		default:
			return
		}
	}
}

func fakeI2PPrivateKey() string {
	privateKey := make([]byte, 419)
	binary.BigEndian.PutUint16(privateKey[385:387], 4)
	return base64.StdEncoding.EncodeToString(privateKey)
}

func (router *fakeI2PSAMRouter) stop() {
	router.mu.Lock()
	router.online = false
	connections := make([]net.Conn, 0, len(router.active))
	for conn := range router.active {
		connections = append(connections, conn)
	}
	router.mu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
}

func (router *fakeI2PSAMRouter) start() {
	router.mu.Lock()
	router.online = true
	router.mu.Unlock()
}

func (router *fakeI2PSAMRouter) snapshot() ([]int, []int, []string, int) {
	router.mu.Lock()
	defer router.mu.Unlock()
	creates := append([]int(nil), router.creates...)
	forwards := append([]int(nil), router.forwards...)
	commands := append([]string(nil), router.forwardCommands...)
	return creates, forwards, commands, len(router.active)
}

func TestI2PSAMProviderRecoversAndClosesSession(t *testing.T) {
	root := t.TempDir()
	router := newFakeI2PSAMRouter(t)
	router.duplicateIDOnce = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backendRequests := make(chan string, 2)
	service, err := StartI2P(ctx, I2PConfig{
		Enabled: true, Binary: filepath.Join(root, "missing-i2pd"), SAMAddress: router.listener.Addr().String(),
		ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data"), LogDir: filepath.Join(root, "logs"),
		BackendHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backendRequests <- fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, r.Host)
			w.WriteHeader(http.StatusOK)
		}), BootstrapTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartI2P() error = %v", err)
	}
	t.Cleanup(func() { _ = service.Close() })
	waitI2PState(t, service, "running", 5*time.Second)
	if service.Provider() != I2PProviderSAM || service.BackendPort() < 1 || service.Address() == "" {
		t.Fatalf("provider=%q backend=%d address=%q; want a running external-SAM eepsite", service.Provider(), service.BackendPort(), service.Address())
	}
	address := service.Address()
	keyPath := filepath.Join(root, "data", "i2p", "site", "site-keys.dat")
	firstKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read persisted destination key: %v", err)
	}
	if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("destination key permissions = %v, %v; want 0600", info, err)
	}
	creates, forwards, forwardCommands, _ := router.snapshot()
	router.mu.Lock()
	sessionIDs := append([]string(nil), router.sessionIDs...)
	forwardIDs := append([]string(nil), router.forwardIDs...)
	router.mu.Unlock()
	if len(creates) != 2 || len(forwards) != 1 || creates[0] != creates[1] || creates[0] == forwards[0] {
		t.Fatalf("SAM session and forward connections = %v / %v; want distinct control and forwarding sockets", creates, forwards)
	}
	if len(sessionIDs) != 2 || sessionIDs[0] == sessionIDs[1] || len(forwardIDs) != 1 || forwardIDs[0] != sessionIDs[1] {
		t.Fatalf("SAM session IDs = %v, forward IDs = %v; want a unique ID retry and matching forward", sessionIDs, forwardIDs)
	}
	if !strings.Contains(forwardCommands[0], "SILENT=true") || !strings.Contains(forwardCommands[0], fmt.Sprintf("PORT=%d", service.BackendPort())) {
		t.Fatalf("STREAM FORWARD command = %q; want silent forwarding to the allocated backend", forwardCommands[0])
	}
	select {
	case request := <-backendRequests:
		if request != "GET /probe test.b32.i2p" {
			t.Fatalf("forwarded backend request = %q; want unprefixed HTTP request", request)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fake SAM provider did not deliver an HTTP stream to the backend")
	}

	router.stop()
	waitI2PState(t, service, "error", 100*time.Second)
	router.start()
	waitI2PState(t, service, "running", 8*time.Second)
	if service.Address() != address {
		t.Fatalf("recovered address = %q, want persisted address %q", service.Address(), address)
	}
	recoveredKey, err := os.ReadFile(keyPath)
	if err != nil || string(recoveredKey) != string(firstKey) {
		t.Fatalf("destination key changed during recovery: err=%v", err)
	}
	creates, forwards, _, _ = router.snapshot()
	if len(creates) < 2 || len(forwards) < 2 {
		t.Fatalf("recovery did not recreate both SAM sockets: sessions=%d forwards=%d", len(creates), len(forwards))
	}

	if err := service.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if service.State() != "disabled" {
		t.Fatalf("state after Close() = %q, want disabled", service.State())
	}
	waitI2PConnections(t, router, 0, time.Second)
}

func TestI2PScheduledRestartRequestIsQueued(t *testing.T) {
	service := &I2PService{provider: I2PProviderI2PD, state: "error", restart: make(chan struct{}, 1)}
	if err := service.Restart(); err != nil {
		t.Fatalf("Restart() error = %v", err)
	}
	select {
	case <-service.restart:
	default:
		t.Fatal("Restart() did not queue recovery for the lifecycle manager")
	}
}

func waitI2PState(t *testing.T, service *I2PService, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if service.State() == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("I2P state = %q, want %q; last error: %s", service.State(), want, service.LastError())
}

func waitI2PConnections(t *testing.T, router *fakeI2PSAMRouter, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, _, _, active := router.snapshot()
		if active == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, _, _, active := router.snapshot()
	t.Fatalf("active fake SAM connections = %d, want %d", active, want)
}
