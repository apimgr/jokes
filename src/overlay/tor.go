package overlay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/cretz/bine/control"
	"golang.org/x/net/proxy"
)

var torControlPortPattern = regexp.MustCompile(`^PORT=127\.0\.0\.1:([0-9]{1,5})\n$`)

// TorConfig configures the dedicated Tor process and its hidden service.
type TorConfig struct {
	Binary               string
	UID                  uint32
	GID                  uint32
	ConfigDir            string
	DataDir              string
	LogDir               string
	BackendHandler       http.Handler
	VirtualPort          int
	StartupTimeout       time.Duration
	BootstrapTimeout     time.Duration
	CircuitTimeout       int
	MaxCircuits          int
	MaxStreamsPerCircuit int
	CloseCircuitOnLimit  bool
	NumIntroPoints       int
	SafeLogging          bool
	UseNetwork           bool
	BandwidthRate        string
	BandwidthBurst       string
	MaxMonthlyBandwidth  string
}

// TorManager owns an isolated Tor child process, a PROXY-aware backend, and
// the persisted v3 hidden service identity.
type TorManager struct {
	mu               sync.RWMutex
	maintenanceMu    sync.Mutex
	bandwidthMu      sync.Mutex
	config           TorConfig
	parentContext    context.Context
	state            string
	bootstrapPercent int
	address          string
	pid              int
	socksAddress     string
	backendPort      int
	backend          net.Listener
	server           *http.Server
	binary           string
	cancel           context.CancelFunc
	supervisorDone   chan struct{}
	restartRequests  chan struct{}
	bootstrapFailed  bool
	authRetryCount   int
	stopped          bool
	vanity           VanitySearch
}

// StartTor locates Tor before opening ports, starts an app-owned process, and
// returns immediately while bootstrap and hidden-service publication continue.
func StartTor(parent context.Context, cfg TorConfig) (*TorManager, error) {
	if parent == nil {
		parent = context.Background()
	}
	manager := &TorManager{config: cfg, state: "no_provider", parentContext: parent}
	binary, err := resolveTorBinary(cfg.Binary)
	if err != nil {
		return manager, nil
	}
	if err := manager.startProvider(cfg, binary); err != nil {
		return nil, err
	}
	return manager, nil
}

func (m *TorManager) startProvider(cfg TorConfig, binary string) error {
	if err := validateTorConfig(&cfg); err != nil {
		return err
	}
	cfg.ConfigDir = filepath.Join(cfg.ConfigDir, "tor")
	cfg.DataDir = filepath.Join(cfg.DataDir, "tor")
	for _, directory := range []string{cfg.ConfigDir, cfg.DataDir, filepath.Join(cfg.DataDir, "site"), cfg.LogDir} {
		if err := privateDirectory(directory); err != nil {
			return err
		}
	}
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("allocate Tor backend listener")
	}
	proxyBackend := newProxyProtocolListener(backend)
	backendPort := backend.Addr().(*net.TCPAddr).Port
	server := &http.Server{Handler: cfg.BackendHandler, ReadHeaderTimeout: commonhttputil.RequestHeaderTimeout}
	if cfg.BackendHandler != nil {
		go func() { _ = server.Serve(proxyBackend) }()
	}
	if err := writeTorConfig(cfg, backendPort); err != nil {
		_ = server.Close()
		_ = proxyBackend.Close()
		return err
	}
	if err := chownProcessPaths(cfg.UID, cfg.GID, cfg.ConfigDir, cfg.DataDir, cfg.LogDir); err != nil {
		_ = server.Close()
		_ = proxyBackend.Close()
		return err
	}
	ctx, cancel := context.WithCancel(m.parentContext)
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		cancel()
		_ = server.Close()
		_ = proxyBackend.Close()
		return fmt.Errorf("tor manager is stopped")
	}
	m.config, m.binary = cfg, binary
	m.backend, m.backendPort, m.server = proxyBackend, backendPort, server
	m.cancel, m.state = cancel, "starting"
	m.supervisorDone = make(chan struct{})
	m.restartRequests = make(chan struct{}, 1)
	m.mu.Unlock()
	go m.supervise(ctx)
	return nil
}

