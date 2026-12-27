package logs

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/jokes/src/metrics"
)

const (
	syslogQueueSize  = 4096
	syslogMaxRetries = 3
)

// SyslogOptions configures asynchronous RFC 5424 delivery.
type SyslogOptions struct {
	Address       string
	Transport     string
	AppName       string
	Facility      string
	ForwardDebug  bool
	TLSVerifyPeer bool
	TLSCAFile     string
	TLSClientCert string
	TLSClientKey  string
	RedactValues  []string
}

type syslogRecord struct {
	stream string
	level  string
	line   string
	time   time.Time
}

// SyslogSink queues log records and delivers them outside request goroutines.
type SyslogSink struct {
	options          SyslogOptions
	network          string
	address          string
	host             string
	items            chan syslogRecord
	done             chan struct{}
	mu               sync.RWMutex
	closed           atomic.Bool
	dropped          atomic.Uint64
	lastWarn         atomic.Int64
	lastDeliveryWarn atomic.Int64
	onDrop           func()
}

// NewSyslogSink validates transport and TLS settings, then starts its worker.
func NewSyslogSink(options SyslogOptions) (*SyslogSink, error) {
	options.Transport = strings.ToLower(strings.TrimSpace(options.Transport))
	if options.Transport == "" {
		options.Transport = "udp"
	}
	if options.Transport != "udp" && options.Transport != "tcp" && options.Transport != "tls" {
		return nil, errors.New("log.syslog.transport must be udp, tcp, or tls")
	}
	if strings.TrimSpace(options.AppName) == "" {
		options.AppName = "jokes"
	}
	if len(options.AppName) > 48 || strings.ContainsAny(options.AppName, " \t\r\n\"[]") {
		return nil, errors.New("log.syslog.app_name is invalid for RFC 5424")
	}
	facility, ok := syslogFacilities[strings.ToLower(strings.TrimSpace(options.Facility))]
	if !ok {
		return nil, errors.New("log.syslog.facility is invalid")
	}
	options.Facility = strconv.Itoa(facility)
	network, address, host, err := normalizeSyslogAddress(options.Address, options.Transport)
	if err != nil {
		return nil, err
	}
	if options.Transport == "tls" && network != "tcp" {
		return nil, errors.New("log.syslog TLS requires a network address")
	}
	if (options.TLSClientCert == "") != (options.TLSClientKey == "") {
		return nil, errors.New("log.syslog client certificate and key must be configured together")
	}
	if options.Transport == "tls" && options.TLSClientKey != "" {
		info, err := os.Stat(options.TLSClientKey)
		if err != nil {
			return nil, fmt.Errorf("stat syslog TLS client key: %w", err)
		}
		if info.Mode().Perm() != 0o600 {
			return nil, errors.New("log.syslog TLS client key must have mode 0600")
		}
	}
	if options.Transport == "tls" {
		if _, err := buildSyslogTLSConfig(options, host); err != nil {
			return nil, err
		}
	}
	sink := &SyslogSink{options: options, network: network, address: address, host: host, items: make(chan syslogRecord, syslogQueueSize), done: make(chan struct{})}
	go sink.run()
	return sink, nil
}

var syslogFacilities = map[string]int{
	"kern": 0, "user": 1, "mail": 2, "daemon": 3, "auth": 4, "syslog": 5,
	"lpr": 6, "news": 7, "uucp": 8, "cron": 9, "authpriv": 10, "ftp": 11,
	"ntp": 12, "audit": 13, "alert": 14, "clock": 15,
	"local0": 16, "local1": 17, "local2": 18, "local3": 19,
	"local4": 20, "local5": 21, "local6": 22, "local7": 23,
}

