package units

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type DurationUnit string

const (
	Second DurationUnit = "s"
	Minute DurationUnit = "m"
	Hour   DurationUnit = "h"
	Day    DurationUnit = "d"
	Week   DurationUnit = "w"
	Month  DurationUnit = "mo"
	Year   DurationUnit = "y"
)

type SizeUnit string

const (
	Byte     SizeUnit = "b"
	Kilobyte SizeUnit = "kb"
	Megabyte SizeUnit = "mb"
	Gigabyte SizeUnit = "gb"
	Terabyte SizeUnit = "tb"
)

var wholeUnitPattern = regexp.MustCompile(`(?i)^([0-9]+)\s*([a-z]*)$`)
var sizeLikePattern = regexp.MustCompile(`(?i)^[+-]?[0-9]`)

// ParseDuration reads one whole number and one documented duration unit.
func ParseDuration(value string, bareUnit DurationUnit) (time.Duration, error) {
	count, unit, err := parseWholeUnit(value)
	if err != nil {
		return 0, err
	}
	if unit == "" {
		unit = string(bareUnit)
	}
	var multiplier int64
	switch unit {
	case "s":
		multiplier = int64(time.Second)
	case "m", "min":
		multiplier = int64(time.Minute)
	case "h":
		multiplier = int64(time.Hour)
	case "d":
		multiplier = int64(24 * time.Hour)
	case "w":
		multiplier = int64(7 * 24 * time.Hour)
	case "mo", "month":
		multiplier = int64(30 * 24 * time.Hour)
	case "y":
		multiplier = int64(365 * 24 * time.Hour)
	default:
		return 0, errors.New("duration unit is not supported")
	}
	if count > math.MaxInt64/multiplier {
		return 0, errors.New("duration is out of range")
	}
	return time.Duration(count * multiplier), nil
}

// ParseSize reads one whole number and one documented decimal size unit.
func ParseSize(value string, bareUnit SizeUnit) (int64, error) {
	count, unit, err := parseWholeUnit(value)
	if err != nil {
		return 0, err
	}
	if unit == "" {
		unit = string(bareUnit)
	}
	var multiplier int64
	switch unit {
	case "b":
		multiplier = 1
	case "k", "kb":
		multiplier = 1000
	case "m", "mb":
		multiplier = 1000 * 1000
	case "g", "gb":
		multiplier = 1000 * 1000 * 1000
	case "t", "tb":
		multiplier = 1000 * 1000 * 1000 * 1000
	default:
		return 0, errors.New("size unit is not supported")
	}
	if count > math.MaxInt64/multiplier {
		return 0, errors.New("size is out of range")
	}
	return count * multiplier, nil
}

// LooksLikeSize reports whether a value starts like a numeric size, allowing
// policy parsers to distinguish an unsupported size from another token.
func LooksLikeSize(value string) bool {
	return sizeLikePattern.MatchString(strings.TrimSpace(value))
}

func parseWholeUnit(value string) (int64, string, error) {
	match := wholeUnitPattern.FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 3 {
		return 0, "", errors.New("value must be a whole number followed by one unit")
	}
	count, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, "", errors.New("value is out of range")
	}
	return count, strings.ToLower(match[2]), nil
}