func (m *TorManager) supervise(ctx context.Context) {
	defer close(m.supervisorDone)
	restartAttempts := 0
	for {
		config := m.configSnapshot()
		// Tor rewrites these files during startup; never accept a previous
		// process's control endpoint or authentication cookie as current state.
		removeFailed := false
		for _, name := range []string{"control_port", "control_auth_cookie"} {
			if err := os.Remove(filepath.Join(config.DataDir, name)); err != nil && !os.IsNotExist(err) {
				m.setUnavailable()
				removeFailed = true
				break
			}
		}
		if removeFailed {
			if !m.waitTorRestart(ctx, &restartAttempts) {
				return
			}
			continue
		}
		m.maintenanceMu.Lock()
		m.mu.RLock()
		config, binary := m.config, m.binary
		m.mu.RUnlock()
		process := exec.Command(binary, "-f", filepath.Join(config.ConfigDir, "torrc"))
		if err := setProcessIdentity(process, config.UID, config.GID); err != nil {
			m.maintenanceMu.Unlock()
			m.setUnavailable()
			if !m.waitTorRestart(ctx, &restartAttempts) {
				return
			}
			continue
		}
		stderr := &boundedTailBuffer{limit: 8192}
		process.Stdout, process.Stderr = io.Discard, stderr
		if err := process.Start(); err != nil {
			m.maintenanceMu.Unlock()
			m.setUnavailable()
			if !m.waitTorRestart(ctx, &restartAttempts) {
				return
			}
			continue
		}
		done := make(chan struct{})
		m.mu.Lock()
		if m.stopped || ctx.Err() != nil {
			m.mu.Unlock()
			m.maintenanceMu.Unlock()
			_ = process.Process.Kill()
			_ = process.Wait()
			close(done)
			return
		}
		m.state, m.bootstrapPercent = "starting", 0
		m.bootstrapFailed = false
		m.pid = process.Process.Pid
		m.address, m.socksAddress = "", ""
		m.mu.Unlock()
		m.maintenanceMu.Unlock()
		go m.bootstrap(ctx, done, process)
		waited := make(chan error, 1)
		go func() { waited <- process.Wait() }()
		healthTicker := time.NewTicker(30 * time.Second)
		restart := false
		for !restart {
			select {
			case <-ctx.Done():
				healthTicker.Stop()
				stopTorProcess(process, waited, m.configSnapshot().DataDir)
				close(done)
				return
			case waitErr := <-waited:
				if waitErr != nil {
					log.Printf("WARN tor process exited: %v; stderr: %s", waitErr, stderr.String())
				}
				healthTicker.Stop()
				close(done)
				restart = true
			case <-healthTicker.C:
				m.checkBandwidth()
				state := m.State()
				if state == "healthy" && !torControlHealthy(m.configSnapshot().DataDir) {
					log.Printf("WARN Tor control connection lost, restarting")
					_ = signalTorProcess(process)
					select {
					case waitErr := <-waited:
						if waitErr != nil {
							log.Printf("WARN tor process exited during health recovery: %v", waitErr)
						}
					case <-time.After(10 * time.Second):
						_ = signalTorProcess(process)
						select {
						case waitErr := <-waited:
							if waitErr != nil {
								log.Printf("WARN tor process exited after termination signal: %v", waitErr)
							}
						case <-time.After(5 * time.Second):
							_ = process.Process.Kill()
							if waitErr := <-waited; waitErr != nil {
								log.Printf("WARN tor process exited after forced stop: %v", waitErr)
							}
						}
					}
					healthTicker.Stop()
					close(done)
					restart = true
				}
			}
		}
		m.mu.Lock()
		if m.state == "healthy" {
			restartAttempts = 0
			m.authRetryCount = 0
		}
		bootstrapFailed := m.bootstrapFailed
		if !m.stopped {
			m.state = "unavailable"
			m.address, m.socksAddress = "", ""
			m.pid, m.bootstrapPercent = 0, 0
		}
		m.mu.Unlock()
		if bootstrapFailed {
			select {
			case <-ctx.Done():
				return
			case <-m.restartRequests:
				restartAttempts = 0
				continue
			}
		}
		if !m.waitTorRestart(ctx, &restartAttempts) {
			return
		}
	}
}

func (m *TorManager) waitTorRestart(ctx context.Context, attempts *int) bool {
	delays := [...]time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}
	if *attempts >= len(delays) {
		log.Printf("WARN Tor restart failed after three attempts; waiting for the next restart trigger")
		select {
		case <-ctx.Done():
			return false
		case <-m.restartRequests:
			*attempts = 0
			return true
		}
	}
	delay := delays[*attempts]
	(*attempts)++
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-m.restartRequests:
		*attempts = 0
		return true
	case <-timer.C:
		return true
	}
}

func (m *TorManager) configSnapshot() TorConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config
}

