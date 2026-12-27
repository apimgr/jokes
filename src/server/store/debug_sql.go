package store

//lint:file-ignore SA1019 This adapter must support legacy drivers that implement only the required non-context driver methods.

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
)

var debugQueryLogging atomic.Bool

// SetDebugQueryLogging controls sanitized query tracing for newly opened and active stores.
func SetDebugQueryLogging(enabled bool) { debugQueryLogging.Store(enabled) }

func debugSQL(query string, args int, started time.Time, rows int64, err error) {
	if !debugQueryLogging.Load() {
		return
	}
	operation, table := databaseMetricLabels(query)
	if rows >= 0 {
		log.Printf("DEBUG db query operation=%s table=%s args=%d duration_ms=%d rows=%d error=%t", operation, safeDebugTableLabel(table), args, time.Since(started).Milliseconds(), rows, err != nil)
		return
	}
	log.Printf("DEBUG db query operation=%s table=%s args=%d duration_ms=%d error=%t", operation, safeDebugTableLabel(table), args, time.Since(started).Milliseconds(), err != nil)
}

func safeDebugTableLabel(value string) string {
	switch value {
	case "app_secrets", "rate_limits", "health_request_totals", "health_request_buckets", "ip_blocks", "audit_log", "scheduler_tasks", "scheduler_history", "backups", "owners", "api_tokens", "joke_public_ids", "security_reports", "captcha_challenges", "security_thanks", "security_pgp_key_metadata", "pgp_key_metadata", "pgp_private_exports":
		return value
	default:
		return "other"
	}
}

func observeDatabaseQuery(query string, started time.Time, err error) {
	if recorder := activeMetrics.Load(); recorder != nil {
		operation, table := databaseMetricLabels(query)
		recorder.ObserveDatabase(operation, table, time.Since(started), err)
	}
}

func databaseMetricLabels(query string) (string, string) {
	tokens := sqlTokens(query)
	words := make([]string, 0, len(tokens))
	for _, token := range tokens {
		value := strings.TrimSpace(token.text)
		if value == "" || value == ";" || strings.HasPrefix(value, "--") || strings.HasPrefix(value, "/*") {
			continue
		}
		words = append(words, value)
	}
	operationIndex := -1
	for index, word := range words {
		switch strings.ToUpper(word) {
		case "SELECT", "INSERT", "UPDATE", "DELETE":
			operationIndex = index
		}
		if operationIndex >= 0 {
			break
		}
	}
	if operationIndex < 0 {
		return "other", "other"
	}
	operation := strings.ToLower(words[operationIndex])
	marker := "FROM"
	if operation == "insert" {
		marker = "INTO"
	}
	tableIndex := -1
	if operation == "update" {
		tableIndex = operationIndex + 1
	} else {
		for index := operationIndex + 1; index < len(words); index++ {
			if strings.EqualFold(words[index], marker) {
				tableIndex = index + 1
				break
			}
		}
	}
	if tableIndex < 0 || tableIndex >= len(words) {
		return operation, "other"
	}
	name := unquoteIdentifier(words[tableIndex])
	if strings.EqualFold(name, "OR") && operation == "insert" && tableIndex+1 < len(words) {
		return operation, "other"
	}
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 && dot+1 < len(name) {
		name = name[dot+1:]
	}
	name = strings.ToLower(strings.Trim(name, "`\"[]"))
	name = strings.TrimPrefix(name, "srv_")
	return operation, safeDebugTableLabel(name)
}

type instrumentedRows struct {
	driver.Rows
	query   string
	started time.Time
	err     error
	done    bool
}

func (rows *instrumentedRows) Next(destination []driver.Value) error {
	err := rows.Rows.Next(destination)
	if err != nil && err != io.EOF {
		rows.err = err
	}
	return err
}

func (rows *instrumentedRows) Close() error {
	err := rows.Rows.Close()
	if err != nil && rows.err == nil {
		rows.err = err
	}
	if !rows.done {
		rows.done = true
		observeDatabaseQuery(rows.query, rows.started, rows.err)
	}
	return err
}

type debugConnector struct{ driver.Connector }

func (connector debugConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := connector.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return debugConn{Conn: connection}, nil
}

type debugConn struct{ driver.Conn }

func (connection debugConn) Unwrap() driver.Conn { return connection.Conn }

