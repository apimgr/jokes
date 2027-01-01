package app

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/backup"
	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/common/display"
	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/apimgr/jokes/src/common/terminal"
	"github.com/apimgr/jokes/src/common/units"
	commonversion "github.com/apimgr/jokes/src/common/version"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/geoip"
	graphqlapi "github.com/apimgr/jokes/src/graphql"
	"github.com/apimgr/jokes/src/ipblock"
	appLogs "github.com/apimgr/jokes/src/logs"
	"github.com/apimgr/jokes/src/metrics"
	appmode "github.com/apimgr/jokes/src/mode"
	"github.com/apimgr/jokes/src/overlay"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/publicip"
	"github.com/apimgr/jokes/src/scheduler"
	"github.com/apimgr/jokes/src/server"
	serverbanner "github.com/apimgr/jokes/src/server/banner"
	handlers "github.com/apimgr/jokes/src/server/handler"
	models "github.com/apimgr/jokes/src/server/model"
	routes "github.com/apimgr/jokes/src/server/route"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/ssl"
	"github.com/apimgr/jokes/src/svcmgr"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/apimgr/jokes/src/token"
	updateclient "github.com/apimgr/jokes/src/update"
	"github.com/apimgr/jokes/src/vulndb"
	"github.com/go-chi/chi/v5"
	"golang.org/x/term"
)

type BuildInfo struct {
	ProjectName  string
	Version      string
	CommitID     string
	BuildDate    string
	BuildEpoch   string
	OfficialSite string
}

type RuntimeOptions struct {
	Listener       net.Listener
	OnReady        func(string)
	ServiceContext context.Context
	// SkipPrivilegeDrop is reserved for embedded test harnesses.
	SkipPrivilegeDrop bool
	// SkipInitialDataUpdates is reserved for embedded test harnesses.
	SkipInitialDataUpdates bool
}

var (
	ProjectName           = "jokes"
	Version               = "dev"
	CommitID              = "N/A"
	BuildDate             = "N/A"
	BuildEpoch            = "0"
	OfficialSite          = ""
	updateClientFactory   = updateclient.NewClient
	auditWriter           *auditlog.Writer
	backupVolumeCapacity  = backup.VolumeCapacity
	backupVolumeAvailable = backup.VolumeAvailable
)

func effectiveVersion() string {
	return commonversion.Effective(Version, CommitID, "dev")
}

func currentConfig() *config.ServerConfig {
	if current := runtimeConfig.Load(); current != nil {
		return current
	}
	return cfg
}

func resolveDebugEnabled(flagValue, flagSet bool, mode, environmentValue string, environmentSet bool) bool {
	enabled := mode == "debug"
	if environmentSet {
		enabled = config.ParseBoolOrDefault("DEBUG", environmentValue, enabled)
	}
	if flagSet {
		enabled = flagValue
	}
	return enabled
}

func startTokenUsageFlusher(manager *token.Manager) func(context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := manager.FlushUsage(context.Background()); err != nil {
					log.Printf("WARN token usage flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
				}
			}
		}
	}()
	return func(flushContext context.Context) error {
		cancel()
		<-done
		return manager.FlushUsage(flushContext)
	}
}

func applyWebSEOConfig(configuration *config.ServerConfig) {
	if configuration == nil {
		return
	}
	server.SetDefaultTheme(configuration.Web.UI.Theme)
	i18n.SetDefaultLanguage(configuration.Server.I18n.DefaultLanguage)
	server.SetRuntimeStyleSettings(server.RuntimeStyleSettings{
		Position:        configuration.Server.Notifications.WebUI.Position,
		Accent:          configuration.Web.UI.Accent,
		ToastDuration:   configuration.Server.Notifications.WebUI.Duration,
		WarningDuration: configuration.Server.Notifications.WebUI.WarningDuration,
	})
	brand := configuration.Server.Branding
	if brand.Title == "" {
		brand.Title = configuration.Server.Title
	}
	if brand.Description == "" {
		brand.Description = configuration.Server.Description
	}
	server.SetSEOConfig(configuration.Server.SEO, brand)
	server.SetBrandingAssetDir(filepath.Join(paths.GetDataDir(), "assets"))
	favicon := brand.Favicon
	if favicon == "" {
		favicon = configuration.Web.Favicon
	}
	server.SetFaviconSource(favicon, filepath.Join(paths.GetDataDir(), "assets"), filepath.Join(paths.GetCacheDir(), "branding"))
}

func healthDegradedReasonsFor(configuration *config.ServerConfig) []string {
	if configuration == nil {
		return nil
	}
	var reasons []string
	if configuration.SecretsUnreadable {
		reasons = append(reasons, "secrets_unreadable")
	} else if !validOperatorTokenFormat(configuration.Server.Token) {
		reasons = append(reasons, "server_token_invalid")
	}
	return reasons
}

func validOperatorTokenFormat(value string) bool {
	if len(value) != 36 || !strings.HasPrefix(value, "adm_") {
		return false
	}
	for _, character := range value[4:] {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') {
			return false
		}
	}
	return true
}

func configureLLMSDiscovery(settings config.LLMSConfig) {
	sections := make([]server.LLMSSection, 0, len(settings.CustomSections))
	for _, section := range settings.CustomSections {
		sections = append(sections, server.LLMSSection{Title: section.Title, Content: section.Content})
	}
	server.SetLLMSConfig(settings.IncludeEndpoints, settings.IncludeSchemas, sections)
}

func configureRateLimitPolicy(configuration *config.ServerConfig) {
	if configuration == nil {
		return
	}
	limits := configuration.Server.RateLimit
	routes.SetRateLimitPolicy(routes.RateLimitPolicy{
		ReadRequests: limits.Read.Requests, ReadWindow: time.Duration(limits.Read.Window) * time.Second,
		WriteRequests: limits.Write.Requests, WriteWindow: time.Duration(limits.Write.Window) * time.Second,
		HealthRequests: limits.Health.Requests, HealthWindow: time.Duration(limits.Health.Window) * time.Second,
		StrictRequests: limits.Strict.Requests, StrictWindow: time.Duration(limits.Strict.Window) * time.Second,
		AuthFailures: limits.AuthFailures.Requests, AuthFailureWindow: time.Duration(limits.AuthFailures.Window) * time.Second,
		GlobalBurst: limits.GlobalBurst, GlobalWindow: time.Minute,
	})
}

func securityAllowlistCIDRs(configuration *config.ServerConfig) []string {
	entries := make([]string, 0, len(configuration.Server.Security.Allowlist))
	for _, entry := range configuration.Server.Security.Allowlist {
		entries = append(entries, entry.CIDR)
	}
	return entries
}

func securityAllowlistPrefixes(configuration *config.ServerConfig) []netip.Prefix {
	if configuration == nil {
		return nil
	}
	prefixes := make([]netip.Prefix, 0, len(configuration.Server.Security.Allowlist))
	for _, entry := range configuration.Server.Security.Allowlist {
		value := strings.TrimSpace(entry.CIDR)
		if prefix, err := netip.ParsePrefix(value); err == nil {
			prefixes = append(prefixes, prefix.Masked())
		} else if address, err := netip.ParseAddr(value); err == nil {
			address = address.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(address, address.BitLen()))
		}
	}
	return prefixes
}

func applyGeoIPRuntime(configuration *config.ServerConfig, manager *geoip.Manager) {
	routes.SetRateLimitAllowlist(securityAllowlistCIDRs(configuration))
	server.SetHealthGeoIP(true, manager.HealthChecks(true, time.Now()))
}

func newBlocklistRuntime(configuration *config.ServerConfig) (*BlocklistRuntime, error) {
	settings := configuration.Server.Security.Blocklists
	if settings.Action == "" {
		settings.Action = "reject"
	}
	if settings.Action != "reject" && settings.Action != "drop" {
		return nil, fmt.Errorf("security.blocklists.action must be reject or drop")
	}
	sources := make([]BlocklistSource, 0, len(settings.ExtraSources))
	seen := map[string]bool{}
	for _, source := range settings.ExtraSources {
		if !validRuntimeBlocklistID(source.ID) || seen[source.ID] {
			return nil, fmt.Errorf("security.blocklists has invalid or duplicate source id %q", source.ID)
		}
		seen[source.ID] = true
		if source.Type != "ip" && source.Type != "domain" {
			return nil, fmt.Errorf("security.blocklists source %q type must be ip or domain", source.ID)
		}
		parsedURL, parseErr := url.Parse(strings.TrimSpace(source.URL))
		if parseErr != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.User != nil {
			return nil, fmt.Errorf("security.blocklists source %q requires an HTTPS URL without userinfo", source.ID)
		}
		enabled := source.Enabled == nil || *source.Enabled
		sources = append(sources, BlocklistSource{ID: source.ID, Type: source.Type, URL: source.URL, Enabled: enabled})
	}
	trusted := make([]netip.Prefix, 0, len(configuration.Server.TrustedProxies.Additional))
	for _, value := range configuration.Server.TrustedProxies.Additional {
		if prefix, err := netip.ParsePrefix(strings.TrimSpace(value)); err == nil {
			trusted = append(trusted, prefix.Masked())
		} else if address, err := netip.ParseAddr(strings.TrimSpace(value)); err == nil {
			trusted = append(trusted, netip.PrefixFrom(address, address.BitLen()))
		}
	}
	return NewBlocklistRuntime(BlocklistRuntimeConfig{
		Enabled: settings.Enabled, AutoUpdate: settings.AutoUpdate,
		Action: settings.Action, RejectMessage: settings.RejectMessage, LogBlocked: settings.LogBlocked,
		Allowlist:    securityAllowlistPrefixes(configuration),
		ExtraSources: sources,
	}, paths.GetDataDir(), trusted)
}

func newVulnerabilityData(configuration *config.ServerConfig) *vulndb.Manager {
	return vulndb.New(vulndb.VulnerabilityDBConfig{
		NVDSource: configuration.Data.CVE.Source,
		TrivyOn:   configuration.Data.Trivy.Enabled, TrivyImage: configuration.Data.Trivy.Source,
	}, paths.GetSecurityDir())
}

func applyDataHealth(blocklists *BlocklistRuntime, vulnerabilityData *vulndb.Manager) {
	statuses := make(map[string]string)
	order := make([]string, 0)
	if blocklists != nil {
		order = append(order, blocklists.CheckOrder()...)
	}
	if blocklists != nil {
		for key, health := range blocklists.Checks() {
			status := health.Status
			if status == "healthy" {
				status = "ok"
			}
			statuses[key] = status
		}
	}
	if vulnerabilityData != nil {
		for key, status := range vulnerabilityData.Checks(time.Now()) {
			statuses[key] = status
		}
		order = append(order, vulnerabilityData.CheckOrder()...)
	}
	server.SetHealthDatasetsOrdered(statuses, order)
}

func warmDerivedCache(ctx context.Context, store cache.ValueStore, blocklists *BlocklistRuntime, geoIPManager *geoip.Manager) error {
	if store == nil {
		return errors.New("cache value store is unavailable")
	}
	return errors.Join(
		store.Set(ctx, "security:blocklist", blocklists.CacheSnapshot(), time.Hour),
		store.Set(ctx, "geoip:info", geoIPManager.GetDatabaseInfo(), 7*24*time.Hour),
	)
}

func tlsManagerConfig(configuration *config.ServerConfig, certificatePath string, listenerPorts config.ListenerPorts) ssl.TLSManagerConfig {
	return ssl.TLSManagerConfig{
		Enabled:             configuration.Server.SSL.Enabled || listenerPorts.HTTPS != "",
		CertPath:            certificatePath,
		Cert:                configuration.Server.SSL.Cert,
		Key:                 configuration.Server.SSL.Key,
		MinVersion:          configuration.Server.SSL.MinVersion,
		FQDN:                configuration.Server.FQDN,
		CustomDomainAllowed: server.IsCustomDomainAccepted,
		LetsEncrypt: ssl.LetsEncryptConfig{
			Enabled:        configuration.Server.SSL.LetsEncrypt.Enabled,
			Email:          configuration.Server.SSL.LetsEncrypt.Email,
			Challenge:      configuration.Server.SSL.LetsEncrypt.Challenge,
			Staging:        configuration.Server.SSL.LetsEncrypt.Staging,
			DNSProvider:    configuration.Server.SSL.LetsEncrypt.DNSProvider,
			DNSCredentials: configuration.Server.SSL.LetsEncrypt.DNSCredentials,
		},
	}
}

func buildEpoch() int64 {
	epoch, err := strconv.ParseInt(BuildEpoch, 10, 64)
	if err != nil {
		return 0
	}
	return epoch
}

func init() {
	if epoch := buildEpoch(); epoch > 0 {
		BuildDate = time.Unix(epoch, 0).UTC().Format("2006-01-02T15:04:05Z")
	}
}

var (
	showHelp          bool
	showVersion       bool
	showStatus        bool
	dataDir           string
	configDir         string
	cacheDir          string
	backupDir         string
	listenAddr        string
	baseURL           string
	logDir            string
	pidFile           string
	port              string
	serviceCmd        string
	maintenanceCmd    string
	modeFlag          string
	updateCmd         string
	shellCmd          string
	debugFlag         bool
	debugFlagSet      bool
	daemonFlag        bool
	includeBackupData bool
	includeBackupSSL  bool
	colorFlag         string
	langFlag          string
	cfg               *config.ServerConfig
	runtimeConfig     atomic.Pointer[config.ServerConfig]
	startedElevated   bool
)

const (
	signalActionShutdown = iota
	signalActionReopenLogs
	signalActionDumpStatus
)

var activeLogOutputs atomic.Pointer[appLogs.Outputs]

var restartRequiredState = struct {
	sync.Mutex
	baseline *restartRequiredConfig
	settings map[string]struct{}
}{settings: make(map[string]struct{})}

type restartRequiredConfig struct {
	mode      string
	port      string
	address   string
	daemonize bool
	pidFile   bool
	configDir string
	dataDir   string
	cacheDir  string
	logDir    string
	backupDir string
	ssl       config.SSLConfig
	database  config.DatabaseConfig
}

func restartRequiredSnapshot(configuration *config.ServerConfig) restartRequiredConfig {
	ssl := configuration.Server.SSL
	ssl.LetsEncrypt = config.LetsEncryptConfig{}
	return restartRequiredConfig{
		mode: configuration.Server.Mode,
		port: configuration.Server.Port, address: configuration.Server.Address,
		daemonize: configuration.Server.Daemonize, pidFile: configuration.Server.PIDFile,
		configDir: configuration.ConfigDir.Dir, dataDir: configuration.Data.Dir,
		cacheDir: configuration.Server.Cache.Dir, logDir: configuration.Server.Logs.Dir,
		backupDir: configuration.Server.Backup.Dir,
		ssl:       ssl, database: configuration.Server.Database,
	}
}

func setRestartRequiredBaseline(configuration *config.ServerConfig) {
	if configuration == nil {
		return
	}
	restartRequiredState.Lock()
	baseline := restartRequiredSnapshot(configuration)
	restartRequiredState.baseline = &baseline
	restartRequiredState.settings = make(map[string]struct{})
	restartRequiredState.Unlock()
}

func retainRestartRequiredSettings(previous, next *config.ServerConfig) []string {
	if previous == nil || next == nil {
		return nil
	}
	restartRequiredState.Lock()
	defer restartRequiredState.Unlock()
	if restartRequiredState.baseline == nil {
		baseline := restartRequiredSnapshot(previous)
		restartRequiredState.baseline = &baseline
	}
	baseline := *restartRequiredState.baseline
	wanted := restartRequiredSnapshot(next)
	active := restartRequiredSnapshot(previous)
	pending := make(map[string]struct{})
	if wanted.mode != baseline.mode {
		pending["server.mode"] = struct{}{}
	}
	if wanted.port != baseline.port {
		pending["server.port"] = struct{}{}
	}
	if wanted.address != baseline.address {
		pending["server.address"] = struct{}{}
	}
	if wanted.daemonize != baseline.daemonize {
		pending["server.daemonize"] = struct{}{}
	}
	if wanted.pidFile != baseline.pidFile {
		pending["server.pid_file"] = struct{}{}
	}
	if wanted.configDir != baseline.configDir {
		pending["config.dir"] = struct{}{}
	}
	if wanted.dataDir != baseline.dataDir {
		pending["data.dir"] = struct{}{}
	}
	if wanted.cacheDir != baseline.cacheDir {
		pending["cache.dir"] = struct{}{}
	}
	if wanted.logDir != baseline.logDir {
		pending["logging.dir"] = struct{}{}
	}
	if wanted.backupDir != baseline.backupDir {
		pending["backup.dir"] = struct{}{}
	}
	if !reflect.DeepEqual(wanted.ssl, baseline.ssl) {
		for _, field := range []string{"enabled", "cert", "key", "min_version"} {
			if sslRestartFieldChanged(wanted.ssl, baseline.ssl, field) {
				pending["server.ssl."+field] = struct{}{}
			}
		}
	}
	if !reflect.DeepEqual(wanted.database, baseline.database) {
		pending["server.database"] = struct{}{}
	}

	next.Server.Mode = active.mode
	next.Server.Port = active.port
	next.Server.Address = active.address
	next.Server.Daemonize = active.daemonize
	next.Server.PIDFile = active.pidFile
	next.ConfigDir.Dir = active.configDir
	next.Data.Dir = active.dataDir
	next.Server.Cache.Dir = active.cacheDir
	next.Server.Logs.Dir = active.logDir
	next.Server.Backup.Dir = active.backupDir
	next.Server.SSL.Enabled = active.ssl.Enabled
	next.Server.SSL.Cert = active.ssl.Cert
	next.Server.SSL.Key = active.ssl.Key
	next.Server.SSL.MinVersion = active.ssl.MinVersion
	next.Server.Database = active.database

	changed := len(pending) != len(restartRequiredState.settings)
	if !changed {
		for setting := range pending {
			if _, exists := restartRequiredState.settings[setting]; !exists {
				changed = true
				break
			}
		}
	}
	restartRequiredState.settings = pending
	if !changed {
		return nil
	}
	settings := make([]string, 0, len(pending))
	for setting := range pending {
		settings = append(settings, setting)
	}
	sort.Strings(settings)
	return settings
}

func sslRestartFieldChanged(wanted, baseline config.SSLConfig, field string) bool {
	switch field {
	case "enabled":
		return wanted.Enabled != baseline.Enabled
	case "cert":
		return wanted.Cert != baseline.Cert
	case "key":
		return wanted.Key != baseline.Key
	case "min_version":
		return wanted.MinVersion != baseline.MinVersion
	default:
		return false
	}
}

func restartRequiredSettings() []string {
	restartRequiredState.Lock()
	defer restartRequiredState.Unlock()
	settings := make([]string, 0, len(restartRequiredState.settings))
	for setting := range restartRequiredState.settings {
		settings = append(settings, setting)
	}
	sort.Strings(settings)
	return settings
}

func init() {
	flag.BoolVar(&showHelp, "help", false, "Show help")
	flag.BoolVar(&showHelp, "h", false, "Show help")
	flag.BoolVar(&showVersion, "version", false, "Show version")
	flag.BoolVar(&showVersion, "v", false, "Show version")
	flag.BoolVar(&showStatus, "status", false, "Show status and health, exit with code")
	flag.BoolVar(&daemonFlag, "daemon", false, "Run as daemon (detach from terminal)")
	flag.StringVar(&dataDir, "data", "", "Set data dir")
	flag.StringVar(&configDir, "config", "", "Set the config dir")
	flag.StringVar(&cacheDir, "cache", "", "Set cache directory")
	flag.StringVar(&backupDir, "backup", "", "Set backup directory")
	flag.StringVar(&listenAddr, "address", "", "Set listen address")
	flag.StringVar(&baseURL, "baseurl", "", "Set URL path prefix")
	flag.StringVar(&logDir, "log", "", "Set the log directory")
	flag.StringVar(&pidFile, "pid", "", "Set the PID file path")
	flag.StringVar(&port, "port", "", "Set the port or HTTP,HTTPS port pair")
	flag.StringVar(&serviceCmd, "service", "", "Service command: start, stop, restart, reload, --install, --uninstall, --disable, --help")
	flag.StringVar(&maintenanceCmd, "maintenance", "", "Maintenance command: backup, restore, update, mode, setup, config, pgp, security, secret, token, data, compliance, scheduler, email, tor [args]")
	flag.StringVar(&modeFlag, "mode", "", "Application mode: production, development, debug")
	flag.BoolVar(&debugFlag, "debug", false, "Enable debug logging")
	flag.StringVar(&colorFlag, "color", "auto", "Color output: auto, on, off (any truthy/falsey value)")
	flag.StringVar(&langFlag, "lang", "auto", "Output language: auto, en, es, fr, ar, de, it")
	flag.StringVar(&updateCmd, "update", "", "Update commands: check, yes, branch {stable|beta|devel}")
	flag.StringVar(&shellCmd, "shell", "", "Shell integration: completions, init, --help")
}

