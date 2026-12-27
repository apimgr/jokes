package cache

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNormalizeCacheModesAndDefaults(t *testing.T) {
	memory, err := Normalize(CacheBackendConfig{})
	if err != nil || memory.Type != "memory" {
		t.Fatalf("Normalize(empty) = %+v, %v; want memory", memory, err)
	}
	configured, err := Normalize(CacheBackendConfig{Type: "valkey"})
	if err != nil {
		t.Fatalf("Normalize(valkey) error = %v", err)
	}
	if configured.Host != "localhost" || configured.Port != 6379 || configured.PoolSize != 10 || configured.MinIdle != 2 || configured.Timeout != "5s" || configured.Prefix != "jokes:" || configured.TTL != "1h" {
		t.Fatalf("external cache defaults = %+v", configured)
	}
}

func TestNormalizeCacheURL(t *testing.T) {
	cfg, err := Normalize(CacheBackendConfig{Type: "redis", URL: "rediss://alice:secret@cache.example:6380/4"})
	if err != nil {
		t.Fatalf("Normalize(URL) error = %v", err)
	}
	if cfg.Host != "cache.example" || cfg.Port != 6380 || cfg.Username != "alice" || cfg.Password != "secret" || cfg.DB != 4 || !cfg.TLS {
		t.Fatalf("normalized cache URL = %+v", cfg)
	}
	for _, raw := range []string{
		"http://cache.example",
		"redis://cache.example:70000",
		"redis://cache.example/-1",
		"redis://cache.example/0?tls=maybe",
	} {
		if _, err := Normalize(CacheBackendConfig{Type: "valkey", URL: raw}); err == nil {
			t.Errorf("Normalize(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestNormalizeCacheURLAcceptsRawPasswordAndValkeys(t *testing.T) {
	cfg, err := Normalize(CacheBackendConfig{Type: "valkey", URL: "valkeys://alice:p@ss:/?#[] value@cache.example:6380/3"})
	if err != nil {
		t.Fatalf("Normalize(raw URL) error = %v", err)
	}
	if cfg.Host != "cache.example" || cfg.Port != 6380 || cfg.Username != "alice" || cfg.Password != "p@ss:/?#[] value" || cfg.DB != 3 || !cfg.TLS {
		t.Fatalf("normalized cache URL = %+v", cfg)
	}
	queryTLS, err := Normalize(CacheBackendConfig{Type: "redis", URL: "redis://cache.example:6379/0?tls=true"})
	if err != nil || !queryTLS.TLS {
		t.Fatalf("Normalize(tls query) = %+v, %v; want TLS enabled", queryTLS, err)
	}
	queryPassword, err := Normalize(CacheBackendConfig{Type: "valkey", URL: "valkey://cache.example/0?password=p%40ss&tls=true"})
	if err != nil || queryPassword.Password != "p%40ss" || !queryPassword.TLS {
		t.Fatalf("Normalize(password query) = %+v, %v; want raw query credential and TLS", queryPassword, err)
	}
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "yes", want: true},
		{value: "ON", want: true},
		{value: "deny", want: false},
		{value: "0", want: false},
	} {
		configured, normalizeErr := Normalize(CacheBackendConfig{Type: "redis", URL: "redis://cache.example/0?tls=" + test.value})
		if normalizeErr != nil || configured.TLS != test.want {
			t.Errorf("Normalize(tls=%s) = %+v, %v; want TLS %t", test.value, configured, normalizeErr, test.want)
		}
	}
}

func TestRedisCounterUsesSlidingWindowCommandAndPool(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := listener.Close(); closeErr != nil {
			t.Errorf("close Redis test listener: %v", closeErr)
		}
	}()
	requests := make(chan []string, 2)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() {
			if closeErr := connection.Close(); closeErr != nil {
				t.Errorf("close Redis test connection: %v", closeErr)
			}
		}()
		reader := bufio.NewReader(connection)
		count := 0
		for count < 2 {
			command, readErr := readTestCommand(reader)
			if readErr != nil {
				return
			}
			switch strings.ToUpper(command[0]) {
			case "HELLO":
				_, _ = io.WriteString(connection, "%7\r\n+server\r\n+redis\r\n+version\r\n+7.0.0\r\n+proto\r\n:2\r\n+id\r\n:1\r\n+mode\r\n+standalone\r\n+role\r\n+master\r\n+modules\r\n*0\r\n")
			case "PING":
				_, _ = io.WriteString(connection, "+PONG\r\n")
			case "AUTH", "SELECT", "CLIENT":
				_, _ = io.WriteString(connection, "+OK\r\n")
			case "EVAL":
				count++
				requests <- command
				if _, writeErr := fmt.Fprintf(connection, "*2\r\n:%d\r\n:5000\r\n", count); writeErr != nil {
					t.Errorf("write Redis test response: %v", writeErr)
					return
				}
			default:
				_, _ = io.WriteString(connection, "+OK\r\n")
			}
			if count == 2 {
				return
			}
		}
	}()
	parsed, err := url.Parse("redis://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	counter, err := NewRedisCounter(CacheBackendConfig{
		Type: "valkey", Host: parsed.Hostname(), Port: port, Username: "rate-user", Password: "test-secret",
		DB: 2, PoolSize: 1, MinIdle: 1, Timeout: "1s",
	}, t.TempDir())
	if err != nil {
		t.Fatalf("NewRedisCounter() error = %v", err)
	}
	for expected := int64(1); expected <= 2; expected++ {
		count, retry, err := counter.Increment(context.Background(), "client:192.0.2.1", time.Minute)
		if err != nil || count != expected || retry != 5*time.Second {
			t.Fatalf("Increment() = %d, %s, %v; want %d, 5s, nil", count, retry, err, expected)
		}
	}
	for range 2 {
		command := <-requests
		if len(command) != 7 || strings.ToUpper(command[0]) != "EVAL" || !strings.Contains(command[1], "ZREMRANGEBYSCORE") || command[2] != "1" || !strings.HasPrefix(command[3], "jokes:") {
			t.Fatalf("Redis command = %v, want a prefixed atomic sliding-window EVAL", command)
		}
	}
	<-serverDone
}

