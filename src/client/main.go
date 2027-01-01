package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/boolparse"
	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/terminal"
	"github.com/apimgr/jokes/src/common/units"
	commonversion "github.com/apimgr/jokes/src/common/version"
	"golang.org/x/term"
)

const VERSION = "dev"

var (
	ProjectName  = "jokes"
	Version      string
	CommitID     string
	BuildDate    string
	BuildEpoch   string
	OfficialSite string
)

type apiEnvelope struct {
	OK      bool            `json:"ok"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
}

type codedClientError struct {
	code int
	err  error
}

func (e codedClientError) Error() string { return e.err.Error() }

func (e codedClientError) Unwrap() error { return e.err }

func clientError(code int, err error) error {
	if err == nil {
		return nil
	}
	return codedClientError{code: code, err: err}
}

func clientExitCode(err error) int {
	var coded codedClientError
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

func clientStatusExitCode(status int, apiError string) int {
	switch strings.ToUpper(strings.TrimSpace(apiError)) {
	case "NOT_FOUND":
		return 66
	case "UNAUTHORIZED", "FORBIDDEN", "TOKEN_REVOKED":
		return 77
	case "VALIDATION_FAILED", "BAD_REQUEST":
		return 65
	case "RATE_LIMITED", "RATE_LIMIT_CAPACITY":
		return 75
	case "MAINTENANCE", "SERVICE_UNAVAILABLE", "SERVER_ERROR", "INTERNAL_SERVER_ERROR":
		return 69
	case "METHOD_NOT_ALLOWED", "CONFLICT", "CSRF_FAILED":
		return 65
	}
	switch status {
	case http.StatusNotFound:
		return 66
	case http.StatusUnauthorized, http.StatusForbidden:
		return 77
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusMethodNotAllowed, http.StatusConflict:
		return 65
	case http.StatusTooManyRequests:
		return 75
	case http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
		return 69
	default:
		return 1
	}
}

type clientDisplaySelection struct {
	mode     display.DisplayMode
	errorKey string
}

func resolveClientDisplayMode(requested string, env display.DisplayEnv, interactive bool, guiSupported bool) clientDisplaySelection {
	switch requested {
	case "gui":
		if !env.HasDisplay || !guiSupported {
			return clientDisplaySelection{errorKey: "error.gui_unavailable"}
		}
		return clientDisplaySelection{mode: display.DisplayModeGUI}
	case "tui":
		if !interactive || env.IsDumbTerminal() {
			return clientDisplaySelection{errorKey: "error.tui_terminal"}
		}
		return clientDisplaySelection{mode: display.DisplayModeTUI}
	case "auto":
	default:
		return clientDisplaySelection{errorKey: "error.display_mode"}
	}

	mode := env.Mode
	if mode == display.DisplayModeGUI && !guiSupported {
		if interactive && !env.IsDumbTerminal() {
			mode = display.DisplayModeTUI
		} else {
			mode = display.DisplayModeHeadless
		}
	}
	if mode == display.DisplayModeTUI && !interactive {
		mode = display.DisplayModeHeadless
	}
	return clientDisplaySelection{mode: mode}
}

type truthyFlag bool

func (value *truthyFlag) Set(raw string) error {
	parsed, err := parseCLITruth(raw)
	if err != nil {
		return err
	}
	*value = truthyFlag(parsed)
	return nil
}

func (value *truthyFlag) String() string { return strconv.FormatBool(bool(*value)) }

func (*truthyFlag) IsBoolFlag() bool { return true }

func parseCLITruth(raw string) (bool, error) {
	return boolparse.Parse(raw, false)
}

type joke struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Joke       string   `json:"joke"`
	Setup      string   `json:"setup"`
	Delivery   string   `json:"delivery"`
	Categories []string `json:"categories"`
}

type clientFlagSpec struct {
	name       string
	short      string
	usageKey   string
	kind       string
	defaultVal string
	commands   []string
	values     []string
	dynamic    string
}

var clientFlags = []clientFlagSpec{
	{name: "help", short: "h", usageKey: "flag.help", kind: "bool"},
	{name: "version", short: "v", usageKey: "flag.version", kind: "bool"},
	{name: "server", usageKey: "flag.server", kind: "string", dynamic: "path"},
	{name: "config", usageKey: "flag.config", kind: "string", dynamic: "profiles"},
	{name: "token", usageKey: "flag.token", kind: "string"},
	{name: "token-file", usageKey: "flag.token_file", kind: "string", dynamic: "path"},
	{name: "format", usageKey: "flag.output", kind: "string", values: []string{"table", "json", "plain"}},
	{name: "lang", usageKey: "flag.lang", kind: "string", dynamic: "languages"},
	{name: "color", usageKey: "flag.color", kind: "string", defaultVal: "auto", values: []string{"auto", "on", "off", "true", "false", "yes", "no"}},
	{name: "debug", usageKey: "flag.debug", kind: "truthy", values: []string{"true", "false", "yes", "no"}},
	{name: "shell", usageKey: "flag.shell", kind: "string", values: []string{"completions", "init", "help"}, dynamic: "shells"},
	{name: "update", usageKey: "flag.update", kind: "string", values: []string{"check", "yes"}},
	{name: "category", usageKey: "flag.category", kind: "string", commands: []string{"random", "search", "get", "list", "count"}},
	{name: "limit-to", usageKey: "flag.limit_to", kind: "string", commands: []string{"random", "search", "list"}},
	{name: "exclude", usageKey: "flag.exclude", kind: "string", commands: []string{"random", "search", "list"}},
	{name: "first-name", usageKey: "flag.first_name", kind: "string", commands: []string{"random", "search", "get", "list"}},
	{name: "last-name", usageKey: "flag.last_name", kind: "string", commands: []string{"random", "search", "get", "list"}},
	{name: "search", usageKey: "flag.search", kind: "string", commands: []string{"search"}},
	{name: "id", usageKey: "flag.id", kind: "string", commands: []string{"get"}},
	{name: "count", usageKey: "flag.count", kind: "int", defaultVal: "1", commands: []string{"random"}},
	{name: "limit", usageKey: "flag.limit", kind: "int", defaultVal: "20", commands: []string{"search", "list"}},
	{name: "page", usageKey: "flag.page", kind: "int", defaultVal: "1", commands: []string{"search", "list"}},
}

type clientFlagValues struct {
	server           *string
	config           *string
	token            *string
	tokenFile        *string
	category         *string
	limitTo          *string
	exclude          *string
	firstName        *string
	lastName         *string
	search           *string
	id               *string
	count            *int
	limit            *int
	page             *int
	format           *string
	lang             *string
	shellIntegration *string
	updateAction     *string
	color            *string
	debug            *truthyFlag
	showHelp         *bool
	showVersion      *bool
}

func registerClientFlags(flags *flag.FlagSet) clientFlagValues {
	values := clientFlagValues{debug: new(truthyFlag), showHelp: new(bool), showVersion: new(bool)}
	for _, spec := range clientFlags {
		usage := clientT(spec.usageKey)
		defaultValue := spec.defaultVal
		if spec.name == "server" {
			defaultValue = strings.TrimSpace(OfficialSite)
		}
		switch spec.name {
		case "help":
			flags.BoolVar(values.showHelp, spec.name, false, usage)
			flags.BoolVar(values.showHelp, spec.short, false, usage)
		case "version":
			flags.BoolVar(values.showVersion, spec.name, false, usage)
			flags.BoolVar(values.showVersion, spec.short, false, usage)
		case "server":
			values.server = new(string)
			flags.StringVar(values.server, spec.name, defaultValue, usage)
		case "config":
			values.config = flags.String(spec.name, defaultValue, usage)
		case "token":
			values.token = flags.String(spec.name, defaultValue, usage)
		case "token-file":
			values.tokenFile = flags.String(spec.name, defaultValue, usage)
		case "category":
			values.category = flags.String(spec.name, defaultValue, usage)
		case "limit-to":
			values.limitTo = flags.String(spec.name, defaultValue, usage)
		case "exclude":
			values.exclude = flags.String(spec.name, defaultValue, usage)
		case "first-name":
			values.firstName = flags.String(spec.name, defaultValue, usage)
		case "last-name":
			values.lastName = flags.String(spec.name, defaultValue, usage)
		case "search":
			values.search = flags.String(spec.name, defaultValue, usage)
		case "id":
			values.id = flags.String(spec.name, defaultValue, usage)
		case "count":
			parsed, _ := strconv.Atoi(defaultValue)
			values.count = flags.Int(spec.name, parsed, usage)
		case "limit":
			parsed, _ := strconv.Atoi(defaultValue)
			values.limit = flags.Int(spec.name, parsed, usage)
		case "page":
			parsed, _ := strconv.Atoi(defaultValue)
			values.page = flags.Int(spec.name, parsed, usage)
		case "format":
			values.format = flags.String(spec.name, defaultValue, usage)
		case "lang":
			values.lang = flags.String(spec.name, defaultValue, usage)
		case "shell":
			values.shellIntegration = flags.String(spec.name, defaultValue, usage)
		case "update":
			values.updateAction = flags.String(spec.name, defaultValue, usage)
		case "color":
			values.color = flags.String(spec.name, defaultValue, usage)
		case "debug":
			flags.Var(values.debug, spec.name, usage)
		}
	}
	return values
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(display.NewPlainOutputWriter(os.Stderr), clientTF("error.prefix", map[string]string{"error": err.Error()}))
		os.Exit(clientExitCode(err))
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	rawStdout := stdout
	stdout = display.NewPlainOutputWriter(stdout)
	stderr = display.NewPlainOutputWriter(stderr)
	if len(args) >= 3 && args[0] == "--shell" && args[1] == "__complete" {
		return writeClientCompletionCandidates(stdout, args[3:])
	}
	activeClientLanguage = resolveClientLanguage("", "")
	command, positionalArgs, flagArgs := splitClientArgs(args)
	if err := validateClientFlagForms(flagArgs); err != nil {
		return clientError(2, err)
	}
	activeClientLanguage = resolveClientLanguage(clientLanguageFlagValue(flagArgs), "")
	flags := flag.NewFlagSet("jokes-cli", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flagValues := registerClientFlags(flags)
	server := flagValues.server
	configName := flagValues.config
	tokenFlag := flagValues.token
	tokenFileFlag := flagValues.tokenFile
	category := flagValues.category
	limitTo := flagValues.limitTo
	exclude := flagValues.exclude
	firstName := flagValues.firstName
	lastName := flagValues.lastName
	search := flagValues.search
	id := flagValues.id
	count := flagValues.count
	limit := flagValues.limit
	page := flagValues.page
	format := flagValues.format
	lang := flagValues.lang
	shellIntegration := flagValues.shellIntegration
	updateAction := flagValues.updateAction
	debugFlag := flagValues.debug
	color := flagValues.color
	printUsage := func(output io.Writer) {
		name := filepath.Base(os.Args[0])
		_, _ = fmt.Fprintf(output, "%s\n\nUsage: %s [options]\n\n", clientTF("help.description", map[string]string{"name": name}), name)
		flags.SetOutput(output)
		flags.PrintDefaults()
		flags.SetOutput(stderr)
		_, _ = fmt.Fprintf(output, "\n%s:\n", clientT("help.commands_label"))
		for _, command := range clientCommandNames() {
			_, _ = fmt.Fprintf(output, "  %-10s %s\n", command, clientT("help.commands."+command))
		}
		_, _ = fmt.Fprintln(output, clientT("help.server_hint"))
		_, _ = fmt.Fprintf(output, "%s: %s\n", clientT("help.languages_label"), clientLanguageOptions())
	}
	flags.Usage = func() { printUsage(stderr) }
	if len(args) > 0 && args[0] == "help" {
		printUsage(stdout)
		return nil
	}
	if err := flags.Parse(flagArgs); err != nil {
		return clientError(2, err)
	}
	activeClientLanguage = resolveClientLanguage(*lang, "")
	if *flagValues.showHelp {
		printUsage(stdout)
		return nil
	}
	if *flagValues.showVersion {
		_, _ = fmt.Fprintf(stdout, "%s %s (%s)\nBuilt: %s\nGo: %s\nOS/Arch: %s/%s\n", filepath.Base(os.Args[0]), effectiveVersion(), effectiveCommit(), buildDate(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return nil
	}
	if *updateAction != "" && *updateAction != "check" && *updateAction != "yes" {
		return clientError(2, errors.New(clientT("error.update_action")))
	}
	if *format != "" && *format != "plain" && *format != "table" && *format != "json" {
		return clientError(2, fmt.Errorf("--format %s", clientT("error.format")))
	}
	if *shellIntegration != "" {
		shellAction := *shellIntegration
		if shellAction == "--help" || shellAction == "-h" {
			shellAction = "help"
		}
		shell := ""
		if len(positionalArgs) > 0 {
			shell = positionalArgs[0]
		}
		return printShellIntegration(stdout, stderr, shellAction, shell, filepath.Base(os.Args[0]))
	}
	resetTime := time.Now().UTC()
	resetCompleted, firstRun, recordedVersion, err := runClientReset(resetTime)
	if err != nil {
		return clientError(78, err)
	}
	requiredVersion, err := effectiveClientSpecVersionAt(resetTime)
	if err != nil {
		return clientError(78, err)
	}
	if resetCompleted {
		_, _ = fmt.Fprintf(stderr, "WARN client reset completed recorded_version=%q required_version=%s; client configuration is required\n", recordedVersion, requiredVersion)
	}
	if err := ensureClientDirs(); err != nil {
		return clientError(78, err)
	}
	configPath, err := resolveClientConfigPath(*configName)
	if err != nil {
		return clientError(78, err)
	}
	clientCfg, err := loadClientConfig(configPath)
	if err != nil {
		return clientError(78, err)
	}
	if resetCompleted || firstRun {
		defaultConfigPath := filepath.Join(clientConfigDir(), "cli.yml")
		defaultConfig, err := loadClientConfig(defaultConfigPath)
		if err != nil {
			return clientError(78, err)
		}
		defaultConfig.App.SpecVersion = requiredVersion
		if err := saveClientConfig(defaultConfigPath, defaultConfig); err != nil {
			return clientError(78, err)
		}
	}
	if timeout := strings.TrimSpace(os.Getenv("JOKES_SERVER_TIMEOUT")); timeout != "" {
		clientCfg.Server.Timeout = timeout
	}
	stdoutIsTerminal := false
	if file, ok := rawStdout.(*os.File); ok {
		stdoutIsTerminal = term.IsTerminal(int(file.Fd()))
	}
	if !clientEmojiEnabled(stdoutIsTerminal, os.Getenv("TERM"), clientCfg.Terminal.Emoji, os.Getenv("JOKES_OUTPUT_EMOJI"), os.Getenv("NO_COLOR")) {
		stdout = display.NewOutputFilter(stdout, false, true)
	}
	activeClientLanguage = resolveClientLanguage(*lang, clientCfg.Defaults.Lang)
	logger, err := openClientLogger(clientCfg, stderr)
	if err != nil {
		return clientError(78, err)
	}
	previousLogger := activeClientLogger
	activeClientLogger = logger
	defer func() {
		_ = logger.close()
		activeClientLogger = previousLogger
	}()
	recordClientRestartedUpdate()
	logClient("debug", "cli.started", map[string]any{"version": effectiveVersion(), "config": configPath})
	updateConfig := clientCfg
	visitedServer, visitedToken, visitedTokenFile, visitedColor := false, false, false, false
	flags.Visit(func(item *flag.Flag) {
		switch item.Name {
		case "server":
			visitedServer = true
		case "token":
			visitedToken = true
		case "token-file":
			visitedTokenFile = true
		case "color":
			visitedColor = true
		}
	})
	candidates, candidateErr := serverCandidates(visitedServer, *server, clientCfg, os.Getenv("JOKES_SERVER_PRIMARY"), os.Getenv("DOMAIN"), os.Getenv("PORT"), OfficialSite)
	if candidateErr != nil {
		return clientError(78, candidateErr)
	}
	resolvedServer, serverSource, resolveErr := chooseClientServer(context.Background(), candidates, verifyClientServer)
	if resolveErr != nil {
		return clientError(78, resolveErr)
	}
	if resolvedServer != "" {
		*server = resolvedServer
		updateConfig.Server.Primary = resolvedServer
	}
	if resolvedServer == "" && *updateAction != "" {
		return clientError(78, noClientServerError(serverSource))
	}
	if visitedToken {
		updateConfig.Auth.Token = *tokenFlag
	} else if envToken := clientTokenEnvironment(); envToken != "" {
		updateConfig.Auth.Token = envToken
	}
	if visitedTokenFile {
		updateConfig.Auth.TokenFile = *tokenFileFlag
	}
	if visitedServer && resolvedServer != "" {
		configuredServerPassed := clientCfg.Server.Primary == resolvedServer || configuredClientServerPassed(clientCfg.Server.Primary)
		if !configuredServerPassed {
			clientCfg.Server.Primary = updateConfig.Server.Primary
			if err := saveClientConfig(configPath, clientCfg); err != nil {
				return clientError(78, err)
			}
		}
	}
	if shouldExit, updateErr := checkClientUpdate(updateConfig, *updateAction, stdout, stderr); updateErr != nil {
		return updateErr
	} else if shouldExit {
		return nil
	}
	colorValue := resolveClientColor(*color, visitedColor, clientCfg.Terminal.Color, os.Getenv("JOKES_OUTPUT_COLOR"), os.Getenv("NO_COLOR"))
	colorEnabled, colorErr := parseClientColor(colorValue)
	if colorErr != nil {
		return clientError(2, errors.New(clientT("error.color_mode")))
	}
	if colorValue == "auto" {
		clientCfg.Terminal.Color = "auto"
	} else if colorEnabled {
		clientCfg.Terminal.Color = "yes"
	} else {
		clientCfg.Terminal.Color = "no"
	}
	updateConfig.Terminal.Color = clientCfg.Terminal.Color
	displayMode := strings.ToLower(strings.TrimSpace(clientCfg.Display.Mode))
	if displayMode != "auto" && displayMode != "tui" && displayMode != "gui" {
		return clientError(78, errors.New(clientT("error.display_mode")))
	}
	if !hasClientOperation(command, args) {
		displayEnv := display.DetectDisplayEnv()
		hasInteractiveTerminal := displayEnv.IsTerminal && term.IsTerminal(int(os.Stdin.Fd()))
		interactive := hasInteractiveTerminal && !displayEnv.IsDumbTerminal()
		selection := resolveClientDisplayMode(displayMode, displayEnv, interactive, false)
		if selection.errorKey != "" {
			return errors.New(clientT(selection.errorKey))
		}
		if resolvedServer == "" && !interactive {
			return clientError(2, noClientServerError(serverSource))
		}
		terminalSize := terminal.GetTerminalSize()
		needsInlineSetup := displayEnv.IsDumbTerminal() || terminalSize.Cols < 40
		if !validServerURL(updateConfig.Server.Primary) && hasInteractiveTerminal && needsInlineSetup {
			return runClientInlineSetup(updateConfig, configPath, os.Stdin, stdout)
		}
		switch selection.mode {
		case display.DisplayModeTUI:
			if !clientCfg.TUI.Enabled {
				return errors.New(clientT("error.tui_disabled"))
			}
			return runClientTUI(updateConfig, configPath, stdout, stderr)
		case display.DisplayModeGUI:
			return errors.New(clientT("error.gui_unavailable"))
		default:
			if selection.mode == display.DisplayModeHeadless || selection.mode == display.DisplayModeCLI {
				return clientError(2, errors.New(clientT("error.headless")))
			}
		}
	}
	if resolvedServer == "" {
		return clientError(2, noClientServerError(serverSource))
	}
	pagerMode := strings.ToLower(strings.TrimSpace(clientCfg.Terminal.Pager))
	if pagerMode != "auto" && pagerMode != "always" && pagerMode != "never" {
		return clientError(78, errors.New(clientT("error.pager_mode")))
	}
	terminalOutput := rawStdout
	pagerOutput := newClientOutput(stdout, pagerMode)
	defer func() { _ = pagerOutput.flush() }()
	visited := make(map[string]bool)
	flags.Visit(func(item *flag.Flag) { visited[item.Name] = true })
	if *format == "" {
		*format = clientCfg.Output.Format
	}
	if envFormat := strings.TrimSpace(os.Getenv("JOKES_OUTPUT_FORMAT")); envFormat != "" && !visited["format"] {
		*format = envFormat
	}
	verbose := clientCfg.Output.Verbose
	debug := clientCfg.Debug
	if envDebug := strings.TrimSpace(os.Getenv("JOKES_DEBUG")); envDebug != "" {
		parsed, parseErr := parseCLITruth(envDebug)
		if parseErr != nil {
			return parseErr
		}
		debug = parsed
	}
	if visited["debug"] {
		debug = bool(*debugFlag)
	}
	*color = clientCfg.Terminal.Color
	stdout = pagerOutput
	if clientColorEnabled(terminalOutput, *color, *format) {
		stdout = ansiClientWriter{target: stdout, color: terminalPaletteForClient(clientCfg).Primary}
	}
	if !visited["limit"] {
		*limit = clientCfg.Defaults.Limit
	}
	hasPositionalSearch := command == "" && len(positionalArgs) > 0
	if !visited["category"] && clientFlagSupportsCommand("category", command, hasPositionalSearch) {
		*category = clientCfg.Defaults.Category
	}
	if !visited["limit-to"] && clientFlagSupportsCommand("limit-to", command, hasPositionalSearch) {
		*limitTo = clientCfg.Defaults.LimitTo
	}
	if !visited["exclude"] && clientFlagSupportsCommand("exclude", command, hasPositionalSearch) {
		*exclude = clientCfg.Defaults.Exclude
	}
	if !visited["first-name"] && clientFlagSupportsCommand("first-name", command, hasPositionalSearch) {
		*firstName = clientCfg.Defaults.FirstName
	}
	if !visited["last-name"] && clientFlagSupportsCommand("last-name", command, hasPositionalSearch) {
		*lastName = clientCfg.Defaults.LastName
	}
	if !visited["search"] && clientFlagSupportsCommand("search", command, hasPositionalSearch) {
		*search = clientCfg.Defaults.Search
	}
	if !visited["id"] && clientFlagSupportsCommand("id", command, hasPositionalSearch) {
		*id = clientCfg.Defaults.ID
	}
	if !visited["count"] && clientFlagSupportsCommand("count", command, hasPositionalSearch) {
		*count = clientCfg.Defaults.Count
	}
	if !visited["page"] && clientFlagSupportsCommand("page", command, hasPositionalSearch) {
		*page = clientCfg.Defaults.Page
	}
	if *count < 1 || *count > 100 {
		return clientError(2, errors.New(clientT("error.count_range")))
	}
	if *limit < 1 || *limit > 100 || *page < 1 {
		return clientError(2, errors.New(clientT("error.page_range")))
	}
	if *format != "plain" && *format != "table" && *format != "json" {
		return clientError(2, errors.New(clientT("error.format")))
	}
	base, err := urlParseServer(*server)
	if err != nil {
		return clientError(2, fmt.Errorf("--server %s", err))
	}
	tokenValue := strings.TrimSpace(*tokenFlag)
	if !visited["token"] {
		tokenValue = clientTokenEnvironment()
		if tokenValue == "" {
			tokenValue = clientCfg.Auth.Token
		}
	}
	tokenFile := *tokenFileFlag
	if tokenFile == "" {
		tokenFile = resolveClientTokenFile(clientCfg.Auth.TokenFile)
	}
	if tokenValue == "" && tokenFile != "" {
		tokenData, readErr := os.ReadFile(tokenFile)
		if readErr != nil {
			return clientError(78, fmt.Errorf("read token file: %w", readErr))
		}
		tokenValue = strings.TrimSpace(string(tokenData))
		if tokenValue == "" {
			return clientError(78, errors.New(clientT("error.empty_token_file")))
		}
	}
	apiVersion := strings.Trim(strings.TrimSpace(clientCfg.Server.APIVersion), "/")
	if !validAPIVersion(apiVersion) {
		return clientError(78, errors.New(clientT("error.invalid_api_version")))
	}
	if visited["token"] && tokenValue != "" {
		saved := persistSuppliedClientToken(&clientCfg, tokenValue, func(value string) (bool, error) {
			return checkClientToken(context.Background(), base, apiVersion, value)
		})
		if saved {
			if err := saveClientConfig(configPath, clientCfg); err != nil {
				return clientError(78, err)
			}
		}
	}
	path := "/api/" + apiVersion + "/jokes/random"
	requestedID := ""
	query := url.Values{}
	searchQuery := strings.TrimSpace(*search)
	if len(positionalArgs) > 0 && !visited["search"] && (command == "search" || command == "") {
		searchQuery = strings.Join(positionalArgs, " ")
	}
	if command == "get" && len(positionalArgs) > 0 && !visited["id"] {
		*id = positionalArgs[0]
	}
	if command == "get" && strings.TrimSpace(*id) == "" {
		return clientError(2, errors.New(clientT("error.get_usage")))
	}
	if command == "search" && searchQuery == "" {
		return clientError(2, errors.New(clientT("error.search_usage")))
	}
	switch {
	case command == "health":
		path = "/api/" + apiVersion + "/server/healthz"
	case command == "homepage":
		path = "/api/" + apiVersion + "/homepage"
	case command == "categories":
		path = "/api/" + apiVersion + "/jokes/categories"
	case command == "count":
		path = "/api/" + apiVersion + "/jokes/count"
	case strings.TrimSpace(*id) != "":
		requestedID = strings.TrimSpace(*id)
		path = "/api/" + apiVersion + "/jokes/" + requestedID
	case searchQuery != "":
		path = "/api/" + apiVersion + "/jokes/search"
		if *limitTo != "" || *exclude != "" || *firstName != "" || *lastName != "" {
			path = "/api/" + apiVersion + "/jokes/all"
		}
		query.Set("q", searchQuery)
		query.Set("limit", strconv.Itoa(*limit))
		query.Set("page", strconv.Itoa(*page))
	case command == "list":
		path = "/api/" + apiVersion + "/jokes/all"
		query.Set("limit", strconv.Itoa(*limit))
		query.Set("page", strconv.Itoa(*page))
	case *count > 1:
		path = "/api/" + apiVersion + "/jokes/random/" + strconv.Itoa(*count)
	}
	if *category != "" {
		query.Set("category", *category)
	}
	if *limitTo != "" {
		query.Set("limitTo", *limitTo)
	}
	if *exclude != "" {
		query.Set("exclude", *exclude)
	}
	if *firstName != "" {
		query.Set("firstName", *firstName)
	}
	if *lastName != "" {
		query.Set("lastName", *lastName)
	}
	endpoint := *base
	basePath := strings.TrimRight(endpoint.Path, "/")
	endpoint.Path = basePath + path
	if requestedID != "" {
		endpoint.RawPath = strings.TrimRight(base.EscapedPath(), "/") + "/api/" + apiVersion + "/jokes/" + url.PathEscape(requestedID)
	}
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	setClientLanguageHeader(request)
	request.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	if tokenValue != "" {
		request.Header.Set("Authorization", "Bearer "+tokenValue)
	}
	if debug {
		debugURL := endpoint
		debugURL.RawQuery = ""
		debugURL.Fragment = ""
		_, _ = fmt.Fprintf(stderr, "GET %s\n", debugURL.Redacted())
	}

	timeout, err := units.ParseDuration(clientCfg.Server.Timeout, "")
	if err != nil || timeout <= 0 {
		return clientError(78, errors.New(clientT("error.timeout")))
	}
	retryDelay, err := units.ParseDuration(clientCfg.Server.RetryDelay, "")
	if err != nil || retryDelay < 0 {
		return clientError(78, errors.New(clientT("error.retry_delay")))
	}
	client := &http.Client{Timeout: timeout}
	requestStarted := time.Now()
	response, err := doClientRequest(request.Context(), client, request, clientCfg.Server.Retry, retryDelay, clientCfg)
	if verbose {
		requestID := ""
		if response != nil {
			requestID = response.Header.Get("X-Request-ID")
		}
		_, _ = fmt.Fprintln(stderr, clientTF("verbose.request_details", map[string]string{
			"server":     base.Redacted(),
			"request_id": requestID,
			"elapsed":    time.Since(requestStarted).Round(time.Millisecond).String(),
		}))
	}
	if err != nil {
		return clientError(69, fmt.Errorf("cannot connect to server at %s: %w", base.Redacted(), err))
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read Jokes API response: %w", err)
	}
	if command == "health" {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			var result struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(body, &result)
			if result.Status == "" {
				result.Status = response.Status
			}
			return clientError(clientStatusExitCode(response.StatusCode, ""), fmt.Errorf("server health: %s", result.Status))
		}
		return printHealthStatus(stdout, body, *format)
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode Jokes API response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		code := clientStatusExitCode(response.StatusCode, envelope.Error)
		apiMessage := localizedAPIMessage(envelope.Error, envelope.Message)
		if apiMessage == "" {
			apiMessage = strings.TrimSpace(string(body))
		}
		if envelope.Message != "" {
			return clientError(code, errors.New(apiMessage))
		}
		return clientError(code, fmt.Errorf("jokes API returned %s: %s", response.Status, apiMessage))
	}
	if !envelope.OK {
		code := clientStatusExitCode(response.StatusCode, envelope.Error)
		apiMessage := localizedAPIMessage(envelope.Error, envelope.Message)
		if apiMessage != "" {
			return clientError(code, errors.New(apiMessage))
		}
		return errors.New(clientT("error.invalid_envelope"))
	}
	if *format == "json" {
		var value any
		if err := json.Unmarshal(envelope.Data, &value); err != nil {
			return fmt.Errorf("decode joke data: %w", err)
		}
		encoded, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("format joke data: %w", err)
		}
		_, err = fmt.Fprintln(stdout, string(encoded))
		return err
	}
	if command == "categories" || command == "count" || command == "homepage" {
		return printRawData(stdout, envelope.Data, *format)
	}
	var jokes []joke
	if len(envelope.Data) > 0 && envelope.Data[0] == '[' {
		if err := json.Unmarshal(envelope.Data, &jokes); err != nil {
			return fmt.Errorf("decode jokes: %w", err)
		}
	} else if strings.Contains(string(envelope.Data), `"jokes"`) {
		var collection struct {
			Jokes []joke `json:"jokes"`
		}
		if err := json.Unmarshal(envelope.Data, &collection); err != nil {
			return fmt.Errorf("decode jokes: %w", err)
		}
		jokes = collection.Jokes
	} else {
		var single joke
		if err := json.Unmarshal(envelope.Data, &single); err != nil {
			return fmt.Errorf("decode joke: %w", err)
		}
		jokes = []joke{single}
	}
	if err := printJokes(stdout, jokes, *format); err != nil {
		return err
	}
	return nil
}

func clientTokenEnvironment() string {
	if token := strings.TrimSpace(os.Getenv("JOKES_TOKEN")); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("TOKEN"))
}

func clientLanguageFlagValue(args []string) string {
	value := ""
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--lang" {
			if index+1 < len(args) {
				index++
				value = args[index]
			}
			continue
		}
		if strings.HasPrefix(argument, "--lang=") {
			value = strings.SplitN(argument, "=", 2)[1]
		}
	}
	return value
}

func validateClientFlagForms(args []string) error {
	valueFlags := clientFlagNames("string", "int")
	longFlags := clientFlagNames("string", "int", "truthy", "bool")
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
			if valueFlags[name] && !hasValue && index+1 < len(args) {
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
		if longFlags[name] {
			return fmt.Errorf("flag -%s uses an unsupported single-dash form; use --%s", name, name)
		}
	}
	return nil
}

func clientFlagNames(kinds ...string) map[string]bool {
	wanted := make(map[string]bool, len(kinds))
	for _, kind := range kinds {
		wanted[kind] = true
	}
	names := make(map[string]bool)
	for _, spec := range clientFlags {
		if !wanted[spec.kind] {
			continue
		}
		names[spec.name] = true
		if spec.short != "" {
			names[spec.short] = true
		}
	}
	return names
}

type ansiClientWriter struct {
	target io.Writer
	color  string
}

func (writer ansiClientWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	formatted := "\x1b[38;5;" + writer.color + "m" + string(data) + "\x1b[0m"
	if _, err := io.WriteString(writer.target, formatted); err != nil {
		return 0, err
	}
	return len(data), nil
}

func clientEmojiEnabled(isTerminal bool, terminalType string, configured *clientBool, environmentMode, noColor string) bool {
	if !isTerminal || strings.TrimSpace(terminalType) == "dumb" || noColor != "" {
		return false
	}
	if value := strings.TrimSpace(environmentMode); value != "" {
		if enabled, err := boolparse.Parse(value, false); err == nil {
			return enabled
		}
	}
	if configured != nil {
		return bool(*configured)
	}
	return true
}

func clientColorEnabled(output io.Writer, mode, format string) bool {
	switch format {
	case "json":
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	file, ok := output.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return false
	}
	switch mode {
	case "yes":
		return true
	case "no":
		return false
	default:
		return os.Getenv("NO_COLOR") == "" && strings.TrimSpace(os.Getenv("TERM")) != "dumb"
	}
}

func resolveClientColor(cliMode string, cliSet bool, configMode, environmentMode, noColor string) string {
	if noColor != "" {
		return "no"
	}
	if cliSet {
		return cliMode
	}
	if mode := strings.TrimSpace(environmentMode); mode != "" {
		return mode
	}
	if mode := strings.TrimSpace(configMode); mode != "" && mode != "auto" {
		return mode
	}
	return "auto"
}

func parseClientColor(value string) (bool, error) {
	if strings.EqualFold(strings.TrimSpace(value), "auto") {
		return false, nil
	}
	return boolparse.Parse(value, false)
}

func splitClientArgs(args []string) (string, []string, []string) {
	valueFlags := make(map[string]bool)
	booleanFlags := make(map[string]bool)
	for _, spec := range clientFlags {
		if spec.kind == "string" || spec.kind == "int" {
			valueFlags["--"+spec.name] = true
		}
		if spec.kind == "truthy" || spec.kind == "bool" {
			booleanFlags["--"+spec.name] = true
		}
	}
	commands := make(map[string]bool)
	for _, name := range clientCommandNames() {
		commands[name] = true
	}
	var command string
	var positional, flagArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			flagArgs = append(flagArgs, arg)
			name := strings.SplitN(arg, "=", 2)[0]
			if valueFlags[name] && !strings.Contains(arg, "=") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			} else if booleanFlags[name] && !strings.Contains(arg, "=") && i+1 < len(args) {
				if _, err := parseCLITruth(args[i+1]); err == nil {
					flagArgs[len(flagArgs)-1] = arg + "=" + args[i+1]
					i++
				}
			}
			continue
		}
		if command == "" && commands[arg] {
			command = arg
			continue
		}
		positional = append(positional, arg)
	}
	if command == "" && len(positional) > 0 {
		command = "search"
	}
	return command, positional, flagArgs
}

func hasClientOperation(command string, args []string) bool {
	if command != "" {
		return true
	}
	operations := map[string]bool{"--category": true, "--limit-to": true, "--exclude": true, "--first-name": true, "--last-name": true, "--search": true, "--id": true, "--count": true, "--limit": true, "--page": true}
	for _, argument := range args {
		name := strings.SplitN(argument, "=", 2)[0]
		if operations[name] {
			return true
		}
	}
	return false
}

func printShellIntegration(stdout, stderr io.Writer, action, shell, binary string) error {
	if shell == "" {
		shell = filepath.Base(os.Getenv("SHELL"))
	}
	if shell == "" {
		shell = "bash"
	}
	if action == "help" {
		_, err := fmt.Fprintf(stdout, "%s\n  %s\n  %s\n%s\n",
			clientTF("help.shell_title", map[string]string{"binary": binary}),
			clientT("help.shell_completions"),
			clientT("help.shell_init"),
			clientT("help.shell_supported"),
		)
		return err
	}
	if action == "init" {
		var line string
		switch shell {
		case "bash", "zsh":
			line = fmt.Sprintf("source <(%s --shell completions %s)\n", binary, shell)
		case "fish":
			line = fmt.Sprintf("%s --shell completions fish | source\n", binary)
		case "sh", "dash", "ksh":
			line = fmt.Sprintf("# %s: %s has no programmable completion, nothing to load\n", binary, shell)
		case "powershell", "pwsh":
			line = fmt.Sprintf("Invoke-Expression (& %s --shell completions powershell)\n", binary)
		default:
			return errors.New(clientTF("error.unsupported_shell", map[string]string{"shell": shell}))
		}
		_, err := io.WriteString(stdout, line)
		return err
	}
	if action != "completions" {
		return errors.New(clientT("error.shell_usage"))
	}
	var script string
	command := shellQuote(binary)
	function := "_" + safeShellName(binary) + "_complete"
	switch shell {
	case "bash":
		script = fmt.Sprintf("%s() {\n  local IFS=$'\\n'\n  COMPREPLY=( $(%s --shell __complete bash \"${COMP_WORDS[@]:1}\") )\n}\ncomplete -F %s %s\n", function, command, function, shellQuote(binary))
	case "zsh":
		script = fmt.Sprintf("#compdef %s\n%s() {\n  local -a candidates\n  candidates=(\"${(@f)$(%s --shell __complete zsh \"${words[@]:2}\")}\")\n  compadd -U -- \"${candidates[@]}\"\n}\ncompdef %s %s\n", shellQuote(binary), function, command, function, shellQuote(binary))
	case "fish":
		script = fmt.Sprintf("function __%s_complete\n  set -l words (commandline -opc)\n  set -l current (commandline -ct)\n  command %s --shell __complete fish $words \"$current\"\nend\ncomplete -c %s -f -a '(__%s_complete)'\n", safeShellName(binary), command, shellQuote(binary), safeShellName(binary))
	case "sh", "dash", "ksh":
		return clientError(2, errors.New(clientT("error.shell_usage")))
	case "powershell", "pwsh":
		script = fmt.Sprintf("Register-ArgumentCompleter -CommandName %s -ScriptBlock {\n  param($wordToComplete, $commandAst, $cursorPosition)\n  $words = @($commandAst.CommandElements | Select-Object -Skip 1 | ForEach-Object { $_.Extent.Text })\n  & %s --shell __complete %s @words | Where-Object { $_ -like \"$wordToComplete*\" }\n}\n", powershellQuote(binary), powershellQuote(binary), shell)
	default:
		return errors.New(clientTF("error.unsupported_shell", map[string]string{"shell": shell}))
	}
	_, err := io.WriteString(stdout, script)
	if err != nil && stderr != nil {
		_, _ = fmt.Fprintln(stderr, clientTF("error.write_shell_completion", map[string]string{"error": err.Error()}))
	}
	return err
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func powershellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func safeShellName(value string) string {
	var builder strings.Builder
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			builder.WriteRune(r)
		} else {
			builder.WriteByte('_')
		}
	}
	if builder.Len() == 0 {
		return "jokes_cli"
	}
	return builder.String()
}

func writeClientCompletionCandidates(output io.Writer, words []string) error {
	for _, candidate := range clientCompletionCandidates(words) {
		if _, err := fmt.Fprintln(output, candidate); err != nil {
			return err
		}
	}
	return nil
}

func clientCompletionCandidates(words []string) []string {
	if len(words) == 0 {
		return completionMatches(append(clientCommandNames(), clientFlagOptions("")...), "")
	}
	prefix := words[len(words)-1]
	prior := words[:len(words)-1]
	if name, value, hasValue := strings.Cut(prefix, "="); hasValue && strings.HasPrefix(name, "--") {
		if spec := clientFlagDefinition(strings.TrimPrefix(name, "--")); spec != nil && spec.kind != "bool" {
			values := clientFlagValueOptions(*spec, value)
			result := make([]string, 0, len(values))
			for _, candidate := range values {
				result = append(result, name+"="+candidate)
			}
			return result
		}
	}

	command, seen, expectedValue, shellAction, shellSelected := parseClientCompletionWords(prior)
	if expectedValue != "" {
		if spec := clientFlagDefinition(expectedValue); spec != nil {
			return completionMatches(clientFlagValueOptions(*spec, ""), prefix)
		}
	}
	if shellAction == "completions" || shellAction == "init" {
		if !shellSelected {
			return completionMatches(clientCompletionShells(), prefix)
		}
	}
	if spec := clientFlagDefinition(strings.TrimPrefix(prefix, "--")); strings.HasPrefix(prefix, "--") && spec != nil && spec.kind != "bool" {
		return completionMatches(clientFlagValueOptions(*spec, ""), "")
	}

	options := clientFlagOptions(command)
	candidates := make([]string, 0, len(options)+len(clientCommandNames()))
	for _, option := range options {
		name := strings.TrimLeft(option, "-")
		if spec := clientFlagDefinition(name); spec != nil && seen[spec.name] {
			continue
		}
		candidates = append(candidates, option)
	}
	if command == "" {
		candidates = append(candidates, clientCommandNames()...)
	}
	return completionMatches(candidates, prefix)
}

func parseClientCompletionWords(words []string) (string, map[string]bool, string, string, bool) {
	seen := make(map[string]bool)
	command := ""
	expectedValue := ""
	shellAction := ""
	shellSelected := false
	for index := 0; index < len(words); index++ {
		word := words[index]
		if strings.HasPrefix(word, "-") {
			name, value, hasValue := strings.Cut(strings.TrimLeft(word, "-"), "=")
			spec := clientFlagDefinition(name)
			if spec == nil {
				continue
			}
			seen[spec.name] = true
			if hasValue {
				if spec.name == "shell" {
					shellAction = value
				}
				continue
			}
			if spec.kind == "bool" {
				continue
			}
			if spec.kind == "truthy" {
				if index+1 < len(words) {
					if _, err := parseCLITruth(words[index+1]); err == nil {
						index++
					}
				}
				continue
			}
			if index+1 >= len(words) {
				expectedValue = spec.name
				continue
			}
			index++
			if spec.name == "shell" {
				shellAction = words[index]
				if shellAction == "completions" || shellAction == "init" {
					if index+1 < len(words) {
						index++
						shellSelected = true
					}
				}
			}
			continue
		}
		if command == "" && isClientCommand(word) {
			command = word
		}
	}
	return command, seen, expectedValue, shellAction, shellSelected
}

func clientFlagDefinition(name string) *clientFlagSpec {
	for index := range clientFlags {
		if clientFlags[index].name == name || clientFlags[index].short == name {
			return &clientFlags[index]
		}
	}
	return nil
}

func clientFlagSupportsCommand(name, command string, hasPositionalSearch bool) bool {
	spec := clientFlagDefinition(name)
	if spec == nil {
		return false
	}
	if command == "" && hasPositionalSearch {
		return slices.Contains(spec.commands, "search")
	}
	return slices.Contains(spec.commands, command)
}

func clientFlagOptions(command string) []string {
	options := make([]string, 0, len(clientFlags)*2)
	for _, spec := range clientFlags {
		if len(spec.commands) > 0 && !slices.Contains(spec.commands, command) {
			continue
		}
		options = append(options, "--"+spec.name)
		if spec.short != "" {
			options = append(options, "-"+spec.short)
		}
	}
	return options
}

func clientCommandNames() []string {
	return []string{"health", "homepage", "random", "search", "get", "list", "categories", "count"}
}

func isClientCommand(value string) bool {
	return slices.Contains(clientCommandNames(), value)
}

func clientFlagValueOptions(spec clientFlagSpec, prefix string) []string {
	if spec.dynamic == "profiles" {
		return matchingClientConfigProfiles(prefix)
	}
	if spec.dynamic == "languages" {
		var values []string
		for _, option := range strings.Split(clientLanguageOptions(), ", ") {
			code, _, _ := strings.Cut(option, " ")
			values = append(values, code)
		}
		return completionMatches(values, prefix)
	}
	return completionMatches(spec.values, prefix)
}

func clientCompletionShells() []string {
	return []string{"bash", "zsh", "fish", "powershell", "pwsh"}
}

func matchingClientConfigProfiles(prefix string) []string {
	entries, err := os.ReadDir(clientConfigDir())
	if err != nil {
		return nil
	}
	profiles := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		profiles = append(profiles, name)
	}
	return completionMatches(profiles, prefix)
}

func completionMatches(candidates []string, prefix string) []string {
	result := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if !strings.HasPrefix(candidate, prefix) || seen[candidate] {
			continue
		}
		seen[candidate] = true
		result = append(result, candidate)
	}
	sort.Strings(result)
	return result
}

func printRawData(stdout io.Writer, data json.RawMessage, format string) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("decode API data: %w", err)
	}
	switch format {
	case "json":
		encoded, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("format JSON output: %w", err)
		}
		_, err = fmt.Fprintln(stdout, string(encoded))
		return err
	case "plain", "table":
		if format == "plain" {
			return writePlainData(stdout, value)
		}
		return writeTableData(stdout, value)
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
}

func printHealthStatus(stdout io.Writer, body []byte, format string) error {
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return fmt.Errorf("decode server health: %w", err)
	}
	if strings.TrimSpace(status.Status) == "" {
		return errors.New(clientT("error.invalid_health_response"))
	}
	if format == "json" {
		var value any
		if err := json.Unmarshal(body, &value); err != nil {
			return fmt.Errorf("decode server health: %w", err)
		}
		encoded, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("format server health: %w", err)
		}
		_, err = fmt.Fprintln(stdout, string(encoded))
		return err
	}
	_, err := fmt.Fprintln(stdout, status.Status)
	return err
}

func writePlainData(stdout io.Writer, value any) error {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if _, err := fmt.Fprintln(stdout, item); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if _, err := fmt.Fprintf(stdout, "%s: %v\n", key, typed[key]); err != nil {
				return err
			}
		}
		return nil
	default:
		_, err := fmt.Fprintln(stdout, typed)
		return err
	}
}

func writeTableData(stdout io.Writer, value any) error {
	rows, ok := value.([]any)
	if !ok {
		return writePlainData(stdout, value)
	}
	if len(rows) == 0 {
		return nil
	}
	first, objectRows := rows[0].(map[string]any)
	if !objectRows {
		return writePlainData(stdout, value)
	}
	headers := make([]string, 0, len(first))
	for key := range first {
		headers = append(headers, key)
	}
	sort.Strings(headers)
	if _, err := fmt.Fprintln(stdout, strings.Join(headers, "\t")); err != nil {
		return err
	}
	for _, row := range rows {
		object, ok := row.(map[string]any)
		if !ok {
			return errors.New(clientT("error.table_row_shape"))
		}
		values := make([]string, len(headers))
		for i, key := range headers {
			values[i] = fmt.Sprint(object[key])
		}
		if _, err := fmt.Fprintln(stdout, strings.Join(values, "\t")); err != nil {
			return err
		}
	}
	return nil
}

func printJokes(stdout io.Writer, jokes []joke, format string) error {
	switch format {
	case "table":
		if len(jokes) > 1 {
			headers := []string{clientT("table_header.type"), clientT("table_header.categories"), clientT("table_header.joke")}
			if _, err := fmt.Fprintln(stdout, strings.Join(headers, "\t")); err != nil {
				return err
			}
		}
		for index, item := range jokes {
			if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\n", item.Type, strings.Join(item.Categories, ", "), jokeText(item)); err != nil {
				return err
			}
			if index < len(jokes)-1 {
				if _, err := fmt.Fprintln(stdout); err != nil {
					return err
				}
			}
		}
		return nil
	case "plain":
		for index, item := range jokes {
			if _, err := fmt.Fprintln(stdout, jokeText(item)); err != nil {
				return err
			}
			if index < len(jokes)-1 {
				if _, err := fmt.Fprintln(stdout); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
}

func jokeText(item joke) string {
	if item.Type == "twopart" {
		return item.Setup + "\n" + item.Delivery
	}
	return item.Joke
}

func effectiveVersion() string {
	return commonversion.Effective(Version, CommitID, VERSION)
}

func effectiveCommit() string {
	return commonversion.Commit(CommitID)
}

func buildDate() string {
	return commonversion.BuildDate(BuildDate, BuildEpoch)
}

func noClientServerError(attempts string) error {
	if attempts == "" {
		return errors.New(clientT("server_resolution.no_candidate"))
	}
	return errors.New(clientTF("server_resolution.attempts_failed", map[string]string{"attempts": attempts}))
}

func configuredClientServerPassed(value string) bool {
	if !validServerURL(value) {
		return false
	}
	return verifyClientServer(context.Background(), value) == nil
}
