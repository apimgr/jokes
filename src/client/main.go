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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/terminal"
	commonversion "github.com/apimgr/jokes/src/common/version"
	"golang.org/x/term"
)

const VERSION = "dev"

var (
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
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "yes", "on", "1", "enable", "enabled":
		return true, nil
	case "false", "no", "off", "0", "disable", "disabled", "none":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q", raw)
	}
}

type joke struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Joke       string   `json:"joke"`
	Setup      string   `json:"setup"`
	Delivery   string   `json:"delivery"`
	Categories []string `json:"categories"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(display.NewPlainOutputWriter(os.Stderr), clientTF("error.prefix", map[string]string{"error": err.Error()}))
		os.Exit(clientExitCode(err))
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	stdout = display.NewPlainOutputWriter(stdout)
	stderr = display.NewPlainOutputWriter(stderr)
	activeClientLanguage = resolveClientLanguage("", "")
	command, positionalArgs, flagArgs := splitClientArgs(args)
	activeClientLanguage = resolveClientLanguage(clientLanguageFlagValue(flagArgs), "")
	flags := flag.NewFlagSet("jokes-cli", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var showHelp, showVersion bool
	server := flags.String("server", resolveServer(), clientT("flag.server"))
	configName := flags.String("config", "", clientT("flag.config"))
	tokenFlag := flags.String("token", "", clientT("flag.token"))
	tokenFileFlag := flags.String("token-file", "", clientT("flag.token_file"))
	category := flags.String("category", "", clientT("flag.category"))
	search := flags.String("search", "", clientT("flag.search"))
	id := flags.String("id", "", clientT("flag.id"))
	count := flags.Int("count", 1, clientT("flag.count"))
	limit := flags.Int("limit", 20, clientT("flag.limit"))
	page := flags.Int("page", 1, clientT("flag.page"))
	format := flags.String("output", "", clientT("flag.output"))
	lang := flags.String("lang", "", clientT("flag.lang"))
	shellIntegration := flags.String("shell", "", clientT("flag.shell"))
	updateAction := flags.String("update", "", clientT("flag.update"))
	flags.BoolVar(&showHelp, "help", false, clientT("flag.help"))
	flags.BoolVar(&showHelp, "h", false, clientT("flag.help"))
	flags.BoolVar(&showVersion, "version", false, clientT("flag.version"))
	flags.BoolVar(&showVersion, "v", false, clientT("flag.version"))
	var debugFlag truthyFlag
	flags.Var(&debugFlag, "debug", clientT("flag.debug"))
	color := flags.String("color", "auto", clientT("flag.color"))
	flags.Usage = func() {
		name := filepath.Base(os.Args[0])
		_, _ = fmt.Fprintf(stderr, "%s\n\nUsage: %s [options]\n\n", clientTF("help.description", map[string]string{"name": name}), name)
		flags.PrintDefaults()
		_, _ = fmt.Fprintf(stderr, "\n%s:\n", clientT("help.commands_label"))
		for _, command := range []string{"health", "random", "search", "get", "list", "categories", "count"} {
			_, _ = fmt.Fprintf(stderr, "  %-10s %s\n", command, clientT("help.commands."+command))
		}
		_, _ = fmt.Fprintln(stderr, clientT("help.server_hint"))
		_, _ = fmt.Fprintf(stderr, "%s: %s\n", clientT("help.languages_label"), clientLanguageOptions())
	}
	if len(args) > 0 && args[0] == "help" {
		flags.Usage()
		return nil
	}
	if err := flags.Parse(flagArgs); err != nil {
		return clientError(2, err)
	}
	activeClientLanguage = resolveClientLanguage(*lang, "")
	if showHelp {
		flags.Usage()
		return nil
	}
	if showVersion {
		_, _ = fmt.Fprintf(stdout, "%s %s (%s)\nBuilt: %s\nGo: %s\nOS/Arch: %s/%s\n", filepath.Base(os.Args[0]), effectiveVersion(), effectiveCommit(), buildDate(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return nil
	}
	if *updateAction != "" && *updateAction != "check" && *updateAction != "yes" {
		return clientError(2, errors.New(clientT("error.update_action")))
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
	visitedServer, visitedToken, visitedTokenFile := false, false, false
	flags.Visit(func(item *flag.Flag) {
		switch item.Name {
		case "server":
			visitedServer = true
		case "token":
			visitedToken = true
		case "token-file":
			visitedTokenFile = true
		}
	})
	if visitedServer {
		updateConfig.Server.Primary = *server
	} else if envServer := strings.TrimSpace(os.Getenv("JOKES_SERVER_PRIMARY")); envServer != "" {
		updateConfig.Server.Primary = envServer
	} else if strings.TrimSpace(updateConfig.Server.Primary) == "" {
		updateConfig.Server.Primary = *server
	}
	if visitedToken {
		updateConfig.Auth.Token = *tokenFlag
	} else if envToken := strings.TrimSpace(os.Getenv("JOKES_TOKEN")); envToken != "" {
		updateConfig.Auth.Token = envToken
	}
	if visitedTokenFile {
		updateConfig.Auth.TokenFile = *tokenFileFlag
	}
	if visitedServer && !validServerURL(clientCfg.Server.Primary) && validServerURL(updateConfig.Server.Primary) {
		clientCfg.Server.Primary = updateConfig.Server.Primary
		if err := saveClientConfig(configPath, clientCfg); err != nil {
			return clientError(78, err)
		}
	}
	if visitedToken && strings.TrimSpace(clientCfg.Auth.Token) == "" && strings.TrimSpace(updateConfig.Auth.Token) != "" {
		clientCfg.Auth.Token = strings.TrimSpace(updateConfig.Auth.Token)
		if err := saveClientConfig(configPath, clientCfg); err != nil {
			return clientError(78, err)
		}
	}
	if shouldExit, updateErr := checkClientUpdate(updateConfig, *updateAction, stdout, stderr); updateErr != nil {
		return updateErr
	} else if shouldExit {
		return nil
	}
	displayMode := strings.ToLower(strings.TrimSpace(clientCfg.Display.Mode))
	if displayMode != "auto" && displayMode != "tui" && displayMode != "gui" {
		return clientError(78, errors.New(clientT("error.display_mode")))
	}
	if !hasClientOperation(command, args) {
		displayEnv := display.DetectDisplayEnv()
		hasInteractiveTerminal := displayEnv.IsTerminal && term.IsTerminal(int(os.Stdin.Fd()))
		interactive := hasInteractiveTerminal && !displayEnv.IsDumbTerminal()
		terminalSize := terminal.GetTerminalSize()
		needsInlineSetup := displayEnv.IsDumbTerminal() || terminalSize.Cols < 40
		if !validServerURL(updateConfig.Server.Primary) && hasInteractiveTerminal && needsInlineSetup {
			return runClientInlineSetup(updateConfig, configPath, os.Stdin, stdout)
		}
		switch displayMode {
		case "tui":
			if !interactive {
				return errors.New(clientT("error.tui_terminal"))
			}
			if !clientCfg.TUI.Enabled {
				return errors.New(clientT("error.tui_disabled"))
			}
			return runClientTUI(updateConfig, configPath, stdout, stderr)
		case "gui":
			return errors.New(clientT("error.gui_unavailable"))
		default:
			if interactive {
				if !clientCfg.TUI.Enabled {
					return errors.New(clientT("error.tui_disabled"))
				}
				return runClientTUI(updateConfig, configPath, stdout, stderr)
			}
			if !interactive {
				return clientError(2, errors.New(clientT("error.headless")))
			}
		}
	}
	pagerMode := strings.ToLower(strings.TrimSpace(clientCfg.Output.Pager))
	if pagerMode != "auto" && pagerMode != "always" && pagerMode != "never" {
		return clientError(78, errors.New(clientT("error.pager_mode")))
	}
	terminalOutput := stdout
	pagerOutput := newClientOutput(stdout, pagerMode)
	defer func() { _ = pagerOutput.flush() }()
	visited := make(map[string]bool)
	flags.Visit(func(item *flag.Flag) { visited[item.Name] = true })
	if *format == "" {
		*format = clientCfg.Output.Format
	}
	if envFormat := strings.TrimSpace(os.Getenv("JOKES_OUTPUT_FORMAT")); envFormat != "" && !visited["output"] {
		*format = envFormat
	}
	verbose := clientCfg.Output.Verbose
	if envVerbose := strings.TrimSpace(os.Getenv("JOKES_VERBOSE")); envVerbose != "" {
		parsed, parseErr := parseCLITruth(envVerbose)
		if parseErr != nil {
			return parseErr
		}
		verbose = parsed
	}
	debug := clientCfg.Debug
	if envDebug := strings.TrimSpace(os.Getenv("JOKES_DEBUG")); envDebug != "" {
		parsed, parseErr := parseCLITruth(envDebug)
		if parseErr != nil {
			return parseErr
		}
		debug = parsed
	}
	if visited["debug"] {
		debug = bool(debugFlag)
	}
	*color = resolveClientColor(*color, visited["color"], clientCfg.Output.Color, os.Getenv("JOKES_OUTPUT_COLOR"), os.Getenv("NO_COLOR"))
	if *color != "auto" && *color != "yes" && *color != "no" {
		return clientError(2, errors.New(clientT("error.color_mode")))
	}
	stdout = pagerOutput
	if clientColorEnabled(terminalOutput, *color, *format) {
		stdout = ansiClientWriter{target: stdout, color: terminalPaletteForClient(clientCfg).Primary}
	}
	if !visited["limit"] {
		*limit = clientCfg.Defaults.Limit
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
	if !visited["server"] {
		*server = strings.TrimSpace(os.Getenv("JOKES_SERVER_PRIMARY"))
		if *server == "" {
			*server = strings.TrimSpace(clientCfg.Server.Primary)
			if *server != "" && !validServerURL(*server) && validServerURL(OfficialSite) {
				*server = OfficialSite
			}
		}
		if *server == "" {
			*server = resolveServer()
		}
	}
	if strings.TrimSpace(*server) == "" {
		return clientError(78, errors.New(clientT("error.no_server")))
	}
	base, err := urlParseServer(*server)
	if err != nil {
		return clientError(2, fmt.Errorf("--server %s", err))
	}
	if visited["server"] && (strings.TrimSpace(clientCfg.Server.Primary) == "" || !validServerURL(clientCfg.Server.Primary)) {
		clientCfg.Server.Primary = *server
		if err := saveClientConfig(configPath, clientCfg); err != nil {
			return clientError(78, err)
		}
	}
	if !visited["server"] && strings.TrimSpace(os.Getenv("JOKES_SERVER_PRIMARY")) == "" && clientCfg.Server.Primary != "" && *server == clientCfg.Server.Primary && !validServerURL(clientCfg.Server.Primary) {
		return clientError(78, errors.New(clientT("error.invalid_server")))
	}
	tokenValue := strings.TrimSpace(*tokenFlag)
	if !visited["token"] {
		tokenValue = strings.TrimSpace(os.Getenv("JOKES_TOKEN"))
		if tokenValue == "" {
			tokenValue = clientCfg.Auth.Token
		}
	}
	tokenFile := *tokenFileFlag
	if tokenFile == "" {
		tokenFile = clientCfg.Auth.TokenFile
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
	if visited["token"] && strings.TrimSpace(clientCfg.Auth.Token) == "" {
		clientCfg.Auth.Token = tokenValue
		if err := saveClientConfig(configPath, clientCfg); err != nil {
			return clientError(78, err)
		}
	}

	apiVersion := strings.Trim(strings.TrimSpace(clientCfg.Server.APIVersion), "/")
	if !validAPIVersion(apiVersion) {
		return clientError(78, errors.New(clientT("error.invalid_api_version")))
	}
	path := "/api/" + apiVersion + "/jokes/random"
	requestedID := ""
	query := url.Values{}
	searchQuery := strings.TrimSpace(*search)
	if searchQuery == "" && (command == "search" || (command == "" && len(positionalArgs) > 0)) {
		searchQuery = strings.Join(positionalArgs, " ")
	}
	if *id == "" && command == "get" && len(positionalArgs) > 0 {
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
	case command == "categories":
		path = "/api/" + apiVersion + "/jokes/categories"
	case command == "count":
		path = "/api/" + apiVersion + "/jokes/count"
	case strings.TrimSpace(*id) != "":
		requestedID = strings.TrimSpace(*id)
		path = "/api/" + apiVersion + "/jokes/" + requestedID
	case searchQuery != "":
		path = "/api/" + apiVersion + "/jokes/search"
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

	timeout, err := time.ParseDuration(clientCfg.Server.Timeout)
	if err != nil || timeout <= 0 {
		return clientError(78, errors.New(clientT("error.timeout")))
	}
	retryDelay, err := time.ParseDuration(clientCfg.Server.RetryDelay)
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
	if command == "categories" || command == "count" {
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

func clientLanguageFlagValue(args []string) string {
	value := ""
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--lang" || argument == "-lang" {
			if index+1 < len(args) {
				index++
				value = args[index]
			}
			continue
		}
		if strings.HasPrefix(argument, "--lang=") || strings.HasPrefix(argument, "-lang=") {
			value = strings.SplitN(argument, "=", 2)[1]
		}
	}
	return value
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

func clientColorEnabled(output io.Writer, mode, format string) bool {
	switch format {
	case "json":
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
	if cliSet {
		return cliMode
	}
	if mode := strings.TrimSpace(environmentMode); mode != "" {
		return mode
	}
	if mode := strings.TrimSpace(configMode); mode != "" && mode != "auto" {
		return mode
	}
	if noColor != "" {
		return "no"
	}
	return "auto"
}

func doWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, delay time.Duration) (*http.Response, error) {
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		response, err := client.Do(request.Clone(ctx))
		lastErr = err
		if err == nil && (response.StatusCode < http.StatusInternalServerError || attempt == retries) {
			return response, nil
		}
		if response != nil {
			_ = response.Body.Close()
		}
		if attempt < retries && delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, lastErr
}

func splitClientArgs(args []string) (string, []string, []string) {
	valueFlags := map[string]bool{
		"--server": true, "--config": true, "--token": true, "--token-file": true,
		"--category": true, "--search": true, "--id": true, "--count": true,
		"--limit": true, "--page": true, "--output": true, "--shell": true,
		"--lang": true, "--color": true, "--update": true,
	}
	booleanFlags := map[string]bool{"--debug": true}
	commands := map[string]bool{"health": true, "random": true, "search": true, "get": true, "list": true, "categories": true, "count": true}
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
	operations := map[string]bool{"--category": true, "--search": true, "--id": true, "--count": true, "--limit": true, "--page": true}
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
	switch shell {
	case "bash":
		script = fmt.Sprintf("_%s_complete() {\n  local cur=\"${COMP_WORDS[COMP_CWORD]}\"\n  COMPREPLY=( $(compgen -W '--server --config --token --token-file --category --search --id --count --limit --page --output --lang --color --debug --update --help --version health random search get list categories count' -- \"$cur\") )\n}\ncomplete -F _%s_complete %s\n", safeShellName(binary), safeShellName(binary), binary)
	case "zsh":
		var completion strings.Builder
		_, _ = fmt.Fprintf(&completion, "#compdef %s\n_arguments '*:%s:((health random search get list categories count))'", binary, escapeCompletionDescription(clientT("help.command_query")))
		for _, option := range []struct {
			name        string
			key         string
			withChoices string
		}{
			{name: "server", key: "flag.server"}, {name: "config", key: "flag.config"},
			{name: "token", key: "flag.token"}, {name: "token-file", key: "flag.token_file"},
			{name: "category", key: "flag.category"}, {name: "search", key: "flag.search"},
			{name: "id", key: "flag.id"}, {name: "count", key: "flag.count"},
			{name: "limit", key: "flag.limit"}, {name: "page", key: "flag.page"},
			{name: "output", key: "flag.output", withChoices: "(table json plain)"},
			{name: "lang", key: "flag.lang"}, {name: "color", key: "flag.color", withChoices: "(auto yes no)"},
			{name: "debug", key: "flag.debug"},
			{name: "update", key: "flag.update", withChoices: "(check yes)"},
			{name: "shell", key: "flag.shell", withChoices: "(completions init help)"},
			{name: "help", key: "flag.help"}, {name: "version", key: "flag.version"},
		} {
			description := escapeCompletionDescription(clientT(option.key))
			if option.withChoices == "" {
				_, _ = fmt.Fprintf(&completion, " '--%s[%s]'", option.name, description)
				continue
			}
			_, _ = fmt.Fprintf(&completion, " '--%s[%s]:%s:%s'", option.name, description, description, option.withChoices)
		}
		completion.WriteByte('\n')
		script = completion.String()
	case "fish":
		script = fmt.Sprintf("complete -c %s -f -a 'health random search get list categories count'\ncomplete -c %s -l server -r\ncomplete -c %s -l config -r\ncomplete -c %s -l token -r\ncomplete -c %s -l token-file -r\ncomplete -c %s -l category -r\ncomplete -c %s -l search -r\ncomplete -c %s -l id -r\ncomplete -c %s -l count -r\ncomplete -c %s -l limit -r\ncomplete -c %s -l page -r\ncomplete -c %s -l output -r -a 'table json plain'\ncomplete -c %s -l lang -r\ncomplete -c %s -l color -r -a 'auto yes no'\ncomplete -c %s -l debug\ncomplete -c %s -l update -r -a 'check yes'\ncomplete -c %s -l shell -r -a 'completions init help'\n", binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary, binary)
		script += fmt.Sprintf("complete -c %s -l help\ncomplete -c %s -l version\n", binary, binary)
	case "sh", "dash", "ksh":
		return clientError(2, errors.New(clientT("error.shell_usage")))
	case "powershell", "pwsh":
		script = fmt.Sprintf("Register-ArgumentCompleter -CommandName %s -ScriptBlock { param($wordToComplete) @('health','random','search','get','list','categories','count','--server','--config','--token','--token-file','--category','--search','--id','--count','--limit','--page','--output','--lang','--color','--debug','--update','--shell','--help','--version') | Where-Object { $_ -like \"$wordToComplete*\" } }\n", binary)
	default:
		return errors.New(clientTF("error.unsupported_shell", map[string]string{"shell": shell}))
	}
	_, err := io.WriteString(stdout, script)
	if err != nil && stderr != nil {
		_, _ = fmt.Fprintln(stderr, clientTF("error.write_shell_completion", map[string]string{"error": err.Error()}))
	}
	return err
}

func escapeCompletionDescription(value string) string {
	return strings.NewReplacer("\\", "\\\\", "]", "\\]", ":", "\\:").Replace(value)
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
			if _, err := fmt.Fprintln(stdout, "TYPE\tCATEGORIES\tJOKE"); err != nil {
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

func resolveServer() string {
	if server := strings.TrimSpace(os.Getenv("JOKES_SERVER_PRIMARY")); server != "" {
		return server
	}
	if OfficialSite != "" {
		return OfficialSite
	}
	return ""
}
