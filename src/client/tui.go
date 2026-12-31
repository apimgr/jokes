package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/apimgr/jokes/src/common/banner"
	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/terminal"
	"github.com/apimgr/jokes/src/common/units"
	"golang.org/x/term"
)

type tuiModel struct {
	config       clientConfig
	configPath   string
	width        int
	height       int
	selected     int
	sizeMode     terminal.SizeMode
	banner       string
	bannerConfig banner.BannerConfig
	items        []string
	searching    bool
	inputCommand string
	search       string
	input        textinput.Model
	viewport     viewport.Model
	setup        bool
	setupInput   string
	setupStage   int
	setupToken   string
	setupSave    bool
	setupDefault bool
	content      string
	status       string
	loading      bool
	quit         bool
}

const tuiMinimumWidth = 20

type tuiResultMsg struct {
	content string
	err     error
}

type tuiSetupResultMsg struct {
	server     string
	token      string
	save       bool
	setDefault bool
	name       string
	version    string
	tokenKind  string
	err        error
}

type clientSetupDetails struct {
	name      string
	version   string
	tokenKind string
}

func clientTUIMenuItems() []string {
	return []string{clientT("menu.health"), clientT("menu.random"), clientT("menu.search"), clientT("menu.get"), clientT("menu.list"), clientT("menu.categories"), clientT("menu.count"), clientT("menu.homepage"), clientT("menu.help"), clientT("menu.quit")}
}

func runClientTUI(cfg clientConfig, configPath string, stdout, stderr io.Writer) error {
	if strings.TrimSpace(cfg.Auth.Token) == "" {
		cfg.Auth.Token = clientTokenEnvironment()
	}
	input := textinput.New()
	input.Prompt = "> "
	input.Focus()
	input.CharLimit = 2048
	view := viewport.New(viewport.WithWidth(80), viewport.WithHeight(16))
	items := clientTUIMenuItems()
	initialSize := terminal.GetTerminalSize()
	startupBanner := banner.RenderStartupBanner(banner.BannerConfig{
		AppName: filepath.Base(os.Args[0]), Version: effectiveVersion(), AppMode: "production",
		Debug: cfg.Debug, URLs: []string{cfg.Server.Primary},
	}, initialSize)
	startupBannerConfig := banner.BannerConfig{
		AppName: filepath.Base(os.Args[0]), Version: effectiveVersion(), AppMode: "production",
		Debug: cfg.Debug, URLs: []string{cfg.Server.Primary},
	}
	model := tuiModel{config: cfg, configPath: configPath, items: items, setup: strings.TrimSpace(cfg.Server.Primary) == "", input: input, viewport: view, width: initialSize.Cols, height: initialSize.Rows, sizeMode: initialSize.Mode, banner: startupBanner, bannerConfig: startupBannerConfig, setupSave: true}
	program := tea.NewProgram(model, tea.WithOutput(stdout), tea.WithInput(os.Stdin))
	_, err := program.Run()
	if err != nil {
		return fmt.Errorf("run client TUI: %w", err)
	}
	return nil
}

func (m tuiModel) Init() tea.Cmd { return nil }