func Main(info BuildInfo, runtimeOptions ...RuntimeOptions) {
	clearConsoleOutputError()
	originalLogOutput := log.Writer()
	setSynchronizedLogOutput(consoleWriter(originalLogOutput))
	var runtimeOption RuntimeOptions
	if len(runtimeOptions) > 0 {
		runtimeOption = runtimeOptions[0]
	}
	ProjectName = info.ProjectName
	Version = info.Version
	CommitID = info.CommitID
	BuildEpoch = info.BuildEpoch
	BuildDate = info.BuildDate
	OfficialSite = info.OfficialSite
	if runtimeOption.ServiceContext == nil {
		handled, serviceErr := svcmgr.RunWindowsService(func(ctx context.Context) {
			paths.LockSystemModeForService()
			Main(info, RuntimeOptions{ServiceContext: ctx})
		})
		if handled {
			if serviceErr != nil {
				log.Printf("ERROR Windows service failed: %v", serviceErr)
				os.Exit(1)
			}
			return
		}
	}
	includeBackupData = false
	includeBackupSSL = false
	filteredArgs, backupModifierArgs := extractBackupModifierFlags(os.Args[1:])
	os.Args = append(os.Args[:1], filteredArgs...)
	for _, modifier := range backupModifierArgs {
		if modifier == "--include-data" {
			includeBackupData = true
		}
		if modifier == "--include-ssl" {
			includeBackupSSL = true
		}
	}
	if epoch := buildEpoch(); epoch > 0 {
		BuildDate = time.Unix(epoch, 0).UTC().Format("2006-01-02T15:04:05Z")
	}
	ignoreReloadSignal()
	paths.LockSystemMode()
	startedElevated = paths.IsElevated()
	if command, ok := commandHelp(os.Args[1:], "shell", "service", "maintenance", "update"); ok {
		printCommandHelp(command)
		exitAfterConsoleOutput(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "help" {
		printHelp()
		exitAfterConsoleOutput(0)
	}
	normalizeOptionalUpdateArg(os.Args)
	debugFlagSet = false
	flag.CommandLine.Init(binaryName(), flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	if err := validateLongFlagForms(flag.CommandLine, os.Args[1:]); err != nil {
		exitWithUsagef("%s", err)
	}
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printHelp()
			exitAfterConsoleOutput(0)
		}
		exitWithUsagef("%s", strings.TrimSpace(err.Error()))
	}
	flag.Visit(func(value *flag.Flag) {
		if value.Name == "debug" {
			debugFlagSet = true
		}
	})
	setServerLanguage(langFlag, "")
	if err := applyPathOverrides(); err != nil {
		exitWithErrorf("invalid filesystem path override: %v", err)
	}
	if !strings.EqualFold(strings.TrimSpace(colorFlag), "auto") {
		if _, err := config.ParseBool(colorFlag, false); err != nil {
			_, _ = consoleFprintf(os.Stderr, "invalid --color value %q; choose auto, on, or off\n", colorFlag)
			os.Exit(2)
		}
	}
	if debugFlag {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		if err := os.Setenv("DEBUG", "1"); err != nil {
			exitWithErrorf("set DEBUG: %v", err)
		}
	}
	// Handle --help
	if showHelp {
		printHelp()
		exitAfterConsoleOutput(0)
	}

	// Handle --version
	if showVersion {
		_, _ = consolePrintf("%s %s (%s)\nBuilt: %s\nGo: %s\nOS/Arch: %s/%s\n", binaryName(), effectiveVersion(), CommitID, BuildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		exitAfterConsoleOutput(0)
	}
	// Handle --status
	if showStatus {
		exitAfterConsoleOutput(checkStatus())
	}

	// Handle --update
	if updateCmd != "" {
		commandParts := append([]string{updateCmd}, flag.Args()...)
		if err := prepareCLICommandPrivileges("update", commandParts[1:], runtimeOption.SkipPrivilegeDrop); err != nil {
			exitWithErrorf("prepare update command service account: %v", err)
		}
		handleUpdateCommand(strings.Join(commandParts, " "))
		exitAfterConsoleOutput(0)
	}
	if shellCmd != "" {
		handleShellCommand(append([]string{shellCmd}, flag.Args()...))
		exitAfterConsoleOutput(0)
	}

	// Handle --service
	if serviceCmd != "" {
		handleServiceCommand(serviceCmd)
		exitAfterConsoleOutput(0)
	}

	// Handle --maintenance
	if maintenanceCmd != "" {
		maintenanceArgs := append(flag.Args(), backupModifierArgs...)
		if err := prepareCLICommandPrivileges(maintenanceCmd, maintenanceArgs, runtimeOption.SkipPrivilegeDrop); err != nil {
			exitWithErrorf("prepare maintenance command service account: %v", err)
		}
		handleMaintenanceCommand(maintenanceCmd, maintenanceArgs)
		exitAfterConsoleOutput(0)
	}
	startupLock, lockErr := acquireStartupInstanceLock(paths.GetConfigDir())
	if lockErr != nil {
		exitWithErrorf("acquire startup instance lock: %v", lockErr)
	}
	defer func() {
		if err := startupLock.close(); err != nil {
			log.Printf("WARN release startup instance lock failed: %v", err)
		}
	}()
	startupPathEnvironment := captureStartupPathEnvironment()
	if err := config.PrepareStartupConfigRead(); err != nil {
		exitWithConfigError("secure configuration paths", err)
	}
	startupSettings := config.ReadStartupSettings()
	if err := applyStartupPathOverrides(startupSettings); err != nil {
		exitWithConfigError("apply configuration directory settings", err)
	}
	if runtime.GOOS != "windows" && !paths.IsContainer() {
		if pidPath := paths.GetPIDFilePath(); pidPath != "" {
			running, _, checkErr := paths.CheckPIDFile(pidPath)
			if checkErr != nil {
				exitWithErrorf("check existing server before startup reset: %v", checkErr)
			}
			if running {
				exitWithErrorf("another server instance is running; startup reset was not attempted")
			}
		}
	}
	firstRun, firstRunErr := detectFirstRun()
	if firstRunErr != nil {
		exitWithConfigError("detect first server run", firstRunErr)
	}
	recordSpecVersion := firstRun
	if AppReset || AppResetFloor != "" {
		resetCompleted, err := runAppReset(startupLock)
		if err != nil {
			exitWithConfigError("startup reset", err)
		}
		recordSpecVersion = recordSpecVersion || resetCompleted
		if err := config.PrepareStartupConfigRead(); err != nil {
			exitWithConfigError("secure configuration paths after startup reset", err)
		}
		startupSettings = config.ReadStartupSettings()
		if err := applyStartupPathOverrides(startupSettings); err != nil {
			exitWithConfigError("reapply configuration directory settings after startup reset", err)
		}
		if resetCompleted {
			restoreStartupPathEnvironment(startupPathEnvironment)
			if err := applyStartupPathOverrides(startupSettings); err != nil {
				exitWithConfigError("apply reset configuration directory settings", err)
			}
		}
	}
	if err := prepareEarlyPrivateDirectories(); err != nil {
		exitWithConfigError("secure private directories", err)
	}
	var importedDNSUpdateTSIG *ssl.DNSUpdateTSIGFileValues
	if startupSettings.DNSUpdateTSIGFile != "" {
		keyFilePath, pathErr := resolveDNSUpdateTSIGFilePath(paths.GetConfigDir(), startupSettings.DNSUpdateTSIGFile)
		if pathErr != nil {
			log.Printf("ERROR DNSUPDATE_TSIG_FILE %q: invalid path", startupSettings.DNSUpdateTSIGFile)
		} else {
			values, readErr := ssl.ReadDNSUpdateTSIGFile(keyFilePath)
			if readErr != nil {
				log.Printf("ERROR %s", ssl.DNSUpdateTSIGFileError(keyFilePath, readErr))
			} else {
				if values.GroupOrOtherReadable {
					log.Printf("WARN DNSUPDATE_TSIG_FILE %q is readable by group or others", keyFilePath)
				}
				importedDNSUpdateTSIG = &values
			}
		}
	}
	if startedElevated && startupSettings.AuditGroup != "" {
		if _, groupErr := user.LookupGroup(startupSettings.AuditGroup); groupErr != nil {
			log.Printf("WARN unknown audit reader group %q; audit group access is disabled", startupSettings.AuditGroup)
			startupSettings.AuditGroup = ""
		}
	}
	if startedElevated {
		setupErr := runRootStartupSetup(func() error {
			return applyStagedStartupUpdate(startupSettings.Branch, filepath.Join(paths.GetLogDir(), startupSettings.AuditFile))
		}, func() error {
			if runtimeOption.SkipPrivilegeDrop {
				return nil
			}
			if err := svcmgr.PrepareRuntime(runtimeDirectories(), paths.GetBackupDir(), paths.GetDataDir()); err != nil {
				return err
			}
			return prepareAuditPermissions(paths.GetLogDir(), filepath.Join(paths.GetLogDir(), startupSettings.AuditFile), startupSettings.AuditGroup, true, paths.GetInternalName())
		})
		if setupErr != nil {
			if errors.Is(setupErr, svcmgr.ErrNoServiceAccountTools) {
				exitWithErrorCodef(69, "prepare service account and directories: %v", setupErr)
			}
			exitWithErrorf("prepare service account and directories: %v", setupErr)
		}
	} else {
		if err := recoverPendingUserUpdate(filepath.Join(paths.GetLogDir(), startupSettings.AuditFile)); err != nil {
			exitWithErrorf("recover pending update: %v", err)
		}
		if err := ensureRuntimeDirectories(); err != nil {
			exitWithErrorf("create application directories: %v", err)
		}
	}
	if runtimeOption.ServiceContext == nil && !paths.IsContainer() && !svcmgr.IsManagedInvocation() {
		if daemonFlag || startupSettings.Daemonize {
			pid, started, daemonErr := svcmgr.StartDaemon()
			if daemonErr != nil {
				exitWithErrorf("start daemon: %v", daemonErr)
			}
			if started {
				_, _ = consolePrintf("%s\n", i18n.TranslateFormat(activeServerLanguage, "server_cli.daemon_started", map[string]string{"pid": strconv.Itoa(pid)}))
				os.Exit(0)
			}
		}
	}
	updateAttempt := ""
	if candidate := updateclient.UpdateAttempt(); candidate != "" {
		if executable, err := os.Executable(); err == nil {
			if resolved, err := filepath.EvalSymlinks(executable); err == nil {
				_, attempted, exists, pendingErr := updateclient.PendingVersions(resolved)
				if pendingErr == nil && exists && attempted == candidate && effectiveVersion() == candidate {
					updateAttempt = candidate
				}
			}
		}
	}
	var updateReadyTimer *time.Timer
	if updateAttempt != "" {
		updateReadyTimer = time.AfterFunc(60*time.Second, func() {
			log.Printf("ERROR update candidate did not reach readiness version=%s", updateAttempt)
			os.Exit(1)
		})
	}
	startupPort := port
	if startupPort == "" {
		startupPort = strings.TrimSpace(os.Getenv("PORT"))
	}
	if startupPort == "" {
		startupPort = startupSettings.Port
	}
	if _, err := config.ParsePorts(startupPort); err != nil {
		exitWithErrorf("invalid startup server.port: %v", err)
	}
	parsedStartupPorts, _ := config.ParsePorts(startupPort)
	startupPort = parsedStartupPorts.HTTP
	if parsedStartupPorts.HTTPS != "" {
		startupPort += "," + parsedStartupPorts.HTTPS
	}
	startupAddress := listenAddr
	if startupAddress == "" {
		startupAddress = strings.TrimSpace(os.Getenv("LISTEN"))
	}
	if startupAddress == "" {
		startupAddress = startupSettings.Address
	}
	startupAddress, addressErr := normalizeStartupListenAddress(startupAddress)
	if addressErr != nil {
		exitWithErrorf("invalid startup server.address: %v", addressErr)
	}
	if startupAddress == "::" && !supportsIPv6Listener() {
		startupAddress = "0.0.0.0"
		log.Printf("WARN IPv6 listeners are unavailable; using IPv4 wildcard address")
	}
	listenAddr = startupAddress
	privilegedByPort, bindErr := bindStartupPrivilegedPorts(startupAddress, startupPort, startedElevated)
	if bindErr != nil {
		exitWithErrorf("bind privileged listener: %v", bindErr)
	}
	if startedElevated && !runtimeOption.SkipPrivilegeDrop {
		if err := svcmgr.DropPrivileges(paths.GetDataDir()); err != nil {
			exitWithErrorf("drop privileges: %v", err)
		}
		if (runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "freebsd") && os.Geteuid() == 0 {
			exitWithErrorf("drop privileges: effective UID remains root")
		}
		log.Printf("INFO privileges dropped to service account %s", paths.GetInternalName())
		if err := svcmgr.VerifyRuntimeWritable(runtimeDirectories()); err != nil {
			exitWithErrorf("runtime directory is not writable: %v", err)
		}
		if err := svcmgr.VerifyBackupWritable(paths.GetBackupDir()); err != nil {
			log.Printf("ERROR %v", err)
		}
	}
	startupLogMode := os.FileMode(0o640)
	if startupSettings.AuditGroup != "" {
		startupLogMode = 0o600
	}
	startupLogFile, logErr := os.OpenFile(filepath.Join(paths.GetLogDir(), "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, startupLogMode)
	if logErr != nil {
		exitWithErrorf("open startup log: %v", logErr)
	}
	if err := startupLogFile.Chmod(startupLogMode); err != nil {
		_ = startupLogFile.Close()
		exitWithErrorf("secure startup log: %v", err)
	}
	setSynchronizedLogOutput(io.MultiWriter(consoleWriter(originalLogOutput), startupLogFile))
	log.SetFlags(log.LstdFlags)
	log.Printf("INFO Server starting, version %s", effectiveVersion())
	pidFilePath := paths.GetPIDFilePath()
	pidFileCreated := false
	if startupSettings.PIDFile && runtime.GOOS != "windows" && !paths.IsContainer() && pidFilePath != "" {
		if err := paths.WritePIDFile(pidFilePath); err != nil {
			if errors.Is(err, paths.ErrAlreadyRunning) {
				exitWithErrorf("%v", err)
			}
			log.Printf("WARN PID file unavailable: %v", err)
		} else {
			pidFileCreated = true
			log.Printf("INFO PID file created path=%q", pidFilePath)
		}
	}
	removePIDFile := func() {
		if !pidFileCreated {
			return
		}
		if err := paths.RemovePIDFile(pidFilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("WARN remove PID file failed: %v", err)
		}
		pidFileCreated = false
	}

	if dataDir == "" {
		dataDir = os.Getenv("DATA_DIR")
	}

	// Load configuration
	var err error
	cfg, err = config.LoadConfigWithStartupPort(startupPort)
	if err != nil {
		exitWithConfigError("Failed to load configuration", err)
	}
	if recordSpecVersion {
		cfg.Server.SpecVersion = effectiveSpecVersion()
		if saveErr := config.SaveConfig(cfg); saveErr != nil {
			exitWithConfigError("record application specification version", saveErr)
		}
	}
	var importedDNSUpdateTSIGKeys []string
	if importedDNSUpdateTSIG != nil {
		importedDNSUpdateTSIGKeys = applyDNSUpdateTSIGFileValues(cfg, *importedDNSUpdateTSIG)
		if len(importedDNSUpdateTSIGKeys) > 0 {
			if saveErr := config.SaveConfig(cfg); saveErr != nil {
				log.Printf("ERROR could not persist DNSUPDATE_TSIG_FILE settings keys=%q", importedDNSUpdateTSIGKeys)
				importedDNSUpdateTSIGKeys = nil
			}
		}
	}
	if !startedElevated && strings.TrimSpace(cfg.Server.Logs.Effective("audit").Group) != "" {
		log.Printf("WARN log.audit.group is ignored in user mode")
	}
	if startedElevated {
		cfg.Server.Logs.Audit.Group = startupSettings.AuditGroup
	}
	cfg.Server.Port = startupPort
	cfg.Server.Address = startupAddress
	cfg.Server.Daemonize = startupSettings.Daemonize
	cfg.Server.PIDFile = startupSettings.PIDFile
	setServerLanguage(langFlag, cfg.Server.Lang)
	if auditWriter != nil {
		_ = auditWriter.Close()
		auditWriter = nil
	}
	auditPolicy := cfg.Server.Logs.Effective("audit")
	var auditChainEvents chan auditlog.Verification
	var auditChainEventsDone chan struct{}
	if auditPolicy.Enabled == nil || *auditPolicy.Enabled {
		filename := auditPolicy.Filename
		if filename == "" {
			filename = "audit.log"
		}
		if filepath.Base(filename) != filename || filename == "." || filename == ".." {
			exitWithErrorf("invalid server.logs.audit.filename")
		}
		mode := os.FileMode(0o600)
		if startedElevated && startupSettings.AuditGroup != "" {
			mode = 0o640
		}
		auditChainEvents = make(chan auditlog.Verification, 1)
		var openErr error
		auditWriter, openErr = auditlog.Open(filepath.Join(paths.GetLogDir(), filename), auditlog.AuditLogOptions{
			FileMode: mode,
			OnChainBroken: func(result auditlog.Verification) {
				log.Printf("CRITICAL security.audit_chain_broken file=%q line=%d reason=%s", result.File, result.Line, result.Reason)
				select {
				case auditChainEvents <- result:
				default:
				}
			},
			OnReset: func() { log.Printf("INFO audit log reset; hash chain starts at 64 zeros") },
		})
		if openErr != nil {
			exitWithErrorf("open audit log: %v", openErr)
		}
		auditChainEventsDone = make(chan struct{})
		go func() {
			defer close(auditChainEventsDone)
			for result := range auditChainEvents {
				appendAuditChainBrokenEvent(result)
			}
		}()
	}
	if auditWriter != nil {
		server.SetConsentAuditRecorder(recordConsentAuditEvent)
		server.SetRequestAuditRecorder(recordRequestSecurityAuditEvent)
	} else {
		server.SetConsentAuditRecorder(nil)
		server.SetRequestAuditRecorder(nil)
	}
	logOutputs, outputErr := appLogs.OpenOutputs(paths.GetLogDir(), cfg.Server.Logs)
	if outputErr != nil {
		exitWithErrorf("open configured logs: %v", outputErr)
	}
	logOutputs.SetRedactionSecrets(configuredLogSecrets(cfg))
	activeLogOutputs.Store(logOutputs)
	setSynchronizedLogOutput(io.MultiWriter(consoleWriter(originalLogOutput), logOutputs.ServerWriter()))
	if err := startupLogFile.Close(); err != nil {
		log.Printf("WARN close startup log failed: %v", err)
	}
	geoIPManager := geoip.New(filepath.Join(paths.GetSecurityDir(), "geoip"))
	if err := geoIPManager.OpenExisting(); err != nil {
		log.Printf("WARN GeoIP databases are incomplete; country decisions will fail open")
	}
	applyGeoIPRuntime(cfg, geoIPManager)
	blocklistRuntime, blocklistErr := newBlocklistRuntime(cfg)
	if blocklistErr != nil {
		exitWithErrorf("initialize blocklists: %v", blocklistErr)
	}
	vulnerabilityData := newVulnerabilityData(cfg)
	applyDataHealth(blocklistRuntime, vulnerabilityData)
	metricsRecorder, metricsErr := metrics.New(metrics.MetricsOptions{
		Project: ProjectName, Version: effectiveVersion(), Commit: CommitID, BuildDate: BuildDate,
		IncludeRuntime: cfg.Server.Metrics.IncludeRuntime, IncludeSystem: cfg.Server.Metrics.IncludeSystem, StartedAt: time.Now(),
		DurationBuckets: cfg.Server.Metrics.DurationBuckets, SizeBuckets: cfg.Server.Metrics.SizeBuckets,
	})
	if metricsErr != nil {
		exitWithErrorf("initialize metrics: %v", metricsErr)
	}
	logOutputs.SetSyslogDropRecorder(metricsRecorder.RemoteLogDropped.Inc)
	database.SetMetrics(metricsRecorder)
	routes.SetMetrics(metricsRecorder)
	server.SetContactBlockedMetricRecorder(metricsRecorder.RecordContactBlocked)
	if modeFlag != "" {
		normalizedMode, modeErr := config.NormalizeMode(modeFlag)
		if modeErr != nil {
			exitWithUsagef("invalid --mode value %q; choose production, development, or debug", modeFlag)
		}
		cfg.Server.Mode = normalizedMode
	}

	// Override config with CLI flags if provided
	if listenAddr != "" {
		cfg.Server.Address = listenAddr
	}
	if port != "" {
		cfg.Server.Port = port
	}
	baseURLFlagSet := false
	flag.Visit(func(value *flag.Flag) {
		if value.Name == "baseurl" {
			baseURLFlagSet = true
		}
	})
	if baseURLFlagSet {
		normalized, normalizeErr := config.NormalizeBaseURL(baseURL)
		if normalizeErr != nil {
			exitWithErrorf("invalid --baseurl: %v", normalizeErr)
		}
		cfg.Server.BaseURL = normalized
	}
	setRestartRequiredBaseline(cfg)
	runtimeConfig.Store(cfg)
	if len(importedDNSUpdateTSIGKeys) > 0 {
		recordAuditEvent("config.updated", "configuration", "info", "success", map[string]any{"changed_keys": importedDNSUpdateTSIGKeys})
	}
	swagger.SetMountedConditions(map[string]bool{
		"metric.enabled":     cfg.Server.Metrics.Enabled,
		"metric.root_alias":  cfg.Server.Metrics.RootAliasEnabled(),
		"healthz.root_alias": cfg.Healthz.RootAlias,
	})
	debugValue, debugSet := os.LookupEnv("DEBUG")
	debugEnabled := resolveDebugEnabled(debugFlag, debugFlagSet, cfg.Server.Mode, debugValue, debugSet)
	if modeErr := appmode.SetAppMode(cfg.Server.Mode); modeErr != nil {
		exitWithErrorf("invalid server.mode: %v", modeErr)
	}
	appmode.SetDebugEnabled(debugEnabled)
	configureDebugProfiling(debugEnabled, cfg.Server.Debug)
	database.SetDebugQueryLogging(debugEnabled && cfg.Server.Debug.IsQueryLoggingEnabled())
	database.SetDebugCacheLogging(debugEnabled && cfg.Server.Debug.IsCacheLoggingEnabled())
	routes.SetDebugCacheLogging(debugEnabled && cfg.Server.Debug.IsCacheLoggingEnabled())
	if cfg.Server.Logs.FollowMode {
		if debugEnabled || cfg.Server.Mode == "development" || cfg.Server.Mode == "debug" {
			cfg.Server.Logs.Level = "debug"
		} else {
			cfg.Server.Logs.Level = "info"
		}
	}
	logOutputs.SetLogLevel(cfg.Server.Logs.Level)
	if debugEnabled {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		_ = os.Setenv("DEBUG", "1")
	}
	server.ConfigureURLResolution(os.Getenv("DOMAIN"), cfg.Server.TrustedProxies.Additional, cfg.Server.Address, cfg.Server.Port)
	server.ConfigureCustomDomains(cfg.Web.CustomDomains.Enabled, cfg.Web.CustomDomains.Max)
	server.SetClientIPHeader(cfg.Server.TrustedProxies.ClientIPHeader)
	server.SetBaseURLPrefix(cfg.Server.BaseURL)
	server.SetRobotsRules(cfg.Web.Robots.Allow, cfg.Web.Robots.Deny)
	server.SetGPCJSONEnabled(cfg.Web.Headers.HonorSecGPC)
	server.SetSitemapMaxURLs(cfg.Server.SEO.Sitemap.MaxURLs)
	applyWebSEOConfig(cfg)
	server.SetDiscoveryConfig("jokes", cfg.Server.Description, server.DefaultAPIVersion, cfg.Server.RateLimit.Read.Requests, cfg.Web.APIContact, cfg.Contact.Security.Email, cfg.Web.Security.ReportURL, time.Time{})
	configureLLMSDiscovery(cfg.Web.LLMS)
	server.SetDiscoveryVersion(effectiveVersion())
	server.SetSecurityPolicy(cfg.Web.Security.Policy)
	publishPGPKey := cfg.Web.Security.PublishPGPKey == nil || *cfg.Web.Security.PublishPGPKey
	server.SetSecurityPublicKey(filepath.Join(paths.GetConfigDir(), "security", "pgp.pub.asc"), publishPGPKey)
	server.SetMCPProjectText(cfg.Server.Pages.Help.MCP)
	server.SetPageContentConfig(cfg.Server.Branding.Content, cfg.Server.Pages.Help.Content)
	server.SetAnnouncements(cfg.Web.Announcements)
	server.SetClearSiteDataSettings(cfg.Web.Headers.ClearSiteData)
	routes.SetSecurityHeaderSettings(securityHeaderSettingsFromConfig(cfg))
	server.SetBrandingIdentity(cfg.Server.Branding.Title, cfg.Server.Branding.Tagline, cfg.Server.Branding.Description)
	server.SetCCPAEnabled(cfg.Privacy.Data.Sold)
	server.SetPrivacySettings(webPrivacySettings(cfg.Privacy))
	server.SetTrackingSettings(server.TrackingSettings{Type: cfg.Server.Tracking.Type, ID: cfg.Server.Tracking.ID, URL: cfg.Server.Tracking.URL})
	server.ConfigureCLIDiscovery(cfg.CLI.BinaryDownload.Dir, cfg.Server.Update.CLIMinVersion)
	server.SetCLIBinaryDownloadRequireAuth(cfg.CLI.BinaryDownload.RequireAuth)
	poolLifetime, err := units.ParseDuration(cfg.Server.Database.Pool.MaxLifetime, units.Minute)
	if err != nil {
		exitWithErrorf("invalid database pool max_lifetime")
	}
	poolIdleTime, err := units.ParseDuration(cfg.Server.Database.Pool.MaxIdleTime, units.Minute)
	if err != nil {
		exitWithErrorf("invalid database pool max_idle_time")
	}
	pool := database.PoolConfig{
		MaxOpen: cfg.Server.Database.Pool.MaxOpen, MaxIdle: cfg.Server.Database.Pool.MaxIdle,
		MaxLifetime: poolLifetime, MaxIdleTime: poolIdleTime,
	}
	stateStore := database.NewUnavailableStore()
	var databaseReadCache *database.ReadCache
	cacheSyncContext, stopCacheSync := context.WithCancel(context.Background())
	databaseCacheSyncOnce := sync.Once{}
	if !strings.EqualFold(strings.TrimSpace(cfg.Server.Database.Driver), "sqlite") {
		cacheMaxAge, cacheAgeErr := units.ParseDuration(cfg.Server.Database.Cache.MaxAge, "")
		if cacheAgeErr != nil {
			log.Printf("WARN invalid server.database.cache.max_age; remote cache disabled")
		} else {
			readCache, cacheErr := database.OpenReadCache(cfg.Server.Database.Cache.Path, cacheMaxAge)
			if cacheErr != nil {
				log.Printf("WARN open local database read cache failed: %s", metrics.SanitizeLogMessage(cacheErr.Error()))
			} else {
				mirrorKey, keyErr := base64.StdEncoding.DecodeString(cfg.Server.Security.EncryptionKey)
				if keyErr == nil {
					keyErr = readCache.SetSecretEncryptionKey(mirrorKey)
				}
				wipeSecret(mirrorKey)
				if keyErr != nil {
					log.Printf("WARN local database mirror encryption key is unavailable")
					if closeErr := readCache.Close(); closeErr != nil {
						log.Printf("WARN close unusable local database mirror failed: %s", metrics.SanitizeLogMessage(closeErr.Error()))
					}
				} else {
					databaseReadCache = readCache
					defer func() {
						if err := databaseReadCache.Close(); err != nil {
							log.Printf("WARN close local database read cache failed: %s", metrics.SanitizeLogMessage(err.Error()))
						}
					}()
					stateStore.ConfigureReadCache(readCache)
				}
			}
		}
	}
	defer stopCacheSync()
	var rateLimitCacheMu sync.Mutex
	var rateLimitCache *cache.RedisCounter
	var dataCacheMu sync.RWMutex
	initialDataCache := cache.NewMemoryStore()
	initialDataCache.SetMetricsObserver(metricsRecorder, "derived")
	var dataCache cache.ValueStore = initialDataCache
	setDataCache := func(store cache.ValueStore) {
		if observed, ok := store.(interface {
			SetMetricsObserver(cache.MetricsObserver, string)
		}); ok {
			observed.SetMetricsObserver(metricsRecorder, "derived")
		}
		dataCacheMu.Lock()
		dataCache = store
		dataCacheMu.Unlock()
	}
	configureRateLimitCache := func(configuration *config.ServerConfig) {
		rateLimitCacheMu.Lock()
		defer rateLimitCacheMu.Unlock()
		cacheType := strings.ToLower(strings.TrimSpace(configuration.Server.Cache.Type))
		if cacheType == "redis" || cacheType == "valkey" {
			counter, counterErr := cache.NewRedisCounter(configuration.Server.Cache, paths.GetConfigDir())
			if counterErr != nil {
				log.Printf("WARN configure external rate-limit cache failed; using persistent fallback")
				routes.SetRateLimitCounter(nil)
				routes.SetRateLimitCacheConfigurationError(true)
				setDataCache(cache.NewMemoryStore())
				if rateLimitCache != nil {
					_ = rateLimitCache.Close()
					rateLimitCache = nil
				}
				return
			}
			previous := rateLimitCache
			rateLimitCache = counter
			setDataCache(counter)
			routes.SetRateLimitCounter(counter)
			if previous != nil {
				_ = previous.Close()
			}
			return
		}
		routes.SetRateLimitCounter(nil)
		setDataCache(cache.NewMemoryStore())
		if rateLimitCache != nil {
			_ = rateLimitCache.Close()
			rateLimitCache = nil
		}
	}
	warmDataCache := func(ctx context.Context) error {
		dataCacheMu.RLock()
		store := dataCache
		dataCacheMu.RUnlock()
		return warmDerivedCache(ctx, store, blocklistRuntime, geoIPManager)
	}
	warmDataCacheAndLog := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := warmDataCache(ctx); err != nil {
			log.Printf("WARN derived data cache warming failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
	}
	var tokenManager *token.Manager
	var activeEncryptionKeyText string
	flushTokenUsage := func(context.Context) error { return nil }
	var schedulerInstance *scheduler.Scheduler
	var schedulerReady atomic.Bool
	var databaseReady atomic.Bool
	var modelsReady atomic.Bool
	var healthStatsLoaded atomic.Bool
	var databaseInitMu sync.Mutex
	var healthStatsFlushMu sync.Mutex
	var degradedAlertMu sync.Mutex
	var degradedAlertAt time.Time
	var startupDatabaseDegradedMessage string
	var ipBlockManager *ipblock.Manager
	pgpDirectory := filepath.Join(paths.GetConfigDir(), "security")
	flushHealthStats := func(ctx context.Context) error {
		healthStatsFlushMu.Lock()
		defer healthStatsFlushMu.Unlock()
		total, buckets := server.HealthRequestStatsSnapshot()
		return stateStore.SaveHealthRequestStats(ctx, total, buckets)
	}
	openDatabaseCandidate := func() (*database.Store, error) {
		return openDatabaseWithPool(cfg, pool)
	}
	initializeDatabase := func(ctx context.Context) error {
		databaseInitMu.Lock()
		defer databaseInitMu.Unlock()
		if databaseReady.Load() {
			return nil
		}
		if databaseReadCache != nil {
			stateStore.ConfigureReadCache(nil)
			defer func() {
				if !databaseReady.Load() {
					stateStore.ConfigureReadCache(databaseReadCache)
				}
			}()
		}
		candidate, openErr := openDatabaseCandidate()
		if openErr != nil && databaseReadCache != nil && !strings.EqualFold(strings.TrimSpace(cfg.Server.Database.Driver), "sqlite") {
			remoteOpenErr := openErr
			previousMode, modeErr := databaseReadCache.Mode(ctx)
			if modeErr == nil && databaseReadCache.SetMode(ctx, "degraded") == nil && databaseReadCache.CanServeDegraded() {
				candidate, openErr = databaseReadCache.OpenFallbackStore(pool)
				if openErr == nil {
					openErr = candidate.MarkRemoteFallback(cfg.Server.Database.Driver)
				}
				if openErr == nil {
					candidate.ConfigureReadCache(databaseReadCache)
					message := serverTF("setup.prompts.database_degraded", map[string]string{"error": sanitizeDatabaseNotificationError(remoteOpenErr.Error())})
					startupDatabaseDegradedMessage = message
					log.Printf("ERROR %s", message)
					fmt.Fprintln(os.Stderr, "ERROR "+message)
				} else {
					if candidate != nil {
						_ = candidate.Close()
					}
					_ = databaseReadCache.SetMode(ctx, previousMode)
				}
			} else if modeErr == nil {
				_ = databaseReadCache.SetMode(ctx, previousMode)
			}
		}
		if openErr != nil {
			return fmt.Errorf("open application database: %w", openErr)
		}
		prepared, prepareErr := prepareDatabaseRuntime(ctx, candidate, stateStore, cfg, recordSpecVersion, CommitID, startupLock)
		if prepareErr != nil {
			if closeErr := candidate.Close(); closeErr != nil {
				prepareErr = errors.Join(prepareErr, fmt.Errorf("close failed database candidate: %w", closeErr))
			}
			return prepareErr
		}
		defer prepared.wipeSecrets()
		if installErr := stateStore.Install(candidate); installErr != nil {
			_ = candidate.Close()
			return fmt.Errorf("install initialized database pools: %w", installErr)
		}
		if databaseReadCache != nil {
			stateStore.ConfigureReadCache(databaseReadCache)
		}
		databaseLocality := "local"
		if stateStore.IsRemote() {
			databaseLocality = "remote"
		}
		server.SetHealthDatabase(stateStore.DriverName(), databaseLocality)
		ipBlockManager = newIPBlockManager(stateStore, cfg)
		if err := ipBlockManager.Load(ctx); err != nil {
			_ = stateStore.Uninstall()
			return fmt.Errorf("load persisted IP blocks: %w", err)
		}
		if err := cleanupIPBlocks(ctx, ipBlockManager); err != nil {
			_ = stateStore.Uninstall()
			return fmt.Errorf("clean expired IP blocks: %w", err)
		}
		if modelsReady.Load() {
			jokes := models.GetAllJokes()
			sourceIDs := make([]int, 0, len(jokes))
			for _, joke := range jokes {
				sourceIDs = append(sourceIDs, joke.ID)
			}
			publicIDs, assignErr := stateStore.AssignJokeIDs(ctx, sourceIDs)
			if assignErr != nil {
				_ = stateStore.Uninstall()
				return fmt.Errorf("assign public joke identifiers: %w", assignErr)
			}
			models.SetPublicIDs(publicIDs)
		}
		if err := probeDatabaseHandles(stateStore); err != nil {
			_ = stateStore.Uninstall()
			return fmt.Errorf("verify initialized database handles: %w", err)
		}
		if !healthStatsLoaded.Load() {
			total, buckets, statsErr := stateStore.LoadHealthRequestStats(ctx)
			if statsErr != nil {
				_ = stateStore.Uninstall()
				return fmt.Errorf("load persisted health request statistics: %w", statsErr)
			}
			if healthStatsLoaded.CompareAndSwap(false, true) {
				server.AddPersistedHealthRequestStats(total, buckets)
			}
		}
		if databaseReadCache != nil && stateStore.IsRemote() && !stateStore.IsRemoteFallback() {
			if err := databaseReadCache.SyncFrom(ctx, stateStore); err != nil {
				log.Printf("WARN initial local database cache sync failed: %s", metrics.SanitizeLogMessage(err.Error()))
			}
			stateStore.ConfigureReadCache(databaseReadCache)
		}
		activateDatabaseRuntime(stateStore, prepared, "jokes_owner_token_wnggjttn", cfg.Server.Tokens.CookieMaxAge, CommitID)
		tokenManager = prepared.tokenManager
		activeEncryptionKeyText = prepared.activeEncryptionKey
		tokenManager.SetMetrics(metricsRecorder)
		tokenManager.UpdateMetrics(ctx)
		flushTokenUsage = startTokenUsageFlusher(tokenManager)
		routes.SetIPBlockManager(ipBlockManager)
		routes.SetPersistentRateLimitCounter(database.NewRateLimitCounter(stateStore))
		configureRateLimitCache(cfg)
		warmDataCacheAndLog()
		databaseReady.Store(true)
		if databaseReadCache != nil && candidate.IsRemote() && !candidate.IsRemoteFallback() {
			databaseCacheSyncOnce.Do(func() {
				interval, parseErr := units.ParseDuration(cfg.Server.Database.Cache.SyncInterval, "")
				if parseErr != nil || interval <= 0 {
					interval = 30 * time.Second
				}
				go func() {
					ticker := time.NewTicker(interval)
					defer ticker.Stop()
					for {
						select {
						case <-cacheSyncContext.Done():
							return
						case <-ticker.C:
						}
						if !databaseReady.Load() || !stateStore.IsRemote() {
							continue
						}
						cacheContext, cancel := context.WithTimeout(cacheSyncContext, 30*time.Minute)
						if err := databaseReadCache.SyncFrom(cacheContext, stateStore); err != nil {
							log.Printf("WARN local database cache sync failed: %s", metrics.SanitizeLogMessage(err.Error()))
						}
						cancel()
					}
				}()
			})
		}
		cacheProbeErr := routes.ProbeRateLimitCache(ctx)
		cacheHealth := "ok"
		if cacheProbeErr != nil {
			cacheHealth = "error"
			log.Printf("WARN cache health probe failed: %s", metrics.SanitizeLogMessage(cacheProbeErr.Error()))
		}
		diskProbeErr := probeHealthDisk()
		diskHealth := "ok"
		if diskProbeErr != nil {
			diskHealth = "error"
			log.Printf("WARN disk health probe failed: %s", metrics.SanitizeLogMessage(diskProbeErr.Error()))
		}
		databaseHealth := "ok"
		if stateStore.IsRemoteFallback() {
			databaseHealth = "degraded"
		}
		server.SetHealthChecks(databaseHealth, cacheHealth, diskHealth, "ok")
		if schedulerReady.Load() && schedulerInstance != nil {
			schedulerInstance.Start()
		}
		return nil
	}
	clearDatabaseRuntime := func() {
		databaseReady.Store(false)
		if flushTokenUsage != nil {
			flushContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := flushTokenUsage(flushContext); err != nil {
				log.Printf("WARN token usage flush during database failure failed: %s", metrics.SanitizeLogMessage(err.Error()))
			}
			cancel()
			flushTokenUsage = func(context.Context) error { return nil }
		}
		if err := stateStore.Uninstall(); err != nil {
			log.Printf("WARN detach failed database pools: %s", metrics.SanitizeLogMessage(err.Error()))
		}
		routes.SetIPBlockManager(nil)
		routes.SetPersistentRateLimitCounter(nil)
		server.SetSecurityInstallationSecret(nil)
		server.SetPreviousInstallationSecret(nil, time.Time{})
		server.SetContactSecret(nil)
		server.SetSecurityReportStorage(stateStore, nil)
		server.SetPreviousSecurityReportKey(nil, time.Time{})
		server.SetContactCaptchaStorage(stateStore)
		server.SetTokenManager(nil, "jokes_owner_token_wnggjttn", cfg.Server.Tokens.CookieMaxAge)
	}
	markDatabaseUnavailable := func() {
		databaseInitMu.Lock()
		defer databaseInitMu.Unlock()
		if !databaseReady.Load() || probeDatabaseHandles(stateStore) == nil {
			return
		}
		clearDatabaseRuntime()
	}
	databaseStartupError := initializeDatabase(context.Background())
	startupDiskCheckError := probeHealthDisk()
	startupDiskHealth := "ok"
	if startupDiskCheckError != nil {
		startupDiskHealth = "error"
	}
	if databaseStartupError != nil {
		routes.SetIPBlockManager(nil)
		routes.SetPersistentRateLimitCounter(nil)
		server.SetSecurityInstallationSecret(nil)
		server.SetPreviousInstallationSecret(nil, time.Time{})
		server.SetContactSecret(nil)
		server.SetSecurityReportStorage(stateStore, nil)
		server.SetPreviousSecurityReportKey(nil, time.Time{})
		server.SetContactCaptchaStorage(stateStore)
		server.SetTokenManager(nil, "jokes_owner_token_wnggjttn", cfg.Server.Tokens.CookieMaxAge)
		server.SetHealthChecks("error", routes.RateLimitCacheStatus(), startupDiskHealth, "error")
	}
	server.SetContactEnabled(cfg.Server.Pages.Contact.Enabled)
	applyPublicContactSettings(cfg)
	server.SetOperatorToken(cfg.Server.Token)
	server.SetHealthDegradedReasons(healthDegradedReasonsFor(cfg))
	configureEmail(cfg)
	if startupDatabaseDegradedMessage != "" {
		notifyOperatorEventWithDetails("database.error", "Database degraded", startupDatabaseDegradedMessage, "critical", map[string]any{"fallback": "local_sqlite"})
		recordAuditEvent("db.degraded", "database", "error", "failure", map[string]any{"fallback": "local_sqlite"})
		degradedAlertMu.Lock()
		degradedAlertAt = time.Now()
		degradedAlertMu.Unlock()
	}
	handlers.SetMCPAllowedOrigins(strings.Split(cfg.Web.CORS, ","))
	routes.SetCORSConfig(cfg.Web.CORS)
	if databaseReady.Load() {
		databaseHealth := "ok"
		if stateStore.IsRemoteFallback() {
			databaseHealth = "degraded"
		}
		server.SetHealthChecks(databaseHealth, routes.RateLimitCacheStatus(), startupDiskHealth, "ok")
	}

	log.Printf("INFO configuration loaded from %s", config.GetConfigPath())
	log.Printf("INFO server listener configured address=%q port=%q", cfg.Server.Address, cfg.Server.Port)

	if loadErr := loadJokesDataset(dataDir); loadErr != nil {
		exitWithErrorf("Failed to load jokes: %v", loadErr)
	}
	modelsReady.Store(true)
	jokes := models.GetAllJokes()
	sourceIDs := make([]int, 0, len(jokes))
	for _, joke := range jokes {
		sourceIDs = append(sourceIDs, joke.ID)
	}
	if databaseReady.Load() {
		publicIDs, assignErr := stateStore.AssignJokeIDs(context.Background(), sourceIDs)
		if assignErr != nil {
			clearDatabaseRuntime()
			databaseStartupError = fmt.Errorf("assign public joke identifiers: %w", assignErr)
			server.SetHealthChecks("error", routes.RateLimitCacheStatus(), startupDiskHealth, "error")
		} else {
			models.SetPublicIDs(publicIDs)
		}
	}

	log.Printf("INFO loaded %d jokes from database", models.GetJokesCount())
	metricsRecorder.SetBusinessMetrics(models.GetJokesCount(), models.GetJokesCount())

	// Initialize web templates
	if err := server.InitTemplates(); err != nil {
		exitWithErrorf("❌ Failed to load templates: %v", err)
	}

	log.Printf("INFO templates loaded")

	router := chi.NewRouter()
	setupCoreRequestMiddleware(router, io.MultiWriter(os.Stdout, logOutputs.AccessWriter()))
	router.Use(server.HealthStatsMiddleware())
	routes.SetResponseCompression(cfg.Server.Compression)
	router.Use(routes.ResponseCompressionMiddleware())
	router.Use(server.SEOHeadersMiddleware())
	router.Use(server.HTMLBuildHeadersMiddleware())
	router.Use(routes.SensitiveWriteResponseDelayMiddleware())
	router.Use(routes.CanonicalJSONEnvelopeMiddleware())
	router.Use(server.CSRFMiddleware())
	metricsDone := make(chan struct{})
	metricsRecorder.StartUptimeUpdater(metricsDone, cfg.Server.Metrics.IncludeRuntime)
	lokiOptions := lokiOptionsFromConfig(cfg)
	lokiSink, lokiErr := metrics.NewLokiSink(lokiOptions)
	if lokiErr != nil {
		exitWithErrorf("initialize Loki sink: %v", lokiErr)
	}
	lokiContext, stopLoki := context.WithCancel(context.Background())
	lokiSink.Start(lokiContext)
	go func() {
		<-metricsDone
		stopLoki()
	}()
	setServerLogOutput := func(metricsEnabled, lokiEnabled bool) {
		writers := []io.Writer{consoleWriter(originalLogOutput), logOutputs.ServerWriter()}
		if metricsEnabled && lokiEnabled {
			writers = append(writers, metrics.NewLokiLogWriter(io.Discard, lokiSink))
		}
		setSynchronizedLogOutput(io.MultiWriter(writers...))
	}
	setServerLogOutput(cfg.Server.Metrics.Enabled, cfg.Server.Metrics.Loki.Enabled)
	stateStore.UpdateMetrics()
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				stateStore.UpdateMetrics()
				if databaseReady.Load() {
					tokenManager.UpdateMetrics(context.Background())
				}
				applyGeoIPRuntime(currentConfig(), geoIPManager)
			case <-metricsDone:
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				status := "error"
				if schedulerReady.Load() && schedulerInstance != nil && schedulerInstance.HeartbeatHealthy(time.Now().UTC()) {
					status = "ok"
				}
				server.SetHealthChecks("", "", "", status)
			case <-metricsDone:
				return
			}
		}
	}()
	healthStatsDone := make(chan struct{})
	go func() {
		defer close(healthStatsDone)
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-metricsDone:
				return
			case <-ticker.C:
				if !databaseReady.Load() {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := flushHealthStats(ctx); err != nil {
					log.Printf("WARN persist health request statistics failed: %s", metrics.SanitizeLogMessage(err.Error()))
				}
				cancel()
			}
		}
	}()
	rateLimitFlushDone := make(chan struct{})
	go func() {
		defer close(rateLimitFlushDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-metricsDone:
				return
			case <-ticker.C:
				if !databaseReady.Load() {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := routes.FlushRateLimitFallback(ctx); err != nil {
					log.Printf("WARN persist rate-limit fallback snapshot failed: %s", metrics.SanitizeLogMessage(err.Error()))
				}
				cancel()
			}
		}
	}()
	var systemMetrics *metrics.SystemCollector
	if cfg.Server.Metrics.Enabled && cfg.Server.Metrics.IncludeSystem {
		systemMetrics = metrics.NewSystemCollector(metricsRecorder, paths.GetDataDir(), 30*time.Second)
		systemMetrics.Start()
	}
	router.Use(routes.DatabaseSyncMiddleware(func() bool {
		return databaseReadCache != nil && databaseReadCache.IsSyncing()
	}))
	router.Use(guaranteedRecovery())
	router.Use(debugRequestMiddleware(debugEnabled))
	mcpTools := handlers.MCPTools()
	mcpCatalog := make([]server.MCPToolInfo, 0, len(mcpTools))
	for _, tool := range mcpTools {
		name, _ := tool["name"].(string)
		description, _ := tool["description"].(string)
		mcpCatalog = append(mcpCatalog, server.MCPToolInfo{Name: name, Description: description})
	}
	server.SetMCPToolCatalog(mcpCatalog)
	router.Use(maintenanceModeMiddleware(stateStore))
	router.Use(torRequestMetricsMiddleware(metricsRecorder))
	router.Use(metricsRecorder.Middleware)
	router.Use(routes.RequestFloodMiddleware())
	router.Use(routes.IPBlockMiddleware())
	router.Use(blocklistRuntime.Middleware())

	// Setup routes
	server.SetBuildStamp(effectiveVersion(), CommitID)
	server.SetHealthRuntime(appmode.GetAppModeString(), CommitID, BuildDate)
	server.SetRequestTimeoutPolicy(cfg.Server.Limits)
	geoIPMiddleware := geoip.Middleware(geoIPManager, func() (bool, []string, []string, string, string, map[string][]string) {
		current := currentConfig()
		return true, current.Server.GeoIP.DenyCountries, current.Server.GeoIP.AllowCountries, current.Server.GeoIP.UnknownBehavior, current.Server.GeoIP.TorBehavior, current.Server.GeoIP.ContentRestrictions
	}, func(ip net.IP) bool {
		return geoip.IsIPInRanges(ip, securityAllowlistCIDRs(currentConfig()))
	})
	routes.SetMaxRequestBodySize(cfg.Server.Limits.MaxBodyBytes())
	configureRateLimitPolicy(cfg)
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute, geoIPMiddleware)
	registerRootHealthAlias(router, cfg.Healthz.RootAlias)

	// Setup web routes
	setupWebRoutesWithDebug(router, debugEnabled)
	debugStore.Store(stateStore)
	debugMetrics.Store(metricsRecorder)
	if cfg.Server.Metrics.Enabled {
		metricHandlers := metricsRecorder.HTTPHandlers(lokiSink, cfg.Server.Metrics.Auth.AllowUnauthenticated, cfg.Server.Metrics.Auth.Tokens)
		registerMetricsRoutes(router, metricHandlers, cfg.Server.Metrics.RootAliasEnabled())
	}
	baseURLHandler := server.BaseURLHandler(router)
	torOverlayHandler := server.RequestTimeoutMiddleware("standard")(server.BaseURLHandler(overlayBackendHandler(router, "tor")))
	i2pOverlayHandler := server.RequestTimeoutMiddleware("standard")(server.BaseURLHandler(overlayBackendHandler(router, "i2p")))
	// Overlay managers own isolated provider processes and their dedicated
	// loopback backends. Tor is automatic when available; I2P follows its
	// computed container default, configuration, environment, then CLI flag.
	overlayContext, cancelOverlays := context.WithCancel(context.Background())
	var overlayUID, overlayGID uint32
	var overlayIdentityErr error
	if startedElevated && !runtimeOption.SkipPrivilegeDrop {
		overlayUID, overlayGID, overlayIdentityErr = svcmgr.RuntimeIdentity()
		if overlayIdentityErr != nil {
			log.Printf("WARN overlay service identity unavailable; overlays will remain unavailable: %s", metrics.SanitizeLogMessage(overlayIdentityErr.Error()))
		}
	}
	torConfigFor := func(settings config.TorServerConfig) overlay.TorConfig {
		return overlay.TorConfig{
			Binary: settings.Binary, UID: overlayUID, GID: overlayGID,
			ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), LogDir: filepath.Join(paths.GetLogDir(), "tor"),
			BackendHandler: torOverlayHandler, VirtualPort: settings.VirtualPort,
			StartupTimeout:   time.Duration(settings.StartupTimeout) * time.Second,
			BootstrapTimeout: time.Duration(settings.BootstrapTimeout) * time.Second,
			CircuitTimeout:   settings.CircuitTimeout, MaxCircuits: settings.MaxCircuits,
			MaxStreamsPerCircuit: settings.MaxStreamsPerCircuit,
			CloseCircuitOnLimit:  settings.CloseCircuitOnLimit != nil && *settings.CloseCircuitOnLimit,
			NumIntroPoints:       settings.NumIntroPoints, SafeLogging: settings.SafeLogging != nil && *settings.SafeLogging,
			UseNetwork: settings.UseNetwork, BandwidthRate: settings.BandwidthRate,
			BandwidthBurst: settings.BandwidthBurst, MaxMonthlyBandwidth: settings.MaxMonthlyBandwidth,
		}
	}
	torSettings := cfg.Server.Tor
	var torManager *overlay.TorManager
	var torErr error
	if overlayIdentityErr != nil {
		torErr = overlayIdentityErr
	} else {
		torManager, torErr = overlay.StartTor(overlayContext, torConfigFor(torSettings))
	}
	var torStartupFailed atomic.Bool
	torStartupFailed.Store(torErr != nil)
	if torErr != nil {
		log.Printf("WARN Tor hidden service startup failed; clearnet will continue: %s", metrics.SanitizeLogMessage(torErr.Error()))
		torManager = nil
	}
	registerTorMaintenanceRoutes(router, torManager)
	outbound.SetTorRoute(torSettings.UseNetwork, func() *http.Client {
		if torManager == nil {
			return nil
		}
		return torManager.GetHTTPClient(true)
	})
	var i2pEnabled atomic.Bool
	i2pEnabled.Store(cfg.Server.I2P.Enabled != nil && *cfg.Server.I2P.Enabled)
	i2pSettings := cfg.Server.I2P
	var i2pManager *overlay.I2PService
	var i2pManagerMu sync.RWMutex
	currentI2PManager := func() *overlay.I2PService {
		i2pManagerMu.RLock()
		defer i2pManagerMu.RUnlock()
		return i2pManager
	}
	i2pConfigFor := func(settings config.I2PServerConfig) overlay.I2PConfig {
		return overlay.I2PConfig{
			Enabled: settings.Enabled != nil && *settings.Enabled, Binary: settings.Binary, UID: overlayUID, GID: overlayGID, SAMAddress: settings.SAMAddress,
			ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), LogDir: paths.GetLogDir(), BackendHandler: i2pOverlayHandler,
			VirtualPort: settings.VirtualPort, InboundLength: settings.InboundLength, OutboundLength: settings.OutboundLength,
			InboundQuantity: settings.InboundQuantity, OutboundQuantity: settings.OutboundQuantity, SignatureType: settings.SignatureType,
			BootstrapTimeout: time.Duration(settings.BootstrapTimeout) * time.Second,
		}
	}
	var i2pErr error
	if overlayIdentityErr != nil {
		i2pErr = overlayIdentityErr
	} else {
		i2pManager, i2pErr = overlay.StartI2P(overlayContext, i2pConfigFor(i2pSettings))
	}
	var i2pStartupFailed atomic.Bool
	i2pStartupFailed.Store(i2pErr != nil)
	if i2pErr != nil {
		log.Printf("WARN I2P eepsite startup failed; other listeners will continue: %s", metrics.SanitizeLogMessage(i2pErr.Error()))
		i2pManager, _ = overlay.StartI2P(overlayContext, overlay.I2PConfig{})
	}
	overlayBannerState := struct {
		sync.Mutex
		printed bool
		onion   string
		i2p     string
	}{}
	updateOverlayHealth := func() {
		torState, torAddress, knownTorAddress := "disabled", "", ""
		if torStartupFailed.Load() {
			torState = "unavailable"
		}
		if torManager != nil {
			torState, knownTorAddress = torManager.State(), torManager.Address()
			torRunning, circuitEstablished := torManager.MetricsStatus()
			metricsRecorder.SetTorState(torState != "no_provider", torRunning, circuitEstablished)
			torAddress = knownTorAddress
			if torState != "healthy" {
				torAddress = ""
			}
		} else {
			metricsRecorder.SetTorState(false, false, false)
		}
		i2pState, i2pAddress, knownI2PAddress, i2pProvider := "disabled", "", "", "none"
		activeI2PManager := currentI2PManager()
		if activeI2PManager != nil {
			i2pState, knownI2PAddress, i2pProvider = activeI2PManager.State(), activeI2PManager.Address(), string(activeI2PManager.Provider())
			i2pAddress = knownI2PAddress
			if i2pEnabled.Load() && activeI2PManager.Provider() == overlay.I2PProviderNone {
				i2pState = "no_provider"
			}
			if i2pState != "running" {
				i2pAddress = ""
			}
		}
		if i2pStartupFailed.Load() && i2pEnabled.Load() {
			i2pState = "unavailable"
		}
		overlayBannerState.Lock()
		if overlayBannerState.printed && knownTorAddress != "" && knownTorAddress != overlayBannerState.onion {
			log.Printf("INFO Tor hidden service address available address=%q", knownTorAddress)
			overlayBannerState.onion = knownTorAddress
		}
		if overlayBannerState.printed && knownI2PAddress != "" && knownI2PAddress != overlayBannerState.i2p {
			log.Printf("INFO I2P eepsite address available address=%q", knownI2PAddress)
			overlayBannerState.i2p = knownI2PAddress
		}
		overlayBannerState.Unlock()
		server.SetOverlayHosts(torAddress, i2pAddress)
		active := currentConfig()
		publishTor, publishI2P := false, false
		if active != nil {
			publishTor, publishI2P = active.Server.Tor.Expose, active.Server.I2P.Expose
		}
		server.SetOverlayDiscovery(torAddress, i2pAddress, publishTor, publishI2P)
		healthTorAddress, healthI2PAddress := "", ""
		if publishTor {
			healthTorAddress = torAddress
		}
		if publishI2P {
			healthI2PAddress = i2pAddress
		}
		server.SetHealthOverlays((torManager != nil && torManager.State() != "no_provider") || torStartupFailed.Load(), torState == "healthy", torState, healthTorAddress,
			i2pEnabled.Load(), i2pState == "running", i2pState, healthI2PAddress, i2pProvider)
	}
	updateOverlayHealth()
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-overlayContext.Done():
				return
			case <-ticker.C:
				updateOverlayHealth()
			}
		}
	}()

	// The scheduler is always on and persists registered task state in server.db.
	sched := scheduler.NewWithPersistence(stateStore)
	nodeID, nodeIDErr := loadOrCreateSchedulerNodeID(filepath.Join(paths.GetDataDir(), "scheduler.node_id"))
	if nodeIDErr != nil {
		exitWithErrorf("load scheduler node identity: %v", nodeIDErr)
	}
	sched.SetNodeID(nodeID)
	sched.SetTaskStateObserver(func(task scheduler.Task, running bool) {
		if running {
			metricsRecorder.StartSchedulerTask(task.Name)
			return
		}
		metricsRecorder.EndSchedulerTask(task.Name)
	})
	schedulerInstance = sched
	debugScheduler.Store(sched)
	var healthListenerURL atomic.Value
	healthListenerURL.Store("")
	taskContext, cancelTaskContext := context.WithCancel(context.Background())
	maintenanceRecovery := newMaintenanceRuntime(stateStore, cfg.Server.Maintenance, func() bool {
		current := currentConfig()
		return current != nil && current.Server.Maintenance.Enabled
	})
	maintenanceRecovery.SetDatabaseRecovery(initializeDatabase)
	maintenanceRecovery.SetDatabaseFailure(markDatabaseUnavailable)
	maintenanceRecovery.recoverAfterRestart(context.Background())
	refreshCoreHealth := func(ctx context.Context) error {
		applyDataHealth(blocklistRuntime, vulnerabilityData)
		databaseStatus := "ok"
		if stateStore.IsRemote() {
			if probeErr := stateStore.ProbeRemote(ctx); probeErr != nil {
				databaseStatus = "error"
				if databaseReadCache != nil {
					if mode, modeErr := databaseReadCache.Mode(ctx); modeErr == nil && mode == "degraded" && databaseReadCache.CanServeDegraded() {
						databaseStatus = "degraded"
					}
				}
			}
		} else if probeErr := probeDatabaseHandles(stateStore); probeErr != nil {
			databaseStatus = "error"
		}
		diskStatus := "ok"
		if probeErr := probeHealthDisk(); probeErr != nil {
			diskStatus = "error"
		}
		cacheContext, cancel := context.WithTimeout(ctx, time.Second)
		cacheErr := routes.ProbeRateLimitCache(cacheContext)
		cancel()
		cacheStatus := "ok"
		if cacheErr != nil {
			cacheStatus = "error"
		}
		schedulerStatus := "error"
		if sched.HeartbeatHealthy(time.Now().UTC()) {
			schedulerStatus = "ok"
		}
		server.SetHealthChecks(databaseStatus, cacheStatus, diskStatus, schedulerStatus)
		return cacheErr
	}
	if databaseStartupError != nil {
		maintenanceRecovery.activateWithLogDetail("database_connection", maintenanceGuidance("database_connection"), sanitizeDatabaseNotificationError(databaseStartupError.Error()))
	}
	if startupDiskCheckError != nil {
		maintenanceRecovery.activate("file_write", "The server cannot write to a required directory")
	}
	if cfg.Server.Maintenance.Enabled {
		maintenanceRecovery.activate("operator_maintenance", "The service was placed in maintenance mode by the operator")
	}
	databaseNotificationState := &databaseOutageState{}
	sched.SetRunObserver(func(task scheduler.Task, record scheduler.RunRecord) {
		metricsRecorder.RecordSchedulerTask(task.Name, record.Status, record.FinishedAt.Sub(record.StartedAt), record.FinishedAt)
		details := map[string]any{
			"started_at":  record.StartedAt.UTC().Format(time.RFC3339),
			"finished_at": record.FinishedAt.UTC().Format(time.RFC3339),
			"error":       record.Error,
		}
		if record.Status == "success" {
			recordAuditEvent("scheduler.task_run", task.Name, "info", "success", details)
		} else {
			switch task.Name {
			case "backup_daily", "backup_hourly", "ssl_renewal", "update_check", "database_check":
				// These tasks emit a subsystem-specific notification at the failure site.
			default:
				notifyOperatorEvent("scheduler.task_failed", "Scheduled task failed", task.Name+": "+record.Error, "warning")
			}
		}
	})
	catchUpWindow, err := units.ParseDuration(cfg.Server.Schedule.CatchUpWindow, "")
	if err != nil {
		catchUpWindow = time.Hour
	}
	sched.Configure(cfg.Server.Schedule.Timezone, catchUpWindow)
	if task, ok := cfg.Server.Schedule.Tasks["ip_block_cleanup"]; ok {
		sched.AddScheduledTaskContext("ip_block_cleanup", task.Schedule, task.IsEnabled(true), func(runContext context.Context) error {
			cleanupContext, cancel := context.WithTimeout(runContext, 30*time.Second)
			defer cancel()
			return cleanupIPBlocks(cleanupContext, ipBlockManager)
		})
		sched.SetRetry("ip_block_cleanup", task.RetryEnabled(false), parseRetryDelay(task.RetryDelay))
		taskTimeout, timeoutErr := units.ParseDuration(task.Timeout, "")
		if timeoutErr != nil || taskTimeout <= 0 {
			taskTimeout = time.Hour
		}
		sched.SetTaskTimeout("ip_block_cleanup", taskTimeout)
	}
	if task, ok := cfg.Server.Schedule.Tasks["geoip_update"]; ok {
		retryDelay, retryErr := units.ParseDuration(task.RetryDelay, "")
		if retryErr != nil || retryDelay <= 0 {
			retryDelay = time.Hour
		}
		sched.AddScheduledTaskContext("geoip_update", task.Schedule, task.IsEnabled(true), func(runContext context.Context) error {
			updateContext, cancel := context.WithTimeout(runContext, 14*time.Minute)
			defer cancel()
			if err := geoIPManager.Update(updateContext); err != nil {
				applyGeoIPRuntime(currentConfig(), geoIPManager)
				return err
			}
			applyGeoIPRuntime(currentConfig(), geoIPManager)
			warmDataCacheAndLog()
			return nil
		})
		sched.SetRetry("geoip_update", task.RetryEnabled(false), retryDelay)
	}
	updateBlocklists := func(runContext context.Context) error {
		ctx, cancel := context.WithTimeout(runContext, 2*time.Minute)
		defer cancel()
		err := blocklistRuntime.Update(ctx)
		reloadErr := blocklistRuntime.Reload()
		if reloadErr != nil {
			log.Printf("WARN reload blocklists after update failed: %v", reloadErr)
		}
		applyDataHealth(blocklistRuntime, vulnerabilityData)
		if err == nil && reloadErr == nil {
			warmDataCacheAndLog()
		}
		return errors.Join(err, reloadErr)
	}
	if blocklistCfg := cfg.Server.Security.Blocklists; blocklistCfg.Enabled && blocklistCfg.AutoUpdate {
		if task, ok := cfg.Server.Schedule.Tasks["blocklist_update"]; ok {
			sched.AddScheduledTaskContext("blocklist_update", task.Schedule, task.IsEnabled(true), updateBlocklists)
			retryDelay, err := units.ParseDuration(task.RetryDelay, "")
			if err != nil || retryDelay <= 0 {
				retryDelay = time.Hour
			}
			if task.RetryEnabled(false) {
				sched.SetRetry("blocklist_update", true, retryDelay)
			}
		}
	}
	if task, ok := cfg.Server.Schedule.Tasks["cve_update"]; ok {
		updateVulnerabilityData := func(runContext context.Context) error {
			ctx, cancel := context.WithTimeout(runContext, 30*time.Minute)
			defer cancel()
			err := vulnerabilityData.Update(ctx)
			applyDataHealth(blocklistRuntime, vulnerabilityData)
			return err
		}
		sched.AddScheduledTaskContext("cve_update", task.Schedule, task.IsEnabled(true), updateVulnerabilityData)
		retryDelay, err := units.ParseDuration(task.RetryDelay, "")
		if err != nil || retryDelay <= 0 {
			retryDelay = time.Hour
		}
		if task.RetryEnabled(false) {
			sched.SetRetry("cve_update", true, retryDelay)
		}
	}
	updateRestartRequested := make(chan struct{}, 1)
	if task, ok := cfg.Server.Schedule.Tasks["update_check"]; ok {
		sched.AddScheduledTaskContext("update_check", task.Schedule, task.IsEnabled(true), func(ctx context.Context) error {
			client := updateClientFactory("apimgr", "jokes", nil)
			release, err := client.CheckForUpdate(ctx, updateclient.CheckOptions{
				Current: effectiveVersion(), Branch: currentConfig().Server.Update.Branch,
				BuildEpoch: buildEpoch(), Defer: currentConfig().Server.Update.DeferDuration(), Scheduled: true,
			})
			if err != nil {
				return err
			}
			if err := stateStore.SaveUpdateCheckState(ctx, newUpdateCheckState(currentConfig(), release, time.Now())); err != nil {
				return err
			}
			if release == nil {
				return nil
			}
			if !currentConfig().Server.Update.AutoInstall || !startedElevated {
				if shouldLogUpdateNotice(paths.GetDataDir(), release.TagName) {
					command := manualUpdateCommand(paths.IsSystemMode(), runtime.GOOS == "windows")
					log.Printf("WARN update available version=%q; install with %s", release.TagName, command)
					message := fmt.Sprintf("Version %s is available on the %s channel. Install it manually with: %s", release.TagName, currentConfig().Server.Update.Branch, command)
					if runtime.GOOS == "windows" && !startedElevated {
						message += " (run from an elevated prompt)"
					}
					notifyOperatorEvent("update.available", "Update available", message, "warning")
					if currentConfig().Server.Update.AutoInstall && !startedElevated {
						recordAuditEvent("update.install_skipped", "update", "info", "skipped", map[string]any{"reason": "not_elevated", "version": release.TagName})
					}
				}
				return nil
			}
			staged, err := client.DownloadAndStage(ctx, release, paths.GetDataDir())
			if err != nil {
				notifyOperatorEvent("update.failed", "Update failed", err.Error(), "critical")
				return err
			}
			log.Printf("WARN update staged version=%s; restarting to apply", staged.Version)
			notifyOperatorEvent("update.staged", "Update staged", "Version "+staged.Version+" is staged and will be applied after restart.", "info")
			select {
			case updateRestartRequested <- struct{}{}:
			default:
			}
			return nil
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["healthcheck_self"]; ok {
		sched.AddScheduledTaskContext("healthcheck_self", task.Schedule, true, func(ctx context.Context) error {
			address, _ := healthListenerURL.Load().(string)
			if address == "" {
				return errors.New("server listener is not ready")
			}
			return probeSelfHealth(ctx, address)
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["health_probe"]; ok {
		sched.AddScheduledTaskContext("health_probe", task.Schedule, task.IsEnabled(true), func(ctx context.Context) error {
			return refreshCoreHealth(ctx)
		})
		sched.SetRetry("health_probe", task.RetryEnabled(false), parseRetryDelay(task.RetryDelay))
		if timeout, err := units.ParseDuration(task.Timeout, ""); err == nil && timeout > 0 {
			sched.SetTaskTimeout("health_probe", timeout)
		} else {
			sched.SetTaskTimeout("health_probe", 10*time.Second)
		}
	}
	if task, ok := cfg.Server.Schedule.Tasks["token_cleanup"]; ok {
		sched.AddScheduledTaskContext("token_cleanup", task.Schedule, true, func(ctx context.Context) error {
			if !databaseReady.Load() {
				return fmt.Errorf("database is unavailable during maintenance")
			}
			if err := refreshRuntimeSecretKeys(ctx, stateStore, tokenManager, &activeEncryptionKeyText); err != nil {
				return err
			}
			if databaseReadCache != nil {
				mirrorKey, keyErr := base64.StdEncoding.DecodeString(activeEncryptionKeyText)
				if keyErr == nil {
					keyErr = databaseReadCache.SetSecretEncryptionKey(mirrorKey)
				}
				wipeSecret(mirrorKey)
				if keyErr != nil {
					return fmt.Errorf("refresh local database mirror encryption key: %w", keyErr)
				}
			}
			if err := maintainAutomaticSecretLifecycle(ctx, stateStore, false); err != nil {
				return err
			}
			if err := stateStore.DeleteExpiredContactCaptchaChallenges(ctx, time.Now()); err != nil {
				return err
			}
			deleted, err := tokenManager.PurgeIdleOwners(ctx, currentConfig().Server.Tokens.IdlePurgeDays)
			if err == nil && deleted > 0 {
				log.Printf("INFO security.owner_idle_purge deleted=%d", deleted)
			}
			return err
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["cookie_key_rotation"]; ok {
		sched.AddScheduledTaskContext("cookie_key_rotation", task.Schedule, true, func(ctx context.Context) error {
			if !databaseReady.Load() {
				return fmt.Errorf("database is unavailable during maintenance")
			}
			return rotateScheduledCookieSigningKey(ctx, stateStore)
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["security_cleanup"]; ok {
		sched.AddScheduledTaskContext("security_cleanup", task.Schedule, true, func(ctx context.Context) error {
			activeConfig := currentConfig()
			if activeConfig == nil {
				return fmt.Errorf("load configuration for security cleanup")
			}
			retentionDays := activeConfig.Server.Security.Reports.RetentionDays
			if retentionDays <= 0 {
				retentionDays = 365
			}
			cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)
			deleted, err := stateStore.DeleteClosedSecurityReports(ctx, cutoff)
			if err != nil {
				return fmt.Errorf("delete expired closed security reports: %w", err)
			}
			if deleted > 0 {
				log.Printf("INFO security.reports_retention deleted=%d", deleted)
			}
			retiredKey := filepath.Join(paths.GetConfigDir(), "security", "pgp.priv.old.asc.enc")
			info, err := os.Stat(retiredKey)
			if err == nil && time.Since(info.ModTime()) >= 30*24*time.Hour {
				if err := os.Remove(retiredKey); err != nil {
					return fmt.Errorf("remove retired PGP private key: %w", err)
				}
			} else if err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("inspect retired PGP private key: %w", err)
			}
			return nil
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["backup_daily"]; ok {
		sched.AddScheduledTaskContext("backup_daily", task.Schedule, task.IsEnabled(true), func(ctx context.Context) error {
			if err := createScheduledFullBackupContext(ctx, stateStore); err != nil {
				notifyOperatorEvent("backup.failed", "Scheduled backup failed", err.Error(), "critical")
				return err
			}
			notifyOperatorEvent("backup.complete", "Scheduled backup complete", "The scheduled full backup and daily incremental completed and passed verification.", "info")
			return nil
		})
	}
	if task, ok := cfg.Server.Schedule.Tasks["backup_hourly"]; ok {
		sched.AddScheduledTaskContext("backup_hourly", task.Schedule, task.IsEnabled(false), func(ctx context.Context) error {
			if err := createScheduledHourlyBackupContext(ctx, stateStore); err != nil {
				notifyOperatorEvent("backup.failed", "Scheduled hourly backup failed", err.Error(), "critical")
				return err
			}
			notifyOperatorEvent("backup.complete", "Scheduled hourly backup complete", "The scheduled hourly incremental completed and passed verification.", "info")
			return nil
		})
	}
	diskCheck, ok := cfg.Server.Schedule.Tasks["disk_check"]
	if !ok {
		diskCheck = config.SchedulerTaskConfig{Schedule: "@every 5m"}
	}
	if diskCheck.Schedule == "" {
		diskCheck.Schedule = "@every 5m"
	}
	sched.AddScheduledTask("disk_check", diskCheck.Schedule, diskCheck.IsEnabled(true), func() error {
		if err := probeHealthDisk(); err != nil {
			server.SetHealthChecks("", "", "error", "")
			maintenanceRecovery.activate("file_write", "The server cannot write to a required directory")
			return err
		}
		server.SetHealthChecks("", "", "ok", "")
		return checkDiskSpace(currentConfig())
	})
	if task, ok := cfg.Server.Schedule.Tasks["log_rotation"]; ok {
		sched.AddScheduledTaskInTimezone("log_rotation", task.Schedule, true, "UTC", func() error {
			current := currentConfig()
			now := time.Now().UTC()
			if auditWriter != nil {
				policy := current.Server.Logs.Effective("audit")
				filename := policy.Filename
				if filename == "" {
					filename = "audit.log"
				}
				if policy.Enabled == nil || *policy.Enabled {
					rotate, err := appLogs.ShouldRotate(filepath.Join(paths.GetLogDir(), filename), policy, now)
					if err != nil {
						return err
					}
					if rotate {
						if err := auditWriter.RotateWithCompression(now, policy.Keep, policy.Compress); err != nil {
							return err
						}
					}
				}
			}
			return logOutputs.Rotate(now)
		})
	}
	databaseCheck, ok := cfg.Server.Schedule.Tasks["database_check"]
	if !ok {
		databaseCheck = config.SchedulerTaskConfig{Schedule: "@every 1m"}
	}
	if databaseCheck.Schedule == "" {
		databaseCheck.Schedule = "@every 1m"
	}
	sched.AddScheduledTaskContext("database_check", databaseCheck.Schedule, databaseCheck.IsEnabled(true), func(runContext context.Context) error {
		var err error
		remoteStore := stateStore
		var recoveryCandidate *database.Store
		candidateInstalled := false
		defer func() {
			if recoveryCandidate != nil && !candidateInstalled {
				_ = recoveryCandidate.Close()
			}
		}()
		if stateStore.IsRemoteFallback() {
			recoveryCandidate, err = openDatabaseCandidate()
			if err == nil {
				remoteStore = recoveryCandidate
				err = remoteStore.ProbeRemote(runContext)
			}
		} else if stateStore.IsRemote() {
			err = stateStore.ProbeRemote(runContext)
		} else {
			err = probeDatabaseHandles(stateStore)
		}
		if err != nil {
			degraded := false
			if stateStore.IsRemote() && databaseReadCache != nil {
				if modeErr := databaseReadCache.SetMode(runContext, "degraded"); modeErr == nil && databaseReadCache.CanServeDegraded() {
					degraded = true
				} else {
					_ = databaseReadCache.SetMode(runContext, "normal")
				}
			}
			if degraded {
				server.SetHealthChecks("degraded", "", "", "")
				databaseRepeat := databaseNotificationRepeat(currentConfig().Server.Notifications.DatabaseError.Repeat)
				degradedAlertMu.Lock()
				shouldAlert := degradedAlertAt.IsZero() || time.Since(degradedAlertAt) >= databaseRepeat
				if shouldAlert {
					degradedAlertAt = time.Now()
				}
				degradedAlertMu.Unlock()
				if shouldAlert {
					message := serverTF("setup.prompts.database_degraded", map[string]string{"error": sanitizeDatabaseNotificationError(err.Error())})
					log.Printf("ERROR %s", message)
					fmt.Fprintln(os.Stderr, "ERROR "+message)
					notifyOperatorEventWithDetails("database.error", "Database degraded", message, "critical", map[string]any{"fallback": "local_sqlite"})
					recordAuditEvent("db.degraded", "database", "error", "failure", map[string]any{"fallback": "local_sqlite"})
				}
				return nil
			}
			maintenanceRecovery.markDatabaseFailed()
			server.SetHealthChecks("error", "", "", "")
			maintenanceRecovery.activate("database_connection", "The database connection is unavailable")
			safeErr := errors.New(sanitizeDatabaseNotificationError(err.Error()))
			recordDatabaseProbeFailure(databaseNotificationState, currentConfig(), safeErr)
			return safeErr
		}
		if stateStore.IsRemote() && databaseReadCache != nil {
			mode, modeErr := databaseReadCache.Mode(runContext)
			var replay database.ReplaySummary
			if modeErr == nil && mode == "degraded" {
				syncContext, cancel := context.WithTimeout(runContext, 30*time.Minute)
				replay, modeErr = databaseReadCache.ReplayJournal(syncContext, remoteStore)
				cancel()
				if modeErr != nil {
					return fmt.Errorf("remote database mirror journal replay failed: %s", sanitizeDatabaseNotificationError(modeErr.Error()))
				}
				for _, conflict := range replay.Conflicts {
					recordAuditEvent("db.sync_conflict", "database", "warning", "conflict", map[string]any{
						"table": conflict.Table, "row_key": conflict.RowKey,
						"local_updated_at": conflict.LocalUpdated, "remote_updated_at": conflict.RemoteUpdated,
					})
				}
			}
			syncContext, cancel := context.WithTimeout(runContext, 30*time.Minute)
			syncErr := databaseReadCache.FullSyncFrom(syncContext, remoteStore)
			cancel()
			if syncErr != nil {
				safeErr := errors.New("remote database mirror full sync failed: " + sanitizeDatabaseNotificationError(syncErr.Error()))
				return safeErr
			}
			if recoveryCandidate != nil {
				if err := stateStore.Install(recoveryCandidate); err != nil {
					return fmt.Errorf("install recovered remote database: %w", err)
				}
				candidateInstalled = true
				stateStore.ConfigureReadCache(databaseReadCache)
			}
			if err := databaseReadCache.SetMode(runContext, "normal"); err != nil {
				return fmt.Errorf("activate remote database mirror: %w", err)
			}
			if modeErr == nil && mode == "degraded" {
				log.Printf("INFO database.connection_recovered replayed=%d conflicts=%d", replay.Applied, len(replay.Conflicts))
				recordAuditEvent("db.recovered", "database", "info", "success", map[string]any{"replayed": replay.Applied, "conflicts": len(replay.Conflicts)})
				notifyOperatorEventWithDetails("database.recovered", "Database recovered", "The remote database is available and local writes have been reconciled.", "info", map[string]any{"replayed": replay.Applied, "conflicts": len(replay.Conflicts)})
			}
		}
		recordDatabaseProbeRecovery(databaseNotificationState)
		server.SetHealthChecks("ok", "", "", "")
		return nil
	})
	// Create HTTP server for graceful shutdown
	listenerPorts, err := config.ResolveListenerPorts(cfg.Server.Port, cfg.Server.SSL.Enabled)
	if err != nil {
		exitWithErrorf("invalid server.port: %v", err)
	}
	if listenerPorts.HTTP == "80" && cfg.Server.SSL.LetsEncrypt.Enabled && strings.TrimSpace(cfg.Server.SSL.LetsEncrypt.Challenge) == "" {
		cfg.Server.SSL.LetsEncrypt.Challenge = "http-01"
	}
	if !runtimeOption.SkipInitialDataUpdates && publicIPRefreshEnabled(cfg) {
		publicIPContext, cancelPublicIP := context.WithTimeout(taskContext, 30*time.Second)
		_ = refreshPublicIPAddresses(publicIPContext)
		cancelPublicIP()
	}
	server.ConfigureURLResolutionPorts(os.Getenv("DOMAIN"), cfg.Server.TrustedProxies.Additional, cfg.Server.Address, listenerPorts.HTTP, listenerPorts.HTTPS)
	server.ConfigureCustomDomains(cfg.Web.CustomDomains.Enabled, cfg.Web.CustomDomains.Max)
	server.SetClientIPHeader(cfg.Server.TrustedProxies.ClientIPHeader)
	server.SetBaseURLPrefix(cfg.Server.BaseURL)
	domains := configuredTLSDomains(cfg.Server.FQDN, os.Getenv("DOMAIN"))
	sslManager := ssl.NewManager(tlsManagerConfig(cfg, paths.GetSSLDir(), listenerPorts))
	if err := sslManager.Validate(); err != nil {
		exitWithErrorf("validate TLS configuration: %v", err)
	}
	var httpSrv, httpsSrv *http.Server
	if listenerPorts.HTTP != "" {
		httpHandler, httpErr := sslManager.HTTPHandler(domains, baseURLHandler)
		if httpErr != nil {
			exitWithErrorf("configure HTTP ACME challenge: %v", httpErr)
		}
		httpSrv = server.NewHTTPServer(
			net.JoinHostPort(strings.Trim(cfg.Server.Address, "[]"), listenerPorts.HTTP),
			httpHandler, nil, cfg.Server.Limits,
		)
	}
	if listenerPorts.HTTPS != "" {
		tlsConfig, tlsErr := sslManager.GetTLSConfig(domains)
		if tlsErr != nil {
			exitWithErrorf("configure HTTPS: %v", tlsErr)
		}
		if databaseReady.Load() {
			if err := persistDNSCertificateUpdate(stateStore, sslManager); err != nil {
				log.Printf("WARN DNS certificate validation state could not be persisted: %s", metrics.SanitizeLogMessage(err.Error()))
			}
		}
		httpsSrv = server.NewHTTPServer(
			net.JoinHostPort(strings.Trim(cfg.Server.Address, "[]"), listenerPorts.HTTPS),
			baseURLHandler, tlsConfig, cfg.Server.Limits,
		)
	}
	sslRenewalTask, ok := cfg.Server.Schedule.Tasks["ssl_renewal"]
	if !ok {
		sslRenewalTask = config.SchedulerTaskConfig{Schedule: "0 3 * * *"}
	}
	if strings.TrimSpace(sslRenewalTask.Schedule) == "" {
		sslRenewalTask.Schedule = "0 3 * * *"
	}
	sched.AddScheduledTaskContext("ssl_renewal", sslRenewalTask.Schedule, true, func(runContext context.Context) error {
		ctx, cancel := context.WithTimeout(runContext, 10*time.Minute)
		defer cancel()
		if err := runSSLRenewal(ctx, sslManager, stateStore, cfg, sslRenewalTask.Schedule, domains, notifyOperatorEventWithDetails); err != nil {
			return err
		}
		return persistDNSCertificateUpdate(stateStore, sslManager)
	})
	keyserverRetryTask, ok := cfg.Server.Schedule.Tasks["keyserver_retry"]
	if !ok {
		keyserverRetryTask = config.SchedulerTaskConfig{Schedule: "@every 15m"}
	}
	if strings.TrimSpace(keyserverRetryTask.Schedule) == "" {
		keyserverRetryTask.Schedule = "@every 15m"
	}
	sched.AddScheduledTaskContext("keyserver_retry", keyserverRetryTask.Schedule, true, func(runContext context.Context) error {
		ctx, cancel := context.WithTimeout(runContext, 2*time.Minute)
		defer cancel()
		return retryPGPKeyserverPublications(ctx, stateStore, pgpDirectory)
	})
	if task, ok := cfg.Server.Schedule.Tasks["public_ip_refresh"]; ok {
		sched.AddScheduledTaskContext("public_ip_refresh", task.Schedule, task.IsEnabled(true), func(runContext context.Context) error {
			ctx, cancel := context.WithTimeout(runContext, 30*time.Second)
			defer cancel()
			return refreshPublicIPAddresses(ctx)
		})
	}
	if torManager != nil && torManager.State() != "no_provider" {
		task := cfg.Server.Schedule.Tasks["tor_health"]
		if task.Schedule == "" {
			task.Schedule = "@every 10m"
		}
		sched.AddScheduledTaskContext("tor_health", task.Schedule, true, func(context.Context) error {
			updateOverlayHealth()
			if torManager.State() == "error" || torManager.State() == "unavailable" {
				return fmt.Errorf("tor hidden service is %s", torManager.State())
			}
			return nil
		})
	}
	if activeI2PManager := currentI2PManager(); i2pEnabled.Load() && activeI2PManager != nil && activeI2PManager.Provider() != overlay.I2PProviderNone {
		task := cfg.Server.Schedule.Tasks["i2p_health"]
		if task.Schedule == "" {
			task.Schedule = "@every 10m"
		}
		sched.AddScheduledTaskContext("i2p_health", task.Schedule, true, func(context.Context) error {
			updateOverlayHealth()
			manager := currentI2PManager()
			if manager != nil && manager.State() == "error" {
				return manager.Restart()
			}
			return nil
		})
	}
	for name, setting := range cfg.Server.Schedule.Tasks {
		timeout, parseErr := units.ParseDuration(setting.Timeout, "")
		if parseErr == nil && timeout > 0 {
			sched.SetTaskTimeout(name, timeout)
		}
	}
	schedulerReady.Store(true)
	go maintenanceRecovery.run(taskContext)
	if databaseReady.Load() {
		sched.Start()
		databaseHealth := "ok"
		if stateStore.IsRemoteFallback() {
			databaseHealth = "degraded"
		}
		server.SetHealthChecks(databaseHealth, routes.RateLimitCacheStatus(), startupDiskHealth, "ok")
	}
	if !runtimeOption.SkipInitialDataUpdates && !geoIPManager.Available() {
		go func() {
			if err := sched.RunNow("geoip_update"); err != nil {
				log.Printf("WARN initial GeoIP database update failed")
			}
		}()
	}
	vulnerabilityChecks := vulnerabilityData.Checks(time.Now())
	if !runtimeOption.SkipInitialDataUpdates && (vulnerabilityChecks["cve_nvd"] == "error" || cfg.Data.Trivy.Enabled && vulnerabilityChecks["trivy_db"] == "error") {
		go func() {
			if err := sched.RunNow("cve_update"); err != nil {
				log.Printf("WARN initial vulnerability database update failed")
			}
		}()
	}
	if blocklistCfg := cfg.Server.Security.Blocklists; blocklistCfg.Enabled && !runtimeOption.SkipInitialDataUpdates {
		needsInitialUpdate := false
		for _, check := range blocklistRuntime.Checks() {
			if check.Status == "error" {
				needsInitialUpdate = true
				break
			}
		}
		if needsInitialUpdate {
			go func() {
				if err := updateBlocklists(context.Background()); err != nil {
					log.Printf("WARN initial blocklist update failed")
				}
			}()
		}
	}
	watchContext, stopConfigWatcher := context.WithCancel(context.Background())
	timeoutReloads := make(chan config.RequestLimitsConfig, 1)
	watcherStarted := make(chan struct{})
	watcherDone := make(chan error, 1)
	go func() {
		watcherDone <- config.WatchConfig(watchContext, config.WatchOptions{
			AssetDirectory: paths.GetDataDir(),
			OnStart:        func() { close(watcherStarted) },
			OnReload: func(next *config.ServerConfig) {
				previous := currentConfig()
				if previous != nil {
					recordComplianceStandardChanges(previous.Server.Compliance, next.Server.Compliance)
					if changed := retainRestartRequiredSettings(previous, next); changed != nil {
						all := restartRequiredSettings()
						healthStatus := server.HealthSnapshot().Status
						if healthStatus == "restart_required" {
							healthStatus = "healthy"
						}
						if len(all) > 0 {
							log.Printf("WARN config_change requires_restart=true settings=%q action=\"restart required\"", strings.Join(all, ","))
							recordAuditEvent("config_change.requires_restart", "configuration", "warning", "pending", map[string]any{"settings": all})
							server.SetHealthOperationalState(healthStatus, true, all)
						} else {
							server.SetHealthOperationalState(healthStatus, false, nil)
						}
					}
				}
				if err := clearDNSValidationOnConfigChange(stateStore, currentConfig(), next); err != nil {
					log.Printf("WARN failed to clear DNS validation state after configuration change")
					return
				}
				if modeFlag != "" {
					next.Server.Mode = modeFlag
				}
				if listenAddr != "" {
					next.Server.Address = listenAddr
				}
				if port != "" {
					next.Server.Port = port
				}
				if baseURLFlagSet {
					if normalized, normalizeErr := config.NormalizeBaseURL(baseURL); normalizeErr == nil {
						next.Server.BaseURL = normalized
					}
				}
				if previous == nil || previous.Server.Metrics.Enabled != next.Server.Metrics.Enabled || previous.Server.Metrics.Loki != next.Server.Metrics.Loki {
					if err := lokiSink.Reconfigure(lokiOptionsFromConfig(next)); err != nil {
						log.Printf("WARN reject invalid Loki configuration reload: %s", metrics.SanitizeLogMessage(err.Error()))
						return
					}
					setServerLogOutput(next.Server.Metrics.Enabled, next.Server.Metrics.Loki.Enabled)
				}
				redactionSecrets := configuredLogSecrets(next)
				if outputs := activeLogOutputs.Load(); outputs != nil {
					outputs.SetRedactionSecrets(redactionSecrets)
				}
				lokiSink.SetRedactionSecrets(redactionSecrets)
				if previous != nil && !reflect.DeepEqual(previous.Server.Tor, next.Server.Tor) {
					if torManager == nil {
						log.Printf("WARN Tor settings changed but no manager is available; a server restart is required")
					} else if err := torManager.UpdateConfig(torConfigFor(next.Server.Tor)); err != nil {
						torStartupFailed.Store(true)
						log.Printf("WARN apply Tor configuration change failed: %s", metrics.SanitizeLogMessage(err.Error()))
					} else {
						torStartupFailed.Store(false)
						log.Printf("INFO Tor restarted after configuration change")
					}
					outbound.SetTorRoute(next.Server.Tor.UseNetwork, func() *http.Client {
						if torManager == nil {
							return nil
						}
						return torManager.GetHTTPClient(true)
					})
				}
				if previous != nil && !reflect.DeepEqual(previous.Server.I2P, next.Server.I2P) {
					oldManager := currentI2PManager()
					if oldManager != nil {
						if err := oldManager.Close(); err != nil {
							log.Printf("WARN stop I2P after configuration change failed: %s", metrics.SanitizeLogMessage(err.Error()))
						}
					}
					var nextManager *overlay.I2PService
					var nextManagerErr error
					if overlayIdentityErr != nil {
						nextManagerErr = overlayIdentityErr
					} else {
						nextManager, nextManagerErr = overlay.StartI2P(overlayContext, i2pConfigFor(next.Server.I2P))
					}
					i2pEnabled.Store(next.Server.I2P.Enabled != nil && *next.Server.I2P.Enabled)
					i2pStartupFailed.Store(nextManagerErr != nil)
					i2pManagerMu.Lock()
					i2pManager = nextManager
					i2pManagerMu.Unlock()
					if nextManagerErr != nil {
						log.Printf("WARN I2P configuration restart failed; other listeners will continue: %s", metrics.SanitizeLogMessage(nextManagerErr.Error()))
					} else {
						log.Printf("INFO I2P restarted after configuration change")
					}
				}
				server.SetCCPAEnabled(next.Privacy.Data.Sold)
				server.SetPrivacySettings(webPrivacySettings(next.Privacy))
				server.SetTrackingSettings(server.TrackingSettings{Type: next.Server.Tracking.Type, ID: next.Server.Tracking.ID, URL: next.Server.Tracking.URL})
				server.SetMCPProjectText(next.Server.Pages.Help.MCP)
				server.SetPageContentConfig(next.Server.Branding.Content, next.Server.Pages.Help.Content)
				server.SetAnnouncements(next.Web.Announcements)
				server.SetClearSiteDataSettings(next.Web.Headers.ClearSiteData)
				routes.SetSecurityHeaderSettings(securityHeaderSettingsFromConfig(next))
				server.SetBrandingIdentity(next.Server.Branding.Title, next.Server.Branding.Tagline, next.Server.Branding.Description)
				server.SetBaseURLPrefix(next.Server.BaseURL)
				runtimeConfig.Store(next)
				server.SetHealthDegradedReasons(healthDegradedReasonsFor(next))
				configureDebugProfiling(debugEnabled, next.Server.Debug)
				database.SetDebugQueryLogging(debugEnabled && next.Server.Debug.IsQueryLoggingEnabled())
				database.SetDebugCacheLogging(debugEnabled && next.Server.Debug.IsCacheLoggingEnabled())
				routes.SetDebugCacheLogging(debugEnabled && next.Server.Debug.IsCacheLoggingEnabled())
				configureIPBlockManager(ipBlockManager, next)
				blocklistRuntime.SetAllowlist(securityAllowlistPrefixes(next))
				routes.SetRateLimitAllowlist(securityAllowlistCIDRs(next))
				if err := cleanupIPBlocks(context.Background(), ipBlockManager); err != nil {
					log.Printf("WARN temporary IP blocks could not be released after allowlist update")
				}
				if previous == nil || schedulerSettingsChanged(previous, next) {
					modeTaskRunners := map[string]func() error{
						"geoip_update": func() error {
							updateContext, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
							defer cancel()
							if err := geoIPManager.Update(updateContext); err != nil {
								applyGeoIPRuntime(currentConfig(), geoIPManager)
								return err
							}
							applyGeoIPRuntime(currentConfig(), geoIPManager)
							warmDataCacheAndLog()
							return nil
						},
						"blocklist_update": func() error {
							ctx, cancel := context.WithTimeout(taskContext, 2*time.Minute)
							defer cancel()
							err := blocklistRuntime.Update(ctx)
							reloadErr := blocklistRuntime.Reload()
							if reloadErr != nil {
								log.Printf("WARN reload blocklists after update failed: %v", reloadErr)
							}
							applyDataHealth(blocklistRuntime, vulnerabilityData)
							if err == nil && reloadErr == nil {
								warmDataCacheAndLog()
							}
							return errors.Join(err, reloadErr)
						},
						"ip_block_cleanup": func() error {
							ctx, cancel := context.WithTimeout(taskContext, 30*time.Second)
							defer cancel()
							return cleanupIPBlocks(ctx, ipBlockManager)
						},
						"tor_health": func() error {
							updateOverlayHealth()
							if torManager == nil || torManager.State() == "error" || torManager.State() == "unavailable" {
								return fmt.Errorf("tor hidden service is unavailable")
							}
							return nil
						},
						"i2p_health": func() error {
							updateOverlayHealth()
							manager := currentI2PManager()
							if manager == nil {
								return fmt.Errorf("I2P eepsite is unavailable")
							}
							if manager.State() == "error" {
								return manager.Restart()
							}
							return nil
						},
					}
					applySchedulerConfiguration(sched, next, modeTaskRunners)
				}
				configureRateLimitPolicy(next)
				handlers.SetMCPAllowedOrigins(strings.Split(next.Web.CORS, ","))
				routes.SetCORSConfig(next.Web.CORS)
				configureRateLimitCache(next)
				routes.SetResponseCompression(next.Server.Compression)
				routes.SetMaxRequestBodySize(next.Server.Limits.MaxBodyBytes())
				if previous == nil || previous.Server.Limits != next.Server.Limits {
					queueRequestLimitsReload(timeoutReloads, next.Server.Limits)
				}
				applyPublicContactSettings(next)
				server.ConfigureURLResolutionPorts(os.Getenv("DOMAIN"), next.Server.TrustedProxies.Additional, next.Server.Address, listenerPorts.HTTP, listenerPorts.HTTPS)
				server.ConfigureCustomDomains(next.Web.CustomDomains.Enabled, next.Web.CustomDomains.Max)
				server.SetBaseURLPrefix(next.Server.BaseURL)
				server.SetClientIPHeader(next.Server.TrustedProxies.ClientIPHeader)
				server.SetRobotsRules(next.Web.Robots.Allow, next.Web.Robots.Deny)
				server.SetGPCJSONEnabled(next.Web.Headers.HonorSecGPC)
				server.SetSitemapMaxURLs(next.Server.SEO.Sitemap.MaxURLs)
				applyWebSEOConfig(next)
				server.SetDiscoveryConfig("jokes", next.Server.Description, server.DefaultAPIVersion, next.Server.RateLimit.Read.Requests, next.Web.APIContact, next.Contact.Security.Email, next.Web.Security.ReportURL, time.Time{})
				configureLLMSDiscovery(next.Web.LLMS)
				server.SetDiscoveryVersion(effectiveVersion())
				server.SetSecurityPolicy(next.Web.Security.Policy)
				torAddress, i2pAddress := "", ""
				if torManager != nil && torManager.State() == "healthy" {
					torAddress = torManager.Address()
				}
				if manager := currentI2PManager(); manager != nil && manager.State() == "running" {
					i2pAddress = manager.Address()
				}
				server.SetOverlayDiscovery(torAddress, i2pAddress, next.Server.Tor.Expose, next.Server.I2P.Expose)
				publishPGPKey := next.Web.Security.PublishPGPKey == nil || *next.Web.Security.PublishPGPKey
				server.SetSecurityPublicKey(filepath.Join(paths.GetConfigDir(), "security", "pgp.pub.asc"), publishPGPKey)
				configureEmail(next)
				applyGeoIPRuntime(next, geoIPManager)
				log.Printf("INFO configuration reloaded")
				if changedKeys := changedConfigKeys(previous, next); len(changedKeys) > 0 {
					recordConfigFileChanged(changedKeys)
				}
			},
			OnError: func(reloadErr error) {
				var rejected *config.ReloadRejectedError
				if errors.As(reloadErr, &rejected) {
					log.Printf("ERROR config.reload_rejected rejected_keys=%q", rejected.Keys)
					recordConfigReloadRejected(rejected.Keys)
					return
				}
				log.Printf("WARN configuration reload failed: %v", reloadErr)
			},
		})
	}()
	select {
	case <-watcherStarted:
	case watcherErr := <-watcherDone:
		stopConfigWatcher()
		exitWithErrorf("start configuration watcher: %v", watcherErr)
	}

	servers := []*http.Server{httpSrv, httpsSrv}
	privilegedListeners, listenerErr := listenersForServers(servers, privilegedByPort)
	if listenerErr != nil {
		exitWithErrorf("prepare pre-bound listeners: %v", listenerErr)
	}
	if debugEnabled {
		log.Printf("INFO diagnostics enabled mode=%s", cfg.Server.Mode)
	}
	recordAuditEvent("server.started", "server", "info", "success", map[string]any{"version": effectiveVersion(), "mode": cfg.Server.Mode})
	notifyOperatorEvent("startup", "Server Started", "", "info")
	notifyUpdateNotice(paths.GetDataDir())
	serverContext := runtimeOption.ServiceContext
	if serverContext == nil {
		serverContext = context.Background()
	}
	readyServerCount := 0
	for _, candidate := range servers {
		if candidate != nil {
			readyServerCount++
		}
	}
	readyServers := 0
	onServerReady := func(address string) {
		if runtimeOption.OnReady != nil {
			runtimeOption.OnReady(address)
		}
		readyServers++
		if httpsSrv != nil && readyServers == readyServerCount {
			healthListenerURL.Store(selfHealthURL(address, true, cfg.Server.BaseURL, cfg.Server.APIVersion))
		} else if httpsSrv == nil {
			healthListenerURL.Store(selfHealthURL(address, false, cfg.Server.BaseURL, cfg.Server.APIVersion))
		}
		if readyServers == readyServerCount {
			if updateAttempt != "" {
				if err := updateclient.MarkReady(paths.GetDataDir(), updateAttempt); err != nil {
					log.Printf("ERROR update readiness marker could not be written: %s", metrics.SanitizeLogMessage(err.Error()))
					os.Exit(1)
				}
				if updateReadyTimer != nil {
					updateReadyTimer.Stop()
				}
				if !startedElevated && (runtime.GOOS != "windows" || !svcmgr.IsWindowsServiceProcess()) {
					executable, err := os.Executable()
					if err == nil {
						executable, err = filepath.EvalSymlinks(executable)
					}
					previousVersion := "unknown"
					if err == nil {
						if previous, _, exists, pendingErr := updateclient.PendingVersions(executable); pendingErr == nil && exists {
							previousVersion = previous
						}
					}
					if err == nil {
						err = updateclient.FinalizeCandidate(executable, paths.GetDataDir(), updateAttempt)
					}
					if err != nil {
						log.Printf("ERROR finalize user update after readiness: %s", metrics.SanitizeLogMessage(err.Error()))
						os.Exit(1)
					}
					recordAuditEvent("update.installed", "update", "info", "success", map[string]any{"previous_version": previousVersion, "new_version": updateAttempt})
					notifyOperatorEventWithDetails("update.installed", "Update installed", "The server update is ready and running.", "info", map[string]any{"previous_version": previousVersion, "new_version": updateAttempt})
				}
			}
			waitForStartupOverlayAddresses(torManager, currentI2PManager(), i2pEnabled.Load())
			bannerText, bannerInfo := renderStartupBanner(cfg, listenerPorts, torManager, currentI2PManager(), i2pEnabled.Load())
			overlayBannerState.Lock()
			overlayBannerState.printed = true
			overlayBannerState.onion = bannerInfo.OnionAddress
			overlayBannerState.i2p = bannerInfo.I2PAddress
			overlayBannerState.Unlock()
			if strings.TrimSpace(bannerText) != "" {
				if err := writeStartupOutput(bannerText, ""); err != nil {
					log.Printf("WARN startup banner could not be written: %v", err)
				}
			}
		}
	}
	runErr := run(serverContext, cfg, servers, updateRestartRequested, onServerReady, timeoutReloads, mergeListenerOverrides(privilegedListeners, runtimeOption.Listener)...)
	restartForUpdate := errors.Is(runErr, errRestartRequested)
	shutdownReason := "signal"
	if restartForUpdate {
		shutdownReason = "update restart"
	}
	notifyOperatorEvent("shutdown", "Server Stopped", shutdownReason, "info")
	recordAuditEvent("server.stopped", "server", "info", "success", map[string]any{"restart_requested": restartForUpdate})
	if runErr != nil && !restartForUpdate {
		log.Printf("ERROR server stopped unexpectedly: %v", runErr)
		stopConfigWatcher()
		if watcherErr := <-watcherDone; watcherErr != nil {
			log.Printf("WARN configuration watcher stopped: %v", watcherErr)
		}
		cancelTaskContext()
		cancelOverlays()
		if manager := currentI2PManager(); manager != nil {
			_ = manager.Close()
		}
		if torManager != nil {
			_ = torManager.Close()
		}
		outbound.SetTorRoute(false, nil)
		sched.Stop()
		if auditChainEvents != nil {
			close(auditChainEvents)
			<-auditChainEventsDone
		}
		if auditWriter != nil {
			_ = auditWriter.Close()
			auditWriter = nil
		}
		activeLogOutputs.Store(nil)
		_ = logOutputs.Close()
		log.SetOutput(originalLogOutput)
		removePIDFile()
		_ = geoIPManager.Close()
		rateLimitCacheMu.Lock()
		routes.SetRateLimitCounter(nil)
		if rateLimitCache != nil {
			_ = rateLimitCache.Close()
			rateLimitCache = nil
		}
		rateLimitCacheMu.Unlock()
		usageFlushContext, usageFlushCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := flushTokenUsage(usageFlushContext); err != nil {
			log.Printf("WARN token usage shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
		usageFlushCancel()
		if databaseReady.Load() {
			if err := routes.FlushRateLimitFallback(usageFlushContext); err != nil {
				log.Printf("WARN rate-limit fallback shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
			}
			statsFlushContext, statsFlushCancel := context.WithTimeout(context.Background(), 15*time.Second)
			if err := flushHealthStats(statsFlushContext); err != nil {
				log.Printf("WARN health request statistics shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
			}
			statsFlushCancel()
		}
		stopLoki()
		close(metricsDone)
		lokiSink.Close()
		<-healthStatsDone
		<-rateLimitFlushDone
		_ = stateStore.Checkpoint(context.Background())
		_ = stateStore.Close()
		os.Exit(1)
	}
	stopConfigWatcher()
	if watcherErr := <-watcherDone; watcherErr != nil {
		log.Printf("WARN configuration watcher stopped: %v", watcherErr)
	}
	cancelTaskContext()
	cancelOverlays()

	// Stop scheduler
	schedulerShutdownCtx, schedulerShutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := sched.Shutdown(schedulerShutdownCtx); err != nil {
		log.Printf("WARN scheduler shutdown did not finish cleanly: %v", err)
	}
	schedulerShutdownCancel()
	log.Printf("INFO scheduler stopped")
	if manager := currentI2PManager(); manager != nil {
		if err := manager.Close(); err != nil {
			log.Printf("WARN I2P shutdown failed: %v", err)
		}
	}
	if torManager != nil {
		if err := torManager.Close(); err != nil {
			log.Printf("WARN Tor shutdown failed: %v", err)
		}
	}
	outbound.SetTorRoute(false, nil)
	if auditChainEvents != nil {
		close(auditChainEvents)
		<-auditChainEventsDone
	}
	if auditWriter != nil {
		if err := auditWriter.Close(); err != nil {
			log.Printf("WARN audit log close failed")
		}
		auditWriter = nil
	}
	activeLogOutputs.Store(nil)
	if err := logOutputs.Close(); err != nil {
		log.Printf("WARN log files close failed")
	}
	log.SetOutput(originalLogOutput)
	server.SetHealthOperationalState("shutting_down", false, nil)

	// Create context with timeout for final persistence and subsystem shutdown.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := flushTokenUsage(ctx); err != nil {
		log.Printf("WARN token usage shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
	}
	if databaseReady.Load() {
		if err := routes.FlushRateLimitFallback(ctx); err != nil {
			log.Printf("WARN rate-limit fallback shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
		if err := flushHealthStats(ctx); err != nil {
			log.Printf("WARN health request statistics shutdown flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
	}
	stopLoki()
	close(metricsDone)
	lokiSink.Close()
	<-healthStatsDone
	<-rateLimitFlushDone

	if err := stateStore.Checkpoint(ctx); err != nil {
		log.Printf("WARN database checkpoint failed")
	}
	if err := geoIPManager.Close(); err != nil {
		log.Printf("WARN GeoIP database close failed")
	}
	rateLimitCacheMu.Lock()
	routes.SetRateLimitCounter(nil)
	if rateLimitCache != nil {
		if err := rateLimitCache.Close(); err != nil {
			log.Printf("WARN external rate-limit cache close failed")
		}
		rateLimitCache = nil
	}
	rateLimitCacheMu.Unlock()
	if err := stateStore.Close(); err != nil {
		log.Printf("WARN database close failed")
	}
	if systemMetrics != nil {
		systemMetrics.Stop()
	}

	// Remove PID file
	removePIDFile()
	if restartForUpdate {
		os.Exit(75)
	}

	log.Printf("INFO server stopped gracefully")
}

var errRestartRequested = errors.New("update restart requested")

type listenerBroker struct {
	listener  net.Listener
	stopped   chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	active    *brokerListener
	acceptErr error
	closeErr  error
}

type brokerListener struct {
	broker      *listenerBroker
	connections chan net.Conn
	closed      chan struct{}
	closeOnce   sync.Once
	inflight    sync.WaitGroup
}

type serverGeneration struct {
	server   *http.Server
	listener *brokerListener
	broker   *listenerBroker
	tls      bool
}

func newListenerBroker(listener net.Listener) *listenerBroker {
	broker := &listenerBroker{
		listener: listener, stopped: make(chan struct{}), done: make(chan struct{}),
	}
	go broker.accept()
	return broker
}

func (broker *listenerBroker) accept() {
	defer close(broker.done)
	for {
		connection, err := broker.listener.Accept()
		if err != nil {
			var networkErr net.Error
			if errors.As(err, &networkErr) && networkErr.Timeout() {
				select {
				case <-broker.stopped:
					return
				case <-time.After(50 * time.Millisecond):
					continue
				}
			}
			broker.mu.Lock()
			broker.acceptErr = err
			broker.mu.Unlock()
			return
		}
		broker.mu.Lock()
		active := broker.active
		if active != nil {
			active.inflight.Add(1)
		}
		broker.mu.Unlock()
		if active == nil {
			_ = connection.Close()
			continue
		}
		select {
		case active.connections <- connection:
			select {
			case <-active.closed:
				_ = connection.Close()
			default:
			}
		case <-active.closed:
			_ = connection.Close()
		case <-broker.stopped:
			_ = connection.Close()
			active.inflight.Done()
			return
		}
		active.inflight.Done()
	}
}

func (broker *listenerBroker) newListener() *brokerListener {
	listener := &brokerListener{broker: broker, connections: make(chan net.Conn, 128), closed: make(chan struct{})}
	broker.mu.Lock()
	previous := broker.active
	broker.active = listener
	broker.mu.Unlock()
	if previous != nil {
		for {
			select {
			case connection := <-previous.connections:
				select {
				case listener.connections <- connection:
				default:
					_ = connection.Close()
				}
			default:
				return listener
			}
		}
	}
	return listener
}

func (listener *brokerListener) Accept() (net.Conn, error) {
	select {
	case <-listener.closed:
		return nil, net.ErrClosed
	default:
	}
	select {
	case <-listener.closed:
		return nil, net.ErrClosed
	case connection := <-listener.connections:
		select {
		case <-listener.closed:
			_ = connection.Close()
			return nil, net.ErrClosed
		default:
			return connection, nil
		}
	case <-listener.broker.done:
		select {
		case connection := <-listener.connections:
			select {
			case <-listener.closed:
				_ = connection.Close()
				return nil, net.ErrClosed
			default:
				return connection, nil
			}
		default:
		}
		listener.broker.mu.Lock()
		err := listener.broker.acceptErr
		listener.broker.mu.Unlock()
		if err == nil {
			err = net.ErrClosed
		}
		return nil, err
	}
}

func (listener *brokerListener) Close() error {
	listener.closeOnce.Do(func() {
		listener.broker.mu.Lock()
		if listener.broker.active == listener {
			listener.broker.active = nil
		}
		close(listener.closed)
		listener.broker.mu.Unlock()
		listener.inflight.Wait()
		for {
			select {
			case connection := <-listener.connections:
				_ = connection.Close()
			default:
				return
			}
		}
	})
	return nil
}

func (listener *brokerListener) Addr() net.Addr { return listener.broker.listener.Addr() }

func (broker *listenerBroker) Close() error {
	broker.closeOnce.Do(func() {
		close(broker.stopped)
		broker.closeErr = broker.listener.Close()
	})
	<-broker.done
	return broker.closeErr
}

func queueRequestLimitsReload(reloads chan config.RequestLimitsConfig, limits config.RequestLimitsConfig) {
	select {
	case reloads <- limits:
		return
	default:
	}
	select {
	case <-reloads:
	default:
	}
	select {
	case reloads <- limits:
	default:
	}
}

func serverWithRequestLimits(previous *http.Server, limits config.RequestLimitsConfig) *http.Server {
	return server.WithRequestLimits(previous, limits)
}

func startServerGeneration(generation serverGeneration, serverErrors chan<- error) {
	go func() {
		var listener net.Listener = generation.listener
		if generation.tls {
			listener = tls.NewListener(listener, generation.server.TLSConfig)
		}
		if err := generation.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case serverErrors <- err:
			default:
			}
		}
	}()
}

func shutdownServerGeneration(ctx context.Context, generation serverGeneration) error {
	if err := generation.server.Shutdown(ctx); err != nil {
		_ = generation.server.Close()
		return err
	}
	return nil
}

func run(ctx context.Context, configuration *config.ServerConfig, servers []*http.Server, updateRestartRequested <-chan struct{}, onReady func(string), timeoutReloads <-chan config.RequestLimitsConfig, listenerOverrides ...net.Listener) error {
	if ctx == nil {
		return errors.New("server context is required")
	}
	if configuration == nil {
		return errors.New("server configuration is required")
	}
	if len(servers) == 0 {
		return errors.New("at least one HTTP server is required")
	}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, shutdownSignals()...)
	defer signal.Stop(quit)

	generations := make([]serverGeneration, 0, len(servers))
	brokers := make([]*listenerBroker, 0, len(servers))
	serverErrors := make(chan error, len(servers)*4+4)
	listenerIndex := 0
	for _, server := range servers {
		if server == nil {
			continue
		}
		var listener net.Listener
		if listenerIndex < len(listenerOverrides) && listenerOverrides[listenerIndex] != nil {
			listener = listenerOverrides[listenerIndex]
		} else {
			var err error
			listener, err = net.Listen("tcp", server.Addr)
			if err != nil {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
				for _, generation := range generations {
					_ = shutdownServerGeneration(shutdownCtx, generation)
				}
				shutdownCancel()
				for _, opened := range brokers {
					_ = opened.Close()
				}
				return fmt.Errorf("listen on %s: %w", server.Addr, err)
			}
		}
		listenerIndex++
		broker := newListenerBroker(listener)
		generation := serverGeneration{server: server, listener: broker.newListener(), broker: broker, tls: server.TLSConfig != nil}
		brokers = append(brokers, broker)
		generations = append(generations, generation)
		log.Printf("INFO server listener ready address=%q", listener.Addr().String())
		startServerGeneration(generation, serverErrors)
	}
	if len(generations) == 0 {
		return errors.New("at least one HTTP listener is required")
	}
	if onReady != nil {
		for _, generation := range generations {
			onReady(generation.listener.Addr().String())
		}
	}

	var runErr error
	running := true
	for running {
		select {
		case <-ctx.Done():
			running = false
		case sig := <-quit:
			switch classifyServerSignal(sig) {
			case signalActionReopenLogs:
				if err := reopenConfiguredLogs(); err != nil {
					log.Printf("WARN signal=SIGUSR1 action=reopen_logs result=error error=%q", err.Error())
				} else {
					log.Printf("INFO signal=SIGUSR1 action=reopen_logs result=success")
				}
			case signalActionDumpStatus:
				dumpServerStatus()
			default:
				log.Printf("INFO signal_received signal=%v action=graceful_shutdown", sig)
				running = false
			}
		case <-updateRestartRequested:
			runErr = errRestartRequested
			log.Printf("INFO update restart requested; shutting down with exit status 75")
			running = false
		case runErr = <-serverErrors:
			running = false
		case limits, open := <-timeoutReloads:
			if !open {
				timeoutReloads = nil
				continue
			}
			previous := append([]serverGeneration(nil), generations...)
			next := make([]serverGeneration, len(generations))
			for index, generation := range generations {
				next[index] = serverGeneration{
					server:   serverWithRequestLimits(generation.server, limits),
					listener: generation.broker.newListener(), broker: generation.broker, tls: generation.tls,
				}
				startServerGeneration(next[index], serverErrors)
			}
			generations = next
			reloadCtx, reloadCancel := context.WithTimeout(context.Background(), 30*time.Second)
			for _, generation := range previous {
				if err := shutdownServerGeneration(reloadCtx, generation); err != nil {
					log.Printf("WARN graceful HTTP timeout reload did not drain cleanly: %v", err)
				}
			}
			reloadCancel()
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, generation := range generations {
		if err := shutdownServerGeneration(shutdownCtx, generation); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("shutdown %s: %w", generation.server.Addr, err))
		}
	}
	for _, broker := range brokers {
		if err := broker.Close(); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close listener broker: %w", err))
		}
	}
	return runErr
}

func securityHeaderSettingsFromConfig(source *config.ServerConfig) routes.SecurityHeaderSettings {
	if source == nil {
		return routes.SecurityHeaderSettings{}
	}
	csp := source.Web.CSP
	settings := routes.SecurityHeaderSettings{
		HSTSEnabled:           source.Web.HSTS.Enabled,
		HSTSIncludeSubdomains: source.Web.HSTS.IncludeSubdomains,
		HSTSPreload:           source.Web.HSTS.Preload,
		HSTSMaxAge:            source.Web.HSTS.MaxAgeSeconds,
		COOP:                  source.Web.Headers.COOP, COEP: source.Web.Headers.COEP, CORP: source.Web.Headers.CORP,
		CrossDomainPolicies: source.Web.Headers.CrossDomainPolicies,
		DNSPrefetchControl:  source.Web.Headers.DNSPrefetchControl,
		OriginAgentCluster:  source.Web.Headers.OriginAgentCluster,
		CSPEnabled:          csp.Enabled, CSPMode: csp.Mode, CSPReportsEnabled: csp.ReportsEnabled,
		HonorSecGPC: source.Web.Headers.HonorSecGPC, HonorDNT: source.Web.Headers.HonorDNT,
		SecFetchValidation:       source.Web.Headers.SecFetchValidation,
		ServerTimingInDebugOnly:  source.Web.Headers.ServerTimingInDebugOnly,
		ReportRateLimitPerMinute: source.Web.Reports.RateLimitPerMinute,
		ReportRateLimitIPBurst:   source.Web.Reports.RateLimitIPBurst,
		CSPReportsSampleRate:     csp.ReportsSampleRate,
		NEL:                      routes.NELHeaderSettings{Enabled: source.Web.Headers.NEL.Enabled, IncludeSubdomains: source.Web.Headers.NEL.IncludeSubdomains, MaxAge: source.Web.Headers.NEL.MaxAgeSeconds, SampleRate: source.Web.Headers.NEL.SampleRate},
		CSPDirectives:            map[string]routes.CSPDirectiveSetting{},
	}
	if settings.CSPMode == "" && (source.Server.Mode == "development" || source.Server.Mode == "debug") {
		settings.CSPMode = "report-only"
	}
	settings.CSPDirectives["default_src"] = routes.CSPDirectiveSetting{Override: csp.DefaultSrcOverride, Extra: csp.DefaultSrcExtra}
	settings.CSPDirectives["script_src"] = routes.CSPDirectiveSetting{Override: csp.ScriptSrcOverride, Extra: csp.ScriptSrcExtra}
	settings.CSPDirectives["style_src"] = routes.CSPDirectiveSetting{Override: csp.StyleSrcOverride, Extra: csp.StyleSrcExtra}
	settings.CSPDirectives["img_src"] = routes.CSPDirectiveSetting{Override: csp.ImgSrcOverride, Extra: csp.ImgSrcExtra}
	settings.CSPDirectives["font_src"] = routes.CSPDirectiveSetting{Override: csp.FontSrcOverride, Extra: csp.FontSrcExtra}
	settings.CSPDirectives["connect_src"] = routes.CSPDirectiveSetting{Override: csp.ConnectSrcOverride, Extra: csp.ConnectSrcExtra}
	settings.CSPDirectives["media_src"] = routes.CSPDirectiveSetting{Override: csp.MediaSrcOverride, Extra: csp.MediaSrcExtra}
	settings.CSPDirectives["worker_src"] = routes.CSPDirectiveSetting{Override: csp.WorkerSrcOverride, Extra: csp.WorkerSrcExtra}
	settings.CSPDirectives["manifest_src"] = routes.CSPDirectiveSetting{Override: csp.ManifestSrcOverride, Extra: csp.ManifestSrcExtra}
	settings.CSPDirectives["frame_src"] = routes.CSPDirectiveSetting{Override: csp.FrameSrcOverride, Extra: csp.FrameSrcExtra}
	settings.CSPDirectives["frame_ancestors"] = routes.CSPDirectiveSetting{Override: csp.FrameAncestorsOverride, Extra: csp.FrameAncestorsExtra}
	settings.CSPDirectives["base_uri"] = routes.CSPDirectiveSetting{Override: csp.BaseURIOverride, Extra: csp.BaseURIExtra}
	settings.CSPDirectives["form_action"] = routes.CSPDirectiveSetting{Override: csp.FormActionOverride, Extra: csp.FormActionExtra}
	settings.CSPDirectives["object_src"] = routes.CSPDirectiveSetting{Override: csp.ObjectSrcOverride, Extra: csp.ObjectSrcExtra}
	return settings
}

func webPrivacySettings(source config.PrivacyConfig) server.PrivacySettings {
	settings := server.PrivacySettings{
		Sold:              source.Data.Sold,
		StoredOnServer:    source.Data.StoredOnServer == nil || *source.Data.StoredOnServer,
		ExportAvailable:   source.Retention.ExportAvailable == nil || *source.Retention.ExportAvailable,
		DeletionAvailable: source.Retention.DeletionAvailable == nil || *source.Retention.DeletionAvailable,
		ConsentMessage:    source.Consent.Message, PolicyText: source.Consent.PolicyText, PolicyURL: source.Consent.PolicyURL,
		DeclineText: source.Consent.ButtonsDecline, AcceptText: source.Consent.ButtonsAccept,
		PreferencesText:    source.Consent.PreferencesText,
		ShowConsent:        source.Consent.ShowUntilAcknowledged == nil || *source.Consent.ShowUntilAcknowledged,
		ShowPreferences:    source.Consent.ShowPreferences == nil || *source.Consent.ShowPreferences,
		PreferencesEnabled: source.Cookies.PreferencesEnabled == nil || *source.Cookies.PreferencesEnabled,
		AnalyticsEnabled:   source.Cookies.AnalyticsEnabled == nil || *source.Cookies.AnalyticsEnabled,
	}
	switch value := source.Retention.Period.(type) {
	case string:
		settings.RetentionPeriod = value
	case map[string]interface{}:
		settings.RetentionPeriods = make(map[string]string, len(value))
		for language, entry := range value {
			if text, ok := entry.(string); ok {
				settings.RetentionPeriods[language] = text
			}
		}
	}
	for _, entry := range source.Data.Sharing {
		settings.Sharing = append(settings.Sharing, server.PrivacySharing{Condition: entry.Condition, When: entry.When, Data: entry.Data})
	}
	for _, entry := range source.ThirdParty.Services {
		settings.ThirdParty = append(settings.ThirdParty, server.PrivacyService{Name: entry.Name, Purpose: entry.Purpose, DataSent: entry.DataSent, PolicyURL: entry.PolicyURL})
	}
	if source.Data.Sold {
		settings.ConsentMessage = source.Consent.MessageIfSold
	}
	return settings
}

func normalizeOptionalUpdateArg(args []string) {
	for i := 1; i < len(args); i++ {
		if args[i] != "--update" {
			continue
		}
		if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") {
			args[i] = "--update=yes"
		}
		return
	}
}

func shouldLogUpdateNotice(dataDir, version string) bool {
	if strings.TrimSpace(version) == "" {
		return false
	}
	path := filepath.Join(dataDir, "update", "last-notified-version")
	if previous, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(previous)) == version {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return true
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return true
	}
	if err := os.WriteFile(path, []byte(version+"\n"), 0o600); err != nil {
		return true
	}
	return true
}

func updateManualCommand() string {
	return manualUpdateCommand(paths.IsSystemMode(), runtime.GOOS == "windows")
}

func manualUpdateCommand(systemInstall, windows bool) string {
	command := "jokes --update yes"
	if systemInstall && !windows {
		return "sudo " + command
	}
	return command
}

func binaryName() string {
	if len(os.Args) > 0 && strings.TrimSpace(os.Args[0]) != "" {
		return filepath.Base(os.Args[0])
	}
	return ProjectName
}

func sqlitePath(databaseURL string) (string, error) {
	value := strings.TrimSpace(databaseURL)
	if value == "" {
		return "", fmt.Errorf("database URL is empty")
	}
	if !strings.HasPrefix(strings.ToLower(value), "file:") {
		return paths.SafeDirPath(value)
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" || parsed.RawQuery != "" || parsed.User != nil {
		return "", fmt.Errorf("file URL must name a local path without credentials or query options")
	}
	if parsed.Path == "" {
		return "", fmt.Errorf("file URL has no path")
	}
	return paths.SafeDirPath(parsed.Path)
}

func applyPathOverrides() error {
	overrides := []struct {
		name  string
		value *string
	}{
		{name: "CONFIG_DIR", value: &configDir},
		{name: "DATA_DIR", value: &dataDir},
		{name: "CACHE_DIR", value: &cacheDir},
		{name: "BACKUP_DIR", value: &backupDir},
		{name: "LOG_DIR", value: &logDir},
		{name: "PID_FILE", value: &pidFile},
		{name: "DATABASE_DIR"},
	}
	for _, override := range overrides {
		value := ""
		if override.value != nil {
			value = *override.value
		}
		if value == "" {
			value = os.Getenv(override.name)
		}
		if value == "" {
			continue
		}
		safe, err := paths.SafeDirPath(value)
		if err != nil {
			return fmt.Errorf("%s: %w", override.name, err)
		}
		if override.value != nil {
			*override.value = safe
		}
		if err := os.Setenv(override.name, safe); err != nil {
			return fmt.Errorf("set %s: %w", override.name, err)
		}
	}
	return nil
}

func applyStartupPathOverrides(settings config.StartupSettings) error {
	for _, override := range []struct {
		name       string
		cliValue   string
		configPath string
	}{
		{name: "DATA_DIR", cliValue: dataDir, configPath: settings.DataDir},
		{name: "CACHE_DIR", cliValue: cacheDir, configPath: settings.CacheDir},
		{name: "LOG_DIR", cliValue: logDir, configPath: settings.LogDir},
		{name: "BACKUP_DIR", cliValue: backupDir, configPath: settings.BackupDir},
	} {
		if override.cliValue != "" || os.Getenv(override.name) != "" || override.configPath == "" {
			continue
		}
		if err := os.Setenv(override.name, override.configPath); err != nil {
			return fmt.Errorf("set %s: %w", override.name, err)
		}
	}
	return nil
}

type startupPathEnvironmentValue struct {
	value string
	set   bool
}

func captureStartupPathEnvironment() map[string]startupPathEnvironmentValue {
	values := make(map[string]startupPathEnvironmentValue, 4)
	for _, name := range []string{"DATA_DIR", "CACHE_DIR", "LOG_DIR", "BACKUP_DIR"} {
		value, set := os.LookupEnv(name)
		values[name] = startupPathEnvironmentValue{value: value, set: set}
	}
	return values
}

func restoreStartupPathEnvironment(values map[string]startupPathEnvironmentValue) {
	for name, value := range values {
		if value.set {
			_ = os.Setenv(name, value.value)
		} else {
			_ = os.Unsetenv(name)
		}
	}
}

func auditSecretGenerated(store *database.Store, key string) error {
	err := store.Write(context.Background(), func(tx *sql.Tx) error {
		details := fmt.Sprintf(`{"key":%q}`, key)
		_, err := tx.ExecContext(context.Background(), `INSERT INTO audit_log(timestamp, level, category, action, target_type, target_id, details, success) VALUES(?, 'info', 'config', 'config.secret_generated', 'secret', ?, ?, 1)`, time.Now().UTC().Unix(), key, details)
		return err
	})
	if err == nil {
		recordAuditEvent("config.secret_generated", "config", "info", "success", map[string]any{"key": key})
	}
	return err
}

func recordAuditEvent(eventName, category, severity, result string, details map[string]any) {
	if auditWriter == nil {
		return
	}
	if configuration := currentConfig(); configuration != nil {
		policy := configuration.Server.Logs.Effective("audit")
		eventCategory := category
		if eventCategory == "config" {
			eventCategory = "configuration"
		}
		if policy.Events != nil {
			if enabled, exists := policy.Events[eventCategory]; exists && !enabled {
				return
			}
		}
	}
	if severity == "warning" {
		severity = "warn"
	}
	if category == "" {
		category = "system"
	}
	if _, err := appendAuditEvent(auditlog.Event{
		Event: eventName, Category: category, Severity: severity,
		Actor: auditlog.Actor{Type: "system"}, Details: details, Result: result,
	}); err != nil {
		log.Printf("WARN audit append failed event=%s", eventName)
	}
}

func recordConfigFileChanged(changedKeys []string) {
	appendConfigAuditEvent("config.file_changed", "configuration", "info", "success", map[string]any{"changed_keys": changedKeys})
}

func recordConfigReloadRejected(rejectedKeys []string) {
	details := map[string]any{"rejected_keys": append([]string{}, rejectedKeys...)}
	appendConfigAuditEvent("config.reload_rejected", "configuration", "critical", "failure", details)
}

func appendConfigAuditEvent(eventName, category, severity, result string, details map[string]any) {
	if auditWriter == nil {
		return
	}
	if configuration := currentConfig(); configuration != nil {
		policy := configuration.Server.Logs.Effective("audit")
		eventCategory := category
		if eventCategory == "config" {
			eventCategory = "configuration"
		}
		if policy.Events != nil {
			if enabled, exists := policy.Events[eventCategory]; exists && !enabled {
				return
			}
		}
	}
	if _, err := appendAuditEvent(auditlog.Event{
		Event: eventName, Category: category, Severity: severity,
		Actor: auditlog.Actor{Type: "system"}, Details: details,
		Source: "config_file", Result: result,
	}); err != nil {
		log.Printf("WARN audit append failed event=%s", eventName)
	}
}

func appendAuditEvent(event auditlog.Event) (string, error) {
	event = auditlog.SanitizeEvent(event)
	id, err := auditWriter.Append(event)
	if err != nil {
		return "", err
	}
	event.ID = id
	if event.Time == "" {
		event.Time = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if encoded, encodeErr := json.Marshal(event); encodeErr == nil {
		if outputs := activeLogOutputs.Load(); outputs != nil {
			outputs.WriteRemote("audit", encoded)
		}
	}
	return id, nil
}

type auditRemoteAddress string

func (address auditRemoteAddress) Network() string { return "tcp" }
func (address auditRemoteAddress) String() string  { return string(address) }

func recordConsentAuditEvent(request *http.Request, consentType string, value any) error {
	if auditWriter == nil {
		return errors.New("audit log unavailable")
	}
	configuration := currentConfig()
	policyVersion := "1"
	if configuration != nil && strings.TrimSpace(configuration.Privacy.Consent.PolicyVersion) != "" {
		policyVersion = configuration.Privacy.Consent.PolicyVersion
	}
	actor := auditlog.Actor{Type: "anonymous"}
	clientIP := "invalid IP"
	if request != nil {
		if identity, err := server.IdentifyOwnerCookie(request.Context(), request); err == nil && identity.OwnerID != "" {
			actor.Type = "owner"
			actor.ID = identity.OwnerID
		}
		network := server.RequestOverlayNetwork(request)
		if network == "" {
			network = server.OverlayRequestKind(request.Host)
		}
		if network == "tor" {
			if circuit, ok := overlay.TorCircuitID(auditRemoteAddress(request.RemoteAddr)); ok && circuit != "" {
				clientIP = "tor:" + circuit
			} else {
				clientIP = "tor"
			}
		} else if address := server.ResolveClientIP(request); address != nil {
			clientIP = anonymizeAuditIP(address)
		}
	}
	actor.IP = clientIP
	actor.UserAgent = requestAuditUserAgent(configuration, request)
	_, err := appendAuditEvent(auditlog.Event{
		Event: "compliance.consent_updated", Category: "compliance", Severity: "info",
		Actor: actor, Source: "web", Result: "success",
		Details: map[string]any{"consent_type": consentType, "new_value": value, "policy_version": policyVersion},
	})
	return err
}

func recordRequestSecurityAuditEvent(request *http.Request, eventName string, details map[string]any) error {
	if auditWriter == nil {
		return errors.New("audit log unavailable")
	}
	if configuration := currentConfig(); configuration != nil {
		policy := configuration.Server.Logs.Effective("audit")
		if policy.Events != nil {
			if enabled, exists := policy.Events["security"]; exists && !enabled {
				return nil
			}
		}
	}
	actor := auditlog.Actor{Type: "anonymous"}
	source := "web"
	clientIP := "invalid IP"
	if request != nil {
		path := request.URL.Path
		if path == "/api" || strings.HasPrefix(path, "/api/") || path == "/graphql" {
			source = "api"
		}
		if path == "/mcp" || path == "/api/mcp" {
			source = "mcp"
		}
		bearer := ""
		if parts := strings.Fields(request.Header.Get("Authorization")); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			bearer = parts[1]
		}
		identity, authErr := server.IdentifyBearer(request.Context(), bearer)
		if authErr == nil && identity.OwnerID != "" {
			actor.Type = "owner"
			actor.ID = identity.OwnerID
		} else if source == "web" {
			if owner, ownerErr := server.IdentifyOwnerCookie(request.Context(), request); ownerErr == nil && owner.OwnerID != "" {
				actor.Type = "owner"
				actor.ID = owner.OwnerID
			}
		}
		network := server.RequestOverlayNetwork(request)
		if network == "" {
			network = server.OverlayRequestKind(request.Host)
		}
		switch network {
		case "tor":
			if circuit, ok := overlay.TorCircuitID(auditRemoteAddress(request.RemoteAddr)); ok && circuit != "" {
				clientIP = "tor:" + circuit
			} else {
				clientIP = "tor"
			}
		case "i2p":
			clientIP = "i2p"
		default:
			if address := server.ResolveClientIP(request); address != nil {
				clientIP = address.String()
			}
		}
	}
	actor.IP = clientIP
	actor.UserAgent = requestAuditUserAgent(currentConfig(), request)
	_, err := appendAuditEvent(auditlog.Event{
		Event: eventName, Category: "security", Severity: "warn", Actor: actor,
		Source: source, Result: "failure", Details: details,
	})
	return err
}

func requestAuditUserAgent(configuration *config.ServerConfig, request *http.Request) string {
	if configuration == nil || request == nil {
		return ""
	}
	policy := configuration.Server.Logs.Effective("audit")
	if policy.IncludeUserAgent == nil || !*policy.IncludeUserAgent {
		return ""
	}
	return request.UserAgent()
}

func anonymizeAuditIP(address net.IP) string {
	parsed, ok := netip.AddrFromSlice(address)
	if !ok {
		return "invalid IP"
	}
	parsed = parsed.Unmap()
	if parsed.Is4() {
		bytes := parsed.As4()
		bytes[3] = 0
		return netip.AddrFrom4(bytes).String()
	}
	return netip.PrefixFrom(parsed, 48).Masked().Addr().String()
}

func recordComplianceStandardChanges(previous, next config.ComplianceConfig) {
	standards := []struct {
		name string
		old  bool
		new  bool
	}{
		{"gdpr", previous.GDPR, next.GDPR}, {"ccpa", previous.CCPA, next.CCPA},
		{"hipaa", previous.HIPAA, next.HIPAA}, {"soc2", previous.SOC2, next.SOC2},
		{"pci_dss", previous.PCIDSS, next.PCIDSS}, {"iso27001", previous.ISO27001, next.ISO27001},
		{"fedramp", previous.FedRAMP, next.FedRAMP}, {"lgpd", previous.LGPD, next.LGPD},
		{"pipeda", previous.PIPEDA, next.PIPEDA}, {"appi", previous.APPI, next.APPI},
		{"pdpa", previous.PDPA, next.PDPA},
	}
	for _, standard := range standards {
		if standard.old == standard.new {
			continue
		}
		event := "compliance.standard_disabled"
		if standard.new {
			event = "compliance.standard_enabled"
		}
		details := map[string]any{"standard": standard.name}
		if standard.new {
			details["enabled_by"] = "configuration"
		} else {
			details["disabled_by"] = "configuration"
		}
		appendConfigAuditEvent(event, "compliance", "info", "success", details)
	}
}

func appendAuditChainBrokenEvent(result auditlog.Verification) {
	filename := filepath.Base(strings.TrimSpace(result.File))
	if filename == "" || filename == "." {
		filename = "audit.log"
	}
	details := map[string]any{"file": filename}
	if result.Line > 0 {
		details["line"] = result.Line
	} else if result.Reason != "" {
		details["reason"] = result.Reason
	} else {
		details["reason"] = "entry_mismatch"
	}
	recordAuditEvent("security.audit_chain_broken", "security", "critical", "failure", details)
}

func recordBlocklistRejected(request *http.Request, sourceID, clientIP, requestPath string) {
	if auditWriter == nil || strings.TrimSpace(clientIP) == "" || clientIP == "invalid IP" {
		return
	}
	requestSource := "web"
	if strings.HasPrefix(requestPath, "/api/") {
		requestSource = "api"
	} else if strings.HasPrefix(requestPath, "/mcp") {
		requestSource = "mcp"
	}
	if _, err := appendAuditEvent(auditlog.Event{
		Event: "security.ip_blocked", Category: "security", Severity: "warn",
		Actor: auditlog.Actor{Type: "anonymous", IP: clientIP, UserAgent: requestAuditUserAgent(currentConfig(), request)}, Source: requestSource, Result: "failure",
		Details: map[string]any{"blocklist_source": sourceID, "path": requestPath},
	}); err != nil {
		log.Printf("WARN audit append failed event=security.ip_blocked")
	}
}

// handleServiceCommand handles --service commands
func handleServiceCommand(cmd string) {
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	if cmd != "--uninstall" {
		reexecuted, err := prepareServicePrivilege(cmd)
		if err != nil {
			exitWithErrorf("%v", err)
		}
		if reexecuted {
			os.Exit(0)
		}
	}

	switch cmd {
	case "start":
		_, _ = consolePrintln("🚀 " + serverT("service.starting"))
		if err := svcmgr.Start(); err != nil {
			exitWithErrorf("%s", serverTF("service.start_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln("✅ " + serverT("service.started"))
	case "stop":
		_, _ = consolePrintln("🛑 " + serverT("service.stopping"))
		if err := svcmgr.Stop(); err != nil {
			exitWithErrorf("%s", serverTF("service.stop_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln("✅ " + serverT("service.stopped"))
	case "restart":
		_, _ = consolePrintln("🔄 " + serverT("service.restarting"))
		if err := svcmgr.Restart(); err != nil {
			exitWithErrorf("%s", serverTF("service.restart_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln("✅ " + serverT("service.restarted"))
	case "reload":
		_, _ = consolePrintln("🔄 " + serverT("service.reloading"))
		if err := svcmgr.Reload(); err != nil {
			exitWithErrorf("%s", serverTF("service.reload_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln("✅ " + serverT("service.configuration_reloaded"))
	case "--install":
		_, _ = consolePrintln("📦 " + serverT("service.installing"))
		if err := svcmgr.Install(); err != nil {
			exitWithErrorf("%s", serverTF("service.install_failed", map[string]string{"error": err.Error()}))
		}
	case "--uninstall":
		if !confirmServiceUninstall() {
			exitWithErrorf("%s", serverT("service.uninstall_cancelled"))
		}
		reexecuted, err := prepareServicePrivilege(cmd)
		if err != nil {
			exitWithErrorf("%v", err)
		}
		if reexecuted {
			os.Exit(0)
		}
		if err := validateServiceDataPaths(); err != nil {
			exitWithErrorf("%s", serverTF("service.validate_paths_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln("🗑️  " + serverT("service.uninstalling"))
		if err := svcmgr.Uninstall(); err != nil {
			exitWithErrorf("%s", serverTF("service.uninstall_failed", map[string]string{"error": err.Error()}))
		}
		if err := svcmgr.RemoveAccount(); err != nil {
			exitWithErrorf("%s", serverTF("service.remove_account_failed", map[string]string{"error": err.Error()}))
		}
		if err := removeServiceData(); err != nil {
			exitWithErrorf("%s", serverTF("service.remove_data_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln(serverTF("service.uninstalled_delete_binary", map[string]string{"path": paths.GetBinaryPath()}))
	case "--disable":
		_, _ = consolePrintln("🚫 " + serverT("service.disabling"))
		if err := svcmgr.Disable(); err != nil {
			exitWithErrorf("%s", serverTF("service.disable_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintln(serverT("service.disabled_keep_data"))
	case "--help", "help":
		printServiceHelp()
	default:
		exitWithUsagef("%s", serverTF("service.unknown", map[string]string{"command": cmd}))
	}
}

var (
	servicePrivilegeElevated       = svcmgr.IsElevated
	servicePrivilegeCanEscalate    = svcmgr.CanEscalate
	servicePrivilegePromptMode     = svcmgr.ElevationPromptMode
	servicePrivilegeExec           = svcmgr.ExecElevated
	serviceUserDefinitionExists    = svcmgr.IsUserServiceInstalled
	serviceSystemDefinitionExists  = svcmgr.IsSystemServiceInstalled
	serviceEscalationConsent       = confirmPrivilegeEscalation
	serviceEscalationAccountNeeded = func(mode string) bool { return runtime.GOOS == "windows" && mode == "console" }
	serviceEscalationAccountPrompt = promptRunAsAccount
)

func prepareServicePrivilege(command string) (bool, error) {
	if servicePrivilegeElevated() {
		return false, nil
	}
	if command == "--help" || command == "help" {
		return false, nil
	}
	install := command == "--install"
	management := install || command == "--uninstall" || command == "--disable" || command == "start" || command == "stop" || command == "restart" || command == "reload"
	if !management {
		return false, nil
	}
	if !install {
		if serviceUserDefinitionExists() {
			return false, nil
		}
		if !serviceSystemDefinitionExists() {
			return false, nil
		}
	}
	mode := servicePrivilegePromptMode()
	if !servicePrivilegeCanEscalate() || mode == "none" || mode == "elevated" {
		if install {
			if runtime.GOOS == "windows" {
				return false, errors.New(serverT("service.install_privilege_windows"))
			}
			return false, nil
		}
		return false, systemServicePrivilegeError()
	}
	if !serviceEscalationConsent(command, mode) {
		if install && runtime.GOOS != "windows" {
			_, _ = consolePrintln("Privilege escalation was declined; installing a user service instead.")
			return false, nil
		}
		return false, errors.New(serverT("service.privilege_declined"))
	}
	runAsUser := ""
	if serviceEscalationAccountNeeded(mode) {
		runAsUser = strings.TrimSpace(serviceEscalationAccountPrompt())
		if runAsUser == "" {
			return false, errors.New(serverT("service.runas_account_required"))
		}
	}
	if err := servicePrivilegeExec(os.Args, runAsUser); err != nil {
		return false, fmt.Errorf("request elevated service operation: %w", err)
	}
	return true, nil
}

func systemServicePrivilegeError() error {
	if runtime.GOOS == "windows" {
		return errors.New(serverT("service.system_privilege_windows"))
	}
	return errors.New(serverT("service.system_privilege_unix"))
}

func confirmPrivilegeEscalation(action, mode string) bool {
	if mode == "gui" {
		return true
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false
	}
	_, _ = consoleFprint(os.Stderr, serverTF("setup.prompts.privilege_escalation", map[string]string{"action": action}))
	var response string
	if _, err := fmt.Fscanln(os.Stdin, &response); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(response), "y") || strings.EqualFold(strings.TrimSpace(response), "yes")
}

func promptRunAsAccount() string {
	_, _ = consoleFprint(os.Stderr, serverT("setup.prompts.windows_account"))
	var account string
	if _, err := fmt.Fscanln(os.Stdin, &account); err != nil {
		return ""
	}
	return strings.TrimSpace(account)
}

// handleMaintenanceCommand handles --maintenance commands
func handleMaintenanceCommand(cmd string, args []string) {
	cmd = strings.ToLower(strings.TrimSpace(cmd))

	switch cmd {
	case "backup":
		if len(args) > 0 && strings.EqualFold(args[0], "test") {
			if len(args) > 2 {
				exitWithErrorf("%s", serverUsage("%s --maintenance backup test [file]", binaryName()))
			}
			path := ""
			if len(args) == 2 {
				path = args[1]
			}
			doBackupTest(path)
			return
		}
		var backupPath string
		filtered := make([]string, 0, len(args))
		for _, arg := range args {
			switch arg {
			case "--include-data":
				includeBackupData = true
			case "--include-ssl":
				includeBackupSSL = true
			default:
				filtered = append(filtered, arg)
			}
		}
		if len(filtered) > 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance backup [filename] [--include-data] [--include-ssl]", binaryName()))
		}
		if len(filtered) == 1 {
			backupPath = filtered[0]
		}
		doBackup(backupPath)
	case "restore":
		var restorePath string
		if len(args) > 0 {
			restorePath = args[0]
		}
		doRestore(restorePath)
	case "update":
		updateCommand := "yes"
		if len(args) > 0 {
			updateCommand = strings.Join(args, " ")
		}
		handleUpdateCommand(updateCommand)
	case "mode":
		if len(args) != 1 {
			exitWithUsagef("%s", serverUsage("%s --maintenance mode <production|development|debug>", binaryName()))
		}
		configuration, err := config.LoadConfig()
		if err != nil {
			exitWithErrorf("load configuration: %v", err)
		}
		if !authorizeServerModeChange(configuration) {
			exitWithErrorf("mode maintenance requires server.operator_token or root")
		}
		setApplicationMode(args[0])
	case "config":
		handleConfigMaintenance(args)
	case "setup":
		runSetupWizard()
	case "security":
		handleSecurityMaintenance(args)
	case "secret":
		handleSecretMaintenance(args)
	case "pgp":
		handlePGPMaintenance(args)
	case "email":
		exitCode, err := handleEmailMaintenance(args)
		if err != nil {
			_, _ = consoleFprintln(os.Stderr, err)
		}
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	case "tor":
		if exitCode := handleTorMaintenanceCommand(args); exitCode != 0 {
			os.Exit(exitCode)
		}
	case "scheduler":
		handleSchedulerMaintenance(args)
	case "token":
		handleTokenMaintenance(args)
	case "data":
		handleDataMaintenance(args)
	case "compliance":
		handleComplianceMaintenance(args)
	default:
		exitWithUsagef("%s", serverTF("unknown_maintenance_command", map[string]string{"command": cmd}))
	}
}

func handleConfigMaintenance(args []string) {
	if len(args) != 1 || !strings.EqualFold(args[0], "show") {
		exitWithUsagef("%s", serverUsage("%s --maintenance config show", binaryName()))
	}
	configuration, err := config.LoadConfigReadOnly()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	overrides := make(map[string]string)
	visited := make(map[string]bool)
	flag.CommandLine.Visit(func(value *flag.Flag) { visited[value.Name] = true })
	for name, key := range map[string]string{
		"port": "server.port", "address": "server.address", "baseurl": "server.base_path",
		"mode": "server.mode", "data": "data.dir", "cache": "cache.dir",
		"log": "logging.dir", "backup": "backup.dir", "config": "config.dir", "color": "output.color",
	} {
		if !visited[name] {
			continue
		}
		overrides[key] = "flag (--" + name + ")"
		switch name {
		case "port":
			configuration.Server.Port = port
		case "address":
			configuration.Server.Address = listenAddr
		case "baseurl":
			configuration.Server.BaseURL = baseURL
		case "mode":
			if normalized, normalizeErr := config.NormalizeMode(modeFlag); normalizeErr == nil {
				configuration.Server.Mode = normalized
			}
		case "data":
			configuration.Data.Dir = dataDir
		case "cache":
			configuration.Server.Cache.Dir = cacheDir
		case "log":
			configuration.Server.Logs.Dir = logDir
		case "backup":
			configuration.Server.Backup.Dir = backupDir
		case "config":
			configuration.ConfigDir.Dir = configDir
		case "color":
			if err := configuration.Output.SetColor(colorFlag); err != nil {
				exitWithErrorf("invalid --color value: %v", err)
			}
		}
	}
	for environment, key := range map[string]string{
		"PORT": "server.port", "LISTEN": "server.address", "MODE": "server.mode",
		"DATA_DIR": "data.dir", "CACHE_DIR": "cache.dir", "LOG_DIR": "logging.dir",
		"BACKUP_DIR": "backup.dir", "CONFIG_DIR": "config.dir",
		strings.ToUpper(paths.GetInternalName()) + "_OUTPUT_COLOR": "output.color",
		strings.ToUpper(paths.GetInternalName()) + "_OUTPUT_EMOJI": "output.emoji",
	} {
		if !visited[map[string]string{"PORT": "port", "LISTEN": "address", "MODE": "mode", "DATA_DIR": "data", "CACHE_DIR": "cache", "LOG_DIR": "log", "BACKUP_DIR": "backup", "CONFIG_DIR": "config"}[environment]] && os.Getenv(environment) != "" {
			if overrides[key] == "" {
				overrides[key] = "environment (" + environment + ")"
			}
		}
	}
	if os.Getenv("DATABASE_DIR") != "" {
		overrides["environment.DATABASE_DIR"] = "environment"
	}
	for name, key := range map[string]string{
		"DOMAIN": "environment.DOMAIN", "HOSTNAME": "environment.HOSTNAME",
		"TZ": "environment.TZ", "NO_COLOR": "environment.NO_COLOR", "TERM": "environment.TERM",
	} {
		if value := os.Getenv(name); value != "" {
			overrides[key] = "environment"
		}
	}
	lines, err := config.MaintenanceConfigReport(configuration, overrides)
	if err != nil {
		exitWithErrorf("format configuration: %v", err)
	}
	for _, line := range lines {
		if _, err := consolePrintln(line); err != nil {
			exitWithErrorf("write configuration output: %v", err)
		}
	}
}

func printServiceHelp() {
	_, _ = consolePrintln(serverT("service.help.title"))
	_, _ = consolePrintln("  start       " + serverT("service.help.start"))
	_, _ = consolePrintln("  stop        " + serverT("service.help.stop"))
	_, _ = consolePrintln("  restart     " + serverT("service.help.restart"))
	_, _ = consolePrintln("  reload      " + serverT("service.help.reload"))
	_, _ = consolePrintln("  --install   " + serverT("service.help.install"))
	_, _ = consolePrintln("  --uninstall " + serverT("service.help.uninstall"))
	_, _ = consolePrintln("  --disable   " + serverT("service.help.disable"))
	_, _ = consolePrintln("  --help      " + serverT("service.help.help"))
	_, _ = consolePrintln()
	_, _ = consolePrintln(serverT("service.current_status"))
	printServiceStatus()
	_, _ = consolePrintf("%s\n", serverT("help.service_exit_codes"))
}

func printServiceStatus() {
	status, err := svcmgr.GetStatus()
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, "  "+serverTF("service.status_unavailable", map[string]string{"error": err.Error()}))
		return
	}
	installed := serverT("service.not_installed")
	if status.Installed {
		installed = serverT("service.installed")
	}
	state := serverT("service.state.stopped")
	if !status.Installed {
		state = serverT("service.state.stopped")
	} else if status.Running {
		state = serverT("service.state.running")
	} else if !status.Enabled {
		state = serverT("service.state.disabled")
	}
	autoStart := serverT("service.state.disabled")
	if status.Enabled {
		autoStart = serverT("service.state.enabled")
	}
	_, _ = consolePrintf("  %s: %s\n", serverT("service.manager"), status.Manager)
	_, _ = consolePrintf("  %s: %s\n", serverT("service.service"), installed)
	_, _ = consolePrintf("  %s: %s\n", serverT("service.state.label"), state)
	_, _ = consolePrintf("  %s: %s\n", serverT("service.auto_start"), autoStart)
	if status.PID > 0 {
		_, _ = consolePrintf("  %s: %d\n", serverT("service.pid"), status.PID)
	}
}

func lokiOptionsFromConfig(configuration *config.ServerConfig) metrics.LokiOptions {
	settings := config.MetricsLokiConfig{}
	metricsEnabled := false
	if configuration != nil {
		settings = configuration.Server.Metrics.Loki
		metricsEnabled = configuration.Server.Metrics.Enabled
	}
	return metrics.LokiOptions{
		Enabled: metricsEnabled && settings.Enabled,
		URL:     settings.URL, BearerToken: settings.Token.Push,
		Username: settings.Username, Password: settings.Password,
		Tenant: settings.Tenant, Service: ProjectName,
		Environment: settings.Environment, ForwardDebug: settings.Debug,
		RedactValues: configuredLogSecrets(configuration),
		QueueSize:    10000, BatchSize: 1000, FlushInterval: time.Second,
	}
}

func configuredLogSecrets(configuration *config.ServerConfig) []string {
	if configuration == nil {
		return nil
	}
	values := make(map[string]struct{})
	var collect func(reflect.Value, string)
	collect = func(value reflect.Value, name string) {
		for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
			if value.IsNil() {
				return
			}
			value = value.Elem()
		}
		if !value.IsValid() {
			return
		}
		switch value.Kind() {
		case reflect.Struct:
			typeOfValue := value.Type()
			for index := 0; index < value.NumField(); index++ {
				field := typeOfValue.Field(index)
				if field.PkgPath != "" {
					continue
				}
				fieldName := strings.Split(field.Tag.Get("yaml"), ",")[0]
				if fieldName == "" || fieldName == "-" {
					fieldName = field.Name
				}
				collect(value.Field(index), fieldName)
			}
		case reflect.Map, reflect.Slice, reflect.Array:
			iteratorName := name
			if value.Kind() == reflect.Map {
				iterator := value.MapRange()
				for iterator.Next() {
					collect(iterator.Value(), iteratorName)
				}
				return
			}
			for index := 0; index < value.Len(); index++ {
				collect(value.Index(index), iteratorName)
			}
		case reflect.String:
			lowerName := strings.ToLower(name)
			sensitive := strings.Contains(lowerName, "token") || strings.Contains(lowerName, "password") ||
				strings.Contains(lowerName, "secret") || strings.Contains(lowerName, "credential") ||
				strings.Contains(lowerName, "authorization") || lowerName == "username" || lowerName == "key" || strings.HasSuffix(lowerName, "_key")
			text := strings.TrimSpace(value.String())
			if lowerName == "url" {
				if parsed, err := url.Parse(text); err == nil && parsed.User != nil {
					sensitive = true
				}
			}
			if sensitive && text != "" {
				values[text] = struct{}{}
			}
		}
	}
	collect(reflect.ValueOf(configuration), "")
	secrets := make([]string, 0, len(values))
	for value := range values {
		secrets = append(secrets, value)
	}
	sort.Slice(secrets, func(left, right int) bool { return len(secrets[left]) > len(secrets[right]) })
	return secrets
}

func backupDatabasePath(configuration *config.ServerConfig) (string, error) {
	if configuration == nil {
		return "", fmt.Errorf("configuration is unavailable")
	}
	switch strings.ToLower(strings.TrimSpace(configuration.Server.Database.Driver)) {
	case "sqlite":
		return sqlitePath(configuration.Server.Database.URL)
	case "libsql", "turso", "postgres", "mysql", "mssql":
		log.Printf("INFO backup.remote_database_excluded driver=%s", strings.ToLower(configuration.Server.Database.Driver))
		return "", nil
	default:
		return "", fmt.Errorf("unsupported database driver %q", configuration.Server.Database.Driver)
	}
}

func createBackupDatabaseSnapshot(source *database.Store, configuredPath string) (string, func(), error) {
	return createBackupDatabaseSnapshotContext(context.Background(), source, configuredPath)
}

func createBackupDatabaseSnapshotContext(ctx context.Context, source *database.Store, configuredPath string) (string, func(), error) {
	if strings.TrimSpace(configuredPath) == "" {
		return "", func() {}, nil
	}
	directory, err := createPrivateRunDirectory("db-snapshot-")
	if err != nil {
		return "", func() {}, fmt.Errorf("create private database snapshot directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(directory) }
	if err := os.Chmod(directory, 0o700); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("secure private database snapshot directory: %w", err)
	}
	destination := filepath.Join(directory, "server.db")
	if err := source.SnapshotSQLite(ctx, destination); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return destination, cleanup, nil
}

func createPrivateRunDirectory(prefix string) (string, error) {
	runsRoot := filepath.Join(paths.GetProjectTempDir(), "runs")
	if err := os.MkdirAll(runsRoot, 0o700); err != nil {
		return "", fmt.Errorf("create project run directory: %w", err)
	}
	directory, err := os.MkdirTemp(runsRoot, paths.GetInternalName()+"-"+prefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		_ = os.RemoveAll(directory)
		return "", fmt.Errorf("secure private run directory: %w", err)
	}
	return directory, nil
}

func exportBackupSecrets(source *database.Store, snapshotPath string) (map[string]string, error) {
	return exportBackupSecretsContext(context.Background(), source, snapshotPath)
}

func exportBackupSecretsContext(ctx context.Context, source *database.Store, snapshotPath string) (map[string]string, error) {
	if snapshotPath == "" {
		return source.ExportSecrets(ctx)
	}
	snapshot, err := database.OpenSQLite(snapshotPath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		return nil, fmt.Errorf("open consistent database snapshot for secrets: %w", err)
	}
	secrets, exportErr := snapshot.ExportSecrets(ctx)
	closeErr := snapshot.Close()
	if exportErr != nil || closeErr != nil {
		return nil, errors.Join(exportErr, closeErr)
	}
	return secrets, nil
}

func recordBackupAuditOrLog(configuration *config.ServerConfig, eventName, source, severity, result string, details map[string]any) {
	if err := appendBackupAuditEvent(configuration, eventName, source, severity, result, details); err != nil {
		log.Printf("ERROR audit append failed event=%s", eventName)
	}
}

func exitBackupFailure(configuration *config.ServerConfig, err error) {
	recordBackupAuditOrLog(configuration, "backup.failed", "cli", "error", "failure", map[string]any{"error_message": err.Error()})
	exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
}

func doBackup(backupPath string) {
	t0 := time.Now().UTC().Truncate(time.Second)
	loadedConfig, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if backupPath == "" {
		extension := ".tar.gz"
		if loadedConfig.Server.Backup.EncryptionEnabled() {
			extension += ".enc"
		}
		backupPath = filepath.Join(paths.GetBackupDir(), fmt.Sprintf("%s_backup_%s%s", ProjectName, t0.Format("2006-01-02_150405"), extension))
	}
	if !loadedConfig.Server.Backup.EncryptionEnabled() {
		_, _ = consoleFprintln(os.Stderr, "WARNING: backup encryption is not configured; this archive will contain unencrypted configuration and server data. Set backup.encryption.password in secrets.yml to enable encryption.")
	}
	databasePath, err := backupDatabasePath(loadedConfig)
	if err != nil {
		exitBackupFailure(loadedConfig, fmt.Errorf("resolve local database path: %w", err))
	}
	extraFiles, err := backupReferencedTLSFiles(loadedConfig)
	if err != nil {
		exitBackupFailure(loadedConfig, fmt.Errorf("resolve referenced TLS files: %w", err))
	}
	backupStore, err := openConfiguredDatabase(loadedConfig)
	if err != nil {
		exitBackupFailure(loadedConfig, fmt.Errorf("open database for backup secrets: %w", err))
	}
	if err := backupStore.EnsureSchema(context.Background()); err != nil {
		_ = backupStore.Close()
		exitBackupFailure(loadedConfig, fmt.Errorf("ensure database schema for backup secrets: %w", err))
	}
	backupDBPath, cleanupSnapshot, err := createBackupDatabaseSnapshot(backupStore, databasePath)
	if err != nil {
		_ = backupStore.Close()
		exitBackupFailure(loadedConfig, fmt.Errorf("create consistent database snapshot: %w", err))
	}
	defer cleanupSnapshot()
	appSecrets, err := exportBackupSecrets(backupStore, backupDBPath)
	closeErr := backupStore.Close()
	if err != nil {
		cleanupSnapshot()
		exitBackupFailure(loadedConfig, fmt.Errorf("prepare application secrets for backup: %w", err))
	}
	if closeErr != nil {
		cleanupSnapshot()
		exitBackupFailure(loadedConfig, fmt.Errorf("close database after exporting backup secrets: %w", closeErr))
	}
	manifest, err := backup.Create(backupPath, backup.BackupOptions{
		ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), DatabasePath: backupDBPath, SourceDriver: backupStore.DriverName(),
		AppSecrets: appSecrets,
		ExtraFiles: extraFiles, IncludeData: includeBackupData, IncludeSSL: includeBackupSSL,
		Password: loadedConfig.Server.Backup.EncryptionPassword, AppVersion: effectiveVersion(), CreatedAt: t0,
	})
	if err != nil {
		cleanupSnapshot()
		exitBackupFailure(loadedConfig, fmt.Errorf("create backup: %w", err))
	}
	verifyDir, err := createPrivateRunDirectory("backup-verify-")
	if err != nil {
		recordBackupAuditOrLog(loadedConfig, "backup.verification_failed", "cli", "error", "failure", map[string]any{"filename": filepath.Base(backupPath), "check_failed": "verification_workspace"})
		if removeErr := os.Remove(backupPath); removeErr != nil && !os.IsNotExist(removeErr) {
			exitBackupFailure(loadedConfig, fmt.Errorf("create backup verification workspace: %w; remove failed backup: %v", err, removeErr))
		}
		recordBackupAuditOrLog(loadedConfig, "backup.deleted", "cli", "warn", "success", map[string]any{"filename": filepath.Base(backupPath)})
		exitBackupFailure(loadedConfig, fmt.Errorf("create backup verification workspace: %w", err))
	}
	defer func() { _ = os.RemoveAll(verifyDir) }()
	restored := filepath.Join(verifyDir, "restored")
	if _, err := backup.Restore(backupPath, restored, backup.RestoreOptions{Password: loadedConfig.Server.Backup.EncryptionPassword, Limits: restoreLimits(loadedConfig.Server.Restore)}); err != nil {
		recordBackupAuditOrLog(loadedConfig, "backup.verification_failed", "cli", "error", "failure", map[string]any{"filename": filepath.Base(backupPath), "check_failed": "archive_restore"})
		if removeErr := os.Remove(backupPath); removeErr != nil && !os.IsNotExist(removeErr) {
			exitBackupFailure(loadedConfig, fmt.Errorf("verify backup extraction: %w; remove failed backup: %v", err, removeErr))
		}
		recordBackupAuditOrLog(loadedConfig, "backup.deleted", "cli", "warn", "success", map[string]any{"filename": filepath.Base(backupPath)})
		exitBackupFailure(loadedConfig, fmt.Errorf("verify backup extraction: %w", err))
	}
	if err := verifyExtractedBackupDatabase(restored, manifest.SourceDriver); err != nil {
		recordBackupAuditOrLog(loadedConfig, "backup.verification_failed", "cli", "error", "failure", map[string]any{"filename": filepath.Base(backupPath), "check_failed": "database_integrity"})
		if removeErr := os.Remove(backupPath); removeErr != nil && !os.IsNotExist(removeErr) {
			exitBackupFailure(loadedConfig, fmt.Errorf("verify backup database integrity: %w; remove failed backup: %v", err, removeErr))
		}
		recordBackupAuditOrLog(loadedConfig, "backup.deleted", "cli", "warn", "success", map[string]any{"filename": filepath.Base(backupPath)})
		exitBackupFailure(loadedConfig, fmt.Errorf("verify backup database integrity: %w", err))
	}
	info, err := os.Stat(backupPath)
	if err != nil {
		exitBackupFailure(loadedConfig, fmt.Errorf("inspect verified backup: %w", err))
	}
	if err := appendBackupAuditEvent(loadedConfig, "backup.created", "cli", "info", "success", map[string]any{
		"filename": filepath.Base(backupPath), "size_bytes": info.Size(), "encrypted": manifest.Encrypted, "verification_status": "verified",
	}); err != nil {
		exitWithErrorf("record backup audit event: %v", err)
	}
	encryptionStatus := serverT("backup.not_encrypted")
	if manifest.Encrypted {
		encryptionStatus = serverT("backup.encrypted")
	}
	_, _ = consolePrintf("%s\n", serverTF("backup.created_verified", map[string]string{
		"path": backupPath, "entries": commonformat.Count(int64(len(manifest.Contents)), activeServerLanguage), "encryption": encryptionStatus,
	}))
}

func doBackupTest(filename string) {
	loadedConfig, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	password := ""
	candidates := []string{}
	if filename != "" {
		candidates = append(candidates, filename)
	} else {
		full, err := newestFullBackup(paths.GetBackupDir())
		if err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
		candidates = append(candidates, full)
		for _, name := range []string{ProjectName + "-daily.tar.gz.enc", ProjectName + "-daily.tar.gz", ProjectName + "-hourly.tar.gz.enc", ProjectName + "-hourly.tar.gz"} {
			candidate := filepath.Join(paths.GetBackupDir(), name)
			if _, statErr := os.Stat(candidate); statErr == nil {
				candidates = append(candidates, candidate)
			} else if !os.IsNotExist(statErr) {
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": statErr.Error()}))
			}
		}
	}
	if len(candidates) == 0 {
		exitWithErrorf("%s", serverT("backup.errors.no_backup_file"))
	}
	password, err = backupTestPassword(candidates)
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	workspace, err := createPrivateRunDirectory("backup-test-")
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	defer func() { _ = os.RemoveAll(workspace) }()
	results := verifyBackupCandidates(candidates, workspace, password, loadedConfig.Server.Restore)
	var failures []string
	for _, result := range results {
		if result.Err != nil {
			failures = append(failures, filepath.Base(result.Path))
			recordBackupAuditOrLog(loadedConfig, "backup.verification_failed", "cli", "error", "failure", map[string]any{
				"filename": filepath.Base(result.Path), "check_failed": result.Err.Error(),
			})
			_, _ = consoleFprintf(os.Stderr, "%s\n", serverTF("backup.test_failed", map[string]string{"filename": filepath.Base(result.Path), "error": result.Err.Error()}))
			continue
		}
		if result.VerifiedPGP {
			_, _ = consolePrintln(serverT("backup.pgp_key_ok"))
		} else {
			_, _ = consolePrintln(serverT("backup.pgp_key_missing"))
		}
		_, _ = consolePrintf("%s\n", serverTF("backup.test_passed", map[string]string{"filename": filepath.Base(result.Path)}))
		_, _ = consolePrintf("%s: %s\n%s: %s\n%s: %s\n",
			serverT("backup.type"), result.Manifest.Type,
			serverT("backup.snapshot"), result.Manifest.SnapshotAt.UTC().Format(time.RFC3339),
			serverT("backup.checksum"), result.Manifest.SHA256)
		_, _ = consolePrintln(serverT("backup.verified_ok"))
		if strings.EqualFold(strings.TrimSpace(result.Manifest.SourceDriver), "sqlite") {
			_, _ = consolePrintln(serverT("backup.database_integrity_ok"))
		}
	}
	if len(failures) > 0 {
		err := serverTF("backup.errors.verification_failed", map[string]string{"count": strconv.Itoa(len(failures)), "files": strings.Join(failures, ", ")})
		exitBackupFailure(loadedConfig, errors.New(err))
	}
}

func backupTestPassword(candidates []string) (string, error) {
	for _, candidate := range candidates {
		encrypted, err := backup.IsEncryptedFile(candidate)
		if err == nil && encrypted {
			return readBackupPassword()
		}
	}
	return "", nil
}

type backupVerificationResult struct {
	Path        string
	Manifest    backup.SnapshotManifest
	VerifiedPGP bool
	Err         error
}

func verifyBackupCandidates(candidates []string, workspace, password string, configured ...config.RestoreConfig) []backupVerificationResult {
	limits := config.RestoreConfig{}
	if len(configured) > 0 {
		limits = configured[0]
	}
	results := make([]backupVerificationResult, 0, len(candidates))
	for index, candidate := range candidates {
		result := backupVerificationResult{Path: candidate}
		restored := filepath.Join(workspace, fmt.Sprintf("restored-%d", index))
		result.Manifest, result.Err = restoreAndVerifyBackup(candidate, restored, password, limits)
		if result.Err != nil {
			data, readErr := os.ReadFile(candidate)
			if readErr == nil {
				encrypted, encryptionErr := backup.IsEncryptedFile(candidate)
				passwordMatches, matchErr := backup.PasswordMatches(data, password)
				if encryptionErr == nil && encrypted && matchErr == nil && !passwordMatches {
					result.Err = fmt.Errorf("password_mismatch: supplied password does not match archive")
				}
			}
		}
		if result.Err == nil {
			result.VerifiedPGP, result.Err = verifyBackupPGP(restored)
		}
		results = append(results, result)
	}
	return results
}

func verifyExtractedBackupDatabase(restored, sourceDriver string) error {
	databasePath := filepath.Join(restored, "server.db")
	info, err := os.Lstat(databasePath)
	if os.IsNotExist(err) {
		if strings.EqualFold(strings.TrimSpace(sourceDriver), "sqlite") {
			return fmt.Errorf("SQLite backup is missing server.db")
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect extracted database: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("extracted server.db is not a regular file")
	}
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		return fmt.Errorf("open extracted SQLite database: %w", err)
	}
	verifyErr := store.VerifyIntegrity(context.Background())
	closeErr := store.Close()
	if verifyErr != nil {
		return verifyErr
	}
	if closeErr != nil {
		return fmt.Errorf("close extracted SQLite database: %w", closeErr)
	}
	return nil
}

func restoreAndVerifyBackup(source, destination, password string, configured ...config.RestoreConfig) (backup.SnapshotManifest, error) {
	limits := config.RestoreConfig{}
	if len(configured) > 0 {
		limits = configured[0]
	}
	manifest, err := backup.RestoreSnapshot(source, destination, backup.RestoreOptions{Password: password, Limits: restoreLimits(limits)})
	if err != nil {
		return backup.SnapshotManifest{}, err
	}
	if err := verifyExtractedBackupDatabase(destination, manifest.SourceDriver); err != nil {
		if cleanupErr := os.RemoveAll(destination); cleanupErr != nil {
			return backup.SnapshotManifest{}, errors.Join(err, fmt.Errorf("remove failed restore preflight output: %w", cleanupErr))
		}
		return backup.SnapshotManifest{}, err
	}
	return manifest, nil
}

func restoreLimits(settings config.RestoreConfig) backup.Limits {
	return backup.Limits{
		MaxArchiveSize:  parseRestoreSize(settings.MaxArchiveSize),
		MaxExpandedSize: parseRestoreSize(settings.MaxExpandedSize),
		MaxFiles:        settings.MaxFiles,
		MaxFileSize:     -1,
		MaxPathLength:   settings.MaxPathLength,
		MaxRatio:        -1,
	}
}

func parseRestoreSize(value string) int64 {
	size, err := units.ParseSize(value, units.Megabyte)
	if err != nil || size <= 0 {
		return 0
	}
	return size
}

func verifyBackupPGP(restored string) (bool, error) {
	securityDir := filepath.Join(restored, "security")
	publicPath := filepath.Join(securityDir, "pgp.pub.asc")
	privatePath := filepath.Join(securityDir, "pgp.priv.asc.enc")
	publicInfo, publicErr := os.Lstat(publicPath)
	privateInfo, privateErr := os.Lstat(privatePath)
	if os.IsNotExist(publicErr) && os.IsNotExist(privateErr) {
		return false, nil
	}
	if publicErr != nil || privateErr != nil || !publicInfo.Mode().IsRegular() || publicInfo.Mode()&os.ModeSymlink != 0 || !privateInfo.Mode().IsRegular() || privateInfo.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("PGP public and encrypted private keys must both be regular files")
	}
	publicKey, err := os.ReadFile(publicPath)
	if err != nil {
		return false, fmt.Errorf("read PGP public key")
	}
	encryptedPrivateKey, err := os.ReadFile(privatePath)
	if err != nil {
		return false, fmt.Errorf("read encrypted PGP private key")
	}
	secrets, err := readBackupAppSecrets(filepath.Join(restored, "app_secrets.json"))
	if err != nil {
		return false, fmt.Errorf("read application secrets from backup")
	}
	secretText := strings.TrimSpace(secrets["installation_secret"])
	if secretText == "" {
		databasePath := filepath.Join(restored, "server.db")
		store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
		if err != nil {
			return false, fmt.Errorf("open backed-up database for installation secret")
		}
		secretText, err = store.Secret(context.Background(), "installation_secret")
		closeErr := store.Close()
		if err != nil || closeErr != nil {
			return false, fmt.Errorf("read installation secret from backed-up database")
		}
	}
	secret, err := base64.StdEncoding.DecodeString(secretText)
	if err != nil || len(secret) != 32 {
		return false, fmt.Errorf("backed-up installation secret is invalid")
	}
	defer func() {
		for index := range secret {
			secret[index] = 0
		}
	}()
	privateKey, err := pgp.DecryptPrivate(encryptedPrivateKey, secret)
	if err != nil {
		return false, fmt.Errorf("decrypt backed-up PGP private key")
	}
	publicFingerprint, err := pgp.Fingerprint(publicKey)
	if err != nil {
		return false, fmt.Errorf("parse backed-up PGP public key")
	}
	privatePair, _, err := pgp.ImportPrivate(privateKey, nil, "")
	if err != nil || privatePair.Fingerprint != publicFingerprint {
		return false, fmt.Errorf("backed-up PGP keypair fingerprint mismatch")
	}
	return true, nil
}

func stageBackupBase(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("backup base is not a regular file")
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		_ = os.Remove(destination)
		return err
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		_ = os.Remove(destination)
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(destination)
		return err
	}
	return nil
}

func createScheduledFullBackup(stateStore *database.Store) (returnErr error) {
	return createScheduledFullBackupContext(context.Background(), stateStore)
}

func createScheduledFullBackupContext(ctx context.Context, stateStore *database.Store) (returnErr error) {
	t0 := time.Now().UTC().Truncate(time.Second)
	configuration := currentConfig()
	if configuration == nil {
		return fmt.Errorf("load runtime configuration for scheduled backup")
	}
	defer func() {
		if returnErr != nil {
			recordBackupAuditOrLog(configuration, "backup.failed", "scheduler", "error", "failure", map[string]any{"error_message": returnErr.Error()})
		}
	}()
	retention := configuration.Server.Backup.Retention
	directory := paths.GetBackupDir()
	mode := os.FileMode(0o700)
	if paths.IsSystemMode() {
		mode = 0o755
	}
	if err := os.MkdirAll(directory, mode); err != nil {
		return fmt.Errorf("ensure backup directory %s: %w", directory, err)
	}
	if err := svcmgr.VerifyBackupWritable(directory); err != nil {
		return err
	}
	if err := sweepBackupPartials(directory); err != nil {
		return fmt.Errorf("sweep incomplete backups: %w", err)
	}
	latestFull, latestSize, passwordMatches, err := latestVerifiedFullBackup(directory, configuration.Server.Backup.EncryptionPassword, configuration.Server.Restore)
	if err != nil {
		return err
	}
	capacity, err := backupVolumeCapacity(directory)
	if err != nil {
		return fmt.Errorf("determine backup volume capacity: %w", err)
	}
	available, err := backupVolumeAvailable(directory)
	if err != nil {
		return fmt.Errorf("determine available backup volume space: %w", err)
	}
	usedPercent := 0.0
	if capacity > 0 && available >= 0 && available <= capacity {
		usedPercent = float64(capacity-available) / float64(capacity) * 100
	}
	thresholdPercent := configuration.Server.Maintenance.Cleanup.DiskThreshold
	if thresholdPercent < 1 || thresholdPercent > 100 {
		thresholdPercent = 90
	}
	if (latestSize > 0 && available < latestSize*2) || usedPercent > float64(thresholdPercent) {
		log.Printf("ERROR backup.skipped_disk_full available_bytes=%d used_percent=%.1f", available, usedPercent)
		recordBackupAuditOrLog(configuration, "backup.skipped_disk_full", "scheduler", "error", "failure", map[string]any{
			"free_space_bytes": available, "disk_usage_percent": usedPercent, "threshold_percent": thresholdPercent,
		})
		return fmt.Errorf("backup skipped because available space is below the required threshold")
	}
	if latestFull != "" && !passwordMatches {
		log.Printf("INFO backup.incremental_skipped reason=password_changed")
		latestFull = ""
	}
	databasePath, err := backupDatabasePath(configuration)
	if err != nil {
		return fmt.Errorf("resolve database path for scheduled backup: %w", err)
	}
	backupDBPath, cleanupSnapshot, err := createBackupDatabaseSnapshotContext(ctx, stateStore, databasePath)
	if err != nil {
		return fmt.Errorf("create consistent database snapshot: %w", err)
	}
	defer cleanupSnapshot()
	extraFiles, err := backupReferencedTLSFiles(configuration)
	if err != nil {
		return fmt.Errorf("resolve TLS files for scheduled backup: %w", err)
	}
	appSecrets, err := exportBackupSecretsContext(ctx, stateStore, backupDBPath)
	if err != nil {
		return fmt.Errorf("export application secrets for scheduled backup: %w", err)
	}
	date := t0.Format("2006-01-02")
	filename := fmt.Sprintf("%s_backup_%s.tar.gz", ProjectName, date)
	dailyFilename := fmt.Sprintf("%s-daily.tar.gz", ProjectName)
	if configuration.Server.Backup.EncryptionEnabled() {
		filename += ".enc"
		dailyFilename += ".enc"
	}
	destination := filepath.Join(directory, filename)
	if _, err := os.Stat(destination); err == nil {
		data, readErr := os.ReadFile(destination)
		if readErr != nil {
			return fmt.Errorf("read existing scheduled backup: %w", readErr)
		}
		limits := restoreLimits(configuration.Server.Restore)
		if _, verifyErr := backup.VerifyBytes(data, backup.RestoreOptions{Password: configuration.Server.Backup.EncryptionPassword, Limits: limits}); verifyErr != nil {
			return fmt.Errorf("existing scheduled backup failed verification: %w", verifyErr)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect scheduled backup destination: %w", err)
	}
	options := backup.BackupOptions{
		ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), DatabasePath: backupDBPath, SourceDriver: stateStore.DriverName(),
		AppSecrets: appSecrets,
		ExtraFiles: extraFiles, Password: configuration.Server.Backup.EncryptionPassword, AppVersion: effectiveVersion(),
	}
	stageDir, err := os.MkdirTemp(directory, ".backup-transaction-*")
	if err != nil {
		return fmt.Errorf("create private backup transaction directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()
	stageFull := filepath.Join(stageDir, filename)
	stageDaily := filepath.Join(stageDir, dailyFilename)
	createdManifest, dailyManifest, err := backup.CreateDailyAndFull(stageDaily, stageFull, latestFull, options, t0)
	if err != nil {
		return fmt.Errorf("create scheduled daily and full backups: %w", err)
	}
	verifyDir, err := createPrivateRunDirectory("backup-verify-")
	if err != nil {
		return fmt.Errorf("create backup verification workspace: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(verifyDir)
	}()
	fullVerify := filepath.Join(verifyDir, "full")
	fullManifest, err := backup.Restore(stageFull, fullVerify, backup.RestoreOptions{Password: configuration.Server.Backup.EncryptionPassword, Limits: restoreLimits(configuration.Server.Restore)})
	if err != nil {
		return fmt.Errorf("verify scheduled full backup extraction: %w", err)
	}
	if err := verifyExtractedBackupDatabase(fullVerify, fullManifest.SourceDriver); err != nil {
		return fmt.Errorf("verify scheduled full backup database integrity: %w", err)
	}
	if dailyManifest != nil {
		baseName := filepath.Base(latestFull)
		if err := stageBackupBase(latestFull, filepath.Join(stageDir, baseName)); err != nil {
			return fmt.Errorf("stage incremental base backup: %w", err)
		}
		incrementalVerify := filepath.Join(verifyDir, "incremental")
		incrementalResult, err := backup.RestoreSnapshot(stageDaily, incrementalVerify, backup.RestoreOptions{Password: configuration.Server.Backup.EncryptionPassword, Limits: restoreLimits(configuration.Server.Restore)})
		if err != nil {
			return fmt.Errorf("verify scheduled incremental backup: %w", err)
		}
		if err := verifyExtractedBackupDatabase(incrementalVerify, incrementalResult.SourceDriver); err != nil {
			return fmt.Errorf("verify scheduled incremental database integrity: %w", err)
		}
	}
	if err := publishBackupNoReplace(stageFull, destination); err != nil {
		return fmt.Errorf("publish verified full backup: %w", err)
	}
	if dailyManifest != nil {
		if err := os.Rename(stageDaily, filepath.Join(directory, dailyFilename)); err != nil {
			return fmt.Errorf("publish verified daily incremental: %w", err)
		}
	}
	fullInfo, err := os.Stat(destination)
	if err != nil {
		return fmt.Errorf("inspect verified scheduled backup: %w", err)
	}
	if err := appendBackupAuditEvent(configuration, "backup.created", "scheduler", "info", "success", map[string]any{
		"filename": filename, "size_bytes": fullInfo.Size(), "encrypted": createdManifest.Encrypted, "verification_status": "verified",
	}); err != nil {
		return fmt.Errorf("record scheduled backup audit event: %w", err)
	}
	if dailyManifest != nil {
		if err := appendBackupAuditEvent(configuration, "backup.daily_updated", "scheduler", "info", "success", map[string]any{
			"filename": dailyFilename, "changes_since_last": map[string]int{"files": len(dailyManifest.Files), "deleted": len(dailyManifest.Deleted)},
		}); err != nil {
			return fmt.Errorf("record daily backup audit event: %w", err)
		}
	}
	if strings.HasSuffix(strings.TrimSpace(retention.MaxTotalSize), "%") {
		capacity, err = backup.VolumeCapacity(paths.GetBackupDir())
		if err != nil {
			return fmt.Errorf("determine backup volume capacity: %w", err)
		}
	}
	protectedBases, err := protectedIncrementalBases(directory, configuration.Server.Backup.EncryptionPassword, configuration.Server.Restore)
	if err != nil {
		return fmt.Errorf("inspect retained incremental bases: %w", err)
	}
	retentionResult, err := backup.ApplyRetention(backup.RetentionOptions{
		Directory: directory, ProjectName: ProjectName,
		ProtectedBaseBackups: protectedBases,
		Policy: backup.RetentionPolicy{
			MaxBackups: retention.MaxBackups, KeepWeekly: retention.KeepWeekly,
			KeepMonthly: retention.KeepMonthly, KeepYearly: retention.KeepYearly,
			MaxTotalSize: retention.MaxTotalSize,
		},
		VolumeCapacityBytes: capacity,
	})
	if err != nil {
		return fmt.Errorf("apply scheduled backup retention: %w", err)
	}
	if len(retentionResult.Deleted) > 0 {
		deletedFiles := make([]string, 0, len(retentionResult.Deleted))
		for _, deleted := range retentionResult.Deleted {
			deletedFiles = append(deletedFiles, deleted.Name)
			if err := appendBackupAuditEvent(configuration, "backup.deleted", "scheduler", "warn", "success", map[string]any{"filename": deleted.Name}); err != nil {
				return fmt.Errorf("record backup deletion audit event: %w", err)
			}
		}
		if err := appendBackupAuditEvent(configuration, "backup.retention_cleanup", "scheduler", "info", "success", map[string]any{
			"deleted_files": deletedFiles, "reason": "retention policy", "remaining_count": retentionResult.Retained,
		}); err != nil {
			return fmt.Errorf("record backup retention audit event: %w", err)
		}
	}
	return nil
}

func protectedIncrementalBases(directory, password string, configured ...config.RestoreConfig) ([]string, error) {
	limits := config.RestoreConfig{}
	if len(configured) > 0 {
		limits = configured[0]
	}
	var protected []string
	for _, suffix := range []string{"-daily.tar.gz", "-daily.tar.gz.enc", "-hourly.tar.gz", "-hourly.tar.gz.enc"} {
		filename := filepath.Join(directory, ProjectName+suffix)
		data, err := os.ReadFile(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filepath.Base(filename), err)
		}
		base, hasHeader, err := backup.EncryptedBaseBackup(data)
		if err != nil {
			return nil, fmt.Errorf("read encrypted header from %s: %w", filepath.Base(filename), err)
		}
		if !hasHeader {
			manifest, err := backup.InspectSnapshot(filename, backup.RestoreOptions{Password: password, Limits: restoreLimits(limits)})
			if err != nil {
				return nil, fmt.Errorf("inspect %s: %w", filepath.Base(filename), err)
			}
			base = manifest.BaseBackup
		}
		if base != "" {
			protected = append(protected, base)
		}
	}
	return protected, nil
}

func sweepBackupPartials(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 && strings.HasPrefix(entry.Name(), ".backup-transaction-") {
			if err := os.RemoveAll(filepath.Join(directory, entry.Name())); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove incomplete backup transaction %s: %w", entry.Name(), err)
			}
			continue
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ProjectName) {
			continue
		}
		name := strings.ToLower(entry.Name())
		if !strings.HasSuffix(name, ".partial") && !strings.HasSuffix(name, ".unverified") && !strings.HasSuffix(name, ".tmp") {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove incomplete backup %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func publishBackupNoReplace(staged, destination string) error {
	info, err := os.Lstat(staged)
	if err != nil {
		return fmt.Errorf("inspect staged backup: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("staged backup must be a regular file")
	}
	if err := os.Link(staged, destination); err != nil {
		return fmt.Errorf("publish backup without replacing existing file: %w", err)
	}
	if err := os.Remove(staged); err != nil {
		return fmt.Errorf("remove staged backup after publish: %w", err)
	}
	return nil
}

func latestVerifiedFullBackup(directory, password string, configured ...config.RestoreConfig) (string, int64, bool, error) {
	limits := config.RestoreConfig{}
	if len(configured) > 0 {
		limits = configured[0]
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", 0, false, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ProjectName+"_backup_") {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".tar.gz") || strings.HasSuffix(entry.Name(), ".tar.gz.enc") {
			names = append(names, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, name := range names {
		path := filepath.Join(directory, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return "", 0, false, fmt.Errorf("read full backup %s: %w", name, err)
		}
		passwordMatches, err := backup.PasswordMatches(data, password)
		if err != nil {
			log.Printf("WARN backup.base_invalid filename=%q", name)
			continue
		}
		if passwordMatches {
			if _, err := backup.VerifyBytes(data, backup.RestoreOptions{Password: password, Limits: restoreLimits(limits)}); err != nil {
				log.Printf("WARN backup.base_invalid filename=%q", name)
				continue
			}
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", 0, false, fmt.Errorf("inspect full backup %s: %w", name, err)
		}
		return path, info.Size(), passwordMatches, nil
	}
	return "", 0, false, nil
}

func createScheduledHourlyBackup(stateStore *database.Store) error {
	return createScheduledHourlyBackupContext(context.Background(), stateStore)
}

func createScheduledHourlyBackupContext(ctx context.Context, stateStore *database.Store) error {
	t0 := time.Now().UTC().Truncate(time.Second)
	configuration := currentConfig()
	if configuration == nil {
		return fmt.Errorf("load runtime configuration for hourly backup")
	}
	directory := paths.GetBackupDir()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("ensure backup directory: %w", err)
	}
	if err := svcmgr.VerifyBackupWritable(directory); err != nil {
		return err
	}
	basePath, _, passwordMatches, err := latestVerifiedFullBackup(directory, configuration.Server.Backup.EncryptionPassword, configuration.Server.Restore)
	if err != nil {
		return err
	}
	if basePath == "" {
		return fmt.Errorf("hourly incremental backup requires an existing full backup")
	}
	if !passwordMatches {
		return fmt.Errorf("hourly incremental backup password differs from its full base")
	}
	databasePath, err := backupDatabasePath(configuration)
	if err != nil {
		return fmt.Errorf("resolve database path for hourly backup: %w", err)
	}
	backupDBPath, cleanupSnapshot, err := createBackupDatabaseSnapshotContext(ctx, stateStore, databasePath)
	if err != nil {
		return fmt.Errorf("create consistent database snapshot for hourly backup: %w", err)
	}
	defer cleanupSnapshot()
	extraFiles, err := backupReferencedTLSFiles(configuration)
	if err != nil {
		return fmt.Errorf("resolve TLS files for hourly backup: %w", err)
	}
	appSecrets, err := exportBackupSecretsContext(ctx, stateStore, backupDBPath)
	if err != nil {
		return fmt.Errorf("export application secrets for hourly backup: %w", err)
	}
	filename := ProjectName + "-hourly.tar.gz"
	if configuration.Server.Backup.EncryptionEnabled() {
		filename += ".enc"
	}
	destination := filepath.Join(directory, filename)
	stageDir, err := os.MkdirTemp(directory, ".backup-transaction-*")
	if err != nil {
		return fmt.Errorf("create private backup transaction directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()
	staged := filepath.Join(stageDir, filename)
	if err := stageBackupBase(basePath, filepath.Join(stageDir, filepath.Base(basePath))); err != nil {
		return fmt.Errorf("stage hourly backup base: %w", err)
	}
	_, err = backup.CreateIncremental(staged, basePath, backup.BackupOptions{
		ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), DatabasePath: backupDBPath, SourceDriver: stateStore.DriverName(),
		AppSecrets: appSecrets,
		ExtraFiles: extraFiles, Password: configuration.Server.Backup.EncryptionPassword, AppVersion: effectiveVersion(),
	}, t0)
	if err != nil {
		return fmt.Errorf("create hourly incremental backup: %w", err)
	}
	verifyDir, err := createPrivateRunDirectory("hourly-verify-")
	if err != nil {
		return err
	}
	defer func() {
		_ = os.RemoveAll(verifyDir)
	}()
	restored := filepath.Join(verifyDir, "restored")
	manifest, err := backup.RestoreSnapshot(staged, restored, backup.RestoreOptions{Password: configuration.Server.Backup.EncryptionPassword, Limits: restoreLimits(configuration.Server.Restore)})
	if err != nil {
		return fmt.Errorf("verify hourly incremental backup: %w", err)
	}
	if err := verifyExtractedBackupDatabase(restored, manifest.SourceDriver); err != nil {
		return fmt.Errorf("verify hourly incremental database integrity: %w", err)
	}
	if err := os.Rename(staged, destination); err != nil {
		return fmt.Errorf("publish verified hourly incremental: %w", err)
	}
	return nil
}

func backupReferencedTLSFiles(loadedConfig *config.ServerConfig) ([]string, error) {
	if loadedConfig == nil {
		return nil, nil
	}
	var files []string
	for _, reference := range []struct {
		name  string
		value string
	}{
		{name: "certificate", value: loadedConfig.Server.SSL.Cert},
		{name: "private key", value: loadedConfig.Server.SSL.Key},
	} {
		candidate := strings.TrimSpace(reference.value)
		if candidate == "" {
			continue
		}
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(paths.GetConfigDir(), candidate)
		}
		absolute, err := filepath.Abs(candidate)
		if err != nil {
			return nil, err
		}
		relative, err := filepath.Rel(paths.GetSSLDir(), absolute)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		info, err := os.Lstat(absolute)
		if err != nil {
			return nil, fmt.Errorf("referenced TLS %s %s: %w", reference.name, filepath.Base(absolute), err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("referenced TLS %s must be a regular file", reference.name)
		}
		files = append(files, absolute)
	}
	return files, nil
}

func doRestore(restorePath string) {
	doRestoreWithConfirmation(restorePath, confirmRestore)
}

func doRestoreWithConfirmation(restorePath string, confirm func() bool) {
	implicitSelection := strings.TrimSpace(restorePath) == ""
	if implicitSelection {
		var err error
		restorePath, err = newestFullBackup(paths.GetBackupDir())
		if err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintf("%s\n", serverTF("backup.selected_newest_full", map[string]string{"filename": filepath.Base(restorePath)}))
	}
	loadedConfig, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	allowed, _, requiresToken, err := restoreAuthorization(loadedConfig)
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if !allowed {
		exitWithErrorf("%s", serverT("backup.errors.restore_auth_required"))
	}
	if requiresToken {
		provided, promptErr := readSecretPrompt(serverT("setup.prompts.restore_token"))
		if promptErr != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": promptErr.Error()}))
		}
		if !token.ConstantTimeEqual(provided, loadedConfig.Server.Token) {
			exitWithErrorf("%s", serverT("backup.errors.invalid_operator_token"))
		}
	}
	if restoreRequiresConfirmation(implicitSelection, paths.IsSystemMode()) && !confirm() {
		exitWithErrorf("%s", serverT("backup.errors.restore_cancelled"))
	}
	password := ""
	encrypted, err := backup.IsEncryptedFile(restorePath)
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if encrypted {
		password, err = readBackupPassword()
		if err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
	}
	newScheduledPassword := ""
	if encrypted {
		newScheduledPassword, err = readNewScheduledBackupPassword()
		if err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
	}

	workDir, err := createPrivateRunDirectory("restore-")
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	_, _ = consolePrintln(serverT("backup.verify_start"))
	extracted := filepath.Join(workDir, "extracted")
	manifest, err := restoreAndVerifyBackup(restorePath, extracted, password, loadedConfig.Server.Restore)
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if manifest.AppVersion != "" && effectiveVersion() != "" && manifest.AppVersion != effectiveVersion() {
		_, _ = consoleFprintf(os.Stderr, "%s\n", serverTF("backup.version_warning", map[string]string{
			"backup_version": manifest.AppVersion, "current_version": effectiveVersion(),
		}))
	}
	appSecretsPath := filepath.Join(extracted, "app_secrets.json")
	appSecrets, err := readBackupAppSecrets(appSecretsPath)
	if err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if encrypted {
		if err := config.WriteBackupPasswordSecretFile(filepath.Join(extracted, "secrets.yml"), newScheduledPassword); err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
	}
	_, _ = consolePrintln(serverT("backup.verify_ok"))
	_, _ = consolePrintln(serverT("backup.restoring"))
	databasePath := ""
	if strings.EqualFold(loadedConfig.Server.Database.Driver, "sqlite") {
		databasePath, err = sqlitePath(loadedConfig.Server.Database.URL)
		if err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
		if len(appSecrets) > 0 {
			seedPath := filepath.Join(extracted, "server.db")
			if _, statErr := os.Stat(seedPath); os.IsNotExist(statErr) {
				local, openErr := openConfiguredDatabase(loadedConfig)
				if openErr != nil {
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": openErr.Error()}))
				}
				if ensureErr := local.EnsureSchema(context.Background()); ensureErr != nil {
					_ = local.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": ensureErr.Error()}))
				}
				if _, importErr := local.ImportSecrets(context.Background(), appSecrets, false); importErr != nil {
					_ = local.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": importErr.Error()}))
				}
				if closeErr := local.Close(); closeErr != nil {
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": closeErr.Error()}))
				}
			} else if statErr != nil {
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": statErr.Error()}))
			} else {
				local, openErr := database.OpenSQLite(seedPath, database.PoolConfig{})
				if openErr != nil {
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": openErr.Error()}))
				}
				if ensureErr := local.EnsureSchema(context.Background()); ensureErr != nil {
					_ = local.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": ensureErr.Error()}))
				}
				if _, importErr := local.ImportSecrets(context.Background(), appSecrets, false); importErr != nil {
					_ = local.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": importErr.Error()}))
				}
				if checkpointErr := local.Checkpoint(context.Background()); checkpointErr != nil {
					_ = local.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": checkpointErr.Error()}))
				}
				if closeErr := local.Close(); closeErr != nil {
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": closeErr.Error()}))
				}
			}
		}
	} else {
		remote, openErr := openConfiguredDatabase(loadedConfig)
		if openErr != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": openErr.Error()}))
		}
		sourceDatabase := filepath.Join(extracted, "server.db")
		archiveHasDatabase := false
		for _, name := range manifest.Contents {
			if name == "server.db" {
				archiveHasDatabase = true
				break
			}
		}
		if archiveHasDatabase && manifest.SourceDriver != "" && manifest.SourceDriver != "sqlite" {
			_ = remote.Close()
			exitWithErrorf("%s", serverTF("backup.errors.invalid_source_driver", map[string]string{"driver": manifest.SourceDriver}))
		}
		if archiveHasDatabase {
			if _, statErr := os.Stat(sourceDatabase); statErr != nil {
				_ = remote.Close()
				exitWithErrorf("%s", serverTF("backup.errors.missing_server_db", map[string]string{"error": statErr.Error()}))
			}
			empty, emptyErr := remote.Empty(context.Background())
			if emptyErr != nil {
				_ = remote.Close()
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": emptyErr.Error()}))
			}
			if !empty {
				_ = remote.Close()
				exitWithErrorf("%s", serverT("backup.errors.remote_not_empty"))
			}
			if err := remote.SeedFromSQLite(context.Background(), sourceDatabase); err != nil {
				_ = remote.Close()
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
			}
			if len(appSecrets) > 0 {
				if _, importErr := remote.ImportSecrets(context.Background(), appSecrets, true); importErr != nil {
					_ = remote.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": importErr.Error()}))
				}
			}
		} else {
			preserveKeyMaterial, _, preserveErr := preserveRemoteKeyMaterial(remote, appSecrets, extracted)
			if preserveErr != nil {
				_ = remote.Close()
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": preserveErr.Error()}))
			}
			if !preserveKeyMaterial && len(appSecrets) > 0 {
				if _, importErr := remote.ImportSecrets(context.Background(), appSecrets, true); importErr != nil {
					_ = remote.Close()
					exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": importErr.Error()}))
				}
			}
		}
		if err := remote.Close(); err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
		if _, statErr := os.Stat(sourceDatabase); statErr == nil {
			if err := os.Remove(sourceDatabase); err != nil {
				exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
			}
		}
	}
	if _, statErr := os.Stat(appSecretsPath); statErr == nil {
		if err := os.Remove(appSecretsPath); err != nil {
			exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
		}
	}
	if err := backup.Install(extracted, backup.InstallOptions{
		ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), DatabasePath: databasePath,
	}); err != nil {
		recordBackupAuditOrLog(loadedConfig, "backup.failed", "cli", "error", "failure", map[string]any{"error_message": fmt.Sprintf("install verified backup: %v", err)})
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	if err := appendBackupAuditEvent(loadedConfig, "backup.restored", "cli", "info", "success", map[string]any{"filename": filepath.Base(restorePath)}); err != nil {
		exitWithErrorf("%s", serverTF("backup.errors.operation_failed", map[string]string{"error": err.Error()}))
	}
	_, _ = consolePrintf("%s\n", serverTF("backup.restore_complete", map[string]string{"filename": filepath.Base(restorePath)}))
	if command, ok := svcmgr.StartCommand(); ok {
		_, _ = consolePrintf("%s\n", serverTF("backup.restore_start_command", map[string]string{"command": command}))
	} else {
		_, _ = consolePrintf("%s\n", serverT("backup.restore_no_service_manager"))
	}
}

func restoreRequiresConfirmation(implicitSelection, systemMode bool) bool {
	return implicitSelection || systemMode
}

func readBackupAppSecrets(filename string) (map[string]string, error) {
	data, err := os.ReadFile(filename)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var secrets map[string]string
	if err := json.Unmarshal(data, &secrets); err != nil {
		return nil, fmt.Errorf("decode application secret rows: %w", err)
	}
	if len(secrets) == 0 {
		return nil, fmt.Errorf("backup application secret rows are empty")
	}
	for name, value := range secrets {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("backup application secrets contain an empty name or value")
		}
	}
	return secrets, nil
}

func readBackupPassword() (string, error) {
	if password := os.Getenv(strings.ToUpper(ProjectName) + "_BACKUP_PASSWORD"); password != "" {
		return password, nil
	}
	return readSecretPrompt(serverT("setup.prompts.backup_password"))
}

func readNewScheduledBackupPassword() (string, error) {
	environmentName := strings.ToUpper(ProjectName) + "_BACKUP_PASSWORD_NEW"
	if password, set := os.LookupEnv(environmentName); set {
		if strings.TrimSpace(password) == "" {
			return "", fmt.Errorf("%s must not be empty", environmentName)
		}
		return password, nil
	}
	password, err := readSecretPrompt(serverT("setup.prompts.new_backup_password"))
	if err != nil {
		return "", err
	}
	confirmation, err := readSecretPrompt(serverT("setup.prompts.confirm_backup_password"))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(password) == "" || password != confirmation {
		return "", fmt.Errorf("password is empty or the confirmation does not match")
	}
	return password, nil
}

func newestFullBackup(directory string) (string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", err
	}
	type candidate struct {
		path    string
		date    time.Time
		modTime time.Time
	}
	var candidates []candidate
	prefix := ProjectName + "_backup_"
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		name := strings.TrimPrefix(entry.Name(), prefix)
		extension := ""
		if strings.HasSuffix(name, ".tar.gz.enc") {
			extension = ".tar.gz.enc"
		} else if strings.HasSuffix(name, ".tar.gz") {
			extension = ".tar.gz"
		} else {
			continue
		}
		dateText := strings.TrimSuffix(name, extension)
		if len(dateText) < len("2006-01-02") {
			continue
		}
		if len(dateText) > len("2006-01-02") {
			suffix := dateText[len("2006-01-02"):]
			if len(suffix) != 7 || suffix[0] != '_' {
				continue
			}
			stamp := suffix[1:]
			if _, parseErr := strconv.Atoi(stamp); parseErr != nil {
				continue
			}
		}
		date, parseErr := time.Parse("2006-01-02", dateText[:len("2006-01-02")])
		if parseErr != nil {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return "", fmt.Errorf("inspect candidate backup %s", entry.Name())
		}
		candidates = append(candidates, candidate{path: filepath.Join(directory, entry.Name()), date: date, modTime: info.ModTime()})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no dated full backup found in %s", filepath.Base(directory))
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].date.Equal(candidates[j].date) {
			return candidates[i].modTime.After(candidates[j].modTime)
		}
		return candidates[i].date.After(candidates[j].date)
	})
	return candidates[0].path, nil
}

func remoteRestoreKeyMaterialMismatch(remote *database.Store, archivedSecrets map[string]string, extracted string) (bool, []string, error) {
	var reasons []string
	archivedInstallationSecret := strings.TrimSpace(archivedSecrets["installation_secret"])
	if archivedInstallationSecret != "" {
		liveInstallationSecret, exists, err := remote.OptionalSecret(context.Background(), "installation_secret")
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return false, nil, fmt.Errorf("read remote installation secret")
		}
		if exists && liveInstallationSecret != archivedInstallationSecret {
			reasons = append(reasons, "installation_secret differs")
		}
	}
	archivedPublicPath := filepath.Join(extracted, "security", "pgp.pub.asc")
	archivedPublic, err := os.ReadFile(archivedPublicPath)
	if err != nil && !os.IsNotExist(err) {
		return false, nil, fmt.Errorf("read archived PGP public key")
	}
	if len(archivedPublic) > 0 {
		archivedFingerprint, err := pgp.Fingerprint(archivedPublic)
		if err != nil {
			return false, nil, fmt.Errorf("read archived PGP fingerprint")
		}
		metadata, err := remote.PGPMetadata(context.Background())
		if err != nil {
			return false, nil, fmt.Errorf("read remote PGP metadata")
		}
		liveFingerprint := ""
		if metadata != nil {
			liveFingerprint = metadata.Fingerprint
		}
		if liveFingerprint == "" {
			livePublic, readErr := os.ReadFile(filepath.Join(paths.GetConfigDir(), "security", "pgp.pub.asc"))
			if readErr != nil && !os.IsNotExist(readErr) {
				return false, nil, fmt.Errorf("read live PGP public key")
			}
			if len(livePublic) > 0 {
				liveFingerprint, err = pgp.Fingerprint(livePublic)
				if err != nil {
					return false, nil, fmt.Errorf("read live PGP fingerprint")
				}
			}
		}
		if liveFingerprint != "" && liveFingerprint != archivedFingerprint {
			reasons = append(reasons, "PGP fingerprint differs")
		}
	}
	return len(reasons) > 0, reasons, nil
}

func preserveRemoteKeyMaterial(remote *database.Store, archivedSecrets map[string]string, extracted string) (bool, []string, error) {
	preserve, reasons, err := remoteRestoreKeyMaterialMismatch(remote, archivedSecrets, extracted)
	if err != nil || !preserve {
		return preserve, reasons, err
	}
	log.Printf("WARN restore.key_material_kept: remote key material differs from archive (%s); archived secrets and PGP files were not installed", strings.Join(reasons, ", "))
	recordAuditEvent("restore.key_material_kept", "backup", "warn", "success", map[string]any{"mismatches": reasons})
	if err := removeArchivedKeyMaterial(extracted); err != nil {
		return false, reasons, fmt.Errorf("remove mismatched archived key material: %w", err)
	}
	return true, reasons, nil
}

func removeArchivedKeyMaterial(extracted string) error {
	if err := os.Remove(filepath.Join(extracted, "secrets.yml")); err != nil && !os.IsNotExist(err) {
		return err
	}
	directory := filepath.Join(extracted, "security")
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "pgp.") {
			continue
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("archived PGP path is not a regular file")
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func restoreAuthorization(loadedConfig *config.ServerConfig) (bool, bool, bool, error) {
	if loadedConfig == nil {
		return false, false, false, fmt.Errorf("configuration is unavailable")
	}
	if strings.EqualFold(loadedConfig.Server.Database.Driver, "sqlite") {
		databasePath, err := sqlitePath(loadedConfig.Server.Database.URL)
		if err != nil {
			return false, false, false, err
		}
		empty, err := sqliteDatabaseEmpty(databasePath)
		if err != nil {
			return false, false, false, err
		}
		if empty {
			return true, true, false, nil
		}
	} else if !strings.EqualFold(loadedConfig.Server.Database.Driver, "sqlite") {
		remote, err := openConfiguredDatabase(loadedConfig)
		if err != nil {
			return false, false, false, err
		}
		empty, emptyErr := remote.Empty(context.Background())
		closeErr := remote.Close()
		if emptyErr != nil {
			return false, false, false, emptyErr
		}
		if closeErr != nil {
			return false, false, false, closeErr
		}
		if empty {
			return true, true, false, nil
		}
	}
	if paths.IsSystemMode() {
		return true, false, false, nil
	}
	current, err := user.Current()
	if err != nil {
		return false, false, false, fmt.Errorf("determine current user: %w", err)
	}
	if current.Username == paths.GetInternalName() {
		return true, false, true, nil
	}
	return false, false, false, nil
}

func sqliteDatabaseEmpty(filename string) (bool, error) {
	info, err := os.Stat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("database path is not a regular file")
	}
	store, err := database.OpenSQLite(filename, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		return false, err
	}
	defer func() { _ = store.Close() }()
	var hasRows bool
	err = store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var checkErr error
		hasRows, checkErr = sqliteHasNonSystemRows(ctx, db)
		return checkErr
	})
	if err != nil {
		return false, err
	}
	return !hasRows, nil
}

func sqliteHasNonSystemRows(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return false, err
	}
	var tableNames []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return false, err
		}
		tableNames = append(tableNames, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, name := range tableNames {
		if database.IsRestoreSystemTable(name) {
			continue
		}
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		var count int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoted).Scan(&count); err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}

func confirmRestore() bool {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false
	}
	_, _ = consoleFprint(os.Stderr, serverT("setup.prompts.restore_confirm"))
	var response string
	if _, err := fmt.Fscanln(os.Stdin, &response); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(response), "y") || strings.EqualFold(strings.TrimSpace(response), "yes")
}

func confirmServiceUninstall() bool {
	_, _ = consoleFprint(os.Stderr, serverT("setup.prompts.service_uninstall_confirm"))
	var response string
	if _, err := fmt.Fscanln(os.Stdin, &response); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(response), "y") || strings.EqualFold(strings.TrimSpace(response), "yes")
}

func removeServiceData() error {
	dirs, err := serviceDataPaths()
	if err != nil {
		return err
	}
	for _, clean := range dirs {
		if err := os.RemoveAll(clean); err != nil {
			return fmt.Errorf("remove %s: %w", filepath.Base(clean), err)
		}
	}
	if pidFile := paths.GetPIDFilePath(); pidFile != "" {
		if err := os.Remove(pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove PID file: %w", err)
		}
	}
	return nil
}

func validateServiceDataPaths() error {
	_, err := serviceDataPaths()
	return err
}

func serviceDataPaths() ([]string, error) {
	projectDir, _ := os.Getwd()
	projectDir, _ = filepath.Abs(projectDir)
	candidates := []string{paths.GetConfigDir(), paths.GetDataDir(), paths.GetCacheDir(), paths.GetLogDir(), paths.GetBackupDir()}
	var dirs []string
	for _, candidate := range candidates {
		absolute, err := filepath.Abs(candidate)
		if err != nil {
			return nil, fmt.Errorf("resolve data directory: %w", err)
		}
		clean := filepath.Clean(absolute)
		if clean == string(filepath.Separator) || filepath.Dir(clean) == clean {
			return nil, fmt.Errorf("refusing to remove unsafe data path %q", clean)
		}
		if rel, err := filepath.Rel(clean, projectDir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("refusing to remove a path that contains the project directory: %q", clean)
		}
		if info, err := os.Lstat(clean); err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return nil, fmt.Errorf("refusing to remove non-directory or symlink path %q", clean)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect data path %q: %w", clean, err)
		}
		nested := false
		for _, parent := range dirs {
			rel, relErr := filepath.Rel(parent, clean)
			if relErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				nested = true
				break
			}
		}
		if nested {
			continue
		}
		if !strings.EqualFold(filepath.Base(clean), paths.GetInternalName()) {
			return nil, fmt.Errorf("refusing to remove data path without the application directory name: %q", clean)
		}
		dirs = append(dirs, clean)
	}
	return dirs, nil
}

func readSecretPrompt(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("interactive terminal input is required")
	}
	_, _ = consoleFprint(os.Stderr, prompt)
	value, err := term.ReadPassword(int(os.Stdin.Fd()))
	_, _ = consoleFprintln(os.Stderr)
	return string(value), err
}

func authorizeServerModeChange(configuration *config.ServerConfig) bool {
	if svcmgr.IsElevated() {
		return true
	}
	if configuration == nil || strings.TrimSpace(configuration.Server.Token) == "" {
		return false
	}
	current, err := user.Current()
	if err != nil {
		return false
	}
	serviceAccount, err := user.Lookup(paths.GetInternalName())
	if err != nil || current.Uid == "" || current.Uid != serviceAccount.Uid {
		return false
	}
	provided, err := readSecretPrompt(serverT("setup.prompts.operator_token"))
	return err == nil && token.ConstantTimeEqual(provided, configuration.Server.Token)
}

func setApplicationMode(value string) {
	mode, err := config.NormalizeConfigMode(value)
	if err != nil {
		exitWithUsagef("invalid application mode %q; choose production, development, or debug", value)
	}
	if paths.IsElevated() && mode != "production" {
		_, _ = consoleFprintln(os.Stderr, "Warning: development and debug modes reduce security protections.")
	}
	if err := config.SaveServerMode(mode); err != nil {
		exitWithErrorf("save application mode: %v", err)
	}
	_, _ = consolePrintf("Application mode set to %s; restart the server to apply it.\n", mode)
}

func maintenanceModeMiddleware(stores ...*database.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			current := currentConfig()
			manualMaintenance := current != nil && current.Server.Maintenance.Enabled
			if manualMaintenance {
				server.SetHealthOperationalState("maintenance", false, nil)
			}
			health := server.HealthSnapshot()
			if !manualMaintenance && health.Status == "maintenance" && health.Maintenance != nil && health.Maintenance.Reason == "operator_maintenance" {
				server.SetHealthOperationalState("", false, nil)
				health = server.HealthSnapshot()
			}
			maintenance := manualMaintenance || health.Status == "maintenance"
			if !maintenance {
				next.ServeHTTP(w, request)
				return
			}
			if isHealthRequestPath(request.URL.Path) {
				next.ServeHTTP(w, request)
				return
			}
			databaseUnavailable := health.Checks.Database == "error"
			if !databaseUnavailable && isReadOnlyMaintenanceRequest(request) {
				next.ServeHTTP(w, request)
				return
			}
			if databaseUnavailable && isReadOnlyMaintenanceRequest(request) {
				usableCache := false
				for _, stateStore := range stores {
					if stateStore != nil && stateStore.HasUsableReadCache() {
						usableCache = true
						break
					}
				}
				exhausted := health.Maintenance != nil && health.Maintenance.SelfHealing.Exhausted
				staticRead := (request.Method == http.MethodGet || request.Method == http.MethodHead) &&
					(!exhausted || usableCache) &&
					(strings.HasPrefix(request.URL.Path, "/static/") || request.URL.Path == "/favicon.ico" || request.URL.Path == "/robots.txt")
				cacheRead := false
				if routes.IsCacheSafeRequest(request.Method, request.URL.Path) || server.IsCacheSafePageRequest(request.Method, request.URL.Path) {
					if exhausted || routes.RequiresDatabaseCache(request.Method, request.URL.Path) || server.IsCacheSafePageRequest(request.Method, request.URL.Path) {
						cacheRead = usableCache
					} else {
						cacheRead = true
					}
				}
				if staticRead || cacheRead {
					next.ServeHTTP(w, request)
					return
				}
			}
			health = server.HealthSnapshot()
			retryAfter := "30"
			reason, message, selfHealing := "operator_maintenance", "Service is in maintenance mode", true
			if health.Maintenance != nil {
				reason, message = health.Maintenance.Reason, health.Maintenance.Message
				selfHealing = health.Maintenance.SelfHealing.Enabled
				if health.Maintenance.SelfHealing.NextAttempt != nil {
					if next, err := time.Parse(time.RFC3339, *health.Maintenance.SelfHealing.NextAttempt); err == nil {
						seconds := int((time.Until(next) + time.Second - 1) / time.Second)
						if seconds > 0 {
							retryAfter = strconv.Itoa(seconds)
						}
					}
				}
			}
			w.Header().Set("Retry-After", retryAfter)
			w.Header().Set("X-Maintenance-Mode", "true")
			w.Header().Set("X-Maintenance-Reason", reason)
			accept := strings.ToLower(request.Header.Get("Accept"))
			if strings.Contains(accept, "text/html") && !strings.HasPrefix(request.URL.Path, "/api/") {
				server.ContextHandler(server.ServeMaintenance).ServeHTTP(w, request)
			} else if strings.Contains(accept, "text/plain") {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "Service is under maintenance\n")
			} else {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": false, "error": "MAINTENANCE", "message": message,
					"details": map[string]any{"reason": reason, "self_healing": selfHealing},
				})
			}
		})
	}
}

func isReadOnlyMaintenanceRequest(request *http.Request) bool {
	switch request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	case http.MethodPost:
		path := strings.TrimSuffix(request.URL.Path, ".txt")
		if path == "/api/graphql" || strings.HasSuffix(path, "/server/graphql") {
			return isReadOnlyGraphQLRequest(request)
		}
		if path == "/api/mcp" || path == "/mcp" || strings.HasSuffix(path, "/server/mcp") {
			return isReadOnlyMCPRequest(request)
		}
		return false
	default:
		return false
	}
}

func maintenanceRequestBody(request *http.Request) ([]byte, bool) {
	if request.Body == nil {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, 64*1024+1))
	request.Body = io.NopCloser(strings.NewReader(string(body)))
	return body, err == nil && len(body) <= 64*1024
}

func isReadOnlyGraphQLRequest(request *http.Request) bool {
	body, ok := maintenanceRequestBody(request)
	if !ok {
		return false
	}
	var payload struct {
		Query         string `json:"query"`
		OperationName string `json:"operationName"`
	}
	if json.Unmarshal(body, &payload) != nil || strings.TrimSpace(payload.Query) == "" {
		return false
	}
	query := strings.TrimSpace(payload.Query)
	lower := strings.ToLower(query)
	if strings.Contains(lower, "mutation") || strings.Contains(lower, "subscription") {
		return false
	}
	if payload.OperationName != "" && strings.Count(lower, "query") > 1 {
		return false
	}
	return isGraphQLQueryDocument(query)
}

func isGraphQLQueryDocument(query string) bool {
	for {
		query = strings.TrimLeft(query, " \t\r\n\ufeff")
		if !strings.HasPrefix(query, "#") {
			break
		}
		if newline := strings.IndexByte(query, '\n'); newline >= 0 {
			query = query[newline+1:]
			continue
		}
		return false
	}
	if strings.HasPrefix(query, "{") {
		return true
	}
	lower := strings.ToLower(query)
	if !strings.HasPrefix(lower, "query") || len(query) == len("query") {
		return false
	}
	separator := query[len("query")]
	return separator == ' ' || separator == '\t' || separator == '\r' || separator == '\n' || separator == '(' || separator == '{'
}

func isReadOnlyMCPRequest(request *http.Request) bool {
	body, ok := maintenanceRequestBody(request)
	if !ok {
		return false
	}
	var payload struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	switch payload.Method {
	case "initialize", "ping", "tools/list", "resources/list", "resources/read", "prompts/list", "prompts/get":
		return true
	default:
		return false
	}
}

func isHealthRequestPath(path string) bool {
	path = strings.TrimSuffix(path, ".txt")
	return path == "/server/healthz" || path == "/healthz" || path == server.APIBasePath()+"/server/healthz" || path == "/api/healthz"
}

type accessLogParams struct {
	Request    *http.Request
	TimeStamp  time.Time
	StatusCode int
	BodySize   int
	Method     string
	Path       string
	ClientIP   string
	Latency    time.Duration
}

func formatAccessLog(params accessLogParams) string {
	if params.Request != nil && params.Method == http.MethodGet && params.StatusCode >= 200 && params.StatusCode < 300 && isHealthRequestPath(params.Request.URL.Path) {
		return ""
	}
	requestPath := safeAccessLogField(redactQueryCredentials(params.Path))
	remoteIP := safeAccessLogField(params.ClientIP)
	method := safeAccessLogField(params.Method)
	protocol := ""
	userAgent, referer, host, requestID := "", "", "", ""
	if params.Request != nil {
		protocol = safeAccessLogField(params.Request.Proto)
		userAgent = safeAccessLogField(params.Request.UserAgent())
		referer = safeAccessLogField(redactQueryCredentials(params.Request.Referer()))
		host = safeAccessLogField(params.Request.Host)
		requestID = safeAccessLogField(params.Request.Header.Get("X-Request-ID"))
	}
	timeValue := params.TimeStamp.UTC().Format(time.RFC3339)
	policy := config.LogKindConfig{Format: "apache"}
	if configuration := currentConfig(); configuration != nil {
		policy = configuration.Server.Logs.Effective("access")
	}
	switch strings.ToLower(policy.Format) {
	case "nginx":
		return fmt.Sprintf("%s - - [%s] \"%s %s %s\" %d %d\n", remoteIP, params.TimeStamp.Format("02/Jan/2006:15:04:05 -0700"), method, requestPath, protocol, params.StatusCode, params.BodySize)
	case "json":
		entry, _ := json.Marshal(map[string]any{"ip": remoteIP, "time": timeValue, "method": method, "path": requestPath, "status": params.StatusCode, "size": params.BodySize, "ua": userAgent})
		return string(entry) + "\n"
	case "custom":
		values := map[string]string{
			"{time}": params.TimeStamp.Format("15:04:05"), "{date}": params.TimeStamp.Format("2006-01-02"),
			"{datetime}": timeValue, "{remote_ip}": remoteIP, "{method}": method, "{path}": requestPath,
			"{query}": "", "{status}": strconv.Itoa(params.StatusCode), "{bytes}": strconv.Itoa(params.BodySize),
			"{latency}": params.Latency.String(), "{latency_ms}": strconv.FormatFloat(float64(params.Latency)/float64(time.Millisecond), 'f', 3, 64),
			"{user_agent}": userAgent, "{referer}": referer, "{request_id}": requestID, "{fqdn}": host,
			"{protocol}": protocol, "{tls_version}": "", "{country}": "", "{asn}": "",
		}
		replacements := make([]string, 0, len(values)*2)
		for key, value := range values {
			replacements = append(replacements, key, value)
		}
		return safeAccessLogField(strings.NewReplacer(replacements...).Replace(policy.Custom)) + "\n"
	default:
		return fmt.Sprintf("%s - - [%s] \"%s %s %s\" %d %d \"%s\" \"%s\"\n",
			remoteIP, params.TimeStamp.Format("02/Jan/2006:15:04:05 -0700"), method, requestPath, protocol,
			params.StatusCode, params.BodySize, referer, userAgent)
	}
}

func accessLogMiddleware(output io.Writer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			started := time.Now()
			tracked := &accessLogResponseWriter{ResponseWriter: writer}
			next.ServeHTTP(tracked, request)
			clientIP := ""
			if resolved := server.ResolveClientIP(request); resolved != nil {
				clientIP = resolved.String()
			}
			status := tracked.status
			if status == 0 {
				status = http.StatusOK
			}
			line := formatAccessLog(accessLogParams{
				Request: request, TimeStamp: time.Now(), StatusCode: status, BodySize: tracked.bytes,
				Method: request.Method, Path: request.URL.RequestURI(), ClientIP: clientIP, Latency: time.Since(started),
			})
			if isHealthRequestPath(request.URL.Path) && (status < http.StatusOK || status >= http.StatusMultipleChoices) {
				log.Printf("ERROR health check failed status=%d", status)
			}
			if line != "" {
				_, _ = io.WriteString(output, line)
			}
		})
	}
}

func setupCoreRequestMiddleware(router chi.Router, accessLog io.Writer) {
	router.Use(routes.RequestIDMiddleware)
	router.Use(accessLogMiddleware(accessLog))
	router.Use(routes.URLNormalizeMiddleware)
	router.Use(routes.PathSecurityMiddleware)
	router.Use(routes.SecurityHeadersMiddleware)
}

type accessLogResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (writer *accessLogResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *accessLogResponseWriter) Write(body []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	count, err := writer.ResponseWriter.Write(body)
	writer.bytes += count
	return count, err
}

func (writer *accessLogResponseWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func safeAccessLogField(value string) string {
	var result strings.Builder
	for _, character := range value {
		if character < 0x20 || character > 0x7e {
			result.WriteByte(' ')
			continue
		}
		if character == '"' || character == '\\' {
			result.WriteByte('\\')
		}
		result.WriteRune(character)
	}
	return result.String()
}

func redactQueryCredentials(requestPath string) string {
	parsed, err := url.ParseRequestURI(requestPath)
	if err != nil {
		return requestPath
	}
	query := parsed.Query()
	changed := false
	for key := range query {
		if isSensitiveQueryParameter(key) {
			query[key] = []string{"[redacted]"}
			changed = true
		}
	}
	if changed {
		parsed.RawQuery = query.Encode()
	}
	return parsed.RequestURI()
}

func isSensitiveQueryParameter(key string) bool {
	switch strings.ToLower(key) {
	case "token", "session", "code", "key", "password", "secret", "auth", "pwd", "api_key", "apikey", "access_token", "refresh_token":
		return true
	default:
		return false
	}
}

func guaranteedRecovery() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			tracked := &recoveryResponseWriter{ResponseWriter: writer}
			defer func() {
				if recovered := recover(); recovered != nil {
					panicMessage := metrics.SanitizeLogMessage(fmt.Sprint(recovered))
					verbose := verbosePanicDetailsEnabled()
					if verbose {
						log.Printf("request panic recovered: request_id=%s panic=%s\n%s", request.Header.Get("X-Request-ID"), panicMessage, debug.Stack())
					} else {
						log.Printf("request panic recovered: request_id=%s panic=%s", request.Header.Get("X-Request-ID"), panicMessage)
					}
					if tracked.written {
						return
					}
					writeRecoveryFallback(tracked, request)
				}
			}()
			next.ServeHTTP(tracked, request)
		})
	}
}

func writeRecoveryFallback(writer http.ResponseWriter, request *http.Request) {
	acceptsJSON := false
	apiRequest := false
	if request != nil {
		acceptsJSON = strings.Contains(request.Header.Get("Accept"), "application/json")
		apiRequest = request.URL != nil && strings.HasPrefix(request.URL.Path, "/api/")
	}
	if acceptsJSON || apiRequest {
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(writer, "{\"ok\":false,\"error\":\"SERVER_ERROR\",\"message\":%q}\n", http.StatusText(http.StatusInternalServerError))
		return
	}
	rendered := false
	func() {
		defer func() { _ = recover() }()
		server.ContextHandler(server.ServeInternalError).ServeHTTP(writer, request)
		rendered = true
	}()
	if rendered {
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusInternalServerError)
	message := http.StatusText(http.StatusInternalServerError)
	_, _ = fmt.Fprintf(writer, "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>500 %s</title></head><body><main><h1>500 %s</h1><p><a href=\"/\">Home</a></p></main></body></html>", message, message)
}

type recoveryResponseWriter struct {
	http.ResponseWriter
	written bool
}

func (writer *recoveryResponseWriter) WriteHeader(status int) {
	if writer.written {
		return
	}
	writer.written = true
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *recoveryResponseWriter) Write(body []byte) (int, error) {
	if !writer.written {
		writer.WriteHeader(http.StatusOK)
	}
	return writer.ResponseWriter.Write(body)
}

func (writer *recoveryResponseWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func setupWebRoutes(router chi.Router) {
	setupWebRoutesWithDebug(router, false)
}

func operatorTokenPageMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		parts := strings.Fields(request.Header.Get("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			writer.Header().Set("WWW-Authenticate", `Bearer realm="jokes"`)
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !server.ValidateOperatorToken(parts[1]) {
			if _, err := server.AuthenticateBearer(request.Context(), parts[1]); err == nil {
				writer.WriteHeader(http.StatusForbidden)
				return
			}
			writer.Header().Set("WWW-Authenticate", `Bearer realm="jokes"`)
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func setupWebRoutesWithDebug(router chi.Router, debugEnabled bool) {
	// Generated stylesheets are exact routes and must be registered before the static catch-all.
	router.Get("/static/css/runtime.css", server.ServeRuntimeCSS)
	router.Head("/static/css/runtime.css", server.ServeRuntimeCSS)
	router.Get("/static/css/swagger-theme.css", func(writer http.ResponseWriter, request *http.Request) {
		server.ServeGeneratedCSS(writer, request, swagger.ThemeCSS())
	})
	router.Head("/static/css/swagger-theme.css", func(writer http.ResponseWriter, request *http.Request) {
		server.ServeGeneratedCSS(writer, request, swagger.ThemeCSS())
	})
	router.Get("/static/css/graphql-theme.css", func(writer http.ResponseWriter, request *http.Request) {
		server.ServeGeneratedCSS(writer, request, graphqlapi.ThemeCSS())
	})
	router.Head("/static/css/graphql-theme.css", func(writer http.ResponseWriter, request *http.Request) {
		server.ServeGeneratedCSS(writer, request, graphqlapi.ThemeCSS())
	})
	router.Get("/static/*", server.ContextHandler(server.ServeStatic))
	router.Head("/static/*", server.ContextHandler(server.ServeStatic))

	// PWA files
	router.Get("/manifest.json", server.ContextHandler(server.ServeManifest))
	router.Get("/sw.js", server.ContextHandler(server.ServeServiceWorker))

	// Security and robots
	router.Get("/favicon.ico", server.ServeFavicon)
	router.Head("/favicon.ico", server.ServeFavicon)
	router.Get("/robots.txt", server.ServeRobotsTxt)
	router.Head("/robots.txt", server.ServeRobotsTxt)
	router.Get("/.well-known/gpc.json", server.ServeGPCJSON)
	router.Head("/.well-known/gpc.json", server.ServeGPCJSON)
	router.Get("/sitemap.xml", server.ServeSitemap)
	router.Head("/sitemap.xml", server.ServeSitemap)
	router.Get("/sitemap-{part}.xml", server.ServeSitemapPart)
	router.Head("/sitemap-{part}.xml", server.ServeSitemapPart)
	router.Get("/feed.xml", server.ServeAtomFeed)
	router.Head("/feed.xml", server.ServeAtomFeed)
	router.Get("/rss.xml", server.ServeRSSFeed)
	router.Head("/rss.xml", server.ServeRSSFeed)
	router.Get("/.well-known/security.txt", server.ServeSecurityTxt)
	router.Head("/.well-known/security.txt", server.ServeSecurityTxt)
	router.Get("/.well-known/pgp-key.asc", server.ServePGPPublicKey)
	router.Head("/.well-known/pgp-key.asc", server.ServePGPPublicKey)
	router.Get("/branding/assets/{name}", server.ServeBrandingAsset)
	router.Head("/branding/assets/{name}", server.ServeBrandingAsset)
	router.Get("/.well-known/llms.txt", server.ServeLLMSTxt)
	router.Head("/.well-known/llms.txt", server.ServeLLMSTxt)
	router.Get("/llms.txt", server.ServeLLMSTxt)
	router.Head("/llms.txt", server.ServeLLMSTxt)

	// Public server pages
	router.Post("/server/contact", server.ContextHandler(server.SubmitContact))
	router.Post("/server/announcements/dismiss", server.ContextHandler(server.DismissAnnouncement))
	router.Get("/server", func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, server.PathURL(request, "/server/about"), http.StatusMovedPermanently)
	})
	server.RegisterPageRoutes(router)
	registerDebugRoutes(router, debugEnabled)
	router.Get("/server/tracking.js", server.ServeTrackingJavaScript)
	router.Post("/server/preferences", server.ContextHandler(server.SavePreferences))
	router.Post("/server/consent", server.ContextHandler(server.SaveConsent))
	router.Post("/server/ccpa", server.ContextHandler(server.SaveCCPA))
	for _, action := range []string{"create", "restore", "reveal", "rotate", "revoke", "forget"} {
		router.Post("/server/preferences/token/"+action, server.ContextHandler(server.OwnerTokenAction))
	}
	router.Post("/server/preferences/tokens", server.ContextHandler(server.LinkedTokenAction))
	for _, action := range []string{"reveal", "rotate", "update", "revoke"} {
		router.Post("/server/preferences/tokens/{token_id}/"+action, server.ContextHandler(server.LinkedTokenAction))
	}
	router.Post("/server/preferences/sync", server.ContextHandler(server.ImportPreferenceSync))
	router.Get("/server/preferences/sync/import", server.ContextHandler(server.ImportPreferenceSync))

	discoveryRoutes := make([]server.DiscoveryRoute, 0)
	for _, apiRoute := range apiregistry.Default().Routes() {
		discoveryRoutes = append(discoveryRoutes, server.DiscoveryRoute{
			Method: apiRoute.Method, Path: apiRoute.Path, Summary: apiRoute.Summary,
			Auth: apiRoute.Auth, Listed: apiRoute.Listed, Internal: apiRoute.Internal,
			Request: apiRoute.Request, Response: apiRoute.Response,
		})
	}
	_ = chi.Walk(router, func(method, routePath string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(routePath, "/api/") || routePath == "/healthz" {
			return nil
		}
		discoveryRoutes = append(discoveryRoutes, server.DiscoveryRoute{Method: method, Path: routePath, Listed: !strings.HasPrefix(routePath, "/api/")})
		return nil
	})
	server.SetDiscoveryRoutes(discoveryRoutes)
	if err := routes.RegisterImplicitHeadRoutes(router); err != nil {
		panic(err)
	}
	router.NotFound(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/") {
			writer.Header().Set("Content-Type", "application/json; charset=utf-8")
			writer.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(writer).Encode(map[string]any{"ok": false, "error": "NOT_FOUND", "message": "resource not found"})
			return
		}
		server.ContextHandler(server.ServeNotFound).ServeHTTP(writer, request)
	})
}

func registerMetricsRoutes(router chi.Router, handlers map[string]http.Handler, rootAliases bool) {
	_ = router
	routes.RegisterMetricsRoutes(handlers, rootAliases)
}

func registerRootHealthAlias(router chi.Router, enabled bool) {
	_ = router
	routes.RegisterRootHealthAlias(enabled)
}

func getJokesPath(dataDir string) string {
	// If data dir provided via flag, use it
	if dataDir != "" {
		return filepath.Join(dataDir, "jokes.json")
	}

	// Try multiple locations for jokes.json
	possiblePaths := []string{
		"src/data/jokes.json",
		"data/jokes.json",
		"/usr/share/apimgr/jokes/jokes.json",
		"/opt/apimgr/jokes/jokes.json",
	}

	// Check if executable directory has the data
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		possiblePaths = append([]string{
			filepath.Join(exeDir, "src/data/jokes.json"),
			filepath.Join(exeDir, "data/jokes.json"),
		}, possiblePaths...)
	}

	for _, path := range possiblePaths {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	// Default to src/data/jokes.json
	return "src/data/jokes.json"
}

func loadJokesDataset(dataDir string) error {
	if dataDir == "" {
		log.Print("Loading embedded jokes dataset")
		return models.LoadEmbeddedJokes()
	}
	jokesPath := getJokesPath(dataDir)
	if _, err := os.Stat(jokesPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("Jokes file is not present at %s; loading embedded dataset", jokesPath)
			return models.LoadEmbeddedJokes()
		}
		return fmt.Errorf("inspect jokes file %s: %w", jokesPath, err)
	}
	log.Printf("Loading jokes from: %s", jokesPath)
	return models.LoadJokes(jokesPath)
}

func printHelp() {
	_, _ = consolePrintf("%s\n", i18n.TranslateFormat(activeServerLanguage, "server_cli.help.title", map[string]string{"name": binaryName()}))
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s: %s\n", serverT("help.version_label"), effectiveVersion())
	if OfficialSite != "" {
		_, _ = consolePrintf("%s: %s\n", serverT("help.website_label"), OfficialSite)
	}
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s:\n", serverT("help.usage"))
	_, _ = consolePrintf("  %s [flags]\n", binaryName())
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s:\n", serverT("help.flags"))
	_, _ = consolePrintf("  -h, --help             %s\n", serverT("help.flag_help"))
	_, _ = consolePrintf("  -v, --version          %s\n", serverT("help.flag_version"))
	_, _ = consolePrintf("  --debug                %s\n", serverT("help.flag_debug"))
	_, _ = consolePrintf("  --color auto|on|off    %s\n", serverT("help.flag_color"))
	_, _ = consolePrintf("  --lang <language>      %s\n", serverT("help.language"))
	_, _ = consolePrintf("  --status               %s\n", serverT("help.flag_status"))
	_, _ = consolePrintf("  --daemon               %s\n", serverT("help.flag_daemon"))
	_, _ = consolePrintf("  --data <dir>           %s\n", serverT("help.flag_data"))
	_, _ = consolePrintf("  --config <dir>         %s\n", serverT("help.flag_config"))
	_, _ = consolePrintf("  --cache <dir>          %s\n", serverT("help.flag_cache"))
	_, _ = consolePrintf("  --backup <dir>         %s\n", serverT("help.flag_backup"))
	_, _ = consolePrintf("  --log <dir>            %s\n", serverT("help.flag_log"))
	_, _ = consolePrintf("  --pid <file>           %s\n", serverT("help.flag_pid"))
	_, _ = consolePrintf("  --shell <action>       %s\n", serverT("help.flag_shell"))
	_, _ = consolePrintf("  --address <addr>       %s\n", serverT("help.flag_address"))
	_, _ = consolePrintf("  --baseurl <path>       %s\n", serverT("help.flag_baseurl"))
	_, _ = consolePrintf("  --port <port>          %s\n", serverT("help.flag_port"))
	_, _ = consolePrintf("  --mode <mode>          %s\n", serverT("help.flag_mode"))
	_, _ = consolePrintf("  --service <cmd>        %s\n", serverT("help.flag_service"))
	_, _ = consolePrintf("  --maintenance <cmd>    %s\n", serverT("help.flag_maintenance"))
	_, _ = consolePrintf("  --update <cmd>         %s\n", serverT("help.flag_update"))
	_, _ = consolePrintf("%s:\n", serverT("help.examples"))
	_, _ = consolePrintf("  %s                            %s\n", binaryName(), serverT("help.example_start"))
	_, _ = consolePrintf("  %s --port 8080                %s\n", binaryName(), serverT("help.example_port"))
	_, _ = consolePrintf("  %s --address 127.0.0.1        %s\n", binaryName(), serverT("help.example_address"))
	_, _ = consolePrintf("  %s --service --install        %s\n", binaryName(), serverT("help.example_install"))
	_, _ = consolePrintf("  %s --maintenance backup       %s\n", binaryName(), serverT("help.example_backup"))
	_, _ = consolePrintf("  %s --maintenance backup test  %s\n", binaryName(), serverT("help.example_backup_test"))
	_, _ = consolePrintf("  %s --maintenance email test --dry-run  %s\n", binaryName(), serverT("help.example_email_dry_run"))
	_, _ = consolePrintf("  %s --maintenance security list  %s\n", binaryName(), serverT("help.example_security_list"))
	_, _ = consolePrintf("  %s --maintenance secret rotate encryption_key  %s\n", binaryName(), serverT("help.example_rotate_key"))
	_, _ = consolePrintf("  %s --maintenance scheduler list  %s\n", binaryName(), serverT("help.example_scheduler"))
	_, _ = consolePrintf("  %s --maintenance mode on      %s\n", binaryName(), serverT("help.example_maintenance"))
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s:\n", serverT("help.configuration"))
	_, _ = consolePrintf("  %s  /etc/%s/%s/server.yml\n", serverT("help.configuration_root"), paths.GetInternalOrg(), paths.GetInternalName())
	_, _ = consolePrintf("  %s  ~/.config/%s/%s/server.yml\n", serverT("help.configuration_user"), paths.GetInternalOrg(), paths.GetInternalName())
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s:\n", serverT("help.api_endpoints"))
	apiBasePath := server.APIBasePath()
	_, _ = consolePrintf("  GET  /server/healthz             %s\n", serverT("help.endpoint_health_html"))
	_, _ = consolePrintf("  GET  %s/server/healthz      %s\n", apiBasePath, serverT("help.endpoint_health_json"))
	_, _ = consolePrintf("  GET  %s/jokes/random        %s\n", apiBasePath, serverT("help.endpoint_random"))
	_, _ = consolePrintf("  GET  %s/jokes/{id}          %s\n", apiBasePath, serverT("help.endpoint_joke"))
	_, _ = consolePrintf("  GET  %s/jokes/all           %s\n", apiBasePath, serverT("help.endpoint_all"))
	_, _ = consolePrintf("  GET  %s/jokes/categories    %s\n", apiBasePath, serverT("help.endpoint_categories"))
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s\n", serverT("help.exit_codes"))
}

func commandHelp(args []string, commands ...string) (string, bool) {
	for index := 0; index+1 < len(args); index++ {
		next := args[index+1]
		if next != "--help" && next != "-h" && next != "help" {
			continue
		}
		for _, command := range commands {
			if args[index] == "--"+command {
				return command, true
			}
		}
	}
	return "", false
}

func validateLongFlagForms(flagSet *flag.FlagSet, args []string) error {
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			break
		}
		if argument == "-h" || argument == "-v" {
			continue
		}
		if strings.HasPrefix(argument, "--") {
			name, _, hasValue := strings.Cut(strings.TrimPrefix(argument, "--"), "=")
			if name == "h" || name == "v" {
				return fmt.Errorf("flag --%s is an unsupported short alias; use -%s", name, name)
			}
			registered := flagSet.Lookup(name)
			if registered != nil && !hasValue && !isBoolFlag(registered) && index+1 < len(args) {
				index++
			}
			continue
		}
		if !strings.HasPrefix(argument, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(argument, "-"), "=")
		if name == "h" || name == "v" {
			return fmt.Errorf("short flag -%s does not accept a value", name)
		}
		if strings.HasPrefix(name, "test.") {
			continue
		}
		if flagSet.Lookup(name) != nil {
			return fmt.Errorf("flag -%s uses an unsupported single-dash form; use --%s", name, name)
		}
	}
	return nil
}

