package app

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/overlay"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/go-chi/chi/v5"
	"golang.org/x/term"
)

func registerTorMaintenanceRoutes(router chi.Router, manager *overlay.TorManager) {
	register := func(method, route string, handler http.HandlerFunc) {
		router.Handle(route, http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method != method {
				http.NotFound(w, request)
				return
			}
			handler(w, request)
		}))
	}
	loopback := func(w http.ResponseWriter, request *http.Request) bool {
		host, _, err := net.SplitHostPort(request.RemoteAddr)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			http.NotFound(w, request)
			return false
		}
		return true
	}
	register(http.MethodGet, "/server/tor/status", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, manager.MaintenanceStatus())
	})
	register(http.MethodPost, "/server/tor/validate", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		errors, err := manager.Validate()
		if err != nil {
			writeTorMaintenanceError(w, http.StatusInternalServerError, "SERVER_ERROR", "Tor validation failed")
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"valid": len(errors) == 0, "errors": errors})
	})
	register(http.MethodPost, "/server/tor/restart", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		address, err := manager.Restart()
		if err != nil {
			writeTorMaintenanceError(w, http.StatusInternalServerError, "SERVER_ERROR", err.Error())
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"restarted": true, "onion_address": address})
	})
	register(http.MethodPost, "/server/tor/regenerate", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		var payload struct {
			Confirm bool `json:"confirm"`
		}
		if !decodeTorMaintenanceBody(w, request, &payload) {
			return
		}
		if !payload.Confirm {
			writeTorMaintenanceError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "confirm must be true")
			return
		}
		address, previous, err := manager.Regenerate()
		if err != nil {
			writeTorMaintenanceError(w, http.StatusInternalServerError, "SERVER_ERROR", err.Error())
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"onion_address": address, "previous_address": previous})
	})
	register(http.MethodPost, "/server/tor/vanity/start", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		var payload struct {
			Prefix  string `json:"prefix"`
			Workers int    `json:"workers"`
		}
		if !decodeTorMaintenanceBody(w, request, &payload) {
			return
		}
		if err := manager.StartVanitySearch(payload.Prefix, payload.Workers); err != nil {
			if strings.Contains(err.Error(), "already running") {
				writeTorMaintenanceErrorDetails(w, http.StatusConflict, "CONFLICT", err.Error(), map[string]any{"prefix": manager.VanitySearchStatus().Prefix})
				return
			}
			writeTorMaintenanceError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", err.Error())
			return
		}
		status := manager.VanitySearchStatus()
		writeTorMaintenanceSuccess(w, http.StatusAccepted, map[string]any{"state": "running", "prefix": status.Prefix, "workers": status.Workers})
	})
	register(http.MethodPost, "/server/tor/vanity/stop", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		stopped := manager.StopVanitySearch()
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"stopped": stopped, "candidates": manager.VanitySearchStatus().Candidates})
	})
	register(http.MethodPost, "/server/tor/vanity/apply", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		var payload struct {
			Address string `json:"address"`
			Confirm bool   `json:"confirm"`
		}
		if !decodeTorMaintenanceBody(w, request, &payload) {
			return
		}
		if !payload.Confirm {
			writeTorMaintenanceError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "confirm must be true")
			return
		}
		address, err := manager.ApplyVanityCandidate(payload.Address)
		if err != nil {
			status, code := http.StatusInternalServerError, "SERVER_ERROR"
			if strings.Contains(err.Error(), "no matching") {
				status, code = http.StatusNotFound, "NOT_FOUND"
			} else if strings.Contains(err.Error(), "ambiguous") {
				status, code = http.StatusConflict, "CONFLICT"
				candidates := []string{}
				prefix := strings.TrimSuffix(payload.Address, ".onion")
				for _, candidate := range manager.VanitySearchStatus().Candidates {
					if strings.HasPrefix(strings.TrimSuffix(candidate, ".onion"), prefix) {
						candidates = append(candidates, candidate)
					}
				}
				writeTorMaintenanceErrorDetails(w, status, code, err.Error(), map[string]any{"candidates": candidates})
				return
			}
			writeTorMaintenanceError(w, status, code, err.Error())
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"onion_address": address})
	})
	register(http.MethodPost, "/server/tor/import-keys", func(w http.ResponseWriter, request *http.Request) {
		if !loopback(w, request) {
			return
		}
		var payload struct {
			Path    string `json:"path"`
			Confirm bool   `json:"confirm"`
		}
		if !decodeTorMaintenanceBody(w, request, &payload) {
			return
		}
		if !payload.Confirm || !filepath.IsAbs(payload.Path) {
			writeTorMaintenanceError(w, http.StatusUnprocessableEntity, "VALIDATION_FAILED", "confirm must be true and path must be absolute")
			return
		}
		address, err := manager.ImportVanityKeys(payload.Path)
		if err != nil {
			status, code := http.StatusUnprocessableEntity, "VALIDATION_FAILED"
			if strings.Contains(err.Error(), "Tor did not") || strings.Contains(err.Error(), "Tor restarted") || strings.Contains(err.Error(), "request Tor shutdown") {
				status, code = http.StatusInternalServerError, "SERVER_ERROR"
			}
			writeTorMaintenanceError(w, status, code, err.Error())
			return
		}
		writeTorMaintenanceSuccess(w, http.StatusOK, map[string]any{"onion_address": address})
	})
}