func (m tuiModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.sizeMode = terminal.ModeForSize(msg.Width, msg.Height)
		m.banner = banner.RenderStartupBanner(m.bannerConfig, terminal.TerminalSize{Cols: msg.Width, Rows: msg.Height, Mode: m.sizeMode})
		m.viewport.SetWidth(msg.Width)
		m.viewport.SetHeight(maxInt(1, msg.Height-tuiChromeHeight(m.sizeMode)))
		if m.content != "" {
			m.viewport.SetContent(wrapTUI(m.content, maxInt(20, msg.Width-4)))
		}
	case tuiResultMsg:
		m.loading = false
		if msg.err != nil {
			m.status = msg.err.Error()
		} else {
			m.content = msg.content
			m.viewport.SetContent(wrapTUI(msg.content, maxInt(20, m.width-4)))
			m.status = clientT("results.loaded")
		}
	case tuiSetupResultMsg:
		m.loading = false
		if msg.err != nil {
			m.status = msg.err.Error()
			return m, nil
		}
		m.config.Server.Primary = msg.server
		m.config.Auth.Token = msg.token
		m.bannerConfig.URLs = []string{msg.server}
		m.banner = banner.RenderStartupBanner(m.bannerConfig, terminal.TerminalSize{Cols: m.width, Rows: m.height, Mode: m.sizeMode})
		if err := persistTUISetup(m.configPath, m.config, msg.save, msg.setDefault); err != nil {
			m.status = err.Error()
			return m, nil
		}
		m.setup = false
		m.status = clientTF("setup.connected", map[string]string{"name": msg.name, "version": msg.version})
		if msg.tokenKind != "" {
			m.status += " " + clientTF("setup.token_kind", map[string]string{"kind": msg.tokenKind})
		}
	case tea.MouseClickMsg:
		if !m.config.TUI.Mouse {
			return m, nil
		}
		if m.content != "" {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		if m.setup || m.searching || msg.Button != tea.MouseLeft || m.sizeMode == terminal.SizeModeMicro {
			return m, nil
		}
		menuStart := lipgloss.Height(m.banner) + 2
		if m.sizeMode == terminal.SizeModeMinimal {
			menuStart--
		}
		selected := msg.Y - menuStart
		if selected < 0 || selected >= len(m.items) {
			return m, nil
		}
		m.selected = selected
		return m.activateSelection()
	case tea.KeyPressMsg:
		key := msg.String()
		if m.setup {
			switch key {
			case "ctrl+c", "esc":
				m.quit = true
				return m, tea.Quit
			case "enter":
				switch m.setupStage {
				case 0:
					m.setupInput = strings.TrimRight(strings.TrimSpace(m.input.Value()), "/")
					if !validServerURL(m.setupInput) {
						m.status = clientT("setup.invalid_url")
						return m, nil
					}
					m.setupStage = 1
					m.input.SetValue("")
					m.input.EchoMode = textinput.EchoPassword
					m.status = clientT("setup.token_instructions")
					return m, nil
				case 1:
					m.setupToken = strings.TrimSpace(m.input.Value())
					m.setupStage = 2
					m.input.Blur()
					m.status = clientT("setup.save_instructions")
					return m, nil
				case 2:
					m.setupStage = 3
					m.status = clientT("setup.default_instructions")
					return m, nil
				default:
					m.loading = true
					m.status = clientT("setup.testing")
					return m, m.testSetupServer(m.setupInput, m.setupToken, m.setupSave, m.setupDefault)
				}
			case "y":
				switch m.setupStage {
				case 2:
					m.setupSave = true
				case 3:
					m.setupDefault = true
				}
				return m, nil
			case "n":
				switch m.setupStage {
				case 2:
					m.setupSave = false
				case 3:
					m.setupDefault = false
				}
				return m, nil
			}
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.setupInput = m.input.Value()
			return m, cmd
		}
		if m.searching {
			switch key {
			case "esc":
				m.searching = false
				m.search = ""
			case "enter":
				m.searching = false
				m.search = m.input.Value()
				if strings.TrimSpace(m.search) == "" {
					m.status = clientT("input.empty")
					return m, nil
				}
				m.loading = true
				return m, m.query(m.inputCommand, m.search)
			}
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.search = m.input.Value()
			return m, cmd
		}
		if m.content != "" {
			if key == "b" || key == "esc" || key == "enter" {
				m.content = ""
				m.status = ""
				return m, nil
			}
			if key == "q" || key == "ctrl+c" {
				return m, tea.Quit
			}
			if key == "g" {
				m.viewport.GotoTop()
				return m, nil
			}
			if key == "G" {
				m.viewport.GotoBottom()
				return m, nil
			}
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		switch key {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "esc":
		case "enter":
			return m.activateSelection()
		case "up", "k":
			m.selected = (m.selected + len(m.items) - 1) % len(m.items)
		case "down", "j":
			m.selected = (m.selected + 1) % len(m.items)
		case "/":
			m.searching = true
			m.input.SetValue("")
			m.input.Focus()
			m.status = clientT("search.instructions")
		case "?":
			m.content = clientT("help.keys")
		}
	}
	return m, nil
}

func (m tuiModel) activateSelection() (tea.Model, tea.Cmd) {
	switch m.selected {
	case 0:
		m.loading = true
		return m, m.query("health", "")
	case 1:
		m.loading = true
		return m, m.query("random", "")
	case 2:
		m.searching = true
		m.inputCommand = "search"
		m.input.SetValue("")
		m.input.Focus()
		m.status = clientT("search.instructions")
	case 3:
		m.searching = true
		m.inputCommand = "get"
		m.input.SetValue("")
		m.input.Focus()
		m.status = clientT("get.prompt")
	case 4:
		m.loading = true
		return m, m.query("list", "")
	case 5:
		m.loading = true
		return m, m.query("categories", "")
	case 6:
		m.loading = true
		return m, m.query("count", "")
	case 7:
		m.loading = true
		return m, m.query("homepage", "")
	case 8:
		m.content = clientT("help.keys")
	case 9:
		return m, tea.Quit
	}
	return m, nil
}

func tuiMouseAvailable() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && !strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb")
}

