package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/metrics"
	database "github.com/apimgr/jokes/src/server/store"
)

const (
	databaseProbeTimeout = 2 * time.Second
	databaseErrorLimit   = 512
)

var (
	databaseURLPattern        = regexp.MustCompile(`(?i)\b(?:libsql|https?)://[^\s"'<>]+`)
	databaseCredentialPattern = regexp.MustCompile(`(?i)\b(password|passwd|token|api[_-]?key|secret|authorization)(\s*[=:]\s*)("[^"]*"|'[^']*'|[^,\s;&]+)`)
)

type databaseOutageState struct {
	mu           sync.Mutex
	failures     int
	since        time.Time
	lastNotified time.Time
}

func (state *databaseOutageState) recordFailure(now time.Time, threshold int, repeat time.Duration) (bool, time.Time) {
	if state == nil {
		return false, time.Time{}
	}
	if threshold < 1 {
		threshold = 3
	}
	if repeat <= 0 {
		repeat = 24 * time.Hour
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.failures == 0 {
		state.since = now.UTC()
	}
	state.failures++
	if state.failures < threshold || !state.lastNotified.IsZero() && now.Sub(state.lastNotified) < repeat {
		return false, state.since
	}
	state.lastNotified = now.UTC()
	return true, state.since
}

func (state *databaseOutageState) recover() (bool, time.Time) {
	if state == nil {
		return false, time.Time{}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.failures == 0 {
		return false, time.Time{}
	}
	since := state.since
	state.failures = 0
	state.since = time.Time{}
	state.lastNotified = time.Time{}
	return true, since
}

func probeDatabaseHandles(store *database.Store) error {
	if store == nil {
		return errors.New("database store is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), databaseProbeTimeout)
	writeErr := store.Write(ctx, func(tx *sql.Tx) error {
		var result int
		return tx.QueryRowContext(ctx, "SELECT 1").Scan(&result)
	})
	cancel()
	if writeErr != nil {
		return fmt.Errorf("database write handle probe failed: %w", writeErr)
	}
	ctx, cancel = context.WithTimeout(context.Background(), databaseProbeTimeout)
	readErr := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		var result int
		return db.QueryRowContext(ctx, "SELECT 1").Scan(&result)
	})
	cancel()
	if readErr != nil {
		return fmt.Errorf("database read handle probe failed: %w", readErr)
	}
	return nil
}

func databaseNotificationRepeat(value string) time.Duration {
	repeat, err := units.ParseDuration(value, "")
	if err != nil || repeat <= 0 {
		return 24 * time.Hour
	}
	return repeat
}

func recordDatabaseProbeFailure(state *databaseOutageState, configuration *config.ServerConfig, err error) {
	if err == nil {
		return
	}
	notification := config.DatabaseErrorConfig{Enabled: true, Failures: 3, Repeat: "24h"}
	if configuration != nil {
		configured := configuration.Server.Notifications.DatabaseError
		if configured.Failures > 0 {
			notification.Failures = configured.Failures
		}
		if strings.TrimSpace(configured.Repeat) != "" {
			notification.Repeat = configured.Repeat
		}
		notification.Enabled = configured.Enabled
	}
	if !notification.Enabled {
		state.recover()
		return
	}
	repeat := databaseNotificationRepeat(notification.Repeat)
	message := sanitizeDatabaseNotificationError(err.Error())
	shouldNotify, since := state.recordFailure(time.Now().UTC(), notification.Failures, repeat)
	if !shouldNotify {
		return
	}
	log.Printf("ERROR database.connection_failed failures=%d since=%s error=%q", notification.Failures, since.Format(time.RFC3339), metrics.SanitizeLogMessage(message))
	notifyOperatorEventWithDetails("database.error", "Database connection problem", message, "critical", map[string]any{
		"error": message,
		"since": since.Format(time.RFC3339),
	})
}

func recordDatabaseProbeRecovery(state *databaseOutageState) {
	recovered, since := state.recover()
	if recovered {
		log.Printf("INFO database.connection_recovered since=%s", since.Format(time.RFC3339))
	}
}

func sanitizeDatabaseNotificationError(value string) string {
	value = databaseURLPattern.ReplaceAllStringFunc(value, func(candidate string) string {
		parsed, err := url.Parse(candidate)
		if err != nil {
			return "[database URL redacted]"
		}
		parsed.User = nil
		if parsed.RawQuery != "" {
			parsed.RawQuery = "[redacted]"
		}
		return parsed.String()
	})
	value = databaseCredentialPattern.ReplaceAllString(value, "$1$2[redacted]")
	value = strings.Map(func(character rune) rune {
		if character < 0x20 || character == 0x7f {
			return ' '
		}
		return character
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	if runes := []rune(value); len(runes) > databaseErrorLimit {
		value = string(runes[:databaseErrorLimit])
	}
	if strings.TrimSpace(value) == "" {
		return "database probe failed"
	}
	return value
}