func decodeTorMaintenanceBody(w http.ResponseWriter, request *http.Request, destination any) bool {
	mediaType, _, mediaErr := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "application/json" {
		writeTorMaintenanceError(w, http.StatusBadRequest, "BAD_REQUEST", "Content-Type must be application/json")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		writeTorMaintenanceError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid request body")
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeTorMaintenanceError(w, http.StatusBadRequest, "BAD_REQUEST", "request body must contain one JSON value")
		return false
	}
	return true
}

func writeTorJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeTorMaintenanceSuccess(w http.ResponseWriter, status int, data any) {
	writeTorJSON(w, status, map[string]any{"ok": true, "data": data})
}

func writeTorMaintenanceError(w http.ResponseWriter, status int, code, message string) {
	writeTorJSON(w, status, map[string]any{"ok": false, "error": code, "message": message})
}

func writeTorMaintenanceErrorDetails(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	writeTorJSON(w, status, map[string]any{"ok": false, "error": code, "message": message, "details": details})
}

// handleTorMaintenanceCommand exposes the private loopback Tor control API to
// the separately invoked CLI process.
func handleTorMaintenanceCommand(args []string) int {
	if len(args) == 0 {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.usage_short"))
		return 1
	}
	args = append([]string(nil), args...)
	confirm := false
	filtered := args[:0]
	for _, arg := range args {
		if arg == "--yes" {
			confirm = true
			continue
		}
		filtered = append(filtered, arg)
	}
	args = filtered
	operation := strings.ToLower(args[0])
	path := "/server/tor/" + operation
	method := http.MethodPost
	var body any
	needsConfirm := false
	switch operation {
	case "status":
		method, path = http.MethodGet, "/server/tor/status"
		if len(args) != 1 {
			return torUsageError()
		}
	case "validate", "restart":
		if len(args) != 1 {
			return torUsageError()
		}
	case "regenerate":
		if len(args) != 1 {
			return torUsageError()
		}
		needsConfirm = true
	case "vanity":
		if len(args) < 2 {
			return torUsageError()
		}
		switch args[1] {
		case "start":
			prefix, workers, err := parseVanityStartArgs(args[2:])
			if err != nil {
				return torUsageError()
			}
			path, body = "/server/tor/vanity/start", map[string]any{"prefix": prefix, "workers": workers}
		case "stop":
			if len(args) != 2 {
				return torUsageError()
			}
			path = "/server/tor/vanity/stop"
		case "apply":
			if len(args) > 3 {
				return torUsageError()
			}
			address := ""
			if len(args) == 3 {
				address = args[2]
			}
			path, body = "/server/tor/vanity/apply", map[string]any{"address": address}
			needsConfirm = true
		default:
			return torUsageError()
		}
	case "import-keys":
		if len(args) != 2 {
			return torUsageError()
		}
		path, body = "/server/tor/import-keys", map[string]any{"path": args[1]}
		needsConfirm = true
	default:
		return torUsageError()
	}
	cfg, err := config.LoadConfig()
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.config_load_failed"))
		return 1
	}
	if needsConfirm {
		if !confirmTorMaintenance(confirm) {
			return torUsageError()
		}
		fields, _ := body.(map[string]any)
		fields["confirm"] = true
	}
	endpoint, err := torControlEndpoint(cfg)
	if err != nil {
		if operation == "status" {
			return torMaintenanceLocalStatus(cfg)
		}
		if operation == "validate" {
			return torMaintenanceLocalValidate(cfg)
		}
		_, _ = consoleFprintln(os.Stderr, serverT("tor.server_unavailable"))
		return 1
	}
	requestBody, err := json.Marshal(body)
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.request_encode_failed"))
		return 1
	}
	request, err := http.NewRequest(method, endpoint+torControlPath(cfg, path), strings.NewReader(string(requestBody)))
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.endpoint_failed"))
		return 1
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	transport := &http.Transport{Proxy: nil}
	if strings.HasPrefix(endpoint, "https://") {
		transport.TLSClientConfig = &tls.Config{ServerName: cfg.Server.FQDN, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{Timeout: 11 * time.Minute, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.server_unavailable"))
		return 1
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			_, _ = consoleFprintln(os.Stderr, serverTF("tor.response_close_failed", map[string]string{"error": closeErr.Error()}))
		}
	}()
	var envelope struct {
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&envelope); err != nil || !envelope.OK {
		message := envelope.Message
		if message == "" {
			message = serverT("tor.request_failed")
		}
		_, _ = consoleFprintln(os.Stderr, serverTF("tor.error", map[string]string{"error": message}))
		return 1
	}
	var output any
	if err := json.Unmarshal(envelope.Data, &output); err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.response_invalid"))
		return 1
	}
	encoded, _ := json.MarshalIndent(output, "", "  ")
	_, _ = consolePrintln(string(encoded))
	return 0
}

