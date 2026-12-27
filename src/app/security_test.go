package app

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
	database "github.com/apimgr/jokes/src/server/store"
)

func TestParseSecurityExportArgs(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		trackingID string
		output     string
	}{
		{name: "default path", args: []string{"report-1"}, trackingID: "report-1", output: ""},
		{name: "explicit stdout", args: []string{"report-2", "--output", "-"}, trackingID: "report-2", output: "-"},
		{name: "explicit file", args: []string{"report-3", "--output", "report.asc"}, trackingID: "report-3", output: "report.asc"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			trackingID, output := parseSecurityExportArgs(test.args)
			if trackingID != test.trackingID || output != test.output {
				t.Fatalf("parseSecurityExportArgs() = %q, %q; want %q, %q", trackingID, output, test.trackingID, test.output)
			}
		})
	}
}

func TestPrintSecurityReportMetadata(t *testing.T) {
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	printSecurityReportMetadata(database.SecurityReportMetadata{
		TrackingID: "report-1", Status: "triaged", Severity: "high", Component: "server", CreatedAt: "created", UpdatedAt: "updated", ClosedAt: "closed",
	})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = original
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	for _, want := range []string{"Tracking ID: report-1", "Status: triaged", "Severity: high", "Component: server", "Created: created", "Updated: updated", "Closed: closed"} {
		if !bytes.Contains(output.Bytes(), []byte(want)) {
			t.Errorf("metadata output %q omits %q", output.String(), want)
		}
	}
}

func TestOpenConfiguredDatabaseRejectsInvalidConfiguration(t *testing.T) {
	if _, err := openConfiguredDatabase(nil); err == nil {
		t.Fatal("nil configuration was accepted")
	}
	configuration := &config.ServerConfig{}
	if _, err := openConfiguredDatabase(configuration); err == nil {
		t.Fatal("invalid max_lifetime was accepted")
	}
	configuration.Server.Database.Pool.MaxLifetime = "1h"
	configuration.Server.Database.Pool.MaxIdleTime = "invalid"
	if _, err := openConfiguredDatabase(configuration); err == nil {
		t.Fatal("invalid max_idle_time was accepted")
	}
	configuration.Server.Database.Pool.MaxIdleTime = "1m"
	configuration.Server.Database.Driver = "unknown"
	if _, err := openConfiguredDatabase(configuration); err == nil {
		t.Fatal("unsupported database driver was accepted")
	}
}

func TestOpenDatabaseWithPoolRejectsConfiguredConnectionError(t *testing.T) {
	configuration := &config.ServerConfig{Server: config.ServerSettings{Database: config.DatabaseConfig{
		Driver: "sqlite", ConnectionError: "db.url must use a supported URL or driver's native connection form",
	}}}
	if _, err := openDatabaseWithPool(configuration, database.PoolConfig{}); err == nil || !strings.Contains(err.Error(), "db.url") {
		t.Fatalf("openDatabaseWithPool() error = %v, want the configured database connection error", err)
	}
}

func TestSecurityMaintenanceAuthorizationUsesRootMode(t *testing.T) {
	if !authorizeSecurityMaintenance(nil) {
		t.Fatal("root should be authorized without a config token")
	}
}

func TestNotifyResearcherSecurityStatusIgnoresUnavailableContact(t *testing.T) {
	notifyResearcherSecurityStatus(nil, nil, database.SecurityReportRecord{}, database.SecurityReportMetadata{})
	notifyResearcherSecurityStatus(&config.ServerConfig{}, nil, database.SecurityReportRecord{}, database.SecurityReportMetadata{})
	notifyResearcherSecurityStatus(&config.ServerConfig{Server: config.ServerSettings{Security: config.SecurityConfig{EncryptionKey: "not-base64"}}}, nil, database.SecurityReportRecord{
		ContactEncrypted: []byte("encrypted-contact-data-long-enough"),
	}, database.SecurityReportMetadata{})
}
