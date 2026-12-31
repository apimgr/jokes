package overlay

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
)

// I2PProvider identifies the router used to host an eepsite.
type I2PProvider string

const (
	I2PProviderNone      I2PProvider = "none"
	I2PProviderI2PD      I2PProvider = "i2pd"
	I2PProviderSAM       I2PProvider = "sam"
	i2pProbeInterval                 = 30 * time.Second
	i2pProbeTimeout                  = 5 * time.Second
	i2pProbeFailureLimit             = 3
)

var (
	errI2PDuplicateDestination = errors.New("SAM destination is already active")
	errI2PSessionBuildTimeout  = errors.New("I2P tunnel build timed out")
	errI2PChildExitedAtStartup = errors.New("i2pd exited before SAM was ready")
)

// I2PConfig configures an app-owned I2P eepsite. When BackendHandler is set,
// StartI2P allocates its loopback backend only after confirming a provider.
type I2PConfig struct {
	Enabled          bool
	Binary           string
	UID              uint32
	GID              uint32
	SAMAddress       string
	ConfigDir        string
	DataDir          string
	LogDir           string
	BackendPort      int
	BackendHandler   http.Handler
	VirtualPort      int
	InboundLength    int
	OutboundLength   int
	InboundQuantity  int
	OutboundQuantity int
	SignatureType    int
	BootstrapTimeout time.Duration
}

// I2PService owns one SAM session and its dedicated router process, if any.
type I2PService struct {
	mu            sync.RWMutex
	provider      I2PProvider
	address       string
	state         string
	samAddress    string
	sessionID     string
	controlConn   net.Conn
	forwardConn   net.Conn
	process       *exec.Cmd
	processDone   chan struct{}
	processErr    error
	processBinary string
	processConfig I2PConfig
	backend       net.Listener
	backendServer *http.Server
	backendPort   int
	cancel        context.CancelFunc
	lastError     string
	stopped       bool
	restart       chan struct{}
}

// StartI2P starts an I2P eepsite asynchronously with respect to network
// bootstrap: setup is bounded by BootstrapTimeout and never blocks app startup
// when the feature is disabled or no provider can be found.
func StartI2P(ctx context.Context, cfg I2PConfig) (*I2PService, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	service := &I2PService{provider: I2PProviderNone, state: "disabled", restart: make(chan struct{}, 1)}
	if !cfg.Enabled {
		return service, nil
	}
	if err := validateI2PConfig(&cfg); err != nil {
		return nil, err
	}
	if cfg.SAMAddress == "" {
		cfg.SAMAddress = "127.0.0.1:7656"
	}
	if err := validateLocalSAMAddress(cfg.SAMAddress); err != nil {
		return nil, err
	}
	// Confirm a usable provider before creating directories or allocating any
	// app-owned listener. A configured but unavailable SAM bridge is no provider.
	binary, binaryErr := resolveI2PBinary(cfg.Binary)
	if binaryErr != nil {
		probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
		conn, _, probeErr := samDial(probeCtx, cfg.SAMAddress)
		cancelProbe()
		if probeErr != nil {
			return service, nil
		}
		_, _ = io.WriteString(conn, "QUIT\n")
		_ = conn.Close()
	}
	cfg.ConfigDir = filepath.Join(cfg.ConfigDir, "i2p")
	cfg.DataDir = filepath.Join(cfg.DataDir, "i2p")
	for _, directory := range []string{cfg.ConfigDir, cfg.DataDir, filepath.Join(cfg.DataDir, "site")} {
		if err := privateDirectory(directory); err != nil {
			return nil, err
		}
	}
	keyPath := filepath.Join(cfg.DataDir, "site", "site-keys.dat")
	key, err := readI2PKey(keyPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if cfg.BackendHandler != nil {
		listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
		if listenErr != nil {
			return nil, fmt.Errorf("allocate I2P backend listener")
		}
		service.backend = listener
		service.backendPort = listener.Addr().(*net.TCPAddr).Port
		service.backendServer = &http.Server{Handler: cfg.BackendHandler, ReadHeaderTimeout: commonhttputil.RequestHeaderTimeout}
		go func() { _ = service.backendServer.Serve(listener) }()
		cfg.BackendPort = service.backendPort
	}
	service.state = "starting"
	serviceCtx, serviceCancel := context.WithCancel(ctx)
	service.cancel = serviceCancel
	if binaryErr == nil {
		service.provider = I2PProviderI2PD
		samPort, portErr := reserveLoopbackPort()
		if portErr != nil {
			_ = service.Close()
			return nil, portErr
		}
		service.samAddress = net.JoinHostPort("127.0.0.1", strconv.Itoa(samPort))
		if err := writeI2PConfig(cfg, samPort); err != nil {
			_ = service.Close()
			return nil, err
		}
		service.processBinary = binary
		service.processConfig = cfg
	} else {
		service.provider = I2PProviderSAM
		service.samAddress = cfg.SAMAddress
	}

	go service.maintain(serviceCtx, cfg, keyPath, key)
	return service, nil
}

func (s *I2PService) startI2PD(ctx context.Context, cfg I2PConfig, binary string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	process := exec.Command(binary,
		"--conf", filepath.Join(cfg.ConfigDir, "i2pd.conf"),
		"--tunconf", filepath.Join(cfg.ConfigDir, "tunnels.conf"),
		"--tunnelsdir", filepath.Join(cfg.ConfigDir, "tunnels.d"),
		"--datadir", cfg.DataDir,
		"--pidfile", filepath.Join(cfg.DataDir, "i2pd.pid"),
	)
	if err := chownProcessPaths(cfg.UID, cfg.GID, cfg.ConfigDir, cfg.DataDir, cfg.LogDir); err != nil {
		return err
	}
	if err := setProcessIdentity(process, cfg.UID, cfg.GID); err != nil {
		return err
	}
	process.Stdout, process.Stderr = io.Discard, io.Discard
	if err := process.Start(); err != nil {
		return fmt.Errorf("start i2pd provider: %w", err)
	}
	done := make(chan struct{})
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		_ = process.Process.Kill()
		_ = process.Wait()
		return context.Canceled
	}
	s.process = process
	s.processDone = done
	s.processErr = nil
	s.mu.Unlock()
	go func() {
		err := process.Wait()
		s.mu.Lock()
		s.processErr = err
		s.mu.Unlock()
		close(done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = signalTorProcess(process)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = process.Process.Kill()
				<-done
			}
		case <-done:
		}
	}()
	return nil
}