func (m *TorManager) UpdateConfig(cfg TorConfig) error {
	if m == nil {
		return fmt.Errorf("tor is not available")
	}
	if err := validateTorConfig(&cfg); err != nil {
		return err
	}
	binary, err := resolveTorBinary(cfg.Binary)
	if err != nil {
		return err
	}
	m.maintenanceMu.Lock()
	locked := true
	defer func() {
		if locked {
			m.maintenanceMu.Unlock()
		}
	}()
	m.mu.RLock()
	state, pid, stopped := m.state, m.pid, m.stopped
	oldDataDir := m.config.DataDir
	m.mu.RUnlock()
	if stopped {
		return fmt.Errorf("tor manager is stopped")
	}
	if state == "no_provider" {
		if err := m.startProvider(cfg, binary); err != nil {
			return err
		}
		m.maintenanceMu.Unlock()
		locked = false
		_, err := m.waitHealthyAddress(time.Duration(cfg.StartupTimeout)*time.Second + time.Duration(cfg.BootstrapTimeout)*time.Second + 60*time.Second)
		return err
	}
	if pid != 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		client, controlErr := dialTorControl(ctx, oldDataDir)
		if controlErr == nil {
			controlErr = client.Signal(ctx, "SHUTDOWN")
			client.Close()
		}
		cancel()
		if controlErr != nil {
			if process, processErr := os.FindProcess(pid); processErr == nil {
				if signalErr := signalTorProcess(&exec.Cmd{Process: process}); signalErr != nil {
					return fmt.Errorf("stop tor for configuration update: %w", controlErr)
				}
			}
		}
		if !m.waitState("unavailable", 15*time.Second) {
			return fmt.Errorf("tor did not stop for configuration update")
		}
	}
	cfg.ConfigDir = filepath.Join(cfg.ConfigDir, "tor")
	cfg.DataDir = filepath.Join(cfg.DataDir, "tor")
	if err := writeTorConfig(cfg, m.BackendPort()); err != nil {
		return err
	}
	if err := chownProcessPaths(cfg.UID, cfg.GID, cfg.ConfigDir, cfg.DataDir, cfg.LogDir); err != nil {
		return err
	}
	m.mu.Lock()
	m.config, m.binary = cfg, binary
	m.mu.Unlock()
	m.maintenanceMu.Unlock()
	locked = false
	select {
	case m.restartRequests <- struct{}{}:
	default:
	}
	_, err = m.waitHealthyAddress(time.Duration(cfg.StartupTimeout)*time.Second + time.Duration(cfg.BootstrapTimeout)*time.Second + 60*time.Second)
	return err
}

func stopTorProcess(process *exec.Cmd, waited <-chan error, dataDir string) {
	if process == nil || process.Process == nil {
		return
	}
	controlCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if control, err := dialTorControl(controlCtx, dataDir); err == nil {
		_ = control.Signal(controlCtx, "SHUTDOWN")
		control.Close()
	}
	cancel()
	select {
	case waitErr := <-waited:
		if waitErr != nil {
			log.Printf("WARN tor process exited while stopping: %v", waitErr)
		}
	case <-time.After(10 * time.Second):
		_ = signalTorProcess(process)
		select {
		case waitErr := <-waited:
			if waitErr != nil {
				log.Printf("WARN tor process exited after termination signal: %v", waitErr)
			}
		case <-time.After(5 * time.Second):
			_ = process.Process.Kill()
			if waitErr := <-waited; waitErr != nil {
				log.Printf("WARN tor process exited after forced stop: %v", waitErr)
			}
		}
	}
}

type boundedTailBuffer struct {
	mu    sync.Mutex
	data  []byte
	limit int
}

func (b *boundedTailBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(data) >= b.limit {
		b.data = append(b.data[:0], data[len(data)-b.limit:]...)
		return len(data), nil
	}
	if excess := len(b.data) + len(data) - b.limit; excess > 0 {
		copy(b.data, b.data[excess:])
		b.data = b.data[:len(b.data)-excess]
	}
	b.data = append(b.data, data...)
	return len(data), nil
}

func (b *boundedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.TrimSpace(b.data))
}

type torControlSession struct {
	conn   net.Conn
	client *control.Conn
}

func torControlHealthy(dataDir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := dialTorControl(ctx, dataDir)
	if err != nil {
		return false
	}
	defer client.Close()
	values, err := client.GetInfo(ctx, "status/bootstrap-phase")
	return err == nil && strings.Contains(torInfoValue(values, "status/bootstrap-phase"), "PROGRESS=100")
}

