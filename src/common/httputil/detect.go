package httputil

import (
	"net/http"
	"strings"
)

// IsOurCLIClient identifies the interactive Jokes client by its versioned User-Agent.
func IsOurCLIClient(request *http.Request) bool {
	return request != nil && strings.HasPrefix(strings.ToLower(request.UserAgent()), "jokes-cli/")
}

// IsTextBrowser identifies interactive text browsers that cannot execute JavaScript.
func IsTextBrowser(request *http.Request) bool {
	if request == nil {
		return false
	}
	userAgent := strings.ToLower(request.UserAgent())
	for _, name := range []string{"lynx/", "w3m/", "links ", "links/", "elinks/", "browsh/", "carbonyl/", "netsurf"} {
		if strings.Contains(userAgent, name) {
			return true
		}
	}
	return false
}

// IsHTTPTool identifies non-interactive HTTP clients that need text output by default.
func IsHTTPTool(request *http.Request) bool {
	if request == nil {
		return false
	}
	userAgent := strings.ToLower(request.UserAgent())
	for _, name := range []string{
		"curl/", "wget/", "httpie/", "xh/", "hurl/", "libcurl/",
		"python-requests/", "python-urllib/", "python-httpx/", "aiohttp/", "urllib3/",
		"go-http-client/", "go-resty/", "fasthttp", "reqwest/", "ureq/", "hyper/",
		"axios/", "node-fetch/", "undici", "superagent/", "deno/", "bun/",
		"okhttp/", "apache-httpclient/", "java/", "guzzlehttp/", "libwww-perl/", "lwp-trivial/", "faraday", "dart/", "windowspowershell/",
		"postmanruntime/", "insomnia/", "bruno-runtime/", "k6/",
	} {
		if strings.Contains(userAgent, name) {
			return true
		}
	}
	return userAgent == ""
}

// IsNonInteractiveClient excludes the project's interactive client and text browsers.
func IsNonInteractiveClient(request *http.Request) bool {
	return !IsOurCLIClient(request) && !IsTextBrowser(request) && IsHTTPTool(request)
}