func (s *I2PService) maintain(ctx context.Context, cfg I2PConfig, keyPath string, key []byte) {
	backoff := 5 * time.Second
	processRestarts := 0
	for {
		if len(key) == 0 {
			if storedKey, err := readI2PKey(keyPath); err == nil {
				key = storedKey
			}
		}
		if s.Provider() == I2PProviderI2PD && s.processExited() {
			if err := s.startI2PD(ctx, s.processConfig, s.processBinary); err != nil {
				s.fail(err)
				if processRestarts >= 3 {
					select {
					case <-ctx.Done():
						return
					case <-s.restart:
						processRestarts = 0
						backoff = time.Second
						continue
					}
				}
				delays := [...]time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
				delay := delays[processRestarts]
				processRestarts++
				if !waitI2P(ctx, delay) {
					return
				}
				continue
			}
		}
		if err := s.connect(ctx, cfg, keyPath, key); err != nil {
			if errors.Is(err, errI2PChildExitedAtStartup) {
				s.mu.RLock()
				processErr := s.processErr
				s.mu.RUnlock()
				err = fmt.Errorf("%w (%v)", errI2PChildExitedAtStartup, processErr)
			}
			s.fail(err)
			if s.Provider() == I2PProviderI2PD {
				s.stopI2PD()
				if errors.Is(err, errI2PChildExitedAtStartup) {
					select {
					case <-ctx.Done():
						return
					case <-s.restart:
						processRestarts = 0
						backoff = time.Second
						continue
					}
				}
				if processRestarts >= 3 {
					select {
					case <-ctx.Done():
						return
					case <-s.restart:
						processRestarts = 0
						backoff = time.Second
						continue
					}
				}
				delays := [...]time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
				delay := delays[processRestarts]
				processRestarts++
				if !waitI2P(ctx, delay) {
					return
				}
				continue
			}
			delay := backoff
			if errors.Is(err, errI2PDuplicateDestination) {
				delay = 60 * time.Second
			}
			if !waitI2P(ctx, delay) {
				return
			}
			backoff = min(backoff*2, 5*time.Minute)
			continue
		}
		backoff = 5 * time.Second
		processRestarts = 0
		ticker := time.NewTicker(i2pProbeInterval)
		unhealthy := false
		probeFailures := 0
		s.mu.RLock()
		controlConn, forwardConn := s.controlConn, s.forwardConn
		s.mu.RUnlock()
		socketLoss := make(chan error, 2)
		monitorSAMSocket(ctx, controlConn, "control", socketLoss)
		monitorSAMSocket(ctx, forwardConn, "forward", socketLoss)
		for !unhealthy {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case err := <-socketLoss:
				s.fail(err)
				unhealthy = true
			case <-ticker.C:
				if s.Provider() == I2PProviderI2PD && s.processExited() {
					unhealthy = true
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, i2pProbeTimeout)
				conn, _, err := samDial(probeCtx, s.samAddress)
				cancel()
				if err == nil {
					_, _ = io.WriteString(conn, "QUIT\n")
					_ = conn.Close()
					probeFailures = 0
				} else {
					probeFailures++
					unhealthy = probeFailures >= i2pProbeFailureLimit
				}
			}
		}
		ticker.Stop()
		if s.Provider() == I2PProviderI2PD {
			s.stopI2PD()
		}
		s.fail(fmt.Errorf("I2P provider is unresponsive"))
		if !waitI2P(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

// Restart resumes an I2P provider after its bounded automatic recovery attempts
// are exhausted. It is safe to call while the service is already recovering.
func (s *I2PService) Restart() error {
	if s == nil {
		return errors.New("I2P service is unavailable")
	}
	s.mu.RLock()
	stopped, provider := s.stopped, s.provider
	s.mu.RUnlock()
	if stopped || provider == I2PProviderNone {
		return errors.New("I2P provider is unavailable")
	}
	select {
	case s.restart <- struct{}{}:
	default:
	}
	return nil
}

func (s *I2PService) stopI2PD() {
	s.mu.RLock()
	process, done := s.process, s.processDone
	s.mu.RUnlock()
	if process == nil || process.Process == nil || done == nil || s.processExited() {
		return
	}
	_ = signalTorProcess(process)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = process.Process.Kill()
		<-done
	}
}

func (s *I2PService) processExited() bool {
	s.mu.RLock()
	done := s.processDone
	s.mu.RUnlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func waitI2P(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *I2PService) connect(ctx context.Context, cfg I2PConfig, keyPath string, key []byte) error {
	timeout := cfg.BootstrapTimeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	bootstrapCtx, cancel := context.WithTimeout(ctx, timeout)
	defer func() { cancel() }()
	if s.provider == I2PProviderI2PD {
		s.mu.RLock()
		processDone := s.processDone
		s.mu.RUnlock()
		startupCtx, cancelStartup := context.WithTimeout(bootstrapCtx, 60*time.Second)
		err := waitForSAM(startupCtx, s.samAddress, processDone)
		cancelStartup()
		if err != nil {
			return err
		}
	}
	control, reader, err := samDial(bootstrapCtx, s.samAddress)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		_ = control.Close()
		return context.Canceled
	}
	s.controlConn = control
	s.mu.Unlock()
	if len(key) == 0 {
		key, err = samGenerateDestination(control, reader, cfg.SignatureType)
		if err != nil {
			return err
		}
		if err := writeI2PKey(keyPath, key); err != nil {
			return err
		}
	}
	destination, err := decodeI2PPrivateKey(key)
	if err != nil {
		return fmt.Errorf("parse I2P destination key in %s", keyPath)
	}
	s.mu.Lock()
	s.address = i2pAddress(destination)
	s.sessionID = fmt.Sprintf("site-%d", os.Getpid())
	sessionID := s.sessionID
	s.state = "building"
	s.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		sessionID, err = samCreateSession(bootstrapCtx, control, reader, sessionID, key, cfg)
		if err == nil {
			break
		}
		if attempt != 0 || !errors.Is(err, errI2PSessionBuildTimeout) || ctx.Err() != nil {
			return err
		}
		_ = control.Close()
		cancel()
		retryContext, retryCancel := context.WithTimeout(ctx, timeout)
		defer retryCancel()
		bootstrapCtx = retryContext
		control, reader, err = samDial(bootstrapCtx, s.samAddress)
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			_ = control.Close()
			return context.Canceled
		}
		s.controlConn = control
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.sessionID = sessionID
	s.mu.Unlock()
	forward, forwardReader, err := samDial(bootstrapCtx, s.samAddress)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		_ = forward.Close()
		return context.Canceled
	}
	s.forwardConn = forward
	s.mu.Unlock()
	if err := samForward(bootstrapCtx, forward, forwardReader, sessionID, cfg.BackendPort); err != nil {
		return err
	}
	_ = control.SetDeadline(time.Time{})
	_ = forward.SetDeadline(time.Time{})
	s.mu.Lock()
	if !s.stopped {
		s.state = "running"
	}
	s.mu.Unlock()
	return nil
}

