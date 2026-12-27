// Package auditlog writes append-only JSONL audit events with a SHA-256 chain.
package auditlog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const ZeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

const (
	severityInfo     = "info"
	severityWarn     = "warn"
	severityError    = "error"
	severityCritical = "critical"
)

// Actor identifies the person or process responsible for an event.
type Actor struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	IP        string `json:"ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

// Event is the caller-supplied portion of an audit record. ID and Time are
// generated when omitted; Prev is always assigned by the writer.
type Event struct {
	ID       string         `json:"id,omitempty"`
	Time     string         `json:"time,omitempty"`
	Event    string         `json:"event"`
	Category string         `json:"category"`
	Severity string         `json:"severity"`
	Actor    Actor          `json:"actor"`
	Target   map[string]any `json:"target,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Source   string         `json:"source,omitempty"`
	Result   string         `json:"result"`
	Prev     string         `json:"prev"`
}

// Verification contains safe integrity metadata and never includes entry data.
type Verification struct {
	Verified bool   `json:"verified"`
	Broken   bool   `json:"broken"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Reason   string `json:"reason,omitempty"`
	LastHash string `json:"last_hash"`
}

// AuditLogOptions controls reporting of chain failures. Callbacks receive only filename,
// line number, and reason; audit entry content is never included.
type AuditLogOptions struct {
	OnChainBroken func(Verification)
	OnReset       func()
	FileMode      os.FileMode
}

// Writer serializes appends, verification, and rotation for one audit file.
type Writer struct {
	mu             sync.Mutex
	path           string
	anchorPath     string
	file           *os.File
	prev           string
	options        AuditLogOptions
	fileMode       os.FileMode
	brokenReported bool
	closed         bool
}

var activeWriters = struct {
	sync.Mutex
	paths map[string]*Writer
}{paths: make(map[string]*Writer)}

// Open verifies the current file and opens it in append-only mode. A damaged
// chain is reported through AuditLogOptions and does not prevent the server continuing.
func Open(path string, options AuditLogOptions) (*Writer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("audit log path is required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	activeWriters.Lock()
	defer activeWriters.Unlock()
	if activeWriters.paths[path] != nil {
		return nil, errors.New("an audit writer is already open for this file")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	fileMode := options.FileMode.Perm()
	if fileMode == 0 {
		fileMode = 0o640
	}
	w := &Writer{path: path, anchorPath: filepath.Join(filepath.Dir(path), "audit.anchor"), options: options, fileMode: fileMode}
	verification, anchor, err := verifyFile(path, w.anchorPath)
	if err != nil {
		return nil, err
	}
	w.prev = verification.LastHash
	if w.prev == "" {
		w.prev = anchor
	}
	if w.prev == "" {
		w.prev = ZeroHash
	}
	if verification.Broken {
		w.reportBroken(verification)
	}
	if verification.LastHash == ZeroHash && anchor == "" {
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) && options.OnReset != nil {
			options.OnReset()
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, w.fileMode)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(w.fileMode); err != nil {
		_ = f.Close()
		return nil, err
	}
	w.file = f
	activeWriters.paths[path] = w
	return w, nil
}

// Append validates and writes one complete JSONL event under the writer lock.
// It returns the event's ULID after the line has been synced to disk.
func (w *Writer) Append(event Event) (string, error) {
	if w == nil {
		return "", errors.New("audit writer is nil")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return "", errors.New("audit writer is closed")
	}
	event = SanitizeEvent(event)
	if err := validateEvent(&event); err != nil {
		return "", err
	}
	if event.ID == "" {
		id, err := NewULID(time.Now())
		if err != nil {
			return "", err
		}
		event.ID = id
	}
	if event.Time == "" {
		event.Time = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	event.Prev = w.prev
	line, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	line = escapeNonASCIIJSON(line)
	lineWithNewline := append(line, '\n')
	written, writeErr := w.file.Write(lineWithNewline)
	if writeErr != nil {
		return "", writeErr
	}
	if written != len(lineWithNewline) {
		return "", io.ErrShortWrite
	}
	w.prev = hashLine(line)
	if err = w.file.Sync(); err != nil {
		return "", err
	}
	return event.ID, nil
}

// SanitizeEvent redacts sensitive audit fields before a caller forwards an event.
func SanitizeEvent(event Event) Event {
	event.Target = sanitizeSensitiveMap(event.Target)
	event.Details = sanitizeSensitiveMap(event.Details)
	event.Reason = sanitizeSensitiveString("reason", event.Reason)
	if event.Actor.Type == "system" {
		event.Actor.UserAgent = ""
	} else {
		event.Actor.UserAgent = sanitizeAuditUserAgent(event.Actor.UserAgent)
	}
	return event
}

func sanitizeAuditUserAgent(value string) string {
	var cleaned strings.Builder
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			cleaned.WriteByte(' ')
			continue
		}
		cleaned.WriteRune(character)
	}
	value = cleaned.String()
	if len(value) <= 256 {
		return value
	}
	value = value[:256]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func sanitizeSensitiveMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	output := make(map[string]any, len(input))
	for key, value := range input {
		if sensitiveAuditKey(key) {
			output[key] = "[redacted]"
			continue
		}
		output[key] = sanitizeSensitiveValue(value)
	}
	return output
}

func sanitizeSensitiveValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return sanitizeSensitiveMap(typed)
	case []any:
		result := make([]any, len(typed))
		for index, item := range typed {
			result[index] = sanitizeSensitiveValue(item)
		}
		return result
	case string:
		return redactAuditURL(typed)
	}
	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() {
		return value
	}
	switch reflected.Kind() {
	case reflect.Map:
		if reflected.Type().Key().Kind() != reflect.String {
			return value
		}
		result := make(map[string]any, reflected.Len())
		iterator := reflected.MapRange()
		for iterator.Next() {
			key := iterator.Key().String()
			if sensitiveAuditKey(key) {
				result[key] = "[redacted]"
			} else {
				result[key] = sanitizeSensitiveValue(iterator.Value().Interface())
			}
		}
		return result
	case reflect.Struct:
		encoded, err := json.Marshal(value)
		if err != nil {
			return value
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return value
		}
		return sanitizeSensitiveValue(decoded)
	default:
		return value
	}
}

func sanitizeSensitiveString(key, value string) string {
	if sensitiveAuditKey(key) {
		return "[redacted]"
	}
	return redactAuditURL(value)
}

func sensitiveAuditKey(key string) bool {
	lowerKey := strings.ToLower(key)
	if strings.HasSuffix(lowerKey, "_count") || strings.HasSuffix(lowerKey, "_deleted") || strings.HasSuffix(lowerKey, "_total") {
		return false
	}
	return strings.Contains(lowerKey, "secret") || strings.Contains(lowerKey, "password") ||
		strings.Contains(lowerKey, "token") || lowerKey == "key" || strings.HasSuffix(lowerKey, "_key")
}

func redactAuditURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.RawQuery == "" {
		return value
	}
	query := parsed.Query()
	changed := false
	for key := range query {
		switch strings.ToLower(key) {
		case "token", "session", "code", "key", "password", "secret", "auth", "pwd", "api_key", "apikey", "access_token", "refresh_token":
			query[key] = []string{"[redacted]"}
			changed = true
		}
	}
	if !changed {
		return value
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func escapeNonASCIIJSON(data []byte) []byte {
	var escaped []byte
	for index := 0; index < len(data); {
		if data[index] < utf8.RuneSelf {
			escaped = append(escaped, data[index])
			index++
			continue
		}
		r, width := utf8.DecodeRune(data[index:])
		index += width
		if r <= 0xffff {
			escaped = fmt.Appendf(escaped, `\u%04x`, r)
			continue
		}
		first, second := utf16.EncodeRune(r)
		escaped = fmt.Appendf(escaped, `\u%04x\u%04x`, first, second)
	}
	return escaped
}

func validateEvent(event *Event) error {
	if strings.TrimSpace(event.Event) == "" || strings.TrimSpace(event.Category) == "" {
		return errors.New("audit event and category are required")
	}
	switch event.Severity {
	case severityInfo, severityWarn, severityError, severityCritical:
	default:
		return fmt.Errorf("invalid audit severity %q", event.Severity)
	}
	if event.Result != "success" && event.Result != "failure" {
		return fmt.Errorf("invalid audit result %q", event.Result)
	}
	switch event.Actor.Type {
	case "owner", "operator":
		if strings.TrimSpace(event.Actor.ID) == "" {
			return fmt.Errorf("actor id is required for %s events", event.Actor.Type)
		}
	case "anonymous":
		if event.Actor.ID != "" {
			return fmt.Errorf("actor id must be omitted for %s events", event.Actor.Type)
		}
	case "system":
		if event.Actor.ID != "" {
			return errors.New("system actor id must be omitted")
		}
	default:
		return fmt.Errorf("invalid audit actor type %q", event.Actor.Type)
	}
	if event.Source == "web" || event.Source == "api" || event.Source == "mcp" {
		if strings.TrimSpace(event.Actor.IP) == "" {
			return fmt.Errorf("actor ip is required for %s events", event.Source)
		}
	}
	if event.ID != "" && !IsULID(event.ID) {
		return errors.New("audit id must be a ULID")
	}
	if event.Time != "" {
		parsed, err := time.Parse("2006-01-02T15:04:05.000Z", event.Time)
		if err != nil || parsed.Location() != time.UTC || parsed.Format("2006-01-02T15:04:05.000Z") != event.Time {
			return errors.New("audit time must be UTC ISO 8601 with milliseconds")
		}
	}
	return nil
}

// NewULID returns a canonical 26-character Crockford ULID using the supplied time.
func NewULID(at time.Time) (string, error) {
	var raw [16]byte
	unixMillis := at.UnixMilli()
	if unixMillis < 0 || uint64(unixMillis) >= 1<<48 {
		return "", errors.New("ULID timestamp exceeds 48 bits")
	}
	millis := uint64(unixMillis)
	raw[0] = byte(millis >> 40)
	raw[1] = byte(millis >> 32)
	raw[2] = byte(millis >> 24)
	raw[3] = byte(millis >> 16)
	raw[4] = byte(millis >> 8)
	raw[5] = byte(millis)
	if _, err := rand.Read(raw[6:]); err != nil {
		return "", err
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var encoded [26]byte
	var buffer uint32
	bits := uint(2)
	position := 0
	for _, value := range raw {
		buffer = buffer<<8 | uint32(value)
		bits += 8
		for bits >= 5 {
			bits -= 5
			encoded[position] = alphabet[(buffer>>bits)&31]
			position++
		}
	}
	if bits > 0 {
		encoded[position] = alphabet[(buffer<<(5-bits))&31]
	}
	return string(encoded[:]), nil
}

// IsULID reports whether value is a canonical uppercase Crockford ULID.
func IsULID(value string) bool {
	if len(value) != 26 || value[0] > '7' {
		return false
	}
	for _, char := range value {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", char) {
			return false
		}
	}
	return true
}

// Verify recomputes the chain without returning any audit entry contents.
func (w *Writer) Verify() Verification {
	if w == nil {
		return Verification{Broken: true, Reason: "writer_nil"}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	verification, _, err := verifyFile(w.path, w.anchorPath)
	if err != nil {
		return Verification{Broken: true, File: filepath.Base(w.path), Reason: "read_error"}
	}
	if verification.Broken {
		w.reportBroken(verification)
	}
	return verification
}

func verifyFile(path, anchorPath string) (Verification, string, error) {
	anchorBytes, anchorErr := os.ReadFile(anchorPath)
	anchor := ""
	anchorBroken := false
	if anchorErr == nil {
		anchor = strings.TrimSpace(string(anchorBytes))
		if !isHash(anchor) {
			anchorBroken = true
			anchor = ""
		}
	} else if !errors.Is(anchorErr, os.ErrNotExist) {
		return Verification{}, "", anchorErr
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if anchorBroken {
			return Verification{Broken: true, File: filepath.Base(path), Reason: "anchor_mismatch", LastHash: ZeroHash}, "", nil
		}
		if anchor != "" {
			return Verification{Verified: true, LastHash: anchor}, anchor, nil
		}
		return Verification{Verified: true, LastHash: ZeroHash}, "", nil
	}
	if err != nil {
		return Verification{}, anchor, err
	}
	defer func() { _ = f.Close() }()
	expected := anchor
	if expected == "" {
		expected = ZeroHash
	}
	result := Verification{Verified: true, File: filepath.Base(path), LastHash: expected}
	if anchorBroken {
		markBroken(&result, 0, "anchor_mismatch")
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	scanner.Split(scanAuditLines)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := append([]byte(nil), scanner.Bytes()...)
		var entry struct {
			Prev string `json:"prev"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			markBroken(&result, lineNumber, "entry_mismatch")
		} else if entry.Prev != expected {
			reason := "entry_mismatch"
			if lineNumber == 1 {
				if anchor != "" {
					reason = "anchor_mismatch"
				} else if entry.Prev != ZeroHash {
					reason = "anchor_missing"
				}
			}
			markBroken(&result, lineNumber, reason)
		}
		expected = hashLine(line)
		result.LastHash = expected
	}
	if err := scanner.Err(); err != nil {
		return Verification{}, anchor, err
	}
	if lineNumber == 0 && anchor == "" {
		if _, statErr := os.Stat(path); statErr == nil && result.LastHash == ZeroHash {
			result.Verified = true
		}
	}
	return result, anchor, nil
}

