package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/config"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	mssql "github.com/microsoft/go-mssqldb"
)

type sqlDialect uint8

const (
	dialectSQLite sqlDialect = iota + 1
	dialectLibSQL
	dialectPostgres
	dialectMySQL
	dialectMSSQL
)

func OpenPostgres(databaseURL string, pool PoolConfig) (*Store, error) {
	configuration, err := pgx.ParseConfig(strings.TrimSpace(databaseURL))
	if err != nil {
		return nil, errors.New("PostgreSQL connection string is invalid")
	}
	return openRemoteSQL(stdlib.GetConnector(*configuration), dialectPostgres, pool, "PostgreSQL")
}

func OpenMySQL(databaseURL string, pool PoolConfig) (*Store, error) {
	value := strings.TrimSpace(databaseURL)
	var configuration *mysql.Config
	var err error
	if strings.HasPrefix(strings.ToLower(value), "mysql://") {
		parsed, parseErr := url.Parse(value)
		if parseErr != nil || parsed.Host == "" || parsed.User == nil {
			return nil, errors.New("MySQL URL is invalid")
		}
		configuration = mysql.NewConfig()
		configuration.User = parsed.User.Username()
		configuration.Passwd, _ = parsed.User.Password()
		configuration.Net = "tcp"
		configuration.Addr = parsed.Host
		configuration.DBName = strings.TrimPrefix(parsed.Path, "/")
		configuration.Params = make(map[string]string)
		for key, values := range parsed.Query() {
			if len(values) == 0 {
				continue
			}
			value := values[len(values)-1]
			if strings.EqualFold(key, "tls") {
				configuration.TLSConfig = value
			} else if strings.EqualFold(key, "parseTime") {
				configuration.ParseTime, err = config.ParseBool(value, false)
				if err != nil {
					return nil, errors.New("MySQL URL is invalid")
				}
			} else if strings.EqualFold(key, "loc") {
				configuration.Loc, err = time.LoadLocation(value)
				if err != nil {
					return nil, errors.New("MySQL URL is invalid")
				}
			} else if strings.EqualFold(key, "timeout") {
				configuration.Timeout, err = time.ParseDuration(value)
				if err != nil {
					return nil, errors.New("MySQL URL is invalid")
				}
			} else if strings.EqualFold(key, "readTimeout") {
				configuration.ReadTimeout, err = time.ParseDuration(value)
				if err != nil {
					return nil, errors.New("MySQL URL is invalid")
				}
			} else if strings.EqualFold(key, "writeTimeout") {
				configuration.WriteTimeout, err = time.ParseDuration(value)
				if err != nil {
					return nil, errors.New("MySQL URL is invalid")
				}
			} else {
				configuration.Params[key] = value
			}
		}
	} else {
		configuration, err = mysql.ParseDSN(value)
	}
	if err != nil {
		return nil, errors.New("MySQL connection string is invalid")
	}
	connector, err := mysql.NewConnector(configuration)
	if err != nil {
		return nil, fmt.Errorf("create MySQL connector: %w", err)
	}
	return openRemoteSQL(connector, dialectMySQL, pool, "MySQL")
}

func OpenMSSQL(databaseURL string, pool PoolConfig) (*Store, error) {
	connector, err := mssql.NewConnector(strings.TrimSpace(databaseURL))
	if err != nil {
		return nil, errors.New("MSSQL connection string is invalid")
	}
	return openRemoteSQL(connector, dialectMSSQL, pool, "MSSQL")
}

