package app

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/notification"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

func handleSecurityMaintenance(args []string) {
	if len(args) == 0 {
		exitWithErrorf("%s", serverUsage("%s --maintenance security <list|show|export|update> ...", binaryName()))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("security maintenance requires server.operator_token or root")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	switch strings.ToLower(args[0]) {
	case "list":
		status := ""
		if len(args) == 3 && args[1] == "--status" {
			status = args[2]
		} else if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance security list [--status STATUS]", binaryName()))
		}
		reports, err := store.ListSecurityReports(context.Background(), status)
		if err != nil {
			exitWithErrorf("list security reports: %v", err)
		}
		_, _ = consolePrintln("TRACKING_ID\tSTATUS\tSEVERITY\tCOMPONENT\tCREATED_AT\tUPDATED_AT")
		for _, report := range reports {
			_, _ = consolePrintf("%s\t%s\t%s\t%s\t%s\t%s\n", report.TrackingID, report.Status, report.Severity,
				strings.ReplaceAll(report.Component, "\t", " "), report.CreatedAt, report.UpdatedAt)
		}
	case "show":
		if len(args) != 2 {
			exitWithErrorf("%s", serverUsage("%s --maintenance security show TRACKING_ID", binaryName()))
		}
		report, err := store.SecurityReportRecord(context.Background(), args[1])
		if err != nil {
			exitWithErrorf("show security report: %v", err)
		}
		printSecurityReportMetadata(report.SecurityReportMetadata)
		_, _ = consolePrintf("Researcher comment: %s\n", strings.ReplaceAll(report.ResearcherComment, "\n", " "))
		_, _ = consolePrintf("Disclosure date: %s\n", report.DisclosureDate)
	case "export":
		trackingID, outputPath := parseSecurityExportArgs(args[1:])
		report, err := store.SecurityReportRecord(context.Background(), trackingID)
		if err != nil {
			exitWithErrorf("read encrypted report: %v", err)
		}
		payload := base64.StdEncoding.EncodeToString(report.BodyEncrypted)
		if outputPath == "-" {
			_, _ = consolePrintln(payload)
		} else {
			if outputPath == "" {
				outputPath = trackingID + ".asc"
			}
			file, err := os.OpenFile(outputPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				exitWithErrorf("create encrypted export: %v", err)
			}
			if err := file.Chmod(0o600); err != nil {
				_ = file.Close()
				exitWithErrorf("secure encrypted export: %v", err)
			}
			if _, err := file.WriteString(payload + "\n"); err != nil {
				_ = file.Close()
				exitWithErrorf("write encrypted export: %v", err)
			}
			if err := file.Close(); err != nil {
				exitWithErrorf("close encrypted export: %v", err)
			}
			_, _ = consolePrintf("Encrypted report export written to %s\n", outputPath)
		}
		log.Printf("INFO security.report_exported tracking_id=%s", trackingID)
	case "update":
		if len(args) < 2 {
			exitWithErrorf("%s", serverUsage("%s --maintenance security update TRACKING_ID [--status STATUS] [--comment TEXT] [--disclosure-date YYYY-MM-DD] [--severity LEVEL]", binaryName()))
		}
		update := database.SecurityReportUpdate{}
		for index := 2; index < len(args); index++ {
			if index+1 >= len(args) {
				exitWithErrorf("missing value for %s", args[index])
			}
			value := args[index+1]
			switch args[index] {
			case "--status":
				update.Status = &value
			case "--severity":
				update.Severity = &value
			case "--comment":
				update.Comment = &value
			case "--disclosure-date":
				update.DisclosureDate = &value
			default:
				exitWithErrorf("unknown security update option %q", args[index])
			}
			index++
		}
		before, err := store.SecurityReportRecord(context.Background(), args[1])
		if err != nil {
			exitWithErrorf("read security report metadata: %v", err)
		}
		after, err := store.UpdateSecurityReport(context.Background(), args[1], update, time.Now().UTC())
		if err != nil {
			exitWithErrorf("update security report: %v", err)
		}
		notifyResearcherSecurityStatus(configuration, store, before, after)
		log.Printf("INFO security.report_updated tracking_id=%s old_status=%s new_status=%s", args[1], before.Status, after.Status)
		_, _ = consolePrintf("Security report %s updated: status=%s severity=%s\n", args[1], after.Status, after.Severity)
	default:
		exitWithErrorf("unknown security maintenance action %q", args[0])
	}
}