func (s *I2PService) fail(err error) {
	s.mu.Lock()
	if !s.stopped {
		s.state = "error"
		s.lastError = err.Error()
	}
	control, forward := s.controlConn, s.forwardConn
	s.controlConn, s.forwardConn = nil, nil
	s.mu.Unlock()
	if forward != nil {
		_ = forward.Close()
	}
	if control != nil {
		_ = control.Close()
	}
}

// LastError returns a startup/connection failure with secret values omitted.
func (s *I2PService) LastError() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.lastError }

// Address is the persisted destination's canonical b32.i2p address.
func (s *I2PService) Address() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.address }

// Provider identifies the i2pd or external SAM provider.
func (s *I2PService) Provider() I2PProvider { s.mu.RLock(); defer s.mu.RUnlock(); return s.provider }

// State returns disabled, starting, building, running, or error.
func (s *I2PService) State() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.state }

// BackendPort returns the dedicated loopback backend port, or zero when no
// provider was available and no listener was allocated.
func (s *I2PService) BackendPort() int { s.mu.RLock(); defer s.mu.RUnlock(); return s.backendPort }

// Close removes the forwarding socket/session and terminates an owned i2pd.
func (s *I2PService) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	s.state = "disabled"
	cancel := s.cancel
	forward, control := s.forwardConn, s.controlConn
	process, processDone := s.process, s.processDone
	backendServer, backend := s.backendServer, s.backend
	s.forwardConn, s.controlConn = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var errs []error
	if forward != nil {
		_, _ = io.WriteString(forward, "QUIT\n")
		if err := forward.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if control != nil {
		_, _ = io.WriteString(control, "QUIT\n")
		if err := control.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if process != nil && process.Process != nil {
		_ = signalTorProcess(process)
		select {
		case <-processDone:
		case <-time.After(10 * time.Second):
			_ = process.Process.Kill()
			if processDone != nil {
				<-processDone
			}
		}
	}
	if backendServer != nil {
		if err := backendServer.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	if backend != nil {
		if err := backend.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func validateI2PConfig(cfg *I2PConfig) error {
	if cfg.ConfigDir == "" || cfg.DataDir == "" || cfg.LogDir == "" || cfg.BackendHandler == nil && (cfg.BackendPort < 1 || cfg.BackendPort > 65535) {
		return fmt.Errorf("I2P requires config/data directories and an active backend")
	}
	if cfg.VirtualPort == 0 {
		cfg.VirtualPort = 80
	}
	if cfg.VirtualPort < 1 || cfg.VirtualPort > 65535 {
		return fmt.Errorf("invalid I2P virtual port")
	}
	if cfg.InboundLength == 0 {
		cfg.InboundLength = 3
	}
	if cfg.OutboundLength == 0 {
		cfg.OutboundLength = 3
	}
	if cfg.InboundQuantity == 0 {
		cfg.InboundQuantity = 5
	}
	if cfg.OutboundQuantity == 0 {
		cfg.OutboundQuantity = 5
	}
	if cfg.SignatureType == 0 {
		cfg.SignatureType = 7
	}
	if cfg.InboundLength < 0 || cfg.InboundLength > 7 || cfg.OutboundLength < 0 || cfg.OutboundLength > 7 || cfg.InboundQuantity < 1 || cfg.InboundQuantity > 16 || cfg.OutboundQuantity < 1 || cfg.OutboundQuantity > 16 {
		return fmt.Errorf("invalid I2P tunnel configuration")
	}
	return nil
}

func validateLocalSAMAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid local I2P SAM address")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid local I2P SAM port")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("I2P SAM must be bound to a loopback address")
	}
	return nil
}

func resolveI2PBinary(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	for _, path := range []string{"/usr/bin/i2pd", "/usr/sbin/i2pd", "/usr/local/bin/i2pd", "/opt/homebrew/bin/i2pd"} {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return exec.LookPath("i2pd")
}

func privateDirectory(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create private I2P directory %s", path)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("secure private I2P directory %s", path)
	}
	return nil
}

func reserveLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate I2P SAM port")
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func writeI2PConfig(cfg I2PConfig, samPort int) error {
	tunnelsDir := filepath.Join(cfg.ConfigDir, "tunnels.d")
	if err := privateDirectory(tunnelsDir); err != nil {
		return err
	}
	tunnelConfig := filepath.Join(cfg.ConfigDir, "tunnels.conf")
	if err := os.WriteFile(tunnelConfig, nil, 0o600); err != nil {
		return fmt.Errorf("write private I2P configuration")
	}
	if err := os.Chmod(tunnelConfig, 0o600); err != nil {
		return fmt.Errorf("secure private I2P configuration")
	}
	content := fmt.Sprintf("daemon = false\nipv4 = true\nipv6 = false\nnotransit = true\nfloodfill = false\nlog = file\nlogfile = %s\nloglevel = warn\n\n[http]\nenabled = false\n[httpproxy]\nenabled = false\n[socksproxy]\nenabled = false\n[sam]\nenabled = true\naddress = 127.0.0.1\nport = %d\n[bob]\nenabled = false\n[i2cp]\nenabled = false\n[i2pcontrol]\nenabled = false\n[upnp]\nenabled = false\n", filepath.Join(cfg.LogDir, "i2pd.log"), samPort)
	path := filepath.Join(cfg.ConfigDir, "i2pd.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write private I2P configuration")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("secure private I2P configuration")
	}
	return nil
}

