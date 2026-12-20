package overlay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var torKeyFiles = []string{"hs_ed25519_secret_key", "hs_ed25519_public_key", "hostname"}

type torBandwidthAlerts struct {
	Month string `json:"month"`
	Sent  []int  `json:"sent"`
}

func (m *TorManager) checkBandwidth() {
	cfg := m.configSnapshot()
	limit, err := parseBandwidthLimit(cfg.MaxMonthlyBandwidth)
	if err != nil || limit == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := dialTorControl(ctx, cfg.DataDir)
	if err != nil {
		return
	}
	defer client.Close()
	values, err := client.GetInfo(ctx, "accounting/bytes")
	if err != nil {
		return
	}
	var readBytes, writtenBytes uint64
	found := false
	accounting := strings.Fields(torInfoValue(values, "accounting/bytes"))
	if len(accounting) >= 2 {
		readBytes, err = strconv.ParseUint(strings.Trim(accounting[0], "\""), 10, 64)
		if err != nil {
			return
		}
		writtenBytes, err = strconv.ParseUint(strings.Trim(accounting[1], "\""), 10, 64)
		if err != nil {
			return
		}
		found = true
	}
	if !found {
		return
	}
	usage := readBytes + writtenBytes
	if usage < readBytes {
		usage = ^uint64(0)
	}
	month := time.Now().UTC().Format("2006-01")
	path := filepath.Join(cfg.DataDir, "bandwidth-alerts.json")
	m.bandwidthMu.Lock()
	defer m.bandwidthMu.Unlock()
	var alerts torBandwidthAlerts
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &alerts)
	}
	if alerts.Month != month {
		alerts = torBandwidthAlerts{Month: month}
	}
	percent, due := bandwidthThresholds(usage, limit, alerts.Sent)
	for _, threshold := range due {
		log.Printf("WARN tor.bandwidth_threshold threshold=%d percent=%.1f usage_bytes=%d limit_bytes=%d", threshold, percent, usage, limit)
		alerts.Sent = append(alerts.Sent, threshold)
	}
	data, err := json.Marshal(alerts)
	if err != nil {
		return
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return
	}
	if err := os.Chmod(temporary, 0o600); err != nil {
		_ = os.Remove(temporary)
		return
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
	}
}

func bandwidthThresholds(usage, limit uint64, sent []int) (float64, []int) {
	if limit == 0 {
		return 0, nil
	}
	percent := float64(usage) * 100 / float64(limit)
	var due []int
	for _, threshold := range []int{80, 90, 95} {
		if percent >= float64(threshold) && !containsInt(sent, threshold) {
			due = append(due, threshold)
		}
	}
	return percent, due
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func parseBandwidthLimit(value string) (uint64, error) {
	fields := strings.Fields(strings.TrimSpace(strings.ToUpper(value)))
	if len(fields) == 0 || (len(fields) == 1 && fields[0] == "UNLIMITED") {
		return 0, nil
	}
	amount, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || amount <= 0 {
		return 0, fmt.Errorf("invalid monthly bandwidth limit")
	}
	unit := "B"
	if len(fields) > 1 {
		unit = strings.TrimSuffix(fields[1], "S")
	}
	multiplier := map[string]float64{"B": 1, "KB": 1_000, "MB": 1_000_000, "GB": 1_000_000_000, "TB": 1_000_000_000_000}[unit]
	if multiplier == 0 || amount*multiplier > float64(^uint64(0)) {
		return 0, fmt.Errorf("invalid monthly bandwidth limit")
	}
	return uint64(amount * multiplier), nil
}

// TorMaintenanceStatus contains the local-only control status fields.
type TorMaintenanceStatus struct {
	Running            bool         `json:"running"`
	PID                int          `json:"pid,omitempty"`
	Version            string       `json:"version"`
	OnionAddress       string       `json:"onion_address,omitempty"`
	BootstrapPercent   int          `json:"bootstrap_percent"`
	CircuitEstablished bool         `json:"circuit_established"`
	Vanity             VanityStatus `json:"vanity"`
}

// MaintenanceStatus returns the Tor process and vanity-search state.
func (m *TorManager) MaintenanceStatus() TorMaintenanceStatus {
	if m == nil {
		return TorMaintenanceStatus{Version: "", Vanity: VanityStatus{State: "idle"}}
	}
	m.mu.RLock()
	state, pid, address, binary, percent, cfg := m.state, m.pid, m.address, m.binary, m.bootstrapPercent, m.config
	m.mu.RUnlock()
	version := "unknown"
	if output, err := exec.Command(binary, "--version").Output(); err == nil {
		version = strings.TrimSpace(strings.TrimPrefix(strings.SplitN(string(output), "\n", 2)[0], "Tor version "))
	}
	circuitEstablished := false
	if state == "healthy" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if client, err := dialTorControl(ctx, cfg.DataDir); err == nil {
			if values, err := client.GetInfo(ctx, "status/circuit-established"); err == nil {
				circuitEstablished = torInfoValue(values, "status/circuit-established") == "1"
			}
			client.Close()
		}
		cancel()
	}
	running := state == "starting" || state == "healthy"
	if !running {
		pid = 0
	}
	return TorMaintenanceStatus{Running: running, PID: pid, Version: version, OnionAddress: address, BootstrapPercent: percent, CircuitEstablished: circuitEstablished, Vanity: m.VanitySearchStatus()}
}

