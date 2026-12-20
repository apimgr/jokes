package pgp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
)

// KeyserverAttempt stores durable publication and retry state for one key and host.
type KeyserverAttempt struct {
	Fingerprint string    `json:"fingerprint"`
	Host        string    `json:"host"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt,omitempty"`
	PublishedAt time.Time `json:"published_at,omitempty"`
	FinalError  string    `json:"final_error,omitempty"`
}

// KeyserverState is persisted as keyservers.state beside the security keys.
type KeyserverState struct {
	Version int                         `json:"version"`
	Entries map[string]KeyserverAttempt `json:"entries"`
}

var (
	keyserverStateLocks   sync.Map
	keyserverPublishLocks sync.Map
)

// LoadKeyserverState reads an owner-only state file or returns an empty state.
func LoadKeyserverState(path string) (KeyserverState, error) {
	state := KeyserverState{Version: 1, Entries: make(map[string]KeyserverAttempt)}
	directoryInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 || directoryInfo.Mode().Perm() != 0o700 {
		return KeyserverState{}, errors.New("keyservers.state directory has unsafe permissions")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() > 1024*1024 {
		return KeyserverState{}, errors.New("keyservers.state is unavailable or has unsafe permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return KeyserverState{}, fmt.Errorf("read keyservers.state: %w", err)
	}
	if err := json.Unmarshal(data, &state); err != nil || state.Version != 1 || state.Entries == nil {
		return KeyserverState{}, errors.New("keyservers.state is invalid")
	}
	for key, entry := range state.Entries {
		if key != stateEntryKey(entry.Fingerprint, entry.Host) || validateKeyserverStateEntry(entry) != nil {
			return KeyserverState{}, errors.New("keyservers.state contains an invalid entry")
		}
	}
	return state, nil
}

// SaveKeyserverState atomically writes state with mode 0600 and a mode-0700 directory.
func SaveKeyserverState(path string, state KeyserverState) error {
	if state.Version != 1 || state.Entries == nil {
		return errors.New("invalid keyserver state")
	}
	for key, entry := range state.Entries {
		if key != stateEntryKey(entry.Fingerprint, entry.Host) || validateKeyserverStateEntry(entry) != nil {
			return errors.New("invalid keyserver state entry")
		}
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	path = filepath.Clean(path)
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create keyserver state directory")
	}
	directoryInfo, err := os.Lstat(directory)
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("keyserver state directory is unsafe")
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return errors.New("secure keyserver state directory")
	}
	directoryInfo, err = os.Lstat(directory)
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 || directoryInfo.Mode().Perm() != 0o700 {
		return errors.New("keyserver state directory is unsafe")
	}
	lockValue, _ := keyserverStateLocks.LoadOrStore(path, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	temporary, err := os.CreateTemp(directory, ".keyservers-*.tmp")
	if err != nil {
		return errors.New("create temporary keyserver state")
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return errors.New("secure temporary keyserver state")
	}
	if _, err := temporary.Write(encoded); err != nil {
		_ = temporary.Close()
		return errors.New("write temporary keyserver state")
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return errors.New("sync temporary keyserver state")
	}
	if err := temporary.Close(); err != nil {
		return errors.New("close temporary keyserver state")
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return errors.New("replace keyserver state")
	}
	directoryFile, err := os.Open(directory)
	if err == nil {
		_ = directoryFile.Sync()
		_ = directoryFile.Close()
	}
	return nil
}

// Publish sends one public key to configured keyservers and persists retries.
func Publish(ctx context.Context, statePath, fingerprint string, publicArmor []byte, hosts []string, now time.Time) ([]KeyserverAttempt, error) {
	lockValue, _ := keyserverPublishLocks.LoadOrStore(filepath.Clean(statePath), &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	if _, err := DecodeFingerprint(fingerprint); err != nil {
		return nil, err
	}
	actualFingerprint, err := Fingerprint(publicArmor)
	if err != nil || actualFingerprint != fingerprint {
		return nil, errors.New("public key fingerprint does not match publication fingerprint")
	}
	state, err := LoadKeyserverState(statePath)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		hostname, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, hostname)
		if err != nil || len(resolved) == 0 {
			return nil, errors.New("keyserver host could not be resolved")
		}
		for _, candidate := range resolved {
			if !isPublicIP(candidate.IP) {
				return nil, errors.New("keyserver host resolved to a non-public address")
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(resolved[0].IP.String(), port))
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return errors.New("keyserver redirects are not allowed")
	}}
	client, err = outbound.Client(client)
	if err != nil {
		return nil, fmt.Errorf("route keyserver publication through configured outbound network: %w", err)
	}
	results := make([]KeyserverAttempt, 0, len(hosts))
	for _, rawHost := range hosts {
		host := strings.ToLower(strings.TrimSpace(rawHost))
		if err := validateKeyserverHostname(host); err != nil {
			return results, fmt.Errorf("invalid keyserver host %q", rawHost)
		}
		key := stateEntryKey(fingerprint, host)
		entry := state.Entries[key]
		if entry.PublishedAt.IsZero() && entry.FinalError == "" && !entry.NextAttempt.IsZero() && entry.NextAttempt.After(now) {
			results = append(results, entry)
			continue
		}
		if !entry.PublishedAt.IsZero() || entry.FinalError != "" {
			results = append(results, entry)
			continue
		}
		if err := validateKeyserverHost(ctx, host); err != nil {
			return results, fmt.Errorf("keyserver host %q is unavailable", rawHost)
		}
		entry.Fingerprint, entry.Host = fingerprint, host
		request, err := keyserverRequest(ctx, host, publicArmor)
		if err != nil {
			entry = recordKeyserverFailure(entry, err.Error(), now, true)
		} else {
			response, requestErr := client.Do(request)
			if requestErr != nil {
				entry = recordKeyserverFailure(entry, "network_error", now, true)
			} else {
				vksOK := true
				if response.StatusCode == http.StatusOK && host == "keys.openpgp.org" {
					vksOK = validVKSResponse(response, fingerprint)
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
				_ = response.Body.Close()
				switch {
				case response.StatusCode == http.StatusOK:
					if !vksOK {
						entry = recordKeyserverFailure(entry, "invalid_vks_response", now, false)
					} else {
						entry.Attempts++
						entry.NextAttempt = time.Time{}
						entry.PublishedAt = now.UTC()
						entry.FinalError = ""
					}
				case response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500:
					entry = recordKeyserverFailure(entry, fmt.Sprintf("http_%d", response.StatusCode), now, true)
				default:
					entry = recordKeyserverFailure(entry, fmt.Sprintf("http_%d", response.StatusCode), now, false)
				}
			}
		}
		state.Entries[key] = entry
		if err := SaveKeyserverState(statePath, state); err != nil {
			return results, err
		}
		results = append(results, entry)
	}
	return results, nil
}

// RetryDue retries only keyserver entries whose durable next_attempt is due.
func RetryDue(ctx context.Context, statePath string, publicKeys map[string][]byte, now time.Time) ([]KeyserverAttempt, error) {
	state, err := LoadKeyserverState(statePath)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var results []KeyserverAttempt
	for _, entry := range state.Entries {
		if entry.PublishedAt.IsZero() && entry.FinalError == "" && !entry.NextAttempt.IsZero() && !entry.NextAttempt.After(now) {
			publicArmor := publicKeys[entry.Fingerprint]
			if len(publicArmor) == 0 {
				continue
			}
			attempts, err := Publish(ctx, statePath, entry.Fingerprint, publicArmor, []string{entry.Host}, now)
			results = append(results, attempts...)
			if err != nil {
				return results, err
			}
		}
	}
	return results, nil
}

func keyserverRequest(ctx context.Context, host string, publicArmor []byte) (*http.Request, error) {
	var body io.Reader
	var endpoint, contentType string
	if host == "keys.openpgp.org" {
		encoded, err := json.Marshal(struct {
			KeyText string `json:"keytext"`
		}{KeyText: string(publicArmor)})
		if err != nil {
			return nil, err
		}
		body, endpoint, contentType = bytes.NewReader(encoded), "https://keys.openpgp.org/vks/v1/upload", "application/json"
	} else {
		body = strings.NewReader("keytext=" + url.QueryEscape(string(publicArmor)))
		endpoint, contentType = "https://"+host+"/pks/add", "application/x-www-form-urlencoded"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Accept", "application/json, text/plain")
	return request, nil
}

func validVKSResponse(response *http.Response, fingerprint string) bool {
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return false
	}
	var result struct {
		KeyFingerprint string `json:"key_fpr"`
		Status         string `json:"status"`
	}
	return json.Unmarshal(body, &result) == nil && strings.EqualFold(result.KeyFingerprint, fingerprint) && strings.TrimSpace(result.Status) != ""
}

func recordKeyserverFailure(entry KeyserverAttempt, reason string, now time.Time, retry bool) KeyserverAttempt {
	entry.Attempts++
	entry.FinalError = ""
	if retry && entry.Attempts < 8 {
		delay := time.Minute << (entry.Attempts - 1)
		if delay > 6*time.Hour {
			delay = 6 * time.Hour
		}
		entry.NextAttempt = now.UTC().Add(delay)
		return entry
	}
	entry.NextAttempt = time.Time{}
	entry.FinalError = reason
	return entry
}

func validateKeyserverHost(ctx context.Context, host string) error {
	if err := validateKeyserverHostname(host); err != nil {
		return err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return errors.New("host could not be resolved")
	}
	for _, address := range addresses {
		if !isPublicIP(address.IP) {
			return errors.New("host resolves to a non-public address")
		}
	}
	return nil
}

func validateKeyserverHostname(host string) error {
	if host == "" || strings.ContainsAny(host, "/:@?#\r\n") || net.ParseIP(host) != nil || len(host) > 253 {
		return errors.New("host must be a DNS name")
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("host is local or internal")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("invalid DNS label")
		}
		for _, character := range label {
			lowercase := character >= 'a' && character <= 'z'
			digit := character >= '0' && character <= '9'
			if !lowercase && !digit && character != '-' {
				return errors.New("invalid DNS label")
			}
		}
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	return !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified() && !ip.IsMulticast()
}

func validateKeyserverStateEntry(entry KeyserverAttempt) error {
	if _, err := DecodeFingerprint(entry.Fingerprint); err != nil || validateKeyserverHostname(entry.Host) != nil || entry.Attempts < 0 || entry.Attempts > 8 {
		return errors.New("invalid keyserver state")
	}
	return nil
}

func stateEntryKey(fingerprint, host string) string {
	return strings.ToUpper(fingerprint) + "@" + strings.ToLower(host)
}