func samDial(ctx context.Context, address string) (net.Conn, *bufio.Reader, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to I2P SAM provider")
	}
	deadline, ok := ctx.Deadline()
	if ok {
		_ = conn.SetDeadline(deadline)
	}
	reader := bufio.NewReader(conn)
	if _, err := io.WriteString(conn, "HELLO VERSION MIN=3.1 MAX=3.3\n"); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("SAM HELLO failed")
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("SAM HELLO failed")
	}
	fields := samFields(strings.TrimSpace(line))
	versionParts := strings.Split(fields["VERSION"], ".")
	major, majorErr := strconv.Atoi(versionParts[0])
	minor, minorErr := 0, error(nil)
	if len(versionParts) > 1 {
		minor, minorErr = strconv.Atoi(versionParts[1])
	}
	if !strings.HasPrefix(strings.TrimSpace(line), "HELLO REPLY RESULT=OK") || majorErr != nil || minorErr != nil || major < 3 || major == 3 && minor < 1 {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("SAM HELLO failed")
	}
	return conn, reader, nil
}

func waitForSAM(ctx context.Context, address string, processDone <-chan struct{}) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, _, err := samDial(ctx, address)
		if err == nil {
			_, _ = io.WriteString(conn, "QUIT\n")
			_ = conn.Close()
			return nil
		}
		select {
		case <-processDone:
			return errI2PChildExitedAtStartup
		case <-ctx.Done():
			return fmt.Errorf("I2P SAM startup timed out: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func monitorSAMSocket(ctx context.Context, conn net.Conn, name string, lost chan<- error) {
	if conn == nil {
		return
	}
	go func() {
		var data [1]byte
		_, err := conn.Read(data[:])
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("I2P SAM %s socket received unexpected data", name)
		} else {
			err = fmt.Errorf("I2P SAM %s socket lost or failed", name)
		}
		select {
		case lost <- err:
		case <-ctx.Done():
		}
	}()
}

