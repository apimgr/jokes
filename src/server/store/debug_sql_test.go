package store

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/metrics"
)

func TestDebugSQLLogsBoundedMetadataWithoutQueryText(t *testing.T) {
	query := `SELECT * FROM owners WHERE email = 'person@example.test' AND token = 'secret''value'`
	previousWriter := log.Writer()
	previousEnabled := debugQueryLogging.Load()
	var output bytes.Buffer
	log.SetOutput(&output)
	SetDebugQueryLogging(true)
	t.Cleanup(func() {
		SetDebugQueryLogging(previousEnabled)
		log.SetOutput(previousWriter)
	})
	debugSQL(query, 2, time.Now(), 3, nil)
	got := output.String()
	for _, unexpected := range []string{"SELECT", "person@example.test", "secret", "sql="} {
		if strings.Contains(got, unexpected) {
			t.Fatalf("debug SQL log contains query text %q: %s", unexpected, got)
		}
	}
	for _, expected := range []string{"operation=select", "table=owners", "args=2", "rows=3", "error=false"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("debug SQL log is missing %q: %s", expected, got)
		}
	}
}

func TestDebugSQLOmitsRowCountForResultSetQueries(t *testing.T) {
	previousWriter := log.Writer()
	previousEnabled := debugQueryLogging.Load()
	var output bytes.Buffer
	log.SetOutput(&output)
	SetDebugQueryLogging(true)
	t.Cleanup(func() {
		SetDebugQueryLogging(previousEnabled)
		log.SetOutput(previousWriter)
	})
	debugSQL("SELECT id FROM owners", 0, time.Now(), -1, nil)
	if strings.Contains(output.String(), "rows=") {
		t.Fatalf("result-set debug log contains a row count: %s", output.String())
	}
	for _, expected := range []string{"operation=select", "table=owners", "duration_ms=", "error=false"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("result-set debug log is missing %q: %s", expected, output.String())
		}
	}
}

func TestDatabaseMetricLabelsUseBoundedSQLMetadata(t *testing.T) {
	tests := []struct {
		query string
		op    string
		table string
	}{
		{`SELECT id FROM owners WHERE email = 'private@example.test'`, "select", "owners"},
		{`INSERT OR IGNORE INTO srv_api_tokens(owner_id) VALUES (?)`, "insert", "api_tokens"},
		{`UPDATE scheduler_tasks SET enabled = ? WHERE id = ?`, "update", "scheduler_tasks"},
		{`DELETE FROM security_reports WHERE id = ?`, "delete", "security_reports"},
		{`CREATE TABLE private_name(secret TEXT)`, "other", "other"},
		{`SELECT id FROM operator_private_table WHERE id = ?`, "select", "other"},
	}
	for _, test := range tests {
		op, table := databaseMetricLabels(test.query)
		if op != test.op || table != test.table {
			t.Errorf("databaseMetricLabels(%q) = (%q, %q), want (%q, %q)", test.query, op, table, test.op, test.table)
		}
	}
}

func TestSafeDebugTableLabelUsesSchemaAllowlist(t *testing.T) {
	if got := safeDebugTableLabel("owners"); got != "owners" {
		t.Fatalf("known table label = %q, want owners", got)
	}
	if got := safeDebugTableLabel("operator_secret_table"); got != "other" {
		t.Fatalf("unknown table label = %q, want other", got)
	}
}

func TestStoreMetricsInstrumentExecutedStatements(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "metrics.db"), PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	recorder, err := metrics.New(metrics.MetricsOptions{Project: "jokes", StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	SetMetrics(recorder)
	defer SetMetrics(nil)
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var id string
		err := db.QueryRowContext(ctx, `SELECT id FROM owners WHERE id = ?`, "owner-1").Scan(&id)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO owners(id) VALUES (?)`, "owner-1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	recorder.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()
	for _, expected := range []string{
		`jokes_db_queries_total{operation="select",table="owners"} 1`,
		`jokes_db_queries_total{operation="insert",table="owners"} 1`,
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("statement metric missing %q: %s", expected, body)
		}
	}
}
