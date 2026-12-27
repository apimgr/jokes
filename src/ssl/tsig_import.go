package ssl

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const maxDNSUpdateTSIGFileSize = 64 * 1024

var (
	bindTSIGImportKeyPattern = regexp.MustCompile(`(?is)^\s*key\s+"([^"\r\n]+)"\s*\{(.*?)\}\s*;\s*$`)
	bindTSIGAlgorithm        = regexp.MustCompile(`(?i)\balgorithm\s+([a-z0-9.-]+)\s*;`)
	bindTSIGSecret           = regexp.MustCompile(`(?i)\bsecret\s+"([^"\r\n]+)"\s*;`)
)

// DNSUpdateTSIGFileValues contains the RFC 2136 values imported from a
// BIND key or certbot credentials file. GroupOrOtherReadable reports whether
// the file's mode permits group or other users to read it.
type DNSUpdateTSIGFileValues struct {
	Key                  string
	Secret               string
	Algorithm            string
	Nameserver           string
	GroupOrOtherReadable bool
}

// ReadDNSUpdateTSIGFile reads one regular, non-symlink TSIG file without
// changing it. Errors intentionally describe only the failure class and never
// include file contents or credential values.
func ReadDNSUpdateTSIGFile(path string) (values DNSUpdateTSIGFileValues, resultErr error) {
	var empty DNSUpdateTSIGFileValues
	if strings.TrimSpace(path) == "" {
		return empty, errors.New("empty key file path")
	}
	before, err := os.Lstat(path)
	if err != nil {
		return empty, errors.New("key file unavailable")
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return empty, errors.New("key file is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return empty, errors.New("key file unreadable")
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && resultErr == nil {
			values = empty
			resultErr = errors.New("key file unreadable")
		}
	}()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return empty, errors.New("key file changed while opening")
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() || !os.SameFile(opened, after) {
		return empty, errors.New("key file changed while opening")
	}
	contents, err := io.ReadAll(io.LimitReader(file, maxDNSUpdateTSIGFileSize+1))
	if err != nil {
		return empty, errors.New("key file unreadable")
	}
	if len(contents) > maxDNSUpdateTSIGFileSize {
		return empty, errors.New("key file too large")
	}
	values, err = parseDNSUpdateTSIGFile(string(contents))
	if err != nil {
		return empty, err
	}
	values.GroupOrOtherReadable = opened.Mode().Perm()&0o044 != 0
	return values, nil
}

func parseDNSUpdateTSIGFile(contents string) (DNSUpdateTSIGFileValues, error) {
	trimmed := strings.TrimSpace(contents)
	if strings.HasPrefix(trimmed, "key ") {
		return parseBINDTSIGImportKey(trimmed)
	}
	if strings.Contains(trimmed, "dns_rfc2136_") {
		return parseCertbotTSIGKey(trimmed)
	}
	return DNSUpdateTSIGFileValues{}, errors.New("unknown key file format")
}

func parseBINDTSIGImportKey(contents string) (DNSUpdateTSIGFileValues, error) {
	match := bindTSIGImportKeyPattern.FindStringSubmatch(contents)
	if len(match) != 3 {
		return DNSUpdateTSIGFileValues{}, errors.New("invalid BIND key file")
	}
	algorithmMatches := bindTSIGAlgorithm.FindAllStringSubmatch(match[2], -1)
	secretMatches := bindTSIGSecret.FindAllStringSubmatch(match[2], -1)
	if len(algorithmMatches) != 1 || len(secretMatches) != 1 {
		return DNSUpdateTSIGFileValues{}, errors.New("invalid BIND key file")
	}
	algorithm, err := canonicalTSIGAlgorithm(algorithmMatches[0][1])
	if err != nil {
		return DNSUpdateTSIGFileValues{}, err
	}
	secret := strings.TrimSpace(secretMatches[0][1])
	if err := validateTSIGSecret(secret); err != nil {
		return DNSUpdateTSIGFileValues{}, err
	}
	return DNSUpdateTSIGFileValues{Key: strings.TrimSpace(match[1]), Secret: secret, Algorithm: algorithm}, nil
}

func parseCertbotTSIGKey(contents string) (DNSUpdateTSIGFileValues, error) {
	known := map[string]string{}
	seen := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(contents))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "dns_rfc2136_server", "dns_rfc2136_name", "dns_rfc2136_secret", "dns_rfc2136_port", "dns_rfc2136_algorithm":
			if seen[key] {
				return DNSUpdateTSIGFileValues{}, errors.New("duplicate certbot key")
			}
			seen[key] = true
			known[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return DNSUpdateTSIGFileValues{}, errors.New("key file unreadable")
	}
	server := known["dns_rfc2136_server"]
	keyName := known["dns_rfc2136_name"]
	secret := known["dns_rfc2136_secret"]
	if server == "" || keyName == "" || secret == "" {
		return DNSUpdateTSIGFileValues{}, errors.New("required certbot key missing")
	}
	port := 53
	if portText := known["dns_rfc2136_port"]; portText != "" {
		parsed, err := strconv.Atoi(portText)
		if err != nil || parsed < 1 || parsed > 65535 {
			return DNSUpdateTSIGFileValues{}, errors.New("invalid nameserver port")
		}
		port = parsed
	}
	host := strings.Trim(server, "[]")
	if strings.TrimSpace(host) != host || strings.ContainsAny(host, " \t\r\n") || host == "" {
		return DNSUpdateTSIGFileValues{}, errors.New("invalid nameserver host")
	}
	nameserver := net.JoinHostPort(host, strconv.Itoa(port))
	if _, err := parseNameserver(nameserver); err != nil {
		return DNSUpdateTSIGFileValues{}, errors.New("invalid nameserver")
	}
	algorithmText, present := known["dns_rfc2136_algorithm"]
	if !present || algorithmText == "" {
		return DNSUpdateTSIGFileValues{}, errors.New("unsupported MD5 algorithm")
	}
	algorithm, err := canonicalTSIGAlgorithm(algorithmText)
	if err != nil {
		return DNSUpdateTSIGFileValues{}, err
	}
	if err := validateTSIGSecret(secret); err != nil {
		return DNSUpdateTSIGFileValues{}, err
	}
	return DNSUpdateTSIGFileValues{Key: keyName, Secret: secret, Algorithm: algorithm, Nameserver: nameserver}, nil
}