func samGenerateDestination(conn net.Conn, reader *bufio.Reader, signatureType int) ([]byte, error) {
	if _, err := fmt.Fprintf(conn, "DEST GENERATE SIGNATURE_TYPE=%d\n", signatureType); err != nil {
		return nil, fmt.Errorf("SAM DEST GENERATE failed")
	}
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(strings.TrimSpace(line), "DEST REPLY") {
		return nil, fmt.Errorf("SAM DEST GENERATE failed")
	}
	fields := samFields(strings.TrimSpace(line))
	key := fields["PRIV"]
	if key == "" {
		return nil, fmt.Errorf("SAM DEST GENERATE returned no destination key")
	}
	return []byte(key), nil
}

func isTimeoutError(err error) bool {
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

func samCreateSession(ctx context.Context, conn net.Conn, reader *bufio.Reader, id string, key []byte, cfg I2PConfig) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		_ = conn.SetDeadline(deadlineFor(ctx))
		command := fmt.Sprintf("SESSION CREATE STYLE=STREAM ID=%s DESTINATION=%s i2cp.leaseSetEncType=4 inbound.length=%d outbound.length=%d inbound.quantity=%d outbound.quantity=%d\n", id, key, cfg.InboundLength, cfg.OutboundLength, cfg.InboundQuantity, cfg.OutboundQuantity)
		if _, err := io.WriteString(conn, command); err != nil {
			return "", fmt.Errorf("SAM SESSION CREATE failed")
		}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				if ctx.Err() != nil || isTimeoutError(err) {
					return "", errI2PSessionBuildTimeout
				}
				return "", fmt.Errorf("SAM SESSION CREATE failed")
			}
			fields := samFields(strings.TrimSpace(line))
			if fields["RESULT"] == "OK" {
				return id, nil
			}
			if fields["RESULT"] != "" {
				if fields["RESULT"] == "DUPLICATED_ID" && attempt == 0 {
					id = id + "-" + randomHex(8)
					break
				}
				if fields["RESULT"] == "DUPLICATED_DEST" {
					return "", fmt.Errorf("%w (DUPLICATED_DEST)", errI2PDuplicateDestination)
				}
				if fields["RESULT"] == "INVALID_KEY" {
					return "", fmt.Errorf("SAM SESSION CREATE rejected the persisted destination key (INVALID_KEY)")
				}
				return "", fmt.Errorf("SAM SESSION CREATE failed with %s", fields["RESULT"])
			}
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("I2P tunnel build timed out")
			default:
			}
		}
	}
	return "", fmt.Errorf("SAM SESSION CREATE failed with DUPLICATED_ID after one retry")
}

