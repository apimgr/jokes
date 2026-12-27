package app

import (
	"context"
	"time"

	"github.com/apimgr/jokes/src/config"
	database "github.com/apimgr/jokes/src/server/store"
	updateclient "github.com/apimgr/jokes/src/update"
)

func newUpdateCheckState(configuration *config.ServerConfig, release *updateclient.Release, checkedAt time.Time) database.UpdateCheckState {
	latestVersion := effectiveVersion()
	if release != nil {
		latestVersion = release.TagName
	}
	return database.UpdateCheckState{
		Channel: configuration.Server.Update.Branch, CurrentVersion: effectiveVersion(),
		LatestVersion: latestVersion, Available: release != nil, CheckedAt: checkedAt.UTC(),
	}
}

func persistManualUpdateCheck(configuration *config.ServerConfig, release *updateclient.Release) error {
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := store.EnsureSchema(ctx); err != nil {
		return err
	}
	return store.SaveUpdateCheckState(ctx, newUpdateCheckState(configuration, release, time.Now()))
}

func persistedUpdateCheckStatus() (status, latest, checkedAt string, taskFailed bool) {
	status, latest, checkedAt = "unknown", "unknown", "never"
	configuration, err := config.LoadConfig()
	if err != nil {
		return status, latest, checkedAt, false
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		return status, latest, checkedAt, false
	}
	defer func() { _ = store.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	state, err := store.LoadUpdateCheckState(ctx)
	if err != nil {
		return status, latest, checkedAt, false
	}
	if state != nil {
		latest = state.LatestVersion
		checkedAt = state.CheckedAt.UTC().Format(time.RFC3339)
		age := time.Since(state.CheckedAt)
		if age >= 0 && age <= 48*time.Hour && state.CurrentVersion == effectiveVersion() {
			status = "current"
			if state.Available {
				status = "available"
			}
		}
	}
	tasks, err := store.LoadScheduler(ctx)
	if err == nil {
		for _, task := range tasks {
			if task.Name == "update_check" && task.Status == "failed" {
				taskFailed = true
				break
			}
		}
	}
	return status, latest, checkedAt, taskFailed
}