func dialTorControl(ctx context.Context, dataDir string) (*torControlSession, error) {
	port, err := waitTorControlPort(ctx, filepath.Join(dataDir, "control_port"), nil)
	if err != nil {
		return nil, err
	}
	if cookie, err := os.ReadFile(filepath.Join(dataDir, "control_auth_cookie")); err != nil || len(cookie) != 32 {
		return nil, fmt.Errorf("tor control authentication is unavailable")
	}
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	client := control.NewConn(textproto.NewConn(conn))
	if err := client.Authenticate(""); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("authenticate to Tor control port: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("reset Tor control deadline: %w", err)
	}
	return &torControlSession{conn: conn, client: client}, nil
}

func (c *torControlSession) withDeadline(ctx context.Context, call func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return err
	}
	err := call()
	if resetErr := c.conn.SetDeadline(time.Time{}); err == nil {
		err = resetErr
	}
	return err
}

func (c *torControlSession) GetInfo(ctx context.Context, keys ...string) ([]*control.KeyVal, error) {
	var values []*control.KeyVal
	err := c.withDeadline(ctx, func() error {
		var err error
		values, err = c.client.GetInfo(keys...)
		return err
	})
	return values, err
}

func (c *torControlSession) SetConf(ctx context.Context, entries ...*control.KeyVal) error {
	return c.withDeadline(ctx, func() error { return c.client.SetConf(entries...) })
}

func (c *torControlSession) Signal(ctx context.Context, signal string) error {
	return c.withDeadline(ctx, func() error { return c.client.Signal(signal) })
}

func (c *torControlSession) AddEventListener(ctx context.Context, ch chan<- control.Event, events ...control.EventCode) error {
	return c.withDeadline(ctx, func() error { return c.client.AddEventListener(ch, events...) })
}

func (c *torControlSession) RemoveEventListener(ctx context.Context, ch chan<- control.Event, events ...control.EventCode) error {
	return c.withDeadline(ctx, func() error { return c.client.RemoveEventListener(ch, events...) })
}

func (c *torControlSession) Close() {
	if c != nil {
		_ = c.conn.SetDeadline(time.Now().Add(2 * time.Second))
		if err := c.client.Close(); err != nil {
			log.Printf("WARN close Tor control connection: %v", err)
		}
	}
}

func torInfoValue(values []*control.KeyVal, key string) string {
	for _, value := range values {
		if value.Key == key {
			return value.Val
		}
	}
	return ""
}

// State reports no_provider, starting, healthy, unavailable, or stopped.
func (m *TorManager) State() string { m.mu.RLock(); defer m.mu.RUnlock(); return m.state }

// MetricsStatus reports process and circuit state without invoking the Tor binary.
func (m *TorManager) MetricsStatus() (running, circuitEstablished bool) {
	if m == nil {
		return false, false
	}
	m.mu.RLock()
	state, pid, dataDir := m.state, m.pid, m.config.DataDir
	m.mu.RUnlock()
	running = pid > 0 && (state == "starting" || state == "healthy")
	if !running || state != "healthy" {
		return running, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client, err := dialTorControl(ctx, dataDir)
	if err != nil {
		return running, false
	}
	defer client.Close()
	values, err := client.GetInfo(ctx, "status/circuit-established")
	if err != nil {
		return running, false
	}
	return running, torInfoValue(values, "status/circuit-established") == "1"
}

// Address returns the validated v3 onion name when Tor has generated it.
func (m *TorManager) Address() string { m.mu.RLock(); defer m.mu.RUnlock(); return m.address }

// StartVanitySearch starts a single bounded search in the Tor data directory.
func (m *TorManager) StartVanitySearch(prefix string, workers int) error {
	if m == nil || m.State() == "no_provider" || m.State() == "stopped" {
		return fmt.Errorf("tor is not available")
	}
	return m.vanity.Start(m.configSnapshot().DataDir, prefix, workers)
}

// StopVanitySearch cancels an active search and preserves completed candidates.
func (m *TorManager) StopVanitySearch() bool {
	return m != nil && m.vanity.Stop()
}

// VanitySearchStatus reports search progress and found candidate addresses.
func (m *TorManager) VanitySearchStatus() VanityStatus {
	if m == nil {
		return VanityStatus{State: "idle", Candidates: []string{}}
	}
	return m.vanity.Status()
}

// BackendPort is the dedicated loopback PROXY-protocol listener's port.
func (m *TorManager) BackendPort() int { m.mu.RLock(); defer m.mu.RUnlock(); return m.backendPort }

// GetHTTPClient returns a bounded client, routed through the app-owned Tor
// SOCKS listener only when requested and available.
func (m *TorManager) GetHTTPClient(useTor bool) *http.Client {
	client := &http.Client{Timeout: 30 * time.Second}
	if !useTor {
		return client
	}
	if m == nil {
		client.Transport = unavailableTorTransport{}
		return client
	}
	m.mu.RLock()
	address := m.socksAddress
	m.mu.RUnlock()
	if address == "" {
		client.Transport = unavailableTorTransport{}
		return client
	}
	dialer, err := proxy.SOCKS5("tcp", address, nil, &net.Dialer{Timeout: 30 * time.Second})
	if err != nil {
		client.Transport = unavailableTorTransport{}
		return client
	}
	transport := &http.Transport{}
	if contextDialer, ok := dialer.(proxy.ContextDialer); ok {
		transport.DialContext = contextDialer.DialContext
	} else {
		transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
			return dialer.Dial(network, target)
		}
	}
	client.Timeout = 60 * time.Second
	client.Transport = transport
	return client
}

