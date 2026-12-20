package httputil

import (
	"net/http/httptest"
	"testing"
)

func TestClientDetectionClasses(t *testing.T) {
	tests := []struct {
		name           string
		userAgent      string
		ownCLI         bool
		textBrowser    bool
		httpTool       bool
		nonInteractive bool
	}{
		{name: "own cli", userAgent: "jokes-cli/1.2.3", ownCLI: true},
		{name: "lynx", userAgent: "Lynx/2.9", textBrowser: true},
		{name: "curl", userAgent: "curl/8.9.0", httpTool: true, nonInteractive: true},
		{name: "reqwest", userAgent: "reqwest/0.12", httpTool: true, nonInteractive: true},
		{name: "empty user agent", httpTool: true, nonInteractive: true},
		{name: "browser", userAgent: "Mozilla/5.0"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest("GET", "/", nil)
			if test.userAgent != "" {
				request.Header.Set("User-Agent", test.userAgent)
			}
			if got := IsOurCLIClient(request); got != test.ownCLI {
				t.Errorf("IsOurCLIClient() = %t, want %t", got, test.ownCLI)
			}
			if got := IsTextBrowser(request); got != test.textBrowser {
				t.Errorf("IsTextBrowser() = %t, want %t", got, test.textBrowser)
			}
			if got := IsHTTPTool(request); got != test.httpTool {
				t.Errorf("IsHTTPTool() = %t, want %t", got, test.httpTool)
			}
			if got := IsNonInteractiveClient(request); got != test.nonInteractive {
				t.Errorf("IsNonInteractiveClient() = %t, want %t", got, test.nonInteractive)
			}
		})
	}
}
