package geoip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/oschwald/maxminddb-golang"
)

const releaseBase = "https://github.com/sapics/ip-location-db/releases/download"
const maxGeoIPDatabaseSize = 512 << 20

var databaseFiles = []string{
	"origin-asn.mmdb",
	"user-country.mmdb",
	"dbip-city-ipv4.mmdb",
	"dbip-city-ipv6.mmdb",
}

var databaseTypes = map[string]string{
	"origin-asn.mmdb":     "ASN (compat=GeoLite2-ASN)",
	"user-country.mmdb":   "Country (compat=GeoLite2-Country)",
	"dbip-city-ipv4.mmdb": "city ipv4",
	"dbip-city-ipv6.mmdb": "city ipv6",
}

var databaseIDs = map[string]string{
	"origin-asn.mmdb":     "asn",
	"user-country.mmdb":   "country",
	"dbip-city-ipv4.mmdb": "city_ipv4",
	"dbip-city-ipv6.mmdb": "city_ipv6",
}

// Record is the subset of location and ASN data used by the application.
type Record struct {
	CountryCode  string
	ASN          uint    `maxminddb:"autonomous_system_number"`
	Organization string  `maxminddb:"autonomous_system_organization"`
	City         string  `maxminddb:"city"`
	State1       string  `maxminddb:"state1"`
	State2       string  `maxminddb:"state2"`
	Postcode     string  `maxminddb:"postcode"`
	Latitude     float64 `maxminddb:"latitude"`
	Longitude    float64 `maxminddb:"longitude"`
	Timezone     string  `maxminddb:"timezone"`
}

type databaseReader interface {
	Lookup(net.IP, any) error
	Close() error
}

// Manager downloads, verifies, opens, and queries the required GeoIP databases.
type Manager struct {
	mu      sync.RWMutex
	dir     string
	client  *http.Client
	readers map[string]databaseReader
}