func (m tuiModel) query(command, search string) tea.Cmd {
	return func() tea.Msg {
		content, err := fetchTUIContent(m.config, command, search)
		return tuiResultMsg{content: content, err: err}
	}
}

func (m tuiModel) testSetupServer(server, token string, save, setDefault bool) tea.Cmd {
	cfg := m.config
	cfg.Auth.Token = token
	cfg.Auth.TokenFile = ""
	return func() tea.Msg {
		details, err := verifyClientSetupServer(context.Background(), cfg, server)
		if err != nil {
			return tuiSetupResultMsg{err: err}
		}
		return tuiSetupResultMsg{server: server, token: token, save: save, setDefault: setDefault, name: details.name, version: details.version, tokenKind: details.tokenKind}
	}
}

func persistTUISetup(configPath string, cfg clientConfig, save, setDefault bool) error {
	if save {
		if err := saveClientConfig(configPath, cfg); err != nil {
			return err
		}
	}
	if !setDefault {
		return nil
	}
	if !save {
		return nil
	}
	defaultPath := filepath.Join(clientConfigDir(), "cli.yml")
	if filepath.Clean(configPath) == filepath.Clean(defaultPath) {
		return nil
	}
	return saveClientConfig(defaultPath, cfg)
}

func runClientInlineSetup(cfg clientConfig, configPath string, input io.Reader, output io.Writer) error {
	reader := bufio.NewReader(input)
	if _, err := fmt.Fprintln(output, clientT("setup.title")); err != nil {
		return err
	}
	if _, err := fmt.Fprint(output, clientT("setup.server_prompt")+" "); err != nil {
		return err
	}
	server, err := readInlineAnswer(reader)
	if err != nil {
		return err
	}
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	if !validServerURL(server) {
		return errors.New(clientT("setup.invalid_url"))
	}
	if _, err := fmt.Fprint(output, clientT("setup.token_prompt")+" "); err != nil {
		return err
	}
	token := ""
	if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		secret, readErr := term.ReadPassword(int(file.Fd()))
		if _, err := fmt.Fprintln(output); err != nil {
			return err
		}
		if readErr != nil {
			return readErr
		}
		token = strings.TrimSpace(string(secret))
	} else {
		token, err = readInlineAnswer(reader)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(token)
	}
	if _, err := fmt.Fprintf(output, "%s: ", clientT("setup.save_prompt")); err != nil {
		return err
	}
	saveAnswer, err := readInlineAnswer(reader)
	if err != nil {
		return err
	}
	save := !clientSetupAnswerMatches(saveAnswer, "setup.no", "n")
	if _, err := fmt.Fprintf(output, "%s: ", clientT("setup.default_prompt")); err != nil {
		return err
	}
	defaultAnswer, err := readInlineAnswer(reader)
	if err != nil {
		return err
	}
	setDefault := clientSetupAnswerMatches(defaultAnswer, "setup.yes", "y")
	cfg.Server.Primary = server
	cfg.Auth.Token = token
	cfg.Auth.TokenFile = ""
	details, err := verifyClientSetupServer(context.Background(), cfg, server)
	if err != nil {
		return err
	}
	if err := persistTUISetup(configPath, cfg, save, setDefault); err != nil {
		return err
	}
	message := clientTF("setup.connected", map[string]string{"name": details.name, "version": details.version})
	if details.tokenKind != "" {
		message += " " + clientTF("setup.token_kind", map[string]string{"kind": details.tokenKind})
	}
	_, err = fmt.Fprintln(output, message)
	return err
}

