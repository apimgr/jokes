package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/blocklist"
	"github.com/apimgr/jokes/src/server"
)

const blocklistBodyScanLimit = 4 << 20

// BlocklistSource configures one operator-supplied list.
type BlocklistSource struct {
	ID      string
	Type    string
	URL     string
	Enabled bool
}

// BlocklistRuntimeConfig is the configuration subset consumed by the runtime.
type BlocklistRuntimeConfig struct {
	Enabled       bool
	AutoUpdate    bool
	Action        string
	RejectMessage string
	LogBlocked    bool
	Allowlist     []netip.Prefix
	ExtraSources  []BlocklistSource
}

type blocklistRuntimeSource struct {
	id  string
	typ string
	url string
}

// BlocklistRuntime safely publishes loaded source snapshots to request middleware.
type BlocklistRuntime struct {
	mu         sync.RWMutex
	cfg        BlocklistRuntimeConfig
	dir        string
	trusted    []netip.Prefix
	allowlist  []netip.Prefix
	sources    []blocklistRuntimeSource
	entries    map[string]*blocklist.Entries
	counters   map[string]uint64
	lastErrors map[string]string
}

// NewBlocklistRuntime loads each source's last successful local copy, if present.
func NewBlocklistRuntime(cfg BlocklistRuntimeConfig, dir string, trustedCIDRs []netip.Prefix) (*BlocklistRuntime, error) {
	runtime := &BlocklistRuntime{
		cfg: cfg, dir: filepath.Join(dir, "security", "blocklists"),
		trusted:   append([]netip.Prefix(nil), trustedCIDRs...),
		allowlist: append([]netip.Prefix(nil), cfg.Allowlist...),
		entries:   make(map[string]*blocklist.Entries), counters: make(map[string]uint64),
		lastErrors: make(map[string]string),
	}
	if !cfg.Enabled {
		return runtime, nil
	}
	runtime.sources = append(runtime.sources, blocklistRuntimeSource{
		id: blocklist.BuiltInID, typ: blocklist.TypeIP, url: blocklist.BuiltInURL,
	})
	seen := map[string]bool{blocklist.BuiltInID: true}
	for _, source := range cfg.ExtraSources {
		if !source.Enabled {
			continue
		}
		if !validRuntimeBlocklistID(source.ID) || seen[source.ID] {
			return nil, fmt.Errorf("invalid or duplicate blocklist source id %q", source.ID)
		}
		if source.Type != blocklist.TypeIP && source.Type != blocklist.TypeDomain {
			return nil, fmt.Errorf("unsupported blocklist type %q for %q", source.Type, source.ID)
		}
		parsed, err := url.Parse(source.URL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return nil, fmt.Errorf("blocklist source %q must use an HTTPS URL without userinfo", source.ID)
		}
		seen[source.ID] = true
		runtime.sources = append(runtime.sources, blocklistRuntimeSource{id: source.ID, typ: source.Type, url: source.URL})
	}
	if err := runtime.Reload(); err != nil {
		log.Printf("WARN blocklist local reload had source errors: %v", err)
	}
	return runtime, nil
}

// SetAllowlist updates trusted client ranges without rebuilding the downloaded blocklist snapshot.
func (r *BlocklistRuntime) SetAllowlist(prefixes []netip.Prefix) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.allowlist = append([]netip.Prefix(nil), prefixes...)
	r.mu.Unlock()
}

func validRuntimeBlocklistID(value string) bool {
	if value == "" || value == blocklist.BuiltInID {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '_' {
			return false
		}
	}
	return true
}

// Update refreshes each configured source independently. A failed source keeps
// both its old disk copy and its currently published in-memory snapshot.
func (r *BlocklistRuntime) Update(ctx context.Context) error {
	if r == nil || !r.cfg.Enabled {
		return nil
	}
	var failures []error
	for _, source := range r.sources {
		path := filepath.Join(r.dir, source.id+".txt")
		entries, err := blocklist.Update(ctx, source.id, source.typ, source.url, path, r.trusted, nil)
		if err != nil {
			lastError := err.Error()
			var updateError *blocklist.UpdateError
			if errors.As(err, &updateError) && updateError.Code != "" {
				lastError = updateError.Code
			}
			r.mu.Lock()
			if r.lastErrors == nil {
				r.lastErrors = make(map[string]string)
			}
			r.lastErrors[source.id] = lastError
			r.mu.Unlock()
			failures = append(failures, fmt.Errorf("%s: %w", source.id, err))
			continue
		}
		r.mu.Lock()
		r.entries[source.id] = entries
		delete(r.lastErrors, source.id)
		r.mu.Unlock()
	}
	return errors.Join(failures...)
}