func (connection debugConn) Prepare(query string) (driver.Stmt, error) {
	started := time.Now()
	statement, err := connection.Conn.Prepare(query)
	if err != nil {
		if !errors.Is(err, driver.ErrSkip) {
			observeDatabaseQuery(query, started, err)
			debugSQL(query, 0, started, -1, err)
		}
		return nil, err
	}
	return debugStmt{Stmt: statement, query: query}, nil
}

func (connection debugConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	started := time.Now()
	var statement driver.Stmt
	var err error
	if preparer, ok := connection.Conn.(driver.ConnPrepareContext); ok {
		statement, err = preparer.PrepareContext(ctx, query)
	} else if err = ctx.Err(); err == nil {
		statement, err = connection.Conn.Prepare(query)
	}
	if err != nil {
		if !errors.Is(err, driver.ErrSkip) {
			observeDatabaseQuery(query, started, err)
			debugSQL(query, 0, started, -1, err)
		}
		return nil, err
	}
	return debugStmt{Stmt: statement, query: query}, nil
}

func (connection debugConn) Begin() (driver.Tx, error) {
	//nolint:staticcheck // SA1019: driver.Conn requires this legacy forwarding method.
	return connection.Conn.Begin()
}

func (connection debugConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := connection.Conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, options)
	}
	if options.Isolation != driver.IsolationLevel(0) || options.ReadOnly {
		return nil, driver.ErrSkip
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	//nolint:staticcheck // SA1019: driver.Conn requires a fallback for legacy wrapped drivers.
	return connection.Conn.Begin()
}

func (connection debugConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	executor, ok := connection.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	started := time.Now()
	result, err := executor.ExecContext(ctx, query, args)
	if errors.Is(err, driver.ErrSkip) {
		return nil, driver.ErrSkip
	}
	observeDatabaseQuery(query, started, err)
	rows := int64(-1)
	if err == nil && result != nil {
		rows, _ = result.RowsAffected()
	}
	debugSQL(query, len(args), started, rows, err)
	return result, err
}

func (connection debugConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	querier, ok := connection.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	started := time.Now()
	rows, err := querier.QueryContext(ctx, query, args)
	if errors.Is(err, driver.ErrSkip) {
		return nil, driver.ErrSkip
	}
	if err != nil {
		observeDatabaseQuery(query, started, err)
		debugSQL(query, len(args), started, -1, err)
		return nil, err
	}
	if rows == nil {
		observeDatabaseQuery(query, started, nil)
		debugSQL(query, len(args), started, 0, nil)
		return nil, nil
	}
	return &instrumentedRows{Rows: &debugRows{Rows: rows, query: query, args: len(args), started: started}, query: query, started: started}, nil
}

