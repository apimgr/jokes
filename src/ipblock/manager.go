package ipblock

import (
	"context"
	"fmt"
	"log"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// BlockTypeTemporary is a database-backed automatic IP block with an expiry.
	BlockTypeTemporary BlockType = "temporary"
	// BlockTypePermanent is a config-backed IP or CIDR block without an expiry.
	BlockTypePermanent BlockType = "permanent"
	maxTrackedIPs      int       = 100_000
)

// BlockType identifies a temporary database-backed block or config-backed permanent block.
type BlockType string

// Block describes an IP or network denied by the server's security policy.
type Block struct {
	IP           string     `json:"ip"`
	CIDR         string     `json:"cidr,omitempty"`
	Type         BlockType  `json:"type"`
	Reason       string     `json:"reason"`
	BlockedAt    time.Time  `json:"blocked_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	OffenseCount int        `json:"offense_count"`
	AutoBlocked  bool       `json:"auto_blocked"`
}

// Entry is a permanent config-file block or allowlist entry.
type Entry struct {
	CIDR        string
	Description string
}

// FloodSettings controls detection of excessive requests from one IP address.
type FloodSettings struct {
	AutoBlock     bool
	AutoAlert     bool
	Multiplier    int
	Window        time.Duration
	BlockDuration time.Duration
}

// FloodEvent reports the first request that crosses an IP's configured flood threshold.
type FloodEvent struct {
	IP        string
	Class     string
	Count     int
	Threshold int
}

// Persistence stores temporary blocks in the application database.
type Persistence interface {
	LoadTemporaryIPBlocks(context.Context, time.Time) ([]Block, error)
	RecordTemporaryIPBlock(context.Context, Block) (Block, error)
	DeleteTemporaryIPBlocks(context.Context, []string) error
}

type requestSample struct {
	at    time.Time
	class string
}

type requestWindow struct {
	samples []requestSample
	last    time.Time
	alerted bool
}

// Manager combines config-backed permanent blocks with persistent temporary blocks.
type Manager struct {
	mu          sync.RWMutex
	persistence Persistence
	allowlist   []netip.Prefix
	permanent   []Block
	temporary   map[string]Block
	flood       FloodSettings
	requests    map[string]*requestWindow
	onBlock     func(Block)
	onUnblock   func(Block)
	onFlood     func(FloodEvent)
}

// NewManager creates a block manager backed by persistent temporary state.
func NewManager(persistence Persistence) *Manager {
	return &Manager{persistence: persistence, temporary: make(map[string]Block), requests: make(map[string]*requestWindow)}
}

// SetCallbacks registers audit and notification observers for automatic block transitions.
func (manager *Manager) SetCallbacks(onBlock, onUnblock func(Block), onFlood func(FloodEvent)) {
	manager.mu.Lock()
	manager.onBlock = onBlock
	manager.onUnblock = onUnblock
	manager.onFlood = onFlood
	manager.mu.Unlock()
}

// Configure replaces allowlist, permanent blocks and flood-detection settings.
func (manager *Manager) Configure(allowlist, blocked []Entry, flood FloodSettings) {
	allowed := parseEntries(allowlist, "allowlist", true)
	permanent := make([]Block, 0, len(blocked))
	for index, entry := range blocked {
		prefix, ok := parseEntry(entry.CIDR)
		if !ok {
			warnInvalidEntry("blocked_ips", index, "cidr")
			continue
		}
		permanent = append(permanent, Block{CIDR: prefix.String(), Type: BlockTypePermanent, Reason: strings.TrimSpace(entry.Description)})
	}
	if flood.Multiplier <= 0 {
		flood.Multiplier = 10
	}
	if flood.Window <= 0 {
		flood.Window = time.Minute
	}
	if flood.BlockDuration <= 0 {
		flood.BlockDuration = time.Hour
	}
	manager.mu.Lock()
	manager.allowlist = allowed
	manager.permanent = permanent
	manager.flood = flood
	manager.mu.Unlock()
	if _, err := manager.Cleanup(context.Background(), time.Now().UTC()); err != nil {
		log.Printf("WARN temporary IP block config cleanup failed")
	}
}

// Load reads unexpired temporary blocks from persistent storage.
func (manager *Manager) Load(ctx context.Context) error {
	if manager.persistence == nil {
		return nil
	}
	blocks, err := manager.persistence.LoadTemporaryIPBlocks(ctx, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("load temporary IP blocks: %w", err)
	}
	loaded := make(map[string]Block, len(blocks))
	for _, block := range blocks {
		address, parseErr := netip.ParseAddr(block.IP)
		if parseErr != nil || !block.AutoBlocked || block.Type != BlockTypeTemporary {
			continue
		}
		block.IP = address.Unmap().String()
		loaded[block.IP] = block
	}
	manager.mu.Lock()
	manager.temporary = loaded
	manager.mu.Unlock()
	if _, err := manager.Cleanup(ctx, time.Now().UTC()); err != nil {
		return fmt.Errorf("clean loaded temporary IP blocks: %w", err)
	}
	return nil
}

// IsAllowlisted reports whether ip is covered by the active trusted-source ranges.
func (manager *Manager) IsAllowlisted(ip string) bool {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return false
	}
	address = address.Unmap()
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return prefixContains(manager.allowlist, address)
}

// IsBlocked returns the effective block; allowlisted IPs always take precedence.
func (manager *Manager) IsBlocked(ip string) (Block, bool) {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return Block{}, false
	}
	address = address.Unmap()
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if prefixContains(manager.allowlist, address) {
		return Block{}, false
	}
	if block, ok := manager.temporary[address.String()]; ok {
		return block, true
	}
	for _, block := range manager.permanent {
		prefix, parseErr := netip.ParsePrefix(block.CIDR)
		if parseErr == nil && prefix.Contains(address) {
			block.IP = address.String()
			return block, true
		}
	}
	return Block{}, false
}

// BlockTemporary persists an automatic temporary block unless the address is trusted.
func (manager *Manager) BlockTemporary(ctx context.Context, ip, reason string, duration time.Duration, now time.Time) (Block, bool, error) {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || address.Zone() != "" {
		return Block{}, false, fmt.Errorf("invalid IP address")
	}
	address = address.Unmap()
	if manager.IsAllowlisted(address.String()) {
		return Block{}, false, nil
	}
	if duration <= 0 {
		duration = time.Hour
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	expires := now.UTC().Add(duration)
	block := Block{IP: address.String(), Type: BlockTypeTemporary, Reason: strings.TrimSpace(reason), BlockedAt: now.UTC(), ExpiresAt: &expires, OffenseCount: 1, AutoBlocked: true}
	manager.mu.Lock()
	if prefixContains(manager.allowlist, address) {
		manager.mu.Unlock()
		return Block{}, false, nil
	}
	previous, existed := manager.temporary[address.String()]
	if manager.persistence != nil {
		block, err = manager.persistence.RecordTemporaryIPBlock(ctx, block)
		if err != nil {
			manager.mu.Unlock()
			return Block{}, false, fmt.Errorf("persist temporary IP block: %w", err)
		}
	} else if existed {
		block.OffenseCount = previous.OffenseCount + 1
		block.BlockedAt = previous.BlockedAt
		if previous.ExpiresAt != nil && previous.ExpiresAt.After(expires) {
			block.ExpiresAt = previous.ExpiresAt
		}
	}
	manager.temporary[address.String()] = block
	onBlock := manager.onBlock
	manager.mu.Unlock()
	if !existed && onBlock != nil {
		onBlock(block)
	}
	return block, !existed, nil
}

// Cleanup releases expired and newly allowlisted temporary blocks.
func (manager *Manager) Cleanup(ctx context.Context, now time.Time) ([]Block, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	manager.mu.Lock()
	removed := make([]Block, 0)
	ips := make([]string, 0)
	for ip, block := range manager.temporary {
		address, err := netip.ParseAddr(ip)
		expired := block.ExpiresAt == nil || !block.ExpiresAt.After(now)
		allowlisted := err == nil && prefixContains(manager.allowlist, address.Unmap())
		if expired || allowlisted {
			removed = append(removed, block)
			ips = append(ips, ip)
		}
	}
	if len(ips) > 0 && manager.persistence != nil {
		if err := manager.persistence.DeleteTemporaryIPBlocks(ctx, ips); err != nil {
			manager.mu.Unlock()
			return nil, fmt.Errorf("release temporary IP blocks: %w", err)
		}
	}
	for _, ip := range ips {
		delete(manager.temporary, ip)
	}
	onUnblock := manager.onUnblock
	manager.mu.Unlock()
	sort.Slice(removed, func(i, j int) bool { return removed[i].IP < removed[j].IP })
	if onUnblock != nil {
		for _, block := range removed {
			onUnblock(block)
		}
	}
	return removed, nil
}

// ObserveRequest counts a request in the IP sliding window and applies flood policy.
func (manager *Manager) ObserveRequest(ctx context.Context, ip, class string, classLimit, globalBurst int, now time.Time) (bool, error) {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || address.Zone() != "" {
		return false, nil
	}
	address = address.Unmap()
	if _, blocked := manager.IsBlocked(address.String()); blocked {
		return false, nil
	}
	manager.mu.Lock()
	settings := manager.flood
	if prefixContains(manager.allowlist, address) {
		manager.mu.Unlock()
		return false, nil
	}
	if settings.Multiplier <= 0 {
		settings.Multiplier = 10
	}
	if settings.Window <= 0 {
		settings.Window = time.Minute
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	key := address.String()
	if window := manager.requests[key]; window == nil {
		if len(manager.requests) >= maxTrackedIPs {
			manager.evictOldestWindowLocked(now, settings.Window)
		}
		manager.requests[key] = &requestWindow{last: now}
	}
	window := manager.requests[key]
	cutoff := now.Add(-settings.Window)
	first := 0
	for first < len(window.samples) && window.samples[first].at.Before(cutoff) {
		first++
	}
	if first > 0 {
		window.samples = append([]requestSample(nil), window.samples[first:]...)
		if len(window.samples) == 0 {
			window.alerted = false
		}
	}
	if class != "read" && class != "write" && class != "health" {
		class = "read"
	}
	window.samples = append(window.samples, requestSample{at: now, class: class})
	maxSamples := max(classLimit*settings.Multiplier, globalBurst*settings.Multiplier) + 1
	if maxSamples < 1 {
		maxSamples = 1
	}
	if len(window.samples) > maxSamples {
		window.samples = append([]requestSample(nil), window.samples[len(window.samples)-maxSamples:]...)
	}
	window.last = now
	classCount, totalCount := 0, len(window.samples)
	for _, sample := range window.samples {
		if sample.class == class {
			classCount++
		}
	}
	threshold := classLimit * settings.Multiplier
	globalThreshold := globalBurst * settings.Multiplier
	flooded := classLimit > 0 && classCount > threshold || globalBurst > 0 && totalCount > globalThreshold
	firstFlood := flooded && !window.alerted
	if firstFlood {
		window.alerted = true
	}
	onFlood := manager.onFlood
	manager.mu.Unlock()
	if firstFlood && onFlood != nil {
		count, limit := classCount, threshold
		if globalBurst > 0 && totalCount > globalThreshold && totalCount > classCount {
			count, limit = totalCount, globalThreshold
		}
		onFlood(FloodEvent{IP: address.String(), Class: class, Count: count, Threshold: limit})
	}
	if !flooded || !settings.AutoBlock {
		return flooded, nil
	}
	_, _, err = manager.BlockTemporary(ctx, address.String(), "request flood", settings.BlockDuration, now)
	if err != nil {
		return flooded, err
	}
	return flooded, nil
}

func (manager *Manager) evictOldestWindowLocked(now time.Time, window time.Duration) {
	oldestIP := ""
	var oldest time.Time
	for ip, entry := range manager.requests {
		if now.Sub(entry.last) > window {
			delete(manager.requests, ip)
			continue
		}
		if oldestIP == "" || entry.last.Before(oldest) {
			oldestIP, oldest = ip, entry.last
		}
	}
	if len(manager.requests) >= maxTrackedIPs && oldestIP != "" {
		delete(manager.requests, oldestIP)
	}
}

func parseEntries(entries []Entry, name string, trusted bool) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for index, entry := range entries {
		prefix, ok := parseEntry(entry.CIDR)
		if ok && trusted {
			bits := prefix.Bits()
			ok = prefix.Addr().Is4() && bits >= 8 || prefix.Addr().Is6() && bits >= 16
		}
		if !ok {
			warnInvalidEntry(name, index, "cidr")
			continue
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}

func parseEntry(value string) (netip.Prefix, bool) {
	value = strings.TrimSpace(value)
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return normalizeMappedPrefix(prefix), true
	}
	address, err := netip.ParseAddr(value)
	if err != nil || address.Zone() != "" {
		return netip.Prefix{}, false
	}
	bits := 128
	if address.Is4() || address.Is4In6() {
		bits = 32
	}
	return netip.PrefixFrom(address.Unmap(), bits), true
}

func normalizeMappedPrefix(prefix netip.Prefix) netip.Prefix {
	address := prefix.Addr()
	if !address.Is4In6() {
		return prefix.Masked()
	}
	if prefix.Bits() >= 96 {
		return netip.PrefixFrom(address.Unmap(), prefix.Bits()-96).Masked()
	}
	if prefix.Masked().Contains(netip.MustParseAddr("::ffff:0:0")) {
		return netip.MustParsePrefix("0.0.0.0/0")
	}
	return prefix.Masked()
}

func prefixContains(prefixes []netip.Prefix, address netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

var invalidEntryWarnings sync.Map

func warnInvalidEntry(name string, index int, field string) {
	key := fmt.Sprintf("%s:%d:%s", name, index, field)
	if _, loaded := invalidEntryWarnings.LoadOrStore(key, struct{}{}); !loaded {
		log.Printf("WARN invalid server.security.%s entry index=%d field=%s; skipping entry", name, index, field)
	}
}
