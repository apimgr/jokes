package server

import (
	"crypto/sha256"
	"encoding/hex"
	"html"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
)

type contactRateWindow struct {
	started time.Time
	count   int
}

type contactDuplicateEntry struct {
	expires time.Time
	seen    time.Time
}

var contactAntispamState = struct {
	sync.RWMutex
	settings    config.ContactAntispamConfig
	ipCounts    map[string]contactRateWindow
	emailCounts map[string]contactRateWindow
	global      contactRateWindow
	strikes     map[string][]time.Time
	bans        map[string]time.Time
	duplicates  map[string]contactDuplicateEntry
}{
	settings: config.ContactAntispamConfig{
		Honeypot: true, MinFillSeconds: 3, MaxAgeSeconds: 43200,
		PerIP: 5, PerEmail: 3, Global: 60, Window: "1h", MaxLinks: 10,
		RejectMarkup: true, Strikes: 3, BanHours: 24, ReviewMinSeconds: 2,
		ReviewMaxSeconds: 900, DuplicateWindowHours: 24,
	},
	ipCounts: make(map[string]contactRateWindow), emailCounts: make(map[string]contactRateWindow),
	strikes: make(map[string][]time.Time), bans: make(map[string]time.Time),
	duplicates: make(map[string]contactDuplicateEntry),
}

var contactBlockedMetricState struct {
	sync.RWMutex
	record func(string)
}

// SetContactAntispamConfig hot-reloads the server-side contact protection settings.
func SetContactAntispamConfig(settings config.ContactAntispamConfig) {
	settings.BlockedWords = append([]string(nil), settings.BlockedWords...)
	settings.BlockedEmailDomains = append([]string(nil), settings.BlockedEmailDomains...)
	contactAntispamState.Lock()
	contactAntispamState.settings = settings
	contactAntispamState.Unlock()
}

// SetContactBlockedMetricRecorder connects contact rejection events to metrics.
func SetContactBlockedMetricRecorder(record func(string)) {
	contactBlockedMetricState.Lock()
	contactBlockedMetricState.record = record
	contactBlockedMetricState.Unlock()
}

func currentContactAntispamConfig() config.ContactAntispamConfig {
	contactAntispamState.RLock()
	defer contactAntispamState.RUnlock()
	settings := contactAntispamState.settings
	settings.BlockedWords = append([]string(nil), settings.BlockedWords...)
	settings.BlockedEmailDomains = append([]string(nil), settings.BlockedEmailDomains...)
	return settings
}

func contactWindowDuration(settings config.ContactAntispamConfig) time.Duration {
	value := strings.TrimSpace(settings.Window)
	if value == "" {
		return 0
	}
	window, err := units.ParseDuration(value, "")
	if err != nil || window <= 0 {
		return time.Hour
	}
	return window
}

func contactClientKey(c *RequestContext) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return strings.TrimSpace(ResolveClientIP(c.Request).String())
}

func contactEmailKey(email string) string {
	digest := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(digest[:])
}

func contactBan(c *RequestContext, now time.Time) (time.Duration, bool) {
	if isOverlayHost(c.Request.Host) {
		return 0, false
	}
	key := contactClientKey(c)
	contactAntispamState.Lock()
	defer contactAntispamState.Unlock()
	until, banned := contactAntispamState.bans[key]
	if !banned {
		return 0, false
	}
	if !now.Before(until) {
		delete(contactAntispamState.bans, key)
		delete(contactAntispamState.strikes, key)
		return 0, false
	}
	return until.Sub(now), true
}

func checkContactRateLimits(c *RequestContext, email string, count bool) (string, int) {
	settings := currentContactAntispamConfig()
	now := time.Now()
	if retry, banned := contactBan(c, now); banned {
		return "banned", max(1, int(retry.Seconds()+0.999))
	}
	window := contactWindowDuration(settings)
	if window <= 0 {
		return "", 0
	}
	ipKey := contactClientKey(c)
	emailKey := contactEmailKey(email)
	overlay := isOverlayHost(c.Request.Host)
	contactAntispamState.Lock()
	defer contactAntispamState.Unlock()
	pruneContactRateWindow := func(entry contactRateWindow) contactRateWindow {
		if entry.started.IsZero() || !now.Before(entry.started.Add(window)) {
			return contactRateWindow{started: now}
		}
		return entry
	}
	global := pruneContactRateWindow(contactAntispamState.global)
	ip := pruneContactRateWindow(contactAntispamState.ipCounts[ipKey])
	emailWindow := pruneContactRateWindow(contactAntispamState.emailCounts[emailKey])
	for key, entry := range contactAntispamState.ipCounts {
		if entry.started.IsZero() || !now.Before(entry.started.Add(window)) {
			delete(contactAntispamState.ipCounts, key)
		}
	}
	for key, entry := range contactAntispamState.emailCounts {
		if entry.started.IsZero() || !now.Before(entry.started.Add(window)) {
			delete(contactAntispamState.emailCounts, key)
		}
	}
	if !overlay && settings.PerIP > 0 && ip.count >= settings.PerIP {
		return "rate_ip", max(1, int(time.Until(ip.started.Add(window)).Seconds()+0.999))
	}
	if settings.PerEmail > 0 && emailWindow.count >= settings.PerEmail {
		return "rate_email", max(1, int(time.Until(emailWindow.started.Add(window)).Seconds()+0.999))
	}
	if settings.Global > 0 && global.count >= settings.Global {
		return "rate_global", max(1, int(time.Until(global.started.Add(window)).Seconds()+0.999))
	}
	if count {
		if !overlay && settings.PerIP > 0 {
			ip.count++
			contactAntispamState.ipCounts[ipKey] = ip
		}
		if settings.PerEmail > 0 {
			emailWindow.count++
			contactAntispamState.emailCounts[emailKey] = emailWindow
		}
		if settings.Global > 0 {
			global.count++
			contactAntispamState.global = global
		}
	}
	return "", 0
}

