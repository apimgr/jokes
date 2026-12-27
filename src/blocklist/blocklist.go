// Package blocklist loads, stores, and matches IP and domain blocklists.
package blocklist

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	TypeIP              = "ip"
	TypeDomain          = "domain"
	BuiltInID           = "firehol_level1"
	BuiltInURL          = "https://raw.githubusercontent.com/firehol/blocklist-ipsets/master/firehol_level1.netset"
	MaxTransferredBytes = 64 << 20
	MaxExpandedBytes    = 256 << 20
	ErrorTooLarge       = "too_large"
	DownloadTimeout     = 30 * time.Second
	MaxAge              = 72 * time.Hour
)

// UpdateError carries a stable classification for a failed source update.
type UpdateError struct {
	Code string
	Err  error
}

func (err *UpdateError) Error() string {
	if err == nil || err.Err == nil {
		return "blocklist update failed"
	}
	return err.Err.Error()
}

func (err *UpdateError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

// DomainPattern describes an exact domain or a wildcard matching its subdomains.
type DomainPattern struct {
	Name     string
	Wildcard bool
}

// Entries is a validated in-memory representation of one source.
type Entries struct {
	Type         string
	IPs          []netip.Prefix
	Domains      []DomainPattern
	ValidCount   int
	SkippedCount int
}

// Health describes freshness for one source.
type Health struct {
	Status      string
	LastUpdated time.Time
	LastError   string
}

// Parse reads a declared source type, skipping malformed and unsafe entries.
// IP prefixes overlapping protected networks or trusted CIDRs are discarded.
func Parse(kind string, r io.Reader, trusted []netip.Prefix) (*Entries, error) {
	if kind != TypeIP && kind != TypeDomain {
		return nil, fmt.Errorf("unsupported blocklist type %q", kind)
	}
	out := &Entries{Type: kind}
	scanner := bufio.NewScanner(io.LimitReader(r, MaxExpandedBytes+1))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		line = lineToken(line)
		if kind == TypeIP {
			prefix, ok := parsePrefix(line)
			if !ok || unsafePrefix(prefix, trusted) {
				out.SkippedCount++
				continue
			}
			out.IPs = append(out.IPs, prefix)
			out.ValidCount++
			continue
		}
		pattern, ok := parseDomainPattern(line)
		if !ok {
			out.SkippedCount++
			continue
		}
		out.Domains = append(out.Domains, pattern)
		out.ValidCount++
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if out.ValidCount == 0 {
		return nil, errors.New("blocklist contains no valid entries")
	}
	return out, nil
}

func lineToken(s string) string {
	if i := strings.IndexAny(s, " \t\r\n;"); i >= 0 {
		return s[:i]
	}
	return s
}

func parsePrefix(value string) (netip.Prefix, bool) {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Masked(), true
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(addr, addr.BitLen()), true
}

var protectedPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "::/128",
	"::1/128", "fc00::/7", "fe80::/10",
)

func mustPrefixes(values ...string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}

func unsafePrefix(candidate netip.Prefix, trusted []netip.Prefix) bool {
	for _, blocked := range protectedPrefixes {
		if overlaps(candidate, blocked) {
			return true
		}
	}
	for _, prefix := range trusted {
		if prefix.IsValid() && overlaps(candidate, prefix) {
			return true
		}
	}
	return false
}

func overlaps(a, b netip.Prefix) bool {
	return a.Addr().Is4() == b.Addr().Is4() && (a.Contains(b.Addr()) || b.Contains(a.Addr()))
}

func parseDomainPattern(value string) (DomainPattern, bool) {
	wildcard := strings.HasPrefix(value, "*.")
	if wildcard {
		value = strings.TrimPrefix(value, "*.")
	}
	name, ok := normalizeHost(value)
	if !ok {
		return DomainPattern{}, false
	}
	if wildcard {
		suffix, _ := publicsuffix.PublicSuffix(name)
		if suffix == name {
			return DomainPattern{}, false
		}
	}
	return DomainPattern{Name: name, Wildcard: wildcard}, true
}

// NormalizeDomain extracts and normalizes a host-like request target. IP literals
// are deliberately rejected because IP blocklists handle them separately.
func NormalizeDomain(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if strings.Contains(value, "://") || strings.HasPrefix(value, "//") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "", false
		}
		value = parsed.Hostname()
	} else if at := strings.LastIndexByte(value, '@'); at >= 0 {
		value = value[at+1:]
	} else if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	} else if strings.HasSuffix(value, "]") && strings.HasPrefix(value, "[") {
		value = strings.Trim(value, "[]")
	} else if i := strings.LastIndexByte(value, ':'); i > 0 && !strings.Contains(value[:i], ":") {
		if _, err := netip.ParseAddr(value[:i]); err == nil {
			value = value[:i]
		} else if _, err := fmt.Sscanf(value[i+1:], "%d", new(int)); err == nil {
			value = value[:i]
		}
	}
	return normalizeHost(value)
}

func normalizeHost(value string) (string, bool) {
	value = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if value == "" || strings.ContainsAny(value, "/?#\x00") {
		return "", false
	}
	if _, err := netip.ParseAddr(strings.Trim(value, "[]")); err == nil {
		return "", false
	}
	ascii, err := idna.Lookup.ToASCII(value)
	if err != nil || len(ascii) > 253 {
		return "", false
	}
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", false
			}
		}
	}
	return ascii, true
}

