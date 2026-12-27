package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
)

var applicationTables = map[string]struct{}{
	"app_secrets": {}, "server_state": {}, "update_check_state": {}, "rate_limits": {}, "ip_blocks": {}, "audit_log": {}, "scheduler_tasks": {},
	"scheduler_history": {}, "backups": {}, "owners": {}, "api_tokens": {},
	"joke_public_ids": {}, "security_reports": {}, "captcha_challenges": {},
	"security_thanks": {}, "health_request_totals": {}, "health_request_buckets": {},
	"security_pgp_key_metadata": {}, "pgp_private_exports": {}, "pgp_key_metadata": {},
}

var applicationIndexes = map[string]struct{}{
	"idx_rate_limits_window": {}, "idx_ip_blocks_expires": {}, "idx_api_tokens_owner": {}, "idx_api_tokens_expiry": {},
	"idx_security_reports_status": {}, "idx_security_reports_closed": {},
	"idx_scheduler_history_task": {},
}

// databaseObjectName is the sole remote table/index naming rule.
func databaseObjectName(remote bool, name string) string {
	if !remote || strings.HasPrefix(name, "srv_") {
		return name
	}
	if _, ok := applicationTables[name]; ok {
		return "srv_" + name
	}
	if _, ok := applicationIndexes[name]; ok || strings.HasPrefix(name, "idx_") {
		return "srv_" + name
	}
	if name == "restore_seed_lock" {
		return "srv_" + name
	}
	return name
}

// prefixRemoteSQL rewrites only identifier positions that introduce an SQL
// table or index, leaving quoted values and SQLite system objects untouched.
func prefixRemoteSQL(query string) string {
	tokens := sqlTokens(query)
	creatingIndex := isCreateIndexStatement(tokens)
	for index := 0; index < len(tokens); index++ {
		keyword := strings.ToUpper(tokens[index].text)
		switch keyword {
		case "FROM", "JOIN", "INTO", "UPDATE", "REFERENCES", "TABLE":
			nameIndex := nextIdentifier(tokens, index+1)
			if nameIndex >= 0 {
				tokens[nameIndex].text = databaseObjectName(true, unquoteIdentifier(tokens[nameIndex].text))
			}
		case "INDEX":
			nameIndex := nextIdentifier(tokens, index+1)
			if nameIndex >= 0 {
				tokens[nameIndex].text = databaseObjectName(true, unquoteIdentifier(tokens[nameIndex].text))
			}
		case "ON":
			if creatingIndex {
				nameIndex := nextIdentifier(tokens, index+1)
				if nameIndex >= 0 {
					tokens[nameIndex].text = databaseObjectName(true, unquoteIdentifier(tokens[nameIndex].text))
				}
			}
		case "PRAGMA":
			tableInfo := index + 1
			for tableInfo < len(tokens) && strings.TrimSpace(tokens[tableInfo].text) == "" {
				tableInfo++
			}
			if tableInfo < len(tokens) && strings.EqualFold(tokens[tableInfo].text, "table_info") {
				argument := tableInfo + 1
				for argument < len(tokens) && tokens[argument].text != "(" {
					argument++
				}
				argument++
				for argument < len(tokens) && strings.TrimSpace(tokens[argument].text) == "" {
					argument++
				}
				if argument < len(tokens) {
					tokens[argument].text = databaseObjectName(true, unquoteIdentifier(tokens[argument].text))
				}
			}
		}
	}
	var rewritten strings.Builder
	for _, token := range tokens {
		rewritten.WriteString(token.text)
	}
	return rewritten.String()
}

func isCreateIndexStatement(tokens []sqlToken) bool {
	var words []string
	for _, token := range tokens {
		if strings.TrimSpace(token.text) == "" {
			continue
		}
		if len(token.text) == 0 || !isSQLIdentifier(token.text[0]) {
			return false
		}
		words = append(words, strings.ToUpper(token.text))
		if len(words) == 3 {
			break
		}
	}
	if len(words) < 2 || words[0] != "CREATE" {
		return false
	}
	return words[1] == "INDEX" || len(words) == 3 && (words[1] == "UNIQUE" && words[2] == "INDEX" || words[1] == "TEMP" && words[2] == "INDEX" || words[1] == "TEMPORARY" && words[2] == "INDEX")
}

type sqlToken struct {
	text string
}