// Validate checks the generated torrc with the same Tor binary used by manager.
func (m *TorManager) Validate() ([]map[string]string, error) {
	if m == nil {
		return []map[string]string{{"field": "server.tor", "message": "Tor provider is unavailable"}}, nil
	}
	m.mu.RLock()
	binary, cfgDir := m.binary, m.config.ConfigDir
	m.mu.RUnlock()
	if binary == "" {
		return []map[string]string{{"field": "server.tor", "message": "Tor provider is unavailable"}}, nil
	}
	return ValidateTorConfiguration(binary, filepath.Join(cfgDir, "torrc"))
}

// ValidateTorConfiguration checks a generated torrc without starting Tor.
func ValidateTorConfiguration(binary, configPath string) ([]map[string]string, error) {
	if binary == "" {
		var err error
		binary, err = resolveTorBinary("")
		if err != nil {
			return []map[string]string{{"field": "server.tor.binary", "message": "Tor binary is unavailable"}}, nil
		}
	}
	command := exec.Command(binary, "--verify-config", "-f", configPath)
	output, err := command.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = "Tor rejected the generated configuration"
		}
		return []map[string]string{{"field": "torrc", "message": message}}, nil
	}
	return []map[string]string{}, nil
}

// Restart shuts down the owned process and waits for the supervisor to restore
// a healthy hidden service.
func (m *TorManager) Restart() (string, error) {
	if m == nil || m.State() == "no_provider" || m.State() == "stopped" {
		return "", fmt.Errorf("tor is not running")
	}
	return m.restartWithKeys(nil)
}

// Regenerate removes the current hidden-service keys and waits for Tor to
// publish a new v3 address.
func (m *TorManager) Regenerate() (string, string, error) {
	if m == nil || m.State() == "no_provider" || m.State() == "stopped" {
		return "", "", fmt.Errorf("tor is not running")
	}
	previous := m.Address()
	backup := filepath.Join(m.configSnapshot().DataDir, "site-before-regenerate-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	newAddress, err := m.restartWithKeys(func(site string) error {
		if err := os.Rename(site, backup); err != nil {
			return err
		}
		if err := privateDirectory(site); err != nil {
			_ = os.Rename(backup, site)
			return err
		}
		return nil
	})
	if err == nil && newAddress == previous {
		log.Printf("ERROR tor.address_regeneration_failed reason=address_unchanged")
		return "", previous, fmt.Errorf("tor restarted without changing the hidden-service address")
	}
	if err == nil {
		_ = os.RemoveAll(backup)
	}
	return newAddress, previous, err
}

