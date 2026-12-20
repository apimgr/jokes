package token

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	database "github.com/apimgr/jokes/src/server/store"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "tokens.db"), database.PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(store, []byte("01234567890123456789012345678901"), 2)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestOwnerAndLinkedTokenLifecycle(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	owner, primary, record, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(primary) != 36 || primary[:4] != "own_" {
		t.Fatalf("issued token format = %q", primary)
	}
	if record.Scope != "global" {
		t.Fatalf("primary token scope = %q, want global", record.Scope)
	}
	if len(record.PublicID) != 36 || record.PublicID[14] != '7' || !strings.ContainsRune("89ab", rune(record.PublicID[19])) {
		t.Fatalf("token public ID = %q, want RFC 9562 UUIDv7", record.PublicID)
	}
	identity, err := manager.Authenticate(ctx, primary)
	if err != nil || identity.OwnerID != owner || identity.Kind != "primary" {
		t.Fatalf("Authenticate() = %+v, %v", identity, err)
	}
	linked, linkedRecord, err := manager.CreateLinked(ctx, owner, "automation", "30d")
	if err != nil {
		t.Fatal(err)
	}
	linkedIdentity, err := manager.Authenticate(ctx, linked)
	if err != nil || linkedIdentity.Kind != "linked" || linkedIdentity.Record.Scope != "read-write" {
		t.Fatalf("linked Authenticate() = %+v, %v", linkedIdentity, err)
	}
	if revealed, err := manager.RevealLinked(ctx, owner, linkedRecord.ID); err != nil || revealed != linked {
		t.Fatalf("RevealLinked() = %q, %v", revealed, err)
	}
	rotated, err := manager.RotateLinked(ctx, owner, linkedRecord.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, linked); !errors.Is(err, ErrInvalid) {
		t.Fatalf("old linked token auth error = %v, want ErrInvalid", err)
	}
	if _, err := manager.Authenticate(ctx, rotated); err != nil {
		t.Fatalf("rotated linked token rejected: %v", err)
	}
	if err := manager.RevokeLinked(ctx, owner, linkedRecord.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, rotated); !errors.Is(err, ErrInvalid) {
		t.Fatalf("revoked token auth error = %v, want ErrInvalid", err)
	}
	if _, err := manager.Reveal(ctx, owner, record.ID); err != nil {
		t.Fatalf("primary reveal failed: %v", err)
	}
}

func TestAuthenticatePadsInvalidTokenFailures(t *testing.T) {
	manager := testManager(t)
	for _, raw := range []string{"malformed", "own_" + strings.Repeat("A", 32)} {
		started := time.Now()
		if _, err := manager.Authenticate(context.Background(), raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Authenticate(%q) error = %v, want ErrInvalid", raw, err)
		}
		if elapsed := time.Since(started); elapsed < 100*time.Millisecond {
			t.Errorf("Authenticate(%q) failed in %s, want at least 100ms", raw, elapsed)
		}
	}
}

func TestLinkedTokenScopeSelectionAndValidation(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	owner, _, _, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readToken, readRecord, err := manager.CreateLinked(ctx, owner, "read client", "never", "read")
	if err != nil {
		t.Fatal(err)
	}
	if readRecord.Scope != "read" {
		t.Fatalf("created token scope = %q, want read", readRecord.Scope)
	}
	identity, err := manager.Authenticate(ctx, readToken)
	if err != nil || identity.Record.Scope != "read" {
		t.Fatalf("authenticated read scope = %q, %v", identity.Record.Scope, err)
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "global client", "never", "global"); err == nil {
		t.Fatal("linked token creation accepted global scope")
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "invalid client", "never", "admin"); err == nil {
		t.Fatal("linked token creation accepted an unknown scope")
	}
}

func TestReencryptAllUsesExpiredFallbackAndRevealLogsRowID(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	owner, primary, record, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := []byte("01234567890123456789012345678901")
	newKey := []byte("12345678901234567890123456789012")
	if err := manager.SetEncryptionKeys(newKey, oldKey, time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReencryptAll(ctx); err != nil {
		t.Fatalf("reencrypt with expired migration fallback: %v", err)
	}
	if got, err := manager.Reveal(ctx, owner, record.ID); err != nil || got != primary {
		t.Fatalf("reveal after migration = %q, %v", got, err)
	}
	if err := manager.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE api_tokens SET token_enc=? WHERE id=?`, "invalid-ciphertext", record.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	if _, err := manager.Reveal(ctx, owner, record.ID); err == nil {
		t.Fatal("reveal accepted a token that could not be decrypted")
	}
	if !strings.Contains(output.String(), "security.decrypt_failed table=api_tokens row_id="+strconv.FormatInt(record.ID, 10)) {
		t.Fatalf("decrypt failure log omitted table and row id: %q", output.String())
	}
}

func TestLookupValidatesWithoutRefreshingLastUsed(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	_, raw, record, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Lookup(ctx, raw); err != nil {
		t.Fatalf("Lookup() error = %v", err)
	}
	var lastUsed sql.NullInt64
	if err := manager.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT last_used_at FROM api_tokens WHERE id = ?`, record.ID).Scan(&lastUsed)
	}); err != nil {
		t.Fatalf("read last_used_at: %v", err)
	}
	if lastUsed.Valid {
		t.Fatalf("Lookup() changed last_used_at to %d", lastUsed.Int64)
	}
	if _, err := manager.Lookup(ctx, "invalid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Lookup(invalid) error = %v, want ErrInvalid", err)
	}
}

