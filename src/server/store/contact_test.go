package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestContactCaptchaChallengeIsConsumedOnceAndExpires(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "contact-captcha.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	if err := store.CreateContactCaptchaChallenge(context.Background(), "challenge1", "answer-hash", now.Add(time.Minute)); err != nil {
		t.Fatalf("CreateContactCaptchaChallenge() error = %v", err)
	}
	got, err := store.ConsumeContactCaptchaChallenge(context.Background(), "challenge1", now)
	if err != nil || got != "answer-hash" {
		t.Fatalf("ConsumeContactCaptchaChallenge() = %q, %v", got, err)
	}
	if _, err := store.ConsumeContactCaptchaChallenge(context.Background(), "challenge1", now); !errors.Is(err, ErrContactCaptchaNotFound) {
		t.Fatalf("second consume error = %v, want ErrContactCaptchaNotFound", err)
	}
	if err := store.CreateContactCaptchaChallenge(context.Background(), "expired", "answer-hash", now); err != nil {
		t.Fatalf("Create expired challenge: %v", err)
	}
	if _, err := store.ConsumeContactCaptchaChallenge(context.Background(), "expired", now); !errors.Is(err, ErrContactCaptchaNotFound) {
		t.Fatalf("expired challenge error = %v, want ErrContactCaptchaNotFound", err)
	}
}