func recordContactSpamBlocked(reason string, c *RequestContext, strike bool) {
	if reason == "" {
		return
	}
	clientIP := strings.NewReplacer("\r", " ", "\n", " ").Replace(contactClientKey(c))
	log.Printf("contact.spam_blocked reason=%s ip=%s", reason, clientIP)
	contactBlockedMetricState.RLock()
	recordMetric := contactBlockedMetricState.record
	contactBlockedMetricState.RUnlock()
	if recordMetric != nil {
		recordMetric(reason)
	}
	if !strike || isOverlayHost(c.Request.Host) {
		return
	}
	settings := currentContactAntispamConfig()
	if settings.Strikes <= 0 || settings.BanHours <= 0 {
		return
	}
	now := time.Now()
	key := contactClientKey(c)
	window := contactWindowDuration(settings)
	if window <= 0 {
		return
	}
	contactAntispamState.Lock()
	defer contactAntispamState.Unlock()
	active := make([]time.Time, 0, len(contactAntispamState.strikes[key])+1)
	for _, timestamp := range contactAntispamState.strikes[key] {
		if now.Sub(timestamp) < window {
			active = append(active, timestamp)
		}
	}
	active = append(active, now)
	contactAntispamState.strikes[key] = active
	if len(active) >= settings.Strikes {
		contactAntispamState.bans[key] = now.Add(time.Duration(settings.BanHours) * time.Hour)
	}
}

func rejectContactRateLimit(c *RequestContext, api bool, reason string, retryAfter int) {
	recordContactSpamBlocked(reason, c, false)
	if retryAfter < 1 {
		retryAfter = 1
	}
	c.Header("Retry-After", strconv.Itoa(retryAfter))
	if api {
		c.JSON(http.StatusTooManyRequests, map[string]any{"ok": false, "error": "RATE_LIMITED", "message": "Contact form rate limit exceeded", "details": map[string]any{}})
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	data := commonPageData(c, "Contact", "Report security issues, terms violations, DMCA notices, or privacy requests", "contact")
	data.ContactType = c.PostForm("type")
	data.ContactTypes = []string{data.ContactType}
	data.ContactFields = contactFields(data.ContactType)
	data.ContactValues = contactPostValues(c, data.ContactType)
	data.ContactError = i18n.T(data.Language, "contact.error.generic")
	data.ContactErrorField = "form"
	c.HTML(http.StatusTooManyRequests, "base.tmpl", data)
}

func contactIsDuplicate(values map[string]string, now time.Time) bool {
	settings := currentContactAntispamConfig()
	if settings.DuplicateWindowHours <= 0 {
		return false
	}
	normalize := func(value string) string {
		return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(value)), " "))
	}
	content := normalize(values["email"]) + "\n" + normalize(values["subject"]) + "\n" + normalize(values["message"])
	digest := sha256.Sum256([]byte(content))
	key := hex.EncodeToString(digest[:])
	contactAntispamState.Lock()
	defer contactAntispamState.Unlock()
	for existing, entry := range contactAntispamState.duplicates {
		if now.After(entry.expires) {
			delete(contactAntispamState.duplicates, existing)
		}
	}
	if _, exists := contactAntispamState.duplicates[key]; exists {
		return true
	}
	if len(contactAntispamState.duplicates) >= 10000 {
		oldestKey := ""
		var oldest time.Time
		for existing, entry := range contactAntispamState.duplicates {
			if oldest.IsZero() || entry.seen.Before(oldest) {
				oldestKey, oldest = existing, entry.seen
			}
		}
		delete(contactAntispamState.duplicates, oldestKey)
	}
	expires := now.Add(time.Duration(settings.DuplicateWindowHours) * time.Hour)
	contactAntispamState.duplicates[key] = contactDuplicateEntry{expires: expires, seen: now}
	return false
}

func contactMarkupDetected(values map[string]string) bool {
	if !currentContactAntispamConfig().RejectMarkup {
		return false
	}
	for _, value := range values {
		if strings.ContainsAny(html.UnescapeString(value), "<>") {
			return true
		}
		lower := strings.ToLower(value)
		for _, marker := range []string{"[url", "[img", "[b]", "[/"} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func normalizedContactDomain(email string) string {
	_, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return ""
	}
	return strings.TrimSuffix(domain, ".")
}
