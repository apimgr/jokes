package store

import (
	"strings"
	"testing"
)

func TestRewriteDialectDDL(t *testing.T) {
	statement := `CREATE TABLE IF NOT EXISTS owners (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')))`
	cases := []struct {
		dialect  sqlDialect
		contains []string
		omits    []string
	}{
		{dialectPostgres, []string{"CREATE TABLE IF NOT EXISTS srv_owners", "id TEXT PRIMARY KEY", "EXTRACT(EPOCH FROM NOW())"}, []string{"AUTOINCREMENT"}},
		{dialectMySQL, []string{"CREATE TABLE IF NOT EXISTS `srv_owners`", "id VARCHAR(255) PRIMARY KEY", "UNIX_TIMESTAMP()"}, nil},
		{dialectMSSQL, []string{"IF OBJECT_ID(N'dbo.srv_owners', N'U') IS NULL CREATE TABLE dbo.srv_owners", "id NVARCHAR(450) PRIMARY KEY", "DATEDIFF_BIG"}, []string{"IF NOT EXISTS"}},
	}
	for _, test := range cases {
		got := rewriteRemoteSQL(statement, test.dialect)
		for _, expected := range test.contains {
			if !strings.Contains(got, expected) {
				t.Errorf("dialect %d rewrite missing %q in %q", test.dialect, expected, got)
			}
		}
		for _, unexpected := range test.omits {
			if strings.Contains(got, unexpected) {
				t.Errorf("dialect %d rewrite retained %q in %q", test.dialect, unexpected, got)
			}
		}
	}
}

func TestRewriteMSSQLServerStateTimestamp(t *testing.T) {
	statement := `CREATE TABLE IF NOT EXISTS server_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`
	got := rewriteRemoteSQL(statement, dialectMSSQL)
	for _, expected := range []string{"srv_server_state", "updated_at DATETIME2 NOT NULL DEFAULT SYSUTCDATETIME()"} {
		if !strings.Contains(got, expected) {
			t.Errorf("MSSQL server_state DDL missing %q in %q", expected, got)
		}
	}
	bareTimestamp := rewriteRemoteSQL(`CREATE TABLE IF NOT EXISTS compatibility (happened_at TIMESTAMP NOT NULL)`, dialectMSSQL)
	if !strings.Contains(bareTimestamp, "happened_at DATETIME2 NOT NULL") || strings.Contains(bareTimestamp, "happened_at TIMESTAMP") {
		t.Fatalf("MSSQL timestamp without default does not use DATETIME2: %q", bareTimestamp)
	}
}

func TestRewriteRemoteIntegerWidthAndBooleanTypes(t *testing.T) {
	statement := `CREATE TABLE IF NOT EXISTS compatibility (id INTEGER PRIMARY KEY AUTOINCREMENT, epoch INTEGER NOT NULL, enabled INTEGER NOT NULL DEFAULT 1)`
	cases := []struct {
		dialect  sqlDialect
		contains []string
	}{
		{dialectPostgres, []string{"id BIGSERIAL PRIMARY KEY", "epoch BIGINT NOT NULL", "enabled BOOLEAN NOT NULL DEFAULT TRUE"}},
		{dialectMySQL, []string{"id BIGINT AUTO_INCREMENT PRIMARY KEY", "epoch BIGINT NOT NULL", "enabled TINYINT(1) NOT NULL DEFAULT 1"}},
		{dialectMSSQL, []string{"id BIGINT IDENTITY(1,1) PRIMARY KEY", "epoch BIGINT NOT NULL", "enabled BIT NOT NULL DEFAULT 1"}},
	}
	for _, test := range cases {
		got := rewriteRemoteSQL(statement, test.dialect)
		for _, expected := range test.contains {
			if !strings.Contains(got, expected) {
				t.Errorf("dialect %d rewrite missing %q in %q", test.dialect, expected, got)
			}
		}
	}
}

func TestRewriteMySQLServerStateUsesDATETIME(t *testing.T) {
	statement := `CREATE TABLE IF NOT EXISTS server_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`
	got := rewriteRemoteSQL(statement, dialectMySQL)
	if !strings.Contains(got, "updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP") || strings.Contains(got, "updated_at TIMESTAMP") {
		t.Fatalf("MySQL server_state DDL does not use DATETIME: %q", got)
	}
	bareTimestamp := rewriteRemoteSQL(`CREATE TABLE IF NOT EXISTS compatibility (happened_at TIMESTAMP NOT NULL)`, dialectMySQL)
	if !strings.Contains(bareTimestamp, "happened_at DATETIME NOT NULL") || strings.Contains(bareTimestamp, "happened_at TIMESTAMP") {
		t.Fatalf("MySQL timestamp without default does not use DATETIME: %q", bareTimestamp)
	}
}

