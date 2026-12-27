package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/token"
)

func TestParseDataMaintenanceArgs(t *testing.T) {
	owner, output, yes, err := parseDataMaintenanceArgs([]string{"--owner", "prefix123", "--output", "-"})
	if err != nil || owner != "prefix123" || output != "-" || yes {
		t.Fatalf("parseDataMaintenanceArgs() = %q, %q, %v, %v", owner, output, yes, err)
	}
	if _, _, _, err := parseDataMaintenanceArgs([]string{"--owner"}); err == nil {
		t.Fatal("missing owner prefix was accepted")
	}
	if _, _, _, err := parseDataMaintenanceArgs([]string{"--owner", "one", "--owner", "two"}); err == nil {
		t.Fatal("duplicate owner flags were accepted")
	}
}

func TestExportOwnerDataWritesPrivateMetadataWithoutCredentials(t *testing.T) {
	store := openTokenMaintenanceTestStore(t)
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, raw, primary, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(context.Background(), ownerID, "export-test", "never"); err != nil {
		t.Fatal(err)
	}
	owner, err := loadOwnerRecord(context.Background(), store, primary.Prefix, true)
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := t.TempDir()
	t.Setenv("LOG_DIR", logDirectory)
	outputPath := filepath.Join(t.TempDir(), "owner.json")
	if err := exportOwnerData(&config.ServerConfig{}, owner, outputPath); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("export permissions = %o, want 600", info.Mode().Perm())
	}
	contents, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), raw) || strings.Contains(string(contents), "token_hash") || strings.Contains(string(contents), "token_enc") {
		t.Fatalf("export contains a credential or secret field: %s", contents)
	}
	var document ownerDataExport
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	if document.Format != 1 || document.Owner.ID != ownerID || len(document.Tokens) != 2 || document.Resources == nil || len(document.Resources) != 0 {
		t.Fatalf("export metadata = %+v", document)
	}
}

func TestDeleteOwnerDataRemovesOwnerAndWritesComplianceEvents(t *testing.T) {
	store := openTokenMaintenanceTestStore(t)
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, _, primary, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.CreateLinked(context.Background(), ownerID, "delete-test", "never"); err != nil {
		t.Fatal(err)
	}
	owner, err := loadOwnerRecord(context.Background(), store, primary.Prefix, false)
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := t.TempDir()
	t.Setenv("LOG_DIR", logDirectory)
	if err := deleteOwnerData(context.Background(), store, &config.ServerConfig{}, owner, true); err != nil {
		t.Fatal(err)
	}
	var owners, tokens int
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM owners WHERE id=?`, ownerID).Scan(&owners); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=?`, ownerID).Scan(&tokens)
	}); err != nil {
		t.Fatal(err)
	}
	if owners != 0 || tokens != 0 {
		t.Fatalf("owner/token rows after deletion = %d/%d, want 0/0", owners, tokens)
	}
	contents, err := os.ReadFile(filepath.Join(logDirectory, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "compliance.data_deletion_requested") || !strings.Contains(string(contents), "compliance.data_deletion_completed") || !strings.Contains(string(contents), `"deleted_count":3`) {
		t.Fatalf("deletion audit events missing expected counts: %s", contents)
	}
}

func TestComplianceReportContainsSettingsAndCountsOnly(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	store := openTokenMaintenanceTestStore(t)
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, _, _, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := t.TempDir()
	t.Setenv("LOG_DIR", logDirectory)
	configuration := &config.ServerConfig{}
	configuration.Server.Compliance.HIPAA = true
	configuration.Server.Security.Reports.RetentionDays = 365
	configuration.Server.Logs.Audit.Keep = "72m"
	if err := appendComplianceEvent(configuration, "compliance.standard_enabled", ownerID, map[string]any{"standard": "hipaa"}); err != nil {
		t.Fatal(err)
	}
	if err := appendComplianceEvent(configuration, "compliance.report_generated", "", map[string]any{"report_type": "compliance"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO backups(filename,filepath,size_bytes,type,created_at) VALUES(?,?,?,?,?)`, "test.tar.gz", "backup/test.tar.gz", 100, "full", time.Now().UTC().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := printComplianceReport(context.Background(), store, configuration, &output); err != nil {
		t.Fatal(err)
	}
	result := output.String()
	for _, expected := range []string{
		serverTF("data.standard_enabled", map[string]string{"standard": "hipaa", "retention": "6y"}),
		serverTF("data.minimum_audit_retention", map[string]string{"retention": "6y"}),
		serverTF("data.configured_audit_retention", map[string]string{"retention": "72m"}),
		serverTF("data.owners", map[string]string{"count": "1"}),
		serverTF("data.resources", map[string]string{"count": "0"}),
		serverTF("data.active_tokens", map[string]string{"count": "1"}),
		serverTF("data.recent_events", map[string]string{"count": "2"}),
		serverTF("data.audit_intact", map[string]string{"entries": "2"}),
	} {
		if !strings.Contains(result, expected) {
			t.Errorf("compliance report lacks %q:\n%s", expected, result)
		}
	}
	if strings.Contains(result, ownerID) || strings.Contains(result, "token") && strings.Contains(result, "own_") {
		t.Fatalf("compliance report exposed identifying token data:\n%s", result)
	}
}
