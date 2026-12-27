package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

var ErrSecurityReportNotFound = errors.New("security report not found")

var ErrInvalidSecurityReportTransition = errors.New("invalid security report transition")

type SecurityReportMetadata struct {
	TrackingID        string
	Status            string
	Severity          string
	Component         string
	ResearcherComment string
	DisclosureDate    string
	CreatedAt         string
	UpdatedAt         string
	ClosedAt          string
}

type SecurityReportRecord struct {
	SecurityReportMetadata
	BodyEncrypted    []byte
	BodyAlgorithm    string
	ContactEncrypted []byte
	CreditPreference string
	CreditName       string
}

type SecurityReportUpdate struct {
	Status         *string
	Severity       *string
	Comment        *string
	DisclosureDate *string
}

var securityReportStatusOrder = map[string]int{
	"received": 0, "triaged": 1, "confirmed": 2, "patching": 3, "disclosed": 4, "wont_fix": 5,
}

// SecurityReportInput contains encrypted report payloads and their public triage metadata.
type SecurityReportInput struct {
	TrackingID       string
	IDWindow         int64
	Severity         string
	Component        string
	Body             []byte
	BodyAlgorithm    string
	Contact          []byte
	CreditPreference string
	CreditName       *string
	CVERequested     bool
	TokenHash        string
}

// SecurityReportStatus contains only the non-sensitive fields visible to a reporter.
type SecurityReportStatus struct {
	TrackingID        string
	Status            string
	Severity          string
	ResearcherComment string
	DisclosureDate    string
	UpdatedAt         time.Time
}

// SecurityThanksEntry is a public, consented security-report acknowledgment.
type SecurityThanksEntry struct {
	Credit      string
	Severity    string
	DisclosedOn string
}

// CreateSecurityReport stores a report whose body and contact fields are already encrypted.
func (s *Store) CreateSecurityReport(ctx context.Context, report SecurityReportInput) error {
	if report.BodyAlgorithm == "" {
		report.BodyAlgorithm = "aes-256-gcm"
	}
	if report.TrackingID == "" || report.IDWindow < 0 || len(report.Body) == 0 || len(report.Contact) == 0 || len(report.TokenHash) != 64 {
		return errors.New("invalid security report")
	}
	if len(report.TrackingID) != 20 || report.TrackingID[:4] != "sec_" {
		return errors.New("invalid security report tracking ID")
	}
	if _, err := hex.DecodeString(report.TrackingID[4:]); err != nil {
		return errors.New("invalid security report tracking ID")
	}
	if _, err := hex.DecodeString(report.TokenHash); err != nil {
		return errors.New("invalid security report token hash")
	}
	if report.Severity != "critical" && report.Severity != "high" && report.Severity != "medium" && report.Severity != "low" && report.Severity != "informational" {
		return errors.New("invalid security report severity")
	}
	if utf8.RuneCountInString(report.Component) == 0 || utf8.RuneCountInString(report.Component) > 255 {
		return errors.New("invalid security report component")
	}
	if report.CreditPreference != "name" && report.CreditPreference != "handle" && report.CreditPreference != "anon" && report.CreditPreference != "no" {
		return errors.New("invalid security report credit preference")
	}
	if report.BodyAlgorithm != "aes-256-gcm" && report.BodyAlgorithm != "pgp" {
		return errors.New("invalid security report body encryption algorithm")
	}
	if (report.CreditPreference == "name" || report.CreditPreference == "handle") && (report.CreditName == nil || *report.CreditName == "") {
		return errors.New("security report credit name is required")
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports
			(tracking_id, id_window, severity, component, body_enc, body_alg, contact_enc, credit_pref, credit_name, cve_requested, token_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			report.TrackingID, report.IDWindow, report.Severity, report.Component, report.Body, report.BodyAlgorithm, report.Contact,
			report.CreditPreference, report.CreditName, report.CVERequested, report.TokenHash)
		return err
	})
}