// ApplyVanityCandidate validates and installs a stored candidate, then checks
// that the restarted Tor process publishes the requested address.
func (m *TorManager) ApplyVanityCandidate(address string) (string, error) {
	if m == nil || m.State() == "no_provider" || m.State() == "stopped" {
		return "", fmt.Errorf("tor is not running")
	}
	candidate, err := m.resolveCandidate(address)
	if err != nil {
		return "", err
	}
	if _, err := validateTorKeyDirectory(candidate); err != nil {
		return "", err
	}
	var previousSite string
	installed, err := m.restartWithKeys(func(site string) error {
		var swapErr error
		previousSite, swapErr = replaceTorKeyDirectory(site, candidate)
		return swapErr
	})
	if err != nil {
		return "", err
	}
	if installed != filepath.Base(candidate)+".onion" {
		log.Printf("ERROR tor.vanity_apply_failed expected=%q actual=%q", filepath.Base(candidate)+".onion", installed)
		return "", fmt.Errorf("tor published %s after applying candidate %s", installed, filepath.Base(candidate))
	}
	if err := os.RemoveAll(previousSite); err != nil {
		return "", fmt.Errorf("remove previous Tor identity: %w", err)
	}
	if err := os.RemoveAll(candidate); err != nil {
		return "", fmt.Errorf("remove applied candidate: %w", err)
	}
	return installed, nil
}

func (m *TorManager) resolveCandidate(requested string) (string, error) {
	candidates := listVanityCandidates(m.configSnapshot().DataDir)
	if requested == "" {
		if len(candidates) == 1 {
			requested = candidates[0]
		} else if len(candidates) == 0 {
			return "", fmt.Errorf("no matching vanity candidate")
		} else {
			return "", fmt.Errorf("ambiguous vanity candidate prefix: %s", strings.Join(candidates, ", "))
		}
	}
	requested = strings.TrimSuffix(requested, ".onion")
	var matches []string
	for _, candidate := range candidates {
		if strings.HasPrefix(strings.TrimSuffix(candidate, ".onion"), requested) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no matching vanity candidate")
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous vanity candidate prefix: %s", strings.Join(matches, ", "))
	}
	return filepath.Join(m.configSnapshot().DataDir, "vanity", strings.TrimSuffix(matches[0], ".onion")), nil
}

// ImportVanityKeys validates an external Tor key directory and routes it
// through the same candidate apply flow as generated keys.
func (m *TorManager) ImportVanityKeys(path string) (string, error) {
	if m == nil || m.State() == "no_provider" || m.State() == "stopped" {
		return "", fmt.Errorf("tor is not running")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("key directory path must be absolute")
	}
	address, err := validateTorKeyDirectory(path)
	if err != nil {
		return "", err
	}
	root := filepath.Join(m.configSnapshot().DataDir, "vanity")
	if err := privateDirectory(root); err != nil {
		return "", err
	}
	candidate := filepath.Join(root, strings.TrimSuffix(address, ".onion"))
	if _, err := os.Stat(candidate); err == nil {
		return "", fmt.Errorf("candidate %s already exists", address)
	}
	temporary, err := os.MkdirTemp(root, ".import-")
	if err != nil {
		return "", err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(temporary); cleanupErr != nil {
			log.Printf("WARN cleanup temporary Tor key import: %v", cleanupErr)
		}
	}()
	if err := copyTorKeyFiles(path, temporary); err != nil {
		return "", err
	}
	if err := os.Rename(temporary, candidate); err != nil {
		return "", err
	}
	return m.ApplyVanityCandidate(address)
}