func normalizeSyslogAddress(raw, transport string) (string, string, string, error) {
	address := strings.TrimSpace(raw)
	if address == "" {
		return "", "", "", errors.New("log.syslog.address is required when syslog is enabled")
	}
	if filepath.IsAbs(address) {
		if transport == "tls" {
			return "", "", "", errors.New("log.syslog TLS does not support Unix socket paths")
		}
		network := "unixgram"
		if transport == "tcp" {
			network = "unix"
		}
		return network, filepath.Clean(address), "", nil
	}
	defaultPort := "514"
	if transport == "tls" {
		defaultPort = "6514"
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		if strings.HasPrefix(address, "[") && strings.HasSuffix(address, "]") {
			host = strings.Trim(address, "[]")
		} else if strings.Contains(address, ":") {
			return "", "", "", errors.New("log.syslog IPv6 addresses must be bracketed")
		} else {
			host = address
		}
		port = defaultPort
	}
	if host == "" {
		return "", "", "", errors.New("log.syslog.address has no host")
	}
	if port == "" {
		port = defaultPort
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return "", "", "", errors.New("log.syslog.address has an invalid port")
	}
	port = strconv.FormatUint(portNumber, 10)
	network := transport
	if transport == "tls" {
		network = "tcp"
	}
	return network, net.JoinHostPort(host, port), host, nil
}

// Write queues a sanitized record and never waits for network delivery.
func (sink *SyslogSink) Write(stream string, data []byte) {
	if sink == nil {
		return
	}
	sink.mu.RLock()
	defer sink.mu.RUnlock()
	if stream == "debug" && !sink.options.ForwardDebug {
		return
	}
	if sink.closed.Load() {
		return
	}
	for _, line := range strings.Split(strings.TrimRight(string(data), "\r\n"), "\n") {
		if line == "" {
			continue
		}
		level := inferLogLevel(line)
		if stream == "server" && (level == "DEBUG" || level == "TRACE") {
			continue
		}
		record := syslogRecord{stream: stream, level: level, line: metrics.SanitizeLogMessageWithSecrets(string(sanitizeLogBytes([]byte(line))), sink.options.RedactValues), time: time.Now().UTC()}
		select {
		case sink.items <- record:
		default:
			sink.dropped.Add(1)
			if sink.onDrop != nil {
				sink.onDrop()
			}
			sink.warnDropped()
		}
	}
}

// SetRedactionSecrets updates configured credential values used at the remote boundary.
func (sink *SyslogSink) SetRedactionSecrets(secrets []string) {
	if sink == nil {
		return
	}
	sink.mu.Lock()
	sink.options.RedactValues = append([]string(nil), secrets...)
	sink.mu.Unlock()
}

// SetDropRecorder installs a non-blocking counter callback for dropped records.
func (sink *SyslogSink) SetDropRecorder(record func()) {
	if sink == nil {
		return
	}
	sink.mu.Lock()
	sink.onDrop = record
	sink.mu.Unlock()
}

func (sink *SyslogSink) warnDropped() {
	now := time.Now().Unix()
	previous := sink.lastWarn.Load()
	if now-previous < 60 || !sink.lastWarn.CompareAndSwap(previous, now) {
		return
	}
	_, _ = fmt.Fprintln(os.Stderr, "WARN remote syslog queue is full; dropping newest log records")
}

// Dropped returns the number of records rejected because the queue was full.
func (sink *SyslogSink) Dropped() uint64 {
	if sink == nil {
		return 0
	}
	return sink.dropped.Load()
}

func (sink *SyslogSink) run() {
	defer close(sink.done)
	for record := range sink.items {
		message := FormatRFC5424(record.stream, record.level, record.line, record.time, sink.options.AppName, sink.options.Facility)
		if err := sink.send(message); err != nil {
			sink.warnDelivery(err)
		}
	}
}

func (sink *SyslogSink) warnDelivery(err error) {
	now := time.Now().Unix()
	previous := sink.lastDeliveryWarn.Load()
	if now-previous < 60 || !sink.lastDeliveryWarn.CompareAndSwap(previous, now) {
		return
	}
	_, _ = fmt.Fprintf(os.Stderr, "WARN remote syslog delivery failed: %s\n", metrics.SanitizeLogMessage(err.Error()))
}

