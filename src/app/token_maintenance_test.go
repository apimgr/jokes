package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

func TestListOperatorTokensDoesNotExposeTokenValues(t *testing.T) {
	store := openTokenMaintenanceTestStore(t)
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	_, raw, record, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	err = listOperatorTokens(context.Background(), store)
	os.Stdout = previous
	_ = writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(output), raw) {
		t.Fatalf("token list exposed the raw credential: %q", output)
	}
	if !strings.Contains(string(output), record.Prefix) {
		t.Fatalf("token list omitted the prefix: %q", output)
	}
}

func TestRevokeOperatorPrimaryDeletesOwnerAndAuditsCounts(t *testing.T) {
	store := openTokenMaintenanceTestStore(t)
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, primary, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(context.Background(), owner, "cli", "never"); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	writer, err := auditlog.Open(filepath.Join(directory, "audit.log"), auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previous := auditWriter
	auditWriter = writer
	t.Cleanup(func() {
		auditWriter = previous
		_ = writer.Close()
	})
	if err := revokeOperatorToken(context.Background(), store, &config.ServerConfig{}, primary.Prefix, true); err != nil {
		t.Fatal(err)
	}
	var owners int
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM owners WHERE id=?`, owner).Scan(&owners)
	}); err != nil {
		t.Fatal(err)
	}
	if owners != 0 {
		t.Fatalf("owner count after revoke = %d, want 0", owners)
	}
	result := writer.Verify()
	if !result.Verified || result.Broken {
		t.Fatalf("audit verification = %+v", result)
	}
	contents, err := os.ReadFile(filepath.Join(directory, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal(contents[:len(contents)-1], &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "token.revoked" || event.Target["id"] != owner || event.Details["scope"] != "owner" || event.Details["tokens_deleted"] != float64(2) {
		t.Fatalf("audit event = %+v", event)
	}
}

func openTokenMaintenanceTestStore(t *testing.T) *database.Store {
	t.Helper()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureSchema(context.Background()); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
