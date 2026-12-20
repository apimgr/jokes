package logs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/metrics"
)

// Outputs owns configured log files and routes structured application messages.
type Outputs struct {
	mu     sync.Mutex
	dir    string
	config config.LogsConfig
	files  map[string]*os.File
}

// OpenOutputs opens enabled non-audit log files in append mode.
func OpenOutputs(dir string, cfg config.LogsConfig) (*Outputs, error) {
	outputs := &Outputs{dir: dir, config: cfg, files: make(map[string]*os.File)}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	if err := outputs.openFiles(); err != nil {
		_ = outputs.Close()
		return nil, err
	}
	return outputs, nil
}

func (o *Outputs) openFiles() error {
	used := make(map[string]string)
	auditPolicy := o.config.Effective("audit")
	if auditPolicy.Enabled == nil || *auditPolicy.Enabled {
		filename := auditPolicy.Filename
		if filename == "" {
			filename = "audit.log"
		}
		if filepath.Base(filename) != filename || filename == "." || filename == ".." {
			return fmt.Errorf("invalid audit log filename %q", filename)
		}
		used[filename] = "audit"
	}
	for _, kind := range []string{"access", "server", "error", "security", "debug"} {
		policy := o.config.Effective(kind)
		if policy.Enabled != nil && !*policy.Enabled {
			continue
		}
		filename := policy.Filename
		if filename == "" {
			filename = kind + ".log"
		}
		if filepath.Base(filename) != filename || filename == "." || filename == ".." {
			return fmt.Errorf("invalid %s log filename %q", kind, filename)
		}
		if previous := used[filename]; previous != "" {
			return fmt.Errorf("%s and %s logs cannot share filename %q", previous, kind, filename)
		}
		used[filename] = kind
		path := filepath.Join(o.dir, filename)
		info, err := os.Lstat(path)
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("%s log path is not a regular file", kind)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
		if err != nil {
			return fmt.Errorf("open %s log: %w", kind, err)
		}
		if err := file.Chmod(0o640); err != nil {
			_ = file.Close()
			return err
		}
		o.files[kind] = file
	}
	return nil
}

// AccessWriter returns the configured access log writer.
func (o *Outputs) AccessWriter() io.Writer { return outputWriter{o: o, kind: "access"} }

// ServerWriter returns the configured server log writer.
func (o *Outputs) ServerWriter() io.Writer { return outputWriter{o: o, kind: "server"} }

type outputWriter struct {
	o    *Outputs
	kind string
}

func (writer outputWriter) Write(data []byte) (int, error) {
	if writer.o == nil {
		return len(data), nil
	}
	writer.o.mu.Lock()
	defer writer.o.mu.Unlock()
	if writer.kind == "server" && !logLevelEnabled(string(data), writer.o.config.Level) {
		return len(data), nil
	}
	clean := sanitizeLogBytes(data)
	file := writer.o.files[writer.kind]
	if file == nil {
		return len(data), nil
	}
	formatted := clean
	if writer.kind != "access" {
		formatted = formatLogData(clean, writer.o.config.Effective(writer.kind))
	}
	_, err := file.Write(formatted)
	if err != nil {
		return 0, err
	}
	if writer.kind == "server" {
		message := string(data)
		if strings.Contains(message, "ERROR") || strings.Contains(message, "CRITICAL") || strings.Contains(message, "❌") {
			if target := writer.o.files["error"]; target != nil {
				if _, err := target.Write(formatLogData(clean, writer.o.config.Effective("error"))); err != nil {
					return 0, err
				}
			}
		}
		if strings.Contains(strings.ToLower(message), "security.") {
			if target := writer.o.files["security"]; target != nil {
				if _, err := target.Write(formatLogData(clean, writer.o.config.Effective("security"))); err != nil {
					return 0, err
				}
			}
		}
		if strings.EqualFold(writer.o.config.Level, "debug") {
			if target := writer.o.files["debug"]; target != nil {
				if _, err := target.Write(formatLogData(clean, writer.o.config.Effective("debug"))); err != nil {
					return 0, err
				}
			}
		}
	}
	return len(data), nil
}