func (sink *SyslogSink) send(message string) error {
	var lastErr error
	for attempt := 0; attempt < syslogMaxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<(attempt-1)) * 100 * time.Millisecond)
		}
		if err := sink.sendOnce(message); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return lastErr
}

func (sink *SyslogSink) sendOnce(message string) error {
	return sink.writeMessage(message)
}

func (sink *SyslogSink) writeMessage(message string) error {
	var connection net.Conn
	var err error
	if sink.options.Transport == "tls" {
		configuration, configErr := sink.tlsConfig()
		if configErr != nil {
			return configErr
		}
		connection, err = tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", sink.address, configuration)
	} else {
		connection, err = net.DialTimeout(sink.network, sink.address, 5*time.Second)
	}
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	if sink.options.Transport == "udp" || sink.network == "unixgram" {
		_, err = io.WriteString(connection, message)
		return err
	}
	frame := strconv.Itoa(len(message)) + " " + message
	_, err = io.WriteString(connection, frame)
	return err
}

func (sink *SyslogSink) tlsConfig() (*tls.Config, error) {
	return buildSyslogTLSConfig(sink.options, sink.host)
}

func buildSyslogTLSConfig(options SyslogOptions, host string) (*tls.Config, error) {
	configuration := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, InsecureSkipVerify: !options.TLSVerifyPeer}
	if options.TLSCAFile != "" {
		data, err := os.ReadFile(options.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("read syslog TLS CA: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("syslog TLS CA file contains no certificates")
		}
		configuration.RootCAs = roots
	}
	if options.TLSClientCert != "" {
		certificate, err := tls.LoadX509KeyPair(options.TLSClientCert, options.TLSClientKey)
		if err != nil {
			return nil, fmt.Errorf("load syslog TLS client certificate: %w", err)
		}
		configuration.Certificates = []tls.Certificate{certificate}
	}
	return configuration, nil
}

// FormatRFC5424 formats one message with a structured stream identifier.
func FormatRFC5424(stream, level, message string, timestamp time.Time, appName, facilityName string) string {
	facility := syslogFacilities[strings.ToLower(strings.TrimSpace(facilityName))]
	severity := map[string]int{"CRITICAL": 2, "ERROR": 3, "WARN": 4, "WARNING": 4, "INFO": 6, "DEBUG": 7, "TRACE": 7}[strings.ToUpper(strings.TrimSpace(level))]
	priority := facility*8 + severity
	if timestamp.IsZero() {
		timestamp = time.Now().UTC()
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "-"
	}
	stream = cleanSyslogToken(stream, 32)
	if stream == "" {
		stream = "server"
	}
	appName = cleanSyslogToken(appName, 48)
	if appName == "" {
		appName = "jokes"
	}
	message = strings.Map(func(value rune) rune {
		if value < 0x20 || value == 0x7f {
			return ' '
		}
		return value
	}, message)
	structured := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `]`, `\]`).Replace(stream)
	return fmt.Sprintf("<%d>1 %s %s %s %d %s [jokes stream=\"%s\"] %s", priority, timestamp.UTC().Format(time.RFC3339Nano), cleanSyslogToken(hostname, 255), appName, os.Getpid(), strings.ToUpper(stream), structured, message)
}

func cleanSyslogToken(value string, max int) string {
	value = strings.Map(func(value rune) rune {
		if value < 0x21 || value > 0x7e || strings.ContainsRune(`\"[]`, value) {
			return '_'
		}
		return value
	}, value)
	if len(value) > max {
		value = value[:max]
	}
	return value
}

// Close stops queue intake, drains queued messages, and waits for the worker.
func (sink *SyslogSink) Close() {
	if sink == nil {
		return
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !sink.closed.CompareAndSwap(false, true) {
		return
	}
	close(sink.items)
	<-sink.done
}
