package config

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/common/i18n"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/scheduler"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

var configFileCacheState = struct {
	sync.RWMutex
	lastGood              map[string][]byte
	lastGoodPrimary       map[string][]byte
	lastInvalidLog        map[string][32]byte
	lastInvalidPrimaryLog map[string][32]byte
}{
	lastGood:              make(map[string][]byte),
	lastGoodPrimary:       make(map[string][]byte),
	lastInvalidLog:        make(map[string][32]byte),
	lastInvalidPrimaryLog: make(map[string][32]byte),
}

var configMigrationBackupRun = struct {
	runMu  sync.Mutex
	mu     sync.Mutex
	active bool
	paths  map[string]struct{}
}{paths: make(map[string]struct{})}

var effectiveConfigSnapshot = struct {
	sync.RWMutex
	path string
	data []byte
}{}

var configMigrationDegradation = struct {
	sync.Mutex
	reasons map[string]struct{}
}{reasons: make(map[string]struct{})}

var cacheEnvironmentWarning struct {
	sync.Mutex
	warned bool
}

var dropInLayoutWarnings = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: make(map[string]struct{})}

const (
	configDropInDirectory       = "server.d"
	legacyConfigDropInDirectory = "yaml.d"
)

// PrivateConfigError reports a configuration path whose required private mode cannot be enforced.
type PrivateConfigError struct {
	Path string
	Err  error
}

func (err *PrivateConfigError) Error() string {
	return fmt.Sprintf("configuration path %s cannot be secured: %v", err.Path, err.Err)
}

func (err *PrivateConfigError) Unwrap() error {
	return err.Err
}

func configDropInDir(configDir string) (string, error) {
	current := filepath.Join(configDir, configDropInDirectory)
	legacy := filepath.Join(configDir, legacyConfigDropInDirectory)
	_, currentErr := os.Lstat(current)
	_, legacyErr := os.Lstat(legacy)
	if currentErr == nil {
		if legacyErr == nil {
			warnDropInLayout(configDir, "both server.d and yaml.d exist; using server.d")
		}
		return current, nil
	}
	if !os.IsNotExist(currentErr) {
		return "", currentErr
	}
	if os.IsNotExist(legacyErr) {
		return current, nil
	}
	if legacyErr != nil {
		return "", legacyErr
	}
	if err := os.Rename(legacy, current); err == nil {
		return current, nil
	}
	if _, err := os.ReadDir(legacy); err != nil {
		return "", fmt.Errorf("migrate yaml.d to server.d: %w", err)
	}
	warnDropInLayout(configDir, "configuration directory is read-only; reading yaml.d as server.d")
	return legacy, nil
}

func warnDropInLayout(configDir, message string) {
	key := filepath.Clean(configDir) + ":" + message
	dropInLayoutWarnings.Lock()
	defer dropInLayoutWarnings.Unlock()
	if _, exists := dropInLayoutWarnings.seen[key]; exists {
		return
	}
	dropInLayoutWarnings.seen[key] = struct{}{}
	log.Printf("WARNING configuration drop-in layout: %s (%s)", message, filepath.Clean(configDir))
}

func configFileCacheKey(path string) string {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return filepath.Clean(path)
	}
	return absolute
}

// readConfigFile returns current valid YAML or the last valid bytes seen for
// this file during the process lifetime. A never-valid file contributes only
// an empty mapping, leaving built-in defaults in effect.
func readConfigFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, err
	}
	if err != nil {
		return internalizeConfigData(fallbackConfigFile(path, nil, err)), nil
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return internalizeConfigData(fallbackConfigFile(path, data, err)), nil
	}
	key := configFileCacheKey(path)
	configFileCacheState.Lock()
	configFileCacheState.lastGood[key] = append([]byte(nil), data...)
	delete(configFileCacheState.lastInvalidLog, key)
	configFileCacheState.Unlock()
	return internalizeConfigData(data), nil
}

func internalizeConfigData(data []byte) []byte {
	var document yaml.Node
	if yaml.Unmarshal(data, &document) != nil || len(document.Content) == 0 {
		return data
	}
	root := document.Content[0]
	server := ensureMapping(root, "server")
	if pid := mappingValue(server, "pid"); pid != nil {
		if mappingValue(server, "pidfile") == nil {
			setMappingNode(server, "pidfile", cloneConfigNode(pid))
		}
		removeMappingKey(server, "pid")
	}
	for _, section := range canonicalServerSections {
		value := mappingValue(root, section.canonical)
		if value == nil || value.Kind != yaml.MappingNode {
			continue
		}
		canonicalKey := mappingKeyNode(root, section.canonical)
		if section.canonical == "limit" {
			internalizeLimitSection(server, value)
			transferConfigComments(canonicalKey, mappingKeyNode(server, "rate_limit"))
		} else {
			internalKey := section.internal
			canonicalSection := cloneConfigNode(value)
			switch section.canonical {
			case "log":
				translateLogKeys(canonicalSection, false)
			case "db":
				internalizeDatabaseSection(canonicalSection)
			case "metrics":
				internalizeMetricsTokens(canonicalSection)
			case "notify":
				internalizeNotifyKeys(canonicalSection)
			}
			mergeConfigMappings(ensureMapping(server, internalKey), canonicalSection)
			transferConfigComments(canonicalKey, mappingKeyNode(server, internalKey))
		}
		removeMappingKey(root, section.canonical)
	}
	if web := mappingValue(root, "web"); web != nil {
		internalizeWebHeaderKeys(web)
		if csrf := mappingValue(web, "csrf"); csrf != nil {
			mergeConfigMappings(ensureMapping(server, "csrf"), cloneConfigNode(csrf))
			removeMappingKey(web, "csrf")
		}
	}
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return data
	}
	return encoded
}

func mappingKeyNode(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index]
		}
	}
	return nil
}

func transferConfigComments(source, destination *yaml.Node) {
	if source == nil || destination == nil {
		return
	}
	if source.HeadComment != "" {
		destination.HeadComment = source.HeadComment
	}
	if source.LineComment != "" {
		destination.LineComment = source.LineComment
	}
	if source.FootComment != "" {
		destination.FootComment = source.FootComment
	}
}

func internalizeDatabaseSection(database *yaml.Node) {
	if database == nil || database.Kind != yaml.MappingNode {
		return
	}
	if legacyType := mappingValue(database, "type"); legacyType != nil {
		if mappingValue(database, "driver") == nil {
			setMappingNode(database, "driver", cloneConfigNode(legacyType))
		}
		removeMappingKey(database, "type")
	}
	if primary := mappingValue(database, "primary"); primary != nil && primary.Kind == yaml.MappingNode {
		mergeConfigMappingsMissing(database, primary)
		removeMappingKey(database, "primary")
	}
}

func internalizeWebHeaderKeys(web *yaml.Node) {
	headers := mappingValue(web, "headers")
	if headers == nil || headers.Kind != yaml.MappingNode {
		return
	}
	for _, key := range []string{"enabled", "max_age_seconds", "include_subdomains", "sample_rate"} {
		flat := mappingValue(headers, "nel_"+key)
		if flat != nil {
			nel := ensureMapping(headers, "nel")
			if mappingValue(nel, key) == nil {
				setMappingNode(nel, key, cloneConfigNode(flat))
			}
			removeMappingKey(headers, "nel_"+key)
		}
	}
	for _, key := range []string{"on_token_revocation", "on_consent_withdrawal", "execution_contexts"} {
		flat := mappingValue(headers, "clear_site_data_"+key)
		if flat != nil {
			clear := ensureMapping(headers, "clear_site_data")
			if mappingValue(clear, key) == nil {
				setMappingNode(clear, key, cloneConfigNode(flat))
			}
			removeMappingKey(headers, "clear_site_data_"+key)
		}
	}
}

func externalizeWebHeaderKeys(web *yaml.Node) bool {
	headers := mappingValue(web, "headers")
	if headers == nil || headers.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	for _, key := range []string{"enabled", "max_age_seconds", "include_subdomains", "sample_rate"} {
		nel := mappingValue(headers, "nel")
		if value := mappingValue(nel, key); value != nil {
			flatKey := "nel_" + key
			if mappingValue(headers, flatKey) == nil {
				setMappingNode(headers, flatKey, cloneConfigNode(value))
			}
			removeMappingKey(nel, key)
			changed = true
		}
		if nel != nil && len(nel.Content) == 0 {
			removeMappingKey(headers, "nel")
		}
	}
	for _, key := range []string{"on_token_revocation", "on_consent_withdrawal", "execution_contexts"} {
		clear := mappingValue(headers, "clear_site_data")
		if value := mappingValue(clear, key); value != nil {
			flatKey := "clear_site_data_" + key
			if mappingValue(headers, flatKey) == nil {
				setMappingNode(headers, flatKey, cloneConfigNode(value))
			}
			removeMappingKey(clear, key)
			changed = true
		}
		if clear != nil && len(clear.Content) == 0 {
			removeMappingKey(headers, "clear_site_data")
		}
	}
	return changed
}

func internalizeMetricsTokens(metrics *yaml.Node) {
	if metrics == nil || metrics.Kind != yaml.MappingNode {
		return
	}
	authTokens := ensureMapping(ensureMapping(metrics, "auth"), "tokens")
	for _, service := range []string{"prometheus", "grafana"} {
		section := mappingValue(metrics, service)
		if token := mappingValue(section, "token"); token != nil {
			setMappingNode(authTokens, service, cloneConfigNode(token))
			removeMappingKey(section, "token")
			if len(section.Content) == 0 {
				removeMappingKey(metrics, service)
			}
		}
	}
	if len(authTokens.Content) == 0 {
		removeMappingKey(mappingValue(metrics, "auth"), "tokens")
		if auth := mappingValue(metrics, "auth"); auth != nil && len(auth.Content) == 0 {
			removeMappingKey(metrics, "auth")
		}
	}
}

func internalizeNotifyKeys(notify *yaml.Node) {
	if notify == nil || notify.Kind != yaml.MappingNode {
		return
	}
	var email *yaml.Node
	for _, key := range []string{"smtp_host", "smtp_port", "smtp_username", "smtp_password", "smtp_tls", "from_name", "from_email"} {
		if mappingValue(mappingValue(notify, "email"), key) != nil {
			email = ensureMapping(notify, "email")
			break
		}
	}
	if email == nil {
		return
	}
	smtp := ensureMapping(email, "smtp")
	from := ensureMapping(email, "from")
	for _, item := range []struct{ canonical, group, key string }{
		{"smtp_host", "smtp", "host"}, {"smtp_port", "smtp", "port"}, {"smtp_username", "smtp", "username"}, {"smtp_password", "smtp", "password"}, {"smtp_tls", "smtp", "tls"},
		{"from_name", "from", "name"}, {"from_email", "from", "email"},
	} {
		value := mappingValue(email, item.canonical)
		if value == nil {
			continue
		}
		target := from
		if item.group == "smtp" {
			target = smtp
		}
		if mappingValue(target, item.key) == nil {
			setMappingNode(target, item.key, cloneConfigNode(value))
		}
		removeMappingKey(email, item.canonical)
	}
	if len(smtp.Content) == 0 {
		removeMappingKey(email, "smtp")
	}
	if len(from.Content) == 0 {
		removeMappingKey(email, "from")
	}
}

func canonicalizeConfigYAML(data []byte) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("configuration root must be a mapping")
	}
	migrateServerSectionsToCanonical(&document, nil)
	sanitizeSchedulerTasks(&document)
	orderCanonicalSections(document.Content[0])
	migrateBackupEncryptionPassword(&document)
	orderCanonicalMappings(document.Content[0], nil)
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func migrateBackupEncryptionPassword(document *yaml.Node) bool {
	backup := mappingValue(document, "backup")
	if backup == nil || backup.Kind != yaml.MappingNode {
		return false
	}
	legacy := mappingValue(backup, "encryption_password")
	if legacy == nil {
		return false
	}
	encryption := mappingValue(backup, "encryption")
	if encryption == nil {
		encryption = ensureMapping(backup, "encryption")
	}
	if mappingValue(encryption, "password") == nil {
		setMappingNode(encryption, "password", cloneConfigNode(legacy))
	}
	removeMappingKey(backup, "encryption_password")
	return true
}

func orderCanonicalSections(root *yaml.Node) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	order := []string{"server", "config", "data", "cache", "db", "log", "output", "metrics", "ssl", "limit", "compression", "web", "security", "import", "restore", "proxy", "url_detection", "token", "notify", "contact", "scheduler", "maintenance", "backup", "cli", "update", "tor", "i2p", "geoip", "privacy", "compliance", "tracking", "third_party", "branding", "seo", "page", "i18n", "debug", "healthz"}
	rank := make(map[string]int, len(order))
	for index, key := range order {
		rank[key] = index
	}
	type mappingPair struct{ key, value *yaml.Node }
	pairs := make([]mappingPair, 0, len(root.Content)/2)
	for index := 0; index+1 < len(root.Content); index += 2 {
		pairs = append(pairs, mappingPair{key: root.Content[index], value: root.Content[index+1]})
	}
	sort.SliceStable(pairs, func(left, right int) bool {
		leftRank, leftKnown := rank[pairs[left].key.Value]
		rightRank, rightKnown := rank[pairs[right].key.Value]
		if leftKnown != rightKnown {
			return leftKnown
		}
		return leftKnown && leftRank < rightRank
	})
	root.Content = root.Content[:0]
	for _, pair := range pairs {
		root.Content = append(root.Content, pair.key, pair.value)
	}
}

var canonicalMappingKeyOrder = map[string][]string{
	"server":                                 {"fqdn", "port", "address", "mode", "baseurl", "api_version", "daemonize", "pid", "token"},
	"config":                                 {"dir"},
	"data":                                   {"dir", "cve", "trivy"},
	"data.cve":                               {"source"},
	"data.trivy":                             {"enabled", "database_dir", "cache_dir"},
	"cache":                                  {"dir", "type", "url", "password", "prefix", "ttl", "max_entries", "timeout", "pool_size"},
	"db":                                     {"driver", "url", "token", "pool", "cache"},
	"db.pool":                                {"max_open", "max_idle", "max_lifetime", "max_idle_time"},
	"db.cache":                               {"path", "sync_interval", "max_age"},
	"log":                                    {"dir", "level", "defaults", "access", "server", "error", "audit", "security", "debug", "syslog"},
	"log.syslog":                             {"enabled", "forward_debug", "address", "transport", "app_name", "facility", "tls_verify_peer", "tls_ca_file", "tls_client_cert_file", "tls_client_key_file"},
	"log.defaults":                           {"custom", "rotate", "keep"},
	"log.access":                             {"enabled", "type", "custom", "file", "rotate", "keep", "compress", "events"},
	"log.server":                             {"enabled", "type", "custom", "file", "rotate", "keep", "compress", "events"},
	"log.error":                              {"enabled", "type", "custom", "file", "rotate", "keep", "compress", "events"},
	"log.audit":                              {"enabled", "type", "custom", "file", "group", "include_user_agent", "rotate", "keep", "compress", "events"},
	"log.security":                           {"enabled", "type", "custom", "file", "rotate", "keep", "compress", "events"},
	"log.debug":                              {"enabled", "type", "custom", "file", "rotate", "keep", "compress", "events"},
	"metrics":                                {"enabled", "root", "allow_unauthenticated", "prometheus", "grafana", "loki", "include_system", "include_runtime", "duration_buckets", "size_buckets"},
	"metrics.root":                           {"enabled"},
	"metrics.prometheus":                     {"token"},
	"metrics.grafana":                        {"token"},
	"metrics.loki":                           {"enabled", "url", "debug", "tenant", "environment", "username", "password", "token"},
	"metrics.loki.token":                     {"push", "pull"},
	"ssl":                                    {"enabled", "cert", "key", "min_version", "letsencrypt"},
	"ssl.letsencrypt":                        {"enabled", "email", "challenge", "staging", "dns_provider", "dns_credentials"},
	"limit":                                  {"default", "classes", "auth_failures"},
	"compression":                            {"enabled", "level", "min_size", "types"},
	"web":                                    {"ui", "hsts", "reports", "csp", "headers", "logo", "favicon", "cors", "api_contact", "announcements", "robots", "security", "footer"},
	"web.ui":                                 {"theme", "accent"},
	"web.hsts":                               {"enabled", "max_age_seconds", "include_subdomains", "preload"},
	"web.reports":                            {"rate_limit_per_minute", "rate_limit_per_ip_burst"},
	"web.csp":                                {"enabled", "mode", "reports_enabled", "reports_sample_rate", "default_src_extra", "script_src_extra", "style_src_extra", "img_src_extra", "font_src_extra", "connect_src_extra", "media_src_extra", "worker_src_extra", "manifest_src_extra", "frame_src_extra", "frame_ancestors_extra", "base_uri_extra", "form_action_extra", "object_src_extra"},
	"web.headers":                            {"coop", "coep", "corp", "origin_agent_cluster", "cross_domain_policies", "dns_prefetch_control", "honor_sec_gpc", "sec_fetch_validation", "server_timing_in_debug_only", "nel_enabled", "nel_max_age_seconds", "nel_include_subdomains", "nel_sample_rate", "clear_site_data_on_token_revocation", "clear_site_data_on_consent_withdrawal", "clear_site_data_execution_contexts"},
	"web.announcements":                      {"enabled", "messages"},
	"web.robots":                             {"allow", "deny"},
	"web.security":                           {"report_url", "contact", "publish_pgp_key", "expires", "policy", "keyservers"},
	"security":                               {"encryption_key", "encryption_key_version", "reports", "blocklists", "allowlist", "blocked_ips", "abuse_detection"},
	"security.blocklists":                    {"enabled", "auto_update", "action", "reject_message", "log_blocked", "extra_sources"},
	"security.abuse_detection":               {"request_flood", "auto_block_ip", "auto_alert"},
	"security.abuse_detection.request_flood": {"multiplier", "window", "block_duration"},
	"scheduler":                              {"timezone", "catch_up_window", "health_probe", "healthcheck_self", "cve_update", "log_rotation", "backup", "cleanup"},
	"scheduler.*":                            {"enabled", "schedule", "retry_on_fail", "retry_delay", "timeout"},
	"maintenance":                            {"enabled", "self_healing", "cleanup", "notify"},
	"maintenance.self_healing":               {"retry_interval", "max_attempts"},
	"maintenance.cleanup":                    {"disk_threshold", "log_retention_days"},
	"maintenance.notify":                     {"on_enter", "on_exit"},
	"backup":                                 {"dir", "encryption", "retention"},
	"backup.encryption":                      {"password", "enabled"},
	"backup.retention":                       {"max_backups", "keep_weekly", "keep_monthly", "keep_yearly", "max_total_size"},
	"cli":                                    {"binary_download"},
	"cli.binary_download":                    {"dir", "require_auth"},
	"update":                                 {"branch", "auto_install", "defer_days", "cli_min_version"},
	"tor":                                    {"binary", "expose", "contact_email", "use_network", "max_circuits", "startup_timeout", "circuit_timeout", "bootstrap_timeout", "safe_logging", "max_streams_per_circuit", "close_circuit_on_stream_limit", "num_intro_points", "bandwidth_rate", "bandwidth_burst", "max_monthly_bandwidth", "virtual_port"},
	"i2p":                                    {"enabled", "binary", "sam_address", "expose", "virtual_port", "inbound_length", "outbound_length", "inbound_quantity", "outbound_quantity", "signature_type", "bootstrap_timeout"},
	"geoip":                                  {"deny_countries", "allow_countries", "presets"},
	"privacy":                                {"enabled", "data", "sharing", "retention", "consent", "policy", "buttons", "cookies", "third_party"},
	"compliance":                             {"gdpr", "ccpa", "hipaa", "soc2", "pci_dss", "iso27001", "fedramp", "lgpd", "pipeda", "appi", "pdpa"},
	"tracking":                               {"type", "id", "url"},
	"proxy":                                  {"additional", "client_ip_header"},
	"token":                                  {"max_linked", "cookie_max_age", "idle_purge_days"},
	"notify":                                 {"enabled", "webui", "email", "push"},
	"notify.email":                           {"enabled", "smtp_host", "smtp_port", "smtp_username", "smtp_password", "smtp_tls", "from_name", "from_email", "events", "reply_to"},
	"contact":                                {"admin", "security", "abuse", "general", "dpo"},
	"contact.*":                              {"email", "webhooks_telegram", "webhooks_discord", "webhooks_slack", "webhooks_generic"},
	"contact.dpo":                            {"name", "email"},
	"page":                                   {"contact", "help"},
	"page.contact":                           {"enabled", "email", "captcha", "captcha_site_key", "captcha_secret_key", "antispam"},
	"branding":                               {"title", "tagline", "description", "logo", "favicon", "content"},
	"branding.content":                       {"header", "about", "privacy", "terms", "footer"},
	"branding.content.*":                     {"format", "body"},
	"seo":                                    {"keywords", "author", "og_image", "twitter_handle", "title_separator", "meta_tags", "canonical", "noindex", "opengraph", "twitter", "verification", "sitemap", "feed"},
	"seo.opengraph":                          {"enabled", "type", "site_name"},
	"seo.twitter":                            {"enabled", "card", "creator"},
	"seo.verification":                       {"google", "bing", "yandex", "baidu", "pinterest", "facebook", "custom"},
	"seo.sitemap":                            {"max_urls", "include_images"},
	"seo.feed":                               {"max_items", "title"},
	"i18n":                                   {"default_language", "available_languages"},
	"output":                                 {"format", "color", "quiet"},
	"import":                                 {"enabled", "source", "format"},
	"restore":                                {"max_archive_size", "max_expanded_size", "max_files", "max_path_length", "enabled", "source", "format"},
	"url_detection":                          {"enabled", "providers", "timeout"},
	"third_party":                            {"enabled", "providers"},
	"debug":                                  {"enabled", "profile", "trace"},
	"healthz":                                {"root"},
	"healthz.root":                           {"enabled"},
}

var invalidAuditGroupWarning sync.Once

func orderCanonicalMappings(node *yaml.Node, path []string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		childPath := append(append([]string(nil), path...), node.Content[index].Value)
		orderCanonicalMappings(node.Content[index+1], childPath)
	}
	if len(path) == 0 {
		return
	}
	keys := canonicalMappingKeyOrder[strings.Join(path, ".")]
	if len(path) == 2 && path[0] == "scheduler" && path[1] != "timezone" && path[1] != "catch_up_window" {
		keys = canonicalMappingKeyOrder["scheduler.*"]
	}
	if len(path) == 2 && path[0] == "contact" && path[1] != "dpo" {
		keys = canonicalMappingKeyOrder["contact.*"]
	}
	if len(path) == 3 && path[0] == "branding" && path[1] == "content" {
		keys = canonicalMappingKeyOrder["branding.content.*"]
	}
	rank := make(map[string]int, len(keys))
	for index, key := range keys {
		rank[key] = index
	}
	type pair struct {
		key, value *yaml.Node
		index      int
	}
	pairs := make([]pair, 0, len(node.Content)/2)
	for index := 0; index+1 < len(node.Content); index += 2 {
		pairs = append(pairs, pair{key: node.Content[index], value: node.Content[index+1], index: index / 2})
	}
	sort.SliceStable(pairs, func(left, right int) bool {
		leftRank, leftKnown := rank[pairs[left].key.Value]
		rightRank, rightKnown := rank[pairs[right].key.Value]
		if leftKnown != rightKnown {
			return leftKnown
		}
		if leftKnown {
			return leftRank < rightRank
		}
		if pairs[left].key.Value != pairs[right].key.Value {
			return pairs[left].key.Value < pairs[right].key.Value
		}
		return pairs[left].index < pairs[right].index
	})
	node.Content = node.Content[:0]
	for _, item := range pairs {
		node.Content = append(node.Content, item.key, item.value)
	}
}

func orderMappingByOriginalLayout(root *yaml.Node, original []byte) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	var document yaml.Node
	if yaml.Unmarshal(original, &document) != nil || len(document.Content) == 0 {
		return
	}
	preferences := make([]string, 0, len(root.Content)/2)
	seen := make(map[string]bool)
	add := func(key string) {
		if !seen[key] {
			preferences = append(preferences, key)
			seen[key] = true
		}
	}
	sectionAliases := map[string]string{
		"database": "db", "logs": "log", "logging": "log", "rate_limit": "limit", "limits": "limit",
		"notifications": "notify", "pages": "page", "tokens": "token", "trusted_proxies": "proxy",
		"schedule": "scheduler", "email": "notify", "cors": "web", "csrf": "web", "title": "branding",
		"description": "branding", "lang": "i18n", "update_branch": "update",
	}
	for index := 0; index+1 < len(document.Content[0].Content); index += 2 {
		key, value := document.Content[0].Content[index].Value, document.Content[0].Content[index+1]
		if key != "server" {
			if alias, ok := sectionAliases[key]; ok {
				add(alias)
			} else {
				add(key)
			}
			continue
		}
		add("server")
		if value.Kind != yaml.MappingNode {
			continue
		}
		for childIndex := 0; childIndex+1 < len(value.Content); childIndex += 2 {
			child := value.Content[childIndex].Value
			if alias, ok := sectionAliases[child]; ok {
				add(alias)
			} else if child != "port" && child != "address" && child != "fqdn" && child != "mode" && child != "baseurl" && child != "api_version" && child != "daemonize" && child != "pid" && child != "pidfile" && child != "token" {
				add(child)
			}
		}
	}
	canonical := []string{"server", "config", "data", "cache", "db", "log", "output", "metrics", "ssl", "limit", "compression", "web", "security", "import", "restore", "proxy", "url_detection", "token", "notify", "contact", "scheduler", "maintenance", "backup", "cli", "update", "tor", "i2p", "geoip", "privacy", "compliance", "tracking", "third_party", "branding", "seo", "page", "i18n", "debug", "healthz"}
	for _, key := range canonical {
		add(key)
	}
	rank := make(map[string]int, len(preferences))
	for index, key := range preferences {
		rank[key] = index
	}
	type mappingPair struct {
		key, value *yaml.Node
		original   int
	}
	pairs := make([]mappingPair, 0, len(root.Content)/2)
	for index := 0; index+1 < len(root.Content); index += 2 {
		pairs = append(pairs, mappingPair{key: root.Content[index], value: root.Content[index+1], original: index / 2})
	}
	sort.SliceStable(pairs, func(left, right int) bool {
		leftRank, leftKnown := rank[pairs[left].key.Value]
		rightRank, rightKnown := rank[pairs[right].key.Value]
		if leftKnown != rightKnown {
			return leftKnown
		}
		if leftKnown {
			return leftRank < rightRank
		}
		return pairs[left].original < pairs[right].original
	})
	root.Content = root.Content[:0]
	for _, pair := range pairs {
		root.Content = append(root.Content, pair.key, pair.value)
	}
}

type canonicalSection struct{ canonical, internal string }

var canonicalServerSections = []canonicalSection{
	{canonical: "db", internal: "database"}, {canonical: "cache", internal: "cache"},
	{canonical: "log", internal: "logs"}, {canonical: "metrics", internal: "metrics"},
	{canonical: "ssl", internal: "ssl"}, {canonical: "compression", internal: "compression"},
	{canonical: "tor", internal: "tor"},
	{canonical: "i2p", internal: "i2p"}, {canonical: "scheduler", internal: "scheduler"},
	{canonical: "healthz", internal: "healthz"}, {canonical: "maintenance", internal: "maintenance"},
	{canonical: "tracking", internal: "tracking"}, {canonical: "backup", internal: "backup"},
	{canonical: "update", internal: "update"}, {canonical: "notify", internal: "notifications"},
	{canonical: "token", internal: "tokens"}, {canonical: "compliance", internal: "compliance"},
	{canonical: "proxy", internal: "trusted_proxies"},
	{canonical: "geoip", internal: "geoip"},
	{canonical: "page", internal: "pages"}, {canonical: "branding", internal: "branding"},
	{canonical: "seo", internal: "seo"}, {canonical: "i18n", internal: "i18n"},
	{canonical: "debug", internal: "debug"}, {canonical: "limit", internal: ""},
	{canonical: "import", internal: "import"}, {canonical: "restore", internal: "restore"},
	{canonical: "url_detection", internal: "url_detection"}, {canonical: "third_party", internal: "third_party"},
}

func mergeConfigMappings(destination, source *yaml.Node) {
	if destination == nil || source == nil || destination.Kind != yaml.MappingNode || source.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(source.Content); index += 2 {
		key, value := source.Content[index].Value, source.Content[index+1]
		if value.Tag == "!!null" {
			continue
		}
		if existing := mappingValue(destination, key); existing != nil && existing.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			mergeConfigMappings(existing, value)
			continue
		}
		setMappingEntryFromSource(destination, source.Content[index], value)
	}
}

func mergeConfigMappingsMissing(destination, source *yaml.Node) {
	if destination == nil || source == nil || destination.Kind != yaml.MappingNode || source.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(source.Content); index += 2 {
		key, value := source.Content[index].Value, source.Content[index+1]
		existing := mappingValue(destination, key)
		if existing == nil {
			setMappingEntryFromSource(destination, source.Content[index], value)
		} else if existing.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			mergeConfigMappingsMissing(existing, value)
		}
	}
}

func setMappingEntryFromSource(destination, sourceKey, sourceValue *yaml.Node) {
	if destination == nil || destination.Kind != yaml.MappingNode || sourceKey == nil || sourceValue == nil {
		return
	}
	if mappingValue(destination, sourceKey.Value) != nil {
		setMappingNode(destination, sourceKey.Value, cloneConfigNode(sourceValue))
		return
	}
	destination.Content = append(destination.Content, cloneConfigNode(sourceKey), cloneConfigNode(sourceValue))
}

func internalizeLimitSection(server, limit *yaml.Node) {
	rateLimits := ensureMapping(server, "rate_limit")
	requestLimits := ensureMapping(server, "limits")
	for index := 0; index+1 < len(limit.Content); index += 2 {
		key, value := limit.Content[index], limit.Content[index+1]
		if key.Value == "read" || key.Value == "write" || key.Value == "health" || key.Value == "strict" || key.Value == "auth_failures" || key.Value == "global_burst" {
			mergeConfigMappings(rateLimits, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{cloneConfigNode(key), cloneConfigNode(value)}})
		} else {
			requestLimits.Content = append(requestLimits.Content, cloneConfigNode(key), cloneConfigNode(value))
		}
	}
}

func translateLogKeys(node *yaml.Node, toCanonical bool) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		if value.Kind != yaml.MappingNode {
			continue
		}
		if toCanonical {
			for childIndex := 0; childIndex+1 < len(value.Content); childIndex += 2 {
				switch value.Content[childIndex].Value {
				case "format":
					value.Content[childIndex].Value = "type"
				case "filename":
					value.Content[childIndex].Value = "file"
				}
			}
		} else {
			for childIndex := 0; childIndex+1 < len(value.Content); childIndex += 2 {
				switch value.Content[childIndex].Value {
				case "type":
					value.Content[childIndex].Value = "format"
				case "file":
					value.Content[childIndex].Value = "filename"
				}
			}
		}
		_ = key
		translateLogKeys(value, toCanonical)
	}
}

func fallbackConfigFile(path string, invalid []byte, cause error) []byte {
	key := configFileCacheKey(path)
	digestInput := append([]byte(nil), invalid...)
	if len(digestInput) == 0 && cause != nil {
		digestInput = []byte(cause.Error())
	}
	digest := sha256.Sum256(digestInput)
	configFileCacheState.Lock()
	lastGood := append([]byte(nil), configFileCacheState.lastGood[key]...)
	if prior, logged := configFileCacheState.lastInvalidLog[key]; !logged || prior != digest {
		log.Printf("WARNING invalid configuration file %s; using its last valid content or built-in defaults", path)
		configFileCacheState.lastInvalidLog[key] = digest
	}
	configFileCacheState.Unlock()
	if lastGood != nil {
		return lastGood
	}
	return []byte("{}\n")
}

func cachedConfigFile(path string) []byte {
	key := configFileCacheKey(path)
	configFileCacheState.RLock()
	defer configFileCacheState.RUnlock()
	if data := configFileCacheState.lastGoodPrimary[key]; data != nil {
		return append([]byte(nil), data...)
	}
	return nil
}

func rememberPrimaryConfigFile(path string, data []byte) {
	var document yaml.Node
	if yaml.Unmarshal(data, &document) != nil {
		return
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	key := configFileCacheKey(path)
	configFileCacheState.Lock()
	configFileCacheState.lastGoodPrimary[key] = append([]byte(nil), data...)
	delete(configFileCacheState.lastInvalidPrimaryLog, key)
	configFileCacheState.Unlock()
}

func logInvalidPrimaryConfig(path string, data []byte, cause error) {
	digestInput := append([]byte(nil), data...)
	if len(digestInput) == 0 && cause != nil {
		digestInput = []byte(cause.Error())
	}
	digest := sha256.Sum256(digestInput)
	key := configFileCacheKey(path)
	configFileCacheState.Lock()
	if prior, logged := configFileCacheState.lastInvalidPrimaryLog[key]; !logged || prior != digest {
		log.Printf("WARNING invalid configuration file=%s: %v; using its last valid content or built-in defaults", filepath.Base(path), cause)
		configFileCacheState.lastInvalidPrimaryLog[key] = digest
	}
	configFileCacheState.Unlock()
}

func rememberConfigFile(path string, data []byte) {
	var document yaml.Node
	if yaml.Unmarshal(data, &document) != nil {
		return
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	key := configFileCacheKey(path)
	configFileCacheState.Lock()
	configFileCacheState.lastGood[key] = append([]byte(nil), data...)
	delete(configFileCacheState.lastInvalidLog, key)
	configFileCacheState.Unlock()
}

// RateLimitWindowConfig holds one endpoint class' sliding window settings.
type RateLimitWindowConfig struct {
	Requests int `yaml:"requests"`
	Window   int `yaml:"window"`
}

// RateLimitConfig holds the mandatory endpoint-class rate limits.
type RateLimitConfig struct {
	Read         RateLimitWindowConfig `yaml:"read"`
	Write        RateLimitWindowConfig `yaml:"write"`
	Health       RateLimitWindowConfig `yaml:"health"`
	Strict       RateLimitWindowConfig `yaml:"strict"`
	AuthFailures RateLimitWindowConfig `yaml:"auth_failures"`
	GlobalBurst  int                   `yaml:"global_burst"`

	// Requests and Window support legacy in-process callers. They are not
	// accepted as YAML keys and rate limiting cannot be disabled.
	Enabled  bool `yaml:"-"`
	Requests int  `yaml:"-"`
	Window   int  `yaml:"-"`
}

// RequestLimitsConfig holds HTTP request and connection timeout limits.
type RequestLimitsConfig struct {
	MaxBodySize       string `yaml:"max_body_size"`
	MaxActiveRequests int    `yaml:"max_active_requests,omitempty"`
	ReadTimeout       string `yaml:"read_timeout"`
	WriteTimeout      string `yaml:"write_timeout"`
	IdleTimeout       string `yaml:"idle_timeout"`
}

// MaxActiveRequestsValue returns the configured concurrency limit or its CPU-scaled default.
func (limits RequestLimitsConfig) MaxActiveRequestsValue() int {
	value := limits.MaxActiveRequests
	if value < 1 || value > 65536 {
		value = runtime.NumCPU() * 64
		if value < 32 {
			value = 32
		}
		if value > 4096 {
			value = 4096
		}
	}
	return value
}

// CompressionConfig controls optional HTTP response compression.
type CompressionConfig struct {
	Enabled bool     `yaml:"enabled"`
	Level   int      `yaml:"level"`
	Types   []string `yaml:"types"`
}

// DebugConfig holds diagnostics settings that are still gated by the runtime debug flag.
type DebugConfig struct {
	Pprof                *bool  `yaml:"pprof"`
	LogQueries           *bool  `yaml:"log_queries"`
	LogCache             *bool  `yaml:"log_cache"`
	LogBodies            *bool  `yaml:"log_bodies"`
	MaxBodyLogSize       string `yaml:"max_body_log_size"`
	BlockProfileRate     int    `yaml:"block_profile_rate"`
	MutexProfileFraction int    `yaml:"mutex_profile_fraction"`
	RuntimeEndpoints     *bool  `yaml:"runtime_endpoints"`
	blockProfileRateSet  bool
	mutexProfileRateSet  bool
}

func (settings *DebugConfig) UnmarshalYAML(node *yaml.Node) error {
	var wire struct {
		Pprof                *bool  `yaml:"pprof"`
		LogQueries           *bool  `yaml:"log_queries"`
		LogCache             *bool  `yaml:"log_cache"`
		LogBodies            *bool  `yaml:"log_bodies"`
		MaxBodyLogSize       string `yaml:"max_body_log_size"`
		BlockProfileRate     int    `yaml:"block_profile_rate"`
		MutexProfileFraction int    `yaml:"mutex_profile_fraction"`
		RuntimeEndpoints     *bool  `yaml:"runtime_endpoints"`
	}
	if err := node.Decode(&wire); err != nil {
		return err
	}
	settings.Pprof = wire.Pprof
	settings.LogQueries = wire.LogQueries
	settings.LogCache = wire.LogCache
	settings.LogBodies = wire.LogBodies
	settings.MaxBodyLogSize = wire.MaxBodyLogSize
	settings.BlockProfileRate = wire.BlockProfileRate
	settings.MutexProfileFraction = wire.MutexProfileFraction
	settings.RuntimeEndpoints = wire.RuntimeEndpoints
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == "block_profile_rate" {
			settings.blockProfileRateSet = true
		}
		if node.Content[index].Value == "mutex_profile_fraction" {
			settings.mutexProfileRateSet = true
		}
	}
	return nil
}

// IsPprofEnabled reports whether pprof routes are enabled when debug mode is active.
func (settings DebugConfig) IsPprofEnabled() bool { return settings.Pprof == nil || *settings.Pprof }

// IsRuntimeEndpointsEnabled reports whether expvar routes are enabled when debug mode is active.
func (settings DebugConfig) IsRuntimeEndpointsEnabled() bool {
	return settings.RuntimeEndpoints == nil || *settings.RuntimeEndpoints
}

// IsQueryLoggingEnabled reports whether SQL query logging is enabled when debug mode is active.
func (settings DebugConfig) IsQueryLoggingEnabled() bool {
	return settings.LogQueries == nil || *settings.LogQueries
}

// IsCacheLoggingEnabled reports whether cache operation logging is enabled when debug mode is active.
func (settings DebugConfig) IsCacheLoggingEnabled() bool {
	return settings.LogCache == nil || *settings.LogCache
}

// IsBodyLoggingEnabled reports whether bounded request and response body logging is enabled.
func (settings DebugConfig) IsBodyLoggingEnabled() bool {
	return settings.LogBodies != nil && *settings.LogBodies
}

// MaxBodyLogBytes returns the body logging limit, falling back to 10KB if needed.
func (settings DebugConfig) MaxBodyLogBytes() int64 {
	value, err := parseRequestBodySize(settings.MaxBodyLogSize)
	if err != nil {
		value, _ = parseRequestBodySize("10KB")
	}
	return value
}

// MaxBodyBytes returns the configured body limit, falling back to the default
// for values created outside LoadConfig.
func (limits RequestLimitsConfig) MaxBodyBytes() int64 {
	value, err := parseRequestBodySize(limits.MaxBodySize)
	if err != nil {
		value, _ = parseRequestBodySize("10MB")
	}
	return value
}

// ReadTimeoutDuration returns the configured read timeout or its default.
func (limits RequestLimitsConfig) ReadTimeoutDuration() time.Duration {
	return requestTimeout(limits.ReadTimeout, 30*time.Second)
}

// WriteTimeoutDuration returns the configured write timeout or its default.
func (limits RequestLimitsConfig) WriteTimeoutDuration() time.Duration {
	return requestTimeout(limits.WriteTimeout, 30*time.Second)
}

// IdleTimeoutDuration returns the configured idle timeout or its default.
func (limits RequestLimitsConfig) IdleTimeoutDuration() time.Duration {
	return requestTimeout(limits.IdleTimeout, 120*time.Second)
}

func requestTimeout(value string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func validateCSRFConfig(settings *CSRFConfig) error {
	if settings == nil {
		return fmt.Errorf("CSRF configuration is unavailable")
	}
	secure := strings.ToLower(strings.TrimSpace(settings.Secure))
	if secure == "" {
		secure = "auto"
	}
	if secure != "auto" && secure != "true" && secure != "false" {
		return fmt.Errorf("web.csrf.secure must be auto, true or false")
	}
	settings.Secure = secure
	for _, pattern := range settings.ExemptPaths {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" || !strings.HasPrefix(pattern, "/") || strings.HasPrefix(strings.ToLower(pattern), "/api") || strings.Contains(pattern, "..") {
			return fmt.Errorf("web.csrf.exempt_paths must contain frontend URL paths")
		}
		if _, err := path.Match(pattern, "/csrf-validation-probe"); err != nil {
			return fmt.Errorf("invalid web.csrf.exempt_paths pattern %q", pattern)
		}
	}
	return nil
}

func parseRequestBodySize(value string) (int64, error) {
	match := regexp.MustCompile(`(?i)^([0-9]+)\s*(b|kb|mb|gb|kib|mib|gib)?$`).FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 3 || match[2] == "" {
		return 0, fmt.Errorf("body size must include a positive unit")
	}
	number, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("body size must be positive")
	}
	factor := int64(1)
	switch strings.ToLower(match[2]) {
	case "kb":
		factor = 1000
	case "mb":
		factor = 1000 * 1000
	case "gb":
		factor = 1000 * 1000 * 1000
	case "kib":
		factor = 1024
	case "mib":
		factor = 1024 * 1024
	case "gib":
		factor = 1024 * 1024 * 1024
	}
	if number > math.MaxInt64/factor {
		return 0, fmt.Errorf("body size is too large")
	}
	return number * factor, nil
}

// LogsConfig holds logging configuration
type LogsConfig struct {
	Dir          string            `yaml:"dir"`
	Level        string            `yaml:"level"`
	LevelSet     bool              `yaml:"-"`
	FollowMode   bool              `yaml:"-"`
	Access       string            `yaml:"-"`
	Server       string            `yaml:"-"`
	Defaults     LogDefaultsConfig `yaml:"-"`
	AccessPolicy LogKindConfig     `yaml:"-"`
	ServerPolicy LogKindConfig     `yaml:"-"`
	Error        LogKindConfig     `yaml:"-"`
	Audit        LogKindConfig     `yaml:"-"`
	Security     LogKindConfig     `yaml:"-"`
	Debug        LogKindConfig     `yaml:"-"`
	Syslog       SyslogConfig      `yaml:"syslog"`
}

// SyslogConfig configures asynchronous remote RFC 5424 delivery.
type SyslogConfig struct {
	Enabled       bool   `yaml:"enabled"`
	ForwardDebug  bool   `yaml:"forward_debug"`
	Address       string `yaml:"address"`
	Transport     string `yaml:"transport"`
	AppName       string `yaml:"app_name"`
	Facility      string `yaml:"facility"`
	TLSVerifyPeer *bool  `yaml:"tls_verify_peer"`
	TLSCAFile     string `yaml:"tls_ca_file"`
	TLSClientCert string `yaml:"tls_client_cert_file"`
	TLSClientKey  string `yaml:"tls_client_key_file"`
}

// LogDefaultsConfig supplies rotation and retention defaults for log kinds.
type LogDefaultsConfig struct {
	Custom string `yaml:"custom"`
	Rotate string `yaml:"rotate"`
	Keep   string `yaml:"keep"`
}

// LogKindConfig describes the format and rotation policy for one log kind.
type LogKindConfig struct {
	Enabled          *bool           `yaml:"enabled,omitempty"`
	Format           string          `yaml:"format,omitempty"`
	Custom           string          `yaml:"custom,omitempty"`
	Rotate           string          `yaml:"rotate,omitempty"`
	Keep             string          `yaml:"keep,omitempty"`
	Compress         bool            `yaml:"compress,omitempty"`
	Events           map[string]bool `yaml:"events,omitempty"`
	Filename         string          `yaml:"-"`
	Group            string          `yaml:"group,omitempty"`
	IncludeUserAgent *bool           `yaml:"include_user_agent,omitempty"`
	GroupRestricted  bool            `yaml:"-"`
}

// DiskLowConfig controls disk space alert checks and reminder frequency.
type DiskLowConfig struct {
	Enabled          bool   `yaml:"enabled"`
	ThresholdPercent int    `yaml:"threshold_percent"`
	Repeat           string `yaml:"repeat"`
}

// UnmarshalYAML accepts both the legacy filename scalar and the current
// per-kind mapping for access and server logs.
func (cfg *LogsConfig) UnmarshalYAML(node *yaml.Node) error {
	var wire struct {
		Dir      string            `yaml:"dir"`
		Level    string            `yaml:"level"`
		Defaults LogDefaultsConfig `yaml:"defaults"`
		Access   yaml.Node         `yaml:"access"`
		Server   yaml.Node         `yaml:"server"`
		Error    LogKindConfig     `yaml:"error"`
		Audit    yaml.Node         `yaml:"audit"`
		Security LogKindConfig     `yaml:"security"`
		Debug    LogKindConfig     `yaml:"debug"`
		Syslog   SyslogConfig      `yaml:"syslog"`
	}
	if err := node.Decode(&wire); err != nil {
		return err
	}
	cfg.Dir = wire.Dir
	cfg.Level = wire.Level
	cfg.LevelSet = false
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == "level" {
			cfg.LevelSet = true
			break
		}
	}
	cfg.FollowMode = strings.TrimSpace(wire.Level) == ""
	cfg.Defaults = wire.Defaults
	cfg.Access, cfg.Server = "access.log", "server.log"
	if err := decodeLogKind(&wire.Access, &cfg.Access, &cfg.AccessPolicy); err != nil {
		return fmt.Errorf("decode server.logs.access: %w", err)
	}
	if err := decodeLogKind(&wire.Server, &cfg.Server, &cfg.ServerPolicy); err != nil {
		return fmt.Errorf("decode server.logs.server: %w", err)
	}
	cfg.Error, cfg.Security, cfg.Debug = wire.Error, wire.Security, wire.Debug
	if err := decodeLogKind(&wire.Audit, nil, &cfg.Audit); err != nil {
		return fmt.Errorf("decode server.logs.audit: %w", err)
	}
	cfg.Syslog = wire.Syslog
	return nil
}

func decodeLogKind(node *yaml.Node, filename *string, policy *LogKindConfig) error {
	if node == nil || node.Kind == 0 {
		return nil
	}
	if node.Kind == yaml.ScalarNode {
		if filename != nil {
			*filename = node.Value
		}
		return nil
	}
	var wire struct {
		Enabled          *bool           `yaml:"enabled"`
		Format           string          `yaml:"format"`
		Custom           string          `yaml:"custom"`
		Rotate           string          `yaml:"rotate"`
		Keep             string          `yaml:"keep"`
		Compress         bool            `yaml:"compress"`
		Events           map[string]bool `yaml:"events"`
		Filename         string          `yaml:"filename"`
		Group            yaml.Node       `yaml:"group"`
		IncludeUserAgent *bool           `yaml:"include_user_agent"`
	}
	if err := node.Decode(&wire); err != nil {
		return err
	}
	group := ""
	if filename == nil && wire.Group.Kind != 0 {
		if wire.Group.Kind == yaml.ScalarNode && wire.Group.Tag == "!!str" {
			candidate := strings.TrimSpace(wire.Group.Value)
			if wire.Group.Value == "" || validAuditGroupName(candidate) {
				group = candidate
			} else {
				invalidAuditGroupWarning.Do(func() {
					log.Printf("Warning: invalid log.audit.group; using default empty group")
				})
			}
		} else {
			invalidAuditGroupWarning.Do(func() {
				log.Printf("Warning: invalid log.audit.group; using default empty group")
			})
		}
	}
	*policy = LogKindConfig{
		Enabled: wire.Enabled, Format: wire.Format, Custom: wire.Custom,
		Rotate: wire.Rotate, Keep: wire.Keep, Compress: wire.Compress, Events: wire.Events, Filename: wire.Filename, Group: group,
		IncludeUserAgent: wire.IncludeUserAgent,
	}
	if wire.Filename != "" && filename != nil {
		*filename = wire.Filename
	}
	return nil
}

// MarshalYAML writes the current mapping format while preserving custom legacy
// access/server filenames through the optional filename field.
func (cfg LogsConfig) MarshalYAML() (any, error) {
	defaults := cfg.Defaults
	if defaults.Rotate == "" {
		defaults.Rotate = "weekly,50MB"
	}
	if defaults.Keep == "" {
		defaults.Keep = "none"
	}
	if cfg.Access == "" {
		cfg.Access = "access.log"
	}
	if cfg.Server == "" {
		cfg.Server = "server.log"
	}
	return map[string]any{
		"dir":      cfg.Dir,
		"level":    cfg.Level,
		"defaults": defaults,
		"access":   marshalLogKind(cfg.Access, "access.log", effectiveLogKind(cfg, "access")),
		"server":   marshalLogKind(cfg.Server, "server.log", effectiveLogKind(cfg, "server")),
		"error":    marshalLogKind("", "error.log", effectiveLogKind(cfg, "error")),
		"audit":    marshalLogKind("", "audit.log", effectiveLogKind(cfg, "audit")),
		"security": marshalLogKind("", "security.log", effectiveLogKind(cfg, "security")),
		"debug":    marshalLogKind("", "debug.log", effectiveLogKind(cfg, "debug")),
		"syslog":   cfg.Syslog,
	}, nil
}

func marshalLogKind(filename, defaultFilename string, policy LogKindConfig) map[string]any {
	values := map[string]any{}
	if policy.Enabled != nil {
		values["enabled"] = *policy.Enabled
	}
	if policy.Format != "" {
		values["format"] = policy.Format
	}
	if policy.Custom != "" {
		values["custom"] = policy.Custom
	}
	if policy.Rotate != "" {
		values["rotate"] = policy.Rotate
	}
	if policy.Keep != "" {
		values["keep"] = policy.Keep
	}
	if policy.Compress {
		values["compress"] = true
	}
	if policy.Events != nil {
		values["events"] = policy.Events
	}
	if policy.Filename != "" {
		filename = policy.Filename
	}
	if policy.Group != "" {
		values["group"] = policy.Group
	}
	if policy.IncludeUserAgent != nil {
		values["include_user_agent"] = *policy.IncludeUserAgent
	}
	if filename != "" && filename != defaultFilename {
		values["filename"] = filename
	}
	return values
}

// Effective returns one log kind's policy merged over configured defaults and
// the built-in values defined for each kind.
func (cfg LogsConfig) Effective(kind string) LogKindConfig {
	return effectiveLogKind(cfg, kind)
}

func effectiveLogKind(cfg LogsConfig, kind string) LogKindConfig {
	defaults := cfg.Defaults
	if defaults.Rotate == "" {
		defaults.Rotate = "weekly,50MB"
	}
	if defaults.Keep == "" {
		defaults.Keep = "none"
	}
	policy := LogKindConfig{Rotate: defaults.Rotate, Keep: defaults.Keep, Custom: defaults.Custom}
	if kind == "debug" {
		enabled := false
		policy.Enabled = &enabled
	} else {
		enabled := true
		policy.Enabled = &enabled
	}
	switch kind {
	case "access":
		policy.Format, policy.Rotate, policy.Filename = "apache", "monthly", cfg.Access
		policy = mergeLogKind(policy, cfg.AccessPolicy)
	case "server":
		policy.Format, policy.Filename = "text", cfg.Server
		policy = mergeLogKind(policy, cfg.ServerPolicy)
	case "error":
		policy.Format = "text"
		policy = mergeLogKind(policy, cfg.Error)
	case "audit":
		policy.Format, policy.Rotate = "json", "daily"
		includeUserAgent := true
		policy.IncludeUserAgent = &includeUserAgent
		policy = mergeLogKind(policy, cfg.Audit)
	case "security":
		policy.Format = "fail2ban"
		policy = mergeLogKind(policy, cfg.Security)
	case "debug":
		policy.Format = "text"
		policy = mergeLogKind(policy, cfg.Debug)
	}
	policy.GroupRestricted = strings.TrimSpace(cfg.Audit.Group) != ""
	return policy
}

func mergeLogKind(base, override LogKindConfig) LogKindConfig {
	if override.Enabled != nil {
		base.Enabled = override.Enabled
	}
	if override.Format != "" {
		base.Format = override.Format
	}
	if override.Custom != "" {
		base.Custom = override.Custom
	}
	if override.Rotate != "" {
		base.Rotate = override.Rotate
	}
	if override.Keep != "" {
		base.Keep = override.Keep
	}
	if override.Compress {
		base.Compress = true
	}
	if override.Events != nil {
		base.Events = override.Events
	}
	if override.Filename != "" {
		base.Filename = override.Filename
	}
	if override.Group != "" {
		base.Group = override.Group
	}
	if override.IncludeUserAgent != nil {
		base.IncludeUserAgent = override.IncludeUserAgent
	}
	return base
}

// LetsEncryptConfig holds Let's Encrypt settings
type LetsEncryptConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Email          string            `yaml:"email"`
	Challenge      string            `yaml:"challenge"`
	Staging        bool              `yaml:"staging"`
	DNSProvider    string            `yaml:"dns_provider"`
	DNSCredentials map[string]string `yaml:"dns_credentials"`
}

// SSLConfig holds SSL/TLS settings
type SSLConfig struct {
	Enabled     bool              `yaml:"enabled"`
	Cert        string            `yaml:"cert"`
	Key         string            `yaml:"key"`
	MinVersion  string            `yaml:"min_version"`
	LetsEncrypt LetsEncryptConfig `yaml:"letsencrypt"`
}

// ScheduleConfig holds scheduler settings
type ScheduleConfig struct {
	Timezone      string                         `yaml:"timezone"`
	CatchUpWindow string                         `yaml:"catch_up_window"`
	Tasks         map[string]SchedulerTaskConfig `yaml:"-"`
}

func (configuration *ScheduleConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("scheduler configuration must be a mapping")
	}
	configuration.Tasks = make(map[string]SchedulerTaskConfig)
	for index := 0; index+1 < len(node.Content); index += 2 {
		name, value := node.Content[index].Value, node.Content[index+1]
		switch name {
		case "timezone":
			if err := value.Decode(&configuration.Timezone); err != nil {
				return err
			}
		case "catch_up_window":
			if err := value.Decode(&configuration.CatchUpWindow); err != nil {
				return err
			}
		case "tasks":
			var legacyTasks map[string]SchedulerTaskConfig
			if err := value.Decode(&legacyTasks); err != nil {
				return err
			}
			for taskName, task := range legacyTasks {
				configuration.Tasks[taskName] = task
			}
		default:
			var task SchedulerTaskConfig
			if err := value.Decode(&task); err != nil {
				return err
			}
			configuration.Tasks[name] = task
		}
	}
	return nil
}

func (configuration ScheduleConfig) MarshalYAML() (any, error) {
	result := make(map[string]any, len(configuration.Tasks)+2)
	if configuration.Timezone != "" {
		result["timezone"] = configuration.Timezone
	}
	if configuration.CatchUpWindow != "" {
		result["catch_up_window"] = configuration.CatchUpWindow
	}
	for name, task := range configuration.Tasks {
		result[name] = task
	}
	return result, nil
}

type SchedulerTaskConfig struct {
	Schedule    string `yaml:"schedule"`
	Enabled     *bool  `yaml:"enabled"`
	RetryOnFail *bool  `yaml:"retry_on_fail"`
	RetryDelay  string `yaml:"retry_delay"`
	Timeout     string `yaml:"timeout"`
}

func (task SchedulerTaskConfig) IsEnabled(defaultValue bool) bool {
	if task.Enabled == nil {
		return defaultValue
	}
	return *task.Enabled
}

func (task SchedulerTaskConfig) RetryEnabled(defaultValue bool) bool {
	if task.RetryOnFail == nil {
		return defaultValue
	}
	return *task.RetryOnFail
}

// MetricsConfig holds metrics/Prometheus settings
type MetricsConfig struct {
	Enabled         bool              `yaml:"enabled"`
	Root            MetricsRootConfig `yaml:"root"`
	Auth            MetricsAuthConfig `yaml:"auth"`
	TokenCreated    map[string]bool   `yaml:"-"`
	IncludeSystem   bool              `yaml:"include_system"`
	IncludeRuntime  bool              `yaml:"include_runtime"`
	Loki            MetricsLokiConfig `yaml:"loki"`
	DurationBuckets []float64         `yaml:"duration_buckets"`
	SizeBuckets     []float64         `yaml:"size_buckets"`
}

type MetricsRootConfig struct {
	Enabled *bool `yaml:"enabled"`
}

type HealthzConfig struct {
	Root HealthzRootConfig `yaml:"root"`
}

type HealthzRootConfig struct {
	Enabled bool `yaml:"enabled"`
}

func (root MetricsRootConfig) IsEnabled() bool {
	return root.Enabled == nil || *root.Enabled
}

type MetricsAuthConfig struct {
	AllowUnauthenticated bool              `yaml:"allow_unauthenticated"`
	Tokens               map[string]string `yaml:"tokens"`
}

type MetricsLokiConfig struct {
	Enabled     bool                   `yaml:"enabled"`
	URL         string                 `yaml:"url"`
	Debug       bool                   `yaml:"debug"`
	Tenant      string                 `yaml:"tenant"`
	Environment string                 `yaml:"environment"`
	Username    string                 `yaml:"username,omitempty"`
	Password    string                 `yaml:"password,omitempty"`
	Token       MetricsLokiTokenConfig `yaml:"token"`
}

type MetricsLokiTokenConfig struct {
	Push string `yaml:"push,omitempty"`
	Pull string `yaml:"pull,omitempty"`
}

type MaintenanceConfig struct {
	Enabled     bool                     `yaml:"enabled"`
	SelfHealing SelfHealingConfig        `yaml:"self_healing"`
	Cleanup     MaintenanceCleanupConfig `yaml:"cleanup"`
	Notify      MaintenanceNotifyConfig  `yaml:"notify"`
}

type MaintenanceNotifyConfig struct {
	OnEnter bool `yaml:"on_enter"`
	OnExit  bool `yaml:"on_exit"`
}

// SelfHealingConfig controls retry pacing; self-healing has no enabled switch.
type SelfHealingConfig struct {
	RetryInterval string `yaml:"retry_interval"`
	MaxAttempts   int    `yaml:"max_attempts"`
}

// MaintenanceCleanupConfig defines disk-pressure cleanup thresholds.
type MaintenanceCleanupConfig struct {
	DiskThreshold    int `yaml:"disk_threshold"`
	LogRetentionDays int `yaml:"log_retention_days"`
}

type BackupConfig struct {
	Dir                       string                `yaml:"dir"`
	EncryptionPassword        string                `yaml:"-"`
	EncryptionPasswordCreated bool                  `yaml:"-"`
	Retention                 BackupRetentionConfig `yaml:"retention"`
}

// UnmarshalYAML accepts the canonical nested backup password and the legacy flat key.
func (settings *BackupConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("backup settings must be a mapping")
	}
	candidate := *settings
	seen := make(map[string]bool, len(node.Content)/2)
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index].Value, node.Content[index+1]
		if seen[key] {
			return fmt.Errorf("duplicate backup setting %q", key)
		}
		seen[key] = true
		switch key {
		case "dir":
			if err := value.Decode(&candidate.Dir); err != nil {
				return fmt.Errorf("backup.dir must be a string")
			}
		case "encryption_password":
			if value.Tag != "!!null" {
				if err := value.Decode(&candidate.EncryptionPassword); err != nil {
					return fmt.Errorf("backup.encryption.password must be a string")
				}
			}
		case "encryption":
			if value.Tag == "!!null" {
				continue
			}
			if value.Kind != yaml.MappingNode {
				return fmt.Errorf("backup.encryption must be a mapping")
			}
			seenEncryption := false
			for child := 0; child+1 < len(value.Content); child += 2 {
				name, password := value.Content[child].Value, value.Content[child+1]
				if name == "enabled" {
					continue
				}
				if name != "password" {
					return fmt.Errorf("unknown backup.encryption setting %q", name)
				}
				if seenEncryption {
					return fmt.Errorf("duplicate backup.encryption.password setting")
				}
				seenEncryption = true
				if password.Tag != "!!null" {
					if err := password.Decode(&candidate.EncryptionPassword); err != nil {
						return fmt.Errorf("backup.encryption.password must be a string")
					}
				}
			}
		case "retention":
			if value.Tag != "!!null" {
				if err := value.Decode(&candidate.Retention); err != nil {
					return fmt.Errorf("backup.retention must be a mapping")
				}
			}
		default:
			return fmt.Errorf("unknown backup setting %q", key)
		}
	}
	*settings = candidate
	return nil
}

// MarshalYAML writes only the canonical nested backup encryption key.
func (settings BackupConfig) MarshalYAML() (any, error) {
	type encryptionConfig struct {
		Password string `yaml:"password,omitempty"`
	}
	var encryption *encryptionConfig
	if settings.EncryptionPassword != "" {
		encryption = &encryptionConfig{Password: settings.EncryptionPassword}
	}
	return struct {
		Dir        string                `yaml:"dir"`
		Encryption *encryptionConfig     `yaml:"encryption,omitempty"`
		Retention  BackupRetentionConfig `yaml:"retention"`
	}{
		Dir:        settings.Dir,
		Encryption: encryption,
		Retention:  settings.Retention,
	}, nil
}

// EncryptionEnabled reports the read-only state derived from the configured password.
func (settings BackupConfig) EncryptionEnabled() bool {
	return settings.EncryptionPassword != ""
}

type BackupRetentionConfig struct {
	MaxBackups   int    `yaml:"max_backups"`
	KeepWeekly   int    `yaml:"keep_weekly"`
	KeepMonthly  int    `yaml:"keep_monthly"`
	KeepYearly   int    `yaml:"keep_yearly"`
	MaxTotalSize string `yaml:"max_total_size"`
}

type RestoreConfig struct {
	MaxArchiveSize  string `yaml:"max_archive_size"`
	MaxExpandedSize string `yaml:"max_expanded_size"`
	MaxFiles        int    `yaml:"max_files"`
	MaxPathLength   int    `yaml:"max_path_length"`
}

// EmailSMTPConfig describes one SMTP relay. Password is stored only in secrets.yml.
type EmailSMTPConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password,omitempty"`
	TLS      string `yaml:"tls"`
}

type EmailFromConfig struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

// EmailNotificationsConfig holds SMTP settings and runtime readiness.
type EmailNotificationsConfig struct {
	SMTP     EmailSMTPConfig `yaml:"smtp"`
	From     EmailFromConfig `yaml:"from"`
	Events   map[string]bool `yaml:"events"`
	ReplyTo  string          `yaml:"reply_to,omitempty"`
	Enabled  bool            `yaml:"-"`
	LegacyOn bool            `yaml:"-"`
}

// UnmarshalYAML accepts the previous boolean form while the canonical form is an object.
func (cfg *EmailNotificationsConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var enabled bool
		if err := node.Decode(&enabled); err != nil {
			return err
		}
		cfg.LegacyOn = enabled
		return nil
	}
	type emailAlias EmailNotificationsConfig
	var decoded emailAlias
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*cfg = EmailNotificationsConfig(decoded)
	return nil
}

// NotificationsConfig holds notification settings
type NotificationsConfig struct {
	Enabled       bool                     `yaml:"enabled"`
	WebUI         WebUINotificationsConfig `yaml:"webui"`
	Email         EmailNotificationsConfig `yaml:"email"`
	DiskLow       DiskLowConfig            `yaml:"disk_low"`
	DatabaseError DatabaseErrorConfig      `yaml:"database_error"`
	Bell          bool                     `yaml:"bell"`
}

// WebUINotificationsConfig controls visitor-facing toast presentation.
type WebUINotificationsConfig struct {
	Position        string `yaml:"position"`
	Duration        int    `yaml:"duration"`
	WarningDuration int    `yaml:"warning_duration"`
	durationSet     bool
	warningSet      bool
}

func (settings *WebUINotificationsConfig) UnmarshalYAML(node *yaml.Node) error {
	var wire struct {
		Position        string `yaml:"position"`
		Duration        int    `yaml:"duration"`
		WarningDuration int    `yaml:"warning_duration"`
	}
	if err := node.Decode(&wire); err != nil {
		return err
	}
	settings.Position = wire.Position
	settings.Duration = wire.Duration
	settings.WarningDuration = wire.WarningDuration
	for index := 0; index+1 < len(node.Content); index += 2 {
		switch node.Content[index].Value {
		case "duration":
			settings.durationSet = true
		case "warning_duration":
			settings.warningSet = true
		}
	}
	return nil
}

// DatabaseErrorConfig controls failure alerts from the scheduled database probe.
type DatabaseErrorConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Failures int    `yaml:"failures"`
	Repeat   string `yaml:"repeat"`
}

// DatabasePoolConfig controls connection limits for the persistent state store.
type DatabasePoolConfig struct {
	MaxOpen     int    `yaml:"max_open"`
	MaxIdle     int    `yaml:"max_idle"`
	MaxLifetime string `yaml:"max_lifetime"`
	MaxIdleTime string `yaml:"max_idle_time"`
}

// DatabaseCacheConfig describes the local SQLite mirror settings for a remote database.
type DatabaseCacheConfig struct {
	Path         string `yaml:"path"`
	SyncInterval string `yaml:"sync_interval"`
	MaxAge       string `yaml:"max_age"`
}

// DatabaseConfig selects the persistent database and its connection pool.
type DatabaseConfig struct {
	Driver          string              `yaml:"driver"`
	URL             string              `yaml:"url"`
	Host            string              `yaml:"host"`
	Port            string              `yaml:"port"`
	Name            string              `yaml:"name"`
	Username        string              `yaml:"username"`
	Password        string              `yaml:"-"`
	SSLMode         string              `yaml:"sslmode"`
	Token           string              `yaml:"token,omitempty"`
	ConnectionError string              `yaml:"-"`
	Pool            DatabasePoolConfig  `yaml:"pool"`
	Cache           DatabaseCacheConfig `yaml:"cache"`
}

type SecurityConfig struct {
	EncryptionKey        string                `yaml:"encryption_key,omitempty"`
	EncryptionKeyVersion int                   `yaml:"encryption_key_version,omitempty"`
	EncryptionKeyCreated bool                  `yaml:"-"`
	Reports              SecurityReportsConfig `yaml:"reports"`
	Blocklists           BlocklistsConfig      `yaml:"blocklists"`
	Allowlist            []SecurityIPEntry     `yaml:"allowlist"`
	BlockedIPs           []SecurityIPEntry     `yaml:"blocked_ips"`
	AbuseDetection       AbuseDetectionConfig  `yaml:"abuse_detection"`
}

// AbuseDetectionConfig controls automatic request-flood responses.
type AbuseDetectionConfig struct {
	RequestFlood RequestFloodConfig `yaml:"request_flood"`
	AutoBlockIP  *bool              `yaml:"auto_block_ip"`
	AutoAlert    *bool              `yaml:"auto_alert"`
}

// RequestFloodConfig defines the per-IP flood window and temporary block duration.
type RequestFloodConfig struct {
	Multiplier    int    `yaml:"multiplier"`
	Window        string `yaml:"window"`
	BlockDuration string `yaml:"block_duration"`
}

// BlocklistsConfig defines the source list and enforcement policy.
type BlocklistsConfig struct {
	Enabled       bool                    `yaml:"enabled"`
	AutoUpdate    bool                    `yaml:"auto_update"`
	Action        string                  `yaml:"action"`
	RejectMessage string                  `yaml:"reject_message"`
	LogBlocked    bool                    `yaml:"log_blocked"`
	ExtraSources  []BlocklistSourceConfig `yaml:"extra_sources"`
}

// BlocklistSourceConfig describes one operator-managed source.
type BlocklistSourceConfig struct {
	ID      string `yaml:"id"`
	Type    string `yaml:"type"`
	URL     string `yaml:"url"`
	Enabled *bool  `yaml:"enabled,omitempty"`
}

type SecurityReportsConfig struct {
	RetentionDays int `yaml:"retention_days"`
}

type SecurityIPEntry struct {
	CIDR        string `yaml:"cidr"`
	Description string `yaml:"description,omitempty"`
	Reason      string `yaml:"reason,omitempty"`
}

type TokensConfig struct {
	MaxLinked     int    `yaml:"max_linked"`
	CookieMaxAge  string `yaml:"cookie_max_age"`
	IdlePurgeDays int    `yaml:"idle_purge_days"`
}

// ComplianceConfig enables standards individually; every standard is disabled by default.
type ComplianceConfig struct {
	GDPR     bool `yaml:"gdpr"`
	CCPA     bool `yaml:"ccpa"`
	HIPAA    bool `yaml:"hipaa"`
	SOC2     bool `yaml:"soc2"`
	PCIDSS   bool `yaml:"pci_dss"`
	ISO27001 bool `yaml:"iso27001"`
	FedRAMP  bool `yaml:"fedramp"`
	LGPD     bool `yaml:"lgpd"`
	PIPEDA   bool `yaml:"pipeda"`
	APPI     bool `yaml:"appi"`
	PDPA     bool `yaml:"pdpa"`
}

type TrustedProxiesConfig struct {
	Additional     []string `yaml:"additional"`
	ClientIPHeader string   `yaml:"client_ip_header"`
}

type CORSConfig struct {
	AllowedOrigins []string `yaml:"allowed_origins"`
}

// CSRFConfig controls frontend-only CSRF validation. Token length and field
// names remain fixed by the security contract.
type CSRFConfig struct {
	Enabled     *bool    `yaml:"enabled"`
	Secure      string   `yaml:"secure"`
	ExemptPaths []string `yaml:"exempt_paths"`
}

func (settings *CSRFConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("web.csrf must be a mapping")
	}
	var decoded struct {
		Enabled     *bool     `yaml:"enabled"`
		Secure      yaml.Node `yaml:"secure"`
		ExemptPaths *[]string `yaml:"exempt_paths"`
	}
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	seen := make(map[string]bool, len(node.Content)/2)
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index].Value
		if seen[key] {
			return fmt.Errorf("duplicate web.csrf setting %q", key)
		}
		seen[key] = true
		switch key {
		case "enabled", "secure", "exempt_paths":
		default:
			return fmt.Errorf("unknown web.csrf setting %q", key)
		}
	}
	if decoded.Enabled != nil {
		settings.Enabled = decoded.Enabled
	}
	if decoded.Secure.Kind != 0 {
		switch decoded.Secure.Tag {
		case "!!bool":
			if decoded.Secure.Value != "true" && decoded.Secure.Value != "false" {
				return fmt.Errorf("web.csrf.secure must be auto, true or false")
			}
			settings.Secure = decoded.Secure.Value
		case "!!str":
			settings.Secure = decoded.Secure.Value
		default:
			return fmt.Errorf("web.csrf.secure must be auto, true or false")
		}
	}
	if decoded.ExemptPaths != nil {
		settings.ExemptPaths = append([]string(nil), (*decoded.ExemptPaths)...)
	}
	return nil
}

type WebSecurityConfig struct {
	ReportURL     string   `yaml:"report_url"`
	Contact       string   `yaml:"contact"`
	PublishPGPKey *bool    `yaml:"publish_pgp_key"`
	Expires       string   `yaml:"expires"`
	Policy        string   `yaml:"policy"`
	Keyservers    []string `yaml:"keyservers"`
}

type ContactRoleConfig struct {
	Email                 string            `yaml:"email"`
	Webhooks              map[string]string `yaml:"-" json:"-"`
	WebhookSecrets        map[string]string `yaml:"-" json:"-"`
	WebhookSecretsCreated map[string]bool   `yaml:"-" json:"-"`
	WebhookTelegram       string            `yaml:"webhooks_telegram,omitempty" json:"-"`
	WebhookDiscord        string            `yaml:"webhooks_discord,omitempty" json:"-"`
	WebhookSlack          string            `yaml:"webhooks_slack,omitempty" json:"-"`
	WebhookGeneric        string            `yaml:"webhooks_generic,omitempty" json:"-"`
}

type ContactWebhookEndpoint struct {
	Transport string
	URL       string
	Secret    string
}

// UnmarshalYAML accepts only the supported contact webhook transports while
// separating webhook URLs from signing secrets and merging drop-in values.
func (role *ContactRoleConfig) UnmarshalYAML(node *yaml.Node) error {
	var decoded struct {
		Email           *string `yaml:"email"`
		WebhookTelegram *string `yaml:"webhooks_telegram"`
		WebhookDiscord  *string `yaml:"webhooks_discord"`
		WebhookSlack    *string `yaml:"webhooks_slack"`
		WebhookGeneric  *string `yaml:"webhooks_generic"`
	}
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	if decoded.Email != nil {
		role.Email = *decoded.Email
	}
	if role.Webhooks == nil {
		role.Webhooks = make(map[string]string)
	}
	if role.WebhookSecrets == nil {
		role.WebhookSecrets = make(map[string]string)
	}
	for _, webhook := range []struct {
		name  string
		value *string
		field *string
	}{{"telegram", decoded.WebhookTelegram, &role.WebhookTelegram}, {"discord", decoded.WebhookDiscord, &role.WebhookDiscord}, {"slack", decoded.WebhookSlack, &role.WebhookSlack}, {"generic", decoded.WebhookGeneric, &role.WebhookGeneric}} {
		if webhook.value != nil {
			role.Webhooks[webhook.name] = *webhook.value
			*webhook.field = *webhook.value
		}
	}
	return nil
}

func (role ContactRoleConfig) MarshalYAML() (any, error) {
	return struct {
		Email           string `yaml:"email,omitempty"`
		WebhookTelegram string `yaml:"webhooks_telegram,omitempty"`
		WebhookDiscord  string `yaml:"webhooks_discord,omitempty"`
		WebhookSlack    string `yaml:"webhooks_slack,omitempty"`
		WebhookGeneric  string `yaml:"webhooks_generic,omitempty"`
	}{
		Email:           role.Email,
		WebhookTelegram: role.Webhooks["telegram"],
		WebhookDiscord:  role.Webhooks["discord"],
		WebhookSlack:    role.Webhooks["slack"],
		WebhookGeneric:  role.Webhooks["generic"],
	}, nil
}

type ContactConfig struct {
	Admin    ContactRoleConfig `yaml:"admin"`
	Security ContactRoleConfig `yaml:"security"`
	General  ContactRoleConfig `yaml:"general"`
	DPO      struct {
		Name  string `yaml:"name"`
		Email string `yaml:"email"`
	} `yaml:"dpo"`
	Abuse ContactRoleConfig `yaml:"abuse"`
}

// ResolveContactEmail returns the effective internal email recipient for a role.
// It does not alter the role's configured value, which public pages must inspect directly.
func (contact ContactConfig) ResolveContactEmail(role string) string {
	for _, candidate := range contact.emailFallback(role) {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

// ResolveContactWebhooks returns the effective internal webhook URLs by transport.
func (contact ContactConfig) ResolveContactWebhooks(role string) map[string]string {
	chain := contact.webhookFallback(role)
	resolved := make(map[string]string)
	for _, source := range chain {
		for transport, endpoint := range source {
			if endpoint != "" && resolved[transport] == "" {
				resolved[transport] = endpoint
			}
		}
	}
	return resolved
}

// ResolveContactWebhookEndpoints pairs each selected URL with the signing
// secret from the same role so a fallback endpoint keeps its own key.
func (contact ContactConfig) ResolveContactWebhookEndpoints(role string) map[string]ContactWebhookEndpoint {
	var chain []*ContactRoleConfig
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin":
		chain = []*ContactRoleConfig{&contact.Admin}
	case "security":
		chain = []*ContactRoleConfig{&contact.Security, &contact.Admin}
	case "abuse":
		chain = []*ContactRoleConfig{&contact.Abuse, &contact.General, &contact.Admin}
	case "general":
		chain = []*ContactRoleConfig{&contact.General, &contact.Admin}
	default:
		return nil
	}
	resolved := make(map[string]ContactWebhookEndpoint)
	for _, source := range chain {
		for transport, endpoint := range source.Webhooks {
			if strings.TrimSpace(endpoint) == "" {
				continue
			}
			if _, exists := resolved[transport]; exists {
				continue
			}
			resolved[transport] = ContactWebhookEndpoint{
				Transport: transport, URL: endpoint, Secret: source.WebhookSecrets[transport],
			}
		}
	}
	return resolved
}

func (contact ContactConfig) emailFallback(role string) []string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin":
		return []string{contact.Admin.Email}
	case "security":
		return []string{contact.Security.Email, contact.Admin.Email}
	case "abuse":
		return []string{contact.Abuse.Email, contact.General.Email, contact.Admin.Email}
	case "general":
		return []string{contact.General.Email, contact.Admin.Email}
	default:
		return nil
	}
}

func (contact ContactConfig) webhookFallback(role string) []map[string]string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin":
		return []map[string]string{contact.Admin.Webhooks}
	case "security":
		return []map[string]string{contact.Security.Webhooks, contact.Admin.Webhooks}
	case "abuse":
		return []map[string]string{contact.Abuse.Webhooks, contact.General.Webhooks, contact.Admin.Webhooks}
	case "general":
		return []map[string]string{contact.General.Webhooks, contact.Admin.Webhooks}
	default:
		return nil
	}
}

func defaultContactWebhooks() map[string]string {
	return map[string]string{"telegram": "", "discord": "", "slack": "", "generic": ""}
}

// PrivacyConfig contains the server's privacy notice and consent settings.
type PrivacyConfig struct {
	Data       PrivacyDataConfig       `yaml:"data"`
	Retention  PrivacyRetentionConfig  `yaml:"retention"`
	Consent    PrivacyConsentConfig    `yaml:"consent"`
	Cookies    PrivacyCookiesConfig    `yaml:"cookies"`
	ThirdParty PrivacyThirdPartyConfig `yaml:"third_party"`
}

type PrivacyDataConfig struct {
	Sold           bool                   `yaml:"sold"`
	StoredOnServer *bool                  `yaml:"stored_on_server"`
	Sharing        []PrivacySharingConfig `yaml:"sharing"`
}

type PrivacySharingConfig struct {
	Condition string `yaml:"condition"`
	When      string `yaml:"when"`
	Data      string `yaml:"data"`
}

type PrivacyRetentionConfig struct {
	Period            any   `yaml:"period"`
	ExportAvailable   *bool `yaml:"export_available"`
	DeletionAvailable *bool `yaml:"deletion_available"`
}

type PrivacyConsentConfig struct {
	ShowUntilAcknowledged *bool  `yaml:"show_until_acknowledged"`
	Message               string `yaml:"message"`
	MessageIfSold         string `yaml:"message_if_sold"`
	PolicyText            string `yaml:"policy_text"`
	PolicyURL             string `yaml:"policy_url"`
	PolicyVersion         string `yaml:"policy_version"`
	ButtonsDecline        string `yaml:"buttons_decline"`
	ButtonsAccept         string `yaml:"buttons_accept"`
	ShowPreferences       *bool  `yaml:"show_preferences"`
	PreferencesText       string `yaml:"preferences_text"`
}

type PrivacyCookiesConfig struct {
	PreferencesEnabled *bool `yaml:"preferences_enabled"`
	AnalyticsEnabled   *bool `yaml:"analytics_enabled"`
}

type PrivacyThirdPartyConfig struct {
	Services []PrivacyThirdPartyService `yaml:"services"`
}

type PrivacyThirdPartyService struct {
	Name      string `yaml:"name"`
	Purpose   string `yaml:"purpose"`
	DataSent  string `yaml:"data_sent"`
	PolicyURL string `yaml:"policy_url"`
}

type ContactPageConfig struct {
	Enabled          bool                  `yaml:"enabled"`
	Captcha          string                `yaml:"captcha"`
	CaptchaSiteKey   string                `yaml:"captcha_site_key"`
	CaptchaSecretKey string                `yaml:"captcha_secret_key,omitempty"`
	Antispam         ContactAntispamConfig `yaml:"antispam"`
}

// ContactAntispamConfig controls the layered public contact-form filters.
type ContactAntispamConfig struct {
	Honeypot             bool     `yaml:"honeypot"`
	MinFillSeconds       int      `yaml:"min_fill_seconds"`
	MaxAgeSeconds        int      `yaml:"max_age_seconds"`
	PerIP                int      `yaml:"per_ip"`
	PerEmail             int      `yaml:"per_email"`
	Global               int      `yaml:"global"`
	Window               string   `yaml:"window"`
	MaxLinks             int      `yaml:"max_links"`
	RejectMarkup         bool     `yaml:"reject_markup"`
	BlockedWords         []string `yaml:"blocked_words"`
	BlockedEmailDomains  []string `yaml:"blocked_email_domains"`
	Strikes              int      `yaml:"strikes"`
	BanHours             int      `yaml:"ban_hours"`
	ReviewMinSeconds     int      `yaml:"review_min_seconds"`
	ReviewMaxSeconds     int      `yaml:"review_max_seconds"`
	DuplicateWindowHours int      `yaml:"duplicate_window_hours"`
}

type HelpPageConfig struct {
	MCP     string `yaml:"mcp"`
	Content any    `yaml:"content"`
}

type PageContentEntry struct {
	Format string `yaml:"format"`
	Body   any    `yaml:"body"`
}

type BrandingContentConfig struct {
	Header  PageContentEntry `yaml:"header"`
	About   PageContentEntry `yaml:"about"`
	Privacy PageContentEntry `yaml:"privacy"`
	Terms   PageContentEntry `yaml:"terms"`
	Footer  PageContentEntry `yaml:"footer"`
}

type BrandingConfig struct {
	Title       string                `yaml:"title"`
	Tagline     string                `yaml:"tagline"`
	Description string                `yaml:"description"`
	Logo        string                `yaml:"logo"`
	Favicon     string                `yaml:"favicon"`
	Content     BrandingContentConfig `yaml:"content"`
}

// SEOConfig contains presentation metadata and discovery file limits.
type SEOConfig struct {
	Keywords       []string              `yaml:"keywords"`
	Author         string                `yaml:"author"`
	OGImage        string                `yaml:"og_image"`
	TwitterHandle  string                `yaml:"twitter_handle"`
	TitleSeparator string                `yaml:"title_separator"`
	MetaTags       map[string]string     `yaml:"meta_tags"`
	Canonical      string                `yaml:"canonical"`
	NoIndex        bool                  `yaml:"noindex"`
	OpenGraph      OpenGraphSEOConfig    `yaml:"opengraph"`
	Twitter        TwitterSEOConfig      `yaml:"twitter"`
	Verification   VerificationSEOConfig `yaml:"verification"`
	Sitemap        SitemapSEOConfig      `yaml:"sitemap"`
	Feed           FeedSEOConfig         `yaml:"feed"`
}

type OpenGraphSEOConfig struct {
	Enabled  *bool  `yaml:"enabled"`
	Type     string `yaml:"type"`
	SiteName string `yaml:"site_name"`
}

type TwitterSEOConfig struct {
	Enabled *bool  `yaml:"enabled"`
	Card    string `yaml:"card"`
	Creator string `yaml:"creator"`
}

type VerificationSEOConfig struct {
	Google    string            `yaml:"google"`
	Bing      string            `yaml:"bing"`
	Yandex    string            `yaml:"yandex"`
	Baidu     string            `yaml:"baidu"`
	Pinterest string            `yaml:"pinterest"`
	Facebook  string            `yaml:"facebook"`
	Custom    map[string]string `yaml:"custom"`
}

type SitemapSEOConfig struct {
	MaxURLs       int  `yaml:"max_urls"`
	IncludeImages bool `yaml:"include_images"`
}

type FeedSEOConfig struct {
	MaxItems int    `yaml:"max_items"`
	Title    string `yaml:"title"`
}

type PagesConfig struct {
	Contact ContactPageConfig `yaml:"contact"`
	Help    HelpPageConfig    `yaml:"help"`
}

type GeoIPConfig struct {
	DenyCountries       []string            `yaml:"deny_countries"`
	AllowCountries      []string            `yaml:"allow_countries"`
	UnknownBehavior     string              `yaml:"unknown_behavior"`
	TorBehavior         string              `yaml:"tor_behavior"`
	Presets             map[string][]string `yaml:"presets"`
	ContentRestrictions map[string][]string `yaml:"content_restrictions"`
}

type UpdateConfig struct {
	Branch        string `yaml:"branch"`
	AutoInstall   bool   `yaml:"auto_install"`
	DeferDays     int    `yaml:"defer_days"`
	CLIMinVersion string `yaml:"cli_min_version"`
}

// CLIBinaryDownloadConfig controls which operator-provided client releases the server publishes.
type CLIBinaryDownloadConfig struct {
	Dir         string `yaml:"dir"`
	RequireAuth bool   `yaml:"require_auth"`
}

// CLIConfig contains server-side settings for distributing companion CLI releases.
type CLIConfig struct {
	BinaryDownload CLIBinaryDownloadConfig `yaml:"binary_download"`
}

// TorServerConfig controls the app-owned Tor hidden service. Tor starts
// automatically whenever its binary is available; there is no enable switch.
type TorServerConfig struct {
	Binary               string `yaml:"binary"`
	Expose               bool   `yaml:"expose"`
	ContactEmail         string `yaml:"contact_email"`
	UseNetwork           bool   `yaml:"use_network"`
	MaxCircuits          int    `yaml:"max_circuits"`
	StartupTimeout       int    `yaml:"startup_timeout"`
	CircuitTimeout       int    `yaml:"circuit_timeout"`
	BootstrapTimeout     int    `yaml:"bootstrap_timeout"`
	SafeLogging          *bool  `yaml:"safe_logging"`
	MaxStreamsPerCircuit int    `yaml:"max_streams_per_circuit"`
	CloseCircuitOnLimit  *bool  `yaml:"close_circuit_on_stream_limit"`
	NumIntroPoints       int    `yaml:"num_intro_points"`
	BandwidthRate        string `yaml:"bandwidth_rate"`
	BandwidthBurst       string `yaml:"bandwidth_burst"`
	MaxMonthlyBandwidth  string `yaml:"max_monthly_bandwidth"`
	VirtualPort          int    `yaml:"virtual_port"`
}

// I2PServerConfig controls the optional app-owned eepsite.
type I2PServerConfig struct {
	Enabled          *bool  `yaml:"enabled"`
	Binary           string `yaml:"binary"`
	SAMAddress       string `yaml:"sam_address"`
	Expose           bool   `yaml:"expose"`
	VirtualPort      int    `yaml:"virtual_port"`
	InboundLength    int    `yaml:"inbound_length"`
	OutboundLength   int    `yaml:"outbound_length"`
	InboundQuantity  int    `yaml:"inbound_quantity"`
	OutboundQuantity int    `yaml:"outbound_quantity"`
	SignatureType    int    `yaml:"signature_type"`
	BootstrapTimeout int    `yaml:"bootstrap_timeout"`
}

// ServerSettings holds settings from the server section.
type ServerSettings struct {
	APIVersion     string                   `yaml:"api_version,omitempty"`
	Restore        RestoreConfig            `yaml:"restore"`
	URLDetection   map[string]any           `yaml:"url_detection,omitempty"`
	ThirdParty     map[string]any           `yaml:"third_party,omitempty"`
	Lang           string                   `yaml:"lang"`
	I18n           I18nConfig               `yaml:"i18n"`
	Token          string                   `yaml:"token,omitempty"`
	TokenCreated   bool                     `yaml:"-"`
	Port           string                   `yaml:"port"`
	Address        string                   `yaml:"address"`
	BaseURL        string                   `yaml:"baseurl"`
	FQDN           string                   `yaml:"fqdn"`
	Title          string                   `yaml:"title"`
	Description    string                   `yaml:"description"`
	Mode           string                   `yaml:"mode"`
	Daemonize      bool                     `yaml:"daemonize"`
	Debug          DebugConfig              `yaml:"debug"`
	PIDFile        bool                     `yaml:"pidfile"`
	RateLimit      RateLimitConfig          `yaml:"rate_limit"`
	Cache          cache.CacheBackendConfig `yaml:"cache"`
	Limits         RequestLimitsConfig      `yaml:"limits"`
	Compression    CompressionConfig        `yaml:"compression"`
	Logs           LogsConfig               `yaml:"logs"`
	SSL            SSLConfig                `yaml:"ssl"`
	Tor            TorServerConfig          `yaml:"tor"`
	I2P            I2PServerConfig          `yaml:"i2p"`
	Schedule       ScheduleConfig           `yaml:"scheduler"`
	Metrics        MetricsConfig            `yaml:"metrics"`
	Maintenance    MaintenanceConfig        `yaml:"maintenance"`
	Tracking       TrackingConfig           `yaml:"tracking"`
	Backup         BackupConfig             `yaml:"backup"`
	Update         UpdateConfig             `yaml:"update"`
	Notifications  NotificationsConfig      `yaml:"notifications"`
	Database       DatabaseConfig           `yaml:"database"`
	Security       SecurityConfig           `yaml:"-"`
	Tokens         TokensConfig             `yaml:"tokens"`
	Compliance     ComplianceConfig         `yaml:"compliance"`
	TrustedProxies TrustedProxiesConfig     `yaml:"trusted_proxies"`
	CORS           CORSConfig               `yaml:"cors"`
	CSRF           CSRFConfig               `yaml:"csrf"`
	GeoIP          GeoIPConfig              `yaml:"geoip"`
	Pages          PagesConfig              `yaml:"pages"`
	Branding       BrandingConfig           `yaml:"branding"`
	SEO            SEOConfig                `yaml:"seo"`
}

// I18nConfig selects the default language and locales available to server messages.
type I18nConfig struct {
	DefaultLanguage    string   `yaml:"default_language"`
	AvailableLanguages []string `yaml:"available_languages"`
}

// TrackingConfig selects an analytics provider and its provider-specific settings.
type TrackingConfig struct {
	Type string `yaml:"type"`
	ID   string `yaml:"id"`
	URL  string `yaml:"url"`
}

// ListenerPorts resolves the configured single or dual listener ports.
type ListenerPorts struct {
	HTTP  string
	HTTPS string
}

// ParsePorts accepts a single port or an HTTP,HTTPS pair.
func ParsePorts(value string) (ListenerPorts, error) {
	parts := strings.Split(strings.TrimSpace(value), ",")
	if len(parts) < 1 || len(parts) > 2 {
		return ListenerPorts{}, fmt.Errorf("expected one or two ports")
	}
	ports := make([]int, len(parts))
	for i, part := range parts {
		port, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || port < 1 || port > 65535 {
			return ListenerPorts{}, fmt.Errorf("invalid listener port")
		}
		ports[i] = port
	}
	if len(ports) == 2 {
		return ListenerPorts{HTTP: strconv.Itoa(ports[0]), HTTPS: strconv.Itoa(ports[1])}, nil
	}
	return ListenerPorts{HTTP: strconv.Itoa(ports[0])}, nil
}

// ResolveListenerPorts applies the single-port TLS rules from server.ssl.enabled.
func ResolveListenerPorts(value string, sslEnabled bool) (ListenerPorts, error) {
	resolved, err := ParsePorts(value)
	if err != nil {
		return ListenerPorts{}, err
	}
	if resolved.HTTP == "" {
		return resolved, nil
	}
	port, _ := strconv.Atoi(resolved.HTTP)
	if strings.Contains(value, ",") {
		return resolved, nil
	}
	if port == 443 || sslEnabled {
		resolved.HTTPS = resolved.HTTP
		resolved.HTTP = ""
	}
	return resolved, nil
}

// FooterConfig holds footer customization
type FooterConfig struct {
	TrackingID string `yaml:"tracking_id"`
	CustomHTML string `yaml:"custom_html"`
}

// WebConfig holds web frontend settings
type WebConfig struct {
	UI            WebUIConfig           `yaml:"ui,omitempty"`
	LLMS          LLMSConfig            `yaml:"llms"`
	CustomDomains CustomDomainsConfig   `yaml:"custom_domains"`
	HSTS          HSTSConfig            `yaml:"hsts"`
	Reports       BrowserReportsConfig  `yaml:"reports"`
	CSP           CSPConfig             `yaml:"csp"`
	Headers       SecurityHeadersConfig `yaml:"headers"`
	Logo          string                `yaml:"logo"`
	Favicon       string                `yaml:"favicon"`
	CORS          string                `yaml:"cors,omitempty"`
	corsSet       bool                  `yaml:"-"`
	APIContact    string                `yaml:"api_contact"`
	Announcements AnnouncementsConfig   `yaml:"announcements"`
	Robots        RobotsConfig          `yaml:"robots"`
	Security      WebSecurityConfig     `yaml:"security"`
	Footer        FooterConfig          `yaml:"footer"`
}

// CustomDomainsConfig controls which DNS-verified custom hosts the server accepts.
type CustomDomainsConfig struct {
	Enabled bool `yaml:"enabled"`
	Max     int  `yaml:"max"`
}

// LLMSConfig controls the generated machine-readable project guidance file.
type LLMSConfig struct {
	IncludeEndpoints bool          `yaml:"include_endpoints"`
	IncludeSchemas   bool          `yaml:"include_schemas"`
	CustomSections   []LLMSSection `yaml:"custom_sections"`
}

// LLMSSection is one operator-authored Markdown section appended to llms.txt.
type LLMSSection struct {
	Title   string `yaml:"title"`
	Content string `yaml:"content"`
}

// HSTSConfig controls Strict-Transport-Security emission on secure requests.
type HSTSConfig struct {
	Enabled           bool  `yaml:"enabled"`
	MaxAgeSeconds     int64 `yaml:"max_age_seconds"`
	IncludeSubdomains bool  `yaml:"include_subdomains"`
	Preload           bool  `yaml:"preload"`
}

// BrowserReportsConfig controls public browser-report endpoint limits.
type BrowserReportsConfig struct {
	RateLimitPerMinute int `yaml:"rate_limit_per_minute"`
	RateLimitIPBurst   int `yaml:"rate_limit_per_ip_burst"`
}

// CSPConfig configures the per-response Content-Security-Policy.
type CSPConfig struct {
	Enabled                bool    `yaml:"enabled"`
	Mode                   string  `yaml:"mode"`
	ReportsEnabled         bool    `yaml:"reports_enabled"`
	ReportsSampleRate      float64 `yaml:"reports_sample_rate"`
	DefaultSrcExtra        string  `yaml:"default_src_extra"`
	ScriptSrcExtra         string  `yaml:"script_src_extra"`
	StyleSrcExtra          string  `yaml:"style_src_extra"`
	ImgSrcExtra            string  `yaml:"img_src_extra"`
	FontSrcExtra           string  `yaml:"font_src_extra"`
	ConnectSrcExtra        string  `yaml:"connect_src_extra"`
	MediaSrcExtra          string  `yaml:"media_src_extra"`
	WorkerSrcExtra         string  `yaml:"worker_src_extra"`
	ManifestSrcExtra       string  `yaml:"manifest_src_extra"`
	FrameSrcExtra          string  `yaml:"frame_src_extra"`
	FrameAncestorsExtra    string  `yaml:"frame_ancestors_extra"`
	BaseURIExtra           string  `yaml:"base_uri_extra"`
	FormActionExtra        string  `yaml:"form_action_extra"`
	ObjectSrcExtra         string  `yaml:"object_src_extra"`
	DefaultSrcOverride     string  `yaml:"default_src_override"`
	ScriptSrcOverride      string  `yaml:"script_src_override"`
	StyleSrcOverride       string  `yaml:"style_src_override"`
	ImgSrcOverride         string  `yaml:"img_src_override"`
	FontSrcOverride        string  `yaml:"font_src_override"`
	ConnectSrcOverride     string  `yaml:"connect_src_override"`
	MediaSrcOverride       string  `yaml:"media_src_override"`
	WorkerSrcOverride      string  `yaml:"worker_src_override"`
	ManifestSrcOverride    string  `yaml:"manifest_src_override"`
	FrameSrcOverride       string  `yaml:"frame_src_override"`
	FrameAncestorsOverride string  `yaml:"frame_ancestors_override"`
	BaseURIOverride        string  `yaml:"base_uri_override"`
	FormActionOverride     string  `yaml:"form_action_override"`
	ObjectSrcOverride      string  `yaml:"object_src_override"`
}

// SecurityHeadersConfig controls standardized privacy and cross-origin headers.
type SecurityHeadersConfig struct {
	COOP                    string              `yaml:"coop"`
	COEP                    string              `yaml:"coep"`
	CORP                    string              `yaml:"corp"`
	OriginAgentCluster      bool                `yaml:"origin_agent_cluster"`
	CrossDomainPolicies     string              `yaml:"cross_domain_policies"`
	DNSPrefetchControl      string              `yaml:"dns_prefetch_control"`
	HonorSecGPC             bool                `yaml:"honor_sec_gpc"`
	HonorDNT                bool                `yaml:"honor_dnt"`
	SecFetchValidation      bool                `yaml:"sec_fetch_validation"`
	ServerTimingInDebugOnly bool                `yaml:"server_timing_in_debug_only"`
	NEL                     NELConfig           `yaml:"nel"`
	ClearSiteData           ClearSiteDataConfig `yaml:"clear_site_data"`
}

// NELConfig controls Network Error Logging response headers.
type NELConfig struct {
	Enabled           bool    `yaml:"enabled"`
	MaxAgeSeconds     int64   `yaml:"max_age_seconds"`
	IncludeSubdomains bool    `yaml:"include_subdomains"`
	SampleRate        float64 `yaml:"sample_rate"`
}

// ClearSiteDataConfig controls response directives for sensitive state changes.
type ClearSiteDataConfig struct {
	OnTokenRevocation   bool `yaml:"on_token_revocation"`
	OnConsentWithdrawal bool `yaml:"on_consent_withdrawal"`
	ExecutionContexts   bool `yaml:"execution_contexts"`
}

// WebUIConfig contains visitor-facing theme and accent settings.
type WebUIConfig struct {
	Theme  string `yaml:"theme"`
	Accent string `yaml:"accent"`
}

// AnnouncementsConfig controls public, scheduled site banners.
type AnnouncementsConfig struct {
	Enabled  bool                 `yaml:"enabled"`
	Messages []AnnouncementConfig `yaml:"messages"`
}

// AnnouncementConfig defines one scheduled public site banner.
type AnnouncementConfig struct {
	ID          string `yaml:"id"`
	Type        string `yaml:"type"`
	Title       string `yaml:"title"`
	Message     string `yaml:"message"`
	Start       string `yaml:"start"`
	End         string `yaml:"end"`
	Dismissible bool   `yaml:"dismissible"`
}

// RobotsConfig controls generated crawler directives and sitemap eligibility.
type RobotsConfig struct {
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`
}

// ServerConfig is the main configuration structure
type ServerConfig struct {
	Server            ServerSettings  `yaml:"server"`
	Privacy           PrivacyConfig   `yaml:"privacy"`
	Security          SecurityConfig  `yaml:"security"`
	Contact           ContactConfig   `yaml:"contact"`
	Web               WebConfig       `yaml:"web"`
	Healthz           HealthzConfig   `yaml:"healthz"`
	Output            OutputConfig    `yaml:"output"`
	CLI               CLIConfig       `yaml:"cli"`
	ConfigDir         ConfigDirConfig `yaml:"config"`
	Data              DataConfig      `yaml:"data"`
	MigrationDegraded []string        `yaml:"-"`
	SecretsUnreadable bool            `yaml:"-"`
}

// ConfigDirConfig records the informational configuration directory setting.
type ConfigDirConfig struct {
	Dir string `yaml:"dir"`
}

// DataConfig selects the security databases maintained by scheduled updates.
type DataConfig struct {
	Dir   string          `yaml:"dir"`
	CVE   CVEDataConfig   `yaml:"cve"`
	Trivy TrivyDataConfig `yaml:"trivy"`
}

type CVEDataConfig struct {
	Source string `yaml:"source"`
}

type TrivyDataConfig struct {
	Enabled bool   `yaml:"enabled"`
	Source  string `yaml:"source"`
}

// LoadConfig loads configuration from YAML file
// Priority: {configdir}/apimgr/jokes/server.yml
// If root/escalated: /etc/apimgr/jokes/server.yml
// Otherwise: ~/.config/apimgr/jokes/server.yml
// Auto-migrates from .yaml to .yml if needed
func LoadConfig() (*ServerConfig, error) {
	return loadConfigMode(false, "", false)
}

// LoadConfigReadOnly loads configuration without migrating, creating, or changing files.
func LoadConfigReadOnly() (*ServerConfig, error) {
	return loadConfigMode(false, "", true)
}

// LoadConfigWithStartupPort uses the already-selected listener port as the
// fallback for first-run and invalid-port configuration values.
func LoadConfigWithStartupPort(port string) (*ServerConfig, error) {
	if _, err := ParsePorts(port); err != nil {
		return nil, fmt.Errorf("invalid startup listener port: %w", err)
	}
	return loadConfigMode(false, port, false)
}

func loadConfig(inheritBackupRun bool, startupPort string) (*ServerConfig, error) {
	return loadConfigMode(inheritBackupRun, startupPort, false)
}

func loadConfigMode(inheritBackupRun bool, startupPort string, readOnly bool) (*ServerConfig, error) {
	resetConfigMigrationDegradation()
	configPath := getConfigPath()
	var configPaths []string
	var err error
	if readOnly {
		configPaths, err = readOnlyConfigPaths(configPath)
		if err != nil {
			return nil, fmt.Errorf("read configuration paths: %w", err)
		}
	} else {
		if err := ensurePrivateConfigPath(configPath); err != nil {
			return nil, fmt.Errorf("secure configuration path: %w", err)
		}
		if _, err := configDropInDir(filepath.Dir(configPath)); err != nil {
			return nil, fmt.Errorf("resolve configuration drop-ins: %w", err)
		}
	}

	// Check for .yaml and migrate to .yml if needed
	if !readOnly {
		migrateYamlToYml(configPath)
		if err := ensurePrivateConfigPath(configPath); err != nil {
			return nil, fmt.Errorf("secure configuration path: %w", err)
		}
	}
	_, primaryConfigExistsErr := os.Stat(configPath)
	primaryConfigExisted := primaryConfigExistsErr == nil

	cfg := getDefaultConfig()
	cfg.Security = cfg.Server.Security
	if startupPort != "" {
		cfg.Server.Port = startupPort
	}
	cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
	applyPrivacyDefaults(&cfg.Privacy)
	if !readOnly {
		configPaths, err = databaseConfigPaths(configPath)
		if err != nil {
			return nil, fmt.Errorf("list configuration files: %w", err)
		}
	}
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	if !readOnly {
		if err := ensurePrivateConfigPath(secretPath); err != nil {
			return nil, fmt.Errorf("secure secrets file: %w", err)
		}
	}
	if !inheritBackupRun {
		finishBackupRun := beginConfigMigrationBackupRun()
		defer finishBackupRun()
	}
	migrationSkipped := false
	logConfigDropInOrder(configPaths, configPath, filepath.Join(filepath.Dir(configPath), "secrets.yml"))
	previousConfigData := cachedConfigFile(configPath)
	var hasSavedConnection bool
	var hasExplicitDriver bool
	for _, source := range configPaths {
		if source == secretPath {
			hasCredentialDatabaseURL, mergeErr := mergeSecretsConfigFile(source, cfg, configPaths)
			if mergeErr != nil {
				cfg.SecretsUnreadable = true
				migrationSkipped = true
				log.Printf("Warning: ignoring invalid secret settings in %s", filepath.Base(source))
			} else {
				hasSavedConnection = hasSavedConnection || hasCredentialDatabaseURL
			}
			continue
		}
		if source == configPath {
			data, readErr := readConfigFile(source)
			if os.IsNotExist(readErr) {
				continue
			}
			if readErr != nil {
				return nil, fmt.Errorf("failed to read config file: %w", readErr)
			}
			data, err = sanitizePrivacyConfigData(source, data)
			if err != nil {
				return nil, fmt.Errorf("sanitize privacy configuration: %w", err)
			}
			data, err = sanitizeBaseURLConfigData(source, data)
			if err != nil {
				return nil, fmt.Errorf("sanitize base URL configuration: %w", err)
			}
			var document yaml.Node
			if err := yaml.Unmarshal(data, &document); err != nil {
				data = fallbackConfigFile(source, data, err)
				if unmarshalErr := yaml.Unmarshal(data, &document); unmarshalErr != nil {
					return nil, fmt.Errorf("load fallback config file: %w", unmarshalErr)
				}
			}
			filterUnknownConfigFields(&document, reflect.TypeOf(cfg), source, "")
			filterInvalidConfigValues(&document, reflect.TypeOf(cfg), source, "")
			sanitizeSEOConfigNode(source, &document)
			filtered, marshalErr := yaml.Marshal(&document)
			if marshalErr != nil {
				return nil, fmt.Errorf("normalize config file: %w", marshalErr)
			}
			decoder := yaml.NewDecoder(bytes.NewReader(filtered))
			decoder.KnownFields(true)
			candidate := *cfg
			if err := decoder.Decode(&candidate); err != nil {
				logInvalidPrimaryConfig(source, data, err)
				if previousConfigData != nil {
					var previousDocument yaml.Node
					if yaml.Unmarshal(previousConfigData, &previousDocument) == nil {
						filterUnknownConfigFields(&previousDocument, reflect.TypeOf(cfg), source, "")
						previousFiltered, previousErr := yaml.Marshal(&previousDocument)
						if previousErr == nil {
							previousDecoder := yaml.NewDecoder(bytes.NewReader(previousFiltered))
							previousDecoder.KnownFields(true)
							previousCandidate := *cfg
							if previousDecoder.Decode(&previousCandidate) == nil {
								*cfg = previousCandidate
							}
						}
					}
				}
			} else {
				if web := mappingValue(&document, "web"); mappingValue(web, "cors") != nil {
					candidate.Web.corsSet = true
				}
				candidate.Server.Security = candidate.Security
				candidate.Web.UI = cfg.Web.UI
				*cfg = candidate
				rememberPrimaryConfigFile(source, data)
			}
			if err := mergePrivacyConfigFile(source, &cfg.Privacy); err != nil {
				return nil, fmt.Errorf("invalid privacy settings in %s: %w", filepath.Base(source), err)
			}
		} else if source != filepath.Join(filepath.Dir(configPath), "secrets.yml") {
			if err := mergeEarlyServerConfigFile(source, &cfg.Server); err != nil {
				log.Printf("Warning: ignoring invalid early server settings in %s: %v", filepath.Base(source), err)
			}
		}
		if source != filepath.Join(filepath.Dir(configPath), "secrets.yml") {
			if err := mergeHealthzConfigFile(source, &cfg.Healthz); err != nil {
				log.Printf("Warning: ignoring invalid healthz settings in %s", filepath.Base(source))
			}
		}
		if source != configPath && source != filepath.Join(filepath.Dir(configPath), "secrets.yml") {
			if err := mergeBaseURLConfigFile(source, &cfg.Server, cfg.Server.BaseURL); err != nil {
				log.Printf("Warning: ignoring invalid server.baseurl in %s: %v", filepath.Base(source), err)
			}
			if err := mergeSEOConfigFile(source, &cfg.Server.SEO); err != nil {
				log.Printf("Warning: ignoring invalid SEO settings in %s: %v", filepath.Base(source), err)
			}
			if err := mergeTrackingConfigFile(source, &cfg.Server.Tracking); err != nil {
				log.Printf("Warning: ignoring invalid server.tracking settings in %s", filepath.Base(source))
			}
			if err := mergeCSRFConfigFile(source, &cfg.Server.CSRF); err != nil {
				log.Printf("Warning: ignoring invalid web.csrf settings in %s", filepath.Base(source))
			}
		}
		hasURL, hasDriver, mergeErr := mergeDatabaseConfigFile(source, &cfg.Server.Database)
		if mergeErr != nil {
			log.Printf("Warning: ignoring invalid database configuration file %s", filepath.Base(source))
			continue
		}
		hasSavedConnection = hasSavedConnection || hasURL
		hasExplicitDriver = hasExplicitDriver || hasDriver
		if err := mergeURLConfigFile(source, &cfg.Server); err != nil {
			log.Printf("Warning: ignoring invalid URL security settings in %s", filepath.Base(source))
		}
		if err := mergeTokenConfigFile(source, cfg); err != nil {
			log.Printf("Warning: ignoring invalid security configuration file %s", filepath.Base(source))
		}
		if source != configPath {
			if err := mergeSSLConfigFile(source, &cfg.Server.SSL); err != nil {
				log.Printf("Warning: ignoring invalid SSL configuration file %s", filepath.Base(source))
			}
		}
		if err := mergeRequestLimitsConfigFile(source, &cfg.Server.Limits); err != nil {
			log.Printf("Warning: ignoring invalid request limits in %s", filepath.Base(source))
		}
		if err := mergeCompressionConfigFile(source, &cfg.Server.Compression); err != nil {
			log.Printf("Warning: ignoring invalid response compression settings in %s", filepath.Base(source))
		}
		if err := mergeCacheConfigFile(source, &cfg.Server.Cache); err != nil {
			log.Printf("Warning: ignoring invalid cache configuration in %s", filepath.Base(source))
		}
		if err := mergeBackupConfigFile(source, &cfg.Server.Backup); err != nil {
			log.Printf("Warning: ignoring invalid backup configuration in %s", filepath.Base(source))
		}
		if source != configPath && source != secretPath {
			if err := mergeLogsConfigFile(source, &cfg.Server.Logs); err != nil {
				log.Printf("Warning: ignoring invalid log configuration in %s", filepath.Base(source))
			}
			if err := mergeMetricsConfigFile(source, &cfg.Server.Metrics); err != nil {
				log.Printf("Warning: ignoring invalid metrics configuration in %s", filepath.Base(source))
			}
		}
		if source != configPath {
			if err := mergeSchedulerConfigFile(source, &cfg.Server.Schedule); err != nil {
				log.Printf("Warning: ignoring invalid scheduler configuration in %s", filepath.Base(source))
			}
			if err := mergeMaintenanceConfigFile(source, &cfg.Server.Maintenance); err != nil {
				log.Printf("Warning: invalid server.maintenance settings in %s: %v", filepath.Base(source), err)
			}
		}
		if err := mergeCLIConfigFile(source, &cfg.CLI); err != nil {
			return nil, fmt.Errorf("parse CLI settings from %s: %w", filepath.Base(source), err)
		}
		if source != configPath {
			if err := mergeOutputConfigFile(source, &cfg.Output); err != nil {
				log.Printf("Warning: ignoring invalid output settings in %s", filepath.Base(source))
			}
		}
		if source != configPath {
			if err := mergePrivacyConfigFile(source, &cfg.Privacy); err != nil {
				var containerErr *privacyContainerTypeError
				if errors.As(err, &containerErr) {
					return nil, &ReloadRejectedError{Filename: filepath.Base(source), Keys: []string{containerErr.Key}}
				}
				return nil, fmt.Errorf("invalid privacy settings in %s: %w", filepath.Base(source), err)
			}
			if err := mergeContactConfigFile(source, &cfg.Contact); err != nil {
				log.Printf("Warning: ignoring invalid contact settings in %s", filepath.Base(source))
			}
			if err := mergeComplianceConfigFile(source, &cfg.Server.Compliance); err != nil {
				log.Printf("Warning: ignoring invalid compliance settings in %s", filepath.Base(source))
			}
			if err := mergeI18nConfigFile(source, &cfg.Server.I18n); err != nil {
				log.Printf("Warning: ignoring invalid i18n settings in %s", filepath.Base(source))
			}
			if err := mergeRateLimitConfigFile(source, &cfg.Server.RateLimit); err != nil {
				log.Printf("Warning: ignoring invalid rate-limit settings in %s", filepath.Base(source))
			}
			if err := mergeWebConfigFile(source, &cfg.Web); err != nil {
				log.Printf("Warning: ignoring invalid web settings in %s", filepath.Base(source))
			}
		}
		if source != configPath {
			if err := mergePagesAndBrandingConfigFile(source, &cfg.Server); err != nil {
				log.Printf("Warning: ignoring invalid page or branding settings in %s", filepath.Base(source))
			}
			if err := mergeWebUIConfigFile(source, &cfg.Web.UI); err != nil {
				log.Printf("Warning: ignoring invalid web.ui settings in %s", filepath.Base(source))
			}
		}
		if source != configPath {
			if err := mergeGeoIPConfigFile(source, &cfg.Server.GeoIP); err != nil {
				log.Printf("Warning: ignoring invalid GeoIP settings in %s", filepath.Base(source))
			}
		}
		if source != configPath {
			if err := mergeOverlayConfigFile(source, &cfg.Server); err != nil {
				log.Printf("Warning: ignoring invalid Tor or I2P settings in %s", filepath.Base(source))
			}
		}
	}
	if readOnly {
		applyDefaults(cfg)
		return applyEnvironment(cfg)
	}
	if err := backupLegacyDatabaseSecretSources(configPaths); err != nil {
		log.Printf("WARNING configuration migration skipped: %v; continuing with the merged configuration", err)
		migrationSkipped = true
	}
	if !migrationSkipped {
		legacyChanged := false
		for sourceIndex, source := range configPaths {
			original, readErr := os.ReadFile(source)
			if os.IsNotExist(readErr) {
				continue
			}
			if readErr != nil {
				log.Printf("WARNING configuration migration skipped: unable to read %s; continuing with the merged configuration", filepath.Base(source))
				migrationSkipped = true
				break
			}
			var originalDocument yaml.Node
			if yaml.Unmarshal(original, &originalDocument) != nil {
				continue
			}
			if err := migrateLegacyConfigFile(source, configPaths[sourceIndex+1:]); err != nil {
				log.Printf("WARNING configuration migration skipped: %v; continuing with the merged configuration", err)
				markConfigMigrationDegraded("config_migration_failed")
				migrationSkipped = true
				break
			}
			updated, readErr := os.ReadFile(source)
			if readErr != nil {
				log.Printf("WARNING configuration migration skipped: unable to verify %s; continuing with the merged configuration", filepath.Base(source))
				migrationSkipped = true
				break
			}
			legacyChanged = legacyChanged || !bytes.Equal(original, updated)
		}
		if legacyChanged {
			return loadConfig(true, startupPort)
		}
	}
	validateRateLimitSettings(&cfg.Server.RateLimit, configPaths)
	logConfigOverrides(configPaths, strings.EqualFold(cfg.Server.Logs.Level, "debug"))
	validateMaintenanceCleanup(&cfg.Server.Maintenance.Cleanup)
	validatePageContent(&cfg.Server.Branding.Content)
	configDefaults := getDefaultConfig()
	applyDefaults(configDefaults)
	if err := validateCSRFConfig(&cfg.Server.CSRF); err != nil {
		warnInvalidConfigDefault(configPaths, "web.csrf", err)
		cfg.Server.CSRF = configDefaults.Server.CSRF
	}
	if err := validateSEOConfig(cfg.Server.SEO); err != nil {
		log.Printf("Warning: invalid server.seo setting ignored: %v", err)
	}
	if err := validateWebSecurityConfig(cfg.Web.Security); err != nil {
		warnInvalidConfigDefault(configPaths, "security", err)
		cfg.Web.Security = configDefaults.Web.Security
	}
	if !migrationSkipped && cacheURLHasCredentials(cfg.Server.Cache.URL) {
		if err := writeCacheSecret(secretPath, "url", cfg.Server.Cache.URL); err != nil {
			return nil, fmt.Errorf("save cache URL secret: %w", err)
		}
	}
	if !migrationSkipped && cfg.Server.Cache.Password != "" && !cacheURLHasCredentials(cfg.Server.Cache.URL) {
		if err := writeCacheSecret(secretPath, "password", cfg.Server.Cache.Password); err != nil {
			return nil, fmt.Errorf("save cache password secret: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if cacheURLHasCredentials(cfg.Server.Cache.URL) || cfg.Server.Cache.Password != "" {
				if err := removeCacheSecrets(source); err != nil {
					return nil, fmt.Errorf("remove cache credentials from %s: %w", filepath.Base(source), err)
				}
			}
		}
	}
	if secretToken, readErr := readDatabaseToken(secretPath); readErr != nil {
		return nil, fmt.Errorf("read database token secret: %w", readErr)
	} else if secretToken != "" {
		cfg.Server.Database.Token = secretToken
	} else {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			legacyToken, readErr := readDatabaseToken(source)
			if readErr != nil {
				return nil, fmt.Errorf("read database token from %s: %w", filepath.Base(source), readErr)
			}
			if legacyToken != "" {
				cfg.Server.Database.Token = legacyToken
			}
		}
	}
	if driverFor, driverErr := driverForURL(cfg.Server.Database.URL); driverErr == nil && driverFor == "libsql" {
		cleanURL, embeddedToken, ignoredOptions, normalizeErr := normalizeLibSQLConfigURL(cfg.Server.Database.URL)
		if normalizeErr != nil {
			cfg.Server.Database.ConnectionError = "db.url must be a valid libSQL URL"
		} else {
			if embeddedToken != "" {
				if cfg.Server.Database.Token == "" {
					cfg.Server.Database.Token = embeddedToken
				} else if cfg.Server.Database.Token != embeddedToken {
					log.Printf("Warning: db.url token conflicts with db.token; db.token takes precedence")
				}
			}
			if len(ignoredOptions) > 0 {
				log.Printf("Warning: removed unsupported libSQL URL parameters: %s", strings.Join(ignoredOptions, ", "))
			}
			if cleanURL != cfg.Server.Database.URL {
				originalURL := cfg.Server.Database.URL
				cfg.Server.Database.URL = cleanURL
				for _, source := range configPaths {
					if err := replaceDatabaseURL(source, originalURL, cleanURL); err != nil {
						return nil, fmt.Errorf("normalize libSQL URL in %s: %w", filepath.Base(source), err)
					}
				}
			}
		}
	}
	if !migrationSkipped && cfg.Server.Database.Token != "" {
		if err := writeDatabaseTokenSecret(secretPath, cfg.Server.Database.Token); err != nil {
			return nil, fmt.Errorf("save database token to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeDatabaseToken(source); err != nil {
				return nil, fmt.Errorf("remove database token from %s: %w", filepath.Base(source), err)
			}
		}
	}
	// SMTP passwords are loaded only from secrets.yml. Migrate any legacy
	// server.yml value before removing it from the non-secret configuration.
	if secretPassword, secretErr := readSMTPPasswordSecret(secretPath); secretErr != nil {
		return nil, fmt.Errorf("read SMTP password secret: %w", secretErr)
	} else if secretPassword != "" {
		cfg.Server.Notifications.Email.SMTP.Password = secretPassword
	} else {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			legacyPassword, readErr := readSMTPPassword(source)
			if readErr != nil {
				return nil, fmt.Errorf("read SMTP password from %s: %w", filepath.Base(source), readErr)
			}
			if legacyPassword != "" {
				cfg.Server.Notifications.Email.SMTP.Password = legacyPassword
			}
		}
	}
	if !migrationSkipped && cfg.Server.Notifications.Email.SMTP.Password != "" {
		if err := writeSMTPPasswordSecret(secretPath, cfg.Server.Notifications.Email.SMTP.Password); err != nil {
			return nil, fmt.Errorf("move SMTP password to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeSMTPPassword(source); err != nil {
				return nil, fmt.Errorf("remove SMTP password from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if secretKey, readErr := readContactCaptchaSecretFromSources(configPaths, secretPath); readErr != nil {
		return nil, fmt.Errorf("read contact CAPTCHA secret: %w", readErr)
	} else if secretKey != "" {
		cfg.Server.Pages.Contact.CaptchaSecretKey = secretKey
	}
	if !migrationSkipped && cfg.Server.Pages.Contact.CaptchaSecretKey != "" {
		if err := writeContactCaptchaSecret(secretPath, cfg.Server.Pages.Contact.CaptchaSecretKey); err != nil {
			return nil, fmt.Errorf("save contact CAPTCHA secret: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeContactCaptchaSecret(source); err != nil {
				return nil, fmt.Errorf("remove contact CAPTCHA secret from %s: %w", filepath.Base(source), err)
			}
		}
	}
	validateContactCaptchaConfig(&cfg.Server.Pages.Contact)
	validateContactAntispamConfig(&cfg.Server.Pages.Contact.Antispam)
	if err := ValidateTracking(&cfg.Server.Tracking); err != nil {
		warnInvalidConfigDefault(configPaths, "server.tracking", err)
		cfg.Server.Tracking = configDefaults.Server.Tracking
	}
	if err := persistContactWebhookSecrets(secretPath, &cfg.Contact, !migrationSkipped); err != nil {
		return nil, fmt.Errorf("persist contact webhook secrets: %w", err)
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeContactWebhooks(source); err != nil {
				return nil, fmt.Errorf("remove contact webhooks from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if cfg.Server.Metrics.Auth.Tokens == nil {
		cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
	}
	for _, service := range []string{"prometheus", "grafana", "loki"} {
		if strings.TrimSpace(cfg.Server.Metrics.Auth.Tokens[service]) == "" && !cfg.SecretsUnreadable {
			tokenValue, err := generatePrefixedToken("mtr_")
			if err != nil {
				return nil, fmt.Errorf("generate %s metrics token", service)
			}
			cfg.Server.Metrics.Auth.Tokens[service] = tokenValue
			if cfg.Server.Metrics.TokenCreated == nil {
				cfg.Server.Metrics.TokenCreated = make(map[string]bool)
			}
			cfg.Server.Metrics.TokenCreated[service] = true
		}
		if !cfg.SecretsUnreadable && (!migrationSkipped || cfg.Server.Metrics.TokenCreated[service]) {
			if err := writeMetricsTokenSecret(secretPath, service, cfg.Server.Metrics.Auth.Tokens[service]); err != nil {
				return nil, fmt.Errorf("save %s metrics token to secrets.yml: %w", service, err)
			}
		}
	}
	cfg.Server.Metrics.Loki.Token.Pull = cfg.Server.Metrics.Auth.Tokens["loki"]
	for _, secret := range []struct {
		path  []string
		value string
	}{
		{path: []string{"token", "push"}, value: cfg.Server.Metrics.Loki.Token.Push},
		{path: []string{"token", "pull"}, value: cfg.Server.Metrics.Loki.Token.Pull},
		{path: []string{"username"}, value: cfg.Server.Metrics.Loki.Username},
		{path: []string{"password"}, value: cfg.Server.Metrics.Loki.Password},
	} {
		if strings.TrimSpace(secret.value) == "" {
			continue
		}
		if err := writeLokiSecret(secretPath, secret.path, secret.value); err != nil {
			return nil, fmt.Errorf("save Loki credential to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeLokiSecrets(source); err != nil {
				return nil, fmt.Errorf("remove Loki credentials from %s: %w", filepath.Base(source), err)
			}
			if err := removeMetricsTokens(source); err != nil {
				return nil, fmt.Errorf("remove metrics tokens from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if !migrationSkipped && cfg.Server.Token != "" && !operatorTokenIsFromSecrets(configPaths, secretPath) {
		if err := writeOperatorTokenSecret(secretPath, cfg.Server.Token); err != nil {
			return nil, fmt.Errorf("move operator token to secrets.yml: %w", err)
		}
	}
	if cfg.Server.Token == "" && !cfg.SecretsUnreadable {
		tokenValue, err := generateOperatorToken()
		if err != nil {
			return nil, fmt.Errorf("generate operator token: %w", err)
		}
		cfg.Server.Token = tokenValue
		cfg.Server.TokenCreated = true
		if err := writeOperatorTokenSecret(secretPath, tokenValue); err != nil {
			return nil, fmt.Errorf("save generated operator token: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeOperatorToken(source); err != nil {
				return nil, fmt.Errorf("remove operator token from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if !migrationSkipped && cfg.Server.Security.EncryptionKey != "" && !encryptionKeyIsFromSecrets(configPaths, secretPath) {
		if cfg.Server.Security.EncryptionKeyVersion <= 0 {
			cfg.Server.Security.EncryptionKeyVersion = 1
		}
		if err := writeEncryptionKeySecret(secretPath, cfg.Server.Security.EncryptionKey, cfg.Server.Security.EncryptionKeyVersion); err != nil {
			return nil, fmt.Errorf("move encryption key to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped && cfg.Server.Backup.EncryptionPassword != "" && (!backupPasswordIsFromSecrets(configPaths, secretPath) || !backupPasswordSecretIsEncrypted(secretPath)) {
		if err := writeBackupPasswordSecret(secretPath, cfg.Server.Backup.EncryptionPassword); err != nil {
			return nil, fmt.Errorf("move backup encryption password to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeBackupPassword(source); err != nil {
				return nil, fmt.Errorf("remove backup encryption password from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if cfg.Server.Security.EncryptionKey == "" && !cfg.SecretsUnreadable {
		key := make([]byte, 32)
		if _, err := crand.Read(key); err != nil {
			return nil, fmt.Errorf("generate encryption key")
		}
		cfg.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(key)
		for i := range key {
			key[i] = 0
		}
		cfg.Server.Security.EncryptionKeyVersion = 1
		cfg.Server.Security.EncryptionKeyCreated = true
		if err := writeEncryptionKeySecret(secretPath, cfg.Server.Security.EncryptionKey, 1); err != nil {
			return nil, fmt.Errorf("save generated encryption key to secrets.yml: %w", err)
		}
	}
	if cfg.Server.Security.EncryptionKeyVersion <= 0 {
		cfg.Server.Security.EncryptionKeyVersion = 1
	}
	if !migrationSkipped && !encryptionKeyVersionIsFromSecrets(configPaths, secretPath) {
		if err := writeEncryptionKeySecret(secretPath, cfg.Server.Security.EncryptionKey, cfg.Server.Security.EncryptionKeyVersion); err != nil {
			return nil, fmt.Errorf("save encryption key version to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped && cfg.Server.Security.EncryptionKey != "" {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeEncryptionKey(source); err != nil {
				return nil, fmt.Errorf("remove encryption key from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if !migrationSkipped {
		if err := migrateDNSCredentials(secretPath, configPaths, &cfg.Server.SSL.LetsEncrypt, cfg.Server.Security.EncryptionKey); err != nil {
			log.Printf("ERROR configuration migration degraded reason=config_migration_failed: %v", err)
			markConfigMigrationDegraded("config_migration_failed")
		}
	}
	if !migrationSkipped && databaseConnectionHasCredentials(cfg.Server.Database.URL) && !databaseURLIsFromSecrets(configPaths, secretPath) {
		if err := writeDatabaseURLSecret(secretPath, cfg.Server.Database.URL); err != nil {
			return nil, fmt.Errorf("move database credentials to secrets.yml: %w", err)
		}
	}
	if !migrationSkipped && databaseConnectionHasCredentials(cfg.Server.Database.URL) {
		for _, source := range configPaths {
			if source == secretPath {
				continue
			}
			if err := removeDatabaseURL(source); err != nil {
				return nil, fmt.Errorf("remove credentialed database URL from %s: %w", filepath.Base(source), err)
			}
		}
	}
	if !hasSavedConnection {
		if err := seedDatabaseEnvironment(configPath, secretPath, &cfg.Server.Database, hasExplicitDriver); err != nil {
			return nil, err
		}
	} else {
		warnDatabaseEnvironmentIgnored(cfg.Server.Database)
	}
	if savedCacheURL, err := cacheConfigHasSavedURL(configPaths); err != nil {
		return nil, fmt.Errorf("inspect saved cache connection: %w", err)
	} else if !savedCacheURL {
		if err := seedCacheEnvironment(configPath, secretPath, &cfg.Server.Cache); err != nil {
			return nil, err
		}
	} else {
		warnCacheEnvironmentIgnored(cfg.Server.Cache.URL)
	}
	if cfg.Server.Cache.URL != "" {
		if _, err := cache.Normalize(cfg.Server.Cache); err != nil {
			warnInvalidConfigDefault(configPaths, "server.cache", err)
			cfg.Server.Cache = configDefaults.Server.Cache
		}
	}
	i2pEnabledConfigured := cfg.Server.I2P.Enabled != nil
	applyDefaults(cfg)
	if cfg.Server.Database.Driver != "libsql" {
		cfg.Server.Database.Token = ""
	}
	if err := validateOverlayConfig(cfg.Server.Tor, cfg.Server.I2P); err != nil {
		warnInvalidConfigDefault(configPaths, "server.tor", err)
		cfg.Server.Tor = configDefaults.Server.Tor
		cfg.Server.I2P = configDefaults.Server.I2P
	}
	if strings.TrimSpace(cfg.Server.Port) == "" {
		return nil, fmt.Errorf("no available port in the required 64000-64999 range")
	}
	if !primaryConfigExisted {
		if err := seedBrandingEnvironment(configPaths, cfg); err != nil {
			log.Printf("WARNING unable to seed first-run branding settings: %v", err)
		}
	}
	if !primaryConfigExisted && !i2pEnabledConfigured {
		seedI2PEnvironment(cfg)
	}
	if !primaryConfigExisted {
		if err := seedSMTPEnvironment(configPaths, secretPath, cfg); err != nil {
			log.Printf("WARNING unable to seed first-run SMTP settings: %v", err)
		}
	}
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		toWrite := *cfg
		toWrite.Web.UI = WebUIConfig{}
		toWrite.Server.Token = ""
		toWrite.Server.Database.Token = ""
		if databaseConnectionHasCredentials(toWrite.Server.Database.URL) {
			toWrite.Server.Database.URL = ""
		}
		if cacheURLHasCredentials(toWrite.Server.Cache.URL) {
			toWrite.Server.Cache.URL = ""
		}
		toWrite.Server.Cache.Password = ""
		toWrite.Server.Security.EncryptionKey = ""
		toWrite.Server.Security.EncryptionKeyVersion = 0
		toWrite.Server.Backup.EncryptionPassword = ""
		toWrite.Server.Notifications.Email.SMTP.Password = ""
		toWrite.Server.Metrics.Auth.Tokens = nil
		toWrite.Server.Metrics.Loki.Token.Push = ""
		toWrite.Server.Metrics.Loki.Token.Pull = ""
		toWrite.Server.Metrics.Loki.Username = ""
		toWrite.Server.Metrics.Loki.Password = ""
		if err := createDefaultConfig(configPath, &toWrite); err != nil {
			log.Printf("Warning: unable to write default config file")
		}
	}
	return applyEnvironment(cfg)
}

func seedI2PEnvironment(cfg *ServerConfig) {
	value, present := os.LookupEnv("I2P_ENABLED")
	if !present {
		return
	}
	defaultValue := cfg.Server.I2P.Enabled != nil && *cfg.Server.I2P.Enabled
	enabled := ParseBoolOrDefault("i2p.enabled", value, defaultValue)
	cfg.Server.I2P.Enabled = &enabled
}

func seedSMTPEnvironment(configPaths []string, secretPath string, cfg *ServerConfig) error {
	type smtpSeed struct {
		env  string
		path []string
		set  func(string)
	}
	smtp := &cfg.Server.Notifications.Email.SMTP
	values := []smtpSeed{
		{env: "SMTP_HOST", path: []string{"server", "notifications", "email", "smtp", "host"}, set: func(value string) { smtp.Host = strings.TrimSpace(value) }},
		{env: "SMTP_USERNAME", path: []string{"server", "notifications", "email", "smtp", "username"}, set: func(value string) { smtp.Username = value }},
		{env: "SMTP_FROM_NAME", path: []string{"server", "notifications", "email", "from", "name"}, set: func(value string) { cfg.Server.Notifications.Email.From.Name = value }},
		{env: "SMTP_FROM_EMAIL", path: []string{"server", "notifications", "email", "from", "email"}, set: func(value string) { cfg.Server.Notifications.Email.From.Email = value }},
	}
	var selected []struct {
		value string
		set   func(string)
	}
	for _, item := range values {
		value, present := os.LookupEnv(item.env)
		if !present || value == "" || configPathHasKey(configPaths, item.path) {
			continue
		}
		selected = append(selected, struct {
			value string
			set   func(string)
		}{value: value, set: item.set})
	}
	if value, present := os.LookupEnv("SMTP_PORT"); present && strings.TrimSpace(value) != "" {
		key := []string{"server", "notifications", "email", "smtp", "port"}
		if !configPathHasKey(configPaths, key) {
			port, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || port < 1 || port > 65535 {
				log.Printf("Warning: invalid SMTP_PORT; using configured SMTP port")
			} else {
				selected = append(selected, struct {
					value string
					set   func(string)
				}{value: strconv.Itoa(port), set: func(value string) { smtp.Port, _ = strconv.Atoi(value) }})
			}
		}
	}
	if value, present := os.LookupEnv("SMTP_TLS"); present && strings.TrimSpace(value) != "" {
		key := []string{"server", "notifications", "email", "smtp", "tls"}
		mode := strings.ToLower(strings.TrimSpace(value))
		if !configPathHasKey(configPaths, key) {
			if validSMTPMode(mode) {
				selected = append(selected, struct {
					value string
					set   func(string)
				}{value: mode, set: func(value string) { smtp.TLS = value }})
			} else {
				log.Printf("Warning: invalid SMTP_TLS; using configured TLS mode")
			}
		}
	}
	for _, item := range selected {
		item.set(item.value)
	}
	if value, present := os.LookupEnv("SMTP_PASSWORD"); present && value != "" &&
		!configPathHasKey(configPaths, []string{"server", "notifications", "email", "smtp", "password"}) {
		if err := writeSMTPPasswordSecret(secretPath, value); err != nil {
			return err
		}
		smtp.Password = value
	}
	return nil
}

func seedBrandingEnvironment(configPaths []string, cfg *ServerConfig) error {
	values := []struct {
		env string
		key string
		set func(string)
	}{
		{env: "APPLICATION_NAME", key: "title", set: func(value string) { cfg.Server.Branding.Title = value }},
		{env: "APPLICATION_TAGLINE", key: "tagline", set: func(value string) { cfg.Server.Branding.Tagline = value }},
	}
	for _, item := range values {
		value, present := os.LookupEnv(item.env)
		if !present || value == "" || configPathHasKey(configPaths, []string{"branding", item.key}) || configPathHasKey(configPaths, []string{"server", "branding", item.key}) {
			continue
		}
		item.set(value)
	}
	return nil
}

func configPathHasKey(configPaths, keys []string) bool {
	for _, path := range configPaths {
		document, err := readRawConfigNode(path)
		if err != nil {
			continue
		}
		node := &document
		present := true
		for _, key := range keys {
			node = mappingValue(node, key)
			if node == nil {
				present = false
				break
			}
		}
		if present && configNodeHasUsableValue(node) {
			return true
		}
	}
	return false
}

func migrateLegacyConfigFile(path string, laterPaths []string) error {
	steps := []struct {
		name string
		run  func() error
	}{
		{name: "rate-limit settings", run: func() error { return migrateLegacyRateLimitKeys(path) }},
		{name: "scheduler settings", run: func() error { return migrateLegacySchedulerSection(path, laterPaths) }},
		{name: "obsolete admin settings", run: func() error { return removeLegacyAdminSettings(path) }},
		{name: "update branch", run: func() error { return migrateLegacyUpdateBranch(path, laterPaths) }},
		{name: "identity", run: func() error { return migrateLegacyIdentity(path, laterPaths) }},
		{name: "settings", run: func() error { return migrateLegacySettings(path, laterPaths) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			return fmt.Errorf("migrate legacy %s in %s: %w", step.name, filepath.Base(path), err)
		}
	}
	return nil
}

// mergeEarlyServerConfigFile merges listener settings from a drop-in. These values
// are also loaded by the startup path before the privileged listener is bound.
func mergeEarlyServerConfigFile(path string, server *ServerSettings) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	serverNode := mappingValue(&doc, "server")
	if serverNode == nil {
		return nil
	}
	if node, count := mappingValueCount(serverNode, "daemonize"); node != nil && (node.Tag != "!!null" || count != 1) {
		value, valid := earlyBooleanValue(node, count)
		if !valid {
			log.Printf("WARNING configuration file=%s line=%d key=server.daemonize; ignoring invalid layer value", filepath.Base(path), node.Line)
		} else {
			server.Daemonize = value
		}
	}
	if node, count := mappingValueCount(serverNode, "pidfile"); node != nil && (node.Tag != "!!null" || count != 1) {
		value, valid := earlyBooleanValue(node, count)
		if !valid {
			log.Printf("WARNING configuration file=%s line=%d key=server.pidfile; ignoring invalid layer value", filepath.Base(path), node.Line)
		} else {
			server.PIDFile = value
		}
	}
	if node, count := mappingValueCount(serverNode, "address"); node != nil && (node.Tag != "!!null" || count != 1) {
		var value string
		if count != 1 || node.Decode(&value) != nil || strings.TrimSpace(value) == "" {
			log.Printf("WARNING configuration file=%s line=%d key=server.address; ignoring invalid layer value", filepath.Base(path), node.Line)
		} else {
			server.Address = value
		}
	}
	if node, count := mappingValueCount(serverNode, "port"); node != nil && (node.Tag != "!!null" || count != 1) {
		var value string
		if count != 1 || node.Decode(&value) != nil {
			log.Printf("WARNING configuration file=%s line=%d key=server.port; ignoring invalid layer value", filepath.Base(path), node.Line)
			return nil
		}
		if _, err := ParsePorts(value); err != nil {
			log.Printf("WARNING configuration file=%s line=%d key=server.port; ignoring invalid layer value", filepath.Base(path), node.Line)
			return nil
		}
		server.Port = value
	}
	return nil
}

func earlyBooleanValue(node *yaml.Node, count int) (bool, bool) {
	if count != 1 || node.Kind != yaml.ScalarNode {
		return false, false
	}
	var value bool
	err := node.Decode(&value)
	return value, err == nil
}

func mergeBaseURLConfigFile(path string, server *ServerSettings, lowerLayerValue string) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	node, count := mappingValueCount(serverNode, "baseurl")
	if node == nil {
		return nil
	}
	if node.Tag == "!!null" && count == 1 {
		return nil
	}
	value := ""
	if count != 1 || node.Tag == "!!null" || node.Decode(&value) != nil {
		log.Printf("WARNING configuration file=%s line=%d key=server.baseurl; ignoring invalid layer value", filepath.Base(path), node.Line)
		server.BaseURL = lowerLayerValue
		return nil
	}
	normalized, ok := normalizeBaseURL(value)
	if !ok {
		log.Printf("WARNING configuration file=%s line=%d key=server.baseurl; ignoring invalid layer value", filepath.Base(path), node.Line)
		server.BaseURL = lowerLayerValue
		return nil
	}
	server.BaseURL = normalized
	return nil
}

func sanitizeBaseURLConfigData(path string, data []byte) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	serverNode := mappingValue(&document, "server")
	node, count := mappingValueCount(serverNode, "baseurl")
	if node == nil {
		return data, nil
	}
	if node.Tag == "!!null" && count == 1 {
		removeMappingKey(serverNode, "baseurl")
		return yaml.Marshal(&document)
	}
	value := ""
	valid := count == 1 && node.Tag != "!!null" && node.Decode(&value) == nil
	if valid {
		_, valid = normalizeBaseURL(value)
	}
	if valid {
		return data, nil
	}
	log.Printf("Warning: invalid configuration %s:%d key server.baseurl; using default", filepath.Base(path), node.Line)
	node.Kind = yaml.ScalarNode
	node.Tag = "!!str"
	node.Value = "/"
	node.Style = 0
	if count > 1 && serverNode != nil && serverNode.Kind == yaml.MappingNode {
		filtered := make([]*yaml.Node, 0, len(serverNode.Content))
		keptBaseURL := false
		for index := 0; index+1 < len(serverNode.Content); index += 2 {
			keyNode, valueNode := serverNode.Content[index], serverNode.Content[index+1]
			if keyNode.Value == "baseurl" {
				if keptBaseURL {
					continue
				}
				keptBaseURL = true
			}
			filtered = append(filtered, keyNode, valueNode)
		}
		serverNode.Content = filtered
	}
	return yaml.Marshal(&document)
}

func normalizeBaseURL(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "/", true
	}
	if !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\?#\r\n") {
		return "", false
	}
	cleaned, err := paths.SafePath(value)
	if err != nil {
		return "", false
	}
	if cleaned == "" {
		return "/", true
	}
	return "/" + cleaned, true
}

// NormalizeBaseURL validates and canonicalizes a URL path prefix.
func NormalizeBaseURL(value string) (string, error) {
	normalized, ok := normalizeBaseURL(value)
	if !ok {
		return "", fmt.Errorf("base URL must be an origin-relative path prefix")
	}
	return normalized, nil
}

// NormalizeMode maps the documented mode shortcuts to their canonical names.
func NormalizeMode(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "dev", "devel", "development":
		return "development", nil
	case "prod", "production":
		return "production", nil
	case "debug":
		return "debug", nil
	default:
		return "", fmt.Errorf("invalid application mode %q", value)
	}
}

func applyEnvironment(cfg *ServerConfig) (*ServerConfig, error) {
	if value, ok := os.LookupEnv(strings.ToUpper(paths.GetInternalName()) + "_OUTPUT_COLOR"); ok {
		if err := cfg.Output.SetColor(strings.TrimSpace(value)); err != nil {
			log.Printf("Warning: invalid %s_OUTPUT_COLOR; keeping the configured output color", strings.ToUpper(paths.GetInternalName()))
		}
	}
	if value, ok := os.LookupEnv(strings.ToUpper(paths.GetInternalName()) + "_OUTPUT_EMOJI"); ok {
		if err := cfg.Output.SetEmoji(strings.TrimSpace(value)); err != nil {
			log.Printf("Warning: invalid %s_OUTPUT_EMOJI; keeping the configured emoji setting", strings.ToUpper(paths.GetInternalName()))
		}
	}
	if value := strings.TrimSpace(os.Getenv("PORT")); value != "" {
		if _, err := ParsePorts(value); err != nil {
			return nil, fmt.Errorf("PORT must be a port number or HTTP,HTTPS port pair")
		}
		cfg.Server.Port = value
	}
	if value := strings.TrimSpace(os.Getenv("LISTEN")); value != "" {
		cfg.Server.Address = value
	}
	if value := strings.TrimSpace(os.Getenv("MODE")); value != "" {
		mode, err := NormalizeMode(value)
		if err != nil {
			return nil, fmt.Errorf("MODE must be production, development, or debug")
		}
		cfg.Server.Mode = mode
	}
	cfg.MigrationDegraded = configMigrationDegradedReasons()
	snapshot, snapshotErr := persistentConfigYAML(cfg)
	if snapshotErr != nil {
		return nil, fmt.Errorf("snapshot effective configuration: %w", snapshotErr)
	}
	effectiveConfigSnapshot.Lock()
	effectiveConfigSnapshot.path = getConfigPath()
	effectiveConfigSnapshot.data = append([]byte(nil), snapshot...)
	effectiveConfigSnapshot.Unlock()
	cfg.Security = cfg.Server.Security
	return cfg, nil
}

func resetConfigMigrationDegradation() {
	configMigrationDegradation.Lock()
	configMigrationDegradation.reasons = make(map[string]struct{})
	configMigrationDegradation.Unlock()
}

func markConfigMigrationDegraded(reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return
	}
	configMigrationDegradation.Lock()
	configMigrationDegradation.reasons[reason] = struct{}{}
	configMigrationDegradation.Unlock()
}

func configMigrationDegradedReasons() []string {
	configMigrationDegradation.Lock()
	defer configMigrationDegradation.Unlock()
	reasons := make([]string, 0, len(configMigrationDegradation.reasons))
	for reason := range configMigrationDegradation.reasons {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	return reasons
}

func filterUnknownConfigFields(document *yaml.Node, valueType reflect.Type, source, prefix string) {
	if valueType == nil || document == nil {
		return
	}
	if valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	unmarshalerType := reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()
	customUnmarshal := valueType.Implements(unmarshalerType) || reflect.PointerTo(valueType).Implements(unmarshalerType)
	if customUnmarshal && valueType != reflect.TypeOf(ContactRoleConfig{}) {
		return
	}
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		filterUnknownConfigFields(document.Content[0], valueType, source, prefix)
		return
	}
	switch valueType.Kind() {
	case reflect.Struct:
		if document.Kind != yaml.MappingNode {
			return
		}
		fields := make(map[string]reflect.Type, valueType.NumField())
		for index := 0; index < valueType.NumField(); index++ {
			field := valueType.Field(index)
			if field.PkgPath != "" {
				continue
			}
			name := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = strings.ToLower(field.Name)
			}
			fields[name] = field.Type
		}
		counts := make(map[string]int, len(document.Content)/2)
		for index := 0; index+1 < len(document.Content); index += 2 {
			counts[document.Content[index].Value]++
		}
		filtered := make([]*yaml.Node, 0, len(document.Content))
		for index := 0; index+1 < len(document.Content); index += 2 {
			keyNode, valueNode := document.Content[index], document.Content[index+1]
			fieldName := keyNode.Value
			if valueType == reflect.TypeOf(ServerConfig{}) && prefix == "" && fieldName == "backup" {
				continue
			}
			keyPath := fieldName
			if prefix != "" {
				keyPath = prefix + "." + fieldName
			}
			fieldType, exists := fields[fieldName]
			if !exists {
				log.Printf("WARNING invalid configuration file=%s line=%d key=%s; using the field default", filepath.Base(source), keyNode.Line, keyPath)
				continue
			}
			if counts[fieldName] > 1 {
				if counts[fieldName] == 2 {
					log.Printf("WARNING invalid configuration file=%s line=%d key=%s; duplicate key uses the field default", filepath.Base(source), keyNode.Line, keyPath)
				}
				continue
			}
			if valueNode.Tag == "!!null" {
				continue
			}
			filtered = append(filtered, keyNode, valueNode)
			filterUnknownConfigFields(valueNode, fieldType, source, keyPath)
		}
		document.Content = filtered
	case reflect.Map:
		if document.Kind != yaml.MappingNode {
			return
		}
		for index := 1; index < len(document.Content); index += 2 {
			filterUnknownConfigFields(document.Content[index], valueType.Elem(), source, prefix)
		}
	case reflect.Slice, reflect.Array:
		for _, child := range document.Content {
			filterUnknownConfigFields(child, valueType.Elem(), source, prefix)
		}
	}
}

func filterInvalidConfigValues(document *yaml.Node, valueType reflect.Type, source, prefix string) {
	if document == nil || valueType == nil {
		return
	}
	if valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	unmarshalerType := reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()
	if valueType.Implements(unmarshalerType) || reflect.PointerTo(valueType).Implements(unmarshalerType) {
		return
	}
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		filterInvalidConfigValues(document.Content[0], valueType, source, prefix)
		return
	}
	if valueType.Kind() != reflect.Struct || document.Kind != yaml.MappingNode {
		return
	}
	fields := make(map[string]reflect.Type, valueType.NumField())
	for index := 0; index < valueType.NumField(); index++ {
		field := valueType.Field(index)
		if field.PkgPath != "" {
			continue
		}
		name := strings.Split(field.Tag.Get("yaml"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		fields[name] = field.Type
	}
	filtered := make([]*yaml.Node, 0, len(document.Content))
	for index := 0; index+1 < len(document.Content); index += 2 {
		keyNode, valueNode := document.Content[index], document.Content[index+1]
		fieldType, known := fields[keyNode.Value]
		if !known {
			filtered = append(filtered, keyNode, valueNode)
			continue
		}
		keyPath := keyNode.Value
		if prefix != "" {
			keyPath = prefix + "." + keyPath
		}
		if keyPath == "web.custom_domains.max" {
			var maximum int
			if err := valueNode.Decode(&maximum); err == nil && maximum < 0 {
				log.Printf("WARNING invalid configuration file=%s line=%d key=%s; ignoring this layer value", filepath.Base(source), valueNode.Line, keyPath)
				continue
			}
		}
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		fieldUsesYAMLUnmarshaler := fieldType.Implements(unmarshalerType) || reflect.PointerTo(fieldType).Implements(unmarshalerType)
		if fieldType.Kind() == reflect.Struct && valueNode.Kind == yaml.MappingNode && !fieldUsesYAMLUnmarshaler {
			filterInvalidConfigValues(valueNode, fieldType, source, keyPath)
			filtered = append(filtered, keyNode, valueNode)
			continue
		}
		candidate := reflect.New(fieldType)
		if err := valueNode.Decode(candidate.Interface()); err != nil {
			log.Printf("WARNING invalid configuration file=%s line=%d key=%s; ignoring this layer value", filepath.Base(source), valueNode.Line, keyPath)
			continue
		}
		filtered = append(filtered, keyNode, valueNode)
	}
	document.Content = filtered
}

func logConfigDropInOrder(configPaths []string, primaryPath, secretPath string) {
	order := 0
	for _, source := range configPaths {
		if source == primaryPath || source == secretPath {
			continue
		}
		order++
		log.Printf("INFO configuration drop-in loaded order=%d file=%s", order, filepath.Base(source))
	}
}

func logConfigOverrides(configPaths []string, debug bool) {
	if !debug {
		return
	}
	winners := make(map[string]string)
	for _, source := range configPaths {
		data, err := readConfigFile(source)
		if err != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(data, &document) != nil {
			continue
		}
		keys := make(map[string]struct{})
		flattenConfigKeys(&document, "", keys)
		for key := range keys {
			if previous, exists := winners[key]; exists && previous != source {
				log.Printf("DEBUG configuration override key=%s winner=%s", key, filepath.Base(source))
			}
			winners[key] = source
		}
	}
}

func flattenConfigKeys(node *yaml.Node, prefix string, keys map[string]struct{}) {
	if node == nil {
		return
	}
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			flattenConfigKeys(child, prefix, keys)
		}
		return
	}
	if node.Kind != yaml.MappingNode {
		if prefix != "" {
			keys[prefix] = struct{}{}
		}
		return
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index].Value
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		value := node.Content[index+1]
		if value.Kind == yaml.MappingNode || value.Kind == yaml.DocumentNode {
			flattenConfigKeys(value, path, keys)
		} else {
			keys[path] = struct{}{}
		}
	}
}

func warnInvalidConfigDefault(configPaths []string, key string, cause error) {
	filename, line := "server.yml", 0
	for _, source := range configPaths {
		data, err := os.ReadFile(source)
		if err != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(data, &document) != nil {
			continue
		}
		if currentLine := configKeyLine(&document, key); currentLine > 0 {
			filename, line = filepath.Base(source), currentLine
		}
	}
	log.Printf("WARNING invalid configuration file=%s line=%d key=%s; using defaults: %v", filename, line, key, cause)
}

func configKeyLine(document *yaml.Node, dottedKey string) int {
	if document == nil {
		return 0
	}
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		document = document.Content[0]
	}
	node := document
	parts := strings.Split(dottedKey, ".")
	for index, part := range parts {
		if node.Kind != yaml.MappingNode {
			return 0
		}
		found := false
		for pair := 0; pair+1 < len(node.Content); pair += 2 {
			if node.Content[pair].Value != part {
				continue
			}
			if index == len(parts)-1 {
				return node.Content[pair].Line
			}
			node = node.Content[pair+1]
			found = true
			break
		}
		if !found {
			return 0
		}
	}
	return 0
}

func validSMTPMode(mode string) bool {
	switch mode {
	case "auto", "starttls", "tls", "none":
		return true
	}
	return false
}

// migrateYamlToYml migrates config from .yaml to .yml extension
func migrateYamlToYml(ymlPath string) {
	yamlPath := ymlPath[:len(ymlPath)-4] + ".yaml" // Replace .yml with .yaml

	// Check if .yaml exists and .yml doesn't
	if _, err := os.Stat(yamlPath); err == nil {
		if _, err := os.Stat(ymlPath); os.IsNotExist(err) {
			// Migrate .yaml to .yml
			if err := os.Rename(yamlPath, ymlPath); err != nil {
				log.Printf("Warning: failed to migrate %s to %s: %v", yamlPath, ymlPath, err)
			} else {
				log.Printf("Migrated config from %s to %s", yamlPath, ymlPath)
			}
		}
	}
}

// applyDefaults applies default values for missing config fields
func applyDefaults(cfg *ServerConfig) {
	if strings.TrimSpace(cfg.Server.Lang) == "" {
		cfg.Server.Lang = "auto"
	}
	applyI18nDefaults(&cfg.Server.I18n)
	if cfg.Server.CSRF.Enabled == nil {
		cfg.Server.CSRF.Enabled = boolSetting(true)
	}
	if strings.TrimSpace(cfg.Server.CSRF.Secure) == "" {
		cfg.Server.CSRF.Secure = "auto"
	}
	if normalized, ok := normalizeBaseURL(cfg.Server.BaseURL); ok {
		cfg.Server.BaseURL = normalized
	} else {
		log.Printf("Warning: invalid server.baseurl; using default /")
		cfg.Server.BaseURL = "/"
	}
	if strings.TrimSpace(cfg.Server.Limits.MaxBodySize) == "" {
		cfg.Server.Limits.MaxBodySize = "10MB"
	}
	if cfg.Server.Limits.MaxActiveRequests < 0 || cfg.Server.Limits.MaxActiveRequests > 65536 {
		cfg.Server.Limits.MaxActiveRequests = RequestLimitsConfig{}.MaxActiveRequestsValue()
	}
	if requestTimeout(cfg.Server.Limits.ReadTimeout, 0) == 0 {
		cfg.Server.Limits.ReadTimeout = "30s"
	}
	if requestTimeout(cfg.Server.Limits.WriteTimeout, 0) == 0 {
		cfg.Server.Limits.WriteTimeout = "30s"
	}
	if requestTimeout(cfg.Server.Limits.IdleTimeout, 0) == 0 {
		cfg.Server.Limits.IdleTimeout = "120s"
	}
	if cfg.Server.Tor.MaxCircuits == 0 {
		cfg.Server.Tor.MaxCircuits = 32
	}
	if cfg.Server.Tor.StartupTimeout == 0 {
		cfg.Server.Tor.StartupTimeout = 60
	}
	if cfg.Server.Tor.CircuitTimeout == 0 {
		cfg.Server.Tor.CircuitTimeout = 60
	}
	if cfg.Server.Tor.BootstrapTimeout == 0 {
		cfg.Server.Tor.BootstrapTimeout = 180
	}
	if cfg.Server.Tor.SafeLogging == nil {
		cfg.Server.Tor.SafeLogging = boolSetting(true)
	}
	if cfg.Server.Tor.MaxStreamsPerCircuit == 0 {
		cfg.Server.Tor.MaxStreamsPerCircuit = 100
	}
	if cfg.Server.Tor.CloseCircuitOnLimit == nil {
		cfg.Server.Tor.CloseCircuitOnLimit = boolSetting(true)
	}
	if cfg.Server.Tor.NumIntroPoints == 0 {
		cfg.Server.Tor.NumIntroPoints = 3
	}
	if cfg.Server.Tor.BandwidthRate == "" {
		cfg.Server.Tor.BandwidthRate = "1 MB"
	}
	if cfg.Server.Tor.BandwidthBurst == "" {
		cfg.Server.Tor.BandwidthBurst = "2 MB"
	}
	if cfg.Server.Tor.MaxMonthlyBandwidth == "" {
		cfg.Server.Tor.MaxMonthlyBandwidth = "100 GB"
	}
	if cfg.Server.Tor.VirtualPort == 0 {
		cfg.Server.Tor.VirtualPort = 80
	}
	if cfg.Server.I2P.Enabled == nil {
		cfg.Server.I2P.Enabled = boolSetting(paths.IsContainer())
	}
	if cfg.Server.I2P.SAMAddress == "" {
		cfg.Server.I2P.SAMAddress = "127.0.0.1:7656"
	}
	if cfg.Server.I2P.VirtualPort == 0 {
		cfg.Server.I2P.VirtualPort = 80
	}
	if cfg.Server.I2P.InboundLength == 0 {
		cfg.Server.I2P.InboundLength = 3
	}
	if cfg.Server.I2P.OutboundLength == 0 {
		cfg.Server.I2P.OutboundLength = 3
	}
	if cfg.Server.I2P.InboundQuantity == 0 {
		cfg.Server.I2P.InboundQuantity = 5
	}
	if cfg.Server.I2P.OutboundQuantity == 0 {
		cfg.Server.I2P.OutboundQuantity = 5
	}
	if cfg.Server.I2P.SignatureType == 0 {
		cfg.Server.I2P.SignatureType = 7
	}
	if cfg.Server.I2P.BootstrapTimeout == 0 {
		cfg.Server.I2P.BootstrapTimeout = 300
	}
	if cfg.Server.SEO.Sitemap.MaxURLs == 0 {
		cfg.Server.SEO.Sitemap.MaxURLs = 50000
	}
	if cfg.Server.SEO.Sitemap.MaxURLs < 1 || cfg.Server.SEO.Sitemap.MaxURLs > 50000 {
		log.Printf("WARN: server.seo.sitemap.max_urls invalid; using default 50000")
		cfg.Server.SEO.Sitemap.MaxURLs = 50000
	}
	if cfg.Server.SEO.Feed.MaxItems == 0 {
		cfg.Server.SEO.Feed.MaxItems = 50
	}
	if cfg.Server.SEO.Feed.MaxItems < 1 || cfg.Server.SEO.Feed.MaxItems > 200 {
		log.Printf("WARN: server.seo.feed.max_items invalid; using default 50")
		cfg.Server.SEO.Feed.MaxItems = 50
	}
	if strings.TrimSpace(cfg.Data.CVE.Source) == "" {
		cfg.Data.CVE.Source = "https://nvd.nist.gov/feeds/json/cve/2.0"
	}
	if strings.TrimSpace(cfg.Data.Trivy.Source) == "" {
		cfg.Data.Trivy.Source = "ghcr.io/aquasecurity/trivy-db:2"
	}
	if cfg.Server.Security.Blocklists.Action == "" {
		cfg.Server.Security.Blocklists.Action = "reject"
	}
	for _, role := range []*ContactRoleConfig{&cfg.Contact.Admin, &cfg.Contact.Security, &cfg.Contact.Abuse, &cfg.Contact.General} {
		if role.Webhooks == nil {
			role.Webhooks = defaultContactWebhooks()
		} else {
			for transport := range defaultContactWebhooks() {
				if _, ok := role.Webhooks[transport]; !ok {
					role.Webhooks[transport] = ""
				}
			}
		}
	}
	retention := &cfg.Server.Backup.Retention
	if strings.TrimSpace(cfg.Server.Restore.MaxArchiveSize) == "" {
		cfg.Server.Restore.MaxArchiveSize = "20GB"
	} else if _, err := parseRequestBodySize(cfg.Server.Restore.MaxArchiveSize); err != nil {
		log.Printf("WARN: server.restore.max_archive_size invalid; using default 20GB")
		cfg.Server.Restore.MaxArchiveSize = "20GB"
	}
	if strings.TrimSpace(cfg.Server.Restore.MaxExpandedSize) == "" {
		cfg.Server.Restore.MaxExpandedSize = "50GB"
	} else if _, err := parseRequestBodySize(cfg.Server.Restore.MaxExpandedSize); err != nil {
		log.Printf("WARN: server.restore.max_expanded_size invalid; using default 50GB")
		cfg.Server.Restore.MaxExpandedSize = "50GB"
	}
	if cfg.Server.Restore.MaxFiles <= 0 {
		if cfg.Server.Restore.MaxFiles < 0 {
			log.Printf("WARN: server.restore.max_files invalid; using default 1000000")
		}
		cfg.Server.Restore.MaxFiles = 1_000_000
	}
	if cfg.Server.Restore.MaxPathLength <= 0 {
		if cfg.Server.Restore.MaxPathLength < 0 {
			log.Printf("WARN: server.restore.max_path_length invalid; using default 4096")
		}
		cfg.Server.Restore.MaxPathLength = 4096
	}
	if retention.MaxBackups < 1 || retention.MaxBackups > 365 {
		log.Printf("WARN: server.backup.retention.max_backups: %d invalid, using default 1", retention.MaxBackups)
		retention.MaxBackups = 1
	} else if retention.MaxBackups > 7 {
		log.Printf("WARN: server.backup.retention.max_backups: %d exceeds recommended 7", retention.MaxBackups)
	}
	for _, option := range []struct {
		name  string
		value *int
		max   int
	}{{"keep_weekly", &retention.KeepWeekly, 52}, {"keep_monthly", &retention.KeepMonthly, 12}, {"keep_yearly", &retention.KeepYearly, 10}} {
		if *option.value < 0 || *option.value > option.max {
			log.Printf("WARN: server.backup.retention.%s: %d invalid, using default 0", option.name, *option.value)
			*option.value = 0
		}
	}
	if retention.KeepWeekly > 8 {
		log.Printf("WARN: server.backup.retention.keep_weekly: %d exceeds recommended 8", retention.KeepWeekly)
	}
	if retention.KeepMonthly > 12 {
		log.Printf("WARN: server.backup.retention.keep_monthly: %d exceeds recommended 12", retention.KeepMonthly)
	}
	if retention.KeepYearly > 2 {
		log.Printf("WARN: server.backup.retention.keep_yearly: %d exceeds recommended 2", retention.KeepYearly)
	}
	if strings.TrimSpace(retention.MaxTotalSize) == "" {
		retention.MaxTotalSize = "10%"
	} else if !validBackupRetentionSize(retention.MaxTotalSize) {
		log.Printf("WARN: server.backup.retention.max_total_size: invalid value, using default 10%%")
		retention.MaxTotalSize = "10%"
	}
	smtp := &cfg.Server.Notifications.Email.SMTP
	if smtp.Port <= 0 || smtp.Port > 65535 {
		smtp.Port = 587
	}
	if !validSMTPMode(strings.ToLower(strings.TrimSpace(smtp.TLS))) {
		if smtp.TLS != "" {
			log.Printf("Warning: invalid server.notifications.email.smtp.tls; using auto")
		}
		smtp.TLS = "auto"
	} else {
		smtp.TLS = strings.ToLower(strings.TrimSpace(smtp.TLS))
	}
	if strings.TrimSpace(cfg.CLI.BinaryDownload.Dir) == "" {
		cfg.CLI.BinaryDownload.Dir = filepath.Join(paths.GetDataDir(), "cli")
	}
	if normalized, err := paths.SafeDirPath(cfg.CLI.BinaryDownload.Dir); err != nil {
		log.Printf("Warning: invalid cli.binary_download.dir; using default")
		cfg.CLI.BinaryDownload.Dir = filepath.Join(paths.GetDataDir(), "cli")
	} else {
		cfg.CLI.BinaryDownload.Dir = normalized
	}
	// Server defaults
	if cfg.Server.Address == "" {
		cfg.Server.Address = "[::]"
	}
	if strings.TrimSpace(cfg.Server.Port) == "" {
		cfg.Server.Port = strconv.Itoa(defaultServerPort(paths.IsContainer()))
	}
	if cfg.Server.FQDN == "" {
		if hostname, err := os.Hostname(); err == nil {
			cfg.Server.FQDN = hostname
		} else {
			cfg.Server.FQDN = "localhost"
		}
	}
	if cfg.Contact.Security.Email == "security@{fqdn}" {
		cfg.Contact.Security.Email = "security@" + strings.TrimSpace(cfg.Server.FQDN)
	}
	if cfg.Contact.Admin.Email == "webmaster@{fqdn}" || strings.TrimSpace(cfg.Contact.Admin.Email) == "" {
		cfg.Contact.Admin.Email = "webmaster@" + strings.TrimSpace(cfg.Server.FQDN)
	}
	if strings.TrimSpace(cfg.Server.Notifications.Email.From.Name) == "" {
		cfg.Server.Notifications.Email.From.Name = strings.TrimSpace(cfg.Server.Title)
		if cfg.Server.Notifications.Email.From.Name == "" {
			cfg.Server.Notifications.Email.From.Name = "jokes"
		}
	}
	fqdn := strings.TrimSpace(cfg.Server.FQDN)
	if strings.TrimSpace(cfg.Server.Notifications.Email.From.Email) == "" && fqdn != "" && !strings.EqualFold(fqdn, "localhost") {
		cfg.Server.Notifications.Email.From.Email = "no-reply@" + fqdn
	}

	// Mode defaults
	if cfg.Server.Mode == "" {
		cfg.Server.Mode = "production"
	}
	if cfg.Server.Debug.Pprof == nil {
		cfg.Server.Debug.Pprof = boolSetting(true)
	}
	if cfg.Server.Debug.LogQueries == nil {
		cfg.Server.Debug.LogQueries = boolSetting(true)
	}
	if cfg.Server.Debug.LogCache == nil {
		cfg.Server.Debug.LogCache = boolSetting(true)
	}
	if cfg.Server.Debug.LogBodies == nil {
		cfg.Server.Debug.LogBodies = boolSetting(false)
	}
	if strings.TrimSpace(cfg.Server.Debug.MaxBodyLogSize) == "" {
		cfg.Server.Debug.MaxBodyLogSize = "10KB"
	}
	if _, err := parseRequestBodySize(cfg.Server.Debug.MaxBodyLogSize); err != nil {
		log.Printf("Warning: invalid server.debug.max_body_log_size; using default")
		cfg.Server.Debug.MaxBodyLogSize = "10KB"
	}
	if cfg.Server.Debug.BlockProfileRate < 0 {
		log.Printf("Warning: invalid server.debug.block_profile_rate; using default")
		cfg.Server.Debug.BlockProfileRate = 1
	} else if cfg.Server.Debug.BlockProfileRate == 0 && !cfg.Server.Debug.blockProfileRateSet {
		cfg.Server.Debug.BlockProfileRate = 1
	}
	if cfg.Server.Debug.MutexProfileFraction < 0 {
		log.Printf("Warning: invalid server.debug.mutex_profile_fraction; using default")
		cfg.Server.Debug.MutexProfileFraction = 1
	} else if cfg.Server.Debug.MutexProfileFraction == 0 && !cfg.Server.Debug.mutexProfileRateSet {
		cfg.Server.Debug.MutexProfileFraction = 1
	}
	if cfg.Server.Debug.RuntimeEndpoints == nil {
		cfg.Server.Debug.RuntimeEndpoints = boolSetting(true)
	}
	if cfg.Server.Update.Branch == "" {
		cfg.Server.Update.Branch = "stable"
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Server.Update.Branch)) {
	case "stable":
		cfg.Server.Update.Branch = "stable"
	case "beta":
		cfg.Server.Update.Branch = "beta"
	case "devel", "daily", "rolling", "dev", "development":
		cfg.Server.Update.Branch = "devel"
	default:
		log.Printf("Warning: invalid server.update.branch; using stable")
		cfg.Server.Update.Branch = "stable"
	}
	if cfg.Server.Update.DeferDays < 0 || cfg.Server.Update.DeferDays > 365 {
		log.Printf("Warning: invalid server.update.defer_days; using 0")
		cfg.Server.Update.DeferDays = 0
	}
	rawDriver := strings.ToLower(strings.TrimSpace(cfg.Server.Database.Driver))
	cfg.Server.Database.Driver = normalizeDriver(rawDriver)
	if rawDriver != "" && cfg.Server.Database.Driver == "" {
		log.Printf("Warning: invalid server.database.driver; using sqlite")
		cfg.Server.Database.Driver = "sqlite"
	}
	if strings.TrimSpace(cfg.Server.Database.URL) != "" {
		urlDriver, err := driverForURL(cfg.Server.Database.URL)
		if err != nil {
			urlDriver, err = driverForNativeString(cfg.Server.Database.URL)
		}
		if err != nil {
			cfg.Server.Database.ConnectionError = "db.url must use a supported URL or driver's native connection form"
		} else {
			if cfg.Server.Database.Driver != "" && normalizeDriver(cfg.Server.Database.Driver) != urlDriver {
				log.Printf("Warning: db.url form selects the database driver; db.driver is ignored")
			}
			cfg.Server.Database.Driver = urlDriver
			cfg.Server.Database.ConnectionError = ""
		}
	}
	if cfg.Server.Database.Driver == "" {
		switch {
		case strings.HasPrefix(strings.ToLower(cfg.Server.Database.URL), "libsql://"), strings.HasPrefix(strings.ToLower(cfg.Server.Database.URL), "https://"):
			cfg.Server.Database.Driver = "libsql"
		default:
			cfg.Server.Database.Driver = "sqlite"
		}
	}
	if !supportedDatabaseDriver(cfg.Server.Database.Driver) {
		log.Printf("Warning: invalid server.database.driver; using sqlite")
		cfg.Server.Database.Driver = "sqlite"
	}
	if cfg.Server.Database.Driver != "sqlite" && strings.TrimSpace(cfg.Server.Database.URL) == "" && strings.TrimSpace(cfg.Server.Database.Host) == "" {
		cfg.Server.Database.ConnectionError = "db.url or db.host is required for the selected database driver"
	}
	if cfg.Server.Tokens.MaxLinked <= 0 {
		cfg.Server.Tokens.MaxLinked = 25
	}
	if cfg.Server.Tokens.CookieMaxAge == "" {
		cfg.Server.Tokens.CookieMaxAge = "1y"
	}
	if cfg.Server.Tokens.IdlePurgeDays < 0 {
		log.Printf("Warning: invalid server.tokens.idle_purge_days; using 0")
		cfg.Server.Tokens.IdlePurgeDays = 0
	}
	if cfg.Server.TrustedProxies.ClientIPHeader == "" {
		cfg.Server.TrustedProxies.ClientIPHeader = "auto"
	} else if !validClientIPHeader(cfg.Server.TrustedProxies.ClientIPHeader) {
		log.Printf("Warning: invalid server.trusted_proxies.client_ip_header; using auto")
		cfg.Server.TrustedProxies.ClientIPHeader = "auto"
	}
	if cfg.Server.Database.URL == "" && cfg.Server.Database.ConnectionError == "" && strings.EqualFold(cfg.Server.Database.Driver, "sqlite") {
		if host := strings.TrimSpace(cfg.Server.Database.Host); host != "" && host != "localhost" {
			pathValue, pathErr := sqliteDatabasePath(host)
			if pathErr != nil {
				cfg.Server.Database.ConnectionError = "db.host must be a file URL or absolute SQLite path"
			} else {
				cfg.Server.Database.URL = pathValue
			}
		} else {
			cfg.Server.Database.URL = filepath.Join(paths.GetDatabaseDir(), "server.db")
		}
	}
	if cfg.Server.Database.URL == "" && cfg.Server.Database.ConnectionError == "" {
		connection, connectionErr := cfg.Server.Database.ConnectionString()
		if connectionErr != nil {
			cfg.Server.Database.ConnectionError = connectionErr.Error()
		} else {
			cfg.Server.Database.URL = connection
		}
	}
	if cfg.Server.Database.Pool.MaxOpen <= 0 {
		cfg.Server.Database.Pool.MaxOpen = 25
	}
	if cfg.Server.Database.Pool.MaxIdle < 0 || cfg.Server.Database.Pool.MaxIdle > cfg.Server.Database.Pool.MaxOpen {
		cfg.Server.Database.Pool.MaxIdle = 5
	}
	if cfg.Server.Database.Pool.MaxIdle == 0 {
		cfg.Server.Database.Pool.MaxIdle = 5
	}
	if cfg.Server.Database.Pool.MaxIdle > cfg.Server.Database.Pool.MaxOpen {
		cfg.Server.Database.Pool.MaxIdle = cfg.Server.Database.Pool.MaxOpen
	}
	if cfg.Server.Database.Pool.MaxLifetime == "" {
		cfg.Server.Database.Pool.MaxLifetime = "5m"
	}
	if cfg.Server.Database.Pool.MaxIdleTime == "" {
		cfg.Server.Database.Pool.MaxIdleTime = "1m"
	}
	setDurationDefault(&cfg.Server.Database.Pool.MaxLifetime, "5m", "db.pool.max_lifetime")
	setDurationDefault(&cfg.Server.Database.Pool.MaxIdleTime, "1m", "db.pool.max_idle_time")
	if cfg.Server.Database.Cache.Path == "" {
		cfg.Server.Database.Cache.Path = filepath.Join(paths.GetDatabaseDir(), "cache.db")
	}
	if normalized, err := paths.SafeDirPath(cfg.Server.Database.Cache.Path); err != nil {
		log.Printf("Warning: invalid server.database.cache.path; using default")
		cfg.Server.Database.Cache.Path = filepath.Join(paths.GetDatabaseDir(), "cache.db")
	} else {
		cfg.Server.Database.Cache.Path = normalized
	}
	if cfg.Server.Database.Cache.SyncInterval == "" {
		cfg.Server.Database.Cache.SyncInterval = "30s"
	}
	if cfg.Server.Database.Cache.MaxAge == "" {
		cfg.Server.Database.Cache.MaxAge = "1h"
	}
	setDurationDefault(&cfg.Server.Database.Cache.SyncInterval, "30s", "server.database.cache.sync_interval")
	setDurationDefault(&cfg.Server.Database.Cache.MaxAge, "1h", "server.database.cache.max_age")

	// Rate limit defaults
	setRateLimitDefaults(&cfg.Server.RateLimit)
	if normalized, err := cache.Normalize(cfg.Server.Cache); err != nil {
		log.Printf("WARNING invalid server.cache configuration; using defaults")
		cfg.Server.Cache = defaultCacheConfig()
	} else {
		cfg.Server.Cache = normalized
	}

	// Logs defaults
	if cfg.Server.Logs.Level == "" {
		cfg.Server.Logs.FollowMode = true
		if cfg.Server.Mode == "development" || cfg.Server.Mode == "debug" {
			cfg.Server.Logs.Level = "debug"
		} else {
			cfg.Server.Logs.Level = "info"
		}
	} else {
		cfg.Server.Logs.Level = strings.ToLower(strings.TrimSpace(cfg.Server.Logs.Level))
		if cfg.Server.Logs.Level != "debug" && cfg.Server.Logs.Level != "info" && cfg.Server.Logs.Level != "warn" && cfg.Server.Logs.Level != "error" {
			log.Printf("Warning: invalid server.logs.level; following server.mode")
			if cfg.Server.Mode == "development" || cfg.Server.Mode == "debug" {
				cfg.Server.Logs.Level = "debug"
			} else {
				cfg.Server.Logs.Level = "info"
			}
		}
	}
	if cfg.Server.Logs.Access == "" {
		cfg.Server.Logs.Access = "access.log"
	}
	if cfg.Server.Logs.Server == "" {
		cfg.Server.Logs.Server = "server.log"
	}
	if cfg.Server.Logs.Syslog.Transport == "" {
		cfg.Server.Logs.Syslog.Transport = "udp"
	}
	if cfg.Server.Logs.Syslog.AppName == "" {
		cfg.Server.Logs.Syslog.AppName = "jokes"
	}
	if cfg.Server.Logs.Syslog.Facility == "" {
		cfg.Server.Logs.Syslog.Facility = "user"
	}
	if cfg.Server.Logs.Syslog.TLSVerifyPeer == nil {
		verifyPeer := true
		cfg.Server.Logs.Syslog.TLSVerifyPeer = &verifyPeer
	}

	// SSL defaults
	if cfg.Server.SSL.LetsEncrypt.Email == "" {
		cfg.Server.SSL.LetsEncrypt.Email = cfg.Contact.Admin.Email
	}
	if cfg.Server.SSL.MinVersion == "" {
		cfg.Server.SSL.MinVersion = "TLS1.2"
	}
	if cfg.Server.SSL.LetsEncrypt.Challenge == "" {
		cfg.Server.SSL.LetsEncrypt.Challenge = "http-01"
	}

	// Scheduler defaults
	if cfg.Server.Schedule.Timezone == "" {
		cfg.Server.Schedule.Timezone = "America/New_York"
	}
	if cfg.Server.Schedule.CatchUpWindow == "" {
		cfg.Server.Schedule.CatchUpWindow = "1h"
	}
	setDurationDefault(&cfg.Server.Schedule.CatchUpWindow, "1h", "scheduler.catch_up_window")
	if cfg.Server.Schedule.Tasks == nil {
		cfg.Server.Schedule.Tasks = defaultSchedulerTasks()
	} else {
		defaults := defaultSchedulerTasks()
		for name, defaultTask := range defaults {
			configured, exists := cfg.Server.Schedule.Tasks[name]
			if !exists {
				cfg.Server.Schedule.Tasks[name] = defaultTask
				continue
			}
			if configured.Schedule == "" {
				configured.Schedule = defaultTask.Schedule
			}
			if configured.RetryDelay == "" {
				configured.RetryDelay = defaultTask.RetryDelay
			}
			if configured.RetryOnFail == nil {
				configured.RetryOnFail = defaultTask.RetryOnFail
			}
			if configured.Enabled == nil {
				configured.Enabled = defaultTask.Enabled
			}
			if configured.Enabled != nil && !*configured.Enabled && isCriticalSchedulerTask(name) {
				log.Printf("Warning: scheduler.%s cannot be disabled", name)
				enabled := true
				configured.Enabled = &enabled
			}
			cfg.Server.Schedule.Tasks[name] = configured
		}
		if cfg.Server.Security.Reports.RetentionDays <= 0 {
			cfg.Server.Security.Reports.RetentionDays = 365
		}
	}
	for name, configured := range cfg.Server.Schedule.Tasks {
		setDurationDefault(&configured.Timeout, defaultSchedulerTaskTimeout(configured.Schedule, cfg.Server.Schedule.Timezone), "scheduler."+name+".timeout")
		cfg.Server.Schedule.Tasks[name] = configured
	}

	// Metrics defaults
	if cfg.Server.Metrics.Auth.Tokens == nil {
		cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
	}
	if cfg.Server.Metrics.Root.Enabled == nil {
		enabled := true
		cfg.Server.Metrics.Root.Enabled = &enabled
	}
	if cfg.Server.Metrics.DurationBuckets == nil {
		cfg.Server.Metrics.DurationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	} else if !validHistogramBuckets(cfg.Server.Metrics.DurationBuckets) {
		log.Printf("Warning: invalid server.metrics.duration_buckets; using defaults")
		cfg.Server.Metrics.DurationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	}
	if cfg.Server.Metrics.SizeBuckets == nil {
		cfg.Server.Metrics.SizeBuckets = []float64{100, 1000, 10000, 100000, 1000000, 10000000}
	} else if !validHistogramBuckets(cfg.Server.Metrics.SizeBuckets) {
		log.Printf("Warning: invalid server.metrics.size_buckets; using defaults")
		cfg.Server.Metrics.SizeBuckets = []float64{100, 1000, 10000, 100000, 1000000, 10000000}
	}

	// Web defaults
	if cfg.Web.UI.Theme == "" {
		cfg.Web.UI.Theme = "dark"
	} else if cfg.Web.UI.Theme != "dark" && cfg.Web.UI.Theme != "light" && cfg.Web.UI.Theme != "auto" {
		log.Printf("Warning: invalid web.ui.theme; using default dark")
		cfg.Web.UI.Theme = "dark"
	}
	if cfg.Web.UI.Accent != "" && !regexp.MustCompile(`^#[0-9a-fA-F]{6}$`).MatchString(cfg.Web.UI.Accent) {
		log.Printf("Warning: invalid web.ui.accent; using built-in color")
		cfg.Web.UI.Accent = ""
	}
	if cfg.Server.Notifications.WebUI.Position == "" {
		cfg.Server.Notifications.WebUI.Position = "top-right"
	} else if !validToastPosition(cfg.Server.Notifications.WebUI.Position) {
		log.Printf("Warning: invalid server.notifications.webui.position; using default top-right")
		cfg.Server.Notifications.WebUI.Position = "top-right"
	}
	if cfg.Server.Notifications.WebUI.Duration < 0 {
		log.Printf("Warning: invalid server.notifications.webui.duration; using default 3")
		cfg.Server.Notifications.WebUI.Duration = 3
	} else if cfg.Server.Notifications.WebUI.Duration == 0 && !cfg.Server.Notifications.WebUI.durationSet {
		cfg.Server.Notifications.WebUI.Duration = 3
	}
	if cfg.Server.Notifications.WebUI.WarningDuration < 0 {
		log.Printf("Warning: invalid server.notifications.webui.warning_duration; using default 5")
		cfg.Server.Notifications.WebUI.WarningDuration = 5
	} else if cfg.Server.Notifications.WebUI.WarningDuration == 0 && !cfg.Server.Notifications.WebUI.warningSet {
		cfg.Server.Notifications.WebUI.WarningDuration = 5
	}
	if cfg.Web.CORS == "" && !cfg.Web.corsSet {
		cfg.Web.CORS = "*"
	}
	if cfg.Web.Security.ReportURL == "" {
		cfg.Web.Security.ReportURL = "https://github.com/apimgr/jokes/security/advisories/new"
	}
	if cfg.Web.HSTS.MaxAgeSeconds < 0 {
		cfg.Web.HSTS.MaxAgeSeconds = 63072000
	}
	if cfg.Web.HSTS.Enabled && cfg.Web.HSTS.MaxAgeSeconds == 0 {
		log.Printf("Warning: web.hsts.max_age_seconds is zero; HSTS will not be emitted")
	}
	if cfg.Web.HSTS.Enabled && cfg.Web.HSTS.Preload && cfg.Web.HSTS.MaxAgeSeconds > 0 && cfg.Web.HSTS.MaxAgeSeconds < 31536000 {
		log.Printf("Warning: web.hsts.max_age_seconds below one year is not preload eligible")
	}
	if cfg.Web.Reports.RateLimitPerMinute <= 0 {
		cfg.Web.Reports.RateLimitPerMinute = 60
	}
	if cfg.Web.Reports.RateLimitIPBurst <= 0 {
		cfg.Web.Reports.RateLimitIPBurst = 10
	}
	if cfg.Web.CSP.Mode != "" && cfg.Web.CSP.Mode != "enforce" && cfg.Web.CSP.Mode != "report-only" {
		log.Printf("Warning: invalid web.csp.mode; using environment default")
		cfg.Web.CSP.Mode = ""
	}
	if cfg.Web.Headers.COOP != "unsafe-none" && cfg.Web.Headers.COOP != "same-origin" && cfg.Web.Headers.COOP != "same-origin-allow-popups" {
		log.Printf("Warning: invalid web.headers.coop; using unsafe-none")
		cfg.Web.Headers.COOP = "unsafe-none"
	}
	if cfg.Web.Headers.COEP != "unsafe-none" && cfg.Web.Headers.COEP != "require-corp" && cfg.Web.Headers.COEP != "credentialless" {
		log.Printf("Warning: invalid web.headers.coep; using unsafe-none")
		cfg.Web.Headers.COEP = "unsafe-none"
	}
	if cfg.Web.Headers.CORP != "same-site" && cfg.Web.Headers.CORP != "same-origin" && cfg.Web.Headers.CORP != "cross-origin" {
		log.Printf("Warning: invalid web.headers.corp; using cross-origin")
		cfg.Web.Headers.CORP = "cross-origin"
	}
	if !validCrossDomainPolicy(cfg.Web.Headers.CrossDomainPolicies) {
		log.Printf("Warning: invalid web.headers.cross_domain_policies; using none")
		cfg.Web.Headers.CrossDomainPolicies = "none"
	}
	if cfg.Web.Headers.DNSPrefetchControl != "" && cfg.Web.Headers.DNSPrefetchControl != "on" && cfg.Web.Headers.DNSPrefetchControl != "off" {
		log.Printf("Warning: invalid web.headers.dns_prefetch_control; omitting header")
		cfg.Web.Headers.DNSPrefetchControl = ""
	}
	if cfg.Web.CSP.ReportsSampleRate < 0 || cfg.Web.CSP.ReportsSampleRate > 1 {
		cfg.Web.CSP.ReportsSampleRate = 1
	}
	if cfg.Web.Headers.COOP == "" {
		cfg.Web.Headers.COOP = "unsafe-none"
	}
	if cfg.Web.Headers.COEP == "" {
		cfg.Web.Headers.COEP = "unsafe-none"
	}
	if cfg.Web.Headers.CORP == "" {
		cfg.Web.Headers.CORP = "cross-origin"
	}
	if cfg.Web.Headers.CrossDomainPolicies == "" {
		cfg.Web.Headers.CrossDomainPolicies = "none"
	}
	if cfg.Web.Headers.NEL.MaxAgeSeconds <= 0 {
		cfg.Web.Headers.NEL.MaxAgeSeconds = 2592000
	}
	if cfg.Web.Headers.NEL.SampleRate < 0 || cfg.Web.Headers.NEL.SampleRate > 1 {
		cfg.Web.Headers.NEL.SampleRate = 1
	}
	applyPrivacyDefaults(&cfg.Privacy)
	if cfg.Server.GeoIP.Presets == nil {
		cfg.Server.GeoIP.Presets = make(map[string][]string)
	}
	if cfg.Server.GeoIP.ContentRestrictions == nil {
		cfg.Server.GeoIP.ContentRestrictions = make(map[string][]string)
	}
	if cfg.Server.GeoIP.UnknownBehavior != "allow" && cfg.Server.GeoIP.UnknownBehavior != "block" {
		cfg.Server.GeoIP.UnknownBehavior = "allow"
	}
	if cfg.Server.GeoIP.TorBehavior != "allow" && cfg.Server.GeoIP.TorBehavior != "block" {
		cfg.Server.GeoIP.TorBehavior = "allow"
	}
	cfg.Server.GeoIP.DenyCountries = normalizeCountryCodes(cfg.Server.GeoIP.DenyCountries, "server.geoip.deny_countries")
	cfg.Server.GeoIP.AllowCountries = normalizeCountryCodes(cfg.Server.GeoIP.AllowCountries, "server.geoip.allow_countries")
	for name, countries := range cfg.Server.GeoIP.Presets {
		cfg.Server.GeoIP.Presets[name] = normalizeCountryCodes(countries, "server.geoip.presets."+name)
	}
	cfg.Server.GeoIP.ContentRestrictions = normalizeGeoIPContentRestrictions(cfg.Server.GeoIP.ContentRestrictions)
	cfg.Server.Security.Allowlist = normalizeSecurityIPEntries(cfg.Server.Security.Allowlist, "security.allowlist", true)
	cfg.Server.Security.BlockedIPs = normalizeSecurityIPEntries(cfg.Server.Security.BlockedIPs, "security.blocked_ips", false)
	if cfg.Server.Security.AbuseDetection.RequestFlood.Multiplier <= 0 {
		cfg.Server.Security.AbuseDetection.RequestFlood.Multiplier = 10
	}
	if cfg.Server.Security.AbuseDetection.RequestFlood.Window == "" {
		cfg.Server.Security.AbuseDetection.RequestFlood.Window = "60s"
	} else {
		setDurationDefault(&cfg.Server.Security.AbuseDetection.RequestFlood.Window, "60s", "security.abuse_detection.request_flood.window")
	}
	if cfg.Server.Security.AbuseDetection.RequestFlood.BlockDuration == "" {
		cfg.Server.Security.AbuseDetection.RequestFlood.BlockDuration = "1h"
	} else {
		setDurationDefault(&cfg.Server.Security.AbuseDetection.RequestFlood.BlockDuration, "1h", "security.abuse_detection.request_flood.block_duration")
	}
	if cfg.Server.Security.AbuseDetection.AutoBlockIP == nil {
		cfg.Server.Security.AbuseDetection.AutoBlockIP = boolSetting(true)
	}
	if cfg.Server.Security.AbuseDetection.AutoAlert == nil {
		cfg.Server.Security.AbuseDetection.AutoAlert = boolSetting(true)
	}
	applyComplianceAuditRetention(cfg)
}

var geoIPJokeContentID = regexp.MustCompile(`^joke:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func normalizeGeoIPContentRestrictions(restrictions map[string][]string) map[string][]string {
	cleaned := make(map[string][]string, len(restrictions))
	for selector, contentIDs := range restrictions {
		selector = strings.ToUpper(strings.TrimSpace(selector))
		if selector != "UNKNOWN" && selector != "TOR" && (len(selector) != 2 || selector[0] < 'A' || selector[0] > 'Z' || selector[1] < 'A' || selector[1] > 'Z') {
			log.Printf("Warning: invalid selector in server.geoip.content_restrictions; ignoring entry")
			continue
		}
		contentIDs = append(append([]string(nil), cleaned[selector]...), contentIDs...)
		seen := make(map[string]struct{}, len(contentIDs))
		validIDs := make([]string, 0, len(contentIDs))
		for _, contentID := range contentIDs {
			contentID = strings.TrimSpace(contentID)
			if !geoIPJokeContentID.MatchString(contentID) {
				log.Printf("Warning: invalid content ID in server.geoip.content_restrictions; ignoring value")
				continue
			}
			if _, exists := seen[contentID]; exists {
				continue
			}
			seen[contentID] = struct{}{}
			validIDs = append(validIDs, contentID)
		}
		sort.Strings(validIDs)
		cleaned[selector] = validIDs
	}
	return cleaned
}

func validCrossDomainPolicy(value string) bool {
	switch value {
	case "none", "master-only", "by-content-only", "all":
		return true
	default:
		return false
	}
}

func validClientIPHeader(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "auto", "x-forwarded-for", "forwarded", "cf-connecting-ip", "true-client-ip", "x-real-ip", "x-client-ip":
		return true
	default:
		return false
	}
}

func applyI18nDefaults(settings *I18nConfig) {
	settings.DefaultLanguage = strings.ToLower(strings.TrimSpace(settings.DefaultLanguage))
	if settings.DefaultLanguage == "" {
		settings.DefaultLanguage = "en"
	}
	if !i18n.IsSupported(settings.DefaultLanguage) {
		log.Printf("WARN invalid server.i18n.default_language; using en")
		settings.DefaultLanguage = "en"
	}
	if len(settings.AvailableLanguages) == 0 {
		for _, language := range i18n.SupportedLanguages() {
			settings.AvailableLanguages = append(settings.AvailableLanguages, language.Code)
		}
		return
	}
	available := make([]string, 0, len(settings.AvailableLanguages))
	seen := make(map[string]struct{}, len(settings.AvailableLanguages))
	for _, language := range settings.AvailableLanguages {
		language = strings.ToLower(strings.TrimSpace(language))
		if !i18n.IsSupported(language) {
			log.Printf("WARN unsupported server.i18n.available_languages entry %q; ignoring", language)
			continue
		}
		if _, exists := seen[language]; exists {
			continue
		}
		seen[language] = struct{}{}
		available = append(available, language)
	}
	if len(available) == 0 {
		log.Printf("WARN server.i18n.available_languages has no supported languages; using all bundled locales")
		for _, language := range i18n.SupportedLanguages() {
			available = append(available, language.Code)
		}
		settings.AvailableLanguages = available
		return
	}
	for _, required := range i18n.RequiredLanguages() {
		if _, exists := seen[required]; exists {
			continue
		}
		log.Printf("WARN server.i18n.available_languages omits required locale %s; using all bundled locales", required)
		available = available[:0]
		for _, language := range i18n.SupportedLanguages() {
			available = append(available, language.Code)
		}
		break
	}
	settings.AvailableLanguages = available
}

func applyComplianceAuditRetention(cfg *ServerConfig) {
	if cfg == nil {
		return
	}
	months := 0
	settings := cfg.Server.Compliance
	if settings.GDPR || settings.CCPA || settings.SOC2 || settings.PCIDSS {
		months = 12
	}
	if settings.ISO27001 && months < 36 {
		months = 36
	}
	if settings.HIPAA && months < 72 {
		months = 72
	}
	if months == 0 {
		return
	}
	current := strings.ToLower(strings.TrimSpace(cfg.Server.Logs.Effective("audit").Keep))
	if current == "forever" || auditRetentionMeetsMinimum(current, months) {
		return
	}
	cfg.Server.Logs.Audit.Keep = fmt.Sprintf("%dm", months)
}

func auditRetentionMeetsMinimum(value string, months int) bool {
	if len(value) < 2 {
		return false
	}
	amount, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || amount < 0 {
		return false
	}
	switch value[len(value)-1] {
	case 'd':
		return amount >= (months*365+11)/12
	case 'w':
		return amount >= (months*365+83)/84
	case 'm':
		return amount >= months
	default:
		return false
	}
}

func validateSEOConfig(seo SEOConfig) error {
	if strings.TrimSpace(seo.Canonical) != "" {
		canonical, err := url.Parse(strings.TrimSpace(seo.Canonical))
		if err != nil || canonical.Host == "" || canonical.User != nil || canonical.RawQuery != "" || canonical.Fragment != "" || !strings.EqualFold(canonical.Scheme, "https") && !strings.EqualFold(canonical.Scheme, "http") {
			return fmt.Errorf("invalid server.seo.canonical URL")
		}
	}
	if err := validateSEOVerificationConfig(seo.Verification); err != nil {
		return err
	}
	for name, value := range seo.MetaTags {
		if !validSEOMetaName(name) || strings.TrimSpace(value) == "" || len(value) > 512 || strings.ContainsAny(value, "<>\r\n\x00") {
			return fmt.Errorf("invalid server.seo.meta_tags entry %q", name)
		}
	}
	return nil
}

func validateSEOVerificationConfig(verification VerificationSEOConfig) error {
	for _, item := range []struct {
		key, value string
		pattern    string
	}{
		{"google", verification.Google, `^[A-Za-z0-9]{1,43}$`},
		{"bing", verification.Bing, `^[A-Fa-f0-9]{1,32}$`},
		{"yandex", verification.Yandex, `^[a-f0-9]{1,32}$`},
		{"baidu", verification.Baidu, `^[A-Za-z0-9_-]{1,64}$`},
		{"pinterest", verification.Pinterest, `^[A-Za-z0-9_-]{1,64}$`},
		{"facebook", verification.Facebook, `^[A-Za-z0-9_-]{1,64}$`},
	} {
		if item.value != "" {
			matched, _ := regexp.MatchString(item.pattern, item.value)
			if !matched {
				return fmt.Errorf("invalid server.seo.verification.%s", item.key)
			}
		}
	}
	for name, value := range verification.Custom {
		if !validSEOMetaName(name) || strings.TrimSpace(value) == "" || len(value) > 256 || strings.ContainsAny(value, "<>\r\n\x00") {
			return fmt.Errorf("invalid server.seo.verification.custom tag %q", name)
		}
	}
	return nil
}

// ValidateTracking checks provider-specific identifiers and URLs.
func ValidateTracking(cfg *TrackingConfig) error {
	if cfg == nil {
		return fmt.Errorf("tracking configuration is nil")
	}
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	cfg.ID = strings.TrimSpace(cfg.ID)
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.Type == "" || cfg.Type == "none" {
		cfg.Type = ""
		return nil
	}
	switch cfg.Type {
	case "google":
		matched, _ := regexp.MatchString(`^(UA-[0-9]+-[0-9]+|G-[A-Z0-9]+)$`, cfg.ID)
		if !matched {
			return fmt.Errorf("invalid Google Analytics ID format")
		}
	case "matomo", "piwik":
		if _, err := strconv.Atoi(cfg.ID); err != nil {
			return fmt.Errorf("matomo/piwik ID must be an integer")
		}
		if cfg.URL == "" {
			return fmt.Errorf("%s requires URL", cfg.Type)
		}
	case "owa":
		if cfg.ID == "" {
			return fmt.Errorf("OWA requires site ID")
		}
		if cfg.URL == "" {
			return fmt.Errorf("OWA requires URL")
		}
	case "fathom":
		if cfg.ID == "" {
			return fmt.Errorf("fathom requires site ID")
		}
	case "plausible":
		if !validTrackingDomain(cfg.ID) {
			return fmt.Errorf("plausible ID must be a valid domain")
		}
	case "umami":
		if _, err := uuid.Parse(cfg.ID); err != nil {
			return fmt.Errorf("umami ID must be a valid UUID")
		}
		if cfg.URL == "" {
			return fmt.Errorf("umami requires URL")
		}
	case "simple":
	case "cloudflare":
		if cfg.ID == "" {
			return fmt.Errorf("cloudflare requires beacon token")
		}
	default:
		return fmt.Errorf("unknown tracking type: %s", cfg.Type)
	}
	if cfg.URL != "" && !validTrackingURL(cfg.URL) {
		return fmt.Errorf("invalid tracking URL")
	}
	return nil
}

func validTrackingDomain(value string) bool {
	value = strings.TrimSuffix(strings.TrimSpace(value), ".")
	if len(value) == 0 || len(value) > 253 {
		return false
	}
	labels := strings.Split(value, ".")
	if len(labels) < 2 {
		return false
	}
	labelPattern := regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	for _, label := range labels {
		if !labelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

func validTrackingURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")
}

func validateWebSecurityConfig(security WebSecurityConfig) error {
	if reportURL := strings.TrimSpace(security.ReportURL); reportURL != "" {
		parsed, err := url.Parse(reportURL)
		if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
			return fmt.Errorf("invalid web.security.report_url")
		}
	}
	if len(security.Policy) > 64*1024 || strings.ContainsRune(security.Policy, '\x00') {
		return fmt.Errorf("invalid web.security.policy")
	}
	for _, host := range security.Keyservers {
		if !validKeyserverHostname(host) {
			return fmt.Errorf("invalid web.security.keyservers hostname")
		}
	}
	return nil
}

func validateOverlayConfig(tor TorServerConfig, i2p I2PServerConfig) error {
	if tor.VirtualPort < 1 || tor.VirtualPort > 65535 || tor.MaxCircuits < 1 || tor.MaxCircuits > 128 || tor.StartupTimeout < 10 || tor.StartupTimeout > 300 || tor.BootstrapTimeout < 30 || tor.BootstrapTimeout > 600 || tor.CircuitTimeout < 10 || tor.CircuitTimeout > 300 || tor.MaxStreamsPerCircuit < 10 || tor.MaxStreamsPerCircuit > 500 || tor.NumIntroPoints < 3 || tor.NumIntroPoints > 10 {
		return fmt.Errorf("invalid server.tor configuration")
	}
	bandwidthValue := regexp.MustCompile(`^[0-9]+( [A-Za-z]+)?$`)
	if !bandwidthValue.MatchString(strings.TrimSpace(tor.BandwidthRate)) || !bandwidthValue.MatchString(strings.TrimSpace(tor.BandwidthBurst)) || strings.TrimSpace(tor.MaxMonthlyBandwidth) != "unlimited" && !bandwidthValue.MatchString(strings.TrimSpace(tor.MaxMonthlyBandwidth)) {
		return fmt.Errorf("invalid server.tor bandwidth configuration")
	}
	if i2p.VirtualPort < 1 || i2p.VirtualPort > 65535 || i2p.InboundLength < 0 || i2p.InboundLength > 7 || i2p.OutboundLength < 0 || i2p.OutboundLength > 7 || i2p.InboundQuantity < 1 || i2p.InboundQuantity > 16 || i2p.OutboundQuantity < 1 || i2p.OutboundQuantity > 16 || i2p.SignatureType < 0 || i2p.SignatureType > 255 || i2p.BootstrapTimeout < 30 || i2p.BootstrapTimeout > 600 {
		return fmt.Errorf("invalid server.i2p configuration")
	}
	host, portText, err := net.SplitHostPort(i2p.SAMAddress)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil || port < 1 || port > 65535 || host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback()) {
		return fmt.Errorf("server.i2p.sam_address must be a loopback host and port")
	}
	return nil
}

func validKeyserverHostname(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" || len(host) > 253 || net.ParseIP(host) != nil || strings.ContainsAny(host, ":/@?#\\") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

func validSEOMetaName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for index, char := range name {
		lowercase := char >= 'a' && char <= 'z'
		uppercase := char >= 'A' && char <= 'Z'
		digit := index > 0 && char >= '0' && char <= '9'
		if !lowercase && !uppercase && char != '-' && char != '_' && !digit {
			return false
		}
	}
	return true
}

func validBackupRetentionSize(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "0", "false", "no", "none", "disable", "disabled", "off":
		return true
	}
	if strings.HasSuffix(value, "%") {
		percentage, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(value, "%")))
		return err == nil && percentage >= 1 && percentage <= 100
	}
	for _, suffix := range []string{"kib", "kb", "k", "mib", "mb", "m", "gib", "gb", "g", "tib", "tb", "t", "b"} {
		if strings.HasSuffix(value, suffix) {
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix))
			break
		}
	}
	size, err := strconv.ParseInt(value, 10, 64)
	return err == nil && size > 0
}

func normalizeSecurityIPEntries(entries []SecurityIPEntry, key string, trusted bool) []SecurityIPEntry {
	valid := make([]SecurityIPEntry, 0, len(entries))
	for index, entry := range entries {
		address := strings.TrimSpace(entry.CIDR)
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			if ip, parseErr := netip.ParseAddr(address); parseErr == nil {
				bits := 128
				if ip.Is4() || ip.Is4In6() {
					bits = 32
				}
				prefix = netip.PrefixFrom(ip.Unmap(), bits)
			} else {
				log.Printf("Warning: invalid %s entry %d cidr; ignoring entry", key, index)
				continue
			}
		}
		prefix = normalizeMappedSecurityPrefix(prefix)
		minimumBits := 8
		if prefix.Addr().Is4() {
			minimumBits = 8
		}
		if trusted && prefix.Bits() < minimumBits {
			log.Printf("Warning: invalid %s entry %d cidr; ignoring entry", key, index)
			continue
		}
		entry.CIDR = prefix.Masked().String()
		valid = append(valid, entry)
	}
	return valid
}

func normalizeMappedSecurityPrefix(prefix netip.Prefix) netip.Prefix {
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

func normalizeCountryCodes(countries []string, key string) []string {
	seen := make(map[string]struct{}, len(countries))
	valid := make([]string, 0, len(countries))
	for _, country := range countries {
		country = strings.ToUpper(strings.TrimSpace(country))
		if len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z' {
			log.Printf("Warning: invalid country code in %s; ignoring value", key)
			continue
		}
		if _, exists := seen[country]; exists {
			continue
		}
		seen[country] = struct{}{}
		valid = append(valid, country)
	}
	return valid
}

func applyPrivacyDefaults(privacy *PrivacyConfig) {
	if privacy.Data.StoredOnServer == nil {
		privacy.Data.StoredOnServer = boolSetting(true)
	}
	if privacy.Data.Sharing == nil {
		privacy.Data.Sharing = []PrivacySharingConfig{
			{Condition: "analytics", When: "Tracking configured (server.tracking.type set) AND user consents", Data: "Anonymized: page views, browser type, country"},
			{Condition: "email", When: "SMTP configured for sending emails", Data: "Email address, message content"},
			{Condition: "user_initiated", When: "User explicitly shares content (social buttons, exports)", Data: "Whatever user chooses to share"},
		}
	}
	if privacy.Retention.Period == nil {
		privacy.Retention.Period = ""
	}
	if privacy.Retention.ExportAvailable == nil {
		privacy.Retention.ExportAvailable = boolSetting(true)
	}
	if privacy.Retention.DeletionAvailable == nil {
		privacy.Retention.DeletionAvailable = boolSetting(true)
	}
	if privacy.Consent.ShowUntilAcknowledged == nil {
		privacy.Consent.ShowUntilAcknowledged = boolSetting(true)
	} else if !*privacy.Consent.ShowUntilAcknowledged {
		log.Printf("Warning: invalid privacy.consent.show_until_acknowledged=false; using default true")
		privacy.Consent.ShowUntilAcknowledged = boolSetting(true)
	}
	if privacy.Consent.Message == "" {
		privacy.Consent.Message = "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data is stored on our servers and is never sold."
	}
	if privacy.Consent.MessageIfSold == "" {
		privacy.Consent.MessageIfSold = "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data may be shared with or sold to third parties as described in our Privacy Policy."
	}
	if privacy.Consent.PolicyText == "" {
		privacy.Consent.PolicyText = "Privacy Policy"
	}
	if privacy.Consent.PolicyURL == "" {
		privacy.Consent.PolicyURL = "/server/privacy"
	}
	if privacy.Consent.PolicyVersion == "" {
		privacy.Consent.PolicyVersion = "1"
	}
	if privacy.Consent.ButtonsDecline == "" {
		privacy.Consent.ButtonsDecline = "Decline"
	}
	if privacy.Consent.ButtonsAccept == "" {
		privacy.Consent.ButtonsAccept = "I Agree"
	}
	if privacy.Consent.ShowPreferences == nil {
		privacy.Consent.ShowPreferences = boolSetting(true)
	}
	if privacy.Consent.PreferencesText == "" {
		privacy.Consent.PreferencesText = "Manage Preferences"
	}
	if privacy.Cookies.PreferencesEnabled == nil {
		privacy.Cookies.PreferencesEnabled = boolSetting(true)
	}
	if privacy.Cookies.AnalyticsEnabled == nil {
		privacy.Cookies.AnalyticsEnabled = boolSetting(true)
	}
	if privacy.ThirdParty.Services == nil {
		privacy.ThirdParty.Services = []PrivacyThirdPartyService{}
	}
}

func boolSetting(value bool) *bool { return &value }

func validHistogramBuckets(values []float64) bool {
	if len(values) == 0 {
		return false
	}
	previous := 0.0
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= previous {
			return false
		}
		previous = value
	}
	return true
}

func setDurationDefault(value *string, fallback, key string) {
	duration, err := time.ParseDuration(strings.TrimSpace(*value))
	if err != nil || duration <= 0 {
		log.Printf("Warning: invalid %s; using default %s", key, fallback)
		*value = fallback
	}
}

func getConfigPath() string {
	return filepath.Join(paths.GetConfigDir(), "server.yml")
}

func defaultSchedulerTasks() map[string]SchedulerTaskConfig {
	boolPointer := func(value bool) *bool { return &value }
	return map[string]SchedulerTaskConfig{
		"ssl_renewal":       {Schedule: "0 3 * * *", Enabled: boolPointer(true)},
		"geoip_update":      {Schedule: "0 3 * * 0", Enabled: boolPointer(true)},
		"blocklist_update":  {Schedule: "0 4 * * *", Enabled: boolPointer(true), RetryOnFail: boolPointer(true), RetryDelay: "1h"},
		"security_cleanup":  {Schedule: "30 3 * * *", Enabled: boolPointer(true)},
		"keyserver_retry":   {Schedule: "@every 15m", Enabled: boolPointer(true)},
		"cve_update":        {Schedule: "0 5 * * *", Enabled: boolPointer(true), RetryOnFail: boolPointer(true), RetryDelay: "5m"},
		"update_check":      {Schedule: "0 6 * * *", Enabled: boolPointer(true)},
		"token_cleanup":     {Schedule: "@every 15m", Enabled: boolPointer(true)},
		"public_ip_refresh": {Schedule: "@every 12h", Enabled: boolPointer(true)},
		"ip_block_cleanup":  {Schedule: "@every 1m", Enabled: boolPointer(true)},
		"log_rotation":      {Schedule: "0 0 * * *", Enabled: boolPointer(true)},
		"backup_daily":      {Schedule: "0 2 * * *", Enabled: boolPointer(true)},
		"backup_hourly":     {Schedule: "@hourly", Enabled: boolPointer(false)},
		"disk_check":        {Schedule: "@every 5m", Enabled: boolPointer(true)},
		"database_check":    {Schedule: "@every 1m", Enabled: boolPointer(true)},
		"healthcheck_self":  {Schedule: "@every 5m", Enabled: boolPointer(true)},
		"health_probe":      {Schedule: "@every 30s", Enabled: boolPointer(true)},
		"tor_health":        {Schedule: "@every 10m", Enabled: boolPointer(false)},
		"i2p_health":        {Schedule: "@every 10m", Enabled: boolPointer(false)},
	}
}

func defaultSchedulerTaskTimeout(schedule, timezone string) string {
	defaultTimeout := time.Hour
	anchor := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	first, err := scheduler.NextOccurrenceAt(schedule, anchor, timezone)
	if err != nil {
		return defaultTimeout.String()
	}
	second, err := scheduler.NextOccurrenceAt(schedule, first, timezone)
	if err != nil {
		return defaultTimeout.String()
	}
	gap := second.Sub(first)
	if gap <= 0 {
		return defaultTimeout.String()
	}
	if halfGap := gap / 2; halfGap < defaultTimeout {
		defaultTimeout = halfGap
	}
	if defaultTimeout < 10*time.Second {
		defaultTimeout = 10 * time.Second
	}
	return defaultTimeout.String()
}

func isCriticalSchedulerTask(name string) bool {
	switch name {
	case "ssl_renewal", "security_cleanup", "keyserver_retry", "token_cleanup", "ip_block_cleanup", "log_rotation", "healthcheck_self", "health_probe":
		return true
	default:
		return false
	}
}

func defaultCacheConfig() cache.CacheBackendConfig {
	return cache.CacheBackendConfig{
		Type: "memory", Host: "localhost", Port: 6379, TLSSkipVerify: true,
		PoolSize: 10, MinIdle: 2, Timeout: "5s", Prefix: paths.GetInternalName() + ":", TTL: "1h",
	}
}

func setRateLimitDefaults(settings *RateLimitConfig) {
	defaults := []struct {
		setting  *RateLimitWindowConfig
		requests int
		window   int
	}{
		{&settings.Read, 120, 60},
		{&settings.Write, 10, 60},
		{&settings.Health, 120, 60},
		{&settings.Strict, 10, 900},
		{&settings.AuthFailures, 5, 900},
	}
	for _, item := range defaults {
		if item.setting.Requests <= 0 {
			item.setting.Requests = item.requests
		}
		if item.setting.Window <= 0 || item.setting.Window > 86400 {
			item.setting.Window = item.window
		}
	}
	if settings.GlobalBurst <= 0 {
		settings.GlobalBurst = 240
	}
	settings.Enabled = true
	settings.Requests = settings.Read.Requests
	settings.Window = settings.Read.Window
}

func validateRateLimitSettings(settings *RateLimitConfig, configPaths []string) {
	entries := []struct {
		name             string
		value            *RateLimitWindowConfig
		requests, window int
	}{
		{"read", &settings.Read, 120, 60}, {"write", &settings.Write, 10, 60}, {"health", &settings.Health, 120, 60},
		{"strict", &settings.Strict, 10, 900}, {"auth_failures", &settings.AuthFailures, 5, 900},
	}
	for _, entry := range entries {
		if entry.value.Requests <= 0 {
			warnInvalidConfigDefault(configPaths, "server.rate_limit."+entry.name+".requests", fmt.Errorf("must be positive"))
			entry.value.Requests = entry.requests
		}
		if entry.value.Window <= 0 || entry.value.Window > 86400 {
			warnInvalidConfigDefault(configPaths, "server.rate_limit."+entry.name+".window", fmt.Errorf("must be between 1 and 86400 seconds"))
			entry.value.Window = entry.window
		}
	}
	if settings.GlobalBurst <= 0 {
		warnInvalidConfigDefault(configPaths, "server.rate_limit.global_burst", fmt.Errorf("must be positive"))
		settings.GlobalBurst = 240
	}
}

func cacheConfigHasSavedURL(configPaths []string) (bool, error) {
	for _, path := range configPaths {
		data, err := readConfigFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil {
			return false, err
		}
		cacheNode := mappingValue(mappingValue(&document, "server"), "cache")
		if urlNode := mappingValue(cacheNode, "url"); urlNode != nil && strings.TrimSpace(urlNode.Value) != "" {
			if filepath.Base(path) == "secrets.yml" && !cacheURLHasCredentials(urlNode.Value) {
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

func seedCacheEnvironment(configPath, secretPath string, settings *cache.CacheBackendConfig) error {
	value := strings.TrimSpace(os.Getenv("CACHE_URL"))
	if value == "" {
		return nil
	}
	cacheType, ok := cacheTypeFromURL(value)
	if !ok {
		return fmt.Errorf("CACHE_URL is invalid; use valkey://, valkeys://, redis:// or rediss://")
	}
	settings.Type = cacheType
	settings.URL = value
	if normalized, normalizeErr := cache.Normalize(*settings); normalizeErr != nil {
		return fmt.Errorf("CACHE_URL is invalid; use the URL form")
	} else {
		*settings = normalized
	}
	if cacheURLHasCredentials(value) {
		if err := writeCacheSecret(secretPath, "url", value); err != nil {
			return fmt.Errorf("save CACHE_URL credential to secrets.yml: %w", err)
		}
		return nil
	}
	if _, err := os.Stat(configPath); err == nil {
		return setCacheURL(configPath, value)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func cacheTypeFromURL(value string) (string, bool) {
	delimiter := strings.Index(value, "://")
	if delimiter < 1 {
		return "", false
	}
	switch strings.ToLower(value[:delimiter]) {
	case "valkey", "valkeys":
		return "valkey", true
	case "redis", "rediss":
		return "redis", true
	default:
		return "", false
	}
}

func warnCacheEnvironmentIgnored(savedURL string) {
	if value := strings.TrimSpace(os.Getenv("CACHE_URL")); value != "" && value != savedURL {
		cacheEnvironmentWarning.Lock()
		defer cacheEnvironmentWarning.Unlock()
		if !cacheEnvironmentWarning.warned {
			log.Printf("Warning: CACHE_URL ignored because server.cache.url is already configured")
			cacheEnvironmentWarning.warned = true
		}
	}
}

func getDefaultConfig() *ServerConfig {
	return getDefaultConfigForContainer(paths.IsContainer())
}

// DefaultConfig returns a fresh configuration initialized with project defaults.
func DefaultConfig() *ServerConfig { return getDefaultConfig() }

func getDefaultConfigForContainer(applicationContainer bool) *ServerConfig {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "localhost"
	}

	cfg := &ServerConfig{
		ConfigDir: ConfigDirConfig{Dir: paths.GetConfigDir()},
		Data: DataConfig{
			Dir:   paths.GetDataDir(),
			CVE:   CVEDataConfig{Source: "https://nvd.nist.gov/feeds/json/cve/2.0"},
			Trivy: TrivyDataConfig{Source: "ghcr.io/aquasecurity/trivy-db:2"},
		},
		Contact: ContactConfig{
			Security: ContactRoleConfig{Email: "security@{fqdn}", Webhooks: defaultContactWebhooks()},
			Admin:    ContactRoleConfig{Email: "webmaster@{fqdn}", Webhooks: defaultContactWebhooks()},
			Abuse:    ContactRoleConfig{Webhooks: defaultContactWebhooks()},
			General:  ContactRoleConfig{Webhooks: defaultContactWebhooks()},
		},
		Server: ServerSettings{
			Lang:        "auto",
			I18n:        I18nConfig{DefaultLanguage: "en", AvailableLanguages: []string{"en", "es", "fr", "de", "it", "ar"}},
			Port:        strconv.Itoa(defaultServerPort(applicationContainer)),
			Address:     "[::]",
			BaseURL:     "/",
			FQDN:        hostname,
			Daemonize:   false,
			PIDFile:     true,
			Limits:      RequestLimitsConfig{MaxBodySize: "10MB", ReadTimeout: "30s", WriteTimeout: "30s", IdleTimeout: "120s"},
			Compression: defaultCompressionConfig(),
			SEO:         SEOConfig{Sitemap: SitemapSEOConfig{MaxURLs: 50000}, Feed: FeedSEOConfig{MaxItems: 50}},
			RateLimit: RateLimitConfig{
				Read:         RateLimitWindowConfig{Requests: 120, Window: 60},
				Write:        RateLimitWindowConfig{Requests: 10, Window: 60},
				Health:       RateLimitWindowConfig{Requests: 120, Window: 60},
				Strict:       RateLimitWindowConfig{Requests: 10, Window: 900},
				AuthFailures: RateLimitWindowConfig{Requests: 5, Window: 900},
				GlobalBurst:  240, Enabled: true, Requests: 120, Window: 60,
			},
			Cache: defaultCacheConfig(),
			Logs: LogsConfig{
				Dir:        paths.GetLogDir(),
				Level:      "",
				FollowMode: true,
				Access:     "access.log",
				Server:     "server.log",
			},
			SSL: SSLConfig{
				Enabled: false,
				LetsEncrypt: LetsEncryptConfig{
					Enabled:   false,
					Email:     "admin@" + hostname,
					Challenge: "http-01",
				},
			},
			Schedule: ScheduleConfig{Timezone: "America/New_York", CatchUpWindow: "1h", Tasks: defaultSchedulerTasks()},
			Metrics: MetricsConfig{
				Enabled:        true,
				IncludeSystem:  true,
				IncludeRuntime: true,
			},
			Maintenance: MaintenanceConfig{
				SelfHealing: SelfHealingConfig{RetryInterval: "30s", MaxAttempts: 0},
				Cleanup:     MaintenanceCleanupConfig{DiskThreshold: 90, LogRetentionDays: 7},
				Notify:      MaintenanceNotifyConfig{OnEnter: true, OnExit: true},
			},
			Tracking: TrackingConfig{},
			Notifications: NotificationsConfig{
				Enabled:       true,
				WebUI:         WebUINotificationsConfig{Position: "top-right", Duration: 3, WarningDuration: 5},
				Email:         EmailNotificationsConfig{SMTP: EmailSMTPConfig{Port: 587, TLS: "auto"}},
				DiskLow:       DiskLowConfig{Enabled: true, ThresholdPercent: 85, Repeat: "24h"},
				DatabaseError: DatabaseErrorConfig{Enabled: true, Failures: 3, Repeat: "24h"},
				Bell:          true,
			},
			Backup: BackupConfig{Dir: paths.GetBackupDir(), Retention: BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "10%"}},
			Database: DatabaseConfig{
				Driver:   "sqlite",
				Host:     "localhost",
				Name:     paths.GetInternalName(),
				Username: paths.GetInternalName(),
				Pool: DatabasePoolConfig{
					MaxOpen:     25,
					MaxIdle:     5,
					MaxLifetime: "5m",
					MaxIdleTime: "1m",
				},
				Cache: DatabaseCacheConfig{
					Path:         filepath.Join(paths.GetDatabaseDir(), "cache.db"),
					SyncInterval: "30s",
					MaxAge:       "1h",
				},
			},
			Security: SecurityConfig{Reports: SecurityReportsConfig{RetentionDays: 365}, Blocklists: BlocklistsConfig{Enabled: true, AutoUpdate: true, Action: "reject", LogBlocked: true}},
			Tokens:   TokensConfig{MaxLinked: 25, CookieMaxAge: "1y"},
			Pages: PagesConfig{Contact: ContactPageConfig{
				Enabled: true, Captcha: "simple", Antispam: defaultContactAntispamConfig(),
			}},
			GeoIP: GeoIPConfig{Presets: make(map[string][]string), ContentRestrictions: make(map[string][]string)},
		},
		Web: WebConfig{
			UI:            WebUIConfig{Theme: "dark"},
			LLMS:          LLMSConfig{IncludeEndpoints: true, CustomSections: []LLMSSection{}},
			CustomDomains: CustomDomainsConfig{Enabled: true, Max: 50},
			HSTS:          HSTSConfig{Enabled: true, MaxAgeSeconds: 63072000, IncludeSubdomains: true, Preload: true},
			Reports:       BrowserReportsConfig{RateLimitPerMinute: 60, RateLimitIPBurst: 10},
			CSP:           CSPConfig{Enabled: true, ReportsEnabled: true, ReportsSampleRate: 1},
			Headers: SecurityHeadersConfig{
				COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin", OriginAgentCluster: true,
				CrossDomainPolicies: "none", HonorSecGPC: true, SecFetchValidation: true,
				ServerTimingInDebugOnly: true,
				NEL:                     NELConfig{Enabled: true, MaxAgeSeconds: 2592000, IncludeSubdomains: true, SampleRate: 1},
				ClearSiteData:           ClearSiteDataConfig{OnTokenRevocation: true, OnConsentWithdrawal: true},
			},
			Logo:    "",
			Favicon: "",
			CORS:    "*",
			Robots:  RobotsConfig{Allow: []string{"/", "/api"}},
		},
	}
	cfg.Server.Cache.Dir = paths.GetCacheDir()
	return cfg
}

// GetConfigPath returns the path where config file should be located
func GetConfigPath() string {
	return getConfigPath()
}

// ReadStartupDaemonize reads only server.daemonize from server.yml and the
// ordered server.d drop-ins. It is safe to call before the full configuration
// loader because it does not create, chmod, or migrate configuration files.
func ReadStartupDaemonize() bool {
	return readStartupDaemonize(getConfigPath())
}

// PrepareStartupConfigRead applies private path permissions before startup
// settings are read without parsing or changing configuration content.
func PrepareStartupConfigRead() error {
	configPath := getConfigPath()
	if err := ensurePrivateConfigPath(configPath); err != nil {
		return err
	}
	if _, err := databaseConfigPaths(configPath); err != nil {
		return err
	}
	return nil
}

// StatusSettings contains the small set of listener values needed for a local
// health probe without loading or mutating the full runtime configuration.
type StatusSettings struct {
	Address string
	Port    string
	BaseURL string
	SSL     bool
}

// StartupSettings contains only values permitted in the pre-drop listener peek.
type StartupSettings struct {
	Address           string
	Port              string
	Branch            string
	DataDir           string
	CacheDir          string
	LogDir            string
	BackupDir         string
	AuditFile         string
	AuditGroup        string
	DNSUpdateTSIGFile string
	Daemonize         bool
	PIDFile           bool
}

// ReadStartupSettings reads only the listener and process settings needed
// before privilege drop. It does not create, chmod, migrate, or write files.
func ReadStartupSettings() StartupSettings {
	return readStartupSettingsForMode(getConfigPath(), paths.IsContainer(), paths.IsSystemMode())
}

func readStartupSettings(configPath string) StartupSettings {
	return readStartupSettingsForMode(configPath, paths.IsContainer(), true)
}

func readStartupSettingsForContainer(configPath string, applicationContainer bool) StartupSettings {
	return readStartupSettingsForMode(configPath, applicationContainer, true)
}

func readStartupSettingsForMode(configPath string, applicationContainer, systemMode bool) StartupSettings {
	defaultPort := strconv.Itoa(defaultServerPort(applicationContainer))
	settings := StartupSettings{Address: "[::]", Port: defaultPort, Branch: "stable", AuditFile: "audit.log", PIDFile: true}
	for _, path := range startupConfigPaths(configPath) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(data, &document) != nil {
			continue
		}
		for _, setting := range []struct {
			key    string
			target *string
		}{
			{key: "data", target: &settings.DataDir},
			{key: "cache", target: &settings.CacheDir},
			{key: "log", target: &settings.LogDir},
			{key: "backup", target: &settings.BackupDir},
		} {
			section := mappingValue(&document, setting.key)
			node, count := mappingValueCount(section, "dir")
			if node == nil {
				continue
			}
			var value string
			if count != 1 || node.Decode(&value) != nil || strings.TrimSpace(value) == "" {
				warnInvalidConfigDefault([]string{path}, setting.key+".dir", fmt.Errorf("directory must be a non-empty string"))
				continue
			}
			safe, pathErr := paths.SafeDirPath(strings.TrimSpace(value))
			if pathErr != nil {
				warnInvalidConfigDefault([]string{path}, setting.key+".dir", pathErr)
				continue
			}
			*setting.target = safe
		}
		serverNode := mappingValue(&document, "server")
		branchNode := mappingValue(mappingValue(&document, "update"), "branch")
		if branchNode == nil {
			branchNode = mappingValue(mappingValue(serverNode, "update"), "branch")
		}
		logNode := mappingValue(&document, "log")
		if logNode == nil {
			logNode = mappingValue(mappingValue(&document, "server"), "logs")
		}
		auditNode := mappingValue(logNode, "audit")
		var auditFile *yaml.Node
		if systemMode {
			auditFile = mappingValue(auditNode, "file")
		}
		if auditFile != nil {
			var value string
			if auditFile.Decode(&value) == nil && validAuditLogFileName(value) {
				settings.AuditFile = value
			} else {
				settings.AuditFile = "audit.log"
			}
		}
		if systemMode {
			groupNode := mappingValue(auditNode, "group")
			if groupNode != nil {
				var value string
				if groupNode.Decode(&value) == nil && validAuditGroupName(value) {
					settings.AuditGroup = strings.TrimSpace(value)
				} else {
					settings.AuditGroup = ""
				}
			}
		}
		letsencrypt := mappingValue(mappingValue(&document, "ssl"), "letsencrypt")
		dnsCredentials := mappingValue(letsencrypt, "dns_credentials")
		if node, count := mappingValueCount(dnsCredentials, "DNSUPDATE_TSIG_FILE"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil && strings.TrimSpace(value) != "" {
				settings.DNSUpdateTSIGFile = strings.TrimSpace(value)
			} else {
				warnInvalidConfigDefault([]string{path}, "ssl.letsencrypt.dns_credentials.DNSUPDATE_TSIG_FILE", fmt.Errorf("path must be a non-empty string"))
			}
		}
		if branchNode != nil {
			var value string
			if branchNode.Decode(&value) != nil {
				settings.Branch = "stable"
			} else {
				switch strings.ToLower(strings.TrimSpace(value)) {
				case "stable", "beta":
					settings.Branch = strings.ToLower(strings.TrimSpace(value))
				case "devel", "daily", "rolling", "dev", "development":
					settings.Branch = "devel"
				default:
					settings.Branch = "stable"
				}
			}
		}
		if serverNode == nil {
			continue
		}
		if node, count := mappingValueCount(serverNode, "port"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil {
				if _, parseErr := ParsePorts(value); parseErr == nil {
					settings.Port = value
				} else {
					settings.Port = defaultPort
				}
			} else {
				settings.Port = defaultPort
			}
		}
		if node, count := mappingValueCount(serverNode, "address"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil && strings.TrimSpace(value) != "" && !strings.ContainsAny(value, "\r\n") {
				settings.Address = strings.TrimSpace(value)
			} else {
				settings.Address = "[::]"
			}
		}
		if node, count := mappingValueCount(serverNode, "daemonize"); node != nil {
			if value, valid := earlyBooleanValue(node, count); valid {
				settings.Daemonize = value
			} else {
				settings.Daemonize = false
			}
		}
		pidKey := "pid"
		if mappingValue(serverNode, pidKey) == nil {
			pidKey = "pidfile"
		}
		if node, count := mappingValueCount(serverNode, pidKey); node != nil {
			if value, valid := earlyBooleanValue(node, count); valid {
				settings.PIDFile = value
			} else {
				settings.PIDFile = true
			}
		}
	}
	return settings
}

var auditLogFileNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var auditGroupNamePattern = regexp.MustCompile(`^[^\x00-\x20/\\:]+$`)

func validAuditLogFileName(value string) bool {
	if len(value) < 1 || len(value) > 64 || strings.HasSuffix(value, ".anchor") {
		return false
	}
	if strings.ContainsAny(value, "/\\\r\n\x00") || !auditLogFileNamePattern.MatchString(value) {
		return false
	}
	switch value {
	case "server.log", "access.log", "error.log", "security.log", "debug.log":
		return false
	default:
		return true
	}
}

func validAuditGroupName(value string) bool {
	value = strings.TrimSpace(value)
	return len(value) > 0 && len(value) <= 255 && auditGroupNamePattern.MatchString(value)
}

// ReadStatusSettings reads listener settings from server.yml and safe server.d
// drop-ins without creating, chmodding, migrating, or writing config files.
func ReadStatusSettings() StatusSettings {
	return readStatusSettings(getConfigPath())
}

func readStatusSettings(configPath string) StatusSettings {
	settings := StatusSettings{Address: "[::]", BaseURL: "/"}
	for _, path := range startupConfigPaths(configPath) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(data, &document) != nil {
			continue
		}
		serverNode := mappingValue(&document, "server")
		if serverNode == nil {
			continue
		}
		if node, count := mappingValueCount(serverNode, "address"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil && strings.TrimSpace(value) != "" && !strings.ContainsAny(value, "\r\n") {
				settings.Address = strings.TrimSpace(value)
			}
		}
		if node, count := mappingValueCount(serverNode, "port"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil {
				if _, err := ParsePorts(value); err == nil {
					settings.Port = value
				}
			}
		}
		if node, count := mappingValueCount(serverNode, "baseurl"); node != nil {
			var value string
			if count == 1 && node.Decode(&value) == nil {
				if normalized, err := NormalizeBaseURL(value); err == nil {
					settings.BaseURL = normalized
				}
			}
		}
		if node, count := mappingValueCount(serverNode, "ssl"); node != nil && count == 1 {
			if enabledNode := mappingValue(node, "enabled"); enabledNode != nil {
				settings.SSL, _ = earlyBooleanValue(enabledNode, 1)
			}
		}
	}
	return settings
}

func readStartupDaemonize(configPath string) bool {
	paths := startupConfigPaths(configPath)
	daemonize := false
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(data, &document) != nil {
			continue
		}
		serverNode := mappingValue(&document, "server")
		if serverNode == nil {
			continue
		}
		node, count := mappingValueCount(serverNode, "daemonize")
		if node == nil {
			continue
		}
		parsed, valid := earlyBooleanValue(node, count)
		if !valid {
			daemonize = false
			continue
		}
		daemonize = parsed
	}
	return daemonize
}

func startupConfigPaths(configPath string) []string {
	directory, err := configDropInDir(filepath.Dir(configPath))
	if err != nil {
		return nil
	}
	paths := make([]string, 0)
	if info, err := os.Lstat(configPath); err == nil {
		if info.Mode().IsRegular() {
			paths = append(paths, configPath)
		}
	} else if !os.IsNotExist(err) {
		return paths
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return paths
	}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, "~") || strings.HasSuffix(name, ".orig") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, evalErr := filepath.EvalSymlinks(path)
			if evalErr != nil {
				continue
			}
			absoluteTarget, targetErr := filepath.Abs(target)
			absoluteDirectory, directoryErr := filepath.Abs(directory)
			if targetErr != nil || directoryErr != nil || absoluteTarget == absoluteDirectory || !strings.HasPrefix(absoluteTarget, absoluteDirectory+string(os.PathSeparator)) {
				continue
			}
			path = target
			info, err = os.Stat(path)
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

func SaveConfig(cfg *ServerConfig) error {
	if cfg == nil {
		return fmt.Errorf("configuration is nil")
	}
	configPath := getConfigPath()
	if err := ensurePrivateConfigPath(configPath); err != nil {
		return fmt.Errorf("secure configuration path: %w", err)
	}
	if _, err := os.Stat(configPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	secretPath := filepath.Join(paths.GetConfigDir(), "secrets.yml")
	if err := persistConfigSecrets(secretPath, cfg); err != nil {
		return err
	}
	data, err := persistentConfigYAML(cfg)
	if err != nil {
		return err
	}
	effectiveConfigSnapshot.RLock()
	previous := append([]byte(nil), effectiveConfigSnapshot.data...)
	snapshotPath := effectiveConfigSnapshot.path
	effectiveConfigSnapshot.RUnlock()
	if len(previous) != 0 && filepath.Clean(snapshotPath) == filepath.Clean(configPath) {
		if err := persistConfigDiff(previous, data); err != nil {
			return err
		}
		effectiveConfigSnapshot.Lock()
		effectiveConfigSnapshot.path = configPath
		effectiveConfigSnapshot.data = append([]byte(nil), data...)
		effectiveConfigSnapshot.Unlock()
		return nil
	}
	data = withServerConfigHeader(configPath, data)
	temporary, err := os.CreateTemp(filepath.Dir(configPath), ".server-*.yml")
	if err != nil {
		return fmt.Errorf("create temporary configuration: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure temporary configuration: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write temporary configuration: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync temporary configuration: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary configuration: %w", err)
	}
	if err := os.Rename(temporaryPath, configPath); err != nil {
		return fmt.Errorf("replace configuration: %w", err)
	}
	rememberConfigFile(configPath, data)
	rememberPrimaryConfigFile(configPath, data)
	effectiveConfigSnapshot.Lock()
	effectiveConfigSnapshot.path = configPath
	effectiveConfigSnapshot.data = append([]byte(nil), bytes.TrimPrefix(data, []byte(serverConfigHeader+"\n"))...)
	effectiveConfigSnapshot.Unlock()
	return nil
}

func persistConfigSecrets(secretPath string, cfg *ServerConfig) error {
	write := func(name string, err error) error {
		if err != nil {
			return fmt.Errorf("persist %s: %w", name, err)
		}
		return nil
	}
	if cfg.Server.Token != "" {
		if err := write("server.token", writeOperatorTokenSecret(secretPath, cfg.Server.Token)); err != nil {
			return err
		}
	}
	if cfg.Server.Database.Token != "" {
		if err := write("db.token", writeDatabaseTokenSecret(secretPath, cfg.Server.Database.Token)); err != nil {
			return err
		}
	}
	if cfg.Server.Database.Password != "" {
		if err := write("db.password", writeDatabasePasswordSecret(secretPath, cfg.Server.Database.Password)); err != nil {
			return err
		}
	}
	if databaseConnectionHasCredentials(cfg.Server.Database.URL) {
		if err := write("db.url", writeDatabaseURLSecret(secretPath, cfg.Server.Database.URL)); err != nil {
			return err
		}
	}
	if cfg.Server.Cache.Password != "" {
		if err := write("cache.password", writeCacheSecret(secretPath, "password", cfg.Server.Cache.Password)); err != nil {
			return err
		}
	}
	if cacheURLHasCredentials(cfg.Server.Cache.URL) {
		if err := write("cache.url", writeCacheSecret(secretPath, "url", cfg.Server.Cache.URL)); err != nil {
			return err
		}
	}
	if cfg.Server.Notifications.Email.SMTP.Password != "" {
		if err := write("notify.email.smtp_password", writeSMTPPasswordSecret(secretPath, cfg.Server.Notifications.Email.SMTP.Password)); err != nil {
			return err
		}
	}
	if cfg.Server.Security.EncryptionKey != "" {
		version := cfg.Server.Security.EncryptionKeyVersion
		if version <= 0 {
			version = 1
		}
		if err := write("security.encryption_key", writeEncryptionKeySecret(secretPath, cfg.Server.Security.EncryptionKey, version)); err != nil {
			return err
		}
	}
	if cfg.Server.Backup.EncryptionPassword != "" {
		if err := write("backup.encryption.password", writeBackupPasswordSecret(secretPath, cfg.Server.Backup.EncryptionPassword)); err != nil {
			return err
		}
	}
	if cfg.Server.Pages.Contact.CaptchaSecretKey != "" {
		if err := write("page.contact.captcha_secret_key", writeContactCaptchaSecret(secretPath, cfg.Server.Pages.Contact.CaptchaSecretKey)); err != nil {
			return err
		}
	}
	for _, service := range []string{"prometheus", "grafana", "loki"} {
		if token := cfg.Server.Metrics.Auth.Tokens[service]; token != "" {
			if err := write("metrics."+service+".token", writeMetricsTokenSecret(secretPath, service, token)); err != nil {
				return err
			}
		}
	}
	for _, secret := range []struct {
		keys  []string
		value string
	}{
		{[]string{"token", "push"}, cfg.Server.Metrics.Loki.Token.Push},
		{[]string{"token", "pull"}, cfg.Server.Metrics.Loki.Token.Pull},
		{[]string{"username"}, cfg.Server.Metrics.Loki.Username},
		{[]string{"password"}, cfg.Server.Metrics.Loki.Password},
	} {
		if secret.value != "" {
			if err := write("metrics.loki."+strings.Join(secret.keys, "."), writeLokiSecret(secretPath, secret.keys, secret.value)); err != nil {
				return err
			}
		}
	}
	if len(cfg.Server.SSL.LetsEncrypt.DNSCredentials) != 0 {
		configPaths, err := databaseConfigPaths(getConfigPath())
		if err != nil {
			return fmt.Errorf("resolve DNS credential sources: %w", err)
		}
		if err := migrateDNSCredentials(secretPath, configPaths, &cfg.Server.SSL.LetsEncrypt, cfg.Server.Security.EncryptionKey); err != nil {
			return fmt.Errorf("persist ssl.letsencrypt.dns_credentials: %w", err)
		}
	}
	if err := persistContactWebhookSecrets(secretPath, &cfg.Contact); err != nil {
		return fmt.Errorf("persist contact webhook secrets: %w", err)
	}
	return nil
}

func persistentConfigYAML(cfg *ServerConfig) ([]byte, error) {
	if cfg == nil {
		return nil, fmt.Errorf("configuration is nil")
	}
	toWrite := *cfg
	toWrite.Security = cfg.Server.Security
	toWrite.Server.Schedule.Tasks = withoutDefaultSchedulerTasks(cfg.Server.Schedule.Tasks, cfg.Server.Schedule.Timezone)
	toWrite.Web.UI = WebUIConfig{}
	toWrite.Server.Token = ""
	if databaseConnectionHasCredentials(toWrite.Server.Database.URL) {
		toWrite.Server.Database.URL = ""
	}
	if cacheURLHasCredentials(toWrite.Server.Cache.URL) {
		toWrite.Server.Cache.URL = ""
	}
	toWrite.Server.Cache.Password = ""
	toWrite.Security.EncryptionKey = ""
	toWrite.Security.EncryptionKeyVersion = 0
	toWrite.Server.Backup.EncryptionPassword = ""
	toWrite.Server.Database.Token = ""
	toWrite.Server.Database.Password = ""
	toWrite.Server.Notifications.Email.SMTP.Password = ""
	toWrite.Server.Pages.Contact.CaptchaSecretKey = ""
	toWrite.Server.SSL.LetsEncrypt.DNSCredentials = nil
	clearContactWebhookURLs(&toWrite.Contact)
	toWrite.Server.Metrics.Auth.Tokens = nil
	toWrite.Server.Metrics.Loki.Token.Push = ""
	toWrite.Server.Metrics.Loki.Token.Pull = ""
	toWrite.Server.Metrics.Loki.Username = ""
	toWrite.Server.Metrics.Loki.Password = ""
	data, err := yaml.Marshal(&toWrite)
	if err != nil {
		return nil, fmt.Errorf("marshal configuration: %w", err)
	}
	data, err = canonicalizeConfigYAML(data)
	if err != nil {
		return nil, fmt.Errorf("canonicalize configuration: %w", err)
	}
	return data, nil
}

// SanitizedYAML returns the public configuration view used by diagnostics.
func (cfg *ServerConfig) SanitizedYAML() ([]byte, error) {
	return persistentConfigYAML(cfg)
}

type configNodeChange struct {
	path  []string
	value *yaml.Node
}

func persistConfigDiff(previous, desired []byte) error {
	var before, after yaml.Node
	if err := yaml.Unmarshal(previous, &before); err != nil {
		return fmt.Errorf("decode previous configuration snapshot: %w", err)
	}
	if err := yaml.Unmarshal(desired, &after); err != nil {
		return fmt.Errorf("decode desired configuration snapshot: %w", err)
	}
	var changes []configNodeChange
	collectConfigChanges(&changes, before.Content[0], after.Content[0], nil)
	for _, change := range changes {
		internalPath := internalConfigPath(change.path)
		source, err := configSourceForKey(internalPath)
		if err != nil {
			return fmt.Errorf("select source for %s: %w", strings.Join(change.path, "."), err)
		}
		source, err = resolveAreaConfigWritePath(source)
		if err != nil {
			return fmt.Errorf("secure source for %s: %w", strings.Join(change.path, "."), err)
		}
		document, err := readConfigNode(source)
		if os.IsNotExist(err) {
			document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
		} else if err != nil {
			return fmt.Errorf("read source for %s: %w", strings.Join(change.path, "."), err)
		}
		if change.value == nil {
			if removeConfigNode(&document, internalPath...) {
				if err := writeConfigNode(source, &document); err != nil {
					return fmt.Errorf("remove %s from %s: %w", strings.Join(change.path, "."), filepath.Base(source), err)
				}
			}
			continue
		}
		parent := ensureConfigNodeAt(&document, internalPath[:len(internalPath)-1]...)
		setMappingNode(parent, internalPath[len(internalPath)-1], cloneConfigNode(change.value))
		if err := writeConfigNode(source, &document); err != nil {
			return fmt.Errorf("write %s to %s: %w", strings.Join(change.path, "."), filepath.Base(source), err)
		}
	}
	return nil
}

func collectConfigChanges(changes *[]configNodeChange, before, after *yaml.Node, path []string) {
	if configNodesEqual(before, after) {
		return
	}
	if before != nil && after != nil && before.Kind == yaml.MappingNode && after.Kind == yaml.MappingNode {
		seen := make(map[string]bool)
		for index := 0; index+1 < len(before.Content); index += 2 {
			key := before.Content[index].Value
			seen[key] = true
			collectConfigChanges(changes, before.Content[index+1], mappingValue(after, key), append(append([]string(nil), path...), key))
		}
		for index := 0; index+1 < len(after.Content); index += 2 {
			key := after.Content[index].Value
			if !seen[key] {
				*changes = append(*changes, configNodeChange{path: append(append([]string(nil), path...), key), value: cloneConfigNode(after.Content[index+1])})
			}
		}
		return
	}
	*changes = append(*changes, configNodeChange{path: append([]string(nil), path...), value: cloneConfigNode(after)})
}

func internalConfigPath(path []string) []string {
	if len(path) == 0 {
		return nil
	}
	result := append([]string(nil), path...)
	if result[0] == "server" {
		if len(result) > 1 && result[1] == "pid" {
			result[1] = "pidfile"
		}
		return result
	}
	if result[0] == "web" && len(result) > 1 && result[1] == "csrf" {
		return append([]string{"server", "csrf"}, result[2:]...)
	}
	if result[0] == "notify" {
		result[0] = "server"
		result = append([]string{"server", "notifications"}, path[1:]...)
		if len(result) >= 4 && result[2] == "email" {
			key := result[3]
			switch key {
			case "smtp_host":
				result = append(append([]string(nil), result[:3]...), "smtp", "host")
			case "smtp_port":
				result = append(append([]string(nil), result[:3]...), "smtp", "port")
			case "smtp_username":
				result = append(append([]string(nil), result[:3]...), "smtp", "username")
			case "smtp_tls":
				result = append(append([]string(nil), result[:3]...), "smtp", "tls")
			case "smtp_password":
				result = append(append([]string(nil), result[:3]...), "smtp", "password")
			case "from_name":
				result = append(append([]string(nil), result[:3]...), "from", "name")
			case "from_email":
				result = append(append([]string(nil), result[:3]...), "from", "email")
			}
		}
		return result
	}
	if result[0] == "metrics" && len(result) >= 3 {
		if (result[1] == "prometheus" || result[1] == "grafana") && result[2] == "token" {
			return []string{"server", "metrics", "auth", "tokens", result[1]}
		}
		if result[1] == "loki" && len(result) >= 4 && result[2] == "token" && result[3] == "pull" {
			return append([]string{"server", "metrics", "loki"}, result[2:]...)
		}
	}
	if result[0] == "limit" && len(result) > 1 {
		result[0] = "server"
		if strings.Contains("|read|write|health|strict|auth_failures|global_burst|", "|"+path[1]+"|") {
			return append([]string{"server", "rate_limit"}, path[1:]...)
		}
		return append([]string{"server", "limits"}, path[1:]...)
	}
	for _, section := range canonicalServerSections {
		if path[0] == section.canonical && section.internal != "" {
			return append([]string{"server", section.internal}, path[1:]...)
		}
	}
	return result
}

// SaveServerMode updates server.mode in the configuration file that supplies it.
func SaveServerMode(value string) error {
	mode, err := NormalizeMode(value)
	if err != nil {
		return err
	}
	return saveAreaScalar([]string{"server", "mode"}, mode, "!!str")
}

// SaveMaintenanceEnabled updates maintenance.enabled in the configuration file that supplies it.
func SaveMaintenanceEnabled(enabled bool) error {
	return saveAreaScalar([]string{"maintenance", "enabled"}, strconv.FormatBool(enabled), "!!bool")
}

// SaveUpdateBranch updates update.branch in the configuration file that supplies it.
func SaveUpdateBranch(branch string) error {
	return saveAreaScalar([]string{"update", "branch"}, branch, "!!str")
}

// SavePublishPGPKey updates whether the web security page publishes the PGP key.
func SavePublishPGPKey(enabled bool) error {
	return saveAreaScalar([]string{"web", "security", "publish_pgp_key"}, strconv.FormatBool(enabled), "!!bool")
}

// SaveSchedulerTaskEnabled updates a scheduler setting in its current file.
func SaveSchedulerTaskEnabled(taskID string, enabled bool) error {
	if strings.TrimSpace(taskID) == "" || strings.ContainsAny(taskID, "/\\\r\n\x00") {
		return fmt.Errorf("invalid scheduler task name")
	}
	return saveAreaScalar([]string{"scheduler", taskID, "enabled"}, strconv.FormatBool(enabled), "!!bool")
}

func saveAreaScalar(keys []string, value, tag string) error {
	areaPath, err := configSourceForKey(keys)
	if err != nil {
		return err
	}
	areaPath, err = resolveAreaConfigWritePath(areaPath)
	if err != nil {
		return fmt.Errorf("secure area config: %w", err)
	}
	document, err := readConfigNode(areaPath)
	if os.IsNotExist(err) {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	} else if err != nil {
		return err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("area configuration root must be a mapping")
	}
	node := document.Content[0]
	for _, key := range keys[:len(keys)-1] {
		node = ensureAreaMapping(node, key)
	}
	leaf := &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
	setMappingNode(node, keys[len(keys)-1], leaf)
	return writeConfigNode(areaPath, &document)
}

func configSourceForKey(keys []string) (string, error) {
	configPath := getConfigPath()
	configPaths, err := databaseConfigPaths(configPath)
	if err != nil {
		return "", err
	}
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	for index := len(configPaths) - 1; index >= 0; index-- {
		path := configPaths[index]
		if filepath.Clean(path) == filepath.Clean(secretPath) {
			continue
		}
		document, err := readRawConfigNode(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", fmt.Errorf("read configuration source %s: %w", filepath.Base(path), err)
		}
		node := &document
		for _, key := range keys {
			node = mappingValue(node, key)
			if node == nil {
				break
			}
		}
		if configNodeHasUsableValue(node) {
			return path, nil
		}
	}
	return configPath, nil
}

func configNodeHasUsableValue(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind == yaml.ScalarNode {
		return node.Tag != "!!null" && strings.TrimSpace(node.Value) != ""
	}
	return (node.Kind == yaml.MappingNode || node.Kind == yaml.SequenceNode) && len(node.Content) > 0
}

func ensureAreaMapping(node *yaml.Node, key string) *yaml.Node {
	if found := mappingValue(node, key); found != nil && found.Kind == yaml.MappingNode {
		return found
	}
	mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMappingNode(node, key, mapping)
	return mapping
}

func resolveAreaConfigWritePath(path string) (string, error) {
	if filepath.Clean(path) == filepath.Clean(getConfigPath()) {
		if err := ensurePrivateConfigPath(path); err != nil {
			return "", err
		}
		return path, nil
	}
	dropinDir := filepath.Dir(path)
	if _, err := os.Stat(dropinDir); err != nil {
		return "", err
	}
	if err := paths.SecurePrivateDirectory(dropinDir, 0o700); err != nil {
		return "", &PrivateConfigError{Path: dropinDir, Err: err}
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		resolved, err = filepath.Abs(resolved)
		base, baseErr := filepath.Abs(dropinDir)
		if err != nil || baseErr != nil || !strings.HasPrefix(resolved, base+string(os.PathSeparator)) {
			return "", fmt.Errorf("area config symlink points outside %s", configDropInDirectory)
		}
		path = resolved
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("area config is not a regular file")
	}
	if err := ensurePrivateConfigPath(path); err != nil {
		return "", err
	}
	return path, nil
}

// createDefaultConfig creates a default configuration file
func createDefaultConfig(configPath string, cfg *ServerConfig) error {
	// Create directory if it doesn't exist
	dir := filepath.Dir(configPath)
	dirMode := os.FileMode(0o700)
	if paths.IsSystemMode() {
		dirMode = 0o755
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	if err := paths.SecurePrivateDirectory(dir, dirMode); err != nil {
		return fmt.Errorf("secure config directory: %w", err)
	}

	toWrite := *cfg
	toWrite.Security = cfg.Server.Security
	toWrite.Server.Schedule.Tasks = withoutDefaultSchedulerTasks(cfg.Server.Schedule.Tasks, cfg.Server.Schedule.Timezone)
	toWrite.Web.UI = WebUIConfig{}
	toWrite.Security.EncryptionKey = ""
	toWrite.Security.EncryptionKeyVersion = 0
	// Webhook URLs are secrets and belong only in secrets.yml.
	clearContactWebhookURLs(&toWrite.Contact)
	// CAPTCHA provider secrets are stored only in secrets.yml.
	toWrite.Server.Pages.Contact.CaptchaSecretKey = ""
	// Marshal config to YAML
	data, err := yaml.Marshal(&toWrite)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	data, err = canonicalizeConfigYAML(data)
	if err != nil {
		return fmt.Errorf("failed to canonicalize config: %w", err)
	}
	data = withServerConfigHeader(configPath, data)

	// Write config file
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	if err := paths.SecurePrivateFile(configPath, 0o600); err != nil {
		return fmt.Errorf("secure config file: %w", err)
	}
	rememberConfigFile(configPath, data)
	rememberPrimaryConfigFile(configPath, data)

	return nil
}

func withoutDefaultSchedulerTasks(tasks map[string]SchedulerTaskConfig, timezone string) map[string]SchedulerTaskConfig {
	if tasks == nil {
		return nil
	}
	result := make(map[string]SchedulerTaskConfig, len(tasks))
	for name, task := range tasks {
		result[name] = task
	}
	defaults := defaultSchedulerTasks()
	for name, task := range result {
		defaultTask, builtIn := defaults[name]
		if !builtIn {
			continue
		}
		defaultTask.Timeout = defaultSchedulerTaskTimeout(defaultTask.Schedule, timezone)
		if task.Schedule == "" {
			task.Schedule = defaultTask.Schedule
		}
		if task.RetryDelay == "" {
			task.RetryDelay = defaultTask.RetryDelay
		}
		if task.Timeout == "" {
			task.Timeout = defaultSchedulerTaskTimeout(task.Schedule, timezone)
		}
		if schedulerBoolValue(task.Enabled, false) == schedulerBoolValue(defaultTask.Enabled, false) &&
			schedulerBoolValue(task.RetryOnFail, false) == schedulerBoolValue(defaultTask.RetryOnFail, false) &&
			task.Schedule == defaultTask.Schedule && task.RetryDelay == defaultTask.RetryDelay && task.Timeout == defaultTask.Timeout {
			delete(result, name)
		}
	}
	return result
}

func schedulerBoolValue(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func ensurePrivateConfigPath(configPath string) error {
	dir := filepath.Dir(configPath)
	dirMode := os.FileMode(0o700)
	if paths.IsSystemMode() {
		dirMode = 0o755
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	if err := paths.SecurePrivateDirectory(dir, dirMode); err != nil {
		return &PrivateConfigError{Path: dir, Err: err}
	}
	if info, err := os.Lstat(configPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("config path must not be a symlink")
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("config path is not a regular file")
		}
		if err := paths.SecurePrivateFile(configPath, 0o600); err != nil {
			return &PrivateConfigError{Path: configPath, Err: err}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func databaseConfigPaths(configPath string) ([]string, error) {
	dir := filepath.Dir(configPath)
	dropinDir, err := configDropInDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	if _, err := os.Stat(dropinDir); err == nil {
		if err := paths.SecurePrivateDirectory(dropinDir, 0o700); err != nil {
			return nil, &PrivateConfigError{Path: dropinDir, Err: err}
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	entries, err := os.ReadDir(dropinDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{configPath, filepath.Join(paths.GetConfigDir(), "secrets.yml")}, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, "~") || strings.HasSuffix(name, ".orig") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		path := filepath.Join(dropinDir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, evalErr := filepath.EvalSymlinks(path)
			if evalErr != nil {
				continue
			}
			absoluteTarget, _ := filepath.Abs(target)
			absoluteDir, _ := filepath.Abs(dropinDir)
			if absoluteTarget == absoluteDir || !strings.HasPrefix(absoluteTarget, absoluteDir+string(os.PathSeparator)) {
				continue
			}
			path = target
			info, err = os.Stat(path)
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := paths.SecurePrivateFile(path, 0o600); err != nil {
			return nil, &PrivateConfigError{Path: path, Err: fmt.Errorf("unsafe mode %04o cannot be secured: %w", info.Mode().Perm(), err)}
		}
		files = append(files, path)
	}
	result := append([]string{configPath}, files...)
	return append(result, filepath.Join(paths.GetConfigDir(), "secrets.yml")), nil
}

func mergeDatabaseConfigFile(path string, database *DatabaseConfig) (bool, bool, error) {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false, false, err
	}
	server := mappingValue(&doc, "server")
	db := mappingValue(server, "database")
	if db == nil {
		return false, false, nil
	}
	if err := db.Decode(database); err != nil {
		return false, false, err
	}
	urlNode := mappingValue(db, "url")
	hostNode := mappingValue(db, "host")
	hasURL := urlNode != nil && strings.TrimSpace(urlNode.Value) != ""
	hasHost := hostNode != nil && strings.TrimSpace(hostNode.Value) != ""
	hasSeparateSetting := hasHost
	for _, key := range []string{"driver", "port", "name", "username", "password", "sslmode", "token"} {
		if value := mappingValue(db, key); value != nil && strings.TrimSpace(value.Value) != "" {
			hasSeparateSetting = true
			break
		}
	}
	return hasURL || hasSeparateSetting, mappingValue(db, "driver") != nil, nil
}

func mergeTokenConfigFile(path string, cfg *ServerConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	s := mappingValue(&doc, "server")
	if n := mappingValue(s, "token"); n != nil {
		cfg.Server.Token = n.Value
	}
	if security := mappingValue(s, "security"); security != nil {
		if err := security.Decode(&cfg.Server.Security); err != nil {
			return fmt.Errorf("decode legacy security configuration: %w", err)
		}
	}
	if security := mappingValue(&doc, "security"); security != nil {
		if err := security.Decode(&cfg.Server.Security); err != nil {
			return fmt.Errorf("decode security configuration: %w", err)
		}
		cfg.Security = cfg.Server.Security
	}
	if tokens := mappingValue(s, "tokens"); tokens != nil {
		if n := mappingValue(tokens, "max_linked"); n != nil {
			if err := n.Decode(&cfg.Server.Tokens.MaxLinked); err != nil {
				return err
			}
		}
		if n := mappingValue(tokens, "cookie_max_age"); n != nil {
			cfg.Server.Tokens.CookieMaxAge = n.Value
		}
	}
	if backup := mappingValue(s, "backup"); backup != nil {
		if n := mappingValue(backup, "encryption_password"); n != nil {
			cfg.Server.Backup.EncryptionPassword = n.Value
		}
	}
	if update := mappingValue(s, "update"); update != nil {
		if n := mappingValue(update, "branch"); n != nil {
			cfg.Server.Update.Branch = n.Value
		}
		if n := mappingValue(update, "auto_install"); n != nil {
			if err := n.Decode(&cfg.Server.Update.AutoInstall); err != nil {
				return err
			}
		}
		if n := mappingValue(update, "defer_days"); n != nil {
			if err := n.Decode(&cfg.Server.Update.DeferDays); err != nil {
				return err
			}
		}
		if n := mappingValue(update, "cli_min_version"); n != nil {
			cfg.Server.Update.CLIMinVersion = n.Value
		}
	}
	if metrics := mappingValue(s, "metrics"); metrics != nil {
		if auth := mappingValue(metrics, "auth"); auth != nil {
			if tokens := mappingValue(auth, "tokens"); tokens != nil {
				if cfg.Server.Metrics.Auth.Tokens == nil {
					cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
				}
				for _, service := range []string{"prometheus", "grafana", "loki"} {
					if n := mappingValue(tokens, service); n != nil {
						cfg.Server.Metrics.Auth.Tokens[service] = n.Value
					}
				}
			}
		}
	}
	return nil
}

// mergeSecretsConfigFile reads only the credential paths assigned to
// secrets.yml. Other keys remain in place and are reported without values.
func mergeSecretsConfigFile(path string, cfg *ServerConfig, configPaths []string) (bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	var document yaml.Node
	var sourceErr error
	if err != nil {
		sourceErr = err
		data = fallbackConfigFile(path, nil, err)
	} else if err := yaml.Unmarshal(data, &document); err != nil {
		sourceErr = err
		data = fallbackConfigFile(path, data, err)
	} else {
		data, err = readConfigFile(path)
		if err != nil {
			return false, err
		}
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return false, err
	}
	warnNonCredentialSecrets(path, &document)
	root := &document
	server := mappingValue(root, "server")
	if value := mappingValue(server, "token"); value != nil {
		if secret, ok := secretConfigString(path, configPaths, value, "server.token"); ok {
			cfg.Server.Token = secret
		}
	}
	security := mappingValue(root, "security")
	legacySecurity := mappingValue(server, "security")
	encryptionKey := mappingValue(security, "encryption_key")
	if encryptionKey == nil {
		encryptionKey = mappingValue(legacySecurity, "encryption_key")
	}
	if encryptionKey != nil {
		if secret, ok := secretConfigString(path, configPaths, encryptionKey, "security.encryption_key"); ok {
			cfg.Server.Security.EncryptionKey = secret
			cfg.Security.EncryptionKey = secret
		}
	}
	encryptionKeyVersion := mappingValue(security, "encryption_key_version")
	if encryptionKeyVersion == nil {
		encryptionKeyVersion = mappingValue(legacySecurity, "encryption_key_version")
	}
	if encryptionKeyVersion != nil {
		value := encryptionKeyVersion
		if value.Kind == yaml.ScalarNode {
			if value.Decode(&cfg.Server.Security.EncryptionKeyVersion) != nil {
				warnInvalidSecretConfig(path, value, "security.encryption_key_version")
				cfg.Server.Security.EncryptionKeyVersion = 0
				cfg.Security.EncryptionKeyVersion = 0
			} else {
				cfg.Security.EncryptionKeyVersion = cfg.Server.Security.EncryptionKeyVersion
			}
		} else {
			warnInvalidSecretConfig(path, value, "security.encryption_key_version")
		}
	}
	if notify := mappingValue(root, "notify"); notify != nil {
		if email := mappingValue(notify, "email"); email != nil {
			if value := mappingValue(email, "smtp_password"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "notify.email.smtp_password"); ok {
					cfg.Server.Notifications.Email.SMTP.Password = secret
				}
			}
		}
	}
	if notifications := mappingValue(server, "notifications"); notifications != nil {
		if email := mappingValue(notifications, "email"); email != nil {
			if smtp := mappingValue(email, "smtp"); smtp != nil {
				if value := mappingValue(smtp, "password"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "server.notifications.email.smtp.password"); ok {
						cfg.Server.Notifications.Email.SMTP.Password = secret
					}
				}
			}
		}
	}
	var credentialDatabaseURL bool
	libSQLDatabase := normalizeDriver(cfg.Server.Database.Driver) == "libsql"
	if driver, driverErr := driverForURL(cfg.Server.Database.URL); cfg.Server.Database.URL != "" && driverErr == nil {
		libSQLDatabase = driver == "libsql"
	}
	database := mappingValue(root, "db")
	if database == nil {
		database = mappingValue(server, "database")
	}
	if database != nil {
		if value := mappingValue(database, "password"); value != nil {
			if secret, ok := secretConfigString(path, configPaths, value, "db.password"); ok {
				cfg.Server.Database.Password = secret
			}
		}
		if value := mappingValue(database, "url"); value != nil {
			if secret, ok := secretConfigString(path, configPaths, value, "server.database.url"); ok && secretURLIsCredentialed(secret) {
				cfg.Server.Database.URL = secret
				credentialDatabaseURL = true
				if driver, driverErr := driverForURL(secret); driverErr == nil {
					libSQLDatabase = driver == "libsql"
				}
			}
		}
		if !libSQLDatabase {
			if databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL")); databaseURL != "" {
				if driver, driverErr := driverForURL(databaseURL); driverErr == nil && driver == "libsql" {
					libSQLDatabase = true
				}
			}
		}
		if value := mappingValue(database, "token"); value != nil && libSQLDatabase {
			if secret, ok := secretConfigString(path, configPaths, value, "server.database.token"); ok {
				cfg.Server.Database.Token = secret
			}
		}
	}
	cacheNode := mappingValue(root, "cache")
	if cacheNode == nil {
		cacheNode = mappingValue(server, "cache")
	}
	if cacheNode != nil {
		if value := mappingValue(cacheNode, "url"); value != nil {
			if secret, ok := secretConfigString(path, configPaths, value, "server.cache.url"); ok && secretURLIsCredentialed(secret) {
				cfg.Server.Cache.URL = secret
			}
		}
		if value := mappingValue(cacheNode, "password"); value != nil {
			if secret, ok := secretConfigString(path, configPaths, value, "server.cache.password"); ok {
				cfg.Server.Cache.Password = secret
			}
		}
	}
	pages := mappingValue(root, "page")
	if pages == nil {
		pages = mappingValue(server, "pages")
	}
	if pages != nil {
		if contact := mappingValue(pages, "contact"); contact != nil {
			if value := mappingValue(contact, "captcha_secret_key"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "server.pages.contact.captcha_secret_key"); ok {
					cfg.Server.Pages.Contact.CaptchaSecretKey = secret
				}
			}
		}
	}
	ssl := mappingValue(root, "ssl")
	if ssl == nil {
		ssl = mappingValue(server, "ssl")
	}
	if ssl != nil {
		if letsEncrypt := mappingValue(ssl, "letsencrypt"); letsEncrypt != nil {
			if credentials := mappingValue(letsEncrypt, "dns_credentials"); credentials != nil && credentials.Kind == yaml.MappingNode {
				if cfg.Server.SSL.LetsEncrypt.DNSCredentials == nil {
					cfg.Server.SSL.LetsEncrypt.DNSCredentials = make(map[string]string)
				}
				for index := 0; index+1 < len(credentials.Content); index += 2 {
					key, value := credentials.Content[index], credentials.Content[index+1]
					if key.Kind == yaml.ScalarNode && value.Kind == yaml.ScalarNode && value.Tag == "!!str" {
						cfg.Server.SSL.LetsEncrypt.DNSCredentials[key.Value] = value.Value
					} else {
						warnInvalidSecretConfig(path, value, "server.ssl.letsencrypt.dns_credentials")
					}
				}
			}
		}
	}
	backup := mappingValue(root, "backup")
	if backup == nil {
		backup = mappingValue(server, "backup")
	}
	if backup != nil {
		encryption := mappingValue(backup, "encryption")
		canonicalPassword := mappingValue(encryption, "password")
		if canonicalPassword != nil {
			if value := canonicalPassword; value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "backup.encryption.password"); ok {
					if strings.HasPrefix(secret, encryptedDNSCredentialPrefix) {
						decrypted, decryptErr := decryptConfigBackupPassword(secret, cfg.Server.Security.EncryptionKey)
						if decryptErr != nil {
							warnInvalidSecretConfig(path, value, "backup.encryption.password")
						} else {
							cfg.Server.Backup.EncryptionPassword = decrypted
						}
					} else {
						cfg.Server.Backup.EncryptionPassword = secret
					}
				}
			}
		}
		if canonicalPassword == nil {
			if value := mappingValue(backup, "encryption_password"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "server.backup.encryption_password"); ok {
					if strings.HasPrefix(secret, encryptedDNSCredentialPrefix) {
						decrypted, decryptErr := decryptConfigBackupPassword(secret, cfg.Server.Security.EncryptionKey)
						if decryptErr != nil {
							warnInvalidSecretConfig(path, value, "server.backup.encryption_password")
						} else {
							cfg.Server.Backup.EncryptionPassword = decrypted
						}
					} else {
						cfg.Server.Backup.EncryptionPassword = secret
					}
				}
			}
		}
	}
	metrics := mappingValue(root, "metrics")
	if metrics != nil {
		for _, service := range []string{"prometheus", "grafana"} {
			if serviceNode := mappingValue(metrics, service); serviceNode != nil {
				if value := mappingValue(serviceNode, "token"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "metrics."+service+".token"); ok {
						if cfg.Server.Metrics.Auth.Tokens == nil {
							cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
						}
						cfg.Server.Metrics.Auth.Tokens[service] = secret
					}
				}
			}
		}
		if loki := mappingValue(metrics, "loki"); loki != nil {
			if value := mappingValue(loki, "username"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "metrics.loki.username"); ok {
					cfg.Server.Metrics.Loki.Username = secret
				}
			}
			if value := mappingValue(loki, "password"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "metrics.loki.password"); ok {
					cfg.Server.Metrics.Loki.Password = secret
				}
			}
			if token := mappingValue(loki, "token"); token != nil {
				if value := mappingValue(token, "push"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "metrics.loki.token.push"); ok {
						cfg.Server.Metrics.Loki.Token.Push = secret
					}
				}
				if value := mappingValue(token, "pull"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "metrics.loki.token.pull"); ok {
						cfg.Server.Metrics.Loki.Token.Pull = secret
						if cfg.Server.Metrics.Auth.Tokens == nil {
							cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
						}
						cfg.Server.Metrics.Auth.Tokens["loki"] = secret
					}
				}
			}
		}
	}
	if metrics := mappingValue(server, "metrics"); metrics != nil {
		if loki := mappingValue(metrics, "loki"); loki != nil {
			cfgLoki := &cfg.Server.Metrics.Loki
			if value := mappingValue(loki, "username"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "server.metrics.loki.username"); ok {
					cfgLoki.Username = secret
				}
			}
			if value := mappingValue(loki, "password"); value != nil {
				if secret, ok := secretConfigString(path, configPaths, value, "server.metrics.loki.password"); ok {
					cfgLoki.Password = secret
				}
			}
			if token := mappingValue(loki, "token"); token != nil {
				if value := mappingValue(token, "push"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "server.metrics.loki.token.push"); ok {
						cfgLoki.Token.Push = secret
					}
				}
				if value := mappingValue(token, "pull"); value != nil {
					if secret, ok := secretConfigString(path, configPaths, value, "server.metrics.loki.token.pull"); ok {
						cfgLoki.Token.Pull = secret
						if cfg.Server.Metrics.Auth.Tokens == nil {
							cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
						}
						cfg.Server.Metrics.Auth.Tokens["loki"] = secret
					}
				}
			}
		}
		if auth := mappingValue(metrics, "auth"); auth != nil {
			if tokens := mappingValue(auth, "tokens"); tokens != nil && tokens.Kind == yaml.MappingNode {
				if cfg.Server.Metrics.Auth.Tokens == nil {
					cfg.Server.Metrics.Auth.Tokens = make(map[string]string)
				}
				for index := 0; index+1 < len(tokens.Content); index += 2 {
					key, value := tokens.Content[index], tokens.Content[index+1]
					if key.Kind == yaml.ScalarNode && value.Kind == yaml.ScalarNode && value.Tag == "!!str" {
						cfg.Server.Metrics.Auth.Tokens[key.Value] = value.Value
					} else {
						warnInvalidSecretConfig(path, value, "server.metrics.auth.tokens")
					}
				}
			}
		}
	}
	if contact := mappingValue(root, "contact"); contact != nil {
		for roleName, role := range map[string]*ContactRoleConfig{
			"admin": &cfg.Contact.Admin, "security": &cfg.Contact.Security,
			"abuse": &cfg.Contact.Abuse, "general": &cfg.Contact.General,
		} {
			roleNode := mappingValue(contact, roleName)
			if roleNode == nil || roleNode.Kind != yaml.MappingNode {
				continue
			}
			if role.Webhooks == nil {
				role.Webhooks = make(map[string]string)
			}
			if role.WebhookSecrets == nil {
				role.WebhookSecrets = make(map[string]string)
			}
			for transport := range defaultContactWebhooks() {
				for _, suffix := range []string{"", "_secret"} {
					key := "webhooks_" + transport + suffix
					value := mappingValue(roleNode, key)
					if value == nil {
						continue
					}
					if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
						warnInvalidSecretConfig(path, value, "contact."+roleName+"."+key)
						continue
					}
					if suffix == "_secret" {
						role.WebhookSecrets[transport] = value.Value
					} else {
						role.Webhooks[transport] = value.Value
					}
				}
			}
		}
	}
	return credentialDatabaseURL, sourceErr
}

func warnNonCredentialSecrets(source string, document *yaml.Node) {
	seen := make(map[string]bool)
	var visit func(*yaml.Node, []string)
	visit = func(node *yaml.Node, path []string) {
		if node == nil {
			return
		}
		if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
			visit(node.Content[0], path)
			return
		}
		if node.Kind == yaml.MappingNode {
			if len(node.Content) == 0 {
				if !isCredentialSecretPath(path, node) && !isCredentialSecretPathPrefix(path) {
					warnNonCredentialSecretKey(source, node, path, seen)
				}
				return
			}
			for index := 0; index+1 < len(node.Content); index += 2 {
				key, value := node.Content[index], node.Content[index+1]
				visit(value, append(append([]string(nil), path...), key.Value))
			}
			return
		}
		if !isCredentialSecretPath(path, node) {
			warnNonCredentialSecretKey(source, node, path, seen)
		}
	}
	visit(document, nil)
}

func warnNonCredentialSecretKey(source string, node *yaml.Node, path []string, seen map[string]bool) {
	key := strings.Join(path, ".")
	if key == "" || seen[key] {
		return
	}
	seen[key] = true
	log.Printf("WARNING invalid configuration file=%s line=%d key=%s; non-credential key in secrets.yml ignored", filepath.Base(source), node.Line, key)
}

func isCredentialSecretPath(path []string, value *yaml.Node) bool {
	key := strings.Join(path, ".")
	switch key {
	case "server.token", "security.encryption_key", "security.encryption_key_version",
		"server.security.encryption_key", "server.security.encryption_key_version",
		"notify.email.smtp_password", "server.notifications.email.smtp.password",
		"cache.password", "server.cache.password", "db.password", "server.database.password",
		"db.token", "server.database.token", "page.contact.captcha_secret_key",
		"server.pages.contact.captcha_secret_key", "backup.encryption.password", "server.backup.encryption.password",
		"backup.encryption_password", "server.backup.encryption_password",
		"metrics.prometheus.token", "metrics.grafana.token", "metrics.loki.token.push",
		"metrics.loki.token.pull", "metrics.loki.username", "metrics.loki.password",
		"server.metrics.loki.token.push", "server.metrics.loki.token.pull",
		"server.metrics.loki.username", "server.metrics.loki.password",
		"ssl.letsencrypt.dns_credentials", "server.ssl.letsencrypt.dns_credentials":
		return true
	case "db.url", "server.database.url":
		return value.Kind == yaml.ScalarNode && databaseConnectionHasCredentials(value.Value)
	case "cache.url", "server.cache.url":
		return value.Kind == yaml.ScalarNode && cacheURLHasCredentials(value.Value)
	}
	if len(path) == 3 && path[0] == "metrics" && (path[1] == "prometheus" || path[1] == "grafana" || path[1] == "loki") && path[2] == "token" {
		return true
	}
	if len(path) == 5 && path[0] == "server" && path[1] == "metrics" && path[2] == "auth" && path[3] == "tokens" && (path[4] == "prometheus" || path[4] == "grafana" || path[4] == "loki") {
		return true
	}
	if len(path) == 4 && path[0] == "server" && path[1] == "ssl" && path[2] == "letsencrypt" && path[3] == "dns_credentials" {
		return true
	}
	if len(path) == 4 && path[0] == "ssl" && path[1] == "letsencrypt" && path[2] == "dns_credentials" {
		return path[3] != "DNSUPDATE_TSIG_FILE"
	}
	if len(path) == 5 && path[0] == "server" && path[1] == "ssl" && path[2] == "letsencrypt" && path[3] == "dns_credentials" {
		return path[4] != "DNSUPDATE_TSIG_FILE"
	}
	if len(path) == 3 && path[0] == "webhooks" && path[2] == "secret" {
		return true
	}
	if len(path) == 3 && path[0] == "contact" && (path[1] == "admin" || path[1] == "security" || path[1] == "abuse" || path[1] == "general") {
		for _, transport := range []string{"telegram", "discord", "slack", "generic"} {
			if path[2] == "webhooks_"+transport || path[2] == "webhooks_"+transport+"_secret" {
				return true
			}
		}
	}
	return false
}

func isCredentialSecretPathPrefix(path []string) bool {
	key := strings.Join(path, ".")
	if key == "" {
		return true
	}
	for _, credential := range []string{
		"server.token", "security.encryption_key", "security.encryption_key_version",
		"server.security.encryption_key", "server.security.encryption_key_version",
		"notify.email.smtp_password", "server.notifications.email.smtp.password",
		"cache.password", "cache.url", "server.cache.password", "server.cache.url",
		"db.password", "db.token", "db.url", "server.database.password", "server.database.token", "server.database.url",
		"page.contact.captcha_secret_key", "server.pages.contact.captcha_secret_key",
		"backup.encryption.password", "server.backup.encryption.password", "backup.encryption_password", "server.backup.encryption_password",
		"metrics.prometheus.token", "metrics.grafana.token", "metrics.loki.token.push", "metrics.loki.token.pull",
		"metrics.loki.username", "metrics.loki.password", "server.metrics.loki.username", "server.metrics.loki.password",
		"server.metrics.loki.token.push", "server.metrics.loki.token.pull", "ssl.letsencrypt.dns_credentials",
		"server.ssl.letsencrypt.dns_credentials", "server.metrics.auth.tokens.prometheus",
		"server.metrics.auth.tokens.grafana", "server.metrics.auth.tokens.loki",
	} {
		if strings.HasPrefix(credential, key+".") {
			return true
		}
	}
	return key == "contact" || key == "contact.admin" || key == "contact.security" || key == "contact.abuse" || key == "contact.general" || key == "webhooks"
}

func secretConfigString(path string, configPaths []string, value *yaml.Node, key string) (string, bool) {
	if value != nil && value.Kind == yaml.ScalarNode && value.Tag == "!!str" {
		return value.Value, true
	}
	warnInvalidConfigDefault(configPaths, key, fmt.Errorf("must be a string"))
	return "", false
}

func warnInvalidSecretConfig(path string, value *yaml.Node, key string) {
	line := 0
	if value != nil {
		line = value.Line
	}
	log.Printf("WARNING invalid configuration file=%s line=%d key=%s; using defaults", filepath.Base(path), line, key)
}

func secretURLIsCredentialed(value string) bool {
	if databaseConnectionHasCredentials(value) {
		return true
	}
	_, err := url.Parse(value)
	return err != nil
}

func mergeSSLConfigFile(path string, current *SSLConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	ssl := mappingValue(mappingValue(&document, "server"), "ssl")
	if ssl == nil || ssl.Kind != yaml.MappingNode {
		return nil
	}
	var override struct {
		Enabled     *bool   `yaml:"enabled"`
		Cert        *string `yaml:"cert"`
		Key         *string `yaml:"key"`
		MinVersion  *string `yaml:"min_version"`
		LetsEncrypt *struct {
			Enabled        *bool              `yaml:"enabled"`
			Email          *string            `yaml:"email"`
			Challenge      *string            `yaml:"challenge"`
			Staging        *bool              `yaml:"staging"`
			DNSProvider    *string            `yaml:"dns_provider"`
			DNSCredentials *map[string]string `yaml:"dns_credentials"`
		} `yaml:"letsencrypt"`
	}
	if err := ssl.Decode(&override); err != nil {
		return err
	}
	if override.Enabled != nil {
		current.Enabled = *override.Enabled
	}
	if override.Cert != nil {
		current.Cert = *override.Cert
	}
	if override.Key != nil {
		current.Key = *override.Key
	}
	if override.MinVersion != nil {
		current.MinVersion = *override.MinVersion
	}
	if override.LetsEncrypt != nil {
		if override.LetsEncrypt.Enabled != nil {
			current.LetsEncrypt.Enabled = *override.LetsEncrypt.Enabled
		}
		if override.LetsEncrypt.Email != nil {
			current.LetsEncrypt.Email = *override.LetsEncrypt.Email
		}
		if override.LetsEncrypt.Challenge != nil {
			current.LetsEncrypt.Challenge = *override.LetsEncrypt.Challenge
		}
		if override.LetsEncrypt.Staging != nil {
			current.LetsEncrypt.Staging = *override.LetsEncrypt.Staging
		}
		if override.LetsEncrypt.DNSProvider != nil {
			current.LetsEncrypt.DNSProvider = *override.LetsEncrypt.DNSProvider
		}
		if override.LetsEncrypt.DNSCredentials != nil {
			if current.LetsEncrypt.DNSCredentials == nil {
				current.LetsEncrypt.DNSCredentials = make(map[string]string)
			}
			for name, value := range *override.LetsEncrypt.DNSCredentials {
				current.LetsEncrypt.DNSCredentials[name] = value
			}
		}
	}
	return nil
}

func defaultCompressionConfig() CompressionConfig {
	return CompressionConfig{Enabled: true, Level: 5, Types: []string{"text/html", "text/css", "text/javascript", "application/json", "application/xml"}}
}

func mergeCompressionConfigFile(path string, compression *CompressionConfig) error {
	data, err := readConfigFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(document.Content[0], "server"), "compression")
	if node == nil {
		return nil
	}
	if node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		log.Printf("WARNING configuration file=%s line=%d key=server.compression; ignoring invalid layer value", filepath.Base(path), node.Line)
		return nil
	}
	if enabled, count := mappingValueCount(node, "enabled"); enabled != nil && (enabled.Tag != "!!null" || count != 1) {
		value := strings.TrimSpace(enabled.Value)
		parsed, parseErr := ParseBool(value, compression.Enabled)
		if count != 1 || enabled.Kind != yaml.ScalarNode || enabled.Tag == "!!null" || parseErr != nil {
			log.Printf("WARNING configuration file=%s line=%d key=server.compression.enabled; ignoring invalid layer value", filepath.Base(path), enabled.Line)
		} else {
			compression.Enabled = parsed
		}
	}
	if level, count := mappingValueCount(node, "level"); level != nil && (level.Tag != "!!null" || count != 1) {
		value, parseErr := strconv.Atoi(strings.TrimSpace(level.Value))
		if count != 1 || level.Kind != yaml.ScalarNode || level.Tag == "!!null" || parseErr != nil || value < 1 || value > 9 {
			log.Printf("WARNING configuration file=%s line=%d key=server.compression.level; ignoring invalid layer value", filepath.Base(path), level.Line)
		} else {
			compression.Level = value
		}
	}
	if types, count := mappingValueCount(node, "types"); types != nil && (types.Tag != "!!null" || count != 1) {
		valid := count == 1 && types.Kind == yaml.SequenceNode
		values := make([]string, 0, len(types.Content))
		if valid && len(types.Content) > 0 {
			for _, item := range types.Content {
				value := strings.ToLower(strings.TrimSpace(item.Value))
				mediaType, _, mediaErr := mime.ParseMediaType(value)
				if item.Kind != yaml.ScalarNode || mediaErr != nil || !strings.Contains(mediaType, "/") {
					valid = false
					break
				}
				values = append(values, value)
			}
		}
		if !valid {
			log.Printf("WARNING configuration file=%s line=%d key=server.compression.types; ignoring invalid layer value", filepath.Base(path), types.Line)
		} else if len(values) > 0 {
			compression.Types = values
		}
	}
	return nil
}

func mergeRequestLimitsConfigFile(path string, limits *RequestLimitsConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	limitsNode := mappingValue(mappingValue(&document, "server"), "limits")
	if limitsNode == nil {
		return nil
	}
	if limitsNode.Tag == "!!null" {
		return nil
	}
	if limitsNode.Kind != yaml.MappingNode {
		log.Printf("WARNING configuration file=%s line=%d key=limit; ignoring invalid layer value", filepath.Base(path), limitsNode.Line)
		return nil
	}
	apply := func(key string, target *string, valid func(string) bool) {
		node, count := mappingValueCount(limitsNode, key)
		if node == nil || node.Tag == "!!null" && count == 1 {
			return
		}
		value := strings.TrimSpace(node.Value)
		if count != 1 || node.Kind != yaml.ScalarNode || node.Tag == "!!null" || !valid(value) {
			log.Printf("WARNING configuration file=%s line=%d key=limit.%s; ignoring invalid layer value", filepath.Base(path), node.Line, key)
			return
		}
		*target = value
	}
	apply("max_body_size", &limits.MaxBodySize, func(value string) bool {
		_, parseErr := parseRequestBodySize(value)
		return parseErr == nil
	})
	if node, count := mappingValueCount(limitsNode, "max_active_requests"); node != nil && (node.Tag != "!!null" || count != 1) {
		value, parseErr := strconv.Atoi(strings.TrimSpace(node.Value))
		if count != 1 || node.Kind != yaml.ScalarNode || node.Tag == "!!null" || parseErr != nil || value < 1 || value > 65536 {
			log.Printf("WARNING configuration file=%s line=%d key=limit.max_active_requests; ignoring invalid layer value", filepath.Base(path), node.Line)
		} else {
			limits.MaxActiveRequests = value
		}
	}
	apply("read_timeout", &limits.ReadTimeout, positiveDuration)
	apply("write_timeout", &limits.WriteTimeout, positiveDuration)
	apply("idle_timeout", &limits.IdleTimeout, positiveDuration)
	return nil
}

func positiveDuration(value string) bool {
	duration, err := time.ParseDuration(value)
	return err == nil && duration > 0
}

func mergeCacheConfigFile(path string, current *cache.CacheBackendConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	cacheNode := mappingValue(mappingValue(&document, "server"), "cache")
	if cacheNode == nil {
		return nil
	}
	if cacheNode.Kind != yaml.MappingNode {
		return fmt.Errorf("server.cache must be a mapping")
	}
	allowed := map[string]bool{
		"type": true, "url": true, "host": true, "port": true, "username": true,
		"password": true, "db": true, "tls": true, "tls_skip_verify": true,
		"tls_ca": true, "tls_cert": true, "tls_key": true, "pool_size": true,
		"min_idle": true, "timeout": true, "prefix": true, "ttl": true,
	}
	seen := make(map[string]bool)
	for index := 0; index+1 < len(cacheNode.Content); index += 2 {
		key := cacheNode.Content[index]
		if key.Kind != yaml.ScalarNode || !allowed[key.Value] {
			return fmt.Errorf("unknown server.cache key at line %d", key.Line)
		}
		if seen[key.Value] {
			return fmt.Errorf("duplicate server.cache.%s at line %d", key.Value, key.Line)
		}
		seen[key.Value] = true
	}
	candidate := *current
	if err := cacheNode.Decode(&candidate); err != nil {
		return err
	}
	if candidate.URL != "" {
		cacheType, ok := cacheTypeFromURL(candidate.URL)
		if !ok {
			return fmt.Errorf("server.cache.url is invalid; use the URL form")
		}
		candidate.Type = cacheType
	}
	*current = candidate
	return nil
}

func mergeBackupConfigFile(path string, current *BackupConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	root := configDocumentRoot(&document)
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	var layers []*yaml.Node
	if server := mappingValue(root, "server"); server != nil {
		if backup := mappingValue(server, "backup"); backup != nil {
			layers = append(layers, backup)
		}
	}
	if backup := mappingValue(root, "backup"); backup != nil {
		layers = append(layers, backup)
	}
	for _, layer := range layers {
		candidate := *current
		if err := layer.Decode(&candidate); err != nil {
			return fmt.Errorf("invalid backup settings: %w", err)
		}
		*current = candidate
	}
	return nil
}

func mergeSchedulerConfigFile(path string, current *ScheduleConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	schedulerNode := mappingValue(&document, "scheduler")
	if schedulerNode == nil {
		schedulerNode = mappingValue(mappingValue(&document, "server"), "scheduler")
	}
	if schedulerNode == nil {
		return nil
	}
	if schedulerNode.Kind != yaml.MappingNode {
		return fmt.Errorf("scheduler must be a mapping")
	}
	allowedTasks := defaultSchedulerTasks()
	seen := make(map[string]bool)
	for index := 0; index+1 < len(schedulerNode.Content); index += 2 {
		key, value := schedulerNode.Content[index], schedulerNode.Content[index+1]
		if key.Kind != yaml.ScalarNode || key.Value != "timezone" && key.Value != "catch_up_window" {
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("invalid scheduler key at line %d", key.Line)
			}
			if _, known := allowedTasks[key.Value]; !known && key.Value != "tasks" {
				return fmt.Errorf("unknown scheduler task %s at line %d", key.Value, key.Line)
			}
		}
		if seen[key.Value] {
			return fmt.Errorf("duplicate scheduler.%s at line %d", key.Value, key.Line)
		}
		seen[key.Value] = true
		if key.Value == "timezone" || key.Value == "catch_up_window" {
			continue
		}
		if key.Value == "tasks" {
			if value.Kind != yaml.MappingNode {
				return fmt.Errorf("legacy scheduler.tasks must be a mapping")
			}
			continue
		}
		if value.Kind != yaml.MappingNode {
			return fmt.Errorf("scheduler.%s must be a mapping", key.Value)
		}
		allowedTaskFields := map[string]bool{"enabled": true, "schedule": true, "retry_on_fail": true, "retry_delay": true, "timeout": true}
		seenTaskFields := make(map[string]bool)
		for settingIndex := 0; settingIndex+1 < len(value.Content); settingIndex += 2 {
			setting := value.Content[settingIndex]
			if setting.Kind != yaml.ScalarNode || !allowedTaskFields[setting.Value] {
				return fmt.Errorf("unknown scheduler.%s key at line %d", key.Value, setting.Line)
			}
			if seenTaskFields[setting.Value] {
				return fmt.Errorf("duplicate scheduler.%s.%s at line %d", key.Value, setting.Value, setting.Line)
			}
			seenTaskFields[setting.Value] = true
		}
	}
	var candidate ScheduleConfig
	if err := schedulerNode.Decode(&candidate); err != nil {
		return err
	}
	if candidate.Timezone != "" {
		current.Timezone = candidate.Timezone
	}
	if candidate.CatchUpWindow != "" {
		current.CatchUpWindow = candidate.CatchUpWindow
	}
	if current.Tasks == nil {
		current.Tasks = make(map[string]SchedulerTaskConfig)
	}
	for name, incoming := range candidate.Tasks {
		merged := current.Tasks[name]
		if incoming.Schedule != "" {
			merged.Schedule = incoming.Schedule
		}
		if incoming.Enabled != nil {
			value := *incoming.Enabled
			merged.Enabled = &value
		}
		if incoming.RetryOnFail != nil {
			value := *incoming.RetryOnFail
			merged.RetryOnFail = &value
		}
		if incoming.RetryDelay != "" {
			merged.RetryDelay = incoming.RetryDelay
		}
		if incoming.Timeout != "" {
			merged.Timeout = incoming.Timeout
		}
		current.Tasks[name] = merged
	}
	return nil
}

func mergeMaintenanceConfigFile(path string, current *MaintenanceConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	maintenance := mappingValue(mappingValue(&document, "server"), "maintenance")
	if maintenance == nil {
		return nil
	}
	if maintenance.Tag == "!!null" {
		return nil
	}
	if maintenance.Kind != yaml.MappingNode {
		return fmt.Errorf("server.maintenance must be a mapping")
	}
	mergeMaintenanceCleanup(path, mappingValue(maintenance, "cleanup"), &current.Cleanup)
	mergeMaintenanceNotify(path, mappingValue(maintenance, "notify"), &current.Notify)
	selfHealing := mappingValue(maintenance, "self_healing")
	if selfHealing == nil {
		return nil
	}
	if selfHealing.Tag == "!!null" {
		return nil
	}
	if selfHealing.Kind != yaml.MappingNode {
		return fmt.Errorf("server.maintenance.self_healing must be a mapping")
	}
	seen := make(map[string]bool)
	for index := 0; index+1 < len(selfHealing.Content); index += 2 {
		key, value := selfHealing.Content[index], selfHealing.Content[index+1]
		if key.Kind != yaml.ScalarNode || (key.Value != "retry_interval" && key.Value != "max_attempts") {
			log.Printf("Warning: unknown server.maintenance.self_healing key in %s at line %d; ignoring it", filepath.Base(path), key.Line)
			continue
		}
		if seen[key.Value] {
			log.Printf("Warning: duplicate server.maintenance.self_healing.%s in %s; using default", key.Value, filepath.Base(path))
			if key.Value == "retry_interval" {
				current.SelfHealing.RetryInterval = "30s"
			} else {
				current.SelfHealing.MaxAttempts = 0
			}
			continue
		}
		seen[key.Value] = true
		if value.Tag == "!!null" {
			continue
		}
		switch key.Value {
		case "retry_interval":
			var setting string
			interval, parseErr := time.Duration(0), error(nil)
			if err := value.Decode(&setting); err != nil {
				parseErr = err
			} else {
				interval, parseErr = time.ParseDuration(strings.TrimSpace(setting))
			}
			if parseErr != nil || interval <= 0 {
				log.Printf("Warning: invalid server.maintenance.self_healing.retry_interval in %s; using default 30s", filepath.Base(path))
			} else {
				current.SelfHealing.RetryInterval = interval.String()
			}
		case "max_attempts":
			var attempts int
			if err := value.Decode(&attempts); err != nil || attempts < 0 {
				log.Printf("Warning: invalid server.maintenance.self_healing.max_attempts in %s; using default 0", filepath.Base(path))
			} else {
				current.SelfHealing.MaxAttempts = attempts
			}
		}
	}
	return nil
}

func mergeMaintenanceNotify(path string, notify *yaml.Node, current *MaintenanceNotifyConfig) {
	if notify == nil {
		return
	}
	if notify.Tag == "!!null" {
		return
	}
	if notify.Kind != yaml.MappingNode {
		log.Printf("Warning: invalid server.maintenance.notify in %s; using defaults", filepath.Base(path))
		current.OnEnter, current.OnExit = true, true
		return
	}
	seen := make(map[string]bool)
	for index := 0; index+1 < len(notify.Content); index += 2 {
		key, value := notify.Content[index], notify.Content[index+1]
		if key.Kind != yaml.ScalarNode || (key.Value != "on_enter" && key.Value != "on_exit") {
			log.Printf("Warning: unknown server.maintenance.notify key in %s at line %d; ignoring it", filepath.Base(path), key.Line)
			continue
		}
		if seen[key.Value] {
			log.Printf("Warning: duplicate server.maintenance.notify.%s in %s; using default", key.Value, filepath.Base(path))
			if key.Value == "on_enter" {
				current.OnEnter = true
			} else {
				current.OnExit = true
			}
			continue
		}
		seen[key.Value] = true
		if value.Tag == "!!null" {
			continue
		}
		var setting bool
		if value.Decode(&setting) != nil {
			log.Printf("Warning: invalid server.maintenance.notify.%s in %s; using default true", key.Value, filepath.Base(path))
			setting = true
		}
		if key.Value == "on_enter" {
			current.OnEnter = setting
		} else {
			current.OnExit = setting
		}
	}
}

func mergeMaintenanceCleanup(path string, cleanup *yaml.Node, current *MaintenanceCleanupConfig) {
	if cleanup == nil {
		return
	}
	if cleanup.Tag == "!!null" {
		return
	}
	if cleanup.Kind != yaml.MappingNode {
		log.Printf("Warning: invalid server.maintenance.cleanup in %s; using defaults", filepath.Base(path))
		current.DiskThreshold, current.LogRetentionDays = 90, 7
		return
	}
	seen := make(map[string]bool)
	for index := 0; index+1 < len(cleanup.Content); index += 2 {
		key, value := cleanup.Content[index], cleanup.Content[index+1]
		if key.Kind != yaml.ScalarNode || (key.Value != "disk_threshold" && key.Value != "log_retention_days") {
			log.Printf("Warning: unknown server.maintenance.cleanup key in %s at line %d; ignoring it", filepath.Base(path), key.Line)
			continue
		}
		if seen[key.Value] {
			log.Printf("Warning: duplicate server.maintenance.cleanup.%s in %s; using default", key.Value, filepath.Base(path))
			if key.Value == "disk_threshold" {
				current.DiskThreshold = 90
			} else {
				current.LogRetentionDays = 7
			}
			continue
		}
		seen[key.Value] = true
		if value.Tag == "!!null" {
			continue
		}
		var setting int
		if value.Decode(&setting) != nil {
			setMaintenanceCleanupDefault(current, key.Value)
			log.Printf("Warning: invalid server.maintenance.cleanup.%s in %s; using default", key.Value, filepath.Base(path))
			continue
		}
		switch key.Value {
		case "disk_threshold":
			if setting < 1 || setting > 100 {
				setMaintenanceCleanupDefault(current, key.Value)
				log.Printf("Warning: invalid server.maintenance.cleanup.disk_threshold in %s; using default 90", filepath.Base(path))
			} else {
				current.DiskThreshold = setting
			}
		case "log_retention_days":
			if setting < 1 || setting > 3650 {
				setMaintenanceCleanupDefault(current, key.Value)
				log.Printf("Warning: invalid server.maintenance.cleanup.log_retention_days in %s; using default 7", filepath.Base(path))
			} else {
				current.LogRetentionDays = setting
			}
		}
	}
}

func setMaintenanceCleanupDefault(current *MaintenanceCleanupConfig, key string) {
	if key == "disk_threshold" {
		current.DiskThreshold = 90
	} else {
		current.LogRetentionDays = 7
	}
}

func validateMaintenanceCleanup(current *MaintenanceCleanupConfig) {
	if current.DiskThreshold < 1 || current.DiskThreshold > 100 {
		log.Printf("Warning: invalid server.maintenance.cleanup.disk_threshold; using default 90")
		current.DiskThreshold = 90
	}
	if current.LogRetentionDays < 1 || current.LogRetentionDays > 3650 {
		log.Printf("Warning: invalid server.maintenance.cleanup.log_retention_days; using default 7")
		current.LogRetentionDays = 7
	}
}

func mergePrivacyConfigFile(path string, privacy *PrivacyConfig) error {
	applyPrivacyDefaults(privacy)
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err = sanitizePrivacyConfigData(path, data)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	privacyNode := mappingValue(&document, "privacy")
	if privacyNode == nil {
		return nil
	}
	return privacyNode.Decode(privacy)
}

func mergeContactConfigFile(path string, current *ContactConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(&document, "contact")
	if node == nil {
		return nil
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "contact", node, &candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeSEOConfigFile(path string, current *SEOConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	sanitizeSEOConfigNode(path, &document)
	seo := mappingValue(mappingValue(&document, "server"), "seo")
	if seo == nil {
		return nil
	}
	return decodeKnownConfigNode(path, "server.seo", seo, current)
}

func sanitizeSEOConfigNode(source string, document *yaml.Node) {
	seo := mappingValue(mappingValue(document, "server"), "seo")
	if seo == nil || seo.Kind != yaml.MappingNode {
		return
	}
	if canonical := mappingValue(seo, "canonical"); canonical != nil && canonical.Tag == "!!str" && !validSEOCanonical(canonical.Value) {
		warnInvalidSEOValue(source, "server.seo.canonical", canonical.Line)
		removeMappingKey(seo, "canonical")
	}
	if metaTags := mappingValue(seo, "meta_tags"); metaTags != nil && metaTags.Kind == yaml.MappingNode {
		filterSEOMapEntries(source, metaTags, "server.seo.meta_tags", validSEOMetaEntry)
	}
	verification := mappingValue(seo, "verification")
	if verification == nil || verification.Kind != yaml.MappingNode {
		return
	}
	for _, item := range []struct {
		name    string
		pattern string
	}{
		{name: "google", pattern: `^[A-Za-z0-9]{1,43}$`},
		{name: "bing", pattern: `^[A-Fa-f0-9]{1,32}$`},
		{name: "yandex", pattern: `^[a-f0-9]{1,32}$`},
		{name: "baidu", pattern: `^[A-Za-z0-9_-]{1,64}$`},
		{name: "pinterest", pattern: `^[A-Za-z0-9_-]{1,64}$`},
		{name: "facebook", pattern: `^[A-Za-z0-9_-]{1,64}$`},
	} {
		value := mappingValue(verification, item.name)
		if value == nil || value.Value == "" {
			continue
		}
		matched, _ := regexp.MatchString(item.pattern, value.Value)
		if value.Tag != "!!str" || !matched {
			warnInvalidSEOValue(source, "server.seo.verification."+item.name, value.Line)
			removeMappingKey(verification, item.name)
		}
	}
	if custom := mappingValue(verification, "custom"); custom != nil && custom.Kind == yaml.MappingNode {
		filterSEOMapEntries(source, custom, "server.seo.verification.custom", validSEOVerificationEntry)
	}
}

func filterSEOMapEntries(source string, mapping *yaml.Node, prefix string, valid func(string, string) bool) {
	content := make([]*yaml.Node, 0, len(mapping.Content))
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		key, value := mapping.Content[index], mapping.Content[index+1]
		if value.Tag != "!!str" || !valid(key.Value, value.Value) {
			warnInvalidSEOValue(source, prefix+"."+key.Value, key.Line)
			continue
		}
		content = append(content, key, value)
	}
	mapping.Content = content
}

func validSEOMetaEntry(name, value string) bool {
	return validSEOMetaName(name) && strings.TrimSpace(value) != "" && len(value) <= 512 && !strings.ContainsAny(value, "<>\r\n\x00")
}

func validSEOVerificationEntry(name, value string) bool {
	return validSEOMetaName(name) && strings.TrimSpace(value) != "" && len(value) <= 256 && !strings.ContainsAny(value, "<>\r\n\x00")
}

func validSEOCanonical(value string) bool {
	canonical, err := url.Parse(strings.TrimSpace(value))
	return err == nil && canonical.Host != "" && canonical.User == nil && canonical.RawQuery == "" && canonical.Fragment == "" && (strings.EqualFold(canonical.Scheme, "https") || strings.EqualFold(canonical.Scheme, "http"))
}

func warnInvalidSEOValue(source, key string, line int) {
	log.Printf("WARNING configuration file=%s line=%d key=%s; ignoring invalid layer value", filepath.Base(source), line, key)
}

func mergeComplianceConfigFile(path string, current *ComplianceConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(&document, "server"), "compliance")
	if node == nil {
		return nil
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "server.compliance", node, &candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeI18nConfigFile(path string, current *I18nConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(&document, "server"), "i18n")
	if node == nil {
		return nil
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "server.i18n", node, &candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeRateLimitConfigFile(path string, current *RateLimitConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(&document, "server"), "rate_limit")
	if node == nil {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("server.rate_limit must be a mapping")
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "server.rate_limit", node, &candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeLogsConfigFile(path string, current *LogsConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(&document, "server"), "logs")
	if node == nil {
		return nil
	}
	baseData, err := yaml.Marshal(*current)
	if err != nil {
		return err
	}
	var baseDocument yaml.Node
	if err := yaml.Unmarshal(baseData, &baseDocument); err != nil {
		return err
	}
	base := baseDocument.Content[0]
	mergeMigrationOverride(base, node)
	var candidate LogsConfig
	if err := base.Decode(&candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeMetricsConfigFile(path string, current *MetricsConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(mappingValue(&document, "server"), "metrics")
	if node == nil {
		return nil
	}
	candidate := *current
	if err := node.Decode(&candidate); err != nil {
		return err
	}
	candidate.TokenCreated = current.TokenCreated
	*current = candidate
	return nil
}

func mergeHealthzConfigFile(path string, current *HealthzConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(&document, "healthz")
	if node == nil {
		node = mappingValue(mappingValue(&document, "server"), "healthz")
	}
	if node == nil {
		return nil
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "healthz", node, &candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeWebConfigFile(path string, current *WebConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	node := mappingValue(&document, "web")
	if node == nil {
		return nil
	}
	candidate := *current
	if err := decodeKnownConfigNode(path, "web", node, &candidate); err != nil {
		return err
	}
	if mappingValue(node, "cors") != nil {
		candidate.corsSet = true
	}
	// Theme and accent are loaded from the merged configuration separately.
	candidate.UI = current.UI
	*current = candidate
	return nil
}

func decodeKnownConfigNode(source, prefix string, node *yaml.Node, target any) error {
	value := reflect.ValueOf(target)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return fmt.Errorf("configuration target must be a non-nil pointer")
	}
	if node.Kind != yaml.MappingNode {
		log.Printf("WARNING invalid configuration file=%s line=%d key=%s; ignoring this layer value", filepath.Base(source), node.Line, prefix)
		return nil
	}
	filterUnknownConfigFields(node, value.Elem().Type(), source, prefix)
	filterInvalidConfigValues(node, value.Elem().Type(), source, prefix)
	data, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	return decoder.Decode(target)
}

func mergePagesAndBrandingConfigFile(path string, server *ServerSettings) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	if serverNode == nil {
		return nil
	}
	if pagesNode := mappingValue(serverNode, "pages"); pagesNode != nil {
		if err := pagesNode.Decode(&server.Pages); err != nil {
			return err
		}
	}
	if brandingNode := mappingValue(serverNode, "branding"); brandingNode != nil {
		if err := brandingNode.Decode(&server.Branding); err != nil {
			return err
		}
	}
	if !validPageContentBody(server.Pages.Help.Content) {
		if server.Pages.Help.Content != nil {
			log.Printf("Warning: invalid server.pages.help.content; using built-in content")
		}
		server.Pages.Help.Content = nil
	}
	validatePageContent(&server.Branding.Content)
	return nil
}

func mergeWebUIConfigFile(path string, current *WebUIConfig) error {
	if filepath.Base(path) != "branding.yml" {
		return nil
	}
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	webNode := mappingValue(&document, "web")
	if uiNode := mappingValue(webNode, "ui"); uiNode != nil {
		if err := uiNode.Decode(current); err != nil {
			return err
		}
	}
	return nil
}

func validToastPosition(position string) bool {
	switch position {
	case "top-right", "top-left", "bottom-right", "bottom-left":
		return true
	default:
		return false
	}
}

func mergeTrackingConfigFile(path string, current *TrackingConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	trackingNode := mappingValue(serverNode, "tracking")
	if trackingNode == nil {
		return nil
	}
	if trackingNode.Kind != yaml.MappingNode {
		return fmt.Errorf("server.tracking must be a mapping")
	}
	allowed := map[string]bool{"type": true, "id": true, "url": true}
	seen := make(map[string]bool)
	for index := 0; index+1 < len(trackingNode.Content); index += 2 {
		key := trackingNode.Content[index]
		if key.Kind != yaml.ScalarNode || !allowed[key.Value] || seen[key.Value] {
			return fmt.Errorf("unknown or duplicate server.tracking key at line %d", key.Line)
		}
		seen[key.Value] = true
	}
	candidate := *current
	if err := trackingNode.Decode(&candidate); err != nil {
		return err
	}
	*current = candidate
	return nil
}

func mergeCSRFConfigFile(filename string, current *CSRFConfig) error {
	data, err := readConfigFile(filename)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	csrfNode := mappingValue(serverNode, "csrf")
	if csrfNode == nil {
		return nil
	}
	return csrfNode.Decode(current)
}

func mergeGeoIPConfigFile(path string, geoipConfig *GeoIPConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	if serverNode == nil {
		return nil
	}
	geoipNode := mappingValue(serverNode, "geoip")
	if geoipNode == nil {
		return nil
	}
	return geoipNode.Decode(geoipConfig)
}

func mergeOverlayConfigFile(path string, server *ServerSettings) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	serverNode := mappingValue(&document, "server")
	if node := mappingValue(serverNode, "tor"); node != nil {
		if err := node.Decode(&server.Tor); err != nil {
			return fmt.Errorf("decode Tor settings: %w", err)
		}
	}
	if node := mappingValue(serverNode, "i2p"); node != nil {
		if err := node.Decode(&server.I2P); err != nil {
			return fmt.Errorf("decode I2P settings: %w", err)
		}
	}
	return nil
}

func validatePageContent(content *BrandingContentConfig) {
	keys := []string{"header", "about", "privacy", "terms", "footer"}
	for index, item := range []*PageContentEntry{&content.Header, &content.About, &content.Privacy, &content.Terms, &content.Footer} {
		if item.Format == "" && item.Body == nil {
			continue
		}
		if item.Format == "" {
			item.Format = "md"
			if index == 0 || index == 4 {
				item.Format = "html"
			}
		}
		valid := item.Format == "md" || item.Format == "html" || item.Format == "txt"
		if (item == &content.Header || item == &content.Footer) && item.Format != "html" {
			valid = false
		}
		if !valid || !validPageContentBody(item.Body) {
			log.Printf("Warning: invalid server.branding.content.%s; using built-in content", keys[index])
			*item = PageContentEntry{}
		}
	}
}

func validPageContentBody(body any) bool {
	switch value := body.(type) {
	case string:
		return len(value) <= 256*1024 && !strings.ContainsRune(value, '\x00')
	case map[string]any:
		if len(value) == 0 {
			return false
		}
		for language, item := range value {
			text, ok := item.(string)
			if !ok || len(text) > 256*1024 || strings.ContainsRune(text, '\x00') || (language != "default" && !validLanguageTag(language)) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func validLanguageTag(value string) bool {
	if value == "" || len(value) > 35 {
		return false
	}
	for _, char := range value {
		lowercase := char >= 'a' && char <= 'z'
		uppercase := char >= 'A' && char <= 'Z'
		digit := char >= '0' && char <= '9'
		if !lowercase && !uppercase && !digit && char != '-' {
			return false
		}
	}
	return true
}

type privacyConfigKind uint8

const (
	privacyString privacyConfigKind = iota
	privacyBool
	privacyMap
	privacySequence
	privacyStringOrLanguageMap
)

type privacyConfigField struct {
	kind         privacyConfigKind
	fields       map[string]privacyConfigField
	itemRequired []string
	maxLength    int
	minLength    int
	maxItems     int
	urlRule      privacyURLRule
	pattern      string
}

type privacyURLRule uint8

const (
	privacyNoURLRule privacyURLRule = iota
	privacyRelativeOrHTTPSURL
	privacyHTTPSURL
)

func privacyStringFieldMax(maximum int) privacyConfigField {
	return privacyConfigField{kind: privacyString, maxLength: maximum}
}
func privacyBoolField() privacyConfigField { return privacyConfigField{kind: privacyBool} }
func privacyURLField(rule privacyURLRule) privacyConfigField {
	return privacyConfigField{kind: privacyString, urlRule: rule}
}
func privacyMapField(fields map[string]privacyConfigField) privacyConfigField {
	return privacyConfigField{kind: privacyMap, fields: fields}
}

var privacyConfigSchema = map[string]privacyConfigField{
	"data": privacyMapField(map[string]privacyConfigField{
		"sold": privacyBoolField(), "stored_on_server": privacyBoolField(),
		"sharing": {kind: privacySequence, maxItems: 20, fields: map[string]privacyConfigField{
			"condition": privacyStringFieldMax(500), "when": privacyStringFieldMax(500), "data": privacyStringFieldMax(500),
		}, itemRequired: []string{"condition", "when", "data"}},
	}),
	"retention": privacyMapField(map[string]privacyConfigField{
		"period": {kind: privacyStringOrLanguageMap, maxLength: 2000}, "export_available": privacyBoolField(), "deletion_available": privacyBoolField(),
	}),
	"consent": privacyMapField(map[string]privacyConfigField{
		"show_until_acknowledged": privacyBoolField(),
		"message":                 privacyStringFieldMax(2000),
		"message_if_sold":         privacyStringFieldMax(2000),
		"policy_text":             privacyStringFieldMax(80),
		"policy_url":              privacyURLField(privacyRelativeOrHTTPSURL),
		"policy_version":          {kind: privacyString, minLength: 1, maxLength: 32, pattern: "version"},
		"buttons_decline":         privacyStringFieldMax(40),
		"buttons_accept":          privacyStringFieldMax(40),
		"show_preferences":        privacyBoolField(),
		"preferences_text":        privacyStringFieldMax(40),
	}),
	"cookies": privacyMapField(map[string]privacyConfigField{
		"preferences_enabled": privacyBoolField(), "analytics_enabled": privacyBoolField(),
	}),
	"third_party": privacyMapField(map[string]privacyConfigField{
		"services": {kind: privacySequence, maxItems: 50, fields: map[string]privacyConfigField{
			"name": privacyStringFieldMax(200), "purpose": privacyStringFieldMax(200),
			"data_sent": privacyStringFieldMax(200), "policy_url": privacyURLField(privacyHTTPSURL),
		}, itemRequired: []string{"name", "purpose", "data_sent", "policy_url"}},
	}),
}

// sanitizePrivacyConfigData removes invalid privacy fields before strict YAML
// decoding. Omitted fields retain their prior value or the built-in default.
func sanitizePrivacyConfigData(path string, data []byte) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) == 0 {
		return data, nil
	}
	root := document.Content[0]
	privacyNodes := mappingOccurrences(root, "privacy")
	if len(privacyNodes) > 1 {
		logPrivacyConfigWarning(path, privacyNodes[1], "")
		removeMappingKey(root, "privacy")
	} else if len(privacyNodes) == 1 {
		privacyNode := privacyNodes[0]
		if privacyNode.Tag == "!!null" {
			removeMappingKey(root, "privacy")
		} else if privacyNode.Kind != yaml.MappingNode {
			logPrivacyConfigWarning(path, privacyNode, "")
			removeMappingKey(root, "privacy")
		} else {
			validatePrivacyMapping(path, privacyNode, "privacy", privacyConfigSchema)
		}
	}
	return yaml.Marshal(&document)
}

func validatePrivacyConfigContainerTypes(document *yaml.Node) error {
	if document == nil || len(document.Content) == 0 {
		return nil
	}
	root := document.Content[0]
	privacyNodes := mappingOccurrences(root, "privacy")
	prefix := "privacy"
	if len(privacyNodes) != 1 {
		return nil
	}
	privacy := privacyNodes[0]
	if privacy.Tag == "!!null" {
		return nil
	}
	if privacy.Kind != yaml.MappingNode {
		return &privacyContainerTypeError{Key: prefix}
	}
	return validatePrivacyContainerTypes(privacy, prefix, privacyConfigSchema)
}

func mappingOccurrences(node *yaml.Node, key string) []*yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	var values []*yaml.Node
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			values = append(values, node.Content[index+1])
		}
	}
	return values
}

func removeMappingKey(node *yaml.Node, key string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	content := make([]*yaml.Node, 0, len(node.Content))
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			continue
		}
		content = append(content, node.Content[index], node.Content[index+1])
	}
	node.Content = content
}

type privacyContainerTypeError struct {
	Key string
}

func (err *privacyContainerTypeError) Error() string {
	return fmt.Sprintf("%s has the wrong container type", err.Key)
}

func validatePrivacyContainerTypes(node *yaml.Node, prefix string, schema map[string]privacyConfigField) error {
	if node == nil || node.Kind != yaml.MappingNode {
		return &privacyContainerTypeError{Key: prefix}
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		keyNode, valueNode := node.Content[index], node.Content[index+1]
		field, known := schema[keyNode.Value]
		if !known || valueNode.Tag == "!!null" {
			continue
		}
		key := prefix + "." + keyNode.Value
		switch field.kind {
		case privacyMap:
			if valueNode.Kind != yaml.MappingNode {
				return &privacyContainerTypeError{Key: key}
			}
			if err := validatePrivacyContainerTypes(valueNode, key, field.fields); err != nil {
				return err
			}
		case privacySequence:
			if valueNode.Kind != yaml.SequenceNode {
				return &privacyContainerTypeError{Key: key}
			}
			for _, item := range valueNode.Content {
				if item.Kind != yaml.MappingNode {
					return &privacyContainerTypeError{Key: key}
				}
				if err := validatePrivacyContainerTypes(item, key, field.fields); err != nil {
					return err
				}
			}
		case privacyStringOrLanguageMap:
			if valueNode.Kind == yaml.MappingNode {
				for _, value := range valueNode.Content {
					if value.Kind != yaml.ScalarNode {
						return &privacyContainerTypeError{Key: key}
					}
				}
			} else if valueNode.Kind != yaml.ScalarNode {
				return &privacyContainerTypeError{Key: key}
			}
		default:
			if valueNode.Kind != yaml.ScalarNode {
				return &privacyContainerTypeError{Key: key}
			}
		}
	}
	return nil
}

func validatePrivacyMapping(path string, node *yaml.Node, prefix string, schema map[string]privacyConfigField) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	counts := make(map[string]int)
	for index := 0; index+1 < len(node.Content); index += 2 {
		counts[node.Content[index].Value]++
	}
	content := make([]*yaml.Node, 0, len(node.Content))
	for index := 0; index+1 < len(node.Content); index += 2 {
		keyNode, valueNode := node.Content[index], node.Content[index+1]
		key := keyNode.Value
		qualified := key
		if prefix != "" {
			qualified = prefix + "." + key
		}
		field, known := schema[key]
		if !known || counts[key] > 1 {
			if counts[key] <= 1 || index > 0 {
				logPrivacyConfigWarning(path, keyNode, qualified)
			}
			continue
		}
		if !validPrivacyValue(path, valueNode, qualified, field) {
			continue
		}
		content = append(content, keyNode, valueNode)
	}
	node.Content = content
}

func validPrivacyValue(path string, node *yaml.Node, key string, field privacyConfigField) bool {
	if node == nil {
		logPrivacyConfigWarning(path, node, key)
		return false
	}
	if node.Tag == "!!null" {
		return false
	}
	switch field.kind {
	case privacyString:
		if node.Kind == yaml.ScalarNode && node.Tag == "!!str" && validPrivacyString(node.Value, field) {
			return true
		}
	case privacyBool:
		if node.Kind == yaml.ScalarNode && node.Tag == "!!bool" {
			value := strings.ToLower(node.Value)
			if value != "true" && value != "false" {
				logPrivacyConfigWarning(path, node, key)
				return false
			}
			return true
		}
	case privacyMap:
		if node.Kind == yaml.MappingNode {
			validatePrivacyMapping(path, node, key, field.fields)
			return true
		}
	case privacySequence:
		if node.Kind == yaml.SequenceNode {
			return validatePrivacySequence(path, node, key, field)
		}
	case privacyStringOrLanguageMap:
		if node.Kind == yaml.ScalarNode && node.Tag == "!!str" && (field.maxLength == 0 || len(node.Value) <= field.maxLength) {
			return true
		}
		if node.Kind == yaml.MappingNode {
			content := make([]*yaml.Node, 0, len(node.Content))
			counts := make(map[string]int)
			for index := 0; index+1 < len(node.Content); index += 2 {
				counts[node.Content[index].Value]++
			}
			for index := 0; index+1 < len(node.Content); index += 2 {
				lang, value := node.Content[index], node.Content[index+1]
				if counts[lang.Value] > 1 || value.Tag == "!!null" || value.Kind != yaml.ScalarNode || value.Tag != "!!str" || (field.maxLength > 0 && len(value.Value) > field.maxLength) {
					logPrivacyConfigWarning(path, value, key+"."+lang.Value)
					continue
				}
				content = append(content, lang, value)
			}
			node.Content = content
			return true
		}
	}
	logPrivacyConfigWarning(path, node, key)
	return false
}

func validPrivacyString(value string, field privacyConfigField) bool {
	if field.minLength > 0 && len(value) < field.minLength || field.maxLength > 0 && len(value) > field.maxLength {
		return false
	}
	if field.pattern == "version" {
		for _, char := range value {
			if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", char) {
				return false
			}
		}
	}
	if field.urlRule == privacyNoURLRule {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" && parsed.Scheme != "" || parsed.User != nil {
		return false
	}
	if field.urlRule == privacyHTTPSURL {
		return parsed.Scheme == "https" && parsed.Hostname() != ""
	}
	if parsed.Scheme == "https" {
		return parsed.Hostname() != ""
	}
	return parsed.Scheme == "" && parsed.Host == "" && strings.HasPrefix(parsed.Path, "/") && !strings.HasPrefix(parsed.Path, "//")
}

func validatePrivacySequence(path string, node *yaml.Node, key string, field privacyConfigField) bool {
	items := make([]*yaml.Node, 0, len(node.Content))
	for _, item := range node.Content {
		if field.maxItems > 0 && len(items) >= field.maxItems {
			logPrivacyConfigWarning(path, item, key)
			continue
		}
		if item.Kind != yaml.MappingNode || item.Tag == "!!null" {
			logPrivacyConfigWarning(path, item, key)
			continue
		}
		validatePrivacyMapping(path, item, key, field.fields)
		valid := true
		for _, required := range field.itemRequired {
			if value := mappingValue(item, required); value == nil || value.Tag == "!!null" || value.Value == "" {
				valid = false
				break
			}
		}
		if !valid {
			logPrivacyConfigWarning(path, item, key)
			continue
		}
		items = append(items, item)
	}
	node.Content = items
	return true
}

func logPrivacyConfigWarning(path string, node *yaml.Node, key string) {
	line := 0
	if node != nil {
		line = node.Line
	}
	if key == "" {
		key = "privacy"
	}
	log.Printf("WARNING invalid configuration file %s line %d key %s; using the default", filepath.Base(path), line, key)
}

func mergeCLIConfigFile(path string, cli *CLIConfig) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	node := mappingValue(&doc, "cli")
	if node == nil {
		return nil
	}
	return decodeKnownConfigNode(path, "cli", node, cli)
}

func writeMetricsTokenSecret(path, service, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	tokens := ensureMapping(ensureMapping(ensureMapping(ensureMapping(doc.Content[0], "server"), "metrics"), "auth"), "tokens")
	setMappingScalar(tokens, service, value)
	return writeConfigNode(path, &doc)
}

func writeLokiSecret(path string, keys []string, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	node := ensureMapping(ensureMapping(ensureMapping(doc.Content[0], "server"), "metrics"), "loki")
	for _, key := range keys[:len(keys)-1] {
		node = ensureMapping(node, key)
	}
	setMappingScalar(node, keys[len(keys)-1], value)
	return writeConfigNode(path, &doc)
}

func removeLokiSecrets(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	loki := mappingValue(mappingValue(mappingValue(&doc, "server"), "metrics"), "loki")
	if loki == nil {
		return nil
	}
	changed := false
	for _, key := range []string{"username", "password"} {
		changed = removeConfigNode(&doc, "server", "metrics", "loki", key) || changed
	}
	for _, key := range []string{"push", "pull"} {
		changed = removeConfigNode(&doc, "server", "metrics", "loki", "token", key) || changed
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func removeMetricsTokens(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	tokens := mappingValue(mappingValue(mappingValue(mappingValue(&doc, "server"), "metrics"), "auth"), "tokens")
	if tokens == nil {
		return nil
	}
	changed := false
	for i := 0; i+1 < len(tokens.Content); {
		switch tokens.Content[i].Value {
		case "prometheus", "grafana", "loki":
			tokens.Content = append(tokens.Content[:i], tokens.Content[i+2:]...)
			changed = true
		default:
			i += 2
		}
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func removeLegacyAdminSettings(path string) error {
	document, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if mappingValue(mappingValue(&document, "server"), "admin") == nil {
		return nil
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve obsolete admin settings: %w", err)
	}
	moveConfigNode(&document, []string{"server", "admin", "email"}, []string{"contact", "admin", "email"}, true)
	server := mappingValue(&document, "server")
	removeMappingKey(server, "admin")
	return writeConfigNode(path, &document)
}

func migrateLegacyIdentity(path string, later ...[]string) error {
	var laterPaths []string
	if len(later) != 0 {
		laterPaths = later[0]
	}
	document, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	server := mappingValue(&document, "server")
	if server == nil || server.Kind != yaml.MappingNode {
		return nil
	}
	branding := mappingValue(server, "branding")
	changed := false
	for _, legacy := range []struct{ old, current string }{{"title", "title"}, {"description", "description"}} {
		old := mappingValue(server, legacy.old)
		if old == nil || configPathHasKey(laterPaths, []string{"server", "branding", legacy.current}) {
			continue
		}
		if branding == nil {
			branding = ensureMapping(server, "branding")
		}
		if mappingValue(branding, legacy.current) == nil {
			setMappingNode(branding, legacy.current, cloneConfigNode(old))
		}
		removeMappingKey(server, legacy.old)
		changed = true
	}
	if !changed {
		return nil
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve legacy identity: %w", err)
	}
	return writeConfigNode(path, &document)
}

func backupConfigSource(path string) error {
	configMigrationBackupRun.mu.Lock()
	if configMigrationBackupRun.active {
		if _, backed := configMigrationBackupRun.paths[path]; backed {
			configMigrationBackupRun.mu.Unlock()
			return nil
		}
	}
	active := configMigrationBackupRun.active
	configMigrationBackupRun.mu.Unlock()
	original, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	backupPath := path + ".bak"
	if filepath.Base(path) == "server.yml" {
		backupPath = filepath.Join(filepath.Dir(path), "server.yml.bak")
	}
	if err := writePrivateConfigBackup(backupPath, original); err != nil {
		return err
	}
	if active {
		configMigrationBackupRun.mu.Lock()
		configMigrationBackupRun.paths[path] = struct{}{}
		configMigrationBackupRun.mu.Unlock()
	}
	return nil
}

func beginConfigMigrationBackupRun() func() {
	configMigrationBackupRun.runMu.Lock()
	configMigrationBackupRun.mu.Lock()
	configMigrationBackupRun.active = true
	configMigrationBackupRun.paths = make(map[string]struct{})
	configMigrationBackupRun.mu.Unlock()
	return func() {
		configMigrationBackupRun.mu.Lock()
		configMigrationBackupRun.active = false
		configMigrationBackupRun.paths = make(map[string]struct{})
		configMigrationBackupRun.mu.Unlock()
		configMigrationBackupRun.runMu.Unlock()
	}
}

func backupLegacyDatabaseSecretSources(configPaths []string) error {
	for _, path := range configPaths {
		document, err := readConfigNode(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read legacy secret source %s: %w", filepath.Base(path), err)
		}
		found := false
		for _, keys := range legacyDatabaseSecretPaths {
			if configNodeAt(&document, keys...) != nil {
				found = true
				break
			}
		}
		if found {
			if err := backupConfigSource(path); err != nil {
				return fmt.Errorf("preserve legacy secret source %s: %w", filepath.Base(path), err)
			}
		}
	}
	return nil
}

func backupConfigSourceIfMissing(path string) error {
	backupPath := path + ".bak"
	if filepath.Base(path) == "server.yml" {
		backupPath = filepath.Join(filepath.Dir(path), "server.yml.bak")
	}
	if _, err := os.Stat(backupPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return backupConfigSource(path)
}

func writeMigratedConfigNode(path string, document *yaml.Node) error {
	if existing, err := os.ReadFile(path); err == nil {
		canonicalDocument := cloneConfigNode(document)
		migrateServerSectionsToCanonical(canonicalDocument, nil)
		orderMappingByOriginalLayout(canonicalDocument.Content[0], existing)
		encoded, marshalErr := yaml.Marshal(canonicalDocument)
		if marshalErr != nil {
			return marshalErr
		}
		encoded = withServerConfigHeader(path, encoded)
		if bytes.Equal(existing, encoded) {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve migrated configuration: %w", err)
	}
	return writeConfigNode(path, document)
}

var legacyDatabaseSecretPaths = map[string][]string{
	"installation_secret":                {"server", "security", "installation_secret"},
	"installation_secret_previous":       {"server", "security", "installation_secret_previous"},
	"installation_secret_previous_until": {"server", "security", "installation_secret_previous_expires"},
	"encryption_key_previous":            {"server", "security", "encryption_key_previous"},
	"encryption_key_previous_until":      {"server", "security", "encryption_key_previous_expires"},
}

// LegacyDatabaseSecrets reads the old file-based copies of database-owned
// secrets in normal config-file precedence order without logging their values.
func LegacyDatabaseSecrets() (map[string]string, error) {
	configPath := getConfigPath()
	configPaths, err := databaseConfigPaths(configPath)
	if err != nil {
		return nil, err
	}
	secrets := make(map[string]string)
	for _, path := range configPaths {
		document, err := readConfigNode(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read legacy secret source %s: %w", filepath.Base(path), err)
		}
		for name, keys := range legacyDatabaseSecretPaths {
			if value := configNodeAt(&document, keys...); value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" && value.Value != "" {
				secrets[name] = value.Value
			}
		}
	}
	return secrets, nil
}

// RemoveLegacyDatabaseSecrets removes old file copies only after their database
// rows have been imported successfully.
func RemoveLegacyDatabaseSecrets() error {
	configPaths, err := databaseConfigPaths(getConfigPath())
	if err != nil {
		return err
	}
	for _, path := range configPaths {
		document, err := readConfigNode(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read legacy secret source %s: %w", filepath.Base(path), err)
		}
		changed := false
		for _, keys := range legacyDatabaseSecretPaths {
			changed = removeConfigNode(&document, keys...) || changed
		}
		if !changed {
			continue
		}
		if err := backupConfigSourceIfMissing(path); err != nil {
			return fmt.Errorf("preserve legacy secret source %s: %w", filepath.Base(path), err)
		}
		if err := writeConfigNode(path, &document); err != nil {
			return fmt.Errorf("remove legacy secrets from %s: %w", filepath.Base(path), err)
		}
	}
	return nil
}

func configNodeAt(document *yaml.Node, keys ...string) *yaml.Node {
	node := document
	for _, key := range keys {
		node = mappingValue(node, key)
		if node == nil {
			return nil
		}
	}
	return node
}

func ensureConfigNodeAt(document *yaml.Node, keys ...string) *yaml.Node {
	if len(keys) == 0 {
		return nil
	}
	node := document
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	for _, key := range keys[:len(keys)-1] {
		node = ensureAreaMapping(node, key)
	}
	return node
}

func moveConfigNode(document *yaml.Node, source, destination []string, replaceEmpty bool) bool {
	if len(source) == 0 || len(destination) == 0 {
		return false
	}
	sourceParent := configNodeAt(document, source[:len(source)-1]...)
	old := mappingValue(sourceParent, source[len(source)-1])
	if old == nil {
		return false
	}
	var oldKey *yaml.Node
	for index := 0; sourceParent != nil && index+1 < len(sourceParent.Content); index += 2 {
		if sourceParent.Content[index].Value == source[len(source)-1] {
			oldKey = sourceParent.Content[index]
			break
		}
	}
	destinationParent := ensureConfigNodeAt(document, destination...)
	newValue := mappingValue(destinationParent, destination[len(destination)-1])
	if newValue == nil {
		key := cloneConfigNode(oldKey)
		key.Value = destination[len(destination)-1]
		key.Tag = "!!str"
		destinationParent.Content = append(destinationParent.Content, key, cloneConfigNode(old))
	} else if replaceEmpty && newValue.Kind == yaml.ScalarNode && strings.TrimSpace(newValue.Value) == "" {
		setMappingNode(destinationParent, destination[len(destination)-1], cloneConfigNode(old))
	}
	removeMappingKey(sourceParent, source[len(source)-1])
	return true
}

func moveConfigMapWithPrecedence(document *yaml.Node, source, destination []string, keyMap map[string]string, laterPaths []string) bool {
	if document == nil || len(source) == 0 || len(destination) == 0 {
		return false
	}
	node := configNodeAt(document, source...)
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	sourceSectionKey := mappingKeyNode(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
	destinationParent := document
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		destinationParent = document.Content[0]
	}
	if len(destination) > 1 {
		destinationParent = ensureConfigNodeAt(document, destination[:len(destination)-1]...)
	}
	if destinationParent == nil || destinationParent.Kind != yaml.MappingNode {
		return false
	}
	if mappingValue(destinationParent, destination[len(destination)-1]) == nil {
		key := cloneConfigNode(sourceSectionKey)
		if key == nil {
			key = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str"}
		}
		key.Value = destination[len(destination)-1]
		key.Tag = "!!str"
		destinationParent.Content = append(destinationParent.Content, key, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"})
	}
	changed := false
	for index := 0; index+1 < len(node.Content); {
		oldKey := node.Content[index].Value
		newKey := oldKey
		if mapped, exists := keyMap[oldKey]; exists {
			newKey = mapped
		}
		destinationPath := append(append([]string(nil), destination...), newKey)
		if configPathHasKey(laterPaths, destinationPath) {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			changed = true
			continue
		}
		if canonical := configNodeAt(document, destination...); canonical != nil {
			if existing := mappingValue(canonical, newKey); existing != nil {
				incoming := node.Content[index+1]
				if existing.Kind == yaml.MappingNode && incoming.Kind == yaml.MappingNode {
					mergeConfigMappingsMissing(existing, incoming)
				}
				node.Content = append(node.Content[:index], node.Content[index+2:]...)
				changed = true
				continue
			}
		}
		if moveConfigNode(document, append(append([]string(nil), source...), oldKey), destinationPath, false) {
			changed = true
			node = configNodeAt(document, source...)
			if node == nil || node.Kind != yaml.MappingNode {
				break
			}
			continue
		}
		index += 2
	}
	if node := configNodeAt(document, source...); node != nil && node.Kind == yaml.MappingNode && len(node.Content) == 0 {
		removeMappingKey(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
	}
	return changed
}

func setLegacyPageContent(document *yaml.Node, source, destination []string, format string, escape bool) bool {
	old := configNodeAt(document, source...)
	if old == nil {
		return false
	}
	parent := ensureConfigNodeAt(document, destination...)
	key := destination[len(destination)-1]
	if mappingValue(parent, key) == nil {
		body := cloneConfigNode(old)
		if escape && body.Kind == yaml.ScalarNode {
			body.Value = "<p>" + html.EscapeString(body.Value) + "</p>"
		}
		entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "format"}, {Kind: yaml.ScalarNode, Tag: "!!str", Value: format},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "body"}, body,
		}}
		setMappingNode(parent, key, entry)
	}
	removeMappingKey(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
	return true
}

func moveLegacySEODefault(path string, document *yaml.Node, laterPaths []string, source, destination []string) (bool, error) {
	old := configNodeAt(document, source...)
	if old == nil && len(source) == 3 && source[0] == "server" && source[1] == "seo" {
		canonicalSource := []string{"seo", source[2]}
		if value := configNodeAt(document, canonicalSource...); value != nil {
			old = value
			source = canonicalSource
		}
	}
	if old == nil {
		return false, nil
	}
	effectivePath := ""
	var effectiveDocument yaml.Node
	var effectiveValue *yaml.Node
	for _, candidate := range laterPaths {
		candidateDocument, err := readRawConfigNode(candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read later SEO config: %w", err)
		}
		if value := configNodeAt(&candidateDocument, destination...); value != nil {
			effectivePath = candidate
			effectiveDocument = candidateDocument
			effectiveValue = value
		}
	}
	if effectiveValue != nil && (effectiveValue.Kind != yaml.ScalarNode || strings.TrimSpace(effectiveValue.Value) != "") {
		removeMappingKey(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
		return true, nil
	}
	if effectiveValue != nil {
		setMappingNode(ensureConfigNodeAt(&effectiveDocument, destination...), destination[len(destination)-1], cloneConfigNode(old))
		if err := backupConfigSource(effectivePath); err != nil {
			return false, fmt.Errorf("preserve empty SEO target: %w", err)
		}
		if err := writeConfigNode(effectivePath, &effectiveDocument); err != nil {
			return false, fmt.Errorf("write migrated SEO target: %w", err)
		}
		removeMappingKey(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
		return true, nil
	}
	current := configNodeAt(document, destination...)
	if current != nil && (current.Kind != yaml.ScalarNode || strings.TrimSpace(current.Value) != "") {
		removeMappingKey(configNodeAt(document, source[:len(source)-1]...), source[len(source)-1])
		return true, nil
	}
	if current != nil {
		return moveConfigNode(document, source, destination, true), nil
	}
	return moveConfigNode(document, source, destination, true), nil
}

func removeConfigNode(document *yaml.Node, keys ...string) bool {
	if len(keys) == 0 {
		return false
	}
	parent := configNodeAt(document, keys[:len(keys)-1]...)
	if mappingValue(parent, keys[len(keys)-1]) == nil {
		return false
	}
	removeMappingKey(parent, keys[len(keys)-1])
	return true
}

func migrateLegacySettings(path string, later ...[]string) error {
	var laterPaths []string
	if len(later) != 0 {
		laterPaths = later[0]
	}
	document, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	changed := false
	move := func(source, destination []string) {
		if configPathHasKey(laterPaths, destination) {
			changed = removeConfigNode(&document, source...) || changed
			return
		}
		changed = moveConfigNode(&document, source, destination, false) || changed
	}
	moveMap := func(source, destination []string, keyMap map[string]string) {
		changed = moveConfigMapWithPrecedence(&document, source, destination, keyMap, laterPaths) || changed
	}
	moveContent := func(source, destination []string, format string, escape bool) {
		if configPathHasKey(laterPaths, destination) {
			changed = removeConfigNode(&document, source...) || changed
			return
		}
		changed = setLegacyPageContent(&document, source, destination, format, escape) || changed
	}
	remove := func(keys ...string) {
		changed = removeConfigNode(&document, keys...) || changed
	}
	server := configNodeAt(&document, "server")
	if server != nil && server.Kind == yaml.MappingNode {
		moveMap([]string{"server", "logging"}, []string{"log"}, nil)
		move([]string{"log", "access_format"}, []string{"log", "access", "type"})
		if legacyWeb := configNodeAt(&document, "server", "web"); legacyWeb != nil && legacyWeb.Kind == yaml.MappingNode {
			move([]string{"server", "web", "cookie_consent", "message"}, []string{"server", "privacy", "consent", "message"})
			move([]string{"server", "web", "cookie_consent", "policy_url"}, []string{"privacy", "consent", "policy_url"})
			remove([]string{"server", "web", "cookie_consent", "enabled"}...)
			if cookieConsent := configNodeAt(&document, "server", "web", "cookie_consent"); cookieConsent != nil && cookieConsent.Kind == yaml.MappingNode && len(cookieConsent.Content) == 0 {
				remove([]string{"server", "web", "cookie_consent"}...)
			}
			moveMap([]string{"server", "web"}, []string{"web"}, nil)
			if remaining := configNodeAt(&document, "server", "web"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
				remove([]string{"server", "web"}...)
			}
		}
		move([]string{"server", "security_headers", "hsts"}, []string{"web", "hsts", "enabled"})
		move([]string{"server", "security_headers", "hsts_max_age"}, []string{"web", "hsts", "max_age_seconds"})
		if headers := configNodeAt(&document, "server", "security_headers"); headers != nil && headers.Kind == yaml.MappingNode {
			for index := 0; index+1 < len(headers.Content); {
				key := headers.Content[index].Value
				if key != "hsts" && key != "hsts_max_age" {
					remove([]string{"server", "security_headers", key}...)
					continue
				}
				index += 2
			}
		}
		if remaining := configNodeAt(&document, "server", "security_headers"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "security_headers"}...)
		}
		moveMap([]string{"server", "security", "hsts"}, []string{"web", "hsts"}, nil)
		if remaining := configNodeAt(&document, "server", "security", "hsts"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "security", "hsts"}...)
		}
		moveMap([]string{"server", "security", "nel"}, []string{"web", "headers"}, map[string]string{
			"enabled": "nel_enabled", "max_age_seconds": "nel_max_age_seconds",
			"include_subdomains": "nel_include_subdomains", "sample_rate": "nel_sample_rate",
		})
		if remaining := configNodeAt(&document, "server", "security", "nel"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "security", "nel"}...)
		}
		moveMap([]string{"server", "security", "headers", "clear_site_data"}, []string{"web", "headers", "clear_site_data"}, nil)
		if headers := configNodeAt(&document, "server", "security", "headers"); headers != nil && headers.Kind == yaml.MappingNode {
			for index := 0; index+1 < len(headers.Content); {
				key := headers.Content[index].Value
				if key != "clear_site_data" {
					remove([]string{"server", "security", "headers", key}...)
					continue
				}
				index += 2
			}
		}
		if remaining := configNodeAt(&document, "server", "security", "headers"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "security", "headers"}...)
		}
		moveMap([]string{"server", "security", "csrf"}, []string{"web", "csrf"}, nil)
		if remaining := configNodeAt(&document, "server", "security", "csrf"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "security", "csrf"}...)
		}
		remove([]string{"server", "maintenance_mode"}...)
		remove([]string{"server", "scheduler", "enabled"}...)
		remove([]string{"server", "secret_key"}...)
		remove([]string{"server", "i18n", "auto_detect"}...)
		remove([]string{"server", "i18n", "rtl_languages"}...)
		remove([]string{"server", "i18n", "show_selector"}...)
		remove([]string{"server", "i18n", "translations_dir"}...)
		remove([]string{"server", "geoip", "dir"}...)
		remove([]string{"server", "geoip", "databases"}...)
		remove([]string{"server", "geoip", "country_mode"}...)
		remove([]string{"server", "geoip", "enabled"}...)
		remove([]string{"server", "database", "sqlite"}...)
		remove([]string{"server", "metrics", "endpoint"}...)
		remove([]string{"server", "notifications", "email_enabled"}...)
		remove([]string{"server", "notifications", "webhook_enabled"}...)
		remove([]string{"server", "database", "cache", "enabled"}...)
		remove([]string{"server", "database", "cache", "offline_mode"}...)
		remove([]string{"server", "database", "sqlite"}...)
		remove([]string{"server", "logs", "include_debug"}...)
		remove([]string{"server", "rate_limit", "enabled"}...)
		remove([]string{"server", "rate_limit", "requests"}...)
		remove([]string{"server", "rate_limit", "window"}...)
		remove([]string{"server", "rate_limit", "auth"}...)
		remove([]string{"server", "limits", "enabled"}...)
		remove([]string{"server", "limits", "requests"}...)
		remove([]string{"server", "limits", "window"}...)
		remove([]string{"server", "limits", "auth"}...)
		remove([]string{"server", "privacy", "content"}...)
		remove([]string{"server", "security", "webhook_secret"}...)
	}
	changed = sanitizeSchedulerTasks(&document) || changed
	moveMap([]string{"database"}, []string{"server", "database"}, map[string]string{"type": "driver"})
	if database := configNodeAt(&document, "server", "database"); database != nil {
		if primary := mappingValue(database, "primary"); primary != nil && primary.Kind == yaml.MappingNode {
			for index := 0; index+1 < len(primary.Content); {
				key, value := primary.Content[index], primary.Content[index+1]
				if configPathHasKey(laterPaths, []string{"server", "database", key.Value}) {
					index += 2
					continue
				}
				if mappingValue(database, key.Value) == nil {
					setMappingNode(database, key.Value, cloneConfigNode(value))
				}
				primary.Content = append(primary.Content[:index], primary.Content[index+2:]...)
				changed = true
			}
			if len(primary.Content) == 0 {
				removeMappingKey(database, "primary")
			}
		}
	}
	for _, item := range []struct{ old, current string }{{"default_title", "title"}, {"default_description", "description"}} {
		migrated, err := moveLegacySEODefault(path, &document, laterPaths, []string{"server", "seo", item.old}, []string{"branding", item.current})
		if err != nil {
			return err
		}
		changed = migrated || changed
	}
	move([]string{"server", "seo", "opengraph", "image"}, []string{"server", "seo", "og_image"})
	remove([]string{"server", "seo", "opengraph", "description"}...)
	move([]string{"server", "seo", "twitter", "site"}, []string{"server", "seo", "twitter_handle"})
	remove([]string{"server", "seo", "enabled"}...)
	remove([]string{"server", "seo", "sitemap", "enabled"}...)
	remove([]string{"server", "seo", "feed", "enabled"}...)
	move([]string{"server", "branding", "logo_url"}, []string{"server", "branding", "logo"})
	move([]string{"server", "branding", "favicon_url"}, []string{"server", "branding", "favicon"})
	move([]string{"server", "branding", "primary_color"}, []string{"web", "ui", "accent"})
	moveContent([]string{"server", "branding", "footer_text"}, []string{"server", "branding", "content", "footer"}, "html", true)
	remove([]string{"server", "branding", "theme_color"}...)
	remove([]string{"server", "branding", "source_code_url"}...)
	move([]string{"web", "favicon_url"}, []string{"server", "branding", "favicon"})
	move([]string{"web", "ui", "favicon"}, []string{"server", "branding", "favicon"})
	move([]string{"web", "ui", "logo"}, []string{"server", "branding", "logo"})
	moveContent([]string{"web", "footer", "custom_html"}, []string{"server", "branding", "content", "footer"}, "html", false)
	moveContent([]string{"server", "pages", "about", "content"}, []string{"server", "branding", "content", "about"}, "md", false)
	moveContent([]string{"server", "pages", "privacy", "content"}, []string{"server", "branding", "content", "privacy"}, "md", false)
	moveContent([]string{"server", "pages", "terms", "content"}, []string{"server", "branding", "content", "terms"}, "md", false)
	remove([]string{"server", "privacy", "content"}...)
	remove([]string{"server", "mcp"}...)
	remove([]string{"web", "llms", "enabled"}...)
	remove([]string{"web", "permissions_policy"}...)
	remove([]string{"web", "honor_dnt"}...)
	remove([]string{"web", "robots", "ai_bots"}...)
	if legacyPort := configNodeAt(&document, "server", "https_port"); legacyPort != nil {
		if err := migrateLegacyHTTPSPort(path, &document, laterPaths, legacyPort); err != nil {
			return err
		}
		remove([]string{"server", "https_port"}...)
	}
	letsencrypt := configNodeAt(&document, "server", "ssl", "letsencrypt")
	if letsencrypt != nil {
		changed = migrateFlatDNSCredentials(letsencrypt, laterPaths) || changed
		remove([]string{"server", "ssl", "letsencrypt", "validated_at"}...)
		remove([]string{"server", "ssl", "letsencrypt", "domain"}...)
		remove([]string{"server", "ssl", "letsencrypt", "domains"}...)
	}
	if dns01 := configNodeAt(&document, "server", "ssl", "dns01"); dns01 != nil && dns01.Kind == yaml.MappingNode {
		moveMap([]string{"server", "ssl", "dns01", "credentials"}, []string{"server", "ssl", "letsencrypt", "dns_credentials"}, nil)
		if remaining := configNodeAt(&document, "server", "ssl", "dns01"); remaining != nil && remaining.Kind == yaml.MappingNode && len(remaining.Content) == 0 {
			remove([]string{"server", "ssl", "dns01"}...)
		}
	}
	changed = migrateDNSProviderAliases(&document, laterPaths) || changed
	changed = migrateServerSectionsToCanonical(&document, laterPaths) || changed
	if !changed {
		return nil
	}
	return writeMigratedConfigNode(path, &document)
}

func sanitizeSchedulerTasks(document *yaml.Node) bool {
	scheduler := configNodeAt(document, "scheduler")
	legacyNested := false
	if scheduler == nil {
		scheduler = configNodeAt(document, "server", "scheduler")
		legacyNested = true
	}
	if scheduler == nil || scheduler.Kind != yaml.MappingNode {
		return false
	}
	tasks := scheduler
	changed := false
	if nested := mappingValue(scheduler, "tasks"); nested != nil && nested.Kind == yaml.MappingNode {
		defaults := getDefaultConfig().Server.Schedule.Tasks
		for index := 0; index+1 < len(nested.Content); index += 2 {
			name, task := nested.Content[index].Value, nested.Content[index+1]
			if _, known := defaults[name]; !known || task.Kind != yaml.MappingNode {
				continue
			}
			mergeConfigMappingsMissing(ensureMapping(scheduler, name), task)
		}
		removeMappingKey(scheduler, "tasks")
		changed = true
	}
	defaults := getDefaultConfig().Server.Schedule.Tasks
	allowed := map[string]bool{"enabled": true, "schedule": true, "retry_on_fail": true, "retry_delay": true, "timeout": true}
	for index := 0; index+1 < len(tasks.Content); {
		id, task := tasks.Content[index].Value, tasks.Content[index+1]
		if !legacyNested && (id == "timezone" || id == "catch_up_window") {
			index += 2
			continue
		}
		if _, known := defaults[id]; !known || task.Kind != yaml.MappingNode {
			log.Printf("Warning: unknown or malformed scheduler task %q; preserving it in the migration backup", id)
			tasks.Content = append(tasks.Content[:index], tasks.Content[index+2:]...)
			changed = true
			continue
		}
		for fieldIndex := 0; fieldIndex+1 < len(task.Content); {
			field := task.Content[fieldIndex].Value
			if allowed[field] {
				fieldIndex += 2
				continue
			}
			log.Printf("Warning: unknown scheduler task setting %s.%s; preserving it in the migration backup", id, field)
			task.Content = append(task.Content[:fieldIndex], task.Content[fieldIndex+2:]...)
			changed = true
		}
		if len(task.Content) == 0 {
			tasks.Content = append(tasks.Content[:index], tasks.Content[index+2:]...)
			changed = true
			continue
		}
		index += 2
	}
	if len(tasks.Content) == 0 {
		if legacyNested {
			removeConfigNode(document, "server", "scheduler", "tasks")
			removeConfigNode(document, "scheduler", "tasks")
		}
	}
	return changed
}

func migrateServerSectionsToCanonical(document *yaml.Node, laterPaths []string) bool {
	server := mappingValue(document, "server")
	if server == nil || server.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	moveMap := func(source, destination []string) {
		changed = moveConfigMapWithPrecedence(document, source, destination, nil, laterPaths) || changed
	}
	moveMap([]string{"server", "database"}, []string{"db"})
	moveMap([]string{"server", "cache"}, []string{"cache"})
	moveMap([]string{"server", "logs"}, []string{"log"})
	moveMap([]string{"server", "logging"}, []string{"log"})
	moveMap([]string{"server", "metrics"}, []string{"metrics"})
	moveMap([]string{"server", "ssl"}, []string{"ssl"})
	changed = moveConfigMapWithPrecedence(document, []string{"server", "security", "csrf"}, []string{"web", "csrf"}, nil, laterPaths) || changed
	moveMap([]string{"server", "rate_limit"}, []string{"limit"})
	moveMap([]string{"server", "limits"}, []string{"limit"})
	for _, section := range []string{"compression", "security", "tor", "i2p", "scheduler", "healthz", "maintenance", "tracking", "backup", "update", "compliance", "privacy", "geoip", "branding", "seo", "debug"} {
		moveMap([]string{"server", section}, []string{section})
	}
	moveMap([]string{"server", "notifications"}, []string{"notify"})
	moveMap([]string{"server", "tokens"}, []string{"token"})
	moveMap([]string{"server", "trusted_proxies"}, []string{"proxy"})
	moveMap([]string{"server", "pages"}, []string{"page"})
	moveMap([]string{"server", "i18n"}, []string{"i18n"})
	changed = migrateMetricsAliases(document) || changed
	changed = externalizeNotifyKeys(mappingValue(document, "notify")) || changed
	changed = externalizeWebHeaderKeys(mappingValue(document, "web")) || changed
	if legacyEmail := mappingValue(server, "email"); legacyEmail != nil && legacyEmail.Kind == yaml.MappingNode {
		migrateLegacyEmail(document, legacyEmail)
		removeMappingKey(server, "email")
		changed = true
	}
	if legacyCORS := configNodeAt(document, "server", "cors"); legacyCORS != nil && legacyCORS.Kind == yaml.MappingNode {
		if allowed := mappingValue(legacyCORS, "allowed_origins"); allowed != nil {
			var origins []string
			if allowed.Decode(&origins) == nil {
				value := strings.Join(origins, ",")
				if len(origins) == 0 {
					value = "*"
				}
				setMappingNode(mappingValue(document.Content[0], "server"), "cors", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
			}
		}
	}
	changed = moveConfigNode(document, []string{"server", "cors"}, []string{"web", "cors"}, false) || changed
	if configNodeAt(document, "server", "title") != nil {
		changed = moveConfigNode(document, []string{"server", "title"}, []string{"branding", "title"}, false) || changed
	}
	if configNodeAt(document, "server", "description") != nil {
		changed = moveConfigNode(document, []string{"server", "description"}, []string{"branding", "description"}, false) || changed
	}
	if configNodeAt(document, "server", "lang") != nil {
		changed = moveConfigNode(document, []string{"server", "lang"}, []string{"i18n", "default_language"}, false) || changed
	}
	if pid := configNodeAt(document, "server", "pidfile"); pid != nil {
		if configNodeAt(document, "server", "pid") == nil {
			setMappingNode(server, "pid", cloneConfigNode(pid))
		}
		removeMappingKey(server, "pidfile")
		changed = true
	}
	if logNode := mappingValue(document, "log"); logNode != nil {
		translateLogKeys(logNode, true)
	}
	if csrf := configNodeAt(document, "server", "csrf"); csrf != nil {
		web := ensureMapping(document.Content[0], "web")
		mergeConfigMappings(ensureMapping(web, "csrf"), cloneConfigNode(csrf))
		removeMappingKey(server, "csrf")
		changed = true
	}
	if server = mappingValue(document, "server"); server != nil && server.Kind == yaml.MappingNode {
		identity := map[string]bool{"api_version": true, "fqdn": true, "port": true, "address": true, "mode": true, "baseurl": true, "daemonize": true, "pid": true, "token": true}
		sectionNames := map[string]string{"database": "db", "logs": "log", "rate_limit": "limit", "limits": "limit", "notifications": "notify", "users": "user", "orgs": "org", "pages": "page", "tokens": "token", "trusted_proxies": "proxy"}
		for index := 0; index+1 < len(server.Content); {
			key, value := server.Content[index].Value, server.Content[index+1]
			if identity[key] {
				index += 2
				continue
			}
			if key == "contact" || key == "admin" {
				index += 2
				continue
			}
			section := key
			if renamed, ok := sectionNames[section]; ok {
				section = renamed
			}
			if value.Kind == yaml.MappingNode {
				mergeConfigMappingsMissing(ensureMapping(document.Content[0], section), value)
			} else if mappingValue(document.Content[0], section) == nil {
				setMappingNode(document.Content[0], section, cloneConfigNode(value))
			}
			server.Content = append(server.Content[:index], server.Content[index+2:]...)
			changed = true
		}
	}
	if len(server.Content) == 0 {
		removeMappingKey(document.Content[0], "server")
	}
	changed = normalizeConfigKeyDepth(document.Content[0], nil) || changed
	return changed
}

func migrateMetricsAliases(document *yaml.Node) bool {
	changed := false
	if logNode := mappingValue(document, "log"); logNode != nil && logNode.Kind == yaml.MappingNode {
		if legacyLoki := mappingValue(logNode, "loki"); legacyLoki != nil && legacyLoki.Kind == yaml.MappingNode {
			mergeConfigMappingsMissing(ensureMapping(ensureMapping(document.Content[0], "metrics"), "loki"), legacyLoki)
			removeMappingKey(logNode, "loki")
			changed = true
		}
	}
	metrics := mappingValue(document, "metrics")
	if metrics == nil || metrics.Kind != yaml.MappingNode {
		return changed
	}
	loki := mappingValue(metrics, "loki")
	if loki != nil && loki.Kind == yaml.MappingNode {
		for _, alias := range []struct{ old, current string }{{"push_url", "url"}, {"tenant_id", "tenant"}} {
			old := mappingValue(loki, alias.old)
			if old != nil {
				if mappingValue(loki, alias.current) == nil {
					setMappingNode(loki, alias.current, cloneConfigNode(old))
				}
				removeMappingKey(loki, alias.old)
				changed = true
			}
		}
		if old := mappingValue(loki, "auth_bearer_token"); old != nil {
			token := ensureMapping(loki, "token")
			if mappingValue(token, "push") == nil {
				setMappingNode(token, "push", cloneConfigNode(old))
			}
			removeMappingKey(loki, "auth_bearer_token")
			changed = true
		}
		if old := mappingValue(loki, "token"); old != nil && old.Kind == yaml.ScalarNode {
			setMappingNode(loki, "token", &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "push"}, cloneConfigNode(old)}})
			changed = true
		}
	}
	auth := mappingValue(metrics, "auth")
	tokens := mappingValue(auth, "tokens")
	if tokens != nil && tokens.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(tokens.Content); index += 2 {
			service, value := tokens.Content[index].Value, tokens.Content[index+1]
			var target *yaml.Node
			key := "token"
			if service == "loki" {
				target = ensureMapping(metrics, "loki")
				target = ensureMapping(target, "token")
				key = "pull"
			} else {
				target = ensureMapping(metrics, service)
			}
			if mappingValue(target, key) == nil {
				setMappingNode(target, key, cloneConfigNode(value))
			}
		}
		removeMappingKey(auth, "tokens")
		changed = true
		if len(auth.Content) == 0 {
			removeMappingKey(metrics, "auth")
		}
	}
	return changed
}

func externalizeNotifyKeys(notify *yaml.Node) bool {
	email := mappingValue(notify, "email")
	if email == nil || email.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	for _, item := range []struct{ group, key, canonical string }{
		{"smtp", "host", "smtp_host"}, {"smtp", "port", "smtp_port"}, {"smtp", "username", "smtp_username"}, {"smtp", "password", "smtp_password"}, {"smtp", "tls", "smtp_tls"},
		{"from", "name", "from_name"}, {"from", "email", "from_email"},
	} {
		group := mappingValue(email, item.group)
		if value := mappingValue(group, item.key); value != nil {
			if mappingValue(email, item.canonical) == nil {
				setMappingNode(email, item.canonical, cloneConfigNode(value))
			}
			removeMappingKey(group, item.key)
			changed = true
		}
		if group != nil && len(group.Content) == 0 {
			removeMappingKey(email, item.group)
			changed = true
		}
	}
	return changed
}

func migrateLegacyEmail(document, email *yaml.Node) {
	notify := ensureMapping(document.Content[0], "notify")
	notifyEmail := ensureMapping(notify, "email")
	for _, item := range []struct{ source, target string }{{"host", "smtp_host"}, {"port", "smtp_port"}, {"username", "smtp_username"}, {"password", "smtp_password"}, {"tls", "smtp_tls"}, {"from_name", "from_name"}, {"from_email", "from_email"}} {
		if value := mappingValue(email, item.source); value != nil {
			if mappingValue(notifyEmail, item.target) == nil {
				setMappingNode(notifyEmail, item.target, cloneConfigNode(value))
			}
		}
	}
	if smtp := mappingValue(email, "smtp"); smtp != nil && smtp.Kind == yaml.MappingNode {
		for _, item := range []struct{ source, target string }{{"host", "smtp_host"}, {"port", "smtp_port"}, {"username", "smtp_username"}, {"password", "smtp_password"}, {"tls", "smtp_tls"}} {
			if value := mappingValue(smtp, item.source); value != nil && mappingValue(notifyEmail, item.target) == nil {
				setMappingNode(notifyEmail, item.target, cloneConfigNode(value))
			}
		}
	}
}

func normalizeConfigKeyDepth(node *yaml.Node, path []string) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	if len(path) >= 4 && !isConfigLanguageMap(path) {
		flattened := make([]*yaml.Node, 0, len(node.Content))
		for index := 0; index+1 < len(node.Content); index += 2 {
			key, value := node.Content[index].Value, node.Content[index+1]
			if value.Kind == yaml.MappingNode {
				for childIndex := 0; childIndex+1 < len(value.Content); childIndex += 2 {
					joined := key + "_" + value.Content[childIndex].Value
					flattened = append(flattened, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: joined}, cloneConfigNode(value.Content[childIndex+1]))
				}
				changed = true
			} else {
				flattened = append(flattened, cloneConfigNode(node.Content[index]), cloneConfigNode(value))
			}
		}
		node.Content = flattened
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		childPath := append(append([]string(nil), path...), node.Content[index].Value)
		changed = normalizeConfigKeyDepth(node.Content[index+1], childPath) || changed
	}
	return changed
}

func isConfigLanguageMap(path []string) bool {
	if len(path) == 4 && path[0] == "branding" && path[1] == "content" && path[3] == "body" {
		return true
	}
	return len(path) == 2 && path[0] == "branding" && (path[1] == "tagline" || path[1] == "description")
}

func migrateFlatDNSCredentials(letsencrypt *yaml.Node, laterPaths []string) bool {
	if letsencrypt == nil || letsencrypt.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	credentials := mappingValue(letsencrypt, "dns_credentials")
	for index := 0; index+1 < len(letsencrypt.Content); {
		key, value := letsencrypt.Content[index], letsencrypt.Content[index+1]
		const prefix = "dns_credentials_"
		if !strings.HasPrefix(key.Value, prefix) || len(key.Value) == len(prefix) {
			index += 2
			continue
		}
		name := strings.TrimPrefix(key.Value, prefix)
		if credentials == nil {
			credentials = ensureMapping(letsencrypt, "dns_credentials")
		}
		canonicalExists := configPathHasKey(laterPaths, []string{"ssl", "letsencrypt", "dns_credentials", name})
		if !canonicalExists && mappingValue(credentials, name) == nil {
			newKey := cloneConfigNode(key)
			newKey.Value = name
			credentials.Content = append(credentials.Content, newKey, cloneConfigNode(value))
		} else {
			log.Printf("Warning: canonical SSL DNS credential %s overrides legacy flat key %s", name, key.Value)
		}
		letsencrypt.Content = append(letsencrypt.Content[:index], letsencrypt.Content[index+2:]...)
		changed = true
	}
	return changed
}

func migrateDNSProviderAliases(document *yaml.Node, laterPaths []string) bool {
	letsencryptSource := configNodeAt(document, "ssl", "letsencrypt")
	if letsencryptSource == nil {
		letsencryptSource = configNodeAt(document, "server", "ssl", "letsencrypt")
	}
	dns01Source := configNodeAt(document, "server", "ssl", "dns01")
	if dns01Source == nil {
		dns01Source = configNodeAt(document, "ssl", "dns01")
	}
	letsencryptProvider := mappingValue(letsencryptSource, "provider")
	dns01Provider := mappingValue(dns01Source, "provider")
	canonicalPath := []string{"ssl", "letsencrypt", "dns_provider"}
	legacyCanonicalPath := []string{"server", "ssl", "letsencrypt", "dns_provider"}
	if configPathHasKey(laterPaths, canonicalPath) || configPathHasKey(laterPaths, legacyCanonicalPath) {
		changed := false
		if letsencryptProvider != nil {
			removeMappingKey(letsencryptSource, "provider")
			changed = true
		}
		if dns01Provider != nil {
			removeMappingKey(dns01Source, "provider")
			changed = true
		}
		return changed
	}
	canonical := configNodeAt(document, canonicalPath...)
	if canonical == nil {
		canonical = configNodeAt(document, legacyCanonicalPath...)
	}
	if canonical == nil {
		for _, candidate := range laterPaths {
			laterDocument, err := readRawConfigNode(candidate)
			if err != nil {
				continue
			}
			if value := configNodeAt(&laterDocument, canonicalPath...); value != nil {
				canonical = value
				break
			}
			first := configNodeAt(&laterDocument, "server", "ssl", "letsencrypt", "provider")
			second := configNodeAt(&laterDocument, "server", "ssl", "dns01", "provider")
			if first != nil || second != nil {
				return false
			}
		}
	}
	if canonical != nil {
		if configNodeAt(document, canonicalPath...) == nil {
			canonicalTarget := ensureMapping(ensureMapping(document.Content[0], "ssl"), "letsencrypt")
			setMappingNode(canonicalTarget, "dns_provider", cloneConfigNode(canonical))
		}
		changed := false
		if letsencryptProvider != nil {
			removeMappingKey(letsencryptSource, "provider")
			changed = true
		}
		if dns01Provider != nil {
			removeMappingKey(dns01Source, "provider")
			changed = true
		}
		return changed
	}
	if letsencryptProvider != nil && dns01Provider != nil && letsencryptProvider.Value != dns01Provider.Value {
		log.Printf("ERROR configuration migration conflict: ssl.letsencrypt.provider and ssl.dns01.provider differ; preserving both legacy values")
		markConfigMigrationDegraded("config_conflict")
		return false
	}
	provider := letsencryptProvider
	if provider == nil {
		provider = dns01Provider
	}
	if provider == nil {
		return false
	}
	canonicalTarget := ensureMapping(ensureMapping(document.Content[0], "ssl"), "letsencrypt")
	setMappingNode(canonicalTarget, "dns_provider", cloneConfigNode(provider))
	if letsencryptProvider != nil {
		removeMappingKey(letsencryptSource, "provider")
	}
	if dns01Provider != nil {
		removeMappingKey(dns01Source, "provider")
	}
	return true
}

func migrateLegacyHTTPSPort(path string, document *yaml.Node, laterPaths []string, legacyPort *yaml.Node) error {
	httpsPort, httpsErr := strconv.Atoi(strings.TrimSpace(legacyPort.Value))
	if httpsErr != nil || httpsPort <= 0 {
		return nil
	}
	portNode := configNodeAt(document, "server", "port")
	portPath := path
	for _, candidate := range laterPaths {
		candidateDocument, err := readRawConfigNode(candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read later config while migrating legacy HTTPS port: %w", err)
		}
		if candidatePort := configNodeAt(&candidateDocument, "server", "port"); candidatePort != nil {
			portNode = cloneConfigNode(candidatePort)
			portPath = candidate
			break
		}
	}
	if portNode == nil || portNode.Kind != yaml.ScalarNode {
		return nil
	}
	portValue := strings.TrimSpace(portNode.Value)
	if strings.Contains(portValue, ",") {
		return nil
	}
	port, err := strconv.Atoi(portValue)
	if err != nil || port <= 0 {
		return nil
	}
	setPort := func(target *yaml.Node) {
		setMappingNode(configNodeAt(target, "server"), "port", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("%d,%d", port, httpsPort), Style: yaml.DoubleQuotedStyle})
	}
	if portPath == path {
		setPort(document)
		return nil
	}
	laterDocument, err := readRawConfigNode(portPath)
	if err != nil {
		return fmt.Errorf("read canonical port source: %w", err)
	}
	setPort(&laterDocument)
	if err := backupConfigSource(portPath); err != nil {
		return fmt.Errorf("preserve canonical port source: %w", err)
	}
	if err := writeConfigNode(portPath, &laterDocument); err != nil {
		return fmt.Errorf("write migrated canonical port source: %w", err)
	}
	return nil
}

func migrateLegacyRateLimitKeys(path string) error {
	document, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	settings := mappingValue(mappingValue(&document, "server"), "rate_limit")
	if settings == nil {
		return nil
	}
	changed := false
	for _, key := range []string{"enabled", "requests", "window"} {
		if _, count := mappingValueCount(settings, key); count != 0 {
			removeMappingKey(settings, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve original settings: %w", err)
	}
	return writeConfigNode(path, &document)
}

func migrateLegacySchedulerSection(path string, later ...[]string) error {
	var laterPaths []string
	if len(later) != 0 {
		laterPaths = later[0]
	}
	document, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	server := mappingValue(&document, "server")
	legacy, legacyCount := mappingValueCount(server, "schedule")
	canonical, canonicalCount := mappingValueCount(&document, "scheduler")
	serverScheduler := mappingValue(server, "scheduler")
	if legacy == nil && canonical == nil && serverScheduler == nil {
		return nil
	}
	if legacyCount > 1 || canonicalCount > 1 {
		return fmt.Errorf("duplicate scheduler configuration section")
	}
	changed := false
	if canonical == nil {
		canonical = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		document.Content[0].Content = append(document.Content[0].Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "scheduler"}, canonical)
		changed = true
	}
	if serverScheduler != nil && serverScheduler != canonical && serverScheduler.Kind == yaml.MappingNode {
		mergeConfigMappingsMissing(canonical, serverScheduler)
		removeMappingKey(server, "scheduler")
		changed = true
	}
	if nested := mappingValue(canonical, "tasks"); nested != nil && nested.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(nested.Content); index += 2 {
			name, value := nested.Content[index].Value, nested.Content[index+1]
			if _, known := defaultSchedulerTasks()[name]; !known || value.Kind != yaml.MappingNode {
				continue
			}
			task := ensureMapping(canonical, name)
			mergeConfigMappingsMissing(task, value)
		}
		removeMappingKey(canonical, "tasks")
		changed = true
	}
	legacyCompression := configNodeAt(&document, "scheduler", "log_rotation", "compress")
	if legacyCompression == nil {
		legacyCompression = configNodeAt(&document, "scheduler", "tasks", "log_rotation", "compress")
	}
	if legacyCompression != nil {
		logs := ensureMapping(document.Content[0], "log")
		if mappingValue(logs, "compress") == nil && configNodeAt(&document, "log", "audit", "compress") == nil {
			setMappingNode(logs, "compress", cloneConfigNode(legacyCompression))
		}
		removeConfigNode(&document, "scheduler", "log_rotation", "compress")
		removeConfigNode(&document, "scheduler", "tasks", "log_rotation", "compress")
		changed = true
	}
	mergeTask := func(name, setting string, value *yaml.Node) {
		if configPathHasKey(laterPaths, []string{"scheduler", name, setting}) || schedulerTaskSettingIsDefault(name, setting, value) {
			return
		}
		task := ensureMapping(canonical, name)
		if mappingValue(task, setting) == nil {
			setMappingNode(task, setting, cloneConfigNode(value))
		}
	}
	if legacy != nil && legacy.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(legacy.Content); {
			key, value := legacy.Content[index].Value, legacy.Content[index+1]
			switch key {
			case "timezone", "catch_up_window":
				if !configPathHasKey(laterPaths, []string{"scheduler", key}) && mappingValue(canonical, key) == nil {
					setMappingNode(canonical, key, cloneConfigNode(value))
				}
			case "tasks":
				if value.Kind == yaml.MappingNode {
					for taskIndex := 0; taskIndex+1 < len(value.Content); taskIndex += 2 {
						name, task := value.Content[taskIndex].Value, value.Content[taskIndex+1]
						if _, known := defaultSchedulerTasks()[name]; !known || task.Kind != yaml.MappingNode {
							log.Printf("Warning: unknown or malformed legacy scheduler task %q in %s; preserving it in the migration backup", name, filepath.Base(path))
							continue
						}
						for fieldIndex := 0; fieldIndex+1 < len(task.Content); fieldIndex += 2 {
							field := task.Content[fieldIndex].Value
							if field == "enabled" || field == "schedule" || field == "retry_on_fail" || field == "retry_delay" || field == "timeout" {
								mergeTask(name, field, task.Content[fieldIndex+1])
							}
						}
					}
				}
			default:
				if _, known := defaultSchedulerTasks()[key]; known && value.Kind == yaml.ScalarNode && strings.TrimSpace(value.Value) != "" {
					mergeTask(key, "schedule", value)
				} else {
					log.Printf("Warning: unknown or malformed legacy scheduler task %q in %s; preserving it in the migration backup", key, filepath.Base(path))
				}
			}
			legacy.Content = append(legacy.Content[:index], legacy.Content[index+2:]...)
			changed = true
		}
	}
	if legacy != nil && legacy.Kind != yaml.MappingNode {
		changed = true
	}
	if server != nil {
		removeMappingKey(server, "schedule")
	}
	if !changed {
		return nil
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve original scheduler settings: %w", err)
	}
	return writeConfigNode(path, &document)
}

func schedulerTaskSettingIsDefault(taskName, setting string, value *yaml.Node) bool {
	defaults, builtIn := defaultSchedulerTasks()[taskName]
	if !builtIn || value == nil || value.Kind != yaml.ScalarNode {
		return false
	}
	var expected string
	switch setting {
	case "schedule":
		expected = defaults.Schedule
	case "enabled":
		expected = strconv.FormatBool(schedulerBoolValue(defaults.Enabled, false))
	case "retry_on_fail":
		expected = strconv.FormatBool(schedulerBoolValue(defaults.RetryOnFail, false))
	case "retry_delay":
		expected = defaults.RetryDelay
	case "timeout":
		expected = "1h"
	default:
		return false
	}
	return value.Value == expected
}

func writePrivateConfigBackup(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".config-backup-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func migrateLegacyUpdateBranch(path string, later ...[]string) error {
	var laterPaths []string
	if len(later) != 0 {
		laterPaths = later[0]
	}
	doc, err := readRawConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	server := mappingValue(&doc, "server")
	if configPathHasKey(laterPaths, []string{"update", "branch"}) {
		return nil
	}
	if configNodeAt(&doc, "update", "branch") != nil || server == nil {
		return nil
	}
	var legacy *yaml.Node
	for i := 0; i+1 < len(server.Content); i += 2 {
		if server.Content[i].Value == "update_branch" {
			legacy = server.Content[i+1]
			server.Content = append(server.Content[:i], server.Content[i+2:]...)
			break
		}
	}
	if legacy == nil {
		return nil
	}
	update := ensureMapping(doc.Content[0], "update")
	if mappingValue(update, "branch") == nil {
		setMappingScalar(update, "branch", legacy.Value)
	}
	if err := backupConfigSource(path); err != nil {
		return fmt.Errorf("preserve update branch migration: %w", err)
	}
	return writeConfigNode(path, &doc)
}

func backupPasswordIsFromSecrets(configPaths []string, secretPath string) bool {
	for _, path := range configPaths {
		if path != secretPath {
			continue
		}
		doc, err := readConfigNode(path)
		if err != nil {
			return false
		}
		return backupPasswordNode(&doc) != nil
	}
	return false
}

func backupPasswordSecretIsEncrypted(path string) bool {
	doc, err := readConfigNode(path)
	if err != nil {
		return false
	}
	value := backupPasswordNode(&doc)
	return value != nil && value.Kind == yaml.ScalarNode && strings.HasPrefix(value.Value, encryptedDNSCredentialPrefix)
}

func backupPasswordNode(document *yaml.Node) *yaml.Node {
	root := configDocumentRoot(document)
	backup := mappingValue(root, "backup")
	if backup == nil {
		backup = mappingValue(mappingValue(root, "server"), "backup")
	}
	if encryption := mappingValue(backup, "encryption"); encryption != nil {
		if password := mappingValue(encryption, "password"); password != nil {
			return password
		}
	}
	return mappingValue(backup, "encryption_password")
}

func readSMTPPasswordSecret(path string) (string, error) {
	return readSMTPPassword(path)
}

func readContactCaptchaSecret(path string) (string, error) {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	value := mappingValue(mappingValue(mappingValue(mappingValue(&doc, "server"), "pages"), "contact"), "captcha_secret_key")
	if value == nil {
		return "", nil
	}
	return value.Value, nil
}

func readContactCaptchaSecretFromSources(configPaths []string, secretPath string) (string, error) {
	secret, err := readContactCaptchaSecret(secretPath)
	if err != nil {
		return "", err
	}
	if secret != "" {
		return secret, nil
	}
	var effective string
	for _, source := range configPaths {
		if source == secretPath {
			continue
		}
		value, readErr := readContactCaptchaSecret(source)
		if readErr != nil {
			return "", fmt.Errorf("read %s: %w", filepath.Base(source), readErr)
		}
		if value != "" {
			effective = value
		}
	}
	return effective, nil
}

func writeContactCaptchaSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	} else if err != nil {
		return err
	}
	contact := ensureMapping(ensureMapping(ensureMapping(doc.Content[0], "server"), "pages"), "contact")
	setMappingScalar(contact, "captcha_secret_key", value)
	return writeConfigNode(path, &doc)
}

func removeContactCaptchaSecret(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contact := mappingValue(mappingValue(mappingValue(&doc, "server"), "pages"), "contact")
	if contact == nil || mappingValue(contact, "captcha_secret_key") == nil {
		return nil
	}
	removeMappingKey(contact, "captcha_secret_key")
	return writeMigratedConfigNode(path, &doc)
}

func validateContactCaptchaConfig(settings *ContactPageConfig) {
	provider := strings.ToLower(strings.TrimSpace(settings.Captcha))
	if provider == "" {
		provider = "simple"
	}
	if provider != "simple" && provider != "recaptcha" && provider != "hcaptcha" {
		log.Printf("Warning: invalid server.pages.contact.captcha; using simple")
		settings.Captcha = "simple"
		return
	}
	if provider == "simple" {
		settings.Captcha = provider
		return
	}
	missing := ""
	if strings.TrimSpace(settings.CaptchaSiteKey) == "" {
		missing = "server.pages.contact.captcha_site_key"
	} else if strings.TrimSpace(settings.CaptchaSecretKey) == "" {
		missing = "server.pages.contact.captcha_secret_key"
	}
	if missing != "" {
		log.Printf("Warning: invalid server.pages.contact.captcha; missing %s; using simple", missing)
		settings.Captcha = "simple"
		return
	}
	settings.Captcha = provider
}

func defaultContactAntispamConfig() ContactAntispamConfig {
	return ContactAntispamConfig{
		Honeypot: true, MinFillSeconds: 3, MaxAgeSeconds: 43200,
		PerIP: 5, PerEmail: 3, Global: 60, Window: "1h", MaxLinks: 10,
		RejectMarkup: true, BlockedWords: []string{}, BlockedEmailDomains: []string{},
		Strikes: 3, BanHours: 24, ReviewMinSeconds: 2, ReviewMaxSeconds: 900,
		DuplicateWindowHours: 24,
	}
}

func validateContactAntispamConfig(settings *ContactAntispamConfig) {
	defaults := defaultContactAntispamConfig()
	if settings.MinFillSeconds < 0 || !contactDurationValueValid(settings.MinFillSeconds, time.Second) {
		settings.MinFillSeconds = defaults.MinFillSeconds
	}
	if settings.MaxAgeSeconds < 0 || !contactDurationValueValid(settings.MaxAgeSeconds, time.Second) {
		settings.MaxAgeSeconds = defaults.MaxAgeSeconds
	}
	if settings.MaxAgeSeconds > 0 && settings.MinFillSeconds > settings.MaxAgeSeconds {
		if defaults.MinFillSeconds <= settings.MaxAgeSeconds {
			settings.MinFillSeconds = defaults.MinFillSeconds
		} else {
			settings.MaxAgeSeconds = defaults.MaxAgeSeconds
		}
	}
	if settings.PerIP < 0 {
		settings.PerIP = defaults.PerIP
	}
	if settings.PerEmail < 0 {
		settings.PerEmail = defaults.PerEmail
	}
	if settings.Global < 0 {
		settings.Global = defaults.Global
	}
	settings.Window = strings.TrimSpace(settings.Window)
	if settings.Window != "" {
		window, err := time.ParseDuration(settings.Window)
		if err != nil || window < 0 {
			settings.Window = defaults.Window
		}
	}
	if settings.MaxLinks < 0 {
		settings.MaxLinks = defaults.MaxLinks
	}
	if settings.Strikes < 0 {
		settings.Strikes = defaults.Strikes
	}
	if settings.BanHours < 0 || !contactDurationValueValid(settings.BanHours, time.Hour) {
		settings.BanHours = defaults.BanHours
	}
	if settings.ReviewMinSeconds < 0 || !contactDurationValueValid(settings.ReviewMinSeconds, time.Second) {
		settings.ReviewMinSeconds = defaults.ReviewMinSeconds
	}
	if settings.ReviewMaxSeconds < 0 || !contactDurationValueValid(settings.ReviewMaxSeconds, time.Second) {
		settings.ReviewMaxSeconds = defaults.ReviewMaxSeconds
	}
	if settings.ReviewMaxSeconds > 0 && settings.ReviewMinSeconds > settings.ReviewMaxSeconds {
		if defaults.ReviewMinSeconds <= settings.ReviewMaxSeconds {
			settings.ReviewMinSeconds = defaults.ReviewMinSeconds
		} else {
			settings.ReviewMaxSeconds = defaults.ReviewMaxSeconds
		}
	}
	if settings.DuplicateWindowHours < 0 || !contactDurationValueValid(settings.DuplicateWindowHours, time.Hour) {
		settings.DuplicateWindowHours = defaults.DuplicateWindowHours
	}
	settings.BlockedWords = normalizeContactAntispamValues(settings.BlockedWords, false)
	settings.BlockedEmailDomains = normalizeContactAntispamValues(settings.BlockedEmailDomains, true)
}

func contactDurationValueValid(value int, unit time.Duration) bool {
	return value >= 0 && int64(value) <= math.MaxInt64/int64(unit)
}

func normalizeContactAntispamValues(values []string, lowercase bool) []string {
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if lowercase {
			value = strings.ToLower(value)
		}
		if value != "" {
			normalized = append(normalized, value)
		}
	}
	return normalized
}

func readSMTPPassword(path string) (string, error) {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	value := mappingValue(mappingValue(mappingValue(mappingValue(mappingValue(&doc, "server"), "notifications"), "email"), "smtp"), "password")
	if value == nil {
		return "", nil
	}
	return value.Value, nil
}

func writeSMTPPasswordSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	smtp := ensureMapping(ensureMapping(ensureMapping(ensureMapping(doc.Content[0], "server"), "notifications"), "email"), "smtp")
	setMappingScalar(smtp, "password", value)
	return writeConfigNode(path, &doc)
}

const encryptedDNSCredentialPrefix = "enc:v1:"

var dnsCredentialNamePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func migrateDNSCredentials(secretPath string, configPaths []string, settings *LetsEncryptConfig, encodedKey string) error {
	legacyCredentials := make(map[string]string)
	legacySources := make(map[string]struct{})
	for _, source := range configPaths {
		if source == secretPath {
			continue
		}
		document, readErr := readConfigNode(source)
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			return fmt.Errorf("read legacy DNS credentials from %s: %w", filepath.Base(source), readErr)
		}
		for _, keys := range [][]string{
			{"server", "ssl", "letsencrypt", "credentials_encrypted"},
			{"server", "ssl", "dns01", "credentials_encrypted"},
		} {
			legacy := configNodeAt(&document, keys...)
			if legacy == nil {
				continue
			}
			if legacy.Kind != yaml.ScalarNode || !strings.HasPrefix(legacy.Value, encryptedDNSCredentialPrefix) {
				return fmt.Errorf("invalid encrypted DNS credential object in %s", filepath.Base(source))
			}
			key, decodeErr := base64.StdEncoding.DecodeString(encodedKey)
			if decodeErr != nil || len(key) != 32 {
				return fmt.Errorf("invalid encryption key for legacy DNS credentials")
			}
			decoded, decryptErr := decryptDNSCredential(legacy.Value, key)
			for index := range key {
				key[index] = 0
			}
			if decryptErr != nil {
				return fmt.Errorf("decrypt legacy DNS credentials in %s", filepath.Base(source))
			}
			var raw map[string]json.RawMessage
			if json.Unmarshal([]byte(decoded), &raw) != nil || raw == nil {
				return fmt.Errorf("validate legacy DNS credential object in %s", filepath.Base(source))
			}
			for name, encodedValue := range raw {
				if !dnsCredentialNamePattern.MatchString(name) {
					return fmt.Errorf("invalid legacy DNS credential name in %s", filepath.Base(source))
				}
				var value string
				if json.Unmarshal(encodedValue, &value) != nil {
					return fmt.Errorf("invalid legacy DNS credential value in %s", filepath.Base(source))
				}
				if _, duplicate := legacyCredentials[name]; duplicate {
					return fmt.Errorf("duplicate legacy DNS credential name %s", name)
				}
				legacyCredentials[name] = value
			}
			legacySources[source] = struct{}{}
		}
	}
	if settings.DNSCredentials == nil {
		settings.DNSCredentials = make(map[string]string)
	}
	for name, value := range legacyCredentials {
		if _, exists := settings.DNSCredentials[name]; exists {
			return fmt.Errorf("legacy DNS credential %s collides with an existing credential", name)
		}
		settings.DNSCredentials[name] = value
	}
	if len(settings.DNSCredentials) == 0 {
		for _, source := range configPaths {
			if source != secretPath {
				if err := removeDNSCredentials(source); err != nil {
					return err
				}
				if _, legacy := legacySources[source]; legacy {
					if err := removeLegacyDNSCredentials(source); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != 32 {
		return fmt.Errorf("invalid encryption key for DNS credentials")
	}
	defer func() {
		for index := range key {
			key[index] = 0
		}
	}()
	secretDocument, err := readConfigNode(secretPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read DNS credential secret source: %w", err)
	}
	plain := make(map[string]string, len(settings.DNSCredentials))
	toPersist := make(map[string]string)
	secretMap := configNodeAt(&secretDocument, "ssl", "letsencrypt", "dns_credentials")
	if secretMap == nil {
		secretMap = configNodeAt(&secretDocument, "server", "ssl", "letsencrypt", "dns_credentials")
	}
	for name := range legacyCredentials {
		if mappingValue(secretMap, name) != nil {
			return fmt.Errorf("legacy DNS credential %s collides with an existing secret", name)
		}
	}
	for name, value := range settings.DNSCredentials {
		originalValue := value
		if strings.HasPrefix(value, encryptedDNSCredentialPrefix) {
			value, err = decryptDNSCredential(value, key)
			if err != nil {
				return fmt.Errorf("decrypt DNS credential %s", name)
			}
		}
		plain[name] = value
		secretValue := mappingValue(secretMap, name)
		if secretValue != nil && strings.HasPrefix(secretValue.Value, encryptedDNSCredentialPrefix) {
			continue
		}
		if strings.HasPrefix(originalValue, encryptedDNSCredentialPrefix) {
			toPersist[name] = originalValue
		} else {
			toPersist[name] = value
		}
	}
	if len(toPersist) > 0 {
		persisted := make(map[string]string, len(toPersist))
		for name, value := range toPersist {
			if strings.HasPrefix(value, encryptedDNSCredentialPrefix) {
				persisted[name] = value
				continue
			}
			persisted[name], err = encryptDNSCredential(value, key)
			if err != nil {
				return fmt.Errorf("encrypt DNS credential %s", name)
			}
		}
		if err := writeDNSCredentialsSecret(secretPath, persisted); err != nil {
			return err
		}
	}
	settings.DNSCredentials = plain
	for _, source := range configPaths {
		if source != secretPath {
			if err := removeDNSCredentials(source); err != nil {
				return err
			}
			if _, legacy := legacySources[source]; legacy {
				if err := removeLegacyDNSCredentials(source); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func encryptDNSCredential(value string, key []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := crand.Read(nonce); err != nil {
		return "", err
	}
	encoded := append(nonce, gcm.Seal(nil, nonce, []byte(value), nil)...)
	return encryptedDNSCredentialPrefix + base64.StdEncoding.EncodeToString(encoded), nil
}

func decryptDNSCredential(value string, key []byte) (string, error) {
	if !strings.HasPrefix(value, encryptedDNSCredentialPrefix) {
		return value, nil
	}
	encoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, encryptedDNSCredentialPrefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(encoded) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("invalid encrypted credential")
	}
	plain, err := gcm.Open(nil, encoded[:gcm.NonceSize()], encoded[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func writeDNSCredentialsSecret(path string, credentials map[string]string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	letsEncrypt := ensureMapping(ensureMapping(doc.Content[0], "ssl"), "letsencrypt")
	credentialsNode := ensureMapping(letsEncrypt, "dns_credentials")
	if legacy := configNodeAt(&doc, "server", "ssl", "letsencrypt", "dns_credentials"); legacy != nil {
		mergeConfigMappingsMissing(credentialsNode, legacy)
		removeConfigNode(&doc, "server", "ssl", "letsencrypt", "dns_credentials")
	}
	keys := make([]string, 0, len(credentials))
	for name := range credentials {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		setMappingScalar(credentialsNode, name, credentials[name])
	}
	return writeConfigNode(path, &doc)
}

func removeDNSCredentials(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	letsEncrypt := configNodeAt(&doc, "ssl", "letsencrypt", "dns_credentials")
	if letsEncrypt == nil {
		letsEncrypt = configNodeAt(&doc, "server", "ssl", "letsencrypt", "dns_credentials")
	}
	if letsEncrypt == nil {
		return nil
	}
	changed := removeConfigNode(&doc, "ssl", "letsencrypt", "dns_credentials")
	changed = removeConfigNode(&doc, "server", "ssl", "letsencrypt", "dns_credentials") || changed
	if !changed {
		return nil
	}
	return writeMigratedConfigNode(path, &doc)
}

func removeLegacyDNSCredentials(path string) error {
	document, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	changed := removeConfigNode(&document, "server", "ssl", "letsencrypt", "credentials_encrypted")
	changed = removeConfigNode(&document, "server", "ssl", "dns01", "credentials_encrypted") || changed
	if !changed {
		return nil
	}
	return writeMigratedConfigNode(path, &document)
}

func removeSMTPPassword(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	smtp := mappingValue(mappingValue(mappingValue(mappingValue(&doc, "server"), "notifications"), "email"), "smtp")
	if smtp == nil {
		return nil
	}
	for i := 0; i+1 < len(smtp.Content); i += 2 {
		if smtp.Content[i].Value == "password" {
			smtp.Content = append(smtp.Content[:i], smtp.Content[i+2:]...)
			return writeMigratedConfigNode(path, &doc)
		}
	}
	return nil
}

func persistContactWebhookSecrets(path string, contact *ContactConfig, migrateURLs ...bool) error {
	moveURLs := len(migrateURLs) == 0 || migrateURLs[0]
	roles := map[string]*ContactRoleConfig{
		"admin": &contact.Admin, "security": &contact.Security,
		"abuse": &contact.Abuse, "general": &contact.General,
	}
	for name, role := range roles {
		if role.WebhookSecrets == nil {
			role.WebhookSecrets = make(map[string]string)
		}
		if role.WebhookSecretsCreated == nil {
			role.WebhookSecretsCreated = make(map[string]bool)
		}
		for transport := range defaultContactWebhooks() {
			endpoint := role.Webhooks[transport]
			if endpoint == "" {
				continue
			}
			generated := false
			if role.WebhookSecrets[transport] == "" {
				secretBytes := make([]byte, 32)
				if _, err := crand.Read(secretBytes); err != nil {
					return fmt.Errorf("generate %s webhook signing secret", name)
				}
				role.WebhookSecrets[transport] = base64.StdEncoding.EncodeToString(secretBytes)
				for i := range secretBytes {
					secretBytes[i] = 0
				}
				role.WebhookSecretsCreated[transport] = true
				generated = true
			}
			if moveURLs {
				if err := writeContactWebhookSecretValue(path, name, transport, endpoint); err != nil {
					return err
				}
			}
			if moveURLs || generated {
				if err := writeContactWebhookSecretValue(path, name, transport+"_secret", role.WebhookSecrets[transport]); err != nil {
					return err
				}
			}
		}
		if moveURLs {
			for transport := range defaultContactWebhooks() {
				secret := role.WebhookSecrets[transport]
				if secret == "" {
					continue
				}
				if err := writeContactWebhookSecretValue(path, name, transport+"_secret", secret); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func clearContactWebhookURLs(contact *ContactConfig) {
	for _, role := range []*ContactRoleConfig{&contact.Admin, &contact.Security, &contact.Abuse, &contact.General} {
		role.Webhooks = make(map[string]string)
	}
}

func writeContactWebhookSecretValue(path, role, key, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	roleNode := ensureMapping(ensureMapping(doc.Content[0], "contact"), role)
	setMappingScalar(roleNode, "webhooks_"+key, value)
	return writeConfigNode(path, &doc)
}

func removeContactWebhooks(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	contact := mappingValue(&doc, "contact")
	if contact == nil {
		return nil
	}
	changed := false
	for _, roleName := range []string{"admin", "security", "abuse", "general"} {
		role := mappingValue(contact, roleName)
		if role == nil {
			continue
		}
		for i := 0; i+1 < len(role.Content); {
			if strings.HasPrefix(role.Content[i].Value, "webhooks_") {
				role.Content = append(role.Content[:i], role.Content[i+2:]...)
				changed = true
				continue
			}
			i += 2
		}
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func writeBackupPasswordSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	security := mappingValue(&doc, "security")
	if security == nil {
		security = mappingValue(mappingValue(&doc, "server"), "security")
	}
	encryptionKey := mappingValue(security, "encryption_key")
	if encryptionKey == nil || encryptionKey.Value == "" {
		return fmt.Errorf("secrets.yml is missing security.encryption_key")
	}
	encrypted, err := encryptConfigBackupPassword(value, encryptionKey.Value)
	if err != nil {
		return err
	}
	backup := ensureMapping(doc.Content[0], "backup")
	encryption := ensureMapping(backup, "encryption")
	setMappingScalar(encryption, "password", encrypted)
	removeMappingKey(backup, "encryption_password")
	if legacyBackup := mappingValue(mappingValue(&doc, "server"), "backup"); legacyBackup != nil {
		removeMappingKey(legacyBackup, "encryption_password")
		if legacyEncryption := mappingValue(legacyBackup, "encryption"); legacyEncryption != nil {
			removeMappingKey(legacyEncryption, "password")
		}
	}
	return writeConfigNode(path, &doc)
}

func encryptConfigBackupPassword(value, encodedKey string) (string, error) {
	key, err := decodeConfigEncryptionKey(encodedKey)
	if err != nil {
		return "", fmt.Errorf("decode security.encryption_key")
	}
	encrypted, err := encryptDNSCredential(value, key)
	for index := range key {
		key[index] = 0
	}
	if err != nil {
		return "", fmt.Errorf("encrypt backup password")
	}
	return encrypted, nil
}

func decryptConfigBackupPassword(value, encodedKey string) (string, error) {
	key, err := decodeConfigEncryptionKey(encodedKey)
	if err != nil {
		return "", err
	}
	decrypted, err := decryptDNSCredential(value, key)
	for index := range key {
		key[index] = 0
	}
	return decrypted, err
}

func decodeConfigEncryptionKey(value string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(value))
	}
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("invalid encryption key")
	}
	return key, nil
}

// WriteBackupPasswordSecretFile stores the scheduled-backup password in a private secrets file.
func WriteBackupPasswordSecretFile(path, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("backup password must not be empty")
	}
	return writeBackupPasswordSecret(path, value)
}

func removeBackupPassword(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	root := configDocumentRoot(&doc)
	changed := false
	for _, backup := range []*yaml.Node{mappingValue(root, "backup"), mappingValue(mappingValue(root, "server"), "backup")} {
		if backup == nil {
			continue
		}
		if mappingValue(backup, "encryption_password") != nil {
			removeMappingKey(backup, "encryption_password")
			changed = true
		}
		if encryption := mappingValue(backup, "encryption"); encryption != nil && mappingValue(encryption, "password") != nil {
			removeMappingKey(encryption, "password")
			changed = true
		}
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func mergeURLConfigFile(path string, server *ServerSettings) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	s := mappingValue(&doc, "server")
	if cors := mappingValue(s, "cors"); cors != nil {
		if origins := mappingValue(cors, "allowed_origins"); origins != nil {
			if err := origins.Decode(&server.CORS.AllowedOrigins); err != nil {
				return err
			}
		}
	}
	if proxies := mappingValue(s, "trusted_proxies"); proxies != nil {
		if additional := mappingValue(proxies, "additional"); additional != nil {
			if err := additional.Decode(&server.TrustedProxies.Additional); err != nil {
				return err
			}
		}
		if header := mappingValue(proxies, "client_ip_header"); header != nil {
			server.TrustedProxies.ClientIPHeader = header.Value
		}
	}
	return nil
}

func operatorTokenIsFromSecrets(configPaths []string, secretPath string) bool {
	for _, path := range configPaths {
		if path != secretPath {
			continue
		}
		data, err := readConfigFile(path)
		if err != nil {
			return false
		}
		var doc yaml.Node
		if yaml.Unmarshal(data, &doc) != nil {
			return false
		}
		return mappingValue(mappingValue(&doc, "server"), "token") != nil
	}
	return false
}

func writeOperatorTokenSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	server := ensureMapping(doc.Content[0], "server")
	setMappingScalar(server, "token", value)
	return writeConfigNode(path, &doc)
}

func removeOperatorToken(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	server := mappingValue(&doc, "server")
	if server == nil {
		return nil
	}
	for i := 0; i+1 < len(server.Content); i += 2 {
		if server.Content[i].Value == "token" {
			server.Content = append(server.Content[:i], server.Content[i+2:]...)
			return writeMigratedConfigNode(path, &doc)
		}
	}
	return nil
}

func generateOperatorToken() (string, error) {
	return generatePrefixedToken("adm_")
}

func generatePrefixedToken(prefix string) (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var result strings.Builder
	result.Grow(len(prefix) + 32)
	result.WriteString(prefix)
	buffer := make([]byte, 64)
	for result.Len() < len(prefix)+32 {
		if _, err := crand.Read(buffer); err != nil {
			return "", err
		}
		for _, value := range buffer {
			if value >= 248 {
				continue
			}
			result.WriteByte(alphabet[int(value)%len(alphabet)])
			if result.Len() == len(prefix)+32 {
				break
			}
		}
	}
	for i := range buffer {
		buffer[i] = 0
	}
	return result.String(), nil
}

func encryptionKeyIsFromSecrets(configPaths []string, secretPath string) bool {
	for _, path := range configPaths {
		if path != secretPath {
			continue
		}
		data, err := readConfigFile(path)
		if err != nil {
			return false
		}
		var doc yaml.Node
		if yaml.Unmarshal(data, &doc) != nil {
			return false
		}
		return mappingValue(mappingValue(&doc, "security"), "encryption_key") != nil
	}
	return false
}

func encryptionKeyVersionIsFromSecrets(configPaths []string, secretPath string) bool {
	for _, path := range configPaths {
		if path != secretPath {
			continue
		}
		data, err := readConfigFile(path)
		if err != nil {
			return false
		}
		var doc yaml.Node
		if yaml.Unmarshal(data, &doc) != nil {
			return false
		}
		return mappingValue(mappingValue(&doc, "security"), "encryption_key_version") != nil
	}
	return false
}

func writeEncryptionKeySecret(path, value string, version int) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	security := ensureMapping(doc.Content[0], "security")
	setMappingScalar(security, "encryption_key", value)
	setMappingInteger(security, "encryption_key_version", version)
	return writeConfigNode(path, &doc)
}

// PersistEncryptionKeySecret atomically replaces the at-rest encryption key in secrets.yml.
func PersistEncryptionKeySecret(value string, version int) error {
	if len(value) == 0 || version < 1 {
		return fmt.Errorf("invalid encryption key update")
	}
	return writeEncryptionKeySecret(filepath.Join(paths.GetConfigDir(), "secrets.yml"), value, version)
}

func removeEncryptionKey(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	security := mappingValue(&doc, "security")
	if security == nil {
		return nil
	}
	changed := false
	for i := 0; i+1 < len(security.Content); {
		if security.Content[i].Value == "encryption_key" || security.Content[i].Value == "encryption_key_version" {
			security.Content = append(security.Content[:i], security.Content[i+2:]...)
			changed = true
			continue
		}
		i += 2
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func readRawConfigNode(path string) (yaml.Node, error) {
	var doc yaml.Node
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}, nil
	}
	if err != nil {
		return doc, err
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return doc, err
	}
	return doc, nil
}

func readConfigNode(path string) (yaml.Node, error) {
	var doc yaml.Node
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}, nil
	}
	if err != nil {
		return doc, err
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return doc, err
	}
	return doc, nil
}

func configDocumentRoot(document *yaml.Node) *yaml.Node {
	if document == nil {
		return nil
	}
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		return document.Content[0]
	}
	return document
}

func writeConfigNode(path string, doc *yaml.Node) error {
	canonicalDocument := cloneConfigNode(doc)
	migrateServerSectionsToCanonical(canonicalDocument, nil)
	var existing []byte
	if raw, readErr := os.ReadFile(path); readErr == nil {
		existing = raw
		var existingDocument yaml.Node
		headerOK := filepath.Base(path) != "server.yml" || bytes.HasPrefix(raw, []byte(serverConfigHeader))
		if headerOK && yaml.Unmarshal(existing, &existingDocument) == nil && configNodesEqual(&existingDocument, canonicalDocument) {
			return nil
		}
	}
	if len(existing) == 0 {
		orderCanonicalSections(canonicalDocument.Content[0])
		orderCanonicalMappings(canonicalDocument.Content[0], nil)
	} else {
		orderMappingByOriginalLayout(canonicalDocument.Content[0], existing)
	}
	encoded, err := yaml.Marshal(canonicalDocument)
	if err != nil {
		return err
	}
	encoded = withServerConfigHeader(path, encoded)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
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
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	rememberConfigFile(path, encoded)
	return nil
}

func configNodesEqual(left, right *yaml.Node) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Kind != right.Kind || left.Tag != right.Tag || left.Value != right.Value || left.Anchor != right.Anchor || len(left.Content) != len(right.Content) {
		return false
	}
	if left.Alias != nil || right.Alias != nil {
		if left.Alias == nil || right.Alias == nil || left.Alias.Anchor != right.Alias.Anchor {
			return false
		}
	}
	for index := range left.Content {
		if !configNodesEqual(left.Content[index], right.Content[index]) {
			return false
		}
	}
	return true
}

const serverConfigHeader = "# Base configuration. Files in server.d/ override it, credentials are in secrets.yml; see docs/configuration.md."

func withServerConfigHeader(path string, data []byte) []byte {
	if filepath.Base(path) != "server.yml" || bytes.HasPrefix(data, []byte(serverConfigHeader)) {
		return data
	}
	return append([]byte(serverConfigHeader+"\n"), data...)
}

func cloneConfigNode(node *yaml.Node) *yaml.Node {
	if node == nil {
		return nil
	}
	clone := *node
	clone.Anchor = ""
	clone.Alias = nil
	clone.Content = make([]*yaml.Node, 0, len(node.Content))
	for _, child := range node.Content {
		clone.Content = append(clone.Content, cloneConfigNode(child))
	}
	return &clone
}

func mergeMigrationOverride(destination, override *yaml.Node) {
	if destination == nil || override == nil || destination.Kind != yaml.MappingNode || override.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(override.Content); index += 2 {
		key, value := override.Content[index], override.Content[index+1]
		if current := mappingValue(destination, key.Value); current != nil {
			if current.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
				mergeMigrationOverride(current, value)
			} else {
				setMappingNode(destination, key.Value, cloneConfigNode(value))
			}
			continue
		}
		destination.Content = append(destination.Content, cloneConfigNode(key), cloneConfigNode(value))
	}
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func mappingValueCount(node *yaml.Node, key string) (*yaml.Node, int) {
	if node == nil {
		return nil, 0
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	var first *yaml.Node
	count := 0
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			if first == nil {
				first = node.Content[i+1]
			}
			count++
		}
	}
	return first, count
}

func credentialURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.User != nil {
		return true
	}
	for key, values := range u.Query() {
		key = strings.ToLower(key)
		if len(values) > 0 && strings.TrimSpace(values[0]) != "" && (key == "password" || key == "pwd" || key == "token" || key == "authtoken") {
			return true
		}
	}
	return false
}

func databaseConnectionHasCredentials(raw string) bool {
	if credentialURL(raw) {
		return true
	}
	driver, err := driverForNativeString(raw)
	if err != nil {
		return false
	}
	if driver == "mssql" {
		for _, pair := range strings.Split(raw, ";") {
			key, _, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "password") {
				return true
			}
		}
		return false
	}
	for _, field := range strings.Fields(raw) {
		key, _, ok := strings.Cut(field, "=")
		if ok && strings.EqualFold(key, "password") {
			return true
		}
	}
	return false
}

func databaseURLIsFromSecrets(paths []string, secretPath string) bool {
	for _, path := range paths {
		if path != secretPath {
			continue
		}
		var db DatabaseConfig
		found, _, err := mergeDatabaseConfigFile(path, &db)
		return err == nil && found && databaseConnectionHasCredentials(db.URL)
	}
	return false
}

func seedDatabaseEnvironment(configPath, secretPath string, database *DatabaseConfig, _ bool) error {
	variables := []string{"DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN"}
	rawURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	rawType := strings.TrimSpace(os.Getenv("DB_TYPE"))
	legacyType := strings.TrimSpace(os.Getenv("DATABASE_DRIVER"))
	if rawURL != "" {
		ignored := databaseEnvironmentNames(append(variables, "DATABASE_DRIVER")...)
		if len(ignored) > 0 {
			log.Printf("Warning: DATABASE_URL takes precedence; ignored database variables: %s", strings.Join(ignored, ", "))
		}
		driver, err := driverForURL(rawURL)
		if err != nil {
			driver, err = driverForNativeString(rawURL)
		}
		if err != nil {
			database.URL = rawURL
			database.ConnectionError = "db.url must use a supported URL or driver's native connection form"
			log.Printf("ERROR invalid database connection key=db.url; use the URL form or the driver's native form")
			return nil
		}
		if driver == "libsql" {
			cleanURL, embeddedToken, ignoredOptions, normalizeErr := normalizeLibSQLConfigURL(rawURL)
			if normalizeErr != nil {
				database.URL = rawURL
				database.ConnectionError = "db.url must be a valid libSQL URL"
				log.Printf("ERROR invalid database connection key=db.url; use the URL form or the driver's native form")
				return nil
			}
			if embeddedToken != "" {
				database.Token = embeddedToken
			}
			if len(ignoredOptions) > 0 {
				log.Printf("Warning: removed unsupported libSQL URL parameters: %s", strings.Join(ignoredOptions, ", "))
			}
			rawURL = cleanURL
		}
		requestedType := rawType
		if requestedType == "" {
			requestedType = legacyType
		}
		if requestedType != "" && normalizeDriver(requestedType) != driver {
			log.Printf("Warning: database URL scheme takes precedence over DB_TYPE and DATABASE_DRIVER")
		}
		database.Driver, database.URL, database.ConnectionError = driver, rawURL, ""
		if credentialURL(rawURL) {
			if err := writeDatabaseURLSecret(secretPath, rawURL); err != nil {
				return err
			}
		} else if err := updateDatabaseConfigValues(configPath, map[string]string{"url": rawURL, "driver": driver}); err != nil {
			return err
		}
		if driver == "libsql" && database.Token != "" {
			if err := writeDatabaseTokenSecret(secretPath, database.Token); err != nil {
				return err
			}
		}
		return nil
	}
	host := strings.TrimSpace(os.Getenv("DB_HOST"))
	hasSettings := rawType != "" || legacyType != "" || host != "" || strings.TrimSpace(os.Getenv("DB_PORT")) != "" || strings.TrimSpace(os.Getenv("DB_NAME")) != "" || strings.TrimSpace(os.Getenv("DB_USER")) != "" || strings.TrimSpace(os.Getenv("DB_PASSWORD")) != "" || strings.TrimSpace(os.Getenv("DB_TOKEN")) != ""
	if !hasSettings {
		return nil
	}
	if rawType != "" && legacyType != "" && normalizeDriver(rawType) != normalizeDriver(legacyType) {
		log.Printf("Warning: DB_TYPE takes precedence over DATABASE_DRIVER")
	}
	typeName := rawType
	if typeName == "" {
		typeName = legacyType
	}
	driver := normalizeDriver(typeName)
	if typeName != "" && !supportedDatabaseDriver(driver) {
		database.ConnectionError = "db.driver must be sqlite, libsql, postgres, mysql, or mssql"
		log.Printf("ERROR invalid database connection key=db.driver; use the URL form or the driver's native form")
		return nil
	}
	if driver == "" && host != "" {
		if strings.HasPrefix(strings.ToLower(host), "file:") || filepath.IsAbs(host) {
			driver = "sqlite"
		} else {
			database.ConnectionError = "db.driver must be set when db.host is not a SQLite path"
			log.Printf("ERROR invalid database connection key=db.driver; set DB_TYPE for DB_HOST")
			return nil
		}
	}
	if driver == "" {
		if strings.TrimSpace(os.Getenv("DB_PORT")) != "" || strings.TrimSpace(os.Getenv("DB_NAME")) != "" || strings.TrimSpace(os.Getenv("DB_USER")) != "" || strings.TrimSpace(os.Getenv("DB_PASSWORD")) != "" || strings.TrimSpace(os.Getenv("DB_TOKEN")) != "" {
			database.ConnectionError = "db.driver is required when separate database settings are provided"
			log.Printf("ERROR invalid database connection key=db.driver; use the URL form or the driver's native form")
		}
		return nil
	}
	database.Driver = driver
	database.Host = host
	database.Port = strings.TrimSpace(os.Getenv("DB_PORT"))
	database.Name = strings.TrimSpace(os.Getenv("DB_NAME"))
	database.Username = strings.TrimSpace(os.Getenv("DB_USER"))
	database.ConnectionError = ""
	password := os.Getenv("DB_PASSWORD")
	if password != "" && driver != "libsql" {
		database.Password = password
		if err := writeDatabasePasswordSecret(secretPath, password); err != nil {
			return err
		}
	}
	tokenValue := os.Getenv("DB_TOKEN")
	if tokenValue != "" && driver == "libsql" {
		database.Token = tokenValue
		if err := writeDatabaseTokenSecret(secretPath, tokenValue); err != nil {
			return err
		}
	}
	if driver == "sqlite" {
		pathValue, err := sqliteDatabasePath(host)
		if err != nil {
			database.ConnectionError = "db.host must be a file URL or absolute SQLite path"
			log.Printf("ERROR invalid database connection key=db.host; use the URL form or the driver's native form")
			return nil
		}
		database.URL = pathValue
		return updateDatabaseConfigValues(configPath, map[string]string{"driver": driver, "url": pathValue})
	}
	values := map[string]string{"driver": driver, "host": host, "port": database.Port, "name": database.Name, "username": database.Username, "sslmode": database.SSLMode}
	for key, value := range values {
		if value == "" {
			delete(values, key)
		}
	}
	return updateDatabaseConfigValues(configPath, values)
}

func databaseEnvironmentNames(names ...string) []string {
	result := make([]string, 0, len(names))
	for _, name := range names {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			result = append(result, name)
		}
	}
	return result
}

func sqliteDatabasePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(strings.ToLower(value), "file:") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host != "" && parsed.Host != "localhost" || parsed.Path == "" {
			return "", errors.New("invalid SQLite file URL")
		}
		return filepath.FromSlash(parsed.Path), nil
	}
	if !filepath.IsAbs(value) {
		return "", errors.New("SQLite path must be absolute")
	}
	return value, nil
}

func driverForNativeString(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.Contains(trimmed, "://") || strings.HasPrefix(strings.ToLower(trimmed), "jdbc:") {
		return "", errors.New("unsupported database connection form")
	}
	if strings.Contains(trimmed, ";") {
		for _, pair := range strings.Split(trimmed, ";") {
			key, _, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok || !supportedNativeMSSQLKey(strings.ToLower(strings.TrimSpace(key))) {
				return "", errors.New("unsupported database connection form")
			}
		}
		return "mssql", nil
	}
	first, _, _ := strings.Cut(trimmed, " ")
	key, _, hasValue := strings.Cut(first, "=")
	if hasValue && supportedNativePostgresKey(strings.ToLower(key)) {
		return "postgres", nil
	}
	return "", errors.New("unsupported database connection form")
}

func supportedNativePostgresKey(key string) bool {
	switch key {
	case "host", "hostaddr", "port", "dbname", "user", "password", "sslmode", "sslrootcert", "sslcert", "sslkey", "connect_timeout", "application_name", "options", "service", "servicefile":
		return true
	default:
		return false
	}
}

func supportedNativeMSSQLKey(key string) bool {
	switch key {
	case "server", "data source", "address", "addr", "network address", "database", "initial catalog", "user id", "uid", "user", "password", "pwd", "encrypt", "trustservercertificate", "connection timeout", "connect timeout", "application name":
		return true
	default:
		return false
	}
}

func driverForURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "libsql", "https", "http":
		return "libsql", nil
	case "file":
		return "sqlite", nil
	case "postgres", "postgresql":
		return "postgres", nil
	case "mysql", "mariadb":
		return "mysql", nil
	case "sqlserver", "mssql":
		return "mssql", nil
	case "":
		if strings.Contains(raw, ";") && strings.Contains(raw, "=") {
			return "", fmt.Errorf("connection string is not a URL")
		}
		return "sqlite", nil
	default:
		return "", fmt.Errorf("unsupported")
	}
}

func normalizeLibSQLConfigURL(raw string) (string, string, []string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return "", "", nil, errors.New("invalid libSQL URL")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "libsql", "https", "http":
	default:
		return "", "", nil, errors.New("invalid libSQL URL")
	}
	var embeddedToken string
	ignored := make([]string, 0)
	for key, values := range parsed.Query() {
		switch strings.ToLower(key) {
		case "authtoken", "auth_token", "jwt":
			if embeddedToken == "" && len(values) != 0 {
				embeddedToken = values[0]
			}
		default:
			ignored = append(ignored, key)
		}
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery = ""
		parsed.ForceQuery = false
	}
	sort.Strings(ignored)
	return parsed.String(), embeddedToken, ignored, nil
}

func replaceDatabaseURL(path, oldURL, newURL string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	root := doc.Content[0]
	database := mappingValue(root, "db")
	if database == nil {
		database = mappingValue(mappingValue(root, "server"), "database")
	}
	value := mappingValue(database, "url")
	if value == nil || value.Value != oldURL {
		return nil
	}
	value.Value = newURL
	return writeConfigNode(path, &doc)
}

func normalizeDriver(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sqlite", "sqlite2", "sqlite3":
		return "sqlite"
	case "libsql", "turso":
		return "libsql"
	case "postgres", "postgresql", "pgsql", "pgx":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "mssql", "sqlserver":
		return "mssql"
	default:
		return ""
	}
}

func supportedDatabaseDriver(driver string) bool {
	switch driver {
	case "sqlite", "libsql", "postgres", "mysql", "mssql":
		return true
	default:
		return false
	}
}

func (database DatabaseConfig) ConnectionString() (string, error) {
	if database.ConnectionError != "" {
		return "", errors.New(database.ConnectionError)
	}
	if strings.TrimSpace(database.URL) != "" {
		return strings.TrimSpace(database.URL), nil
	}
	driver := normalizeDriver(database.Driver)
	host := strings.TrimSpace(database.Host)
	if driver == "sqlite" {
		if host == "" || host == "localhost" {
			return filepath.Join(paths.GetDatabaseDir(), "server.db"), nil
		}
		if strings.HasPrefix(strings.ToLower(host), "file:") {
			parsed, err := url.Parse(host)
			if err != nil || parsed.Host != "" && parsed.Host != "localhost" || parsed.Path == "" {
				return "", errors.New("invalid SQLite database path")
			}
			return filepath.FromSlash(parsed.Path), nil
		}
		if !filepath.IsAbs(host) {
			return "", errors.New("SQLite database path must be absolute")
		}
		return host, nil
	}
	if host == "" {
		return "", errors.New("database host is required when db.url is empty")
	}
	port := strings.TrimSpace(database.Port)
	if port == "" {
		switch driver {
		case "postgres":
			port = "5432"
		case "mysql":
			port = "3306"
		case "mssql":
			port = "1433"
		}
	}
	if port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return "", errors.New("database port must be between 1 and 65535")
		}
	}
	query := make(url.Values)
	switch driver {
	case "libsql":
		if strings.Contains(host, "://") {
			return "", errors.New("libSQL host must not include a URL scheme")
		}
		return "libsql://" + host, nil
	case "postgres":
		if strings.HasPrefix(host, "unix://") {
			query.Set("host", strings.TrimPrefix(host, "unix://"))
			query.Set("port", port)
		} else {
			host = net.JoinHostPort(host, port)
		}
		if database.SSLMode != "" {
			sslMode := strings.ToLower(strings.TrimSpace(database.SSLMode))
			if sslMode == "allow" {
				sslMode = "prefer"
			}
			switch sslMode {
			case "disable", "prefer", "require", "verify-ca", "verify-full":
				query.Set("sslmode", sslMode)
			default:
				return "", errors.New("unsupported PostgreSQL TLS mode")
			}
		}
		connection := url.URL{Scheme: "postgres", Host: host, Path: "/" + database.Name, RawQuery: query.Encode()}
		if database.Username != "" {
			if database.Password != "" {
				connection.User = url.UserPassword(database.Username, database.Password)
			} else {
				connection.User = url.User(database.Username)
			}
		}
		return connection.String(), nil
	case "mysql":
		configuration := mysqlDriver.NewConfig()
		configuration.User = database.Username
		configuration.Passwd = database.Password
		configuration.DBName = database.Name
		configuration.Params = make(map[string]string)
		if strings.HasPrefix(host, "unix://") {
			configuration.Net = "unix"
			configuration.Addr = strings.TrimPrefix(host, "unix://")
		} else {
			configuration.Net = "tcp"
			configuration.Addr = net.JoinHostPort(host, port)
		}
		if database.SSLMode != "" {
			switch strings.ToLower(strings.TrimSpace(database.SSLMode)) {
			case "disable":
			case "prefer":
				configuration.TLSConfig = "preferred"
			case "require":
				configuration.TLSConfig = "skip-verify"
			case "verify-ca", "verify-full":
				configuration.TLSConfig = "true"
			default:
				return "", errors.New("unsupported MySQL TLS mode")
			}
		}
		return configuration.FormatDSN(), nil
	case "mssql":
		if strings.HasPrefix(host, "unix://") {
			return "", errors.New("SQL Server does not support Unix sockets")
		}
		connection := url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(host, port)}
		if database.Username != "" {
			if database.Password != "" {
				connection.User = url.UserPassword(database.Username, database.Password)
			} else {
				connection.User = url.User(database.Username)
			}
		}
		if database.Name != "" {
			query.Set("database", database.Name)
		}
		if database.SSLMode != "" {
			switch strings.ToLower(strings.TrimSpace(database.SSLMode)) {
			case "disable":
				query.Set("encrypt", "disable")
			case "require":
				query.Set("encrypt", "true")
			case "verify-full":
				query.Set("encrypt", "strict")
			default:
				return "", errors.New("unsupported SQL Server TLS mode")
			}
		}
		connection.RawQuery = query.Encode()
		return connection.String(), nil
	default:
		return "", fmt.Errorf("unsupported database driver %q", database.Driver)
	}
}

func writeDatabaseURLSecret(path, value string) error { return updateDatabaseURL(path, value) }

func cacheURLHasCredentials(value string) bool {
	value = strings.TrimSpace(value)
	if delimiter := strings.Index(value, "://"); delimiter >= 0 {
		// A raw userinfo password may contain URL-reserved characters that make
		// net/url reject or mis-split the URL. Any @ is conservatively treated
		// as userinfo because a valid host cannot contain that character.
		if strings.Contains(value[delimiter+3:], "@") {
			return true
		}
	}
	queryStart := strings.IndexByte(value, '?')
	if queryStart < 0 {
		return false
	}
	query := value[queryStart+1:]
	if fragmentStart := strings.IndexByte(query, '#'); fragmentStart >= 0 {
		query = query[:fragmentStart]
	}
	for _, pair := range strings.Split(query, "&") {
		key, rawValue, hasValue := strings.Cut(pair, "=")
		if !hasValue || strings.TrimSpace(rawValue) == "" {
			continue
		}
		if decoded, err := url.QueryUnescape(key); err == nil {
			key = decoded
		}
		switch strings.ToLower(key) {
		case "password", "pwd", "token", "authtoken":
			return true
		}
	}
	return false
}

func setCacheURL(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	cacheNode := ensureMapping(ensureMapping(doc.Content[0], "server"), "cache")
	setMappingScalar(cacheNode, "url", value)
	return writeConfigNode(path, &doc)
}

func writeCacheSecret(path, key, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	cacheNode := ensureMapping(ensureMapping(doc.Content[0], "server"), "cache")
	setMappingScalar(cacheNode, key, value)
	return writeConfigNode(path, &doc)
}

func removeCacheSecrets(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	cacheNode := mappingValue(mappingValue(&doc, "server"), "cache")
	if cacheNode == nil {
		return nil
	}
	changed := false
	for index := 0; index+1 < len(cacheNode.Content); index += 2 {
		key := cacheNode.Content[index].Value
		value := cacheNode.Content[index+1].Value
		if key == "password" || key == "url" && cacheURLHasCredentials(value) {
			cacheNode.Content = append(cacheNode.Content[:index], cacheNode.Content[index+2:]...)
			changed = true
			index -= 2
		}
	}
	if changed {
		return writeMigratedConfigNode(path, &doc)
	}
	return nil
}

func writeDatabaseTokenSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	databaseNode := ensureMapping(ensureMapping(doc.Content[0], "server"), "database")
	setMappingScalar(databaseNode, "token", value)
	return writeConfigNode(path, &doc)
}

func writeDatabasePasswordSecret(path, value string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	databaseNode := ensureMapping(ensureMapping(doc.Content[0], "server"), "database")
	setMappingScalar(databaseNode, "password", value)
	return writeConfigNode(path, &doc)
}

func readDatabaseToken(path string) (string, error) {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	databaseNode := mappingValue(mappingValue(&doc, "server"), "database")
	if databaseNode == nil {
		return "", nil
	}
	for index := 0; index+1 < len(databaseNode.Content); index += 2 {
		if databaseNode.Content[index].Value == "token" {
			return databaseNode.Content[index+1].Value, nil
		}
	}
	return "", nil
}

func removeDatabaseToken(path string) error {
	doc, err := readConfigNode(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	databaseNode := mappingValue(mappingValue(&doc, "server"), "database")
	if databaseNode == nil {
		return nil
	}
	for index := 0; index+1 < len(databaseNode.Content); index += 2 {
		if databaseNode.Content[index].Value == "token" {
			databaseNode.Content = append(databaseNode.Content[:index], databaseNode.Content[index+2:]...)
			return writeMigratedConfigNode(path, &doc)
		}
	}
	return nil
}

func updateDatabaseURL(path, value string) error {
	return updateDatabaseConfigValue(path, "url", value)
}

func updateDatabaseConfigValue(path, key, value string) error {
	return updateDatabaseConfigValues(path, map[string]string{key: value})
}

func updateDatabaseConfigValues(path string, values map[string]string) error {
	if err := ensurePrivateConfigPath(path); err != nil {
		return err
	}
	doc, err := readConfigNode(path)
	if err != nil {
		return err
	}
	db := ensureMapping(ensureMapping(doc.Content[0], "server"), "database")
	for key, value := range values {
		setMappingScalar(db, key, value)
	}
	return writeConfigNode(path, &doc)
}

func ensureMapping(node *yaml.Node, key string) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	if found := mappingValue(node, key); found != nil {
		return found
	}
	value := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	return value
}

func setMappingScalar(node *yaml.Node, key, value string) {
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	setMappingNode(node, key, scalar)
}

func setMappingNode(node *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			node.Content[i+1] = value
			return
		}
	}
	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func setMappingInteger(node *yaml.Node, key string, value int) {
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(value)}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			node.Content[i+1] = scalar
			return
		}
	}
	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, scalar)
}

func removeDatabaseURL(path string) error {
	data, err := readConfigFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	root := mappingValue(&doc, "server")
	db := mappingValue(root, "database")
	if db == nil {
		return nil
	}
	changed := false
	for i := 0; i+1 < len(db.Content); i += 2 {
		if db.Content[i].Value == "url" {
			db.Content = append(db.Content[:i], db.Content[i+2:]...)
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	return writeMigratedConfigNode(path, &doc)
}

func warnDatabaseEnvironmentIgnored(saved DatabaseConfig) {
	if strings.TrimSpace(saved.URL) != "" {
		ignored := make([]string, 0, 9)
		for _, name := range []string{"DATABASE_URL", "DATABASE_DRIVER", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN"} {
			if strings.TrimSpace(os.Getenv(name)) != "" {
				ignored = append(ignored, name)
			}
		}
		if len(ignored) > 0 {
			log.Printf("Warning: saved db.url takes precedence; ignored database variables: %s", strings.Join(ignored, ", "))
		}
		return
	}
	for _, item := range []struct{ name, saved, key string }{
		{"DB_TYPE", saved.Driver, "driver"}, {"DATABASE_DRIVER", saved.Driver, "driver"},
		{"DB_HOST", saved.Host, "host"}, {"DB_PORT", saved.Port, "port"}, {"DB_NAME", saved.Name, "name"},
		{"DB_USER", saved.Username, "username"}, {"DB_PASSWORD", saved.Password, "password"}, {"DB_TOKEN", saved.Token, "token"},
	} {
		value := strings.TrimSpace(os.Getenv(item.name))
		if value == "" {
			continue
		}
		matches := value == item.saved
		if item.name == "DB_TYPE" || item.name == "DATABASE_DRIVER" {
			matches = normalizeDriver(value) == normalizeDriver(item.saved)
		}
		if !matches {
			log.Printf("Warning: %s ignored because db.%s is already configured", item.name, item.key)
		}
	}
}

// findAvailablePort finds an available port in the 64xxx range
func findAvailablePort() int {
	return defaultServerPort(paths.IsContainer())
}

func findAvailableHostPort() int {
	for i := 0; i < 1000; i++ {
		port := 64000 + rand.Intn(1000)
		if isPortAvailable(port) {
			return port
		}
	}
	for port := 64000; port <= 64999; port++ {
		if isPortAvailable(port) {
			return port
		}
	}
	return 0
}

func defaultServerPort(applicationContainer bool) int {
	if applicationContainer {
		return 80
	}
	return findAvailableHostPort()
}

// isPortAvailable checks if a port is available
func isPortAvailable(port int) bool {
	address := fmt.Sprintf(":%d", port)
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return false
	}
	return listener.Close() == nil
}
