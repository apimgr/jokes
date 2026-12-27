package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSecurityReportStatusTokenIsSingleUsePerUTCDate(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "security-reports.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	tokenHash := sha256.Sum256([]byte("researcher-token"))
	if err := store.CreateSecurityReport(context.Background(), SecurityReportInput{
		TrackingID:       "sec_0123456789abcdef",
		IDWindow:         10,
		Severity:         "high",
		Component:        "api",
		Body:             []byte("encrypted report"),
		Contact:          []byte("encrypted contact"),
		CreditPreference: "no",
		TokenHash:        hex.EncodeToString(tokenHash[:]),
	}); err != nil {
		t.Fatalf("CreateSecurityReport() error = %v", err)
	}
	day := time.Date(2026, 11, 24, 23, 30, 0, 0, time.UTC)
	status, err := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", "researcher-token", day)
	if err != nil {
		t.Fatalf("SecurityReportStatus() error = %v", err)
	}
	if status.TrackingID != "sec_0123456789abcdef" || status.Status != "received" || status.Severity != "high" {
		t.Fatalf("SecurityReportStatus() = %+v", status)
	}
	if _, err := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", "researcher-token", day.Add(time.Minute)); !errors.Is(err, ErrSecurityReportNotFound) {
		t.Fatalf("second same-day status use error = %v, want not found", err)
	}
	if _, err := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", "researcher-token", day.Add(2*time.Hour)); err != nil {
		t.Fatalf("next UTC date status use error = %v", err)
	}
}

func TestSecurityReportStatusHeadDoesNotConsumeDailyView(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "security-reports-head.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	tokenHash := sha256.Sum256([]byte("researcher-token"))
	if err := store.CreateSecurityReport(context.Background(), SecurityReportInput{
		TrackingID: "sec_0123456789abcdef", IDWindow: 10, Severity: "high", Component: "api",
		Body: []byte("encrypted report"), Contact: []byte("encrypted contact"), CreditPreference: "no",
		TokenHash: hex.EncodeToString(tokenHash[:]),
	}); err != nil {
		t.Fatalf("CreateSecurityReport() error = %v", err)
	}
	day := time.Date(2026, 11, 24, 23, 30, 0, 0, time.UTC)
	if _, err := store.SecurityReportStatusHead(context.Background(), "sec_0123456789abcdef", "researcher-token", day); err != nil {
		t.Fatalf("SecurityReportStatusHead() error = %v", err)
	}
	if _, err := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", "researcher-token", day); err != nil {
		t.Fatalf("GET after HEAD error = %v", err)
	}
	if _, err := store.SecurityReportStatusHead(context.Background(), "sec_0123456789abcdef", "researcher-token", day); !errors.Is(err, ErrSecurityReportNotFound) {
		t.Fatalf("HEAD after GET error = %v, want not found", err)
	}
}

func TestSecurityReportStatusPadsInvalidLinkFailures(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "security-status-timing.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	started := time.Now()
	_, err := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", "wrong-token", time.Now().UTC())
	if !errors.Is(err, ErrSecurityReportNotFound) {
		t.Fatalf("SecurityReportStatus() error = %v, want not found", err)
	}
	if elapsed := time.Since(started); elapsed < 100*time.Millisecond {
		t.Fatalf("invalid report status link failed in %s, want at least 100ms", elapsed)
	}
}

func TestCreateSecurityReportRejectsInvalidMetadata(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "invalid-security-report.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	err := store.CreateSecurityReport(context.Background(), SecurityReportInput{TrackingID: "sec_invalid"})
	if err == nil {
		t.Fatal("CreateSecurityReport() accepted incomplete report metadata")
	}
}

func TestDeleteClosedSecurityReportsUsesConfiguredCutoff(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "security-retention.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	ctx := context.Background()
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports (tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, closed_at) VALUES
			('sec_1111111111111111', 0, 'low', 'test', x'01', 'aes-256-gcm', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', '2025-01-01 00:00:00'),
			('sec_2222222222222222', 0, 'low', 'test', x'01', 'aes-256-gcm', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', NULL)`)
		return err
	}); err != nil {
		t.Fatalf("insert test reports: %v", err)
	}
	deleted, err := store.DeleteClosedSecurityReports(ctx, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteClosedSecurityReports() = %d, %v; want 1, nil", deleted, err)
	}
	var remaining int
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM security_reports`).Scan(&remaining)
	}); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining reports = %d, want 1", remaining)
	}
}

func TestSecurityReportOperatorWorkflowAndHallOfFame(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "security-workflow.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	tokenHash := sha256.Sum256([]byte("status-token"))
	if err := store.CreateSecurityReport(context.Background(), SecurityReportInput{
		TrackingID: "sec_abcdef0123456789", Severity: "high", Component: "api", Body: []byte("encrypted body"),
		Contact: []byte("encrypted contact"), CreditPreference: "anon", TokenHash: hex.EncodeToString(tokenHash[:]),
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := store.ListSecurityReports(context.Background(), "received")
	if err != nil || len(reports) != 1 || reports[0].TrackingID != "sec_abcdef0123456789" {
		t.Fatalf("ListSecurityReports() = %+v, %v", reports, err)
	}
	record, err := store.SecurityReportRecord(context.Background(), reports[0].TrackingID)
	if err != nil || string(record.BodyEncrypted) != "encrypted body" || string(record.ContactEncrypted) != "encrypted contact" {
		t.Fatalf("SecurityReportRecord() = %+v, %v", record, err)
	}
	status := "disclosed"
	comment := "The issue has been fixed."
	date := "2026-11-26"
	updated, err := store.UpdateSecurityReport(context.Background(), reports[0].TrackingID, SecurityReportUpdate{
		Status: &status, Comment: &comment, DisclosureDate: &date,
	}, time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC))
	if err != nil || updated.Status != "disclosed" || updated.ClosedAt == "" || updated.ResearcherComment != comment {
		t.Fatalf("UpdateSecurityReport() = %+v, %v", updated, err)
	}
	thanks, err := store.SecurityThanks(context.Background())
	if err != nil || len(thanks) != 1 || thanks[0].Credit != "Anonymous Researcher #1" {
		t.Fatalf("SecurityThanks() = %+v, %v", thanks, err)
	}
	backward := "triaged"
	if _, err := store.UpdateSecurityReport(context.Background(), reports[0].TrackingID, SecurityReportUpdate{Status: &backward}, time.Now()); !errors.Is(err, ErrInvalidSecurityReportTransition) {
		t.Fatalf("backward status transition error = %v", err)
	}
}
