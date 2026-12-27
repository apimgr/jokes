package server

import (
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/health"
)

//go:embed template/* static/*
var EmbeddedFiles embed.FS

var Templates *template.Template

func InitTemplates() error {
	var err error
	functions := template.FuncMap{
		"t": func(language, key string) string {
			return strings.ReplaceAll(i18n.T(language, key), "{api_base}", PathURL(nil, APIBasePath()))
		},
		"tf":         i18n.TranslateFormat,
		"tp":         i18n.TranslatePlural,
		"humanCount": func(value int, language string) string { return commonformat.Count(int64(value), language) },
		"apiBase":    APIBasePath,
		"path":       PathURL,
		"homepageURL": func(request *http.Request, value any) string {
			var target string
			switch candidate := value.(type) {
			case string:
				target = candidate
			case *string:
				if candidate != nil {
					target = *candidate
				}
			}
			parsed, parseErr := url.Parse(target)
			if parseErr == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil {
				return parsed.String()
			}
			return PathURL(request, target)
		},
		"dict":                      templateDictionary,
		"dictAny":                   templateDictionaryAny,
		"healthCheckLabel":          healthCheckLabel,
		"operatorHTML":              OperatorHTML,
		"configuredHelpHTML":        configuredHelpHTML,
		"renderConfiguredMarkdown":  renderConfiguredMarkdown,
		"operatorContentConfigured": operatorContentConfigured,
		"trackingScript":            func(request *http.Request) template.HTML { return TrackingScript(request) },
		"trackingNoscript":          TrackingNoscript,
		"isOverlayHost":             isOverlayHost,
	}
	Templates, err = template.New("base.tmpl").Funcs(functions).ParseFS(
		EmbeddedFiles,
		"template/layout/*.tmpl",
		"template/page/*.tmpl",
		"template/partial/*.tmpl",
	)
	return err
}

func healthCheckLabel(language, key, fallback string) string {
	if key == "" {
		key = fallback
	}
	translationKey := "health.check." + key
	if i18n.HasTranslation(language, translationKey) {
		return i18n.T(language, translationKey)
	}
	if kind := health.KindFor(key); kind != "" && i18n.HasTranslation(language, "health.check_kind."+kind) {
		id := strings.TrimPrefix(key, kind+"_")
		if id != "" {
			return i18n.TranslateFormat(language, "health.check_kind."+kind, map[string]string{"id": id})
		}
	}
	return i18n.TranslateFormat(language, "health.check.unknown", map[string]string{"key": key})
}

func templateDictionary(values ...any) (map[string]string, error) {
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("dict requires key/value pairs")
	}
	result := make(map[string]string, len(values)/2)
	for index := 0; index < len(values); index += 2 {
		key, ok := values[index].(string)
		if !ok {
			return nil, fmt.Errorf("dict key %d must be a string", index/2)
		}
		result[key] = fmt.Sprint(values[index+1])
	}
	return result, nil
}

func templateDictionaryAny(values ...any) (map[string]any, error) {
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("dictAny requires key/value pairs")
	}
	result := make(map[string]any, len(values)/2)
	for index := 0; index < len(values); index += 2 {
		key, ok := values[index].(string)
		if !ok {
			return nil, fmt.Errorf("dictAny key %d must be a string", index/2)
		}
		result[key] = values[index+1]
	}
	return result, nil
}