func TestStoreSQLBooleanUsesPostgresNativeBoolean(t *testing.T) {
	postgres := (&Store{dialect: dialectPostgres}).sqlBoolean(true)
	if value, ok := postgres.(bool); !ok || !value {
		t.Fatalf("PostgreSQL boolean = %#v (%T), want true bool", postgres, postgres)
	}
	for _, dialect := range []sqlDialect{dialectSQLite, dialectLibSQL, dialectMySQL, dialectMSSQL} {
		value := (&Store{dialect: dialect}).sqlBoolean(true)
		if integer, ok := value.(int); !ok || integer != 1 {
			t.Errorf("dialect %d boolean = %#v (%T), want integer 1", dialect, value, value)
		}
	}
}

func TestRewriteMSSQLUpsert(t *testing.T) {
	query := `INSERT INTO scheduler_tasks(id, name, enabled) VALUES(?, ?, ?) ON CONFLICT(id) DO UPDATE SET name = excluded.name, enabled = excluded.enabled`
	got := rewriteRemoteSQL(query, dialectMSSQL)
	for _, expected := range []string{"MERGE INTO dbo.srv_scheduler_tasks WITH (HOLDLOCK) AS target", "@p1 AS id", "WHEN MATCHED THEN UPDATE SET name = source.name", "WHEN NOT MATCHED THEN INSERT"} {
		if !strings.Contains(got, expected) {
			t.Errorf("MSSQL upsert missing %q in %q", expected, got)
		}
	}
	query = `INSERT INTO rate_limits(key, count) VALUES(?, 1) ON CONFLICT(key) DO UPDATE SET count = count + 1`
	got = rewriteRemoteSQL(query, dialectMSSQL)
	if !strings.Contains(got, "count = target.count + 1") {
		t.Errorf("MSSQL arithmetic upsert target is not qualified: %q", got)
	}
}

func TestRewriteMySQLActiveTokenIndex(t *testing.T) {
	query := `CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_primary ON api_tokens(owner_id) WHERE kind = 'primary' AND revoked_at IS NULL`
	got := rewriteRemoteSQL(query, dialectMySQL)
	for _, expected := range []string{"CREATE UNIQUE INDEX `srv_idx_api_tokens_primary`", "ON `srv_api_tokens`(primary_owner_id)"} {
		if !strings.Contains(got, expected) {
			t.Errorf("MySQL active-token index missing %q in %q", expected, got)
		}
	}
}

func TestRewriteCatalogQueries(t *testing.T) {
	columns := rewriteRemoteSQL("PRAGMA table_info(owners)", dialectPostgres)
	if !strings.Contains(columns, "information_schema.columns") || !strings.Contains(columns, "srv_owners") {
		t.Fatalf("column metadata rewrite = %q", columns)
	}
	empty := rewriteRemoteSQL("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> ?", dialectMSSQL)
	if !strings.Contains(empty, "information_schema.tables") || !strings.Contains(empty, "name <> @p1") {
		t.Fatalf("empty check rewrite = %q", empty)
	}
}

func TestRewriteMySQLQuotedIdentifiers(t *testing.T) {
	got := rewriteRemoteSQL(`SELECT "value" FROM "owners" WHERE "id" = ?`, dialectMySQL)
	if want := "SELECT `value` FROM `srv_owners` WHERE `id` = ?"; got != want {
		t.Fatalf("MySQL identifier rewrite = %q, want %q", got, want)
	}
}

func TestRewriteMSSQLLimitAndScalarMax(t *testing.T) {
	query := rewriteRemoteSQL(`SELECT * FROM scheduler_history ORDER BY started_at DESC LIMIT ?`, dialectMSSQL)
	if want := "FETCH NEXT @p1 ROWS ONLY"; !strings.Contains(query, want) {
		t.Fatalf("MSSQL limit rewrite = %q, missing %q", query, want)
	}
	query = rewriteRemoteSQL(`INSERT INTO rate_limits(key, window_start) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET window_start = MAX(rate_limits.window_start, excluded.window_start)`, dialectMSSQL)
	if !strings.Contains(query, "CASE WHEN target.window_start > source.window_start THEN target.window_start ELSE source.window_start END") {
		t.Fatalf("MSSQL scalar MAX rewrite = %q", query)
	}
	if strings.Contains(query, "rate_limits.window_start") {
		t.Fatalf("MSSQL scalar MAX retained the logical table qualifier: %q", query)
	}
}