func isBoolFlag(value *flag.Flag) bool {
	boolean, ok := value.Value.(interface{ IsBoolFlag() bool })
	return ok && boolean.IsBoolFlag()
}

func extractBackupModifierFlags(args []string) ([]string, []string) {
	backupCommandIndex := -1
	for index := 0; index < len(args); index++ {
		if args[index] == "--" {
			break
		}
		if args[index] == "--maintenance" && index+1 < len(args) {
			if args[index+1] == "backup" {
				backupCommandIndex = index + 2
			}
			break
		}
		if strings.HasPrefix(args[index], "--maintenance=") {
			if strings.TrimPrefix(args[index], "--maintenance=") == "backup" {
				backupCommandIndex = index + 1
			}
			break
		}
	}
	if backupCommandIndex < 0 {
		return args, nil
	}
	filtered := make([]string, 0, len(args))
	modifiers := make([]string, 0, 2)
	filtered = append(filtered, args[:backupCommandIndex]...)
	for index, argument := range args[backupCommandIndex:] {
		if argument == "--" {
			filtered = append(filtered, args[backupCommandIndex+index:]...)
			break
		}
		switch argument {
		case "--include-data", "--include-ssl":
			modifiers = append(modifiers, argument)
		default:
			filtered = append(filtered, argument)
		}
	}
	return filtered, modifiers
}