func TestRedisCounterProbeUsesSetGetDelete(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	commands := make(chan []string, 3)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		reader := bufio.NewReader(connection)
		var value string
		for index := 0; index < 3; {
			command, readErr := readTestCommand(reader)
			if readErr != nil {
				return
			}
			switch strings.ToUpper(command[0]) {
			case "HELLO":
				_, _ = io.WriteString(connection, "%7\r\n+server\r\n+redis\r\n+version\r\n+7.0.0\r\n+proto\r\n:2\r\n+id\r\n:1\r\n+mode\r\n+standalone\r\n+role\r\n+master\r\n+modules\r\n*0\r\n")
			case "PING":
				_, _ = io.WriteString(connection, "+PONG\r\n")
			case "AUTH", "SELECT", "CLIENT":
				_, _ = io.WriteString(connection, "+OK\r\n")
			case "SET":
				commands <- command
				index++
				value = command[2]
				_, _ = io.WriteString(connection, "+OK\r\n")
			case "GET":
				commands <- command
				index++
				_, _ = fmt.Fprintf(connection, "$%d\r\n%s\r\n", len(value), value)
			case "DEL":
				commands <- command
				index++
				_, _ = io.WriteString(connection, ":1\r\n")
			}
		}
	}()
	parsed, err := url.Parse("redis://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	counter, err := NewRedisCounter(CacheBackendConfig{Type: "redis", Host: parsed.Hostname(), Port: port, PoolSize: 1, Timeout: "1s", Prefix: "test:"}, t.TempDir())
	if err != nil {
		t.Fatalf("NewRedisCounter() error = %v", err)
	}
	t.Cleanup(func() { _ = counter.Close() })
	if err := counter.Probe(context.Background()); err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	for index, expected := range []string{"SET", "GET", "DEL"} {
		command := <-commands
		if strings.ToUpper(command[0]) != expected || command[1] != "test:healthz:probe" {
			t.Fatalf("probe command %d = %v, want %s on the health probe key", index, command, expected)
		}
	}
	<-serverDone
}

func readTestCommand(reader *bufio.Reader) ([]string, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return nil, err
	}
	args := make([]string, count)
	for index := range args {
		lengthLine, readErr := reader.ReadString('\n')
		if readErr != nil {
			return nil, readErr
		}
		length, parseErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(lengthLine, "$")))
		if parseErr != nil {
			return nil, parseErr
		}
		value := make([]byte, length+2)
		if _, readErr := io.ReadFull(reader, value); readErr != nil {
			return nil, readErr
		}
		args[index] = string(value[:length])
	}
	return args, nil
}
