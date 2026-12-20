package paths

import (
	"errors"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var (
	ErrPathTraversal = errors.New("path traversal attempt detected")
	ErrInvalidPath   = errors.New("invalid path characters")
	ErrPathTooLong   = errors.New("path exceeds maximum length")
	validPathSegment = regexp.MustCompile(`^[a-z0-9_-]+$`)
	validFileSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// SafePath validates and normalizes a URL prefix or configured identifier.
func SafePath(input string) (string, error) {
	if err := validatePath(input); err != nil {
		return "", err
	}
	return normalizePath(input), nil
}

func normalizePath(input string) string {
	if input == "" {
		return ""
	}
	cleaned := strings.Trim(path.Clean(input), "/")
	if strings.Contains(cleaned, "..") {
		return ""
	}
	return cleaned
}

func validatePath(value string) error {
	if len(value) > 2048 {
		return ErrPathTooLong
	}
	if strings.Contains(value, "..") {
		return ErrPathTraversal
	}
	for _, segment := range strings.Split(strings.Trim(value, "/"), "/") {
		if segment == "" {
			continue
		}
		if len(segment) > 64 {
			return ErrPathTooLong
		}
		if segment == "." || segment == ".." {
			return ErrPathTraversal
		}
		if !validPathSegment.MatchString(segment) {
			return ErrInvalidPath
		}
	}
	return nil
}

// SafeResourcePath validates a relative file or resource path without rewriting
// its case or filename extensions.
func SafeResourcePath(input string) (string, error) {
	if len(input) > 2048 || strings.Contains(input, "\\") {
		return "", ErrPathTraversal
	}
	segments := make([]string, 0)
	for _, segment := range strings.Split(strings.Trim(input, "/"), "/") {
		if segment == "" {
			continue
		}
		if len(segment) > 255 || !validFileSegment.MatchString(segment) {
			return "", ErrInvalidPath
		}
		segments = append(segments, segment)
	}
	if len(segments) == 0 {
		return "", ErrInvalidPath
	}
	return strings.Join(segments, "/"), nil
}

// SafeDirPath validates a filesystem directory override and preserves absolute paths.
func SafeDirPath(input string) (string, error) {
	if input == "" {
		return "", ErrInvalidPath
	}
	for _, character := range input {
		if unicode.IsControl(character) {
			return "", ErrInvalidPath
		}
	}
	for _, segment := range strings.Split(filepath.ToSlash(input), "/") {
		if segment == ".." {
			return "", ErrPathTraversal
		}
	}
	return filepath.Clean(input), nil
}

// SafeFilePath joins a validated resource path to baseDir and verifies the
// resulting absolute path remains below the base directory.
func SafeFilePath(baseDir, userPath string) (string, error) {
	safe, err := SafeResourcePath(userPath)
	if err != nil {
		return "", err
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(filepath.Join(absBase, filepath.FromSlash(safe)))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return "", err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", ErrPathTraversal
	}
	return absTarget, nil
}