func printCommandHelp(command string) {
	if command == "shell" {
		handleShellCommand([]string{"help"})
		return
	}
	if command == "service" {
		printServiceHelp()
		return
	}
	if command == "maintenance" {
		printMaintenanceHelp()
		return
	}
	if command == "update" {
		printUpdateHelp()
		return
	}
}

func printUpdateHelp() {
	_, _ = consolePrintln(serverT("update.help_title"))
	_, _ = consolePrintf("  %s\n", serverT("update.help_check"))
	_, _ = consolePrintf("  %s\n", serverT("update.help_compare"))
	_, _ = consolePrintf("  %s\n", serverT("update.help_install"))
	_, _ = consolePrintf("  %s\n", serverT("update.help_branch"))
	_, _ = consolePrintln()
	_, _ = consolePrintln(serverT("update.help_examples"))
	_, _ = consolePrintf("  %s --update check\n", binaryName())
	_, _ = consolePrintf("  %s --update yes\n", binaryName())
	_, _ = consolePrintf("  %s --update branch beta\n", binaryName())
	_, _ = consolePrintln()
	_, _ = consolePrintf("%s\n", serverTF("update.current_version", map[string]string{"version": effectiveVersion()}))
	branch := "stable"
	if configuration := currentConfig(); configuration != nil && strings.TrimSpace(configuration.Server.Update.Branch) != "" {
		branch = configuration.Server.Update.Branch
	}
	_, _ = consolePrintf("%s\n", serverTF("update.current_branch", map[string]string{"branch": branch}))
}

