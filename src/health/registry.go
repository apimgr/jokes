// Package health stores the cached checks used by the public health response.
package health

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

type Check func() string

type Registration struct {
	Key      string
	Kind     string
	Critical bool
	Check    Check
}

type HealthCheckResult struct {
	Key      string
	Kind     string
	Critical bool
	Status   string
}

var (
	keyPattern    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	registryMutex sync.RWMutex
	registry      = make(map[string]Registration)
	registryOrder []string
)

// Register adds a cached health check or replaces its callback without
// changing its position in the response order.
func Register(key string, critical bool, check Check) error {
	if !keyPattern.MatchString(key) {
		return fmt.Errorf("invalid health check key %q", key)
	}
	if check == nil {
		return fmt.Errorf("health check %q has no callback", key)
	}
	registryMutex.Lock()
	defer registryMutex.Unlock()
	if _, exists := registry[key]; !exists {
		registryOrder = append(registryOrder, key)
	}
	registry[key] = Registration{Key: key, Kind: kindForKey(key), Critical: critical, Check: check}
	return nil
}

// KindFor returns the kind declared by a registered check key.
func KindFor(key string) string {
	registryMutex.RLock()
	defer registryMutex.RUnlock()
	return registry[key].Kind
}

func kindForKey(key string) string {
	kind, _, found := strings.Cut(key, "_")
	if !found {
		return ""
	}
	return kind
}

// Unregister removes a disabled or unloaded health check.
func Unregister(key string) {
	registryMutex.Lock()
	defer registryMutex.Unlock()
	if _, exists := registry[key]; !exists {
		return
	}
	delete(registry, key)
	for index, registered := range registryOrder {
		if registered == key {
			registryOrder = append(registryOrder[:index], registryOrder[index+1:]...)
			break
		}
	}
}

// Registrations returns an ordered copy suitable for restoring process state
// around tests or replacing one feature's registered checks.
func Registrations() []Registration {
	registryMutex.RLock()
	defer registryMutex.RUnlock()
	result := make([]Registration, 0, len(registryOrder))
	for _, key := range registryOrder {
		if registration, exists := registry[key]; exists {
			result = append(result, registration)
		}
	}
	return result
}

// Replace atomically replaces the registered checks in the provided order.
func Replace(registrations []Registration) error {
	registryMutex.Lock()
	defer registryMutex.Unlock()
	next := make(map[string]Registration, len(registrations))
	order := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		if !keyPattern.MatchString(registration.Key) || registration.Check == nil {
			return fmt.Errorf("invalid health check registration %q", registration.Key)
		}
		registration.Kind = kindForKey(registration.Key)
		if _, exists := next[registration.Key]; exists {
			return fmt.Errorf("duplicate health check registration %q", registration.Key)
		}
		next[registration.Key] = registration
		order = append(order, registration.Key)
	}
	registry, registryOrder = next, order
	return nil
}

// Snapshot evaluates the registered cached checks in registration order.
// A panicking or invalid callback degrades to the public-safe "error" value.
func Snapshot() []HealthCheckResult {
	registrations := Registrations()
	results := make([]HealthCheckResult, 0, len(registrations))
	for _, registration := range registrations {
		status := evaluate(registration.Check)
		results = append(results, HealthCheckResult{Key: registration.Key, Kind: registration.Kind, Critical: registration.Critical, Status: status})
	}
	return results
}

func evaluate(check Check) (status string) {
	status = "error"
	defer func() {
		if recover() != nil {
			status = "error"
		}
	}()
	switch result := check(); result {
	case "ok", "degraded", "error":
		return result
	default:
		return "error"
	}
}