// MatchesIP reports whether an address is covered by any source prefix.
func (e *Entries) MatchesIP(addr netip.Addr) bool {
	if e == nil || e.Type != TypeIP || !addr.IsValid() {
		return false
	}
	for _, prefix := range e.IPs {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// MatchesDomain reports whether a normalized host matches an exact or wildcard entry.
func (e *Entries) MatchesDomain(value string) bool {
	if e == nil || e.Type != TypeDomain {
		return false
	}
	host, ok := NormalizeDomain(value)
	if !ok {
		return false
	}
	for _, pattern := range e.Domains {
		if host == pattern.Name || pattern.Wildcard && strings.HasSuffix(host, "."+pattern.Name) {
			if !pattern.Wildcard || host != pattern.Name {
				return true
			}
		}
	}
	return false
}

// Update downloads and validates a source, then atomically replaces its file.
// The timestamp is written only after the data rename succeeds.
func Update(ctx context.Context, id, kind, sourceURL, path string, trusted []netip.Prefix, client *http.Client) (*Entries, error) {
	u, err := url.Parse(sourceURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("blocklist URL must be an HTTPS URL without userinfo")
	}
	if client == nil {
		client = &http.Client{Timeout: DownloadTimeout}
	}
	client, err = outbound.Client(client)
	if err != nil {
		return nil, fmt.Errorf("route blocklist download through configured outbound network: %w", err)
	}
	secureClient := *client
	previousRedirectPolicy := secureClient.CheckRedirect
	secureClient.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" || request.URL.User != nil {
			return errors.New("blocklist redirect must remain HTTPS and omit userinfo")
		}
		if previousRedirectPolicy != nil {
			return previousRedirectPolicy(request, via)
		}
		if len(via) >= 10 {
			return errors.New("too many blocklist redirects")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, DownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := secureClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("blocklist download returned HTTP %d", resp.StatusCode)
	}
	data, err := readBlocklistResponse(resp)
	if err != nil {
		return nil, err
	}
	return UpdateContent(id, kind, path, data, trusted, time.Now())
}

func readBlocklistResponse(response *http.Response) ([]byte, error) {
	return readBlocklistResponseWithLimits(response, MaxTransferredBytes, MaxExpandedBytes)
}

func readBlocklistResponseWithLimits(response *http.Response, transferredLimit, expandedLimit int64) ([]byte, error) {
	transferred := &io.LimitedReader{R: response.Body, N: transferredLimit + 1}
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding == "" || encoding == "identity" {
		data, err := io.ReadAll(transferred)
		if err != nil {
			return nil, err
		}
		if transferred.N == 0 || int64(len(data)) > expandedLimit {
			return nil, &UpdateError{Code: ErrorTooLarge, Err: errors.New("blocklist exceeds transfer or expanded size limit")}
		}
		return data, nil
	}
	if encoding != "gzip" {
		return nil, fmt.Errorf("unsupported blocklist content encoding %q", encoding)
	}
	reader, err := gzip.NewReader(transferred)
	if err != nil {
		return nil, fmt.Errorf("open compressed blocklist: %w", err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, expandedLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read compressed blocklist: %w", err)
	}
	if transferred.N == 0 || int64(len(data)) > expandedLimit {
		return nil, &UpdateError{Code: ErrorTooLarge, Err: errors.New("blocklist exceeds transfer or expanded size limit")}
	}
	return data, nil
}

// UpdateContent validates and atomically stores provided source content.
func UpdateContent(id, kind, path string, data []byte, trusted []netip.Prefix, now time.Time) (*Entries, error) {
	if !validID(id) {
		return nil, fmt.Errorf("invalid or reserved blocklist id %q", id)
	}
	if int64(len(data)) > MaxExpandedBytes {
		return nil, &UpdateError{Code: ErrorTooLarge, Err: errors.New("blocklist exceeds expanded size limit")}
	}
	if len(data) == 0 {
		return nil, errors.New("blocklist content is empty or too large")
	}
	entries, err := Parse(kind, strings.NewReader(string(data)), trusted)
	if err != nil {
		return nil, err
	}
	if err := atomicWrite(path, data, 0o644); err != nil {
		return nil, err
	}
	stamp := []byte(now.UTC().Format(time.RFC3339) + "\n")
	if err := atomicWrite(filepath.Join(filepath.Dir(path), id+".last_updated"), stamp, 0o644); err != nil {
		return nil, err
	}
	return entries, nil
}

func validID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func atomicWrite(path string, data []byte, mode os.FileMode) (err error) {
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}

// CheckFreshness reads a source's timestamp and returns its health state.
func CheckFreshness(path string, now time.Time) Health {
	data, err := os.ReadFile(path)
	if err != nil {
		return Health{Status: "error"}
	}
	updated, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil || updated.IsZero() {
		return Health{Status: "error"}
	}
	status := "healthy"
	if now.Sub(updated) > MaxAge {
		status = "degraded"
	}
	return Health{Status: status, LastUpdated: updated}
}
