package urlutil

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
)

// FetchRemoteImageConfig limits remote image schemes, size, types, and URL validation time.
type FetchRemoteImageConfig struct {
	MaxSize        int64
	Timeout        time.Duration
	AllowedTypes   []string
	AllowedSchemes []string
}

// DefaultFetchRemoteImageConfig returns the shared image-fetching limits.
func DefaultFetchRemoteImageConfig() FetchRemoteImageConfig {
	return FetchRemoteImageConfig{
		MaxSize: 10 * 1024 * 1024, Timeout: 30 * time.Second,
		AllowedTypes:   []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/x-icon"},
		AllowedSchemes: []string{"https"},
	}
}

// ValidateRemoteURL rejects unsupported schemes, credentials, and private or
// internal destinations before an image request is made.
func ValidateRemoteURL(ctx context.Context, rawURL string, config FetchRemoteImageConfig) error {
	config = normalizeFetchConfig(config)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("invalid remote image URL")
	}
	allowed := false
	for _, scheme := range config.AllowedSchemes {
		if strings.EqualFold(parsed.Scheme, scheme) {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("remote image URL scheme is not allowed")
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("remote image host is local or internal")
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return fmt.Errorf("remote image host could not be resolved")
	}
	for _, address := range addresses {
		ip := address.IP
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return fmt.Errorf("remote image host resolves to a non-public address")
		}
	}
	return nil
}

// FetchRemoteImage downloads one validated image with bounded redirects, body
// size, and transfer stall time.
func FetchRemoteImage(ctx context.Context, rawURL string, config FetchRemoteImageConfig) ([]byte, string, error) {
	return FetchRemoteImageWithClient(ctx, rawURL, config, nil)
}

// FetchRemoteImageWithClient downloads one configured image using the supplied
// transport while retaining this package's URL, redirect, size, and type rules.
func FetchRemoteImageWithClient(ctx context.Context, rawURL string, config FetchRemoteImageConfig, baseClient *http.Client) ([]byte, string, error) {
	config = normalizeFetchConfig(config)
	requestContext, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()
	if err := ValidateRemoteURL(requestContext, rawURL, config); err != nil {
		return nil, "", fmt.Errorf("validate remote image URL: %w", err)
	}
	var transport http.RoundTripper
	if baseClient != nil {
		transport = baseClient.Transport
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many remote image redirects")
		}
		redirectContext, redirectCancel := context.WithTimeout(request.Context(), config.Timeout)
		defer redirectCancel()
		return ValidateRemoteURL(redirectContext, request.URL.String(), config)
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create remote image request")
	}
	commonhttputil.PropagateRequestID(request)
	request.Header.Set("User-Agent", "jokes/1.0")
	request.Header.Set("Accept", strings.Join(config.AllowedTypes, ", "))
	response, err := commonhttputil.DoTransfer(ctx, client, request)
	if err != nil {
		return nil, "", fmt.Errorf("fetch remote image")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("remote image server returned status %d", response.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || !isAllowedType(contentType, config.AllowedTypes) {
		return nil, "", fmt.Errorf("remote image content type is not allowed")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, config.MaxSize+1))
	if err != nil {
		return nil, "", fmt.Errorf("read remote image")
	}
	if int64(len(data)) > config.MaxSize {
		return nil, "", fmt.Errorf("remote image exceeds the configured size limit")
	}
	return data, contentType, nil
}

func normalizeFetchConfig(config FetchRemoteImageConfig) FetchRemoteImageConfig {
	defaults := DefaultFetchRemoteImageConfig()
	if config.MaxSize <= 0 {
		config.MaxSize = defaults.MaxSize
	}
	if config.Timeout <= 0 {
		config.Timeout = defaults.Timeout
	}
	if len(config.AllowedTypes) == 0 {
		config.AllowedTypes = defaults.AllowedTypes
	}
	if len(config.AllowedSchemes) == 0 {
		config.AllowedSchemes = defaults.AllowedSchemes
	}
	return config
}

func isAllowedType(value string, allowed []string) bool {
	for _, candidate := range allowed {
		if strings.EqualFold(value, candidate) {
			return true
		}
	}
	return false
}
