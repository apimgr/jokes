package app

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/server/store"
)

func TestDatabaseOutageNotificationThresholdRepeatAndRecovery(t *testing.T) {
	state := &databaseOutageState{}
	started := time.Date(2026, time.November, 27, 12, 0, 0, 0, time.UTC)
	for attempt := 1; attempt < 3; attempt++ {
		shouldNotify, since := state.recordFailure(started.Add(time.Duration(attempt-1)*time.Minute), 3, 24*time.Hour)
		if shouldNotify || !since.Equal(started) {
			t.Fatalf("failure %d: shouldNotify=%t since=%s", attempt, shouldNotify, since)
		}
	}
	shouldNotify, since := state.recordFailure(started.Add(2*time.Minute), 3, 24*time.Hour)
	if !shouldNotify || !since.Equal(started) {
		t.Fatalf("threshold failure: shouldNotify=%t since=%s", shouldNotify, since)
	}
	if shouldNotify, _ := state.recordFailure(started.Add(23*time.Hour), 3, 24*time.Hour); shouldNotify {
		t.Fatal("database outage notified again before repeat interval")
	}
	if shouldNotify, since := state.recordFailure(started.Add(26*time.Hour+time.Minute), 3, 24*time.Hour); !shouldNotify || !since.Equal(started) {
		t.Fatalf("repeat notification: shouldNotify=%t since=%s", shouldNotify, since)
	}
	if recovered, since := state.recover(); !recovered || !since.Equal(started) {
		t.Fatalf("recovery: recovered=%t since=%s", recovered, since)
	}
	if recovered, _ := state.recover(); recovered {
		t.Fatal("database recovery was reported more than once")
	}
	if shouldNotify, since := state.recordFailure(started.Add(27*time.Hour), 3, 24*time.Hour); shouldNotify || !since.Equal(started.Add(27*time.Hour)) {
		t.Fatalf("post-recovery failure: shouldNotify=%t since=%s", shouldNotify, since)
	}
}

func TestDatabaseNotificationRepeatUsesConfiguredInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "configured", value: "2h", want: 2 * time.Hour},
		{name: "default", value: "", want: 24 * time.Hour},
		{name: "invalid", value: "soon", want: 24 * time.Hour},
		{name: "non-positive", value: "0s", want: 24 * time.Hour},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := databaseNotificationRepeat(test.value); got != test.want {
				t.Errorf("databaseNotificationRepeat(%q) = %s, want %s", test.value, got, test.want)
			}
		})
	}
}

func TestDatabaseNotificationErrorRedactsConnectionCredentials(t *testing.T) {
	message := sanitizeDatabaseNotificationError("connect libsql://alice:password123@db.example/db?authToken=querysecret failed token=tokensecret password=passsecret\nprivate")
	for _, secret := range []string{"password123", "querysecret", "tokensecret", "passsecret", "\n"} {
		if strings.Contains(message, secret) {
			t.Errorf("database error retained %q: %q", secret, message)
		}
	}
	if !strings.Contains(message, "[redacted]") {
		t.Fatalf("redacted database error has no marker: %q", message)
	}
}

func TestDatabaseProbeChecksSQLiteHandles(t *testing.T) {
	stateStore, err := store.OpenSQLite(filepath.Join(t.TempDir(), "probe.db"), store.PoolConfig{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if err := probeDatabaseHandles(stateStore); err != nil {
		t.Fatalf("probeDatabaseHandles() error = %v", err)
	}
}
