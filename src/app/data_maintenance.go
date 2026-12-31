package app

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	database "github.com/apimgr/jokes/src/server/store"
)

type dataOwner struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

type dataToken struct {
	Prefix    string     `json:"prefix"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Status    string     `json:"status"`
}

type ownerDataExport struct {
	Format    int           `json:"format"`
	Owner     dataOwner     `json:"owner"`
	Tokens    []dataToken   `json:"tokens"`
	Resources []interface{} `json:"resources"`
}

type ownerRecord struct {
	id, prefix    string
	created, seen int64
	tokens        []dataToken
	tokenCount    int
}

func handleDataMaintenance(args []string) {
	if len(args) == 0 {
		exitWithUsagef("%s", serverUsage("%s --maintenance data <export|delete> --owner <prefix> [--output FILE] [--yes]", binaryName()))
	}
	command := strings.ToLower(strings.TrimSpace(args[0]))
	if command != "export" && command != "delete" {
		exitWithUsagef("%s", serverUsage("%s --maintenance data <export|delete> --owner <prefix> [--output FILE] [--yes]", binaryName()))
	}
	ownerPrefix, output, yes, err := parseDataMaintenanceArgs(args[1:])
	if err != nil {
		exitWithUsagef("%v", err)
	}
	if command == "export" && yes {
		exitWithUsagef("%s", serverT("data.yes_not_valid_for_export"))
	}
	if command == "delete" && output != "" {
		exitWithUsagef("%s", serverT("data.output_only_valid_for_export"))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("data maintenance requires server.operator_token or root")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	owner, err := loadOwnerRecord(ctx, store, ownerPrefix, command == "export")
	if err != nil {
		exitWithErrorf("resolve owner data: %v", err)
	}
	switch command {
	case "export":
		if err := exportOwnerData(configuration, owner, output); err != nil {
			exitWithErrorf("export owner data: %v", err)
		}
	case "delete":
		if err := deleteOwnerData(ctx, store, configuration, owner, yes); err != nil {
			exitWithErrorf("delete owner data: %v", err)
		}
	default:
		exitWithUsagef("%s", serverUsage("%s --maintenance data <export|delete> --owner <prefix> [--output FILE] [--yes]", binaryName()))
	}
}

func parseDataMaintenanceArgs(args []string) (owner, output string, yes bool, err error) {
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--owner":
			if owner != "" || index+1 >= len(args) || strings.HasPrefix(args[index+1], "--") {
				return "", "", false, errors.New("usage requires exactly one --owner <prefix>")
			}
			index++
			owner = args[index]
		case "--output":
			if output != "" || index+1 >= len(args) || strings.HasPrefix(args[index+1], "--") {
				return "", "", false, errors.New("--output requires one path")
			}
			index++
			output = args[index]
		case "--yes":
			if yes {
				return "", "", false, errors.New("--yes may be specified only once")
			}
			yes = true
		default:
			return "", "", false, fmt.Errorf("unknown data maintenance argument %q", args[index])
		}
	}
	if owner == "" {
		return "", "", false, errors.New("usage requires --owner <prefix>")
	}
	return owner, output, yes, nil
}

func loadOwnerRecord(ctx context.Context, store *database.Store, prefix string, includeTokens bool) (ownerRecord, error) {
	var owner ownerRecord
	err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT o.id,o.created_at,o.last_seen_at FROM owners o JOIN api_tokens t ON t.owner_id=o.id WHERE t.token_prefix=?`, prefix)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		count := 0
		for rows.Next() {
			if err := rows.Scan(&owner.id, &owner.created, &owner.seen); err != nil {
				return err
			}
			count++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if count == 0 {
			return errors.New("no owner matches that token prefix")
		}
		if count != 1 {
			return errors.New("token prefix is ambiguous across owners")
		}
		owner.prefix = prefix
		if !includeTokens {
			return db.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=?`, owner.id).Scan(&owner.tokenCount)
		}
		tokenRows, err := db.QueryContext(ctx, `SELECT token_prefix,kind,COALESCE(name,''),created_at,last_used_at,expires_at,revoked_at FROM api_tokens WHERE owner_id=? ORDER BY kind DESC,id`, owner.id)
		if err != nil {
			return err
		}
		defer func() { _ = tokenRows.Close() }()
		now := time.Now().UTC().Unix()
		for tokenRows.Next() {
			var item dataToken
			var created int64
			var used, expiry, revoked sql.NullInt64
			if err := tokenRows.Scan(&item.Prefix, &item.Kind, &item.Name, &created, &used, &expiry, &revoked); err != nil {
				return err
			}
			item.CreatedAt = time.Unix(created, 0).UTC()
			item.LastUsed = unixPointer(used)
			item.ExpiresAt = unixPointer(expiry)
			switch {
			case revoked.Valid:
				item.Status = "revoked"
			case expiry.Valid && expiry.Int64 <= now:
				item.Status = "expired"
			default:
				item.Status = "active"
			}
			owner.tokens = append(owner.tokens, item)
		}
		return tokenRows.Err()
	})
	return owner, err
}

func unixPointer(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	result := time.Unix(value.Int64, 0).UTC()
	return &result
}

func exportOwnerData(configuration *config.ServerConfig, owner ownerRecord, output string) error {
	requestID, err := auditlog.NewULID(time.Now())
	if err != nil {
		return err
	}
	if err := appendComplianceEvent(configuration, "compliance.data_export_requested", owner.id, map[string]any{"request_id": requestID}); err != nil {
		return fmt.Errorf("record export request: %w", err)
	}
	export := ownerDataExport{
		Format: 1,
		Owner:  dataOwner{ID: owner.id, CreatedAt: time.Unix(owner.created, 0).UTC(), LastSeenAt: time.Unix(owner.seen, 0).UTC()},
		Tokens: owner.tokens, Resources: []interface{}{},
	}
	var contents []byte
	contents, err = json.MarshalIndent(export, "", "  ")
	if err != nil {
		return err
	}
	contents = append(contents, '\n')
	if output == "" {
		output = fmt.Sprintf("%s-export-%s-%s.json", ProjectName, owner.id, time.Now().UTC().Format("20060102"))
	}
	if output == "-" {
		err = writeAll(os.Stdout, contents)
	} else {
		var file *os.File
		file, err = os.OpenFile(output, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err == nil {
			if chmodErr := file.Chmod(0o600); chmodErr != nil {
				err = chmodErr
			}
			if err == nil {
				err = writeAll(file, contents)
			}
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		return err
	}
	if err := appendComplianceEvent(configuration, "compliance.data_export_completed", owner.id, map[string]any{"request_id": requestID, "file_size": len(contents)}); err != nil {
		return fmt.Errorf("export written but completion audit failed: %w", err)
	}
	if output != "-" {
		_, _ = consolePrintf("%s\n", serverTF("data.export_written", map[string]string{
			"path": output, "size": commonformat.Size(int64(len(contents)), activeServerLanguage),
		}))
	}
	return nil
}

func writeAll(output io.Writer, contents []byte) error {
	for len(contents) > 0 {
		written, err := output.Write(contents)
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
		contents = contents[written:]
	}
	return nil
}

func deleteOwnerData(ctx context.Context, store *database.Store, configuration *config.ServerConfig, owner ownerRecord, yes bool) error {
	if !yes {
		_, _ = consolePrintf("%s\n", serverTF("data.deleting_owner", map[string]string{
			"owner": owner.id, "tokens": commonformat.Count(int64(owner.tokenCount), activeServerLanguage),
		}))
		if err := confirmTypedPGPText(serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": owner.id}), owner.id); err != nil {
			return errors.New("owner data deletion cancelled")
		}
	}
	requestID, err := auditlog.NewULID(time.Now())
	if err != nil {
		return err
	}
	if err := appendComplianceEvent(configuration, "compliance.data_deletion_requested", owner.id, map[string]any{"request_id": requestID}); err != nil {
		return fmt.Errorf("record deletion request: %w", err)
	}
	err = store.WriteAtomic(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM owners WHERE id=?`, owner.id)
		if err != nil {
			return err
		}
		deleted, err := result.RowsAffected()
		if err != nil || deleted != 1 {
			return errors.New("owner changed before deletion")
		}
		return nil
	})
	if err != nil {
		return err
	}
	deleted := owner.tokenCount + 1
	details := map[string]any{"request_id": requestID, "deleted_count": deleted, "anonymized_count": 0}
	if err := appendComplianceEvent(configuration, "compliance.data_deletion_completed", owner.id, details); err != nil {
		return fmt.Errorf("owner data deleted but completion audit failed: %w", err)
	}
	_, _ = consolePrintf("%s\n", serverTF("data.owner_deleted", map[string]string{"count": commonformat.Count(int64(deleted), activeServerLanguage)}))
	return nil
}

