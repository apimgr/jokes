package store

import (
	"strings"
	"testing"
)

func TestPrefixRemoteSQLMapsApplicationTablesAndIndexes(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{input: `CREATE TABLE IF NOT EXISTS owners (id TEXT REFERENCES api_tokens(id))`, want: `CREATE TABLE IF NOT EXISTS srv_owners (id TEXT REFERENCES srv_api_tokens(id))`},
		{input: `SELECT value FROM server_state WHERE key = ?`, want: `SELECT value FROM srv_server_state WHERE key = ?`},
		{input: `SELECT latest_version FROM update_check_state WHERE id = 'server'`, want: `SELECT latest_version FROM srv_update_check_state WHERE id = 'server'`},
		{input: `INSERT INTO "security_reports" (tracking_id) VALUES (?)`, want: `INSERT INTO srv_security_reports (tracking_id) VALUES (?)`},
		{input: `UPDATE security_pgp_key_metadata SET revoked = 1 WHERE id = 1`, want: `UPDATE srv_security_pgp_key_metadata SET revoked = 1 WHERE id = 1`},
		{input: `UPDATE scheduler_tasks SET enabled = 1`, want: `UPDATE srv_scheduler_tasks SET enabled = 1`},
		{input: `DELETE FROM ip_blocks WHERE expires_at < ?`, want: `DELETE FROM srv_ip_blocks WHERE expires_at < ?`},
		{input: `CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON audit_log(timestamp)`, want: `CREATE INDEX IF NOT EXISTS srv_idx_audit_timestamp ON srv_audit_log(timestamp)`},
		{input: `PRAGMA table_info('owners')`, want: `PRAGMA table_info(srv_owners)`},
	} {
		got := prefixRemoteSQL(test.input)
		if got != test.want {
			t.Errorf("prefixRemoteSQL(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestPrefixRemoteSQLPreservesStringsAndSystemTables(t *testing.T) {
	input := `SELECT 'FROM owners' AS example FROM sqlite_master WHERE name = 'owners' -- JOIN owners`
	got := prefixRemoteSQL(input)
	if got != input {
		t.Fatalf("system-table query was rewritten: %q", got)
	}
	if strings.Contains(got, "srv_") {
		t.Fatalf("unexpected remote name in query: %q", got)
	}
}

func TestReadOnlySQLRejectsWriteStatements(t *testing.T) {
	for _, query := range []string{`INSERT INTO owners(id) VALUES (?)`, `UPDATE owners SET id = ?`, `DELETE FROM owners`} {
		if isReadOnlySQL(query) {
			t.Errorf("isReadOnlySQL(%q) = true", query)
		}
	}
	for _, query := range []string{`SELECT * FROM owners`, `PRAGMA table_info(owners)`, `EXPLAIN SELECT 1`} {
		if !isReadOnlySQL(query) {
			t.Errorf("isReadOnlySQL(%q) = false", query)
		}
	}
}
