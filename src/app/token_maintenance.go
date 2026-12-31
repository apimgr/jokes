package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

type operatorToken struct {
	ownerID, prefix, kind, name, status string
	created, lastUsed, expires          sql.NullInt64
}

func handleTokenMaintenance(args []string) {
	if len(args) == 0 {
		exitWithUsagef("%s", serverUsage("%s --maintenance token <list|revoke> [prefix] [--yes]", binaryName()))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("token maintenance requires server.operator_token or root")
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
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "list":
		if len(args) != 1 {
			exitWithUsagef("%s", serverUsage("%s --maintenance token list", binaryName()))
		}
		if err := listOperatorTokens(ctx, store); err != nil {
			exitWithErrorf("list owner tokens: %v", err)
		}
	case "revoke":
		if len(args) < 2 || len(args) > 3 || len(args) == 3 && args[2] != "--yes" {
			exitWithUsagef("%s", serverUsage("%s --maintenance token revoke <prefix> [--yes]", binaryName()))
		}
		if err := revokeOperatorToken(ctx, store, configuration, args[1], len(args) == 3); err != nil {
			exitWithErrorf("revoke owner token: %v", err)
		}
	default:
		exitWithUsagef("%s", serverUsage("%s --maintenance token <list|revoke> [prefix] [--yes]", binaryName()))
	}
}

func listOperatorTokens(ctx context.Context, store *database.Store) error {
	var records []operatorToken
	err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT t.owner_id,t.token_prefix,t.kind,COALESCE(t.name,''),t.created_at,t.last_used_at,t.expires_at,t.revoked_at FROM api_tokens t ORDER BY t.owner_id,t.kind DESC,t.id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		now := time.Now().UTC().Unix()
		for rows.Next() {
			var record operatorToken
			var revoked sql.NullInt64
			if err := rows.Scan(&record.ownerID, &record.prefix, &record.kind, &record.name, &record.created, &record.lastUsed, &record.expires, &revoked); err != nil {
				return err
			}
			switch {
			case revoked.Valid:
				record.status = "revoked"
			case record.expires.Valid && record.expires.Int64 <= now:
				record.status = "expired"
			default:
				record.status = "active"
			}
			records = append(records, record)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	_, _ = consolePrintln(serverT("token_ops.table_header"))
	for _, record := range records {
		kind := serverT("token_ops.kind_linked")
		if record.kind == "primary" {
			kind = serverT("token_ops.kind_primary")
		}
		_, _ = consolePrintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", record.prefix, kind, record.ownerID,
			sanitizeTSV(record.name), formatUnix(record.created), formatUnix(record.lastUsed), formatUnix(record.expires), record.status)
	}
	return nil
}

func revokeOperatorToken(ctx context.Context, store *database.Store, configuration *config.ServerConfig, prefix string, yes bool) error {
	if strings.TrimSpace(prefix) == "" {
		return errors.New("token prefix is required")
	}
	var target operatorToken
	err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT owner_id,token_prefix,kind,COALESCE(name,''),created_at,last_used_at,expires_at,revoked_at FROM api_tokens WHERE token_prefix=?`, prefix).
			Scan(&target.ownerID, &target.prefix, &target.kind, &target.name, &target.created, &target.lastUsed, &target.expires, new(sql.NullInt64))
	})
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no token matches that prefix")
	}
	if err != nil {
		return err
	}
	var tokenCount, resourceCount int
	err = store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=?`, target.ownerID).Scan(&tokenCount); err != nil {
			return err
		}
		// This product has no owner-owned resource tables; joke content is shared static data.
		resourceCount = 0
		return nil
	})
	if err != nil {
		return err
	}
	if !yes {
		confirmation := target.prefix
		if target.kind == "primary" {
			confirmation = target.ownerID
		}
		kind := serverT("token_ops.kind_linked")
		if target.kind == "primary" {
			kind = serverT("token_ops.kind_primary")
		}
		_, _ = consolePrintf("%s\n", serverTF("token_ops.revoking", map[string]string{
			"kind": kind, "owner": target.ownerID,
			"tokens":    commonformat.Count(int64(tokenCount), activeServerLanguage),
			"resources": commonformat.Count(int64(resourceCount), activeServerLanguage),
		}))
		if err := confirmTypedPGPText(serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": confirmation}), confirmation); err != nil {
			return errors.New("token revocation cancelled")
		}
	}
	now := time.Now().UTC().Unix()
	scope := "linked"
	if target.kind == "primary" {
		scope = "owner"
	}
	operator, err := user.Current()
	if err != nil || strings.TrimSpace(operator.Username) == "" {
		return errors.New("identify operator for audit record")
	}
	write := store.Write
	if target.kind == "primary" {
		write = store.WriteAtomic
	}
	err = write(ctx, func(tx *sql.Tx) error {
		if target.kind == "primary" {
			result, err := tx.ExecContext(ctx, `DELETE FROM owners WHERE id=?`, target.ownerID)
			if err != nil {
				return err
			}
			deleted, err := result.RowsAffected()
			if err != nil || deleted != 1 {
				return errors.New("owner changed before revocation")
			}
		} else {
			result, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=?,revoked_reason='operator' WHERE owner_id=? AND token_prefix=? AND kind='linked' AND revoked_at IS NULL`, now, target.ownerID, target.prefix)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil || changed != 1 {
				return errors.New("token changed before revocation")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	details := map[string]any{"scope": scope, "source": "cli", "tokens_deleted": 0, "resources_deleted": 0, "token_prefix": target.prefix}
	if target.kind == "primary" {
		details["tokens_deleted"] = tokenCount
		details["resources_deleted"] = resourceCount
	}
	event := auditlog.Event{Event: "token.revoked", Category: "token", Severity: "info", Actor: auditlog.Actor{Type: "operator", ID: operator.Username}, Target: map[string]any{"type": "owner", "id": target.ownerID}, Details: details, Source: "cli", Result: "success"}
	if auditWriter != nil {
		_, err = auditWriter.Append(event)
	} else {
		err = appendMaintenanceAudit(configuration, event)
	}
	if err != nil {
		return fmt.Errorf("token was revoked but audit event could not be written: %w", err)
	}
	tokensDeleted, _ := details["tokens_deleted"].(int)
	kind := serverT("token_ops.kind_linked")
	if target.kind == "primary" {
		kind = serverT("token_ops.kind_primary")
	}
	_, _ = consolePrintf("%s\n", serverTF("token_ops.revoked", map[string]string{
		"kind": kind, "prefix": target.prefix, "owner": target.ownerID,
		"tokens":    commonformat.Count(int64(tokensDeleted), activeServerLanguage),
		"resources": commonformat.Count(int64(resourceCount), activeServerLanguage),
	}))
	return nil
}

func appendMaintenanceAudit(configuration *config.ServerConfig, event auditlog.Event) error {
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return errors.New("invalid audit log filename")
	}
	writer, err := auditlog.Open(filepath.Join(paths.GetLogDir(), filename), auditlog.AuditLogOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = writer.Close() }()
	_, err = writer.Append(event)
	return err
}

func formatUnix(value sql.NullInt64) string {
	if !value.Valid {
		return ""
	}
	return time.Unix(value.Int64, 0).UTC().Format(time.RFC3339)
}

func sanitizeTSV(value string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(value)
}