func openRemoteSQL(connector driver.Connector, dialect sqlDialect, pool PoolConfig, name string) (*Store, error) {
	if connector == nil {
		return nil, fmt.Errorf("%s connector is unavailable", name)
	}
	if pool.MaxOpen <= 0 {
		pool.MaxOpen = 25
	}
	if pool.MaxIdle < 0 || pool.MaxIdle > pool.MaxOpen {
		pool.MaxIdle = 5
	}
	if pool.MaxIdle == 0 {
		pool.MaxIdle = 5
	}
	if pool.MaxLifetime <= 0 {
		pool.MaxLifetime = 5 * time.Minute
	}
	if pool.MaxIdleTime <= 0 {
		pool.MaxIdleTime = time.Minute
	}
	wrapped := sqlDialectConnector{connector: connector, dialect: dialect}
	writeDB := sql.OpenDB(debugConnector{Connector: wrapped})
	writeDB.SetMaxOpenConns(pool.MaxOpen)
	writeDB.SetMaxIdleConns(pool.MaxIdle)
	writeDB.SetConnMaxLifetime(pool.MaxLifetime)
	writeDB.SetConnMaxIdleTime(pool.MaxIdleTime)
	readDB := sql.OpenDB(debugConnector{Connector: wrapped})
	readDB.SetMaxOpenConns(pool.MaxOpen)
	readDB.SetMaxIdleConns(pool.MaxIdle)
	readDB.SetConnMaxLifetime(pool.MaxLifetime)
	readDB.SetConnMaxIdleTime(pool.MaxIdleTime)
	store := &Store{writeDB: writeDB, readDB: readDB, remote: true, dialect: dialect}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := writeDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping %s writer: %w", name, err)
	}
	if err := readDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping %s reader: %w", name, err)
	}
	return store, nil
}

type sqlDialectConnector struct {
	connector driver.Connector
	dialect   sqlDialect
}

func (connector sqlDialectConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := connector.connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return sqlDialectConn{Conn: connection, dialect: connector.dialect}, nil
}

func (connector sqlDialectConnector) Driver() driver.Driver {
	return sqlDialectDriver{driver: connector.connector.Driver(), dialect: connector.dialect}
}

type sqlDialectDriver struct {
	driver  driver.Driver
	dialect sqlDialect
}

func (driver sqlDialectDriver) Open(name string) (driver.Conn, error) {
	connection, err := driver.driver.Open(name)
	if err != nil {
		return nil, err
	}
	return sqlDialectConn{Conn: connection, dialect: driver.dialect}, nil
}

type sqlDialectConn struct {
	driver.Conn
	dialect sqlDialect
}

func (connection sqlDialectConn) Prepare(query string) (driver.Stmt, error) {
	return connection.Conn.Prepare(rewriteRemoteSQL(query, connection.dialect))
}

func (connection sqlDialectConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	query = rewriteRemoteSQL(query, connection.dialect)
	if preparer, ok := connection.Conn.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, query)
	}
	return connection.Conn.Prepare(query)
}

func (connection sqlDialectConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := connection.Conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, options)
	}
	//lint:ignore SA1019 Some wrapped drivers expose only the required legacy Conn.Begin method.
	//nolint:staticcheck // Some wrapped drivers expose only the required legacy Conn.Begin method.
	return connection.Conn.Begin()
}

func (connection sqlDialectConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	query = rewriteRemoteSQL(query, connection.dialect)
	if executor, ok := connection.Conn.(driver.ExecerContext); ok {
		result, err := executor.ExecContext(ctx, query, args)
		if connection.dialect == dialectMySQL && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "CREATE ") {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == 1061 {
				return driver.RowsAffected(0), nil
			}
		}
		if connection.dialect == dialectMySQL && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "ALTER TABLE ") {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == 1060 {
				return driver.RowsAffected(0), nil
			}
		}
		if connection.dialect == dialectMSSQL {
			var sqlErr mssql.Error
			upper := strings.ToUpper(strings.TrimSpace(query))
			if errors.As(err, &sqlErr) && (strings.HasPrefix(upper, "IF COL_LENGTH(") && sqlErr.Number == 2705 || strings.HasPrefix(upper, "IF OBJECT_ID(") && sqlErr.Number == 2714 || strings.HasPrefix(upper, "IF NOT EXISTS (") && sqlErr.Number == 1913) {
				return driver.RowsAffected(0), nil
			}
		}
		return result, err
	}
	return nil, driver.ErrSkip
}