// DeleteClosedSecurityReports removes reports that have been closed past the configured cutoff.
func (s *Store) DeleteClosedSecurityReports(ctx context.Context, cutoff time.Time) (int64, error) {
	var deleted int64
	err := s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM security_reports WHERE closed_at IS NOT NULL AND closed_at <= ?`, cutoff.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		deleted, err = result.RowsAffected()
		return err
	})
	return deleted, err
}

// ListSecurityReports returns metadata only and never reads encrypted content.
func (s *Store) ListSecurityReports(ctx context.Context, status string) ([]SecurityReportMetadata, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "" {
		if _, ok := securityReportStatusOrder[status]; !ok {
			return nil, fmt.Errorf("invalid security report status")
		}
	}
	reports := make([]SecurityReportMetadata, 0)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		query := `SELECT tracking_id, status, severity, component, researcher_comment, COALESCE(disclosure_date,''), created_at, updated_at, COALESCE(closed_at,'') FROM security_reports`
		args := []any{}
		if status != "" {
			query += ` WHERE status = ?`
			args = append(args, status)
		}
		query += ` ORDER BY created_at DESC, tracking_id DESC`
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var report SecurityReportMetadata
			if err := rows.Scan(&report.TrackingID, &report.Status, &report.Severity, &report.Component, &report.ResearcherComment,
				&report.DisclosureDate, &report.CreatedAt, &report.UpdatedAt, &report.ClosedAt); err != nil {
				return err
			}
			reports = append(reports, report)
		}
		return rows.Err()
	})
	return reports, err
}

// SecurityReportRecord returns one report's metadata and encrypted payloads.
func (s *Store) SecurityReportRecord(ctx context.Context, trackingID string) (SecurityReportRecord, error) {
	var report SecurityReportRecord
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT tracking_id, status, severity, component, researcher_comment,
			COALESCE(disclosure_date,''), created_at, updated_at, COALESCE(closed_at,''), body_enc, body_alg,
			COALESCE(contact_enc, x''), credit_pref, COALESCE(credit_name,'') FROM security_reports WHERE tracking_id = ?`, trackingID).
			Scan(&report.TrackingID, &report.Status, &report.Severity, &report.Component, &report.ResearcherComment,
				&report.DisclosureDate, &report.CreatedAt, &report.UpdatedAt, &report.ClosedAt, &report.BodyEncrypted,
				&report.BodyAlgorithm, &report.ContactEncrypted, &report.CreditPreference, &report.CreditName)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityReportRecord{}, ErrSecurityReportNotFound
	}
	return report, err
}