func (connection debugConn) Ping(ctx context.Context) error {
	if pinger, ok := connection.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (connection debugConn) ResetSession(ctx context.Context) error {
	if resetter, ok := connection.Conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (connection debugConn) IsValid() bool {
	if validator, ok := connection.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

func (connection debugConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := connection.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

type debugStmt struct {
	driver.Stmt
	query string
}

func (statement debugStmt) Exec(args []driver.Value) (driver.Result, error) {
	started := time.Now()
	//nolint:staticcheck // SA1019: driver.Stmt requires this legacy forwarding method.
	result, err := statement.Stmt.Exec(args)
	rows := int64(-1)
	if err == nil && result != nil {
		rows, _ = result.RowsAffected()
	}
	observeDatabaseQuery(statement.query, started, err)
	debugSQL(statement.query, len(args), started, rows, err)
	return result, err
}

func (statement debugStmt) Query(args []driver.Value) (driver.Rows, error) {
	started := time.Now()
	//nolint:staticcheck // SA1019: driver.Stmt requires this legacy forwarding method.
	rows, err := statement.Stmt.Query(args)
	if err != nil {
		observeDatabaseQuery(statement.query, started, err)
		debugSQL(statement.query, len(args), started, -1, err)
		return nil, err
	}
	if rows == nil {
		observeDatabaseQuery(statement.query, started, nil)
		debugSQL(statement.query, len(args), started, 0, nil)
		return nil, nil
	}
	return &instrumentedRows{Rows: &debugRows{Rows: rows, query: statement.query, args: len(args), started: started}, query: statement.query, started: started}, nil
}

func (statement debugStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	started := time.Now()
	var result driver.Result
	var err error
	if executor, ok := statement.Stmt.(driver.StmtExecContext); ok {
		result, err = executor.ExecContext(ctx, args)
		if errors.Is(err, driver.ErrSkip) {
			err = ctx.Err()
			if err == nil {
				values := make([]driver.Value, len(args))
				for index := range args {
					values[index] = args[index].Value
				}
				//nolint:staticcheck // SA1019: legacy driver.Stmt lacks StmtExecContext.
				result, err = statement.Stmt.Exec(values)
			}
		}
	} else if err = ctx.Err(); err == nil {
		values := make([]driver.Value, len(args))
		for index := range args {
			values[index] = args[index].Value
		}
		//nolint:staticcheck // SA1019: legacy driver.Stmt lacks StmtExecContext.
		result, err = statement.Stmt.Exec(values)
	}
	rows := int64(-1)
	if err == nil && result != nil {
		rows, _ = result.RowsAffected()
	}
	observeDatabaseQuery(statement.query, started, err)
	debugSQL(statement.query, len(args), started, rows, err)
	return result, err
}

func (statement debugStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	started := time.Now()
	var rows driver.Rows
	var err error
	if querier, ok := statement.Stmt.(driver.StmtQueryContext); ok {
		rows, err = querier.QueryContext(ctx, args)
		if errors.Is(err, driver.ErrSkip) {
			err = ctx.Err()
			if err == nil {
				values := make([]driver.Value, len(args))
				for index := range args {
					values[index] = args[index].Value
				}
				//nolint:staticcheck // SA1019: legacy driver.Stmt lacks StmtQueryContext.
				rows, err = statement.Stmt.Query(values)
			}
		}
	} else if err = ctx.Err(); err == nil {
		values := make([]driver.Value, len(args))
		for index := range args {
			values[index] = args[index].Value
		}
		//nolint:staticcheck // SA1019: legacy driver.Stmt lacks StmtQueryContext.
		rows, err = statement.Stmt.Query(values)
	}
	if err != nil {
		observeDatabaseQuery(statement.query, started, err)
		debugSQL(statement.query, len(args), started, -1, err)
		return nil, err
	}
	if rows == nil {
		observeDatabaseQuery(statement.query, started, nil)
		debugSQL(statement.query, len(args), started, 0, nil)
		return nil, nil
	}
	return &instrumentedRows{Rows: &debugRows{Rows: rows, query: statement.query, args: len(args), started: started}, query: statement.query, started: started}, nil
}

type debugRows struct {
	driver.Rows
	query   string
	args    int
	started time.Time
	err     error
	logged  bool
}

func (rows *debugRows) Next(destination []driver.Value) error {
	err := rows.Rows.Next(destination)
	if err != nil && err != io.EOF {
		rows.err = err
	}
	return err
}

func (rows *debugRows) Close() error {
	err := rows.Rows.Close()
	if err != nil && rows.err == nil {
		rows.err = err
	}
	if !rows.logged {
		rows.logged = true
		debugSQL(rows.query, rows.args, rows.started, -1, rows.err)
	}
	return err
}

func (rows *debugRows) HasNextResultSet() bool {
	provider, ok := rows.Rows.(driver.RowsNextResultSet)
	return ok && provider.HasNextResultSet()
}

func (rows *debugRows) NextResultSet() error {
	provider, ok := rows.Rows.(driver.RowsNextResultSet)
	if !ok {
		return io.EOF
	}
	return provider.NextResultSet()
}

func (rows *debugRows) ColumnTypeDatabaseTypeName(index int) string {
	provider, ok := rows.Rows.(driver.RowsColumnTypeDatabaseTypeName)
	if !ok {
		return ""
	}
	return provider.ColumnTypeDatabaseTypeName(index)
}

func (rows *debugRows) ColumnTypeLength(index int) (int64, bool) {
	provider, ok := rows.Rows.(driver.RowsColumnTypeLength)
	if !ok {
		return 0, false
	}
	return provider.ColumnTypeLength(index)
}

func (rows *debugRows) ColumnTypeNullable(index int) (bool, bool) {
	provider, ok := rows.Rows.(driver.RowsColumnTypeNullable)
	if !ok {
		return false, false
	}
	return provider.ColumnTypeNullable(index)
}

func (rows *debugRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	provider, ok := rows.Rows.(driver.RowsColumnTypePrecisionScale)
	if !ok {
		return 0, 0, false
	}
	return provider.ColumnTypePrecisionScale(index)
}

func (rows *debugRows) ColumnTypeScanType(index int) reflect.Type {
	provider, ok := rows.Rows.(driver.RowsColumnTypeScanType)
	if !ok {
		return reflect.TypeOf(new(any)).Elem()
	}
	return provider.ColumnTypeScanType(index)
}