func printMaintenanceHelp() {
	_, _ = consolePrintf("%s\n", serverTF("help.command_title", map[string]string{"command": "Maintenance"}))
	_, _ = consolePrintf("%s\n", serverT("help.usage"))
	_, _ = consolePrintf("  %s --maintenance backup [file] [--include-data] [--include-ssl]\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance backup test [file]\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance restore [file]\n", binaryName())
	_, _ = consolePrintln("  --maintenance update {check|yes|branch <stable|beta|devel>}")
	_, _ = consolePrintln("  --maintenance mode {production|development|debug}")
	_, _ = consolePrintln("  --maintenance setup")
	_, _ = consolePrintln("  --maintenance config show")
	_, _ = consolePrintln("  --maintenance pgp|security|secret|token|data|compliance|scheduler|email|tor [arguments]")
	_, _ = consolePrintln()
	_, _ = consolePrintln("Examples:")
	_, _ = consolePrintf("  %s --maintenance backup\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance backup /path/to/backup.tar.gz --include-data\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance restore /path/to/backup.tar.gz\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance update check\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance mode development\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance setup\n", binaryName())
	_, _ = consolePrintf("  %s --maintenance config show\n", binaryName())
	_, _ = consolePrintf("%s\n", serverT("help.maintenance_exit_codes"))
}