func (m *TorManager) restartWithKeys(change func(string) error) (string, error) {
	if m == nil {
		return "", fmt.Errorf("tor is not running")
	}
	m.maintenanceMu.Lock()
	locked := true
	defer func() {
		if locked {
			m.maintenanceMu.Unlock()
		}
	}()
	m.mu.RLock()
	state, pid := m.state, m.pid
	m.mu.RUnlock()
	if state == "unavailable" && pid == 0 {
		if change != nil {
			if err := change(filepath.Join(m.config.DataDir, "site")); err != nil {
				return "", fmt.Errorf("update Tor hidden-service keys: %w", err)
			}
		}
		select {
		case m.restartRequests <- struct{}{}:
		default:
		}
		m.maintenanceMu.Unlock()
		locked = false
		return m.waitHealthyAddress(180 * time.Second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	client, err := dialTorControl(ctx, m.config.DataDir)
	if err != nil {
		cancel()
		return "", fmt.Errorf("request Tor shutdown: %w", err)
	}
	err = client.Signal(ctx, "SHUTDOWN")
	client.Close()
	cancel()
	if err != nil {
		return "", fmt.Errorf("request Tor shutdown: %w", err)
	}
	if !m.waitState("unavailable", 15*time.Second) {
		return "", fmt.Errorf("tor did not stop for maintenance")
	}
	if change != nil {
		if err := change(filepath.Join(m.config.DataDir, "site")); err != nil {
			return "", fmt.Errorf("update Tor hidden-service keys: %w", err)
		}
	}
	// Releasing the lock lets the supervisor launch its replacement process.
	m.maintenanceMu.Unlock()
	locked = false
	address, err := m.waitHealthyAddress(180 * time.Second)
	if err != nil {
		return "", err
	}
	return address, nil
}

func (m *TorManager) waitState(want string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if m.State() == want {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func (m *TorManager) waitHealthyAddress(timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if m.State() == "healthy" && m.Address() != "" {
			return m.Address(), nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", fmt.Errorf("tor did not become healthy after maintenance")
}

func validateTorKeyDirectory(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("tor key directory is unavailable")
	}
	contents := make(map[string][]byte, len(torKeyFiles))
	for _, name := range torKeyFiles {
		file := filepath.Join(path, name)
		fileInfo, err := os.Lstat(file)
		if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("tor key directory is missing a regular %s file", name)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read Tor key file %s", name)
		}
		contents[name] = data
	}
	secret, err := decodeTorKeyFile(contents[torKeyFiles[0]], onionSecretHeader, 64)
	if err != nil || len(secret) != 64 {
		return "", fmt.Errorf("malformed Tor secret key file")
	}
	public, err := decodeTorKeyFile(contents[torKeyFiles[1]], onionPublicHeader, 32)
	if err != nil || len(public) != 32 {
		return "", fmt.Errorf("malformed Tor public key file")
	}
	address, err := VanityAddressFromHostname(string(contents["hostname"]))
	if err != nil {
		return "", err
	}
	computed, _ := ValidateVanityAddress(public)
	if computed != address {
		return "", fmt.Errorf("tor public key does not match hostname")
	}
	return address, nil
}

func decodeTorKeyFile(data []byte, header string, size int) ([]byte, error) {
	text := string(data)
	if !strings.HasPrefix(text, header) {
		return nil, fmt.Errorf("invalid Tor key header")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(text, header)))
	if err != nil || len(decoded) != size {
		return nil, fmt.Errorf("invalid Tor key data")
	}
	return decoded, nil
}

func copyTorKeyFiles(source, destination string) error {
	if err := privateDirectory(destination); err != nil {
		return err
	}
	for _, name := range torKeyFiles {
		data, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			return err
		}
		path := filepath.Join(destination, name)
		temporary := path + ".new"
		if err := os.WriteFile(temporary, data, 0o600); err != nil {
			return err
		}
		if err := os.Chmod(temporary, 0o600); err != nil {
			return err
		}
		if err := os.Rename(temporary, path); err != nil {
			return err
		}
	}
	return nil
}

func replaceTorKeyDirectory(site, source string) (string, error) {
	return replaceTorKeyDirectoryWithRename(site, source, os.Rename)
}

func replaceTorKeyDirectoryWithRename(site, source string, rename func(string, string) error) (string, error) {
	parent := filepath.Dir(site)
	stage, err := os.MkdirTemp(parent, ".tor-site-stage-")
	if err != nil {
		return "", err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
			log.Printf("WARN cleanup staged Tor key directory: %v", cleanupErr)
		}
	}()
	if err := os.Chmod(stage, 0o700); err != nil {
		return "", err
	}
	if err := copyTorKeyFiles(source, stage); err != nil {
		return "", err
	}
	backup := filepath.Join(parent, ".tor-site-old-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err := rename(site, backup); err != nil {
		return "", err
	}
	if err := rename(stage, site); err != nil {
		_ = rename(backup, site)
		return "", err
	}
	return backup, nil
}