func clientSetupAnswerMatches(answer, translationKey, asciiFallback string) bool {
	answer = strings.TrimSpace(answer)
	translated := strings.TrimSpace(clientT(translationKey))
	if strings.EqualFold(answer, asciiFallback) || strings.EqualFold(answer, translated) {
		return true
	}
	translatedRunes := []rune(translated)
	answerRunes := []rune(answer)
	return len(translatedRunes) > 0 && len(answerRunes) == 1 && strings.EqualFold(string(answerRunes[0]), string(translatedRunes[0]))
}

func readInlineAnswer(reader *bufio.Reader) (string, error) {
	var answer strings.Builder
	for {
		value, err := reader.ReadByte()
		if err != nil {
			return "", err
		}
		if value == '\n' {
			return strings.TrimSuffix(answer.String(), "\r"), nil
		}
		answer.WriteByte(value)
	}
}

func verifyClientSetupServer(parent context.Context, cfg clientConfig, server string) (clientSetupDetails, error) {
	base, err := urlParseServer(server)
	if err != nil {
		return clientSetupDetails{}, err
	}
	version := strings.Trim(cfg.Server.APIVersion, "/")
	if !validAPIVersion(version) {
		return clientSetupDetails{}, errors.New(clientT("error.invalid_api_version"))
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	requestURL := *base
	requestURL.Path = strings.TrimRight(requestURL.Path, "/") + "/api/autodiscover"
	requestURL.RawQuery = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return clientSetupDetails{}, err
	}
	request.Header.Set("Accept", "application/json")
	setClientLanguageHeader(request)
	request.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return clientSetupDetails{}, fmt.Errorf("%s", clientTF("request.connect_failed", map[string]string{"error": err.Error()}))
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return clientSetupDetails{}, fmt.Errorf("read server discovery response: %w", err)
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return clientSetupDetails{}, fmt.Errorf("decode server discovery response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK || len(envelope.Data) == 0 {
		return clientSetupDetails{}, fmt.Errorf("server discovery returned %s", response.Status)
	}
	var discovery struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(envelope.Data, &discovery); err != nil {
		return clientSetupDetails{}, fmt.Errorf("decode server information: %w", err)
	}
	projectName := clientProjectIdentity()
	if strings.TrimSpace(discovery.Name) != projectName || strings.TrimSpace(discovery.Version) == "" {
		return clientSetupDetails{}, fmt.Errorf("server discovery did not identify %s or omitted its version", projectName)
	}
	details := clientSetupDetails{name: discovery.Name, version: discovery.Version}
	if strings.TrimSpace(cfg.Auth.Token) == "" && strings.TrimSpace(cfg.Auth.TokenFile) == "" {
		return details, nil
	}
	token := strings.TrimSpace(cfg.Auth.Token)
	if token == "" {
		tokenData, readErr := os.ReadFile(resolveClientTokenFile(cfg.Auth.TokenFile))
		if readErr != nil {
			return clientSetupDetails{}, fmt.Errorf("read token file: %w", readErr)
		}
		token = strings.TrimSpace(string(tokenData))
	}
	if token == "" {
		return clientSetupDetails{}, errors.New(clientT("error.empty_token_file"))
	}
	requestURL = *base
	requestURL.Path = strings.TrimRight(requestURL.Path, "/") + "/api/" + version + "/server/auth/check"
	requestURL.RawQuery = ""
	check, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return clientSetupDetails{}, err
	}
	check.Header.Set("Accept", "application/json")
	setClientLanguageHeader(check)
	check.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	check.Header.Set("Authorization", "Bearer "+token)
	checkResponse, err := (&http.Client{Timeout: 10 * time.Second}).Do(check)
	if err != nil {
		return clientSetupDetails{}, fmt.Errorf("%s", clientTF("request.connect_failed", map[string]string{"error": err.Error()}))
	}
	defer func() { _ = checkResponse.Body.Close() }()
	checkBody, err := io.ReadAll(io.LimitReader(checkResponse.Body, 1<<20))
	if err != nil {
		return clientSetupDetails{}, fmt.Errorf("read token validation response: %w", err)
	}
	var checkEnvelope apiEnvelope
	if checkResponse.StatusCode != http.StatusOK || json.Unmarshal(checkBody, &checkEnvelope) != nil || !checkEnvelope.OK {
		return clientSetupDetails{}, errors.New(clientT("unauthorized"))
	}
	var identity struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(checkEnvelope.Data, &identity); err != nil {
		return clientSetupDetails{}, fmt.Errorf("decode token identity: %w", err)
	}
	details.tokenKind = identity.Kind
	return details, nil
}