func handleShellCommand(args []string) {
	if len(args) == 0 {
		exitWithUsagef("%s", serverT("help.shell_usage"))
	}
	action, shell := args[0], ""
	if len(args) > 1 {
		shell = args[1]
	}
	if shell == "" {
		if shellPath := strings.TrimSpace(os.Getenv("SHELL")); shellPath != "" {
			shell = filepath.Base(shellPath)
		}
	}
	if shell == "" {
		shell = "bash"
	}
	binary := binaryName()
	if action == "help" {
		_, _ = consolePrintf("%s\n  --shell %s [SHELL]\n  --shell %s [SHELL]\n%s: bash, zsh, fish, sh, dash, ksh, powershell, pwsh\n", serverTF("help.shell_title", map[string]string{"binary": binary}), serverT("help.shell_completions"), serverT("help.shell_init"), serverT("help.shell_supported"))
		_, _ = consolePrintf("%s\n", serverT("help.shell_exit_codes"))
		return
	}
	if action == "init" {
		switch shell {
		case "bash", "zsh":
			_, _ = consolePrintf("source <(%s --shell completions %s)\n", binary, shell)
		case "fish":
			_, _ = consolePrintf("%s --shell completions fish | source\n", binary)
		case "powershell", "pwsh":
			_, _ = consolePrintf("Invoke-Expression (& %s --shell completions powershell)\n", binary)
		case "sh", "dash", "ksh":
			_, _ = consolePrintf("# %s: %s has no programmable completion, nothing to load\n", binary, shell)
		default:
			exitWithUsagef("%s", serverTF("help.shell_unsupported", map[string]string{"shell": shell}))
		}
		return
	}
	if action != "completions" {
		exitWithUsagef("%s", serverT("help.shell_usage"))
	}
	if !shellSupportsCompletions(shell) {
		exitWithUsagef("%s", serverTF("help.shell_unsupported", map[string]string{"shell": shell}))
	}
	flags := "--help --version --status --daemon --shell --mode --config --data --cache --log --backup --pid --address --baseurl --port --service --maintenance --update --color --lang --debug"
	safeName := strings.Map(func(char rune) rune {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' {
			return char
		}
		return '_'
	}, binary)
	switch shell {
	case "bash":
		_, _ = consolePrintf("_%s_complete() { local cur=\"${COMP_WORDS[COMP_CWORD]}\"; if (( COMP_CWORD > 1 )) && [[ \"${COMP_WORDS[COMP_CWORD-1]}\" == --color ]]; then COMPREPLY=( $(compgen -W 'auto on off' -- \"$cur\") ); else COMPREPLY=( $(compgen -W '%s' -- \"$cur\") ); fi; }\ncomplete -F _%s_complete %s\n", safeName, flags, safeName, binary)
	case "zsh":
		_, _ = consolePrintf("#compdef %s\n_arguments '*:flag:((%s))' '--color[Color output]:color:(auto on off)'\n", binary, strings.ReplaceAll(flags, "--", ""))
	case "fish":
		_, _ = consolePrintf("complete -c %s -f -a '%s'\ncomplete -c %s -l color -r -a 'auto on off'\n", binary, flags, binary)
	case "powershell", "pwsh":
		items := strings.ReplaceAll(strings.ReplaceAll(flags+" auto on off", "--", ""), " ", "','")
		_, _ = consolePrintf("Register-ArgumentCompleter -CommandName %s -ScriptBlock { param($wordToComplete) @('%s') | Where-Object { $_ -like \"$wordToComplete*\" } }\n", binary, items)
	default:
		exitWithUsagef("%s", serverTF("help.shell_unsupported", map[string]string{"shell": shell}))
	}
}