func scanAuditLines(data []byte, atEOF bool) (int, []byte, error) {
	if index := bytes.IndexByte(data, '\n'); index >= 0 {
		return index + 1, data[:index], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func markBroken(result *Verification, line int, reason string) {
	if result.Broken {
		return
	}
	result.Broken = true
	result.Verified = false
	result.Line = line
	result.Reason = reason
}

func (w *Writer) reportBroken(result Verification) {
	if w.brokenReported {
		return
	}
	w.brokenReported = true
	if w.options.OnChainBroken != nil {
		result.File = filepath.Base(result.File)
		result.LastHash = ""
		w.options.OnChainBroken(result)
	}
}

func hashLine(line []byte) string {
	hash := sha256.Sum256(line)
	return hex.EncodeToString(hash[:])
}

func isHash(value string) bool {
	if len(value) != 64 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Rotate closes the current file, verifies it, writes audit.anchor before any
// retention deletion, then starts a new file chained from that anchor.
func (w *Writer) Rotate(at time.Time, keep string) error {
	return w.RotateWithCompression(at, keep, false)
}

// RotateWithCompression optionally gzip-compresses retained closed files.
func (w *Writer) RotateWithCompression(at time.Time, keep string, compress bool) error {
	if w == nil {
		return errors.New("audit writer is nil")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return errors.New("audit writer is closed")
	}
	if err := w.file.Sync(); err != nil {
		return err
	}
	if err := w.file.Close(); err != nil {
		return err
	}
	w.file = nil
	verification, _, err := verifyFile(w.path, w.anchorPath)
	if err != nil {
		return errors.Join(err, w.reopenCurrent())
	}
	if verification.Broken {
		w.reportBroken(verification)
	}
	lastHash := verification.LastHash
	if lastHash == "" {
		lastHash = w.prev
	}
	if !isHash(lastHash) {
		return errors.Join(errors.New("cannot rotate audit log with an invalid chain hash"), w.reopenCurrent())
	}
	archive, err := nextArchivePath(w.path, at.UTC())
	if err != nil {
		return errors.Join(err, w.reopenCurrent())
	}
	if _, err := os.Stat(w.path); err == nil {
		if err := os.Rename(w.path, archive); err != nil {
			return errors.Join(err, w.reopenCurrent())
		}
	}
	if err := atomicAnchor(w.anchorPath, lastHash); err != nil {
		if _, statErr := os.Stat(archive); statErr == nil {
			_ = os.Rename(archive, w.path)
		}
		return errors.Join(err, w.reopenCurrent())
	}
	w.prev = lastHash
	if err := w.reopenCurrent(); err != nil {
		return err
	}
	if compress && archiveExists(archive) && strings.TrimSpace(keep) != "" && strings.TrimSpace(keep) != "none" {
		if err := compressArchive(archive, w.fileMode); err != nil {
			return err
		}
	}
	return applyRetention(filepath.Dir(w.path), filepath.Base(w.path)+".", keep, at.UTC())
}

func nextArchivePath(path string, at time.Time) (string, error) {
	base := path + "." + at.UTC().Format("2006-01-02")
	for suffix := 0; ; suffix++ {
		candidate := base
		if suffix > 0 {
			candidate += fmt.Sprintf(".%d", suffix)
		}
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
}

func archiveExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func compressArchive(path string, mode os.FileMode) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	target, err := os.OpenFile(path+".gz", os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		_ = source.Close()
		return err
	}
	compressor := gzip.NewWriter(target)
	_, copyErr := io.Copy(compressor, source)
	closeZipErr := compressor.Close()
	closeTargetErr := target.Close()
	closeSourceErr := source.Close()
	if err := errors.Join(copyErr, closeZipErr, closeTargetErr, closeSourceErr); err != nil {
		_ = os.Remove(path + ".gz")
		return err
	}
	if err := os.Remove(path); err != nil {
		_ = os.Remove(path + ".gz")
		return err
	}
	return nil
}

func (w *Writer) reopenCurrent() error {
	file, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, w.fileMode)
	if err != nil {
		w.file = nil
		return err
	}
	if err := file.Chmod(w.fileMode); err != nil {
		_ = file.Close()
		w.file = nil
		return err
	}
	w.file = file
	return nil
}

func atomicAnchor(path, hash string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".audit.anchor.tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.WriteString(tmp, hash+"\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func applyRetention(dir, prefix, keep string, now time.Time) error {
	keep = strings.ToLower(strings.TrimSpace(keep))
	if keep == "forever" {
		return nil
	}
	var cutoff time.Time
	switch {
	case keep == "" || keep == "none":
		cutoff = now.Add(time.Second)
	case strings.HasSuffix(keep, "d"):
		days, err := parsePositiveInt(strings.TrimSuffix(keep, "d"))
		if err != nil {
			return err
		}
		cutoff = now.Add(-time.Duration(days) * 24 * time.Hour)
	case strings.HasSuffix(keep, "w"):
		weeks, err := parsePositiveInt(strings.TrimSuffix(keep, "w"))
		if err != nil {
			return err
		}
		cutoff = now.Add(-time.Duration(weeks*7) * 24 * time.Hour)
	case strings.HasSuffix(keep, "m"):
		months, err := parsePositiveInt(strings.TrimSuffix(keep, "m"))
		if err != nil {
			return err
		}
		cutoff = now.AddDate(0, -months, 0)
	default:
		return fmt.Errorf("unsupported audit retention %q", keep)
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.IsDir() || !strings.HasPrefix(item.Name(), prefix) {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		if keep == "" || keep == "none" || info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, item.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func parsePositiveInt(value string) (int, error) {
	var number int
	if _, err := fmt.Sscanf(value, "%d", &number); err != nil || number <= 0 {
		return 0, fmt.Errorf("invalid audit retention value %q", value)
	}
	return number, nil
}

// Close syncs and closes the current file without changing its chain anchor.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	var closeErr error
	if w.file != nil {
		if err := w.file.Sync(); err != nil {
			closeErr = err
		}
		if err := w.file.Close(); closeErr == nil {
			closeErr = err
		}
		w.file = nil
	}
	activeWriters.Lock()
	if activeWriters.paths[w.path] == w {
		delete(activeWriters.paths, w.path)
	}
	activeWriters.Unlock()
	return closeErr
}
