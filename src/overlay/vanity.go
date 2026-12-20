package overlay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	onionSecretHeader = "== ed25519v1-secret: type0 ==\n"
	onionPublicHeader = "== ed25519v1-public: type0 ==\n"
)

// VanityStatus is the public, secret-free state of the Tor vanity search.
type VanityStatus struct {
	State          string   `json:"state"`
	Prefix         string   `json:"prefix,omitempty"`
	Workers        int      `json:"workers,omitempty"`
	Attempts       uint64   `json:"attempts,omitempty"`
	Rate           float64  `json:"rate,omitempty"`
	ElapsedSeconds float64  `json:"elapsed_seconds,omitempty"`
	Candidates     []string `json:"candidates"`
}

// VanitySearch runs at most one in-process address search and persists found
// keys outside the live hidden-service directory.
type VanitySearch struct {
	mu         sync.Mutex
	dataDir    string
	cancel     context.CancelFunc
	done       chan struct{}
	prefix     string
	workers    int
	started    time.Time
	attempts   atomic.Uint64
	running    bool
	candidates []string
}

// Start begins a bounded-worker vanity search. Prefixes are restricted to the
// v3 onion base32 alphabet and at most six characters.
func (s *VanitySearch) Start(dataDir, prefix string, workers int) error {
	prefix = strings.TrimSuffix(prefix, ".onion")
	if len(prefix) < 1 || len(prefix) > 6 || strings.Trim(prefix, "abcdefghijklmnopqrstuvwxyz234567") != "" {
		return fmt.Errorf("prefix must contain 1–6 lowercase base32 characters")
	}
	if workers == 0 {
		workers = max(1, runtime.NumCPU()-1)
	}
	if workers < 1 || workers > runtime.NumCPU() {
		return fmt.Errorf("workers must be between 1 and %d", runtime.NumCPU())
	}
	if dataDir == "" {
		return fmt.Errorf("tor data directory is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return fmt.Errorf("vanity search already running for prefix %q", s.prefix)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.dataDir, s.prefix, s.workers = dataDir, prefix, workers
	s.started, s.running, s.cancel, s.done = time.Now(), true, cancel, make(chan struct{})
	s.attempts.Store(0)
	go s.run(ctx)
	return nil
}

// Stop cancels an active search and reports whether one was running.
func (s *VanitySearch) Stop() bool {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return false
	}
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	cancel()
	<-done
	return true
}

// Status returns current progress and candidate addresses without key material.
func (s *VanitySearch) Status() VanityStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := VanityStatus{State: "idle", Candidates: append([]string(nil), s.candidates...)}
	if s.dataDir != "" {
		result.Candidates = listVanityCandidates(s.dataDir)
	}
	if len(result.Candidates) > 0 {
		result.State = "found"
	}
	if !s.started.IsZero() {
		result.Prefix, result.Workers = s.prefix, s.workers
		result.Attempts = s.attempts.Load()
		result.ElapsedSeconds = time.Since(s.started).Seconds()
		if result.ElapsedSeconds > 0 {
			result.Rate = float64(result.Attempts) / result.ElapsedSeconds
		}
	}
	if s.running {
		result.State = "running"
	}
	return result
}

func (s *VanitySearch) run(ctx context.Context) {
	defer func() {
		s.mu.Lock()
		s.running, s.cancel = false, nil
		close(s.done)
		s.mu.Unlock()
	}()
	var wg sync.WaitGroup
	for i := 0; i < s.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				seed := make([]byte, ed25519.SeedSize)
				if _, err := rand.Read(seed); err != nil {
					return
				}
				privateKey := ed25519.NewKeyFromSeed(seed)
				address := onionAddress(privateKey.Public().(ed25519.PublicKey))
				s.attempts.Add(1)
				if !strings.HasPrefix(address, s.prefix) {
					continue
				}
				if err := saveVanityCandidate(s.dataDir, address, seed, privateKey.Public().(ed25519.PublicKey)); err != nil {
					continue
				}
				s.mu.Lock()
				s.candidates = appendUnique(s.candidates, address)
				s.mu.Unlock()
				return
			}
		}()
	}
	wg.Wait()
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func onionAddress(publicKey ed25519.PublicKey) string {
	versioned := append(append([]byte(nil), publicKey...), 3)
	hash := sumOnionChecksum(append([]byte(".onion checksum"), versioned...))
	addressBytes := append(versioned[:ed25519.PublicKeySize], hash[:2]...)
	addressBytes = append(addressBytes, 3)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(addressBytes)) + ".onion"
}

func sumOnionChecksum(data []byte) [32]byte {
	return sha3.Sum256(data)
}

func saveVanityCandidate(dataDir, address string, seed []byte, publicKey ed25519.PublicKey) error {
	root := filepath.Join(dataDir, "vanity")
	if err := privateDirectory(root); err != nil {
		return err
	}
	destination := filepath.Join(root, strings.TrimSuffix(address, ".onion"))
	if _, err := os.Stat(destination); err == nil {
		return nil
	}
	temporary, err := os.MkdirTemp(root, ".candidate-")
	if err != nil {
		return err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(temporary); cleanupErr != nil {
			log.Printf("WARN cleanup temporary Tor vanity candidate: %v", cleanupErr)
		}
	}()
	if err := os.Chmod(temporary, 0o700); err != nil {
		return err
	}
	expanded := sha512.Sum512(seed)
	expanded[0] &= 248
	expanded[31] &= 63
	expanded[31] |= 64
	secret := []byte(onionSecretHeader + base64.StdEncoding.EncodeToString(expanded[:]) + "\n")
	public := []byte(onionPublicHeader + base64.StdEncoding.EncodeToString(publicKey) + "\n")
	files := map[string][]byte{
		"hs_ed25519_secret_key": secret,
		"hs_ed25519_public_key": public,
		"hostname":              []byte(address + "\n"),
	}
	for name, content := range files {
		path := filepath.Join(temporary, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			return err
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
	}
	if err := os.Rename(temporary, destination); err != nil {
		return err
	}
	return nil
}

func listVanityCandidates(dataDir string) []string {
	entries, err := os.ReadDir(filepath.Join(dataDir, "vanity"))
	if err != nil {
		return nil
	}
	var addresses []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		address, err := VanityAddressFromHostname(entry.Name() + ".onion")
		if err == nil {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

// ValidateVanityAddress computes the address for a valid Ed25519 public key.
func ValidateVanityAddress(publicKey []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return "", fmt.Errorf("invalid Ed25519 public key")
	}
	return onionAddress(ed25519.PublicKey(publicKey)), nil
}

// VanityAddressFromHostname validates and normalizes a v3 onion hostname.
func VanityAddressFromHostname(hostname string) (string, error) {
	hostname = strings.TrimSpace(strings.TrimSuffix(hostname, "."))
	if !validOnionAddress(hostname) {
		return "", fmt.Errorf("invalid v3 onion hostname")
	}
	decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSuffix(hostname, ".onion")))
	if err != nil || len(decoded) != ed25519.PublicKeySize+3 || decoded[len(decoded)-1] != 3 {
		return "", fmt.Errorf("invalid v3 onion hostname")
	}
	checksumInput := append([]byte(".onion checksum"), decoded[:ed25519.PublicKeySize]...)
	checksumInput = append(checksumInput, decoded[len(decoded)-1])
	checksum := sumOnionChecksum(checksumInput)
	if decoded[ed25519.PublicKeySize] != checksum[0] || decoded[ed25519.PublicKeySize+1] != checksum[1] {
		return "", fmt.Errorf("invalid v3 onion hostname checksum")
	}
	return strings.ToLower(hostname), nil
}