func (connection sqlDialectConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	query = rewriteRemoteSQL(query, connection.dialect)
	if querier, ok := connection.Conn.(driver.QueryerContext); ok {
		return querier.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (connection sqlDialectConn) Ping(ctx context.Context) error {
	if pinger, ok := connection.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (connection sqlDialectConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := connection.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

func (connection sqlDialectConn) ResetSession(ctx context.Context) error {
	if resetter, ok := connection.Conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (connection sqlDialectConn) IsValid() bool {
	if validator, ok := connection.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

func rewriteRemoteSQL(query string, dialect sqlDialect) string {
	query = prefixRemoteSQL(query)
	if dialect == dialectMSSQL {
		query = qualifyMSSQLObjects(query)
	}
	query = rewriteCatalogQuery(query, dialect)
	query = rewriteUpsert(query, dialect)
	query = rewriteScalarMax(query, dialect)
	if dialect == dialectMSSQL {
		query = rewriteMSSQLLimit(query)
	}
	query = rewriteDialectDDL(query, dialect)
	if dialect == dialectMySQL {
		query = mysqlQuoteIdentifiers(query)
	} else {
		query = rewritePlaceholders(query, dialect)
	}
	return query
}

func qualifyMSSQLObjects(query string) string {
	tokens := sqlTokens(query)
	creatingIndex := isCreateIndexStatement(tokens)
	for index := 0; index < len(tokens); index++ {
		keyword := strings.ToUpper(tokens[index].text)
		switch keyword {
		case "FROM", "JOIN", "INTO", "UPDATE", "REFERENCES", "TABLE":
		case "ON":
			if !creatingIndex {
				continue
			}
		default:
			continue
		}
		nameIndex := nextIdentifier(tokens, index+1)
		if keyword == "TABLE" && nameIndex >= 0 && strings.EqualFold(tokens[nameIndex].text, "IF") {
			for cursor := nameIndex + 1; cursor < len(tokens); cursor++ {
				if strings.EqualFold(tokens[cursor].text, "EXISTS") {
					nameIndex = nextIdentifier(tokens, cursor+1)
					break
				}
			}
		}
		if nameIndex < 0 {
			continue
		}
		name := unquoteIdentifier(tokens[nameIndex].text)
		plain := strings.TrimPrefix(name, "srv_")
		_, isApplicationTable := applicationTables[plain]
		if isApplicationTable || name == restoreSeedLockTable {
			remoteName := databaseObjectName(true, name)
			if !strings.Contains(name, ".") {
				tokens[nameIndex].text = "dbo." + remoteName
			}
		}
	}
	var rewritten strings.Builder
	for _, token := range tokens {
		rewritten.WriteString(token.text)
	}
	return rewritten.String()
}

func mysqlQuoteIdentifiers(query string) string {
	var output strings.Builder
	for index := 0; index < len(query); index++ {
		if query[index] != '"' {
			output.WriteByte(query[index])
			continue
		}
		output.WriteByte('`')
		index++
		for index < len(query) {
			if query[index] == '"' {
				if index+1 < len(query) && query[index+1] == '"' {
					output.WriteString("``")
					index += 2
					continue
				}
				output.WriteByte('`')
				break
			}
			output.WriteByte(query[index])
			index++
		}
	}
	quoted := output.String()
	tokens := sqlTokens(quoted)
	for index := range tokens {
		name := tokens[index].text
		if name != unquoteIdentifier(name) {
			continue
		}
		if strings.HasPrefix(name, "srv_") && isRemoteSQLObject(name) {
			tokens[index].text = "`" + name + "`"
		}
	}
	var rewritten strings.Builder
	for _, token := range tokens {
		rewritten.WriteString(token.text)
	}
	return rewritten.String()
}

func isRemoteSQLObject(name string) bool {
	if name == restoreSeedLockTable || strings.HasPrefix(name, "srv_idx_") {
		return true
	}
	plain := strings.TrimPrefix(name, "srv_")
	if _, ok := applicationTables[plain]; ok {
		return true
	}
	_, ok := applicationIndexes[plain]
	return ok
}

func rewriteUpsert(query string, dialect sqlDialect) string {
	if dialect == dialectPostgres || dialect == dialectSQLite || dialect == dialectLibSQL || !strings.Contains(strings.ToUpper(query), "ON CONFLICT(") {
		return query
	}
	insertAt := strings.Index(strings.ToUpper(query), "INSERT INTO ")
	conflictAt := strings.Index(strings.ToUpper(query), "ON CONFLICT(")
	if insertAt < 0 || conflictAt < 0 {
		return query
	}
	if dialect == dialectMySQL {
		conflict := query[conflictAt:]
		keyEnd := strings.Index(conflict, ")")
		if keyEnd < 0 {
			return query
		}
		action := strings.TrimSpace(conflict[keyEnd+1:])
		if strings.EqualFold(action, "DO NOTHING") {
			keys := splitSQLList(conflict[len("ON CONFLICT("):keyEnd])
			if len(keys) == 0 {
				return query
			}
			key := strings.TrimSpace(keys[0])
			return query[:conflictAt] + " ON DUPLICATE KEY UPDATE " + key + " = " + key
		}
		if strings.HasPrefix(strings.ToUpper(action), "DO UPDATE SET ") {
			assignments := replaceExcludedValues(action[len("DO UPDATE SET "):])
			return query[:conflictAt] + " ON DUPLICATE KEY UPDATE " + assignments
		}
		return query
	}
	return rewriteMSSQLMerge(query, insertAt, conflictAt)
}

func replaceExcludedValues(value string) string {
	for {
		index := strings.Index(strings.ToLower(value), "excluded.")
		if index < 0 {
			return value
		}
		end := index + len("excluded.")
		for end < len(value) && (value[end] == '_' || value[end] >= 'a' && value[end] <= 'z' || value[end] >= 'A' && value[end] <= 'Z' || value[end] >= '0' && value[end] <= '9') {
			end++
		}
		if end == index+len("excluded.") {
			return value
		}
		column := value[index+len("excluded.") : end]
		value = value[:index] + "VALUES(" + column + ")" + value[end:]
	}
}

func rewriteMSSQLMerge(query string, insertAt, conflictAt int) string {
	insert := query[insertAt:conflictAt]
	intoAt := strings.Index(strings.ToUpper(insert), "INSERT INTO ")
	openColumns := strings.Index(insert, "(")
	if intoAt < 0 || openColumns < 0 {
		return query
	}
	closeColumns := matchingParen(insert, openColumns)
	if closeColumns < 0 {
		return query
	}
	table := strings.TrimSpace(insert[len("INSERT INTO "):openColumns])
	columns := splitSQLList(insert[openColumns+1 : closeColumns])
	valuesAt := strings.Index(strings.ToUpper(insert[closeColumns+1:]), "VALUES(")
	if valuesAt < 0 {
		return query
	}
	valuesAt += closeColumns + 1 + len("VALUES")
	closeValues := matchingParen(insert, valuesAt)
	if closeValues < 0 {
		return query
	}
	values := splitSQLList(insert[valuesAt+1 : closeValues])
	if len(columns) == 0 || len(columns) != len(values) {
		return query
	}
	conflict := query[conflictAt:]
	keyOpen := strings.Index(conflict, "(")
	keyClose := matchingParen(conflict, keyOpen)
	if keyOpen < 0 || keyClose < 0 {
		return query
	}
	keys := splitSQLList(conflict[keyOpen+1 : keyClose])
	valuesByColumn := make(map[string]string, len(columns))
	for index, column := range columns {
		valuesByColumn[strings.ToLower(strings.TrimSpace(column))] = strings.TrimSpace(values[index])
	}
	var source []string
	for index, value := range values {
		source = append(source, strings.TrimSpace(value)+" AS "+strings.TrimSpace(columns[index]))
	}
	var match []string
	for _, key := range keys {
		column := strings.TrimSpace(key)
		if _, ok := valuesByColumn[strings.ToLower(column)]; !ok {
			return query
		}
		match = append(match, "target."+column+" = source."+column)
	}
	if len(match) == 0 {
		return query
	}
	action := strings.TrimSpace(conflict[keyClose+1:])
	merge := "MERGE INTO " + table + " WITH (HOLDLOCK) AS target USING (SELECT " + strings.Join(source, ", ") + ") AS source ON " + strings.Join(match, " AND ")
	if strings.EqualFold(action, "DO NOTHING") {
		return merge + " WHEN NOT MATCHED THEN INSERT (" + strings.Join(columns, ", ") + ") VALUES (" + joinSourceColumns(columns) + ");"
	}
	if !strings.HasPrefix(strings.ToUpper(action), "DO UPDATE SET ") {
		return query
	}
	assignments := replaceAllFold(action[len("DO UPDATE SET "):], "excluded.", "source.")
	assignments = replaceAllFold(assignments, table+".", "target.")
	remoteTable := strings.TrimPrefix(table, "dbo.")
	assignments = replaceAllFold(assignments, remoteTable+".", "target.")
	logicalTable := strings.TrimPrefix(remoteTable, "srv_")
	assignments = replaceAllFold(assignments, logicalTable+".", "target.")
	assignments = qualifyMSSQLAssignments(assignments, columns)
	return merge + " WHEN MATCHED THEN UPDATE SET " + assignments + " WHEN NOT MATCHED THEN INSERT (" + strings.Join(columns, ", ") + ") VALUES (" + joinSourceColumns(columns) + ");"
}

func rewriteScalarMax(query string, dialect sqlDialect) string {
	if dialect == dialectSQLite || dialect == dialectLibSQL {
		return query
	}
	for {
		upper := strings.ToUpper(query)
		start := strings.Index(upper, "MAX(")
		if start < 0 {
			return query
		}
		open := start + len("MAX")
		end := matchingParen(query, open)
		if end < 0 {
			return query
		}
		args := splitSQLList(query[open+1 : end])
		if len(args) != 2 {
			return query
		}
		left, right := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
		replacement := "GREATEST(" + left + ", " + right + ")"
		if dialect == dialectMSSQL {
			replacement = "CASE WHEN " + left + " > " + right + " THEN " + left + " ELSE " + right + " END"
		}
		query = query[:start] + replacement + query[end+1:]
	}
}

func rewriteMSSQLLimit(query string) string {
	upper := strings.ToUpper(query)
	index := strings.LastIndex(upper, "LIMIT ")
	if index < 0 {
		return query
	}
	limit := strings.TrimSpace(query[index+len("LIMIT "):])
	if limit == "" || strings.ContainsAny(limit, " \t\r\n;") {
		return query
	}
	base := strings.TrimSpace(query[:index])
	if !strings.Contains(strings.ToUpper(base), " ORDER BY ") {
		base += " ORDER BY (SELECT NULL)"
	}
	return base + " OFFSET 0 ROWS FETCH NEXT " + limit + " ROWS ONLY"
}

func qualifyMSSQLAssignments(assignments string, columns []string) string {
	parts := splitSQLList(assignments)
	for index, part := range parts {
		equal := strings.Index(part, "=")
		if equal < 0 {
			continue
		}
		expression := part[equal+1:]
		tokens := sqlTokens(expression)
		previous := ""
		for tokenIndex := range tokens {
			text := tokens[tokenIndex].text
			if strings.TrimSpace(text) == "" {
				continue
			}
			for _, column := range columns {
				if strings.EqualFold(text, strings.TrimSpace(column)) && previous != "." {
					tokens[tokenIndex].text = "target." + text
					break
				}
			}
			previous = text
		}
		var rewritten strings.Builder
		for _, token := range tokens {
			rewritten.WriteString(token.text)
		}
		parts[index] = part[:equal+1] + rewritten.String()
	}
	return strings.Join(parts, ", ")
}

func joinSourceColumns(columns []string) string {
	values := make([]string, len(columns))
	for index, column := range columns {
		values[index] = "source." + strings.TrimSpace(column)
	}
	return strings.Join(values, ", ")
}

func matchingParen(value string, open int) int {
	if open < 0 || open >= len(value) || value[open] != '(' {
		return -1
	}
	depth := 0
	for index := open; index < len(value); index++ {
		switch value[index] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return index
			}
		}
	}
	return -1
}

func splitSQLList(value string) []string {
	var values []string
	start, depth := 0, 0
	for index := 0; index < len(value); index++ {
		switch value[index] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				values = append(values, strings.TrimSpace(value[start:index]))
				start = index + 1
			}
		}
	}
	if strings.TrimSpace(value[start:]) != "" {
		values = append(values, strings.TrimSpace(value[start:]))
	}
	return values
}

func rewriteCatalogQuery(query string, dialect sqlDialect) string {
	trimmed := strings.TrimSpace(query)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "PRAGMA TABLE_INFO(") && strings.HasSuffix(trimmed, ")") {
		table := strings.TrimSpace(trimmed[len("PRAGMA table_info(") : len(trimmed)-1])
		table = strings.Trim(table, "`\"[]'")
		return columnInfoQuery(dialect, table)
	}
	if strings.Contains(upper, "FROM SQLITE_MASTER") && strings.Contains(upper, "COUNT(*)") {
		switch dialect {
		case dialectPostgres:
			return "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' AND left(table_name, 4) = 'srv_' AND table_name <> ?"
		case dialectMySQL:
			return "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE' AND LEFT(table_name, 4) = 'srv_' AND table_name <> ?"
		case dialectMSSQL:
			return "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'dbo' AND table_type = 'BASE TABLE' AND LEFT(table_name, 4) = 'srv_' AND table_name <> ?"
		}
	}
	return query
}

func columnInfoQuery(dialect sqlDialect, table string) string {
	quoted := "'" + strings.ReplaceAll(table, "'", "''") + "'"
	base := "SELECT c.ordinal_position - 1, c.column_name, c.data_type, CASE WHEN c.is_nullable = 'NO' THEN 1 ELSE 0 END, c.column_default, "
	switch dialect {
	case dialectPostgres:
		return base + "CASE WHEN EXISTS (SELECT 1 FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage kcu ON kcu.constraint_name = tc.constraint_name AND kcu.table_schema = tc.table_schema WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = c.table_schema AND tc.table_name = c.table_name AND kcu.column_name = c.column_name) THEN 1 ELSE 0 END FROM information_schema.columns c WHERE c.table_schema = current_schema() AND c.table_name = " + quoted + " ORDER BY c.ordinal_position"
	case dialectMySQL:
		return base + "CASE WHEN c.column_key = 'PRI' THEN 1 ELSE 0 END FROM information_schema.columns c WHERE c.table_schema = DATABASE() AND c.table_name = " + quoted + " ORDER BY c.ordinal_position"
	case dialectMSSQL:
		return "SELECT c.ordinal_position - 1, c.column_name, c.data_type, CASE WHEN c.is_nullable = 'NO' THEN 1 ELSE 0 END, c.column_default, CASE WHEN EXISTS (SELECT 1 FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage kcu ON kcu.constraint_name = tc.constraint_name AND kcu.constraint_schema = tc.constraint_schema WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.constraint_schema = 'dbo' AND tc.table_name = c.table_name AND kcu.column_name = c.column_name) THEN 1 ELSE 0 END FROM information_schema.columns c WHERE c.table_schema = 'dbo' AND c.table_name = " + quoted + " ORDER BY c.ordinal_position"
	default:
		return "PRAGMA table_info(" + quoteIdentifier(table) + ")"
	}
}

func rewriteDialectDDL(query string, dialect sqlDialect) string {
	if dialect == dialectSQLite || dialect == dialectLibSQL {
		return query
	}
	upper := strings.ToUpper(strings.TrimSpace(query))
	if dialect == dialectMySQL && strings.Contains(strings.ToLower(query), "idx_api_tokens_primary") {
		query = replaceFirstFold(query, "(owner_id) WHERE kind = 'primary' AND revoked_at IS NULL", "(primary_owner_id)")
	}
	if dialect == dialectMySQL && strings.Contains(strings.ToLower(query), "idx_api_tokens_active") {
		query = replaceFirstFold(query, "(revoked_at) WHERE revoked_at IS NULL", "(revoked_at)")
	}
	if dialect == dialectMSSQL && strings.HasPrefix(upper, "ALTER TABLE ") && strings.Contains(upper, " RENAME COLUMN ") {
		fields := strings.Fields(strings.TrimSpace(query))
		if len(fields) == 8 {
			return "EXEC sp_rename N'" + fields[2] + "." + fields[5] + "', N'" + fields[7] + "', 'COLUMN'"
		}
	}
	if strings.HasPrefix(upper, "CREATE TABLE IF NOT EXISTS ") {
		if dialect == dialectMSSQL {
			query = replaceFirstFold(query, "CREATE TABLE IF NOT EXISTS ", "CREATE TABLE ")
			name := firstSQLWord(strings.TrimSpace(query[len("CREATE TABLE "):]))
			if name != "" {
				query = "IF OBJECT_ID(N'" + mssqlSchemaName(name) + "', N'U') IS NULL " + query
			}
		}
	}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "CREATE UNIQUE INDEX IF NOT EXISTS ") || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "CREATE INDEX IF NOT EXISTS ") {
		if dialect == dialectMySQL || dialect == dialectMSSQL {
			query = replaceFirstFold(query, " IF NOT EXISTS ", " ")
		}
		if dialect == dialectMSSQL {
			words := strings.Fields(query)
			indexAt := 1
			if len(words) > 1 && strings.EqualFold(words[1], "UNIQUE") {
				indexAt = 2
			}
			if len(words) > indexAt+2 {
				indexName, tableName := strings.Trim(words[indexAt+1], "`\"[]"), ""
				for i := indexAt + 2; i < len(words)-1; i++ {
					if strings.EqualFold(words[i], "ON") {
						tableName = strings.Trim(words[i+1], "`\"[]")
						break
					}
				}
				if indexName != "" && tableName != "" {
					query = "IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = N'" + indexName + "' AND object_id = OBJECT_ID(N'" + mssqlSchemaName(tableName) + "')) " + query
				}
			}
		}
	}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "ALTER TABLE ") && strings.Contains(strings.ToUpper(query), " ADD COLUMN ") {
		query = replaceFirstFold(query, " ADD COLUMN ", " ADD ")
		switch dialect {
		case dialectPostgres:
			query = replaceFirstFold(query, " ADD ", " ADD COLUMN IF NOT EXISTS ")
		case dialectMSSQL:
			words := strings.Fields(query)
			if len(words) >= 5 {
				table, column := strings.Trim(words[2], "`\"[]"), strings.Trim(words[4], "`\"[]")
				query = "IF COL_LENGTH(N'" + mssqlSchemaName(table) + "', N'" + column + "') IS NULL " + query
			}
		}
	}
	query = replaceAllFold(query, "INTEGER PRIMARY KEY AUTOINCREMENT", autoIDType(dialect))
	query = replaceAllFold(query, "INTEGER PRIMARY KEY", "BIGINT PRIMARY KEY")
	for _, column := range []string{"available", "auto_blocked", "success", "enabled"} {
		query = replaceAllFold(query, " "+column+" INTEGER", " "+column+" "+remoteBooleanType(dialect))
		if dialect == dialectPostgres {
			query = replaceAllFold(query, " "+column+" BOOLEAN NOT NULL DEFAULT 1", " "+column+" BOOLEAN NOT NULL DEFAULT TRUE")
		}
	}
	query = replaceAllFold(query, " INTEGER", " BIGINT")
	query = replaceAllFold(query, " BLOB ", blobType(dialect)+" ")
	switch dialect {
	case dialectPostgres:
		query = replaceAllFold(query, "strftime('%s', 'now')", "EXTRACT(EPOCH FROM NOW())::BIGINT")
		query = replaceAllFold(query, "AUTOINCREMENT", "")
	case dialectMySQL:
		query = replaceAllFold(query, "strftime('%s', 'now')", "UNIX_TIMESTAMP()")
		query = replaceAllFold(query, " TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP", " DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP")
		query = replaceAllFold(query, " TIMESTAMP NOT NULL", " DATETIME NOT NULL")
	case dialectMSSQL:
		query = replaceAllFold(query, "strftime('%s', 'now')", "DATEDIFF_BIG(SECOND, '1970-01-01', SYSUTCDATETIME())")
		query = replaceAllFold(query, " TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP", " DATETIME2 NOT NULL DEFAULT SYSUTCDATETIME()")
		query = replaceAllFold(query, " TIMESTAMP NOT NULL", " DATETIME2 NOT NULL")
		query = replaceAllFold(query, " TEXT", " NVARCHAR(MAX)")
		query = replaceAllFold(query, " NVARCHAR(MAX) PRIMARY KEY", " NVARCHAR(450) PRIMARY KEY")
		for _, column := range []string{"name", "key", "ip", "filename", "public_id", "token_hash", "token_prefix", "owner_id", "task_id", "category", "actor_ip", "target_type", "target_id", "status", "created_at", "tracking_id"} {
			query = replaceAllFold(query, column+" NVARCHAR(MAX)", column+" NVARCHAR(450)")
		}
		query = replaceAllFold(query, " NVARCHAR(MAX) NOT NULL UNIQUE", " NVARCHAR(450) NOT NULL UNIQUE")
		query = replaceAllFold(query, " NVARCHAR(MAX) UNIQUE", " NVARCHAR(450) UNIQUE")
	}
	if dialect == dialectMySQL {
		query = replaceAllFold(query, " TEXT", " VARCHAR(255)")
	}
	return query
}