type unavailableTorTransport struct{}

func (unavailableTorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("tor outbound network is unavailable")
}

// Close gracefully stops the Tor process and backend listener.
func (m *TorManager) Close() error {
	if m == nil {
		return nil
	}
	m.vanity.Stop()
	m.mu.Lock()
	m.stopped = true
	m.state = "stopped"
	cancel, backend, server, done := m.cancel, m.backend, m.server, m.supervisorDone
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if server != nil {
		_ = server.Close()
	}
	if backend != nil {
		_ = backend.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			return fmt.Errorf("tor supervisor did not stop")
		}
	}
	return nil
}

func validateTorConfig(cfg *TorConfig) error {
	if cfg.ConfigDir == "" || cfg.DataDir == "" || cfg.LogDir == "" || cfg.BackendHandler == nil {
		return fmt.Errorf("tor requires config, data, and log directories and a backend handler")
	}
	if cfg.VirtualPort == 0 {
		cfg.VirtualPort = 80
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 60 * time.Second
	}
	if cfg.BootstrapTimeout <= 0 {
		cfg.BootstrapTimeout = 180 * time.Second
	}
	if cfg.CircuitTimeout == 0 {
		cfg.CircuitTimeout = 60
	}
	if cfg.MaxCircuits == 0 {
		cfg.MaxCircuits = 32
	}
	if cfg.MaxStreamsPerCircuit == 0 {
		cfg.MaxStreamsPerCircuit = 100
	}
	if cfg.NumIntroPoints == 0 {
		cfg.NumIntroPoints = 3
	}
	if cfg.BandwidthRate == "" {
		cfg.BandwidthRate = "1 MB"
	}
	if cfg.BandwidthBurst == "" {
		cfg.BandwidthBurst = "2 MB"
	}
	if cfg.MaxMonthlyBandwidth == "" {
		cfg.MaxMonthlyBandwidth = "100 GB"
	}
	if cfg.VirtualPort < 1 || cfg.VirtualPort > 65535 || cfg.StartupTimeout < 10*time.Second || cfg.StartupTimeout > 300*time.Second || cfg.BootstrapTimeout < 30*time.Second || cfg.BootstrapTimeout > 600*time.Second || cfg.CircuitTimeout < 10 || cfg.CircuitTimeout > 300 || cfg.MaxCircuits < 1 || cfg.MaxCircuits > 128 || cfg.MaxStreamsPerCircuit < 10 || cfg.MaxStreamsPerCircuit > 500 || cfg.NumIntroPoints < 3 || cfg.NumIntroPoints > 10 {
		return fmt.Errorf("invalid Tor configuration")
	}
	return nil
}