func samForward(ctx context.Context, conn net.Conn, reader *bufio.Reader, id string, backendPort int) error {
	_ = conn.SetDeadline(deadlineFor(ctx))
	if _, err := fmt.Fprintf(conn, "STREAM FORWARD ID=%s PORT=%d HOST=127.0.0.1 SILENT=true\n", id, backendPort); err != nil {
		return fmt.Errorf("SAM STREAM FORWARD failed")
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("SAM STREAM FORWARD failed")
	}
	fields := samFields(strings.TrimSpace(line))
	if fields["RESULT"] != "OK" {
		return fmt.Errorf("SAM STREAM FORWARD failed")
	}
	return nil
}

func samFields(line string) map[string]string {
	fields := make(map[string]string)
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return fields
	}
	for _, part := range parts[1:] {
		key, value, found := strings.Cut(part, "=")
		if found {
			fields[key] = value
		}
	}
	return fields
}

func deadlineFor(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(5 * time.Minute)
}

func readI2PKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() < 1 || info.Size() > 16384 {
		return nil, fmt.Errorf("invalid I2P private key file %s", path)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read I2P private key file %s", path)
	}
	return value, nil
}

func writeI2PKey(path string, key []byte) error {
	if _, err := decodeI2PPrivateKey(key); err != nil {
		return fmt.Errorf("SAM returned an invalid I2P destination key")
	}
	tmp := path + ".new"
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create I2P destination key")
	}
	if _, err = file.Write(key); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write I2P destination key")
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close I2P destination key")
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install I2P destination key")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func decodeI2PPrivateKey(value []byte) ([]byte, error) {
	encoded := strings.NewReplacer("-", "+", "~", "/").Replace(string(value))
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(decoded) < 387 {
		return nil, fmt.Errorf("invalid I2P destination key")
	}
	certificateLength := int(binary.BigEndian.Uint16(decoded[385:387]))
	destinationLength := 387 + certificateLength
	if destinationLength > len(decoded) || destinationLength < 387 {
		return nil, fmt.Errorf("invalid I2P destination key")
	}
	return decoded[:destinationLength], nil
}

func i2pAddress(destination []byte) string {
	sum := sha256.Sum256(destination)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])) + ".b32.i2p"
}

func randomHex(size int) string {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return fmt.Sprintf("%x", value)
}