func (m tuiModel) viewContent() string {
	if m.width > 0 && m.width < tuiMinimumWidth {
		return clientTF("error.tui_too_narrow", map[string]string{"width": fmt.Sprintf("%d", tuiMinimumWidth)})
	}
	width := m.width
	if width < tuiMinimumWidth {
		width = tuiMinimumWidth
	}
	symbols := terminal.GetTUISymbols(terminal.DetectDisplayEnv(m.config.TUI.Unicode))
	if m.setup {
		prompt := clientT("setup.server_prompt")
		input := m.input.View()
		instructions := clientT("setup.instructions")
		switch m.setupStage {
		case 1:
			prompt = clientT("setup.token_prompt")
			instructions = clientT("setup.token_instructions")
		case 2:
			prompt = clientT("setup.save_prompt")
			if m.setupSave {
				input = clientT("setup.yes")
			} else {
				input = clientT("setup.no")
			}
			instructions = clientT("setup.save_instructions")
		case 3:
			prompt = clientT("setup.default_prompt")
			input = clientT("setup.no")
			if m.setupDefault {
				input = clientT("setup.yes")
			}
			instructions = clientT("setup.default_instructions")
		}
		if m.sizeMode == terminal.SizeModeMicro {
			return lipgloss.NewStyle().Width(width).MaxHeight(maxInt(3, m.height)).Render(truncateTUI(m.banner, width) + "\n" + clientT("setup.title") + "\n" + prompt + "\n" + input + "\n" + instructions)
		}
		return lipgloss.NewStyle().Width(width).MaxHeight(maxInt(4, m.height)).Render(m.banner + "\n\n" + clientT("setup.title") + "\n\n" + prompt + "\n" + input + "\n\n" + instructions + "\n" + m.status)
	}
	styles := stylesFromTerminalPalette(terminalPaletteForClient(m.config), clientTUIColorEnabled(m.config.Terminal.Color))
	var b strings.Builder
	if m.sizeMode == terminal.SizeModeMicro {
		b.WriteString(truncateTUI(m.banner, width) + "\n")
		if m.searching {
			prompt := clientT("search.prompt")
			if m.inputCommand == "get" {
				prompt = clientT("get.prompt")
			}
			b.WriteString(prompt + " ")
			b.WriteString(m.input.View())
		} else if m.content != "" {
			b.WriteString(m.viewport.View())
		} else if len(m.items) > 0 {
			prefix := commonformat.Count(int64(m.selected+1), activeClientLanguage) + "/" + commonformat.Count(int64(len(m.items)), activeClientLanguage) + " "
			_, _ = fmt.Fprintf(&b, "%s%s", prefix, truncateTUI(m.items[m.selected], maxInt(0, width-len([]rune(prefix)))))
		}
		if m.loading {
			b.WriteString("\n" + clientT("loading"))
		} else if m.status != "" {
			b.WriteString("\n" + truncateTUI(m.status, width))
		} else {
			b.WriteString("\n" + truncateTUI(clientT("help.keys_compact"), width))
		}
		return lipgloss.NewStyle().Width(width).MaxHeight(maxInt(3, m.height)).Render(b.String())
	}
	if m.sizeMode == terminal.SizeModeMinimal {
		b.WriteString(truncateTUI(m.banner, width) + "\n")
		b.WriteString(truncateTUI(clientT("title"), width) + "\n")
		if m.searching {
			prompt := clientT("search.prompt")
			if m.inputCommand == "get" {
				prompt = clientT("get.prompt")
			}
			b.WriteString(truncateTUI(prompt, width) + "\n" + m.input.View())
		} else if m.content != "" {
			m.viewport.SetWidth(width)
			b.WriteString(m.viewport.View())
		} else {
			for i, item := range m.items {
				prefix := "  "
				if i == m.selected {
					prefix = symbols.Arrow + " "
				}
				b.WriteString(prefix + truncateTUI(item, width-len([]rune(prefix))) + "\n")
			}
		}
		status := clientT("help.keys_compact")
		if m.loading {
			status = clientT("loading")
		} else if m.status != "" {
			status = m.status
		}
		b.WriteString(truncateTUI(status, width))
		return lipgloss.NewStyle().Width(width).MaxHeight(maxInt(3, m.height)).Render(b.String())
	}
	b.WriteString(m.banner)
	b.WriteString("\n\n")
	if m.searching {
		prompt := clientT("search.prompt")
		if m.inputCommand == "get" {
			prompt = clientT("get.prompt")
		}
		b.WriteString(prompt + " " + m.input.View() + "\n\n")
	}
	if m.content != "" {
		m.viewport.SetWidth(width)
		b.WriteString(m.viewport.View())
		b.WriteString("\n\n")
	} else {
		for i, item := range m.items {
			if i == m.selected {
				b.WriteString(styles.Selected.Render(symbols.Arrow + " " + item))
			} else {
				b.WriteString("  " + item)
			}
			b.WriteByte('\n')
		}
	}
	if m.loading {
		b.WriteString("\n" + clientT("loading"))
	}
	if m.status != "" {
		b.WriteString("\n\n" + styles.Muted.Render(truncateTUI(m.status, width)))
	}
	help := clientT("help.keys")
	if m.sizeMode <= terminal.SizeModeMinimal || m.width > 0 && m.width < 60 {
		help = clientT("help.keys_compact")
	}
	b.WriteString("\n\n" + styles.Muted.Render(help))
	return lipgloss.NewStyle().Width(width).MaxHeight(maxInt(4, m.height)).Render(b.String())
}