type DatabaseInfo struct {
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"size_bytes,omitempty"`
	ModifiedAt time.Time `json:"modified_at,omitempty"`
	Available  bool      `json:"available"`
}

// New creates a manager that stores database files in dir.
func New(dir string) *Manager {
	return &Manager{dir: dir, client: &http.Client{}, readers: make(map[string]databaseReader)}
}

// OpenExisting loads any already-installed database files without making startup depend on network access.
func (m *Manager) OpenExisting() error {
	opened := make(map[string]databaseReader, len(databaseFiles))
	var errs []error
	for _, name := range databaseFiles {
		reader, err := maxminddb.Open(filepath.Join(m.dir, name))
		if err != nil {
			errs = append(errs, fmt.Errorf("open GeoIP database %s: %w", name, err))
			continue
		}
		if err := validateDatabase(reader, name, time.Now()); err != nil {
			_ = reader.Close()
			errs = append(errs, fmt.Errorf("validate GeoIP database %s: %w", name, err))
			continue
		}
		opened[name] = reader
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, reader := range m.readers {
		_ = reader.Close()
		delete(m.readers, name)
	}
	for name, reader := range opened {
		m.readers[name] = reader
	}
	return errors.Join(errs...)
}

// Available reports whether all required database files are open.
func (m *Manager) Available() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, name := range databaseFiles {
		if m.readers[name] == nil {
			return false
		}
	}
	return true
}

// HasDatabase reports whether the named database is open for use.
func (m *Manager) HasDatabase(name string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.readers[name] != nil
}

func (m *Manager) GetDatabaseInfo() []DatabaseInfo {
	info := make([]DatabaseInfo, 0, len(databaseFiles))
	if m == nil {
		return info
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, name := range databaseFiles {
		entry := DatabaseInfo{Name: name, Available: m.readers[name] != nil}
		if stat, err := os.Stat(filepath.Join(m.dir, name)); err == nil && stat.Mode().IsRegular() {
			entry.SizeBytes = stat.Size()
			entry.ModifiedAt = stat.ModTime().UTC()
		}
		info = append(info, entry)
	}
	return info
}

// HealthChecks returns public-safe statuses for the country, ASN, and city databases.
func (m *Manager) HealthChecks(enabled bool, now time.Time) map[string]string {
	if !enabled {
		return nil
	}
	m.mu.RLock()
	countryAvailable := m.readers["user-country.mmdb"] != nil
	asnAvailable := m.readers["origin-asn.mmdb"] != nil
	cityIPv4Available := m.readers["dbip-city-ipv4.mmdb"] != nil
	cityIPv6Available := m.readers["dbip-city-ipv6.mmdb"] != nil
	m.mu.RUnlock()
	status := func(name string, available bool) string {
		if !available || m.Stale(name, now) {
			return "degraded"
		}
		return "ok"
	}
	return map[string]string{
		"geoip_country":   status("user-country.mmdb", countryAvailable),
		"geoip_asn":       status("origin-asn.mmdb", asnAvailable),
		"geoip_city_ipv4": status("dbip-city-ipv4.mmdb", cityIPv4Available),
		"geoip_city_ipv6": status("dbip-city-ipv6.mmdb", cityIPv6Available),
	}
}

// Update downloads every required database and replaces live files only after MMDB validation.
func (m *Manager) Update(ctx context.Context) error {
	if err := os.MkdirAll(m.dir, 0o750); err != nil {
		return fmt.Errorf("create GeoIP directory: %w", err)
	}
	var updateErrors []error
	for _, name := range databaseFiles {
		staged, err := m.download(ctx, name)
		if err != nil {
			updateErrors = append(updateErrors, err)
			continue
		}
		reader, err := maxminddb.Open(staged)
		if err != nil {
			_ = os.Remove(staged)
			updateErrors = append(updateErrors, fmt.Errorf("validate GeoIP database %s: %w", name, err))
			continue
		}
		if err := validateDatabase(reader, name, time.Now()); err != nil {
			_ = reader.Close()
			_ = os.Remove(staged)
			updateErrors = append(updateErrors, fmt.Errorf("validate GeoIP database %s: %w", name, err))
			continue
		}
		if err := reader.Close(); err != nil {
			_ = os.Remove(staged)
			updateErrors = append(updateErrors, fmt.Errorf("close staged GeoIP database %s: %w", name, err))
			continue
		}
		target := filepath.Join(m.dir, name)
		m.mu.Lock()
		oldReader := m.readers[name]
		if oldReader != nil {
			if err := oldReader.Close(); err != nil {
				m.mu.Unlock()
				_ = os.Remove(staged)
				updateErrors = append(updateErrors, fmt.Errorf("close current GeoIP database %s: %w", name, err))
				continue
			}
			delete(m.readers, name)
		}
		if err := replaceGeoIPDatabase(staged, target); err != nil {
			if oldReader != nil {
				if restored, openErr := maxminddb.Open(target); openErr == nil {
					m.readers[name] = restored
				}
			}
			m.mu.Unlock()
			_ = os.Remove(staged)
			updateErrors = append(updateErrors, fmt.Errorf("install GeoIP database %s: %w", name, err))
			continue
		}
		installedReader, err := maxminddb.Open(target)
		if err != nil {
			m.mu.Unlock()
			updateErrors = append(updateErrors, fmt.Errorf("open installed GeoIP database %s: %w", name, err))
			continue
		}
		m.readers[name] = installedReader
		m.mu.Unlock()
		marker := filepath.Join(m.dir, databaseIDs[name]+".last_updated")
		if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o640); err != nil {
			updateErrors = append(updateErrors, fmt.Errorf("record GeoIP update time for %s: %w", name, err))
		}
	}
	return errors.Join(updateErrors...)
}

func (m *Manager) download(ctx context.Context, name string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseBase+"/latest/"+name, nil)
	if err != nil {
		return "", err
	}
	client, err := outbound.Client(m.client)
	if err != nil {
		return "", fmt.Errorf("route GeoIP download through configured outbound network: %w", err)
	}
	response, err := commonhttputil.DoTransfer(ctx, client, request)
	if err != nil {
		return "", fmt.Errorf("download GeoIP database %s: %w", name, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GeoIP database request for %s returned HTTP %d", name, response.StatusCode)
	}
	if response.ContentLength > maxGeoIPDatabaseSize {
		return "", fmt.Errorf("GeoIP database %s exceeds size limit", name)
	}
	tmp, err := os.CreateTemp(m.dir, "."+name+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create staged GeoIP database: %w", err)
	}
	path := tmp.Name()
	removeOnError := true
	defer func() {
		_ = tmp.Close()
		if removeOnError {
			_ = os.Remove(path)
		}
	}()
	written, err := io.Copy(tmp, io.LimitReader(response.Body, maxGeoIPDatabaseSize+1))
	if err != nil {
		return "", fmt.Errorf("write GeoIP database %s: %w", name, err)
	}
	if written > maxGeoIPDatabaseSize {
		return "", fmt.Errorf("GeoIP database %s exceeds size limit", name)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync GeoIP database %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close GeoIP database %s: %w", name, err)
	}
	removeOnError = false
	return path, nil
}

func validateDatabase(reader *maxminddb.Reader, name string, now time.Time) error {
	if err := validateMetadata(reader.Metadata, name, now); err != nil {
		return err
	}
	expectedIPVersion := uint(4)
	if strings.HasSuffix(name, "ipv6.mmdb") || name == "user-country.mmdb" {
		expectedIPVersion = 6
	}
	address := net.ParseIP("8.8.8.8")
	if expectedIPVersion == 6 {
		address = net.ParseIP("2001:4860:4860::8888")
	}
	var result any
	if err := reader.Lookup(address, &result); err != nil {
		return fmt.Errorf("known-address lookup failed: %w", err)
	}
	return nil
}

func validateMetadata(metadata maxminddb.Metadata, name string, now time.Time) error {
	expectedType, ok := databaseTypes[name]
	if !ok || metadata.DatabaseType != expectedType {
		return fmt.Errorf("unexpected database type %q", metadata.DatabaseType)
	}
	if metadata.BuildEpoch < 946684800 || metadata.BuildEpoch > uint(now.Add(24*time.Hour).Unix()) {
		return errors.New("database build epoch is outside the accepted range")
	}
	if metadata.NodeCount == 0 || metadata.NodeCount > 1_000_000_000 {
		return errors.New("database node count is outside the accepted range")
	}
	if metadata.RecordSize != 24 && metadata.RecordSize != 28 && metadata.RecordSize != 32 {
		return errors.New("database record size is unsupported")
	}
	expectedIPVersion := uint(4)
	if strings.HasSuffix(name, "ipv6.mmdb") || name == "user-country.mmdb" {
		expectedIPVersion = 6
	}
	if metadata.IPVersion != expectedIPVersion {
		return fmt.Errorf("unexpected IP version %d", metadata.IPVersion)
	}
	return nil
}

// Lookup returns country, ASN, and city data. Missing or corrupt databases fail open with an error.
func (m *Manager) Lookup(ip net.IP) (Record, error) {
	if ip == nil {
		return Record{}, errors.New("invalid IP address")
	}
	if address := ip.To16(); address == nil {
		return Record{}, errors.New("invalid IP address")
	}
	if IsPrivateIP(ip) {
		return Record{}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var record Record
	query := ip.To16()
	if ip.To4() != nil {
		query = ip.To4()
	}
	lookup := func(name string, destination any) error {
		reader := m.readers[name]
		if reader == nil {
			return fmt.Errorf("GeoIP database %s is unavailable", name)
		}
		return reader.Lookup(query, destination)
	}
	var country struct {
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
	}
	if err := lookup("user-country.mmdb", &country); err != nil {
		return Record{}, err
	}
	record.CountryCode = strings.ToUpper(country.Country.ISOCode)
	var asn struct {
		Number uint   `maxminddb:"autonomous_system_number"`
		Org    string `maxminddb:"autonomous_system_organization"`
	}
	if err := lookup("origin-asn.mmdb", &asn); err == nil {
		record.ASN, record.Organization = asn.Number, asn.Org
	}
	cityDatabase := "dbip-city-ipv6.mmdb"
	if ip.To4() != nil {
		cityDatabase = "dbip-city-ipv4.mmdb"
	}
	var city struct {
		City      string  `maxminddb:"city"`
		State1    string  `maxminddb:"state1"`
		State2    string  `maxminddb:"state2"`
		Postcode  string  `maxminddb:"postcode"`
		Latitude  float64 `maxminddb:"latitude"`
		Longitude float64 `maxminddb:"longitude"`
		Timezone  string  `maxminddb:"timezone"`
	}
	if err := lookup(cityDatabase, &city); err == nil {
		record.City, record.State1, record.State2 = city.City, city.State1, city.State2
		record.Postcode, record.Latitude, record.Longitude, record.Timezone = city.Postcode, city.Latitude, city.Longitude, city.Timezone
	}
	return record, nil
}

// IsPrivateIP identifies addresses that must bypass GeoIP lookup and country blocking.
func IsPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	address, err := netip.ParseAddr(ip.String())
	if err != nil {
		return true
	}
	address = address.Unmap()
	return address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsUnspecified()
}

// IsIPInRanges checks an IP address against configured IP or CIDR values.
func IsIPInRanges(ip net.IP, ranges []string) bool {
	if ip == nil {
		return false
	}
	address, err := netip.ParseAddr(ip.String())
	if err != nil {
		return false
	}
	address = address.Unmap()
	for _, value := range ranges {
		value = strings.TrimSpace(value)
		prefix, err := netip.ParsePrefix(value)
		if err == nil && prefix.Masked().Contains(address) {
			return true
		}
		if entry, parseErr := netip.ParseAddr(value); parseErr == nil && entry.Unmap() == address {
			return true
		}
	}
	return false
}

// ShouldBlock applies the configured deny list or allow list, with allow-list precedence.
func ShouldBlock(countryCode string, denyCountries, allowCountries []string) bool {
	code := strings.ToUpper(strings.TrimSpace(countryCode))
	if code == "" {
		return false
	}
	if len(allowCountries) > 0 {
		for _, allowed := range allowCountries {
			if code == strings.ToUpper(strings.TrimSpace(allowed)) {
				return false
			}
		}
		return true
	}
	for _, denied := range denyCountries {
		if code == strings.ToUpper(strings.TrimSpace(denied)) {
			return true
		}
	}
	return false
}

// Stale reports whether one database's last successful update is older than 21 days.
func (m *Manager) Stale(database string, now time.Time) bool {
	markerName := databaseIDs[database]
	if markerName == "" {
		return true
	}
	marker, err := os.ReadFile(filepath.Join(m.dir, markerName+".last_updated"))
	if err != nil {
		return true
	}
	updated, err := time.Parse(time.RFC3339, strings.TrimSpace(string(marker)))
	if err != nil {
		return true
	}
	return now.Sub(updated) > 21*24*time.Hour
}

// Close releases all open database readers.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for name, reader := range m.readers {
		if err := reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close GeoIP database %s: %w", name, err))
		}
		delete(m.readers, name)
	}
	return errors.Join(errs...)
}
