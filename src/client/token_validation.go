package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func validClientTokenSyntax(value string) bool {
	if len(value) != 36 || !strings.HasPrefix(value, "adm_") && !strings.HasPrefix(value, "own_") {
		return false
	}
	for _, character := range value[4:] {
		switch {
		case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
		default:
			return false
		}
	}
	return true
}

func checkClientToken(ctx context.Context, base *url.URL, apiVersion, value string) (bool, error) {
	if !validClientTokenSyntax(value) || base == nil || !validAPIVersion(apiVersion) {
		return false, nil
	}
	endpoint := *base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/api/" + apiVersion + "/server/auth/check"
	endpoint.RawPath = ""
	endpoint.RawQuery = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Accept", "application/json")
	setClientLanguageHeader(request)
	request.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	request.Header.Set("Authorization", "Bearer "+value)
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return false, errors.New("token validation request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized {
		return false, nil
	}
	if response.StatusCode != http.StatusOK {
		return false, errors.New("token validation response was indeterminate")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return false, errors.New("token validation response could not be read")
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil || !envelope.OK || len(envelope.Data) == 0 {
		return false, errors.New("token validation response was invalid")
	}
	var identity struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(envelope.Data, &identity); err != nil || identity.Kind != "operator" && identity.Kind != "owner" {
		return false, errors.New("token validation response was invalid")
	}
	return true, nil
}

func persistSuppliedClientToken(config *clientConfig, supplied string, check func(string) (bool, error)) bool {
	if config == nil || !validClientTokenSyntax(supplied) || check == nil {
		return false
	}
	configured := strings.TrimSpace(config.Auth.Token)
	if configured != "" && validClientTokenSyntax(configured) {
		valid, err := check(configured)
		if err != nil || valid {
			return false
		}
	}
	valid, err := check(supplied)
	if err != nil || !valid {
		return false
	}
	config.Auth.Token = supplied
	return true
}