func resolveTorBinary(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	for _, path := range []string{"/usr/bin/tor", "/usr/sbin/tor", "/usr/local/bin/tor", "/opt/homebrew/bin/tor"} {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return exec.LookPath("tor")
}

func writeTorConfig(cfg TorConfig, backendPort int) error {
	dataDir := cfg.DataDir
	if err := privateDirectory(dataDir); err != nil {
		return err
	}
	serviceDir := filepath.Join(cfg.DataDir, "site")
	safeLogging := 1
	if !cfg.SafeLogging {
		safeLogging = 0
	}
	closeCircuit := 0
	if cfg.CloseCircuitOnLimit {
		closeCircuit = 1
	}
	socksPort := "SocksPort 0"
	socksPolicy := ""
	if cfg.UseNetwork {
		socksPort = "SocksPort 127.0.0.1:auto"
		socksPolicy = "SocksPolicy accept 127.0.0.1\n"
	}
	accounting := ""
	if cfg.MaxMonthlyBandwidth != "unlimited" {
		accounting = "AccountingStart month 1 00:00\nAccountingMax " + torLiteral(cfg.MaxMonthlyBandwidth) + "\n"
	}
	content := fmt.Sprintf("DataDirectory %q\nControlPort 127.0.0.1:auto\nControlPortWriteToFile %q\nCookieAuthentication 1\nDisableNetwork 1\n__OwningControllerProcess %d\n%s\n%sLog notice file %q\nSafeLogging %d\nMaxCircuitDirtiness 600\nMaxClientCircuitsPending %d\nLearnCircuitBuildTimeout 0\nCircuitBuildTimeout %d\nBandwidthRate %s\nBandwidthBurst %s\n%sExitRelay 0\nExitPolicy reject *:*\nORPort 0\nDirPort 0\nPublishServerDescriptor 0\nVanguardsLiteEnabled 1\nHiddenServiceDir %q\nHiddenServiceVersion 3\nHiddenServiceNumIntroductionPoints %d\nHiddenServiceMaxStreams %d\nHiddenServiceMaxStreamsCloseCircuit %d\nHiddenServicePort %d 127.0.0.1:%d\nHiddenServiceExportCircuitID haproxy\n", dataDir, filepath.Join(dataDir, "control_port"), os.Getpid(), socksPort, socksPolicy, filepath.Join(cfg.LogDir, "tor.log"), safeLogging, cfg.MaxCircuits, cfg.CircuitTimeout, torLiteral(cfg.BandwidthRate), torLiteral(cfg.BandwidthBurst), accounting, serviceDir, cfg.NumIntroPoints, cfg.MaxStreamsPerCircuit, closeCircuit, cfg.VirtualPort, backendPort)
	path := filepath.Join(cfg.ConfigDir, "torrc")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write private Tor configuration")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("secure private Tor configuration")
	}
	return nil
}

func torLiteral(value string) string {
	value = strings.TrimSpace(value)
	if !regexp.MustCompile(`^[0-9]+( [A-Za-z]+)?$`).MatchString(value) {
		return "0"
	}
	return value
}