// UpdateSecurityReport advances a report's workflow without exposing its body.
func (s *Store) UpdateSecurityReport(ctx context.Context, trackingID string, update SecurityReportUpdate, now time.Time) (SecurityReportMetadata, error) {
	var report SecurityReportMetadata
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var oldStatus, severity, component, comment, disclosure, created, updated, closed string
		if err := tx.QueryRowContext(ctx, `SELECT status, severity, component, researcher_comment, COALESCE(disclosure_date,''), created_at, updated_at, COALESCE(closed_at,'') FROM security_reports WHERE tracking_id = ?`, trackingID).
			Scan(&oldStatus, &severity, &component, &comment, &disclosure, &created, &updated, &closed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSecurityReportNotFound
			}
			return err
		}
		newStatus := oldStatus
		if update.Status != nil {
			newStatus = strings.ToLower(strings.TrimSpace(*update.Status))
			newOrder, valid := securityReportStatusOrder[newStatus]
			oldOrder := securityReportStatusOrder[oldStatus]
			if !valid || newStatus != "wont_fix" && newOrder < oldOrder || (oldStatus == "wont_fix" || oldStatus == "disclosed") && newStatus != oldStatus {
				return ErrInvalidSecurityReportTransition
			}
		}
		if update.Severity != nil {
			severity = strings.ToLower(strings.TrimSpace(*update.Severity))
			if severity != "critical" && severity != "high" && severity != "medium" && severity != "low" && severity != "informational" {
				return fmt.Errorf("invalid security report severity")
			}
		}
		if update.Comment != nil {
			comment = *update.Comment
			if len([]rune(comment)) > 2000 {
				return fmt.Errorf("researcher comment exceeds 2000 characters")
			}
		}
		if update.DisclosureDate != nil {
			disclosure = strings.TrimSpace(*update.DisclosureDate)
			if disclosure != "" {
				if _, err := time.Parse("2006-01-02", disclosure); err != nil {
					return fmt.Errorf("disclosure date must use YYYY-MM-DD")
				}
			}
		}
		updated = now.UTC().Format("2006-01-02 15:04:05")
		if newStatus == "disclosed" || newStatus == "wont_fix" {
			closed = updated
		}
		var closedValue any
		if closed != "" {
			closedValue = closed
		}
		var disclosureValue any
		if disclosure != "" {
			disclosureValue = disclosure
		}
		if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET status=?, severity=?, researcher_comment=?, disclosure_date=?, updated_at=?, closed_at=? WHERE tracking_id=?`,
			newStatus, severity, comment, disclosureValue, updated, closedValue, trackingID); err != nil {
			return err
		}
		if newStatus == "disclosed" {
			var creditPref, creditName string
			if err := tx.QueryRowContext(ctx, `SELECT credit_pref, COALESCE(credit_name,'') FROM security_reports WHERE tracking_id=?`, trackingID).Scan(&creditPref, &creditName); err != nil {
				return err
			}
			if creditPref != "no" {
				if creditPref == "anon" {
					var count int
					if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM security_thanks WHERE credit LIKE 'Anonymous Researcher #%'`).Scan(&count); err != nil {
						return err
					}
					creditName = fmt.Sprintf("Anonymous Researcher #%d", count+1)
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES(?, ?, ?, ?) ON CONFLICT(tracking_id) DO NOTHING`, trackingID, creditName, severity, now.UTC().Format("2006-01-02"))
				if err != nil {
					return err
				}
			}
		}
		report = SecurityReportMetadata{
			TrackingID: trackingID, Status: newStatus, Severity: severity, Component: component,
			ResearcherComment: comment, DisclosureDate: disclosure, CreatedAt: created, UpdatedAt: updated, ClosedAt: closed,
		}
		return nil
	})
	return report, err
}

// SecurityReportStatus validates a status token, enforces one use per UTC date, and returns public status fields.
func (s *Store) SecurityReportStatus(ctx context.Context, trackingID, rawToken string, now time.Time) (SecurityReportStatus, error) {
	return s.securityReportStatus(ctx, trackingID, rawToken, now, true)
}

// SecurityReportStatusHead validates a status link without consuming its daily view.
func (s *Store) SecurityReportStatusHead(ctx context.Context, trackingID, rawToken string, now time.Time) (SecurityReportStatus, error) {
	return s.securityReportStatus(ctx, trackingID, rawToken, now, false)
}

func (s *Store) securityReportStatus(ctx context.Context, trackingID, rawToken string, now time.Time, consume bool) (SecurityReportStatus, error) {
	started := time.Now()
	var result SecurityReportStatus
	if trackingID == "" || rawToken == "" {
		padSecurityReportAuthFailure(started)
		return result, ErrSecurityReportNotFound
	}
	provided := sha256.Sum256([]byte(rawToken))
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var stored, status, severity, comment, disclosure, updated string
		var lastUsed, closed sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT token_hash, status, severity, researcher_comment, COALESCE(disclosure_date, ''), updated_at, token_last_used, closed_at
			FROM security_reports WHERE tracking_id = ?`, trackingID).Scan(&stored, &status, &severity, &comment, &disclosure, &updated, &lastUsed, &closed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSecurityReportNotFound
			}
			return err
		}
		storedHash, decodeErr := hex.DecodeString(stored)
		if decodeErr != nil || subtle.ConstantTimeCompare(storedHash, provided[:]) != 1 {
			return ErrSecurityReportNotFound
		}
		if closed.Valid {
			closedAt, parseErr := time.Parse(time.RFC3339, closed.String)
			if parseErr != nil {
				closedAt, parseErr = time.Parse("2006-01-02 15:04:05", closed.String)
			}
			if parseErr == nil && now.Sub(closedAt) >= 30*24*time.Hour {
				return ErrSecurityReportNotFound
			}
		}
		day := now.UTC().Format("2006-01-02")
		if lastUsed.Valid && lastUsed.String == day {
			return ErrSecurityReportNotFound
		}
		if consume {
			if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET token_last_used = ? WHERE tracking_id = ?`, day, trackingID); err != nil {
				return err
			}
		}
		result = SecurityReportStatus{TrackingID: trackingID, Status: status, Severity: severity, ResearcherComment: comment, DisclosureDate: disclosure}
		result.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updated)
		if result.UpdatedAt.IsZero() {
			result.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrSecurityReportNotFound) {
			padSecurityReportAuthFailure(started)
		}
		return SecurityReportStatus{}, err
	}
	return result, nil
}

func padSecurityReportAuthFailure(started time.Time) {
	const minimum = 100 * time.Millisecond
	if elapsed := time.Since(started); elapsed < minimum {
		time.Sleep(minimum - elapsed)
	}
}

// SecurityThanks returns public acknowledgment entries in reverse disclosure-date order.
func (s *Store) SecurityThanks(ctx context.Context) ([]SecurityThanksEntry, error) {
	entries := make([]SecurityThanksEntry, 0)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT credit, severity, disclosed_on FROM security_thanks ORDER BY disclosed_on DESC, tracking_id DESC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var entry SecurityThanksEntry
			if err := rows.Scan(&entry.Credit, &entry.Severity, &entry.DisclosedOn); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return rows.Err()
	})
	return entries, err
}
