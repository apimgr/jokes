// Package format provides shared locale-aware human-readable values.
package format

import (
	"math"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
)

// Count formats an integer with the requested locale's grouping separators.
func Count(value int64, language string) string {
	return i18n.FormatInteger(value, language)
}

// Duration formats a duration with at most two largest-fitting units.
func Duration(value time.Duration, language string) string {
	seconds := int64(value / time.Second)
	if seconds < 0 {
		seconds = 0
	}
	if seconds >= 86400 {
		days, remainder := seconds/86400, seconds%86400
		parts := []string{durationUnit(days, "days", language)}
		if hours := remainder / 3600; hours > 0 {
			parts = append(parts, durationUnit(hours, "hours", language))
		}
		return strings.Join(parts, " ")
	}
	if seconds >= 3600 {
		hours, remainder := seconds/3600, seconds%3600
		parts := []string{durationUnit(hours, "hours", language)}
		if minutes := remainder / 60; minutes > 0 {
			parts = append(parts, durationUnit(minutes, "minutes", language))
		}
		return strings.Join(parts, " ")
	}
	if seconds >= 60 {
		minutes, remainder := seconds/60, seconds%60
		parts := []string{durationUnit(minutes, "minutes", language)}
		if remainder > 0 {
			parts = append(parts, durationUnit(remainder, "seconds", language))
		}
		return strings.Join(parts, " ")
	}
	return durationUnit(seconds, "seconds", language)
}

func durationUnit(value int64, unit, language string) string {
	return i18n.TranslatePlural(language, "plurals.duration."+unit, int(value))
}

// Size formats a byte count with 1024-based full unit names and one decimal place.
func Size(value int64, language string) string {
	if value < 0 {
		value = 0
	}
	units := []struct {
		name  string
		value float64
	}{
		{name: "bytes", value: 1},
		{name: "kilobytes", value: 1024},
		{name: "megabytes", value: 1024 * 1024},
		{name: "gigabytes", value: 1024 * 1024 * 1024},
		{name: "terabytes", value: 1024 * 1024 * 1024 * 1024},
	}
	unitIndex := 0
	amount := float64(value)
	for unitIndex+1 < len(units) && amount >= units[unitIndex+1].value {
		unitIndex++
	}
	amount /= units[unitIndex].value
	if unitIndex == 0 {
		return sizeUnit(amount, units[unitIndex].name, language)
	}
	rounded := math.Round(amount*10) / 10
	if rounded >= 1024 && unitIndex+1 < len(units) {
		unitIndex++
		amount = float64(value) / units[unitIndex].value
		rounded = math.Round(amount*10) / 10
	}
	formatted := i18n.FormatNumber(rounded, language)
	return i18n.TranslatePluralNumber(language, "plurals.size."+units[unitIndex].name, rounded, formatted)
}

func sizeUnit(value float64, unit, language string) string {
	return i18n.TranslatePluralNumber(language, "plurals.size."+unit, value, i18n.FormatInteger(int64(value), language))
}