func fetchTUIContent(cfg clientConfig, command, search string) (string, error) {
	base, err := urlParseServer(cfg.Server.Primary)
	if err != nil {
		return "", fmt.Errorf("%s", clientTF("server.url_invalid", map[string]string{"error": err.Error()}))
	}
	version := strings.Trim(cfg.Server.APIVersion, "/")
	if !validAPIVersion(version) {
		return "", errors.New(clientT("error.invalid_api_version"))
	}
	path := "/api/" + version + "/jokes/random"
	query := url.Values{}
	switch command {
	case "health":
		path = "/api/" + version + "/server/healthz"
	case "homepage":
		path = "/api/" + version + "/homepage"
	case "search":
		path = "/api/" + version + "/jokes/search"
		query.Set("q", search)
		query.Set("limit", "20")
	case "list":
		path = "/api/" + version + "/jokes/all"
		query.Set("limit", "20")
	case "categories":
		path = "/api/" + version + "/jokes/categories"
	case "count":
		path = "/api/" + version + "/jokes/count"
	case "get":
		path = "/api/" + version + "/jokes/" + search
	}
	basePath := strings.TrimRight(base.Path, "/")
	baseEscapedPath := strings.TrimRight(base.EscapedPath(), "/")
	base.Path = basePath + path
	if command == "get" {
		base.RawPath = baseEscapedPath + "/api/" + version + "/jokes/" + url.PathEscape(search)
	}
	base.RawQuery = query.Encode()
	timeout, err := units.ParseDuration(cfg.Server.Timeout, "")
	if err != nil || timeout <= 0 {
		return "", errors.New(clientT("error.timeout"))
	}
	retryDelay, err := units.ParseDuration(cfg.Server.RetryDelay, "")
	if err != nil || retryDelay < 0 {
		return "", errors.New(clientT("error.retry_delay"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	setClientLanguageHeader(req)
	req.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	if cfg.Auth.Token != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.Auth.Token))
	} else if cfg.Auth.TokenFile != "" {
		token, readErr := os.ReadFile(resolveClientTokenFile(cfg.Auth.TokenFile))
		if readErr != nil {
			return "", fmt.Errorf("read token file: %w", readErr)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	client := &http.Client{Timeout: timeout}
	response, err := doClientRequest(req.Context(), client, req, cfg.Server.Retry, retryDelay, cfg)
	if err != nil {
		return "", fmt.Errorf("%s", clientTF("request.connect_failed", map[string]string{"error": err.Error()}))
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if command == "health" {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return "", fmt.Errorf("%s: %s", clientT("api.unavailable"), response.Status)
		}
		var output strings.Builder
		if err := printHealthStatus(&output, body, cfg.Output.Format); err != nil {
			return "", err
		}
		return strings.TrimSpace(output.String()), nil
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", fmt.Errorf("%s", clientTF("request.decode_failed", map[string]string{"error": err.Error()}))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK {
		if message := localizedAPIMessage(envelope.Error, envelope.Message); message != "" {
			return "", fmt.Errorf("%s", message)
		}
		return "", fmt.Errorf("server returned %s", response.Status)
	}
	var value any
	if err := json.Unmarshal(envelope.Data, &value); err != nil {
		return "", fmt.Errorf("decode joke data: %w", err)
	}
	if command != "categories" && command != "count" && command != "homepage" {
		var jokes []joke
		if len(envelope.Data) > 0 && envelope.Data[0] == '[' {
			if err := json.Unmarshal(envelope.Data, &jokes); err != nil {
				return "", fmt.Errorf("decode jokes: %w", err)
			}
		} else if object, ok := value.(map[string]any); ok && object["jokes"] != nil {
			encoded, _ := json.Marshal(object["jokes"])
			if err := json.Unmarshal(encoded, &jokes); err != nil {
				return "", fmt.Errorf("decode jokes: %w", err)
			}
		} else {
			var single joke
			if err := json.Unmarshal(envelope.Data, &single); err != nil {
				return "", fmt.Errorf("decode joke: %w", err)
			}
			jokes = []joke{single}
		}
		var b strings.Builder
		for index, item := range jokes {
			if index > 0 {
				b.WriteString("\n\n")
			}
			text := item.Joke
			if text == "" {
				text = strings.TrimSpace(item.Setup + "\n" + item.Delivery)
			}
			b.WriteString(text)
			if len(item.Categories) > 0 {
				b.WriteString("\n")
				b.WriteString(strings.Join(item.Categories, ", "))
			}
		}
		return b.String(), nil
	}
	pretty, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	return string(pretty), nil
}

func tuiChromeHeight(mode terminal.SizeMode) int {
	if mode == terminal.SizeModeMicro {
		return 0
	}
	if mode == terminal.SizeModeMinimal {
		return 2
	}
	return 4
}

func truncateTUI(value string, width int) string {
	if width <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

func wrapTUI(value string, width int) string {
	if width < 1 {
		return value
	}
	var lines []string
	for _, sourceLine := range strings.Split(value, "\n") {
		var line strings.Builder
		for _, word := range strings.Fields(sourceLine) {
			if line.Len() > 0 && len([]rune(line.String()))+1+len([]rune(word)) > width {
				lines = append(lines, line.String())
				line.Reset()
			}
			if line.Len() > 0 {
				line.WriteByte(' ')
			}
			wordRunes := []rune(word)
			for len(wordRunes) > width && width > 0 {
				lines = append(lines, string(wordRunes[:width]))
				wordRunes = wordRunes[width:]
			}
			line.WriteString(string(wordRunes))
		}
		lines = append(lines, line.String())
	}
	return strings.Join(lines, "\n")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m tuiModel) View() tea.View {
	view := tea.NewView(m.viewContent())
	view.AltScreen = true
	if m.config.TUI.Mouse && tuiMouseAvailable() {
		view.MouseMode = tea.MouseModeCellMotion
	}
	return view
}
