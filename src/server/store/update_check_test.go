package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateCheckStatePersistsOnlySuccessfulResult(t *testing.T) {
	ctx := context.Background()
	database := openTestStore(t, filepath.Join(databaseTestDir(t), "update-check.db"))
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	checkedAt := time.Date(2026, time.December, 24, 13, 0, 0, 0, time.FixedZone("offset", -5*60*60))
	first := UpdateCheckState{Channel: "stable", CurrentVersion: "1.0.0", LatestVersion: "1.1.0", Available: true, CheckedAt: checkedAt}
	if err := database.SaveUpdateCheckState(ctx, first); err != nil {
		t.Fatalf("SaveUpdateCheckState() error = %v", err)
	}
	state, err := database.LoadUpdateCheckState(ctx)
	if err != nil || state == nil || state.Channel != first.Channel || state.CurrentVersion != first.CurrentVersion || state.LatestVersion != first.LatestVersion || !state.Available || !state.CheckedAt.Equal(checkedAt.UTC()) || state.CheckedAt.Location() != time.UTC {
		t.Fatalf("LoadUpdateCheckState() = %+v, %v; want %+v in UTC", state, err, first)
	}
	if err := database.SaveUpdateCheckState(ctx, UpdateCheckState{}); err == nil {
		t.Fatal("SaveUpdateCheckState() accepted incomplete state")
	}
	state, err = database.LoadUpdateCheckState(ctx)
	if err != nil || state == nil || state.LatestVersion != first.LatestVersion {
		t.Fatalf("failed check replaced last successful state: %+v, %v", state, err)
	}
}
