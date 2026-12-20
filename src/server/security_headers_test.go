package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/config"
)

func TestHonoredPrivacySignalDisablesOptionalConsent(t *testing.T) {
	request := httptest.NewRequest("GET", "http://example.test/", nil)
	consentJSON := url.QueryEscape(`{"essential":true,"preferences":true,"analytics":true,"timestamp":1700000000}`)
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consentJSON})
	if consent := consentForRequest(request); !consent.Preferences || !consent.Analytics {
		t.Fatalf("consent without signal = %+v", consent)
	}
	request = WithPrivacySignal(request, "gpc")
	if consent := consentForRequest(request); !consent.Essential || consent.Preferences || consent.Analytics {
		t.Fatalf("GPC consent = %+v", consent)
	}
	request = WithPrivacySignal(request, "dnt")
	if consent := consentForRequest(request); !consent.Essential || consent.Preferences || consent.Analytics {
		t.Fatalf("DNT consent = %+v", consent)
	}
}

func TestClearSiteDataConfigurationMatchesSensitiveActions(t *testing.T) {
	SetClearSiteDataSettings(config.ClearSiteDataConfig{OnTokenRevocation: true, OnConsentWithdrawal: true, ExecutionContexts: true})
	t.Cleanup(func() {
		SetClearSiteDataSettings(config.ClearSiteDataConfig{OnTokenRevocation: true, OnConsentWithdrawal: true})
	})
	if got := ClearSiteDataValue("token_revocation"); got != `"cache", "storage", "executionContexts"` {
		t.Fatalf("token revocation directives = %q", got)
	}
	if got := ClearSiteDataValue("consent_withdrawal"); got != `"cache", "storage"` {
		t.Fatalf("consent withdrawal directives = %q", got)
	}
	SetClearSiteDataSettings(config.ClearSiteDataConfig{})
	if got := ClearSiteDataValue("token_revocation"); got != "" {
		t.Fatalf("disabled token revocation directives = %q", got)
	}
}

func TestPrivacySignalPresentationTextIsLocalized(t *testing.T) {
	for _, language := range []string{"en", "es", "fr", "de", "it", "ar"} {
		for _, signal := range []string{"gpc", "dnt"} {
			key := "server_info.privacy.signal_" + signal + "_notice"
			if message := i18n.T(language, key); message == key || strings.TrimSpace(message) == "" {
				t.Errorf("missing %s translation for %s", signal, language)
			}
		}
	}
}