func shellSupportsCompletions(shell string) bool {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash", "zsh", "fish", "powershell", "pwsh":
		return true
	default:
		return false
	}
}

func checkStatus() int {
	settings := config.ReadStatusSettings()
	listenerAddress := listenAddr
	if listenerAddress == "" {
		listenerAddress = strings.TrimSpace(os.Getenv("LISTEN"))
	}
	if listenerAddress == "" {
		listenerAddress = settings.Address
	}
	listenerPort := port
	if listenerPort == "" {
		listenerPort = os.Getenv("PORT")
	}
	if listenerPort == "" {
		listenerPort = settings.Port
	}
	if listenerPort == "" {
		return printStatusFailure("server listener port is not configured")
	}
	basePath := settings.BaseURL
	if baseURL != "" {
		basePath = baseURL
	}
	normalizedBasePath, normalizeErr := config.NormalizeBaseURL(basePath)
	if normalizeErr != nil {
		return printStatusFailure("server URL path is invalid")
	}
	basePath = normalizedBasePath
	healthDetails, err := probeConfiguredHealthDetailsAt(listenerPort, basePath, settings.SSL, listenerAddress)
	if err != nil {
		return printStatusFailure(err.Error())
	}
	pid := 0
	if runtime.GOOS == "windows" {
		status, statusErr := svcmgr.GetStatus()
		if statusErr != nil || !status.Running {
			return printStatusFailure("Windows service is not running")
		}
		pid = status.PID
	} else if pidPath := paths.GetPIDFilePath(); pidPath != "" {
		if data, readErr := os.ReadFile(pidPath); readErr == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
	}
	if pid > 0 {
		_, _ = consolePrintln(i18n.TranslateFormat(activeServerLanguage, "server_cli.status.running_pid", map[string]string{"binary": binaryName(), "pid": strconv.Itoa(pid)}))
	} else {
		_, _ = consolePrintln(i18n.TranslateFormat(activeServerLanguage, "server_cli.status.running", map[string]string{"binary": binaryName()}))
	}
	_, _ = consolePrintln(serverTF("status.health_status", map[string]string{"status": healthDetails.Status}))
	updateStatus, latestVersion, checkedAt, updateTaskFailed := persistedUpdateCheckStatus()
	_, _ = consolePrintln(i18n.TranslateFormat(activeServerLanguage, "server_cli.status.update_check", map[string]string{
		"update_status":  serverT("status.update_value." + updateStatus),
		"latest_version": latestVersion, "checked_at": checkedAt,
	}))
	if updateTaskFailed {
		_, _ = consolePrintln(serverT("status.update_check_failed"))
	}
	printOverlayStatus(healthDetails)
	return 0
}

func printStatusFailure(reason string) int {
	_, _ = consoleFprintln(os.Stderr, serverTF("status.unhealthy", map[string]string{"reason": reason}))
	return 1
}