func formatLogData(data []byte, policy config.LogKindConfig) []byte {
	if policy.Format == "" || policy.Format == "text" || policy.Format == "apache" || policy.Format == "nginx" || policy.Format == "fail2ban" {
		return data
	}
	if policy.Format == "custom" {
		replacements := []string{"{time}", time.Now().UTC().Format(time.RFC3339), "{message}", strings.TrimSpace(string(data)), "{level}", inferLogLevel(string(data))}
		return sanitizeLogBytes([]byte(strings.NewReplacer(replacements...).Replace(policy.Custom) + "\n"))
	}
	if policy.Format != "json" && policy.Format != "syslog" && policy.Format != "cef" {
		return data
	}
	var result strings.Builder
	for _, rawLine := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if rawLine == "" {
			continue
		}
		timestamp := time.Now().UTC().Format(time.RFC3339Nano)
		level := inferLogLevel(rawLine)
		var line string
		switch policy.Format {
		case "json":
			encoded, _ := json.Marshal(map[string]string{"time": timestamp, "level": level, "msg": rawLine})
			line = string(sanitizeLogBytes(encoded))
		case "syslog":
			line = fmt.Sprintf("<14>1 %s localhost jokes - - - %s", timestamp, rawLine)
		case "cef":
			line = fmt.Sprintf("CEF:0|apimgr|jokes|1|security-event|Security event|5|msg=%s", strings.ReplaceAll(rawLine, "|", "\\|"))
		}
		result.WriteString(line)
		result.WriteByte('\n')
	}
	return []byte(result.String())
}

func inferLogLevel(message string) string {
	switch {
	case strings.Contains(message, "CRITICAL"):
		return "CRITICAL"
	case strings.Contains(message, "ERROR") || strings.Contains(message, "❌"):
		return "ERROR"
	case strings.Contains(message, "WARN") || strings.Contains(message, "WARNING"):
		return "WARN"
	case strings.Contains(message, "DEBUG"):
		return "DEBUG"
	default:
		return "INFO"
	}
}

func logLevelEnabled(message, configured string) bool {
	configured = strings.ToLower(strings.TrimSpace(configured))
	rank := map[string]int{"debug": 0, "info": 1, "warn": 2, "error": 3}[configured]
	level := 1
	switch {
	case strings.Contains(message, "DEBUG"):
		level = 0
	case strings.Contains(message, "WARN") || strings.Contains(message, "WARNING"):
		level = 2
	case strings.Contains(message, "ERROR") || strings.Contains(message, "CRITICAL") || strings.Contains(message, "❌"):
		level = 3
	}
	return level >= rank
}

func sanitizeLogBytes(data []byte) []byte {
	clean := make([]byte, 0, len(data))
	ansi := false
	for index := 0; index < len(data); index++ {
		value := data[index]
		if value == 0x1b {
			ansi = true
			continue
		}
		if ansi {
			if value >= 0x40 && value <= 0x7e {
				ansi = false
			}
			continue
		}
		if value == '\n' || value == '\t' {
			clean = append(clean, value)
		} else if value >= 0x20 && value <= 0x7e {
			clean = append(clean, value)
		} else {
			clean = append(clean, ' ')
		}
	}
	if len(clean) == 0 {
		return clean
	}
	trailingNewline := clean[len(clean)-1] == '\n'
	lines := strings.Split(strings.TrimSuffix(string(clean), "\n"), "\n")
	redacted := make([]byte, 0, len(clean))
	for index, line := range lines {
		redacted = append(redacted, metrics.SanitizeLogMessage(line)...)
		if index < len(lines)-1 || trailingNewline {
			redacted = append(redacted, '\n')
		}
	}
	return redacted
}

// SetLogLevel updates the routing threshold after a mode override.
func (o *Outputs) SetLogLevel(level string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.config.Level = level
	o.mu.Unlock()
}

// Rotate closes open handles, rotates configured files, and reopens them.
func (o *Outputs) Rotate(now time.Time) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.closeFiles(); err != nil {
		return err
	}
	if err := RotateConfigured(o.dir, o.config, now); err != nil {
		_ = o.openFiles()
		return err
	}
	return o.openFiles()
}

// Reopen closes current log descriptors and opens the same configured files again.
func (o *Outputs) Reopen() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	closeErr := o.closeFiles()
	if err := o.openFiles(); err != nil {
		_ = o.closeFiles()
		return errors.Join(closeErr, err)
	}
	return closeErr
}

func (o *Outputs) closeFiles() error {
	var failures []error
	for kind, file := range o.files {
		if err := file.Close(); err != nil {
			failures = append(failures, fmt.Errorf("close %s log: %w", kind, err))
		}
		delete(o.files, kind)
	}
	return errors.Join(failures...)
}

// Close flushes and closes all owned log files.
func (o *Outputs) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closeFiles()
}