func torControlPath(cfg *config.ServerConfig, routePath string) string {
	if cfg == nil {
		return routePath
	}
	prefix, err := config.NormalizeBaseURL(cfg.Server.BaseURL)
	if err != nil || prefix == "/" {
		return routePath
	}
	return strings.TrimSuffix(prefix, "/") + routePath
}

func torUsageError() int {
	_, _ = consoleFprintln(os.Stderr, serverT("tor.usage_full"))
	return 1
}

func parseVanityStartArgs(args []string) (string, int, error) {
	prefix := ""
	workers := 0
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if strings.HasPrefix(argument, "--prefix=") {
			prefix = strings.TrimPrefix(argument, "--prefix=")
			continue
		}
		if strings.HasPrefix(argument, "--workers=") {
			value, err := strconv.Atoi(strings.TrimPrefix(argument, "--workers="))
			if err != nil {
				return "", 0, err
			}
			workers = value
			continue
		}
		if argument != "--prefix" && argument != "--workers" {
			return "", 0, errors.New(serverT("tor.unknown_option"))
		}
		if index+1 >= len(args) {
			return "", 0, errors.New(serverT("tor.option_value_missing"))
		}
		index++
		if argument == "--prefix" {
			prefix = args[index]
		} else {
			value, err := strconv.Atoi(args[index])
			if err != nil {
				return "", 0, err
			}
			workers = value
		}
	}
	if prefix == "" {
		return "", 0, errors.New(serverT("tor.prefix_required"))
	}
	return prefix, workers, nil
}

func confirmTorMaintenance(yes bool) bool {
	if yes {
		return true
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false
	}
	_, _ = consoleFprint(os.Stderr, serverT("tor.confirm_identity_change"))
	var answer string
	_, _ = fmt.Fscanln(os.Stdin, &answer)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

func torControlEndpoint(cfg *config.ServerConfig) (string, error) {
	pidPath := paths.GetPIDFilePath()
	if pidPath != "" {
		if _, err := os.Stat(pidPath); err != nil {
			return "", err
		}
	} else if !paths.IsContainer() {
		return "", errors.New("PID file is disabled")
	}
	ports, err := config.ResolveListenerPorts(cfg.Server.Port, cfg.Server.SSL.Enabled)
	if err != nil {
		return "", err
	}
	port := ports.HTTP
	if port == "" {
		port = ports.HTTPS
	}
	if port == "" {
		return "", errors.New("listener port is unavailable")
	}
	scheme := "http"
	if ports.HTTP == "" {
		scheme = "https"
	}
	probe, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 500*time.Millisecond)
	if err != nil {
		return "", err
	}
	_ = probe.Close()
	return scheme + "://127.0.0.1:" + port, nil
}

func torMaintenanceLocalStatus(cfg *config.ServerConfig) int {
	addressPath := filepath.Join(paths.GetDataDir(), "tor", "site", "hostname")
	address, _ := os.ReadFile(addressPath)
	candidates := []string{}
	if entries, err := os.ReadDir(filepath.Join(paths.GetDataDir(), "tor", "vanity")); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			if candidate, err := overlay.VanityAddressFromHostname(entry.Name() + ".onion"); err == nil {
				candidates = append(candidates, candidate)
			}
		}
	}
	vanityState := "idle"
	if len(candidates) > 0 {
		vanityState = "found"
	}
	data := map[string]any{"running": false, "version": "unknown", "bootstrap_percent": 0, "circuit_established": false, "vanity": map[string]any{"state": vanityState, "candidates": candidates}}
	if value := strings.TrimSpace(string(address)); value != "" {
		data["onion_address"] = value
	}
	encoded, _ := json.Marshal(data)
	_, _ = consolePrintln(string(encoded))
	return 0
}

func torMaintenanceLocalValidate(cfg *config.ServerConfig) int {
	torrc := filepath.Join(paths.GetConfigDir(), "tor", "torrc")
	errors, err := overlay.ValidateTorConfiguration(cfg.Server.Tor.Binary, torrc)
	if err != nil {
		_, _ = consoleFprintln(os.Stderr, serverT("tor.validation_failed"))
		return 1
	}
	result := map[string]any{"valid": len(errors) == 0, "errors": errors}
	encoded, _ := json.Marshal(result)
	_, _ = consolePrintln(string(encoded))
	if len(errors) > 0 {
		return 1
	}
	return 0
}
