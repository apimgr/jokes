package logs

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
)

func TestFormatRFC5424UsesFacilitySeverityAndEscapedStructuredData(t *testing.T) {
	stamp := time.Date(2026, time.December, 24, 12, 30, 0, 0, time.UTC)
	message := FormatRFC5424("security", "ERROR", "bad\nvalue", stamp, "jokes", "user")
	if !strings.HasPrefix(message, "<11>1 2026-12-24T12:30:00Z ") {
		t.Fatalf("RFC 5424 header = %q", message)
	}
	if !strings.Contains(message, `[jokes stream="security"] bad value`) {
		t.Fatalf("RFC 5424 structured data or message escaping is incorrect: %q", message)
	}
}

func TestDebugStreamContainsOnlyDebugEvents(t *testing.T) {
	input := []byte("INFO startup\nDEBUG cache miss\nWARN rate limited\n")
	if got, want := string(filterLogLevel(input, "DEBUG")), "DEBUG cache miss\n"; got != want {
		t.Fatalf("debug stream = %q, want %q", got, want)
	}
}

func TestFatalServerRecordAlsoWritesErrorLog(t *testing.T) {
	dir := t.TempDir()
	outputs, err := OpenOutputs(dir, config.LogsConfig{})
	if err != nil {
		t.Fatalf("OpenOutputs() error = %v", err)
	}
	if _, err := outputs.ServerWriter().Write([]byte("FATAL server stopped\n")); err != nil {
		t.Fatalf("ServerWriter().Write() error = %v", err)
	}
	if err := outputs.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "error.log"))
	if err != nil {
		t.Fatalf("ReadFile(error.log) error = %v", err)
	}
	if !strings.Contains(string(data), "FATAL server stopped") {
		t.Fatalf("error.log = %q, want fatal record", data)
	}
}

func TestNormalizeSyslogAddressDefaultsAndRejectsInvalidForms(t *testing.T) {
	tests := []struct {
		name      string
		address   string
		transport string
		want      string
		wantErr   bool
	}{
		{name: "udp default", address: "logs.example.test", transport: "udp", want: "logs.example.test:514"},
		{name: "tcp explicit", address: "logs.example.test:5514", transport: "tcp", want: "logs.example.test:5514"},
		{name: "tls default", address: "logs.example.test", transport: "tls", want: "logs.example.test:6514"},
		{name: "IPv6", address: "[::1]", transport: "udp", want: "[::1]:514"},
		{name: "unbracketed IPv6", address: "::1", transport: "udp", wantErr: true},
		{name: "zero port", address: "logs.example.test:0", transport: "tcp", wantErr: true},
		{name: "zero port with leading zero", address: "logs.example.test:00", transport: "tcp", wantErr: true},
		{name: "tls Unix socket", address: "/run/syslog.sock", transport: "tls", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, got, _, err := normalizeSyslogAddress(test.address, test.transport)
			if (err != nil) != test.wantErr || got != test.want {
				t.Fatalf("normalizeSyslogAddress() = %q, %v; want %q, error=%t", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestSyslogSinkSendsUDPMessageAsOneDatagram(t *testing.T) {
	address, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUDP("udp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err := listener.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sink, err := NewSyslogSink(SyslogOptions{Address: listener.LocalAddr().String(), Transport: "udp", AppName: "jokes", Facility: "user", TLSVerifyPeer: true, RedactValues: []string{"private-value"}})
	if err != nil {
		t.Fatal(err)
	}
	sink.Write("access", []byte("GET /healthz 200 token=private-value\n"))
	sink.Close()
	buffer := make([]byte, 2048)
	n, _, err := listener.ReadFromUDP(buffer)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(buffer[:n]), "private-value") || !strings.Contains(string(buffer[:n]), `[jokes stream="access"] GET /healthz 200 token=[REDACTED]`) {
		t.Fatalf("UDP syslog datagram = %q", buffer[:n])
	}
}

func TestSyslogSinkUsesOctetCountingForTCP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	received := make(chan string, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			received <- acceptErr.Error()
			return
		}
		defer func() { _ = connection.Close() }()
		_ = connection.SetReadDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(connection)
		lengthText, readErr := reader.ReadString(' ')
		if readErr != nil {
			received <- readErr.Error()
			return
		}
		length, parseErr := strconv.Atoi(strings.TrimSpace(lengthText))
		if parseErr != nil {
			received <- parseErr.Error()
			return
		}
		payload := make([]byte, length)
		if _, readErr := io.ReadFull(reader, payload); readErr != nil {
			received <- readErr.Error()
			return
		}
		received <- lengthText + string(payload)
	}()
	sink, err := NewSyslogSink(SyslogOptions{Address: listener.Addr().String(), Transport: "tcp", AppName: "jokes", Facility: "user", TLSVerifyPeer: true})
	if err != nil {
		t.Fatal(err)
	}
	sink.Write("server", []byte("INFO startup\n"))
	sink.Close()
	select {
	case frame := <-received:
		separator := strings.IndexByte(frame, ' ')
		if separator <= 0 || frame[:separator+1] != strconv.Itoa(len(frame[separator+1:]))+" " {
			t.Fatalf("TCP syslog frame does not use octet counting: %q", frame)
		}
		if !strings.Contains(frame, `[jokes stream="server"] INFO startup`) {
			t.Fatalf("TCP syslog payload = %q", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TCP syslog message")
	}
}

func TestOpenOutputsKeepsInvalidRemoteSyslogOptional(t *testing.T) {
	dir := t.TempDir()
	outputs, err := OpenOutputs(dir, config.LogsConfig{Syslog: config.SyslogConfig{Enabled: true, Address: "", Transport: "udp", Facility: "user"}})
	if err != nil {
		t.Fatalf("OpenOutputs() error = %v", err)
	}
	if outputs.syslog != nil {
		t.Fatal("invalid optional remote syslog unexpectedly started")
	}
	if err := outputs.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSyslogTLSClientKeyRequiresPrivateMode(t *testing.T) {
	address, err := net.ResolveTCPAddr("tcp", "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "client.key")
	if err := os.WriteFile(keyPath, []byte("not a real key"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = NewSyslogSink(SyslogOptions{Address: address.String(), Transport: "tls", Facility: "user", TLSVerifyPeer: true, TLSClientCert: "cert.pem", TLSClientKey: keyPath})
	if err == nil || !strings.Contains(err.Error(), "mode 0600") {
		t.Fatalf("NewSyslogSink() error = %v, want private-key mode error", err)
	}
}
