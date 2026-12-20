// Package version resolves linker-provided build metadata consistently across binaries.
package version

import (
	"strconv"
	"strings"
	"time"
)

// Effective returns the explicit version, commit fallback, or supplied development fallback.
func Effective(value, commit, fallback string) string {
	value = strings.TrimSpace(value)
	if value != "" && value != "devel" {
		return value
	}
	commit = Commit(commit)
	if commit != "N/A" {
		return commit
	}
	if strings.TrimSpace(fallback) != "" {
		return strings.TrimSpace(fallback)
	}
	return "dev"
}

// Commit returns a normalized linker commit value.
func Commit(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "N/A"
	}
	return value
}

// BuildDate resolves a Unix build epoch, falling back to the linker date or N/A.
func BuildDate(value, epoch string) string {
	seconds, err := strconv.ParseInt(strings.TrimSpace(epoch), 10, 64)
	if err == nil && seconds > 0 {
		return time.Unix(seconds, 0).UTC().Format(time.RFC3339)
	}
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return "N/A"
}