func TestAuthenticateQueuesUsageUntilBatchedFlush(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	_, raw, record, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, raw); err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	readLastUsed := func() sql.NullInt64 {
		t.Helper()
		var value sql.NullInt64
		if err := manager.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
			return db.QueryRowContext(ctx, `SELECT last_used_at FROM api_tokens WHERE id = ?`, record.ID).Scan(&value)
		}); err != nil {
			t.Fatalf("read last_used_at: %v", err)
		}
		return value
	}
	if value := readLastUsed(); value.Valid {
		t.Fatalf("Authenticate() wrote last_used_at before flush: %d", value.Int64)
	}
	if err := manager.FlushUsage(ctx); err != nil {
		t.Fatalf("FlushUsage() error = %v", err)
	}
	first := readLastUsed()
	if !first.Valid {
		t.Fatal("FlushUsage() did not persist last_used_at")
	}
	if _, err := manager.Authenticate(ctx, raw); err != nil {
		t.Fatalf("second Authenticate() error = %v", err)
	}
	if err := manager.FlushUsage(ctx); err != nil {
		t.Fatalf("second FlushUsage() error = %v", err)
	}
	if got := readLastUsed(); !got.Valid || got.Int64 != first.Int64 {
		t.Fatalf("recent last_used_at = %v, want unchanged value %d", got, first.Int64)
	}
}

func TestPurgeIdleOwnersDeletesInBoundedBatches(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	stale := time.Now().UTC().Add(-90 * 24 * time.Hour).Unix()
	if err := manager.store.Write(ctx, func(tx *sql.Tx) error {
		for index := 0; index < 1001; index++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO owners(id, created_at, last_seen_at) VALUES(?, ?, ?)`, "owner-"+strconv.Itoa(index), stale, stale); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert stale owners: %v", err)
	}
	deleted, err := manager.PurgeIdleOwners(ctx, 30)
	if err != nil || deleted != 1001 {
		t.Fatalf("PurgeIdleOwners() = %d, %v; want 1001, nil", deleted, err)
	}
	var remaining int
	if err := manager.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM owners`).Scan(&remaining)
	}); err != nil {
		t.Fatalf("count remaining owners: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining owners = %d, want 0", remaining)
	}
}

func TestLinkedTokenLimitAndDuplicateName(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	owner, _, _, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "first", "never"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "FIRST", "never"); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("duplicate name error = %v", err)
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "second", "never"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(ctx, owner, "third", "never"); !errors.Is(err, ErrLimit) {
		t.Fatalf("limit error = %v", err)
	}
}

func TestTokenEncryptionRoundTrip(t *testing.T) {
	manager := testManager(t)
	raw, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := manager.encrypt(raw)
	if err != nil {
		t.Fatal(err)
	}
	if encrypted == raw {
		t.Fatal("encrypted credential equals raw token")
	}
	got, err := manager.decrypt(encrypted)
	if err != nil || got != raw {
		t.Fatalf("decrypt() = %q, %v", got, err)
	}
}

func TestAuditEventRecordsOperationalCategoryAndDetails(t *testing.T) {
	manager := testManager(t)
	if err := manager.AuditEvent(context.Background(), "cli", "cli.update_started", map[string]string{
		"os_arch":   "linux-amd64",
		"version":   "1.2.3",
		"client_ip": "192.0.2.10",
	}); err != nil {
		t.Fatal(err)
	}
	var category, action, details string
	err := manager.store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT category, action, details FROM audit_log WHERE action = ?`, "cli.update_started").Scan(&category, &action, &details)
	})
	if err != nil {
		t.Fatal(err)
	}
	if category != "cli" || action != "cli.update_started" || !strings.Contains(details, `"os_arch":"linux-amd64"`) || !strings.Contains(details, `"client_ip":"192.0.2.10"`) {
		t.Fatalf("audit event category=%q action=%q details=%s", category, action, details)
	}
}

func TestPurgeIdleOwnersRequiresEnabledPolicyAndDeletesTokenRows(t *testing.T) {
	manager := testManager(t)
	ctx := context.Background()
	staleOwner, _, _, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	activeOwner, _, _, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE owners SET last_seen_at = ? WHERE id = ?`, time.Now().Add(-60*24*time.Hour).Unix(), staleOwner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := manager.PurgeIdleOwners(ctx, 0); err != nil || deleted != 0 {
		t.Fatalf("disabled purge = %d, %v", deleted, err)
	}
	if deleted, err := manager.PurgeIdleOwners(ctx, 30); err != nil || deleted != 1 {
		t.Fatalf("enabled purge = %d, %v; want one idle owner", deleted, err)
	}
	var staleTokens, activeOwners int
	if err := manager.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = ?`, staleOwner).Scan(&staleTokens); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM owners WHERE id = ?`, activeOwner).Scan(&activeOwners)
	}); err != nil {
		t.Fatal(err)
	}
	if staleTokens != 0 || activeOwners != 1 {
		t.Fatalf("purge left stale tokens=%d or removed active owner count=%d", staleTokens, activeOwners)
	}
}