// Reload parses all available on-disk sources and atomically replaces the
// published snapshot. A bad/missing source does not discard its prior snapshot.
func (r *BlocklistRuntime) Reload() error {
	if r == nil || !r.cfg.Enabled {
		return nil
	}
	var failures []error
	loaded := make(map[string]*blocklist.Entries, len(r.sources))
	for _, source := range r.sources {
		path := filepath.Join(r.dir, source.id+".txt")
		file, err := osOpen(path)
		if err != nil {
			if errors.Is(err, errFileNotFound) {
				r.setReloadError(source.id, "missing")
			} else {
				r.setReloadError(source.id, "read_failed")
				failures = append(failures, fmt.Errorf("%s: %w", source.id, err))
			}
			continue
		}
		entries, parseErr := blocklist.Parse(source.typ, file, r.trusted)
		closeErr := file.Close()
		if parseErr != nil {
			r.setReloadError(source.id, "parse_failed")
			failures = append(failures, fmt.Errorf("%s: %w", source.id, parseErr))
			continue
		}
		if closeErr != nil {
			r.setReloadError(source.id, "close_failed")
			failures = append(failures, fmt.Errorf("%s: %w", source.id, closeErr))
			continue
		}
		loaded[source.id] = entries
	}
	r.mu.Lock()
	for id, entries := range loaded {
		r.entries[id] = entries
		if strings.HasPrefix(r.lastErrors[id], "reload:") {
			delete(r.lastErrors, id)
		}
	}
	r.mu.Unlock()
	return errors.Join(failures...)
}

func (r *BlocklistRuntime) setReloadError(id, reason string) {
	r.mu.Lock()
	if r.lastErrors == nil {
		r.lastErrors = make(map[string]string)
	}
	r.lastErrors[id] = "reload:" + reason
	r.mu.Unlock()
}

// osOpen and errFileNotFound are variables only to keep filesystem behavior
// replaceable in package-level tests without widening the public API.
var (
	osOpen          = func(path string) (io.ReadCloser, error) { return os.Open(path) }
	errFileNotFound = os.ErrNotExist
)

// Checks returns per-source health using each source's own freshness marker.
func (r *BlocklistRuntime) Checks() map[string]blocklist.Health {
	checks := make(map[string]blocklist.Health)
	if r == nil || !r.cfg.Enabled {
		return checks
	}
	now := time.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, source := range r.sources {
		check := blocklist.CheckFreshness(filepath.Join(r.dir, source.id+".last_updated"), now)
		check.LastError = r.lastErrors[source.id]
		entries := r.entries[source.id]
		if entries == nil || entries.ValidCount == 0 || check.Status == "error" || check.LastError != "" {
			check.Status = "degraded"
		}
		checks["blocklist_"+source.id] = check
	}
	return checks
}

func (r *BlocklistRuntime) CheckOrder() []string {
	if r == nil || !r.cfg.Enabled {
		return nil
	}
	keys := make([]string, 0, len(r.sources))
	for _, source := range r.sources {
		keys = append(keys, "blocklist_"+source.id)
	}
	return keys
}