func remoteBooleanType(dialect sqlDialect) string {
	switch dialect {
	case dialectPostgres:
		return "BOOLEAN"
	case dialectMySQL:
		return "TINYINT(1)"
	case dialectMSSQL:
		return "BIT"
	default:
		return "INTEGER"
	}
}

func mssqlSchemaName(name string) string {
	if strings.HasPrefix(strings.ToLower(name), "dbo.") {
		return name
	}
	return "dbo." + name
}

func autoIDType(dialect sqlDialect) string {
	switch dialect {
	case dialectPostgres:
		return "BIGSERIAL PRIMARY KEY"
	case dialectMySQL:
		return "BIGINT AUTO_INCREMENT PRIMARY KEY"
	case dialectMSSQL:
		return "BIGINT IDENTITY(1,1) PRIMARY KEY"
	default:
		return "INTEGER PRIMARY KEY AUTOINCREMENT"
	}
}

func blobType(dialect sqlDialect) string {
	switch dialect {
	case dialectPostgres:
		return "BYTEA"
	case dialectMSSQL:
		return "VARBINARY(MAX)"
	default:
		return "LONGBLOB"
	}
}

func replaceFirstFold(value, old, replacement string) string {
	index := strings.Index(strings.ToUpper(value), strings.ToUpper(old))
	if index < 0 {
		return value
	}
	return value[:index] + replacement + value[index+len(old):]
}

func replaceAllFold(value, old, replacement string) string {
	for {
		next := replaceFirstFold(value, old, replacement)
		if next == value {
			return value
		}
		value = next
	}
}

func firstSQLWord(value string) string {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], "`\"[]")
}

func rewritePlaceholders(query string, dialect sqlDialect) string {
	var output strings.Builder
	output.Grow(len(query) + 16)
	parameter := 0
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
			output.WriteString(query[start:index])
		case current == '-' && index+1 < len(query) && query[index+1] == '-':
			index += 2
			for index < len(query) && query[index] != '\n' {
				index++
			}
			output.WriteString(query[start:index])
		case current == '/' && index+1 < len(query) && query[index+1] == '*':
			index += 2
			for index+1 < len(query) && (query[index] != '*' || query[index+1] != '/') {
				index++
			}
			if index+1 < len(query) {
				index += 2
			}
			output.WriteString(query[start:index])
		case current == '?':
			parameter++
			if dialect == dialectPostgres {
				fmt.Fprintf(&output, "$%d", parameter)
			} else {
				fmt.Fprintf(&output, "@p%d", parameter)
			}
			index++
		default:
			output.WriteByte(current)
			index++
		}
	}
	return output.String()
}
