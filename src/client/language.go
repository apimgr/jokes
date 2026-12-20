package main

import (
	"net/http"
	"os"
	"strings"

	"github.com/apimgr/jokes/src/common/i18n"
)

var activeClientLanguage = "en"

func setClientLanguageHeader(request *http.Request) {
	if request != nil {
		request.Header.Set("Accept-Language", activeClientLanguage)
	}
}

func resolveClientLanguage(flagValue, configValue string) string {
	if value := strings.TrimSpace(flagValue); value != "" && !strings.EqualFold(value, "auto") {
		return i18n.ResolveLanguage(value, "", "")
	}
	if value := strings.TrimSpace(configValue); value != "" && !strings.EqualFold(value, "auto") {
		return i18n.ResolveLanguage(value, "", "")
	}
	if value := strings.TrimSpace(os.Getenv("LC_ALL")); value != "" {
		return i18n.ResolveLanguage("", "", value)
	}
	if value := strings.TrimSpace(os.Getenv("LC_MESSAGES")); value != "" {
		return i18n.ResolveLanguage("", "", value)
	}
	if value := strings.TrimSpace(os.Getenv("LANG")); value != "" {
		return i18n.ResolveLanguage("", "", value)
	}
	return i18n.ResolveLanguage("", "", "")
}

func clientT(key string) string {
	return i18n.T(activeClientLanguage, "cli."+key)
}

func clientTF(key string, values map[string]string) string {
	return i18n.TranslateFormat(activeClientLanguage, "cli."+key, values)
}

func localizedAPIMessage(code, message string) string {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "NOT_FOUND":
		return i18n.T(activeClientLanguage, "cli.not_found")
	case "UNAUTHORIZED", "FORBIDDEN", "TOKEN_REVOKED":
		return i18n.T(activeClientLanguage, "cli.unauthorized")
	case "VALIDATION_FAILED", "BAD_REQUEST":
		return i18n.T(activeClientLanguage, "cli.validation_failed")
	case "METHOD_NOT_ALLOWED":
		return clientT("api.method_not_allowed")
	case "RATE_LIMITED", "RATE_LIMIT_CAPACITY":
		return clientT("api.rate_limited")
	case "MAINTENANCE", "SERVICE_UNAVAILABLE":
		return clientT("api.unavailable")
	case "SERVER_ERROR", "INTERNAL_SERVER_ERROR":
		return clientT("api.server_error")
	case "CSRF_FAILED":
		return clientT("api.request_rejected")
	case "CONFLICT":
		return clientT("api.conflict")
	default:
		return message
	}
}

func clientLanguageMenu() []string {
	languages := i18n.SupportedLanguages()
	result := make([]string, 0, len(languages))
	for _, language := range languages {
		result = append(result, language.NativeName)
	}
	return result
}

func clientLanguageOptions() string {
	languages := i18n.SupportedLanguages()
	values := make([]string, 0, len(languages))
	for _, language := range languages {
		values = append(values, language.Code+" ("+language.NativeName+")")
	}
	return strings.Join(values, ", ")
}