func appendComplianceEvent(configuration *config.ServerConfig, eventName, ownerID string, details map[string]any) error {
	operator, err := user.Current()
	if err != nil || strings.TrimSpace(operator.Username) == "" {
		return errors.New("identify operator for audit record")
	}
	event := auditlog.Event{
		Event: eventName, Category: "compliance", Severity: "info",
		Actor:   auditlog.Actor{Type: "operator", ID: operator.Username},
		Details: details,
		Source:  "cli", Result: "success",
	}
	if ownerID != "" {
		event.Target = map[string]any{"type": "owner", "id": ownerID}
	}
	return appendMaintenanceAudit(configuration, event)
}

func handleComplianceMaintenance(args []string) {
	if len(args) != 1 || !strings.EqualFold(args[0], "report") {
		exitWithUsagef("%s", serverUsage("%s --maintenance compliance report", binaryName()))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("compliance maintenance requires server.operator_token or root")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	if err := appendComplianceEvent(configuration, "compliance.report_generated", "", map[string]any{"report_type": "compliance"}); err != nil {
		exitWithErrorf("record compliance report event: %v", err)
	}
	if err := printComplianceReport(ctx, store, configuration, os.Stdout); err != nil {
		exitWithErrorf("build compliance report: %v", err)
	}
}

type complianceStandard struct {
	name, retention string
	enabled         bool
}

func enabledComplianceStandards(settings config.ComplianceConfig) []complianceStandard {
	all := []complianceStandard{
		{name: "gdpr", retention: "1y", enabled: settings.GDPR},
		{name: "ccpa", retention: "1y", enabled: settings.CCPA},
		{name: "hipaa", retention: "6y", enabled: settings.HIPAA},
		{name: "soc2", retention: "1y", enabled: settings.SOC2},
		{name: "pci_dss", retention: "1y", enabled: settings.PCIDSS},
		{name: "iso27001", retention: "3y", enabled: settings.ISO27001},
		{name: "fedramp", retention: "not specified", enabled: settings.FedRAMP},
		{name: "lgpd", retention: "not specified", enabled: settings.LGPD},
		{name: "pipeda", retention: "not specified", enabled: settings.PIPEDA},
		{name: "appi", retention: "not specified", enabled: settings.APPI},
		{name: "pdpa", retention: "not specified", enabled: settings.PDPA},
	}
	result := make([]complianceStandard, 0, len(all))
	for _, standard := range all {
		if standard.enabled {
			result = append(result, standard)
		}
	}
	return result
}

func printComplianceReport(ctx context.Context, store *database.Store, configuration *config.ServerConfig, output io.Writer) error {
	var owners, resources, tokens, reports int
	err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		for _, query := range []struct {
			statement string
			count     *int
		}{
			{`SELECT count(*) FROM owners`, &owners},
			{`SELECT count(*) FROM api_tokens WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at>strftime('%s','now'))`, &tokens},
			{`SELECT count(*) FROM security_reports WHERE closed_at IS NULL`, &reports},
		} {
			if err := db.QueryRowContext(ctx, query.statement).Scan(query.count); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	events, err := countRecentComplianceEvents(configuration, time.Now().UTC().Add(-30*24*time.Hour))
	if err != nil {
		return err
	}
	// The project exposes a shared static joke corpus and has no owner-owned resource table.
	resources = 0
	backupTime, err := lastBackupTime(ctx, store)
	if err != nil {
		return err
	}
	standards := enabledComplianceStandards(configuration.Server.Compliance)
	minimum := longestAuditRetention(standards)
	policy := configuration.Server.Logs.Effective("audit")
	configuredRetention := strings.TrimSpace(policy.Keep)
	if configuredRetention == "" {
		configuredRetention = "none (default)"
	}
	auditStatus, auditEntries, err := auditIntegritySummary(configuration)
	if err != nil {
		return err
	}
	if _, err := consoleFprintln(output, serverT("data.report_title")); err != nil {
		return err
	}
	if _, err := consoleFprintln(output, serverT("data.enabled_standards")); err != nil {
		return err
	}
	if len(standards) == 0 {
		if _, err := consoleFprintln(output, "  "+serverT("data.none")); err != nil {
			return err
		}
	}
	for _, standard := range standards {
		if _, err := consoleFprintf(output, "  %s\n", serverTF("data.standard_enabled", map[string]string{"standard": standard.name, "retention": standard.retention})); err != nil {
			return err
		}
	}
	if minimum == "none" {
		minimum = serverT("data.none")
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.minimum_audit_retention", map[string]string{"retention": minimum})); err != nil {
		return err
	}
	if configuredRetention == "none (default)" {
		configuredRetention = serverT("data.none_default")
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.configured_audit_retention", map[string]string{"retention": configuredRetention})); err != nil {
		return err
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.privacy_retention", map[string]string{"retention": configuredPrivacyRetentionStatus(configuration.Privacy.Retention.Period)})); err != nil {
		return err
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.security_report_retention", map[string]string{"days": commonformat.Count(int64(configuration.Server.Security.Reports.RetentionDays), activeServerLanguage)})); err != nil {
		return err
	}
	for _, item := range []struct {
		key   string
		value int
	}{
		{"owners", owners}, {"resources", resources}, {"active_tokens", tokens}, {"open_reports", reports},
	} {
		if _, err := consoleFprintf(output, "%s\n", serverTF("data."+item.key, map[string]string{"count": commonformat.Count(int64(item.value), activeServerLanguage)})); err != nil {
			return err
		}
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.recent_events", map[string]string{"count": commonformat.Count(int64(events), activeServerLanguage)})); err != nil {
		return err
	}
	if _, err := consoleFprintf(output, "%s\n", serverTF("data.last_backup", map[string]string{"backup": backupTime})); err != nil {
		return err
	}
	if strings.HasPrefix(auditStatus, "intact") {
		if _, err := consoleFprintf(output, "%s\n", serverTF("data.audit_intact", map[string]string{"entries": commonformat.Count(int64(auditEntries), activeServerLanguage)})); err != nil {
			return err
		}
	} else {
		if _, err := consoleFprintf(output, "%s\n", serverTF("data.audit_status", map[string]string{"status": auditStatus})); err != nil {
			return err
		}
	}
	return nil
}

func lastBackupTime(ctx context.Context, store *database.Store) (string, error) {
	var timestamp sql.NullInt64
	err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT max(created_at) FROM backups`).Scan(&timestamp)
	})
	if err != nil {
		return "", err
	}
	var last time.Time
	if timestamp.Valid {
		last = time.Unix(timestamp.Int64, 0).UTC()
	}
	entries, err := os.ReadDir(paths.GetBackupDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".tar.gz") && !strings.HasSuffix(entry.Name(), ".tar.gz.enc") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return "", err
		}
		if info.Mode().IsRegular() && info.ModTime().After(last) {
			last = info.ModTime().UTC()
		}
	}
	if last.IsZero() {
		return "never", nil
	}
	return last.Format(time.RFC3339), nil
}

func longestAuditRetention(standards []complianceStandard) string {
	longest := 0
	for _, standard := range standards {
		years := map[string]int{"1y": 1, "3y": 3, "6y": 6}[standard.retention]
		if years > longest {
			longest = years
		}
	}
	if longest == 0 {
		return "none"
	}
	return fmt.Sprintf("%dy", longest)
}

func configuredPrivacyRetentionStatus(value any) string {
	if value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" {
		return serverT("data.not_configured")
	}
	return serverT("data.configured")
}

func auditIntegritySummary(configuration *config.ServerConfig) (string, int, error) {
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return "", 0, errors.New("invalid audit log filename")
	}
	path := filepath.Join(paths.GetLogDir(), filename)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "intact", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	_ = file.Close()
	writer, err := auditlog.Open(path, auditlog.AuditLogOptions{})
	if err != nil {
		return "", 0, err
	}
	verification := writer.Verify()
	closeErr := writer.Close()
	if closeErr != nil {
		return "", 0, closeErr
	}
	if verification.Broken {
		return fmt.Sprintf("broken at %s:%d", filepath.Base(verification.File), verification.Line), 0, nil
	}
	file, err = os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	count := 0
	for scanner.Scan() {
		count++
	}
	return "intact", count, scanner.Err()
}

func countRecentComplianceEvents(configuration *config.ServerConfig, since time.Time) (int, error) {
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return 0, errors.New("invalid audit log filename")
	}
	directory := paths.GetLogDir()
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		name := entry.Name()
		if name != filename && !strings.HasPrefix(name, filename+".") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(filepath.Join(directory, name))
		if err != nil {
			return 0, err
		}
		var source io.Reader = file
		var compressed *gzip.Reader
		if strings.HasSuffix(name, ".gz") {
			compressed, err = gzip.NewReader(file)
			if err != nil {
				_ = file.Close()
				return 0, err
			}
			source = compressed
		}
		scanner := bufio.NewScanner(source)
		scanner.Buffer(make([]byte, 4096), 16<<20)
		for scanner.Scan() {
			var event struct {
				Time  string `json:"time"`
				Event string `json:"event"`
			}
			if json.Unmarshal(scanner.Bytes(), &event) != nil || !strings.HasPrefix(event.Event, "compliance.") {
				continue
			}
			when, err := time.Parse(time.RFC3339Nano, event.Time)
			if err == nil && !when.Before(since) {
				count++
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			if compressed != nil {
				_ = compressed.Close()
			}
			_ = file.Close()
			return 0, scanErr
		}
		if compressed != nil {
			if err := compressed.Close(); err != nil {
				_ = file.Close()
				return 0, err
			}
		}
		if err := file.Close(); err != nil {
			return 0, err
		}
	}
	return count, nil
}
