package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	database "github.com/apimgr/jokes/src/server/store"
)

func TestNotifySSLExpirySendsDeduplicatedUrgentNotices(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().UTC().Add(7*24*time.Hour - time.Minute)
	notifications := 0
	callback := func(event, subject, body, severity string, details map[string]any) {
		notifications++
		if event != "ssl.expiring" || severity != "warning" || details["expires_in"] != "7" {
			t.Errorf("expiry notification = %q %q %#v", event, severity, details)
		}
		if details["expiry_date"] != expiry.Format(time.RFC3339) {
			t.Errorf("expiry_date = %#v, want %q", details["expiry_date"], expiry.Format(time.RFC3339))
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := notifySSLExpiry(store, expiry, "jokes.example", callback); err != nil {
			t.Fatalf("notifySSLExpiry() error = %v", err)
		}
	}
	if notifications != 1 {
		t.Fatalf("urgent expiry notices = %d, want one", notifications)
	}
	if err := notifySSLExpiry(store, expiry.Add(365*24*time.Hour), "jokes.example", callback); err != nil {
		t.Fatalf("notifySSLExpiry() for renewed certificate error = %v", err)
	}
	if notifications != 1 {
		t.Fatalf("renewed certificate sent an unexpected notice; notices = %d", notifications)
	}
}

func TestNotifySSLExpiryKeepsEarlyWarningsLogOnly(t *testing.T) {
	for _, days := range []int{30, 14, 10} {
		notifications := 0
		err := notifySSLExpiry(nil, time.Now().UTC().Add(time.Duration(days)*24*time.Hour), "jokes.example", func(string, string, string, string, map[string]any) {
			notifications++
		})
		if err != nil {
			t.Fatalf("notifySSLExpiry(%d days) error = %v", days, err)
		}
		if notifications != 0 {
			t.Errorf("%d-day expiry generated %d email events, want log-only or no notice", days, notifications)
		}
	}
}