func renderStartupBanner(configuration *config.ServerConfig, listenerPorts config.ListenerPorts, torManager *overlay.TorManager, i2pManager *overlay.I2PService, i2pEnabled bool) (string, serverbanner.ServerBannerInfo) {
	if configuration == nil {
		return "", serverbanner.ServerBannerInfo{}
	}
	urls := startupBannerURLs(listenerPorts)
	if len(urls) == 0 {
		log.Printf("WARN public hostname could not be resolved; startup URLs omitted")
	}
	torAddress, i2pAddress := "", ""
	if torManager != nil {
		torAddress = torManager.Address()
	}
	if i2pEnabled && i2pManager != nil {
		i2pAddress = i2pManager.Address()
	}
	listenPort := strings.TrimSpace(listenerPorts.HTTP)
	if listenPort == "" {
		listenPort = strings.TrimSpace(listenerPorts.HTTPS)
	}
	ipv4, ipv6 := server.PublicIPAddresses()
	globalIP := ipv6
	if globalIP == "" {
		globalIP = ipv4
	}
	runningAs := startupRunningAs()
	width := terminal.GetTerminalSize().Cols
	displayEnvironment := display.DetectDisplayEnv()
	colorsEnabled := startupColorEnabled(configuration, displayEnvironment)
	emojisEnabled := startupEmojiEnabled(configuration, displayEnvironment)
	info := serverbanner.ServerBannerInfo{
		AppName: ProjectName, Version: effectiveVersion(), AppMode: appmode.GetAppModeString(),
		RunningAs: runningAs, GlobalIP: globalIP, ListenPort: listenPort,
		StartupDatetime: i18n.FormatTimeInZone(time.Now(), activeServerLanguage, i18n.ConfiguredServerTimezone()),
		URLs:            urls, OnionAddress: torAddress, I2PAddress: i2pAddress,
		SetupRequired: configuration.Server.TokenCreated, Lang: activeServerLanguage,
	}
	if configuration.Server.TokenCreated {
		info.SetupToken = configuration.Server.Token
	}
	return serverbanner.RenderServerStartupBanner(info, width, emojisEnabled, colorsEnabled), info
}

func startupRunningAs() string {
	if runtime.GOOS == "windows" {
		current, err := user.Current()
		if err == nil && strings.TrimSpace(current.Username) != "" {
			return strings.TrimSpace(current.Username)
		}
		if name := strings.TrimSpace(os.Getenv("USERNAME")); name != "" {
			return name
		}
		return "unknown"
	}
	uid := strconv.Itoa(os.Geteuid())
	name := uid
	if resolved, lookupErr := user.LookupId(uid); lookupErr == nil && strings.TrimSpace(resolved.Username) != "" {
		name = strings.TrimSpace(resolved.Username)
	}
	gid := strconv.Itoa(os.Getegid())
	group := gid
	if resolved, lookupErr := user.LookupGroupId(gid); lookupErr == nil && strings.TrimSpace(resolved.Name) != "" {
		group = strings.TrimSpace(resolved.Name)
	}
	return name + " " + group
}

func refreshPublicIPAddresses(ctx context.Context) error {
	ipv4, ipv6, err := publicip.Detect(ctx)
	if err != nil {
		return err
	}
	server.SetPublicIPAddresses(ipv4, ipv6)
	return nil
}

func publicIPRefreshEnabled(configuration *config.ServerConfig) bool {
	if configuration == nil {
		return false
	}
	task, configured := configuration.Server.Schedule.Tasks["public_ip_refresh"]
	return !configured || task.IsEnabled(true)
}

func startupColorEnabled(configuration *config.ServerConfig, environment display.DisplayEnv) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if explicit, enabled := serverColorOverride(); explicit {
		return environment.IsTerminal && enabled
	}
	if configuration != nil && configuration.Output.ColorSet {
		return environment.IsTerminal && !environment.IsDumbTerminal() && configuration.Output.Color
	}
	return display.CanUseColor(environment, false)
}

func startupEmojiEnabled(configuration *config.ServerConfig, environment display.DisplayEnv) bool {
	if environment.IsDumbTerminal() || os.Getenv("NO_COLOR") != "" {
		return false
	}
	if configuration != nil && configuration.Output.EmojiSet {
		return environment.IsTerminal && configuration.Output.Emoji
	}
	return environment.IsTerminal && os.Getenv("NO_COLOR") == ""
}

func serverColorOverride() (bool, bool) {
	value := strings.TrimSpace(colorFlag)
	if strings.EqualFold(value, "auto") {
		return false, false
	}
	enabled, err := config.ParseBool(value, false)
	return err == nil, enabled
}

func startupBannerURLs(listenerPorts config.ListenerPorts) []string {
	listeners := []struct {
		port string
		tls  bool
	}{{port: listenerPorts.HTTP}, {port: listenerPorts.HTTPS, tls: true}}
	addresses := make([]string, 0, len(listeners))
	for _, listener := range listeners {
		if listener.port == "" || listener.port == "0" {
			continue
		}
		request := &http.Request{}
		if listener.tls {
			request.TLS = &tls.ConnectionState{}
		}
		address := server.BuildURL(request, "/")
		parsed, err := url.Parse(address)
		if err != nil || parsed.Hostname() == "" || strings.EqualFold(parsed.Hostname(), "localhost") {
			continue
		}
		if ip := net.ParseIP(parsed.Hostname()); ip != nil && ip.IsLoopback() {
			continue
		}
		addresses = append(addresses, address)
	}
	return addresses
}

func waitForStartupOverlayAddresses(torManager *overlay.TorManager, i2pManager *overlay.I2PService, i2pEnabled bool) {
	pending := func() bool {
		if torManager != nil && torManager.State() == "starting" && torManager.Address() == "" {
			return true
		}
		return i2pEnabled && i2pManager != nil && (i2pManager.State() == "starting" || i2pManager.State() == "building") && i2pManager.Address() == ""
	}
	deadline := time.Now().Add(5 * time.Second)
	for pending() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
}

func probeConfiguredHealth(portValue, basePath string, sslEnabled bool) (string, error) {
	return probeConfiguredHealthAt(portValue, basePath, sslEnabled, "")
}

func probeConfiguredHealthAt(portValue, basePath string, sslEnabled bool, configuredAddress string) (string, error) {
	details, err := probeConfiguredHealthDetailsAt(portValue, basePath, sslEnabled, configuredAddress)
	return details.Status, err
}

type statusHealthDetails struct {
	Status string
	Tor    struct {
		Running bool   `json:"running"`
		State   string `json:"state"`
		Host    string `json:"hostname"`
	} `json:"tor"`
	I2P struct {
		Running  bool   `json:"running"`
		State    string `json:"state"`
		Host     string `json:"hostname"`
		Provider string `json:"provider"`
	} `json:"i2p"`
}

func probeConfiguredHealthDetailsAt(portValue, basePath string, sslEnabled bool, configuredAddress string) (statusHealthDetails, error) {
	listeners, err := config.ResolveListenerPorts(portValue, sslEnabled)
	if err != nil {
		return statusHealthDetails{}, fmt.Errorf("invalid server listener configuration")
	}
	probeHost, err := statusProbeHost(configuredAddress)
	if err != nil {
		return statusHealthDetails{}, err
	}
	path := strings.TrimRight(basePath, "/") + "/server/healthz"
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	addresses := make([]string, 0, 2)
	if listeners.HTTP != "" && listeners.HTTP != "0" {
		addresses = append(addresses, "http://"+net.JoinHostPort(probeHost, listeners.HTTP)+path)
	}
	if listeners.HTTPS != "" && listeners.HTTPS != "0" {
		addresses = append(addresses, "https://"+net.JoinHostPort(probeHost, listeners.HTTPS)+path)
	}
	if len(addresses) == 0 {
		return statusHealthDetails{}, fmt.Errorf("server has no probeable listener")
	}
	// The probe is pinned to loopback, where installations may use a self-signed certificate.
	transport := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}
	defer transport.CloseIdleConnections()
	var lastErr error
	for _, address := range addresses {
		request, requestErr := http.NewRequest(http.MethodGet, address, nil)
		if requestErr != nil {
			lastErr = requestErr
			continue
		}
		request.Header.Set("Accept", "application/json")
		response, requestErr := client.Do(request)
		if requestErr != nil {
			lastErr = requestErr
			continue
		}
		var result struct {
			Status   string              `json:"status"`
			Features statusHealthDetails `json:"features"`
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		closeErr := response.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("read health response: %w", readErr)
			continue
		}
		if closeErr != nil {
			lastErr = fmt.Errorf("close health response: %w", closeErr)
			continue
		}
		if response.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("health endpoint returned HTTP %d", response.StatusCode)
			continue
		}
		if json.Unmarshal(body, &result) != nil || (result.Status != "healthy" && result.Status != "restart_required") {
			lastErr = fmt.Errorf("health endpoint reported an unhealthy status")
			continue
		}
		result.Features.Status = result.Status
		return result.Features, nil
	}
	if lastErr == nil {
		lastErr = errors.New("server health endpoint is not responding")
	}
	return statusHealthDetails{}, fmt.Errorf("server is not responding: %w", lastErr)
}

func printOverlayStatus(details statusHealthDetails) {
	torState := details.Tor.State
	if torState == "" {
		torState = "disabled"
	}
	if details.Tor.Running {
		_, _ = consolePrintf("%s: %s\n", serverT("status.overlay_tor"), serverT("status.connected"))
		if address := localOverlayAddress("tor", details.Tor.Host); address != "" {
			_, _ = consolePrintf("  %s: %s\n", serverT("status.address"), address)
		}
	} else {
		state := torState
		if state == "no_provider" {
			state = "disabled"
		}
		_, _ = consolePrintf("%s: %s\n", serverT("status.overlay_tor"), overlayStatusState(state))
	}

	i2pState := details.I2P.State
	if i2pState == "" {
		i2pState = "disabled"
	}
	if details.I2P.Running {
		if i2pState == "disabled" {
			i2pState = "running"
		}
		i2pStatus := overlayStatusState(i2pState)
		if details.I2P.Provider != "" {
			i2pStatus += " (" + details.I2P.Provider + ")"
		}
		_, _ = consolePrintf("%s: %s\n", serverT("status.overlay_i2p"), i2pStatus)
		if address := localOverlayAddress("i2p", details.I2P.Host); address != "" {
			_, _ = consolePrintf("  %s: %s\n", serverT("status.address"), address)
		}
	} else {
		_, _ = consolePrintf("%s: %s\n", serverT("status.overlay_i2p"), overlayStatusState(i2pState))
	}
}

func overlayStatusState(state string) string {
	key := map[string]string{
		"building":    "building",
		"disabled":    "disabled",
		"error":       "failed",
		"healthy":     "connected",
		"running":     "connected",
		"starting":    "starting",
		"stopped":     "stopped",
		"unavailable": "failed",
	}[state]
	if key == "" {
		return state
	}
	return serverT("status.overlay_state." + key)
}

func localOverlayAddress(network, healthAddress string) string {
	if strings.TrimSpace(healthAddress) != "" {
		return healthAddress
	}
	path := filepath.Join(paths.GetDataDir(), network, "site", "hostname")
	contents, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(contents))
}

func statusProbeHost(configuredAddress string) (string, error) {
	address := strings.Trim(strings.TrimSpace(configuredAddress), "[]")
	if address == "" {
		return "127.0.0.1", nil
	}
	if strings.EqualFold(address, "localhost") {
		return "127.0.0.1", nil
	}
	ip := net.ParseIP(address)
	if ip == nil {
		return "", errors.New("server listener address is invalid")
	}
	if ip.IsUnspecified() {
		if ip.To4() == nil {
			return "::1", nil
		}
		return "127.0.0.1", nil
	}
	return ip.String(), nil
}

func reopenConfiguredLogs() error {
	outputs := activeLogOutputs.Load()
	if outputs == nil {
		return errors.New("configured log files are not open")
	}
	return outputs.Reopen()
}

func dumpServerStatus() {
	status, err := json.Marshal(server.HealthSnapshot())
	if err != nil {
		log.Printf("ERROR signal=SIGUSR2 action=status_dump result=error")
		return
	}
	log.Printf("INFO signal=SIGUSR2 action=status_dump health=%s", status)
}

// handleUpdateCommand handles update-related commands
func handleUpdateCommand(cmd string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		cmd = "yes"
	}
	currentCfg, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
	}
	if strings.HasPrefix(cmd, "branch ") {
		requestedBranch := strings.TrimPrefix(cmd, "branch ")
		branch, normalizeErr := normalizeUpdateCommandBranch(requestedBranch)
		if normalizeErr != nil {
			exitWithErrorf("%s", serverTF("update.branch_invalid", map[string]string{"branch": strings.TrimSpace(requestedBranch)}))
		}
		currentCfg.Server.Update.Branch = branch
		if err := config.SaveUpdateBranch(branch); err != nil {
			exitWithErrorf("%s", serverTF("update.branch_save_failed", map[string]string{"error": err.Error()}))
		}
		_, _ = consolePrintf("%s\n", serverTF("update.branch_set", map[string]string{"branch": currentCfg.Server.Update.Branch}))
		return
	}
	client := updateClientFactory("apimgr", "jokes", nil)
	check := func() *updateclient.Release {
		release, checkErr := client.CheckForUpdate(context.Background(), updateclient.CheckOptions{
			Current: effectiveVersion(), Branch: currentCfg.Server.Update.Branch,
			BuildEpoch: buildEpoch(), Defer: currentCfg.Server.Update.DeferDuration(),
		})
		if checkErr != nil {
			exitWithErrorf("%s", serverTF("update.check_failed", map[string]string{"error": checkErr.Error()}))
		}
		return release
	}
	switch strings.ToLower(cmd) {
	case "check":
		_, _ = consolePrintf("%s\n", serverTF("update.checking", map[string]string{"branch": currentCfg.Server.Update.Branch, "version": effectiveVersion()}))
		release := check()
		if err := persistManualUpdateCheck(currentCfg, release); err != nil {
			exitWithErrorf("%s", serverTF("update.check_save_failed", map[string]string{"error": err.Error()}))
		}
		if release == nil {
			_, _ = consolePrintln(serverT("update.no_update"))
			return
		}
		_, _ = consolePrintf("%s\n", serverTF("update.available", map[string]string{"tag": release.TagName, "published": formatServerTimestamp(release.PublishedAt)}))
	case "yes":
		manualExecutable, manualExecutableErr := os.Executable()
		if manualExecutableErr != nil {
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": manualExecutableErr.Error()}))
		}
		manualExecutable, manualExecutableErr = filepath.EvalSymlinks(manualExecutable)
		if manualExecutableErr != nil {
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": manualExecutableErr.Error()}))
		}
		manualInstallAllowed := updateclient.CanInstallManually(manualExecutable)
		if !startedElevated && !manualInstallAllowed {
			exitWithErrorf("%s", serverT("update.install_permission"))
		}
		release := check()
		if release == nil {
			_, _ = consolePrintln(serverT("update.no_update"))
			return
		}
		staged, stageErr := client.DownloadAndStage(context.Background(), release, paths.GetDataDir())
		if stageErr != nil {
			exitWithErrorf("%s", serverTF("update.stage_failed", map[string]string{"error": stageErr.Error()}))
		}
		executable := manualExecutable
		if !updateclient.VersionMatchesBranch(staged.Version, currentCfg.Server.Update.Branch) {
			exitWithErrorf("%s", serverT("update.version_channel_mismatch"))
		}
		serviceStatus, serviceStatusErr := svcmgr.GetStatus()
		if serviceStatusErr != nil {
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": serviceStatusErr.Error()}))
		}
		serviceStoppedForUpdate := false
		if runtime.GOOS == "windows" && serviceStatus.Installed && serviceStatus.Running {
			if err := svcmgr.Stop(); err != nil {
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
			}
			serviceStoppedForUpdate = true
		}
		if _, err := updateclient.ApplyStaged(context.Background(), client, paths.GetDataDir(), executable, effectiveVersion(), buildEpoch(), startedElevated || manualInstallAllowed); err != nil {
			if runtime.GOOS == "windows" && serviceStatus.Installed && serviceStatus.Running {
				_ = svcmgr.Start()
			}
			if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), effectiveVersion(), staged.Version, "verification or replacement failed"); noticeErr != nil {
				log.Printf("WARN update failure notice could not be saved: %v", noticeErr)
			}
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
		}
		if serviceStatus.Installed {
			serviceUID := os.Geteuid()
			if paths.IsSystemMode() && runtime.GOOS != "windows" {
				serviceUser, lookupErr := user.Lookup(paths.GetInternalName())
				if lookupErr != nil {
					exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": lookupErr.Error()}))
				}
				serviceUID, lookupErr = strconv.Atoi(serviceUser.Uid)
				if lookupErr != nil {
					exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": lookupErr.Error()}))
				}
			}
			if err := updateclient.WriteAttemptMarker(paths.GetDataDir(), executable, staged.Version, serviceUID); err != nil {
				if serviceStoppedForUpdate {
					_ = svcmgr.Start()
				}
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
			}
			var restartErr error
			if serviceStatus.Running && !serviceStoppedForUpdate {
				restartErr = svcmgr.Restart()
			} else {
				restartErr = svcmgr.Start()
			}
			if restartErr != nil {
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": restartErr.Error()}))
			}
			if updateclient.WaitReady(paths.GetDataDir(), staged.Version, 90*time.Second) {
				auditFilename := currentCfg.Server.Logs.Audit.Filename
				if auditFilename == "" {
					auditFilename = "audit.log"
				}
				if _, finalizeErr := updateclient.RecoverPendingAudited(executable, paths.GetDataDir(), staged.Version, "", filepath.Join(paths.GetLogDir(), auditFilename)); finalizeErr != nil {
					exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": finalizeErr.Error()}))
				}
				if noticeErr := saveUpdateInstalledNotice(paths.GetDataDir(), effectiveVersion(), staged.Version); noticeErr != nil {
					log.Printf("WARN update installed notice could not be saved")
				}
				return
			}
			if current, statusErr := svcmgr.GetStatus(); statusErr == nil && current.Running {
				_ = svcmgr.Stop()
			}
			previousVersion, _, _, previousErr := updateclient.PendingVersions(executable)
			if previousErr != nil {
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": previousErr.Error()}))
			}
			auditFilename := currentCfg.Server.Logs.Audit.Filename
			if auditFilename == "" {
				auditFilename = "audit.log"
			}
			_, rollbackErr := updateclient.RecoverPendingAudited(executable, paths.GetDataDir(), staged.Version, "", filepath.Join(paths.GetLogDir(), auditFilename))
			if !errors.Is(rollbackErr, updateclient.ErrUpdateRolledBack) {
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": rollbackErr.Error()}))
			}
			if runtime.GOOS == "windows" {
				if noticeErr := updateclient.WriteRollbackNotice(paths.GetDataDir(), staged.Version, updateclient.RollbackNotice{
					PreviousVersion: previousVersion, AttemptedVersion: staged.Version,
					FailureStage: "readiness", Reason: "ready_marker_missing",
				}, os.Geteuid()); noticeErr != nil {
					exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": noticeErr.Error()}))
				}
			} else if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), effectiveVersion(), staged.Version, "readiness check failed; previous version restored"); noticeErr != nil {
				log.Printf("WARN update failure notice could not be saved")
			}
			if restartErr := svcmgr.Start(); restartErr != nil {
				exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": restartErr.Error()}))
			}
			exitWithErrorf("%s", serverTF("update.readiness_failed", map[string]string{"version": staged.Version}))
		}
		if err := os.Setenv("JOKES_UPDATE_ATTEMPT", staged.Version); err != nil {
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
		}
		if err := updateclient.RestartSelf(); err != nil {
			exitWithErrorf("%s", serverTF("update.operation_failed", map[string]string{"error": err.Error()}))
		}
	default:
		exitWithErrorf("%s", serverTF("update.unknown_command", map[string]string{"command": cmd}))
	}
}

func normalizeUpdateCommandBranch(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", errors.New("update branch is empty")
	}
	return updateclient.NormalizeBranch(value)
}

func formatServerTimestamp(value time.Time) string {
	return i18n.FormatTimeInZone(value, activeServerLanguage, i18n.ConfiguredServerTimezone())
}

// runSetupWizard runs the interactive setup wizard
func runSetupWizard() {
	_, _ = consolePrintln("🎭 " + serverT("setup.title"))
	_, _ = consolePrintln(strings.Repeat("=", len([]rune(serverT("setup.title")))+2))
	_, _ = consolePrintln()

	configPath := config.GetConfigPath()
	currentCfg, err := config.LoadConfig()
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverTF("setup.config_warning", map[string]string{"error": err.Error()}))
		_, _ = consolePrintln(serverT("setup.using_defaults"))
	}

	_, _ = consolePrintln(serverTF("setup.config_file", map[string]string{"path": configPath}))
	if currentCfg != nil {
		_, _ = consolePrintln(serverTF("setup.current_mode", map[string]string{"mode": currentCfg.Server.Mode}))
		_, _ = consolePrintln(serverTF("setup.current_port", map[string]string{"port": currentCfg.Server.Port}))
	}
	_, _ = consolePrintln()
	_, _ = consolePrintln("✅ " + serverT("setup.complete"))
}

func exitWithConfigError(context string, err error) {
	var privatePathErr *config.PrivateConfigError
	if errors.As(err, &privatePathErr) {
		exitWithErrorCodef(78, "%s: %v", context, err)
	}
	exitWithErrorf("%s: %v", context, err)
}

func exitWithErrorf(format string, args ...any) {
	writeCLIExitError(os.Stderr, binaryName(), fmt.Sprintf(format, args...), false)
	os.Exit(1)
}

func exitWithErrorCodef(code int, format string, args ...any) {
	writeCLIExitError(os.Stderr, binaryName(), fmt.Sprintf(format, args...), false)
	os.Exit(code)
}

func exitAfterConsoleOutput(code int) {
	if err := takeConsoleOutputError(); err != nil {
		exitWithErrorCodef(74, "%s", serverTF("help.stdout_write_error", map[string]string{"error": err.Error()}))
	}
	os.Exit(code)
}

func exitWithUsagef(format string, args ...any) {
	writeCLIExitError(os.Stderr, binaryName(), fmt.Sprintf(format, args...), true)
	os.Exit(2)
}

func writeCLIExitError(destination io.Writer, executable, message string, includeUsage bool) {
	_, _ = consoleFprintf(destination, "%s: %s\n", executable, message)
	if includeUsage {
		_, _ = consoleFprintf(destination, "%s\n", serverTF("usage_hint", map[string]string{"binary": executable}))
	}
}

func ensureRuntimeDirectories() error {
	directories := runtimeDirectories()
	if paths.IsSystemMode() {
		if err := svcmgr.PrepareSystemRuntime(directories); err != nil {
			return err
		}
	} else if err := svcmgr.PrepareUserRuntime(directories); err != nil {
		return err
	}
	if err := svcmgr.VerifyRuntimeWritable(directories); err != nil {
		return err
	}
	var backupPrepareErr error
	if paths.IsSystemMode() {
		backupPrepareErr = svcmgr.PrepareSystemRuntime([]string{paths.GetBackupDir()})
	} else {
		backupPrepareErr = svcmgr.PrepareUserRuntime([]string{paths.GetBackupDir()})
	}
	backupErr := svcmgr.VerifyBackupWritable(paths.GetBackupDir())
	if backupErr != nil {
		log.Printf("ERROR %v", backupErr)
	} else if backupPrepareErr != nil {
		log.Printf("WARN backup directory preparation was incomplete: path=%q error=%q", paths.GetBackupDir(), backupPrepareErr.Error())
	}
	return nil
}

func runRootStartupSetup(applyStaged func() error, prepareDirectories func() error) error {
	if err := applyStaged(); err != nil {
		return err
	}
	return prepareDirectories()
}

func prepareCLICommandPrivileges(command string, args []string, skipPrivilegeDrop bool) error {
	if !startedElevated || skipPrivilegeDrop || rootRequiredUpdateInstall(command, args) {
		return nil
	}
	if err := prepareEarlyPrivateDirectories(); err != nil {
		return fmt.Errorf("secure private directories: %w", err)
	}
	if err := config.PrepareStartupConfigRead(); err != nil {
		return fmt.Errorf("secure configuration paths: %w", err)
	}
	settings := config.ReadStartupSettings()
	if err := applyStartupPathOverrides(settings); err != nil {
		return fmt.Errorf("apply configuration directory settings: %w", err)
	}
	if settings.AuditGroup != "" {
		if _, err := user.LookupGroup(settings.AuditGroup); err != nil {
			log.Printf("WARN unknown audit reader group %q; audit group access is disabled", settings.AuditGroup)
			settings.AuditGroup = ""
		}
	}
	if err := svcmgr.PrepareRuntime(runtimeDirectories(), paths.GetBackupDir(), paths.GetDataDir()); err != nil {
		return fmt.Errorf("prepare service account and directories: %w", err)
	}
	if err := prepareAuditPermissions(paths.GetLogDir(), filepath.Join(paths.GetLogDir(), settings.AuditFile), settings.AuditGroup, true, paths.GetInternalName()); err != nil {
		return fmt.Errorf("prepare audit permissions: %w", err)
	}
	if err := svcmgr.DropPrivileges(paths.GetDataDir()); err != nil {
		return fmt.Errorf("drop privileges: %w", err)
	}
	if os.Geteuid() == 0 {
		return errors.New("drop privileges left effective UID as root")
	}
	if err := svcmgr.VerifyRuntimeWritable(runtimeDirectories()); err != nil {
		return fmt.Errorf("runtime directory is not writable: %w", err)
	}
	return nil
}

func rootRequiredUpdateInstall(command string, args []string) bool {
	if command != "update" {
		return false
	}
	if len(args) == 0 {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(args[0]), "yes")
}

func applyStagedStartupUpdate(branch, auditPath string) error {
	executable, executableErr := os.Executable()
	if executableErr != nil {
		return fmt.Errorf("inspect current executable for update: %w", executableErr)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve current executable for update: %w", err)
	}
	previousVersion, attemptedVersion, hasPending, pendingRecordErr := updateclient.PendingVersions(resolved)
	if pendingRecordErr != nil {
		return fmt.Errorf("inspect pending update recovery record: %w", pendingRecordErr)
	}
	attempt := updateclient.UpdateAttempt()
	if attempt == "" {
		markerAttempt, consumed, markerErr := updateclient.ConsumeAttemptMarker(paths.GetDataDir(), resolved)
		if markerErr != nil {
			return fmt.Errorf("consume update attempt marker: %w", markerErr)
		}
		if consumed {
			attempt = markerAttempt
			if err := os.Setenv("JOKES_UPDATE_ATTEMPT", attempt); err != nil {
				return fmt.Errorf("set consumed update attempt marker: %w", err)
			}
		}
	}
	handled, recoveryErr := updateclient.RecoverPendingAudited(resolved, paths.GetDataDir(), effectiveVersion(), attempt, auditPath)
	if errors.Is(recoveryErr, updateclient.ErrUpdateRolledBack) {
		if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), previousVersion, attemptedVersion, "readiness check failed; previous version restored"); noticeErr != nil {
			return fmt.Errorf("save update rollback notice: %w", noticeErr)
		}
		log.Printf("WARN update.rolled_back previous_version=%s attempted_version=%s failure_stage=readiness", previousVersion, attemptedVersion)
		if err := updateclient.RestartSelf(); err != nil {
			return fmt.Errorf("restart restored binary: %w", err)
		}
		return nil
	}
	if recoveryErr != nil {
		return recoveryErr
	}
	if handled && hasPending && updateclient.UpdateAttempt() == "" {
		if effectiveVersion() == attemptedVersion {
			if noticeErr := saveUpdateInstalledNotice(paths.GetDataDir(), previousVersion, attemptedVersion); noticeErr != nil {
				return fmt.Errorf("save update installed notice: %w", noticeErr)
			}
			log.Printf("INFO update.installed previous_version=%s new_version=%s", previousVersion, attemptedVersion)
		}
	}
	if hasPending && attempt == attemptedVersion && effectiveVersion() == attemptedVersion {
		return nil
	}
	pending, _, pendingErr := updateclient.LoadStaged(paths.GetDataDir())
	if pendingErr != nil && !errors.Is(pendingErr, os.ErrNotExist) {
		return fmt.Errorf("inspect staged update metadata: %w", pendingErr)
	}
	if pending != nil && !updateclient.VersionMatchesBranch(pending.Version, branch) {
		updateclient.DiscardStaged(paths.GetDataDir())
		if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), effectiveVersion(), pending.Version, "staged version does not match the configured channel"); noticeErr != nil {
			log.Printf("WARN update failure notice could not be saved")
		}
		log.Printf("WARN update.failed version=%s failure_stage=version_selector reason=channel_mismatch", pending.Version)
		return nil
	}
	staged, updateErr := updateclient.ApplyStaged(context.Background(), updateClientFactory("apimgr", "jokes", nil), paths.GetDataDir(), resolved, effectiveVersion(), buildEpoch(), true)
	if updateErr == nil {
		log.Printf("INFO update replacement pending readiness version=%s; restarting", staged.Version)
		if err := os.Setenv("JOKES_UPDATE_ATTEMPT", staged.Version); err != nil {
			return fmt.Errorf("set update attempt marker: %w", err)
		}
		if err := updateclient.RestartSelf(); err != nil {
			return fmt.Errorf("restart updated binary: %w", err)
		}
		return nil
	}
	if os.IsNotExist(updateErr) {
		return nil
	}
	version := "unknown"
	if pending != nil {
		version = pending.Version
	}
	if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), effectiveVersion(), version, "verification or replacement failed"); noticeErr != nil {
		log.Printf("WARN update failure notice could not be saved: %v", noticeErr)
	}
	log.Printf("WARN staged update was not applied: %v", updateErr)
	return nil
}

func recoverPendingUserUpdate(auditPath string) error {
	windowsService := runtime.GOOS == "windows" && svcmgr.IsWindowsServiceProcess()
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("inspect current executable for update recovery: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve current executable for update recovery: %w", err)
	}
	if updateclient.UpdateAttempt() == "" {
		markerAttempt, consumed, markerErr := updateclient.ConsumeAttemptMarker(paths.GetDataDir(), resolved)
		if markerErr != nil {
			return markerErr
		}
		if consumed {
			if err := os.Setenv("JOKES_UPDATE_ATTEMPT", markerAttempt); err != nil {
				return err
			}
		}
	}
	if windowsService {
		return nil
	}
	previous, attempted, exists, err := updateclient.PendingVersions(resolved)
	if err != nil {
		return err
	}
	handled, err := updateclient.RecoverPendingAudited(resolved, paths.GetDataDir(), effectiveVersion(), updateclient.UpdateAttempt(), auditPath)
	if errors.Is(err, updateclient.ErrUpdateRolledBack) {
		if noticeErr := saveUpdateFailedNotice(paths.GetDataDir(), previous, attempted, "readiness check failed; previous version restored"); noticeErr != nil {
			return noticeErr
		}
		return updateclient.RestartSelf()
	}
	if err != nil {
		return err
	}
	if handled && exists && updateclient.UpdateAttempt() == "" && effectiveVersion() == attempted {
		return saveUpdateInstalledNotice(paths.GetDataDir(), previous, attempted)
	}
	return nil
}

func runtimeDirectories() []string {
	directories := []string{
		paths.GetConfigDir(), paths.GetDataDir(), paths.GetCacheDir(), paths.GetLogDir(),
		paths.GetDatabaseDir(), paths.GetSSLDir(), filepath.Join(paths.GetSSLDir(), "letsencrypt"), filepath.Join(paths.GetSSLDir(), "local"), paths.GetSecurityDir(),
		filepath.Join(paths.GetDataDir(), "assets"), filepath.Join(paths.GetConfigDir(), "tor"), filepath.Join(paths.GetConfigDir(), "i2p"),
		filepath.Join(paths.GetDataDir(), "tor"), filepath.Join(paths.GetDataDir(), "tor", "site"), filepath.Join(paths.GetDataDir(), "i2p"), filepath.Join(paths.GetDataDir(), "i2p", "site"),
	}
	if pidFile := paths.GetPIDFilePath(); pidFile != "" {
		directories = append(directories, filepath.Dir(pidFile))
	}
	return directories
}

func prepareEarlyPrivateDirectories() error {
	configDirectory := paths.GetConfigDir()
	dataDirectory := paths.GetDataDir()
	if paths.IsContainer() {
		if err := ensureContainerPathRoots([]string{"/config", "/data"}, []string{configDirectory, dataDirectory}); err != nil {
			return err
		}
	}
	for _, directory := range []string{
		filepath.Join(configDirectory, "server.d"),
		paths.GetSSLDir(),
		filepath.Join(configDirectory, "tor"),
		filepath.Join(configDirectory, "i2p"),
		filepath.Join(dataDirectory, "assets"),
		paths.GetSecurityDir(),
		filepath.Join(dataDirectory, "tor"),
		filepath.Join(dataDirectory, "tor", "site"),
		filepath.Join(dataDirectory, "i2p"),
		filepath.Join(dataDirectory, "i2p", "site"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return fmt.Errorf("create private directory %s: %w", directory, err)
		}
		if err := paths.SecurePrivateTree(directory, 0o700); err != nil {
			return fmt.Errorf("secure private tree %s mode 0700/0600: %w", directory, err)
		}
	}
	return nil
}

func ensureContainerPathRoots(roots, directories []string) error {
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		needed := false
		for _, directory := range directories {
			relative, err := filepath.Rel(cleanRoot, filepath.Clean(directory))
			if err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				needed = true
				break
			}
		}
		if !needed {
			continue
		}
		if err := os.MkdirAll(cleanRoot, 0o755); err != nil {
			return fmt.Errorf("create container path root %s: %w", cleanRoot, err)
		}
		if err := os.Chmod(cleanRoot, 0o755); err != nil {
			return fmt.Errorf("set container path root %s to mode 0755: %w", cleanRoot, err)
		}
	}
	return nil
}

func bindPrivilegedListeners(servers []*http.Server) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		if server == nil {
			continue
		}
		_, portText, err := net.SplitHostPort(server.Addr)
		if err != nil {
			return nil, fmt.Errorf("parse listener address %q: %w", server.Addr, err)
		}
		portNumber, err := strconv.Atoi(portText)
		if err != nil {
			return nil, fmt.Errorf("parse listener port %q: %w", portText, err)
		}
		if portNumber >= 1024 {
			listeners = append(listeners, nil)
			continue
		}
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			for _, opened := range listeners {
				if opened != nil {
					_ = opened.Close()
				}
			}
			return nil, fmt.Errorf("listen on privileged address %s: %w", server.Addr, err)
		}
		listeners = append(listeners, listener)
	}
	return listeners, nil
}

func prepareAuditPermissions(logDir, auditPath, groupName string, systemMode bool, serviceName string) error {
	uid, gid := os.Getuid(), os.Getgid()
	if systemMode {
		service, err := user.Lookup(serviceName)
		if err != nil {
			return fmt.Errorf("lookup service account: %w", err)
		}
		uid, err = strconv.Atoi(service.Uid)
		if err != nil {
			return fmt.Errorf("parse service UID: %w", err)
		}
		gid, err = strconv.Atoi(service.Gid)
		if err != nil {
			return fmt.Errorf("parse service GID: %w", err)
		}
		if groupName != "" {
			group, lookupErr := user.LookupGroup(groupName)
			if lookupErr != nil {
				return fmt.Errorf("lookup audit reader group: %w", lookupErr)
			}
			gid, err = strconv.Atoi(group.Gid)
			if err != nil {
				return fmt.Errorf("parse audit reader GID: %w", err)
			}
		}
	}
	return prepareAuditPermissionsForIDs(logDir, auditPath, uid, gid, groupName, systemMode)
}

func prepareAuditPermissionsForIDs(logDir, auditPath string, uid, gid int, groupName string, systemMode bool) error {
	mode := os.FileMode(0o600)
	dirMode := os.FileMode(0o700)
	if systemMode {
		mode, dirMode = 0o600, 0o755
		if groupName != "" {
			mode, dirMode = 0o640, os.FileMode(0o750)|os.ModeSetgid
		}
	}
	if err := os.MkdirAll(logDir, dirMode); err != nil {
		return err
	}
	file, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if !systemMode {
		return os.Chmod(logDir, dirMode)
	}
	if err := os.Chown(logDir, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(logDir, dirMode); err != nil {
		return err
	}
	if err := os.Chown(auditPath, uid, gid); err != nil {
		return err
	}
	return os.Chmod(auditPath, mode)
}

func normalizeStartupListenAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	if strings.HasPrefix(address, "[") && strings.HasSuffix(address, "]") {
		address = strings.TrimSuffix(strings.TrimPrefix(address, "["), "]")
	}
	ip := net.ParseIP(address)
	if ip == nil {
		return "", fmt.Errorf("listen address must be an IP literal")
	}
	return ip.String(), nil
}

func supportsIPv6Listener() bool {
	listener, err := net.Listen("tcp", net.JoinHostPort("::", "0"))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

func bindStartupPrivilegedPorts(address, portList string, hasPrivileges bool) (map[string]net.Listener, error) {
	ports, err := config.ParsePorts(portList)
	if err != nil {
		return nil, err
	}
	bound := make(map[string]net.Listener)
	seen := make(map[string]struct{}, 2)
	for _, portText := range []string{ports.HTTP, ports.HTTPS} {
		if portText == "" {
			continue
		}
		if _, exists := seen[portText]; exists {
			closeListenerMap(bound)
			return nil, fmt.Errorf("listener port %s is configured more than once", portText)
		}
		seen[portText] = struct{}{}
		port, parseErr := strconv.Atoi(portText)
		if parseErr != nil {
			closeListenerMap(bound)
			return nil, fmt.Errorf("parse listener port %q: %w", portText, parseErr)
		}
		if port >= 1024 {
			continue
		}
		if !hasPrivileges {
			closeListenerMap(bound)
			return nil, fmt.Errorf("port %s is privileged and requires system startup", portText)
		}
		address := net.JoinHostPort(address, portText)
		listener, listenErr := net.Listen("tcp", address)
		if listenErr != nil {
			closeListenerMap(bound)
			return nil, fmt.Errorf("listen on privileged address %s: %w", address, listenErr)
		}
		bound[portText] = listener
	}
	return bound, nil
}

func closeListenerMap(listeners map[string]net.Listener) {
	for _, listener := range listeners {
		if listener != nil {
			_ = listener.Close()
		}
	}
}

func listenersForServers(servers []*http.Server, prebound map[string]net.Listener) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		if server == nil {
			continue
		}
		_, portText, err := net.SplitHostPort(server.Addr)
		if err != nil {
			return nil, fmt.Errorf("parse listener address %q: %w", server.Addr, err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			return nil, fmt.Errorf("parse listener port %q: %w", portText, err)
		}
		if port >= 1024 {
			listeners = append(listeners, nil)
			continue
		}
		listener := prebound[portText]
		if listener == nil {
			return nil, fmt.Errorf("pre-bound listener for port %s is missing", portText)
		}
		listeners = append(listeners, listener)
		delete(prebound, portText)
	}
	if len(prebound) != 0 {
		return nil, fmt.Errorf("pre-bound listener ports do not match configured HTTP servers")
	}
	return listeners, nil
}

func mergeListenerOverrides(privileged []net.Listener, custom net.Listener) []net.Listener {
	if custom == nil {
		return privileged
	}
	merged := append([]net.Listener(nil), privileged...)
	if len(merged) == 0 {
		return []net.Listener{custom}
	}
	if merged[0] != nil {
		_ = merged[0].Close()
	}
	merged[0] = custom
	return merged
}