// Middleware checks the client address and declared domain targets before a
// route handler runs. It never uses the request Host or performs reverse DNS.
func (r *BlocklistRuntime) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if r == nil || !r.cfg.Enabled {
				next.ServeHTTP(w, request)
				return
			}
			ip := requestClientAddr(request)
			var blockedBy string
			r.mu.RLock()
			for _, prefix := range r.allowlist {
				if ip.IsValid() && prefix.Contains(ip) {
					r.mu.RUnlock()
					next.ServeHTTP(w, request)
					return
				}
			}
			for _, source := range r.sources {
				entries := r.entries[source.id]
				if entries == nil {
					continue
				}
				if source.typ == blocklist.TypeIP && ip.IsValid() && entries.MatchesIP(ip) {
					blockedBy = source.id
					break
				}
				if source.typ == blocklist.TypeDomain {
					for _, target := range requestDomainTargets(request) {
						if entries.MatchesDomain(target) {
							blockedBy = source.id
							break
						}
					}
					if blockedBy != "" {
						break
					}
				}
			}
			r.mu.RUnlock()
			if blockedBy == "" {
				next.ServeHTTP(w, request)
				return
			}
			r.recordBlocked(blockedBy)
			if r.cfg.LogBlocked {
				log.Printf("WARN security.blocklist_blocked source=%s client_ip=%s path=%s", blockedBy, ip, request.URL.Path)
			}
			recordBlocklistRejected(request, blockedBy, ip.String(), request.URL.Path)
			if strings.EqualFold(r.cfg.Action, "drop") {
				if hijacker, ok := w.(http.Hijacker); ok {
					conn, _, err := hijacker.Hijack()
					if err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			message := strings.TrimSpace(r.cfg.RejectMessage)
			if message == "" {
				message = "Forbidden"
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "FORBIDDEN", "message": message})
		})
	}
}

func (r *BlocklistRuntime) recordBlocked(id string) {
	r.mu.Lock()
	r.counters[id]++
	r.mu.Unlock()
}

// BlockedCounts returns a copy of per-source rejection totals.
func (r *BlocklistRuntime) BlockedCounts() map[string]uint64 {
	result := make(map[string]uint64)
	if r == nil {
		return result
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, count := range r.counters {
		result[id] = count
	}
	return result
}

func (r *BlocklistRuntime) CacheSnapshot() map[string]blocklist.Entries {
	result := make(map[string]blocklist.Entries)
	if r == nil {
		return result
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, entries := range r.entries {
		if entries == nil {
			continue
		}
		result[id] = blocklist.Entries{
			Type: entries.Type, IPs: append([]netip.Prefix(nil), entries.IPs...),
			Domains:    append([]blocklist.DomainPattern(nil), entries.Domains...),
			ValidCount: entries.ValidCount, SkippedCount: entries.SkippedCount,
		}
	}
	return result
}

func requestClientAddr(request *http.Request) netip.Addr {
	address := server.ResolveClientIP(request)
	if address == nil {
		return netip.Addr{}
	}
	parsed, _ := netip.ParseAddr(address.String())
	return parsed.Unmap()
}

func requestDomainTargets(request *http.Request) []string {
	if request == nil {
		return nil
	}
	targets := make([]string, 0, 8)
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if origin != "" {
		targets = append(targets, origin)
	} else if referer := strings.TrimSpace(request.Header.Get("Referer")); referer != "" {
		targets = append(targets, referer)
	}
	appendNamedTargets(&targets, request.URL.Query())
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(request.Header.Get("Content-Type"), ";")[0]))
	if request.Body == nil || request.ContentLength > blocklistBodyScanLimit {
		return targets
	}
	if contentType != "application/json" && contentType != "application/x-www-form-urlencoded" {
		return targets
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, blocklistBodyScanLimit+1))
	if err != nil {
		request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), request.Body))
		return targets
	}
	request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), request.Body))
	if len(body) > blocklistBodyScanLimit {
		return targets
	}
	if contentType == "application/x-www-form-urlencoded" {
		if values, err := url.ParseQuery(string(body)); err == nil {
			appendNamedTargets(&targets, values)
		}
		return targets
	}
	var value any
	if json.Unmarshal(body, &value) == nil {
		collectJSONTargets(&targets, value)
	}
	return targets
}

func appendNamedTargets(targets *[]string, values url.Values) {
	for key, list := range values {
		name := strings.ToLower(strings.ReplaceAll(key, "-", "_"))
		isEmail := name == "email" || strings.HasSuffix(name, "_email") || name == "mail"
		isURL := name == "url" || strings.HasSuffix(name, "_url") || name == "uri" || name == "destination" || name == "link"
		if !isEmail && !isURL {
			continue
		}
		*targets = append(*targets, list...)
	}
}

func collectJSONTargets(targets *[]string, value any) {
	switch item := value.(type) {
	case map[string]any:
		values := make(url.Values)
		for key, child := range item {
			if stringValue, ok := child.(string); ok {
				values.Add(key, stringValue)
			}
		}
		appendNamedTargets(targets, values)
		for _, child := range item {
			collectJSONTargets(targets, child)
		}
	case []any:
		for _, child := range item {
			collectJSONTargets(targets, child)
		}
	}
}