func (m *TorManager) bootstrap(ctx context.Context, processDone <-chan struct{}, process *exec.Cmd) {
	cfg := m.configSnapshot()
	startupCtx, cancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancel()
	portPath := filepath.Join(cfg.DataDir, "control_port")
	_, err := waitTorControlPort(startupCtx, portPath, processDone)
	if err != nil {
		m.failBootstrap(ctx, process, err)
		return
	}
	controlCtx, cancelControl := context.WithTimeout(ctx, 10*time.Second)
	controlSession, err := dialTorControl(controlCtx, cfg.DataDir)
	if err != nil {
		cancelControl()
		m.failBootstrap(ctx, process, err)
		return
	}
	defer controlSession.Close()
	events := make(chan control.Event, 64)
	if err := controlSession.AddEventListener(controlCtx, events, control.EventCodeStatusClient, control.EventCodeHSDesc); err != nil {
		cancelControl()
		m.failBootstrap(ctx, process, err)
		return
	}
	defer func() {
		if err := controlSession.RemoveEventListener(ctx, events, control.EventCodeStatusClient, control.EventCodeHSDesc); err != nil {
			log.Printf("WARN remove Tor control event listener: %v", err)
		}
	}()
	if err := controlSession.SetConf(controlCtx, control.NewKeyVal("DisableNetwork", "0")); err != nil {
		cancelControl()
		m.failBootstrap(ctx, process, err)
		return
	}
	cancelControl()
	bootstrapCtx, cancelBootstrap := context.WithTimeout(ctx, cfg.BootstrapTimeout)
	defer cancelBootstrap()
	addressPath := filepath.Join(cfg.DataDir, "site", "hostname")
	values, err := controlSession.GetInfo(bootstrapCtx, "status/bootstrap-phase")
	if err != nil {
		m.failBootstrap(ctx, process, err)
		return
	}
	progress, _ := parseBootstrapPercent(torInfoValue(values, "status/bootstrap-phase"))
	if progress > 0 {
		m.mu.Lock()
		m.bootstrapPercent = progress
		m.mu.Unlock()
	}
	bootstrapTicker := time.NewTicker(time.Second)
	defer bootstrapTicker.Stop()
	for progress < 100 {
		select {
		case <-bootstrapCtx.Done():
			if ctx.Err() == nil {
				log.Printf("WARN Tor bootstrap timeout, hidden service unavailable")
			}
			m.failBootstrap(ctx, process, nil)
			return
		case <-bootstrapTicker.C:
			values, err := controlSession.GetInfo(bootstrapCtx, "status/bootstrap-phase")
			if err != nil {
				m.failBootstrap(ctx, process, err)
				return
			}
			if value, ok := parseBootstrapPercent(torInfoValue(values, "status/bootstrap-phase")); ok && value > progress {
				progress = value
				m.mu.Lock()
				m.bootstrapPercent = progress
				m.mu.Unlock()
			}
		case event := <-events:
			status, ok := event.(*control.StatusEvent)
			if !ok || status.Action != "BOOTSTRAP" {
				continue
			}
			if (status.Severity == "WARN" || status.Severity == "ERR") && status.Arguments["REASON"] != "" {
				log.Printf("DEBUG tor.bootstrap severity=%s reason=%s", status.Severity, status.Arguments["REASON"])
			}
			if value := status.Arguments["PROGRESS"]; value != "" {
				parsed, parseErr := strconv.Atoi(value)
				if parseErr == nil && parsed >= 0 && parsed <= 100 {
					progress = parsed
					m.mu.Lock()
					m.bootstrapPercent = progress
					m.mu.Unlock()
				}
			}
		}
	}
	address, err := waitOnionAddress(bootstrapCtx, addressPath, processDone)
	if err != nil {
		m.failBootstrap(ctx, process, err)
		return
	}
	if err := waitTorDescriptorUpload(bootstrapCtx, controlSession, events); err != nil {
		log.Printf("WARN Tor hidden-service descriptor upload was not confirmed: %v", err)
	}
	if cfg.UseNetwork {
		if socksValues, err := controlSession.GetInfo(bootstrapCtx, "net/listeners/socks"); err == nil {
			m.mu.Lock()
			m.socksAddress = parseTorSOCKSAddress(torKeyValsText(socksValues))
			m.mu.Unlock()
		}
	}
	m.mu.Lock()
	if !m.stopped {
		m.address, m.state, m.bootstrapPercent = address, "healthy", 100
		m.authRetryCount = 0
	}
	m.mu.Unlock()
}

func torKeyValsText(values []*control.KeyVal) string {
	var response strings.Builder
	for _, value := range values {
		response.WriteString(value.Key)
		response.WriteByte('=')
		response.WriteString(value.Val)
		response.WriteByte('\n')
	}
	return response.String()
}

