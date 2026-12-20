package config

import (
	"log/slog"
	"sync"

	"github.com/apimgr/jokes/src/common/boolparse"
)

var invalidBooleanWarnings sync.Map

// ParseBool parses the supported human-readable boolean values.
func ParseBool(value string, defaultValue bool) (bool, error) {
	return boolparse.Parse(value, defaultValue)
}

// ParseBoolOrDefault keeps invalid configuration values from preventing startup.
func ParseBoolOrDefault(name, value string, defaultValue bool) bool {
	parsed, err := ParseBool(value, defaultValue)
	if err == nil {
		return parsed
	}
	if _, alreadyWarned := invalidBooleanWarnings.LoadOrStore(name, struct{}{}); !alreadyWarned {
		slog.Warn("invalid boolean, using default", "setting", name, "value", value, "default", defaultValue)
	}
	return defaultValue
}

// IsTruthy reports whether value is one of the supported truthy values.
func IsTruthy(value string) bool {
	return boolparse.IsTruthy(value)
}
