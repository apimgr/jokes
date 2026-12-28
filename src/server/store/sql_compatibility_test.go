package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDatabaseCompatibilityBoundaries(t *testing.T) {
	cases := []struct {
		name          string
		urlEnv        string
		tokenEnv      string
		open          func(string, string) (*Store, error)
		dialect       sqlDialect
		epochType     string
		timestampType string
		booleanType   string
	}{
		{name: "sqlite", open: func(_ string, _ string) (*Store, error) {
			return OpenSQLite(filepath.Join(t.TempDir(), "compatibility.db"), PoolConfig{})
		}, dialect: dialectSQLite, epochType: "integer", timestampType: "timestamp", booleanType: "integer"},
		{name: "libsql", urlEnv: "JOKES_TEST_LIBSQL_URL", tokenEnv: "JOKES_TEST_LIBSQL_TOKEN", open: openLibSQLCompatibility, dialect: dialectLibSQL, epochType: "integer", timestampType: "timestamp", booleanType: "integer"},
		{name: "postgres", urlEnv: "JOKES_TEST_POSTGRES_DSN", open: openPostgresCompatibility, dialect: dialectPostgres, epochType: "bigint", timestampType: "timestamp without time zone", booleanType: "boolean"},
		{name: "mysql", urlEnv: "JOKES_TEST_MYSQL_DSN", open: openMySQLCompatibility, dialect: dialectMySQL, epochType: "bigint", timestampType: "datetime", booleanType: "tinyint"},
		{name: "mariadb", urlEnv: "JOKES_TEST_MARIADB_DSN", open: openMySQLCompatibility, dialect: dialectMySQL, epochType: "bigint", timestampType: "datetime", booleanType: "tinyint"},
		{name: "mssql", urlEnv: "JOKES_TEST_MSSQL_DSN", open: openMSSQLCompatibility, dialect: dialectMSSQL, epochType: "bigint", timestampType: "datetime2", booleanType: "bit"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			url, token := "", ""
			if test.urlEnv != "" {
				url = os.Getenv(test.urlEnv)
				if url == "" {
					t.Skip("set " + test.urlEnv + " to run this database compatibility case")
				}
				if test.tokenEnv != "" {
					token = os.Getenv(test.tokenEnv)
				}
			}
			database, err := openDatabaseCompatibilityWithRetry(test.open, url, token)
			if err != nil {
				t.Fatalf("open database: %v", err)
			}
			defer func() { _ = database.Close() }()
			checkDatabaseCompatibility(t, database, test.dialect, test.epochType, test.timestampType, test.booleanType)
		})
	}
}

func openDatabaseCompatibilityWithRetry(open func(string, string) (*Store, error), url, token string) (*Store, error) {
	deadline := time.Now().Add(2 * time.Minute)
	var lastError error
	for time.Now().Before(deadline) {
		database, err := open(url, token)
		if err == nil {
			return database, nil
		}
		lastError = err
		time.Sleep(2 * time.Second)
	}
	return nil, lastError
}

func checkDatabaseCompatibility(t *testing.T, database *Store, dialect sqlDialect, epochType, timestampType, booleanType string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	table := fmt.Sprintf("jokes_compat_%d", time.Now().UTC().UnixNano())
	statement := "CREATE TABLE IF NOT EXISTS " + table + " (id INTEGER PRIMARY KEY AUTOINCREMENT, epoch INTEGER NOT NULL, happened_at TIMESTAMP NOT NULL, enabled INTEGER NOT NULL DEFAULT 1)"
	if _, err := database.writeDB.ExecContext(ctx, statement); err != nil {
		t.Fatalf("create compatibility table: %v", err)
	}
	defer func() { _, _ = database.writeDB.ExecContext(context.Background(), "DROP TABLE "+table) }()

	columns := databaseColumnTypes(t, ctx, database, table)
	for column, expected := range map[string]string{"epoch": epochType, "happened_at": timestampType, "enabled": booleanType} {
		if actual := strings.ToLower(columns[column]); actual != expected {
			t.Fatalf("%s column type = %q, want %q", column, actual, expected)
		}
	}

	for _, boundary := range []struct {
		seconds int64
		utc     string
	}{
		{seconds: 2147483647, utc: "2038-01-19T03:14:07Z"},
		{seconds: 2147483648, utc: "2038-01-19T03:14:08Z"},
		{seconds: 2208988800, utc: "2040-01-01T00:00:00Z"},
		{seconds: 253402300799, utc: "9999-12-31T23:59:59Z"},
	} {
		value := time.Unix(boundary.seconds, 0).UTC()
		if _, err := database.writeDB.ExecContext(ctx, "INSERT INTO "+table+" (epoch, happened_at, enabled) VALUES (?, ?, ?)", boundary.seconds, value, database.sqlBoolean(true)); err != nil {
			t.Fatalf("insert epoch %d: %v", boundary.seconds, err)
		}
		var epoch int64
		var happenedAt any
		var enabled bool
		if err := database.readDB.QueryRowContext(ctx, "SELECT epoch, happened_at, enabled FROM "+table+" WHERE epoch = ?", boundary.seconds).Scan(&epoch, &happenedAt, &enabled); err != nil {
			t.Fatalf("read epoch %d: %v", boundary.seconds, err)
		}
		if epoch != boundary.seconds {
			t.Fatalf("stored epoch = %d, want %d", epoch, boundary.seconds)
		}
		if !enabled {
			t.Fatalf("stored enabled value is false for epoch %d", boundary.seconds)
		}
		if got := databaseTime(happenedAt); got != boundary.utc {
			t.Fatalf("stored UTC time = %q, want %q", got, boundary.utc)
		}
	}
}

func databaseColumnTypes(t *testing.T, ctx context.Context, database *Store, table string) map[string]string {
	t.Helper()
	rows, err := database.readDB.QueryContext(ctx, "PRAGMA table_info("+quoteIdentifier(table)+")")
	if err != nil {
		t.Fatalf("read compatibility table schema: %v", err)
	}
	defer func() { _ = rows.Close() }()
	columns := make(map[string]string)
	for rows.Next() {
		var ordinal, nullable, primary int64
		var name, dataType string
		var defaultValue sql.NullString
		if err := rows.Scan(&ordinal, &name, &dataType, &nullable, &defaultValue, &primary); err != nil {
			t.Fatalf("scan compatibility table schema: %v", err)
		}
		columns[name] = dataType
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate compatibility table schema: %v", err)
	}
	return columns
}

func databaseTime(value any) string {
	var text string
	switch value := value.(type) {
	case time.Time:
		return value.UTC().Format(time.RFC3339)
	case string:
		text = value
	case []byte:
		text = string(value)
	default:
		return fmt.Sprint(value)
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed.UTC().Format(time.RFC3339)
		}
	}
	return text
}

func openPostgresCompatibility(url, _ string) (*Store, error) {
	return OpenPostgres(url, PoolConfig{})
}

func openLibSQLCompatibility(url, token string) (*Store, error) {
	return OpenLibSQL(url, token, PoolConfig{})
}

func openMySQLCompatibility(url, _ string) (*Store, error) {
	return OpenMySQL(url, PoolConfig{})
}

func openMSSQLCompatibility(url, _ string) (*Store, error) {
	return OpenMSSQL(url, PoolConfig{})
}