func waitTorDescriptorUpload(ctx context.Context, client *torControlSession, events <-chan control.Event) error {
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	for {
		values, err := client.GetInfo(ctx, "status/bootstrap-phase")
		if err != nil {
			return err
		}
		if strings.Contains(torInfoValue(values, "status/bootstrap-phase"), "HS_DESC UPLOADED") {
			return nil
		}
		select {
		case event := <-events:
			if descriptor, ok := event.(*control.HSDescEvent); ok {
				if descriptor.Action == "UPLOADED" {
					return nil
				}
				if descriptor.Action == "FAILED" {
					log.Printf("WARN Tor hidden-service descriptor upload failed reason=%s", descriptor.Reason)
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for descriptor upload")
		case <-time.After(time.Second):
		}
	}
}

func parseBootstrapPercent(reply string) (int, bool) {
	index := strings.Index(reply, "PROGRESS=")
	if index < 0 {
		return 0, false
	}
	value := reply[index+len("PROGRESS="):]
	end := strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' })
	if end >= 0 {
		value = value[:end]
	}
	progress, err := strconv.Atoi(value)
	if err != nil || progress < 0 || progress > 100 {
		return 0, false
	}
	return progress, true
}

func parseTorSOCKSAddress(response string) string {
	for _, line := range strings.Split(response, "\n") {
		if !strings.Contains(line, "net/listeners/socks=") {
			continue
		}
		value := strings.TrimSpace(strings.SplitN(line, "=", 2)[1])
		value = strings.Trim(value, `"`)
		address, err := url.Parse("tcp://" + value)
		if err == nil && address.Hostname() == "127.0.0.1" && address.Port() != "" {
			return address.Host
		}
	}
	return ""
}

func (m *TorManager) setUnavailable() {
	m.mu.Lock()
	if !m.stopped {
		m.state = "unavailable"
	}
	m.mu.Unlock()
}

func (m *TorManager) failBootstrap(ctx context.Context, process *exec.Cmd, cause error) {
	if ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	authRetry := false
	if isTorAuthenticationFailure(cause) && m.authRetryCount == 0 {
		m.authRetryCount++
		authRetry = true
	}
	m.bootstrapFailed = !authRetry
	if !m.stopped {
		m.state = "unavailable"
		m.address, m.socksAddress = "", ""
	}
	m.mu.Unlock()
	if cause != nil {
		log.Printf("WARN Tor bootstrap failed; hidden service unavailable: %v", cause)
	}
	if authRetry {
		log.Printf("WARN Tor control authentication failed; restarting once with a fresh control cookie")
		select {
		case m.restartRequests <- struct{}{}:
		default:
		}
	}
	if process != nil && process.Process != nil {
		if err := process.Process.Kill(); err != nil {
			log.Printf("WARN stop Tor after bootstrap failure: %v", err)
		}
	}
}

func isTorAuthenticationFailure(err error) bool {
	var protocolErr *textproto.Error
	return errors.As(err, &protocolErr) && protocolErr.Code == control.StatusErrBadAuthentication
}

func waitTorControlPort(ctx context.Context, path string, processDone <-chan struct{}) (int, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		value, err := os.ReadFile(path)
		if err == nil {
			if match := torControlPortPattern.FindSubmatch(value); match != nil {
				port, parseErr := strconv.Atoi(string(match[1]))
				if parseErr == nil && port > 0 && port < 65536 {
					return port, nil
				}
			}
		}
		select {
		case <-processDone:
			return 0, fmt.Errorf("tor exited before control port became ready")
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

func waitOnionAddress(ctx context.Context, path string, processDone <-chan struct{}) (string, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if value, err := os.ReadFile(path); err == nil {
			address := strings.TrimSpace(string(value))
			if validOnionAddress(address) {
				return address, nil
			}
		}
		select {
		case <-processDone:
			return "", fmt.Errorf("tor exited before hidden service address was ready")
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func validOnionAddress(address string) bool {
	if len(address) != 62 || !strings.HasSuffix(address, ".onion") {
		return false
	}
	for _, char := range strings.TrimSuffix(address, ".onion") {
		lowercase := char >= 'a' && char <= 'z'
		base32Digit := char >= '2' && char <= '7'
		if !lowercase && !base32Digit {
			return false
		}
	}
	return true
}

type (
	proxyProtocolListener struct{ net.Listener }
	proxyProtocolConn     struct {
		net.Conn
		reader    *bufio.Reader
		circuitID string
	}
)
type torCircuitAddress string

func (a torCircuitAddress) Network() string                { return "tor" }
func (a torCircuitAddress) String() string                 { return string(a) }
func (c *proxyProtocolConn) Read(data []byte) (int, error) { return c.reader.Read(data) }
func (c *proxyProtocolConn) RemoteAddr() net.Addr          { return torCircuitAddress("tor:" + c.circuitID) }

func newProxyProtocolListener(listener net.Listener) net.Listener {
	return &proxyProtocolListener{Listener: listener}
}

func (l *proxyProtocolListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	reader := bufio.NewReaderSize(conn, 108)
	line, err := reader.ReadString('\n')
	if err != nil || len(line) > 108 {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid Tor PROXY header")
	}
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) != 6 || parts[0] != "PROXY" || parts[1] != "TCP6" {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid Tor PROXY header")
	}
	address := net.ParseIP(parts[2]).To16()
	if address == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid Tor circuit address")
	}
	port, parseErr := strconv.Atoi(parts[4])
	if parseErr != nil || port < 0 || port > 65535 {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid Tor PROXY source port")
	}
	_ = conn.SetReadDeadline(time.Time{})
	return &proxyProtocolConn{Conn: conn, reader: reader, circuitID: strconv.FormatUint(uint64(address[12])<<24|uint64(address[13])<<16|uint64(address[14])<<8|uint64(address[15]), 10)}, nil
}

// TorCircuitID extracts the opaque circuit identifier from the backend
// request's RemoteAddr; it never returns a visitor IP address.
func TorCircuitID(remote net.Addr) (string, bool) {
	if remote == nil || !strings.HasPrefix(remote.String(), "tor:") {
		return "", false
	}
	return strings.TrimPrefix(remote.String(), "tor:"), true
}
