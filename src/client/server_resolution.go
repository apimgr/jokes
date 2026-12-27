package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultClientProjectName = "jokes"

func clientProjectIdentity() string {
	if name := strings.TrimSpace(ProjectName); name != "" {
		return name
	}
	return defaultClientProjectName
}

type clientServerCandidate struct {
	name     string
	url      string
	explicit bool
}

func serverCandidates(flagSet bool, flagValue string, configured clientConfig, environment, domain, port, official string) ([]clientServerCandidate, error) {
	if flagSet {
		return []clientServerCandidate{{name: "--server", url: strings.TrimSpace(flagValue), explicit: true}}, nil
	}
	candidates := make([]clientServerCandidate, 0, 4)
	if environment = strings.TrimSpace(environment); environment != "" {
		candidates = append(candidates, clientServerCandidate{name: "JOKES_SERVER_PRIMARY", url: environment, explicit: true})
	}
	if domain = strings.TrimSpace(domain); domain != "" && strings.TrimSpace(environment) == "" {
		resolved, err := domainServerURL(domain, strings.TrimSpace(port))
		if err != nil {
			return nil, fmt.Errorf("DOMAIN: %w", err)
		}
		candidates = append(candidates, clientServerCandidate{name: "DOMAIN", url: resolved, explicit: true})
	}
	if configuredURL := strings.TrimSpace(configured.Server.Primary); configuredURL != "" {
		candidates = append(candidates, clientServerCandidate{name: "server.primary", url: configuredURL})
	}
	if official = strings.TrimSpace(official); official != "" {
		candidates = append(candidates, clientServerCandidate{name: "OfficialSite", url: official})
	}
	return candidates, nil
}

func domainServerURL(domain, port string) (string, error) {
	if strings.Contains(domain, "://") {
		parsed, err := url.Parse(domain)
		if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.User != nil {
			return "", errors.New("must be a host or an HTTP(S) URL")
		}
		return strings.TrimRight(domain, "/"), nil
	}
	if strings.ContainsAny(domain, "/?#@") || strings.TrimSpace(domain) == "" {
		return "", errors.New("must be a host or an HTTP(S) URL")
	}
	scheme := "https"
	if port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return "", errors.New("PORT must be between 1 and 65535")
		}
		if value == 80 {
			scheme = "http"
		}
		return scheme + "://" + net.JoinHostPort(strings.Trim(domain, "[]"), port), nil
	}
	return scheme + "://" + domain, nil
}

func chooseClientServer(ctx context.Context, candidates []clientServerCandidate, verify func(context.Context, string) error) (string, string, error) {
	var attempted []string
	for _, candidate := range candidates {
		label := clientServerCandidateLabel(candidate)
		attempted = append(attempted, label)
		if candidate.url == "" {
			return "", candidate.name, fmt.Errorf("%s is empty", candidate.name)
		}
		if _, err := urlParseServer(candidate.url); err != nil {
			if candidate.explicit {
				return "", candidate.name, fmt.Errorf("%s %s: %w", candidate.name, label, err)
			}
			continue
		}
		if err := verify(ctx, candidate.url); err != nil {
			if candidate.explicit {
				return "", candidate.name, fmt.Errorf("%s %s: %w", candidate.name, label, err)
			}
			continue
		}
		return candidate.url, candidate.name, nil
	}
	return "", strings.Join(attempted, "; "), nil
}

func clientServerCandidateLabel(candidate clientServerCandidate) string {
	parsed, err := url.Parse(strings.TrimSpace(candidate.url))
	if err != nil || parsed == nil {
		return candidate.name + "=<invalid URL>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return candidate.name + "=" + parsed.String()
}

func verifyClientServer(parent context.Context, server string) error {
	base, err := urlParseServer(server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	base.Path = strings.TrimRight(base.Path, "/") + "/api/autodiscover"
	base.RawQuery = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return fmt.Errorf("autodiscover request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read autodiscover response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("autodiscover returned %s", response.Status)
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode autodiscover response: %w", err)
	}
	var discovery struct {
		Name string `json:"name"`
	}
	projectName := clientProjectIdentity()
	if !envelope.OK || json.Unmarshal(envelope.Data, &discovery) != nil || strings.TrimSpace(discovery.Name) != projectName {
		return fmt.Errorf("autodiscover did not identify %s", projectName)
	}
	return nil
}
