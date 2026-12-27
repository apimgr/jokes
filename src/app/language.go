package app

import (
	"fmt"
	"os"
	"strings"

	"github.com/apimgr/jokes/src/common/i18n"
)

var activeServerLanguage = "en"

func setServerLanguage(flagValue, configValue string) {
	activeServerLanguage = resolveServerLanguage(flagValue, configValue, os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), os.Getenv("LANG"))
}

func resolveServerLanguage(flagValue, configValue, lcAll, lcMessages, lang string) string {
	for _, value := range []string{flagValue, configValue, lcAll, lcMessages, lang} {
		value = strings.TrimSpace(value)
		if value == "" || strings.EqualFold(value, "auto") {
			continue
		}
		return i18n.ResolveLanguage(value, "", "")
	}
	return "en"
}

func serverT(key string) string {
	return i18n.T(activeServerLanguage, "server_cli."+key)
}

func serverTF(key string, values map[string]string) string {
	return i18n.TranslateFormat(activeServerLanguage, "server_cli."+key, values)
}

func serverUsage(format string, values ...any) string {
	return serverTF("usage", map[string]string{"command": fmt.Sprintf(format, values...)})
}