func canonicalTSIGAlgorithm(value string) (string, error) {
	algorithm := strings.ToLower(strings.TrimSpace(value))
	algorithm = strings.TrimSuffix(algorithm, ".")
	if algorithm == "hmac-md5" || algorithm == "hmac-md5.sig-alg.reg.int" {
		return "", errors.New("unsupported MD5 algorithm")
	}
	if !strings.HasSuffix(algorithm, "hmac-sha1") && !strings.HasSuffix(algorithm, "hmac-sha224") && !strings.HasSuffix(algorithm, "hmac-sha256") && !strings.HasSuffix(algorithm, "hmac-sha384") && !strings.HasSuffix(algorithm, "hmac-sha512") {
		return "", errors.New("unsupported TSIG algorithm")
	}
	if !strings.HasPrefix(algorithm, "hmac-") {
		return "", errors.New("unsupported TSIG algorithm")
	}
	return algorithm + ".", nil
}

func validateTSIGSecret(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("TSIG secret is empty")
	}
	decoded, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || len(decoded) == 0 {
		return errors.New("invalid TSIG secret encoding")
	}
	return nil
}

// DNSUpdateTSIGFileError returns an operator-safe error label for logs.
func DNSUpdateTSIGFileError(path string, err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("DNSUPDATE_TSIG_FILE %q: %s", path, err.Error())
}