func notifyResearcherSecurityStatus(configuration *config.ServerConfig, store *database.Store, before database.SecurityReportRecord, after database.SecurityReportMetadata) {
	if configuration == nil || store == nil || len(before.ContactEncrypted) < 12+16 {
		return
	}
	plaintext, usedPrevious, err := server.DecryptSecurityReportValue(before.ContactEncrypted, time.Now())
	if err != nil {
		return
	}
	if usedPrevious {
		key, decodeErr := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
		if decodeErr != nil || len(key) != 32 {
			wipeSecret(key)
			wipeSecret(plaintext)
			return
		}
		updated, encryptErr := encryptRotationValue(key, plaintext)
		wipeSecret(key)
		if encryptErr != nil {
			wipeSecret(plaintext)
			return
		}
		if err := store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), `UPDATE security_reports SET contact_enc=? WHERE tracking_id=? AND contact_enc=?`, updated, before.TrackingID, before.ContactEncrypted)
			return err
		}); err != nil {
			wipeSecret(plaintext)
			return
		}
	}
	defer func() {
		wipeSecret(plaintext)
	}()
	var contact struct {
		Email string `json:"email"`
		GPG   string `json:"researcher_gpg"`
	}
	if err := json.Unmarshal(plaintext, &contact); err != nil || strings.TrimSpace(contact.Email) == "" {
		return
	}
	settings := configuration.Server.Notifications.Email
	smtpConfig := settings.SMTP
	if strings.TrimSpace(smtpConfig.Host) == "" {
		var found bool
		smtpConfig, found = detectSMTP(settings.SMTP, settings.From, settings.ReplyTo, configuration.Server.FQDN)
		if !found {
			return
		}
	}
	transport := notification.NewSMTP(notification.SMTPConfig{
		Host: smtpConfig.Host, Port: smtpConfig.Port, Username: smtpConfig.Username,
		Password: smtpConfig.Password, TLS: smtpConfig.TLS, FromName: settings.From.Name,
		FromEmail: settings.From.Email, ReplyTo: settings.ReplyTo, FQDN: configuration.Server.FQDN,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = transport.TestConnection(ctx)
	cancel()
	if err != nil {
		return
	}
	comment := strings.TrimSpace(after.ResearcherComment)
	rendered, err := renderConfiguredEmail(configuration, "security_report_status", map[string]string{
		"tracking_id": after.TrackingID, "old_status": before.Status,
		"new_status": after.Status, "researcher_comment": comment,
	})
	if err != nil {
		log.Printf("WARN security report status email template failed tracking_id=%s", after.TrackingID)
		return
	}
	logTemplateWarnings(rendered.Warnings)
	message, err := securityReportStatusMessage(contact.Email, contact.GPG, rendered)
	if err != nil {
		log.Printf("WARN security report status email encryption failed tracking_id=%s", after.TrackingID)
		return
	}
	ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := transport.Send(ctx, message); err != nil {
		log.Printf("WARN security report status email failed tracking_id=%s", after.TrackingID)
	}
}

func securityReportStatusMessage(email, researcherPublicKey string, rendered notification.RenderedTemplate) (notification.Message, error) {
	message := notification.Message{To: email, Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML}
	if strings.TrimSpace(researcherPublicKey) == "" {
		return message, nil
	}
	contents := []byte("Subject: " + rendered.Subject + "\n\n" + rendered.Text)
	ciphertext, err := pgp.EncryptArmored([]byte(researcherPublicKey), contents)
	wipeSecret(contents)
	if err != nil {
		return notification.Message{}, err
	}
	return notification.Message{To: email, Subject: "Encrypted security report status update", Text: string(ciphertext)}, nil
}

func authorizeSecurityMaintenance(configuration *config.ServerConfig) bool {
	if paths.IsSystemMode() {
		return true
	}
	if configuration == nil || strings.TrimSpace(configuration.Server.Token) == "" {
		return false
	}
	provided, err := readSecretPrompt(serverT("setup.prompts.operator_token"))
	return err == nil && token.ConstantTimeEqual(provided, configuration.Server.Token)
}

func openConfiguredDatabase(configuration *config.ServerConfig) (*database.Store, error) {
	if configuration == nil {
		return nil, fmt.Errorf("configuration is unavailable")
	}
	maxLifetime, err := units.ParseDuration(configuration.Server.Database.Pool.MaxLifetime, units.Minute)
	if err != nil {
		return nil, fmt.Errorf("invalid database pool max_lifetime")
	}
	maxIdleTime, err := units.ParseDuration(configuration.Server.Database.Pool.MaxIdleTime, units.Minute)
	if err != nil {
		return nil, fmt.Errorf("invalid database pool max_idle_time")
	}
	pool := database.PoolConfig{MaxOpen: configuration.Server.Database.Pool.MaxOpen, MaxIdle: configuration.Server.Database.Pool.MaxIdle, MaxLifetime: maxLifetime, MaxIdleTime: maxIdleTime}
	return openDatabaseWithPool(configuration, pool)
}

func openDatabaseWithPool(configuration *config.ServerConfig, pool database.PoolConfig) (*database.Store, error) {
	if configuration == nil {
		return nil, fmt.Errorf("configuration is unavailable")
	}
	connectionString, err := configuration.Server.Database.ConnectionString()
	if err != nil {
		return nil, fmt.Errorf("invalid database connection: %w", err)
	}
	switch strings.ToLower(configuration.Server.Database.Driver) {
	case "sqlite":
		filename, err := sqlitePath(connectionString)
		if err != nil {
			return nil, err
		}
		return database.OpenSQLite(filename, pool)
	case "libsql", "turso":
		return database.OpenLibSQL(connectionString, configuration.Server.Database.Token, pool)
	case "postgres":
		return database.OpenPostgres(connectionString, pool)
	case "mysql":
		return database.OpenMySQL(connectionString, pool)
	case "mssql":
		return database.OpenMSSQL(connectionString, pool)
	default:
		return nil, fmt.Errorf("unsupported database driver %q", configuration.Server.Database.Driver)
	}
}

func parseSecurityExportArgs(args []string) (trackingID, output string) {
	if len(args) == 1 {
		return args[0], ""
	}
	if len(args) == 3 && args[1] == "--output" {
		return args[0], args[2]
	}
	exitWithErrorf("%s", serverUsage("%s --maintenance security export TRACKING_ID [--output FILE]", binaryName()))
	return "", ""
}

func printSecurityReportMetadata(report database.SecurityReportMetadata) {
	_, _ = consolePrintf("Tracking ID: %s\nStatus: %s\nSeverity: %s\nComponent: %s\nCreated: %s\nUpdated: %s\nClosed: %s\n",
		report.TrackingID, report.Status, report.Severity, report.Component, report.CreatedAt, report.UpdatedAt, report.ClosedAt)
}