func sqlTokens(query string) []sqlToken {
	var tokens []sqlToken
	for index := 0; index < len(query); {
		start := index
		current := query[index]
		switch {
		case current == '\'' || current == '"' || current == '`' || current == '[':
			closing := current
			if current == '[' {
				closing = ']'
			}
			index++
			for index < len(query) {
				if query[index] == closing {
					index++
					if closing != ']' && index < len(query) && query[index] == closing {
						index++
						continue
					}
					break
				}
				index++
			}
		case current == '-' && index+1 < len(query) && query[index+1] == '-':
			index += 2
			for index < len(query) && query[index] != '\n' {
				index++
			}
		case current == '/' && index+1 < len(query) && query[index+1] == '*':
			index += 2
			for index+1 < len(query) && (query[index] != '*' || query[index+1] != '/') {
				index++
			}
			if index+1 < len(query) {
				index += 2
			}
		case isSQLIdentifier(current):
			index++
			for index < len(query) && isSQLIdentifier(query[index]) {
				index++
			}
		default:
			index++
		}
		tokens = append(tokens, sqlToken{text: query[start:index]})
	}
	return tokens
}

func isSQLIdentifier(value byte) bool {
	return value == '_' || value == '$' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}

func unquoteIdentifier(value string) string {
	if len(value) >= 2 {
		first, last := value[0], value[len(value)-1]
		if (first == '"' && last == '"') || (first == '`' && last == '`') || (first == '[' && last == ']') || (first == '\'' && last == '\'') {
			return strings.ReplaceAll(value[1:len(value)-1], string([]byte{first, first}), string(first))
		}
	}
	return value
}

func nextIdentifier(tokens []sqlToken, start int) int {
	for index := start; index < len(tokens); index++ {
		value := tokens[index].text
		if strings.TrimSpace(value) == "" || value == "(" {
			continue
		}
		if len(value) > 0 && (isSQLIdentifier(value[0]) || value[0] == '"' || value[0] == '`' || value[0] == '[') {
			upper := strings.ToUpper(value)
			if upper == "IF" || upper == "NOT" || upper == "EXISTS" || upper == "TEMP" || upper == "TEMPORARY" {
				continue
			}
			return index
		}
		return -1
	}
	return -1
}

type prefixedConnector struct {
	connector driver.Connector
	readOnly  bool
}

func (connector prefixedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := connector.connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return prefixedConn{Conn: connection, readOnly: connector.readOnly}, nil
}

func (connector prefixedConnector) Driver() driver.Driver {
	return prefixedDriver{driver: connector.connector.Driver(), readOnly: connector.readOnly}
}

type prefixedDriver struct {
	driver   driver.Driver
	readOnly bool
}

func (driver prefixedDriver) Open(name string) (driver.Conn, error) {
	connection, err := driver.driver.Open(name)
	if err != nil {
		return nil, err
	}
	return prefixedConn{Conn: connection, readOnly: driver.readOnly}, nil
}

type prefixedConn struct {
	driver.Conn
	readOnly bool
}

func (connection prefixedConn) Prepare(query string) (driver.Stmt, error) {
	if connection.readOnly && !isReadOnlySQL(query) {
		return nil, errors.New("libSQL read pool rejects write statements")
	}
	return connection.Conn.Prepare(prefixRemoteSQL(query))
}

func (connection prefixedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if connection.readOnly && !isReadOnlySQL(query) {
		return nil, errors.New("libSQL read pool rejects write statements")
	}
	if preparer, ok := connection.Conn.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, prefixRemoteSQL(query))
	}
	return connection.Prepare(query)
}

func (connection prefixedConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := connection.Conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, options)
	}
	//lint:ignore SA1019 Some wrapped drivers expose only the required legacy Conn.Begin method.
	//nolint:staticcheck // Some wrapped drivers expose only the required legacy Conn.Begin method.
	return connection.Conn.Begin()
}

func (connection prefixedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if connection.readOnly && !isReadOnlySQL(query) {
		return nil, errors.New("libSQL read pool rejects write statements")
	}
	query = prefixRemoteSQL(query)
	if executor, ok := connection.Conn.(driver.ExecerContext); ok {
		return executor.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (connection prefixedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if connection.readOnly && !isReadOnlySQL(query) {
		return nil, errors.New("libSQL read pool rejects write statements")
	}
	query = prefixRemoteSQL(query)
	if querier, ok := connection.Conn.(driver.QueryerContext); ok {
		return querier.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func isReadOnlySQL(query string) bool {
	tokens := sqlTokens(query)
	for _, token := range tokens {
		if strings.TrimSpace(token.text) == "" {
			continue
		}
		keyword := strings.ToUpper(token.text)
		return keyword == "SELECT" || keyword == "PRAGMA" || keyword == "EXPLAIN" || keyword == "VALUES"
	}
	return false
}

func (connection prefixedConn) Ping(ctx context.Context) error {
	if pinger, ok := connection.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (connection prefixedConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := connection.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

func (connection prefixedConn) ResetSession(ctx context.Context) error {
	if resetter, ok := connection.Conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (connection prefixedConn) IsValid() bool {
	if validator, ok := connection.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}
