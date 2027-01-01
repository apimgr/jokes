package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"modernc.org/sqlite"
)

const restoreSeedLockTable = "srv_restore_seed_lock"

type sqliteObject struct {
	name string
	sql  string
}

// Empty reports whether a remote database contains any non-system rows.
func (s *Store) Empty(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("database reader is closed")
	}
	if !s.IsRemote() {
		return false, errors.New("empty check is reserved for a remote database")
	}
	s.mu.RLock()
	dialect := s.dialect
	s.mu.RUnlock()
	var hasRows bool
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		tableNames, err := restoreTableNames(ctx, db, dialect)
		if err != nil {
			return err
		}
		for _, name := range tableNames {
			if name == restoreSeedLockTable || IsRestoreSystemTable(name) {
				continue
			}
			quoted := quoteRestoreIdentifier(name, dialect)
			var count int64
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoted).Scan(&count); err != nil {
				return err
			}
			if count > 0 {
				hasRows = true
				return nil
			}
		}
		return nil
	})
	return !hasRows, err
}

func restoreTableNames(ctx context.Context, db *sql.DB, dialect sqlDialect) ([]string, error) {
	query := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`
	switch dialect {
	case dialectPostgres:
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`
	case dialectMySQL:
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'`
	case dialectMSSQL:
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema = 'dbo' AND table_type = 'BASE TABLE'`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if dialect == dialectMSSQL && !strings.HasPrefix(name, "srv_") {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return names, nil
}

func restoreObjectNames(ctx context.Context, db *sql.DB, dialect sqlDialect, kind string) (map[string]bool, error) {
	query := ""
	switch {
	case dialect == dialectSQLite || dialect == dialectLibSQL:
		query = `SELECT name FROM sqlite_master WHERE type = ? AND name NOT LIKE 'sqlite_%'`
	case dialect == dialectPostgres && kind == "index":
		query = `SELECT indexname FROM pg_indexes WHERE schemaname = current_schema()`
	case dialect == dialectPostgres && kind == "trigger":
		query = `SELECT trigger_name FROM information_schema.triggers WHERE trigger_schema = current_schema()`
	case dialect == dialectMySQL && kind == "index":
		query = `SELECT DISTINCT index_name FROM information_schema.statistics WHERE table_schema = DATABASE()`
	case dialect == dialectMySQL && kind == "trigger":
		query = `SELECT trigger_name FROM information_schema.triggers WHERE trigger_schema = DATABASE()`
	case dialect == dialectMSSQL && kind == "index":
		query = `SELECT name FROM sys.indexes WHERE name IS NOT NULL`
	case dialect == dialectMSSQL && kind == "trigger":
		query = `SELECT name FROM sys.triggers`
	default:
		return nil, fmt.Errorf("unsupported restore object kind %q", kind)
	}
	var rows *sql.Rows
	var err error
	if dialect == dialectSQLite || dialect == dialectLibSQL {
		rows, err = db.QueryContext(ctx, query, kind)
	} else {
		rows, err = db.QueryContext(ctx, query)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	objects := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		objects[strings.TrimPrefix(name, "srv_")] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return objects, rows.Close()
}

func quoteRestoreIdentifier(name string, dialect sqlDialect) string {
	if dialect == dialectMySQL {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return quoteIdentifier(name)
}

var restoreSystemTables = map[string]bool{
	"app_secrets": true, "audit_log": true, "backups": true, "captcha_challenges": true,
	"health_request_buckets": true, "health_request_totals": true, "ip_blocks": true,
	"joke_public_ids": true, "pgp_private_exports": true, "rate_limits": true,
	"roles": true, "scheduler_history": true, "scheduler_tasks": true,
	"security_pgp_key_metadata": true,
	"server_state":              true, "update_check_state": true,
}

// IsRestoreSystemTable reports whether rows in a server-owned table count as system bookkeeping.
func IsRestoreSystemTable(name string) bool {
	return restoreSystemTables[strings.TrimPrefix(name, "srv_")]
}

// SeedFromSQLite copies a verified local SQLite backup into an empty remote
// database, reusing initialized empty tables and preserving system rows.
func (s *Store) SeedFromSQLite(ctx context.Context, sourcePath string) (err error) {
	if s == nil {
		return errors.New("restore seeding requires an open remote database")
	}
	s.mu.RLock()
	lockHeld := true
	dialect := s.dialect
	defer func() {
		if lockHeld {
			s.mu.RUnlock()
		}
	}()
	if s.writeDB == nil || s.readDB == nil || !s.remote {
		return errors.New("restore seeding requires an open remote database")
	}
	if strings.TrimSpace(sourcePath) == "" {
		return errors.New("restore source path is empty")
	}
	absPath, err := filepath.Abs(sourcePath)
	if err != nil {
		return fmt.Errorf("resolve restore database path: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Path: absPath}).String() + "?mode=ro"
	connector, err := sqlite.NewConnector(dsn)
	if err != nil {
		return fmt.Errorf("create restored SQLite connector: %w", err)
	}
	source := sql.OpenDB(debugConnector{Connector: connector})
	defer func() { _ = source.Close() }()
	if err := source.PingContext(ctx); err != nil {
		return fmt.Errorf("read restored SQLite database: %w", err)
	}
	objects, err := readSQLiteObjects(ctx, source)
	if err != nil {
		return err
	}
	tables, indexes, triggers := splitSQLiteObjects(objects)
	if len(tables) == 0 {
		return errors.New("restore source has no application tables")
	}
	if _, err := s.writeDB.ExecContext(ctx, `CREATE TABLE `+quoteIdentifier(restoreSeedLockTable)+` (id INTEGER PRIMARY KEY)`); err != nil {
		return fmt.Errorf("acquire remote restore seed lock: %w", err)
	}
	defer func() {
		_, cleanupErr := s.writeDB.ExecContext(context.Background(), `DROP TABLE IF EXISTS `+quoteIdentifier(restoreSeedLockTable))
		if err == nil && cleanupErr != nil {
			err = fmt.Errorf("remove remote restore seed lock: %w", cleanupErr)
		}
	}()
	remoteNames, err := restoreTableNames(ctx, s.readDB, dialect)
	if err != nil {
		return fmt.Errorf("check remote database before restore: %w", err)
	}
	remoteTables := make(map[string]string, len(remoteNames))
	for _, name := range remoteNames {
		canonical := strings.TrimPrefix(name, "srv_")
		if canonical != restoreSeedLockTable {
			remoteTables[canonical] = name
		}
	}
	for canonical, physical := range remoteTables {
		if IsRestoreSystemTable(canonical) {
			continue
		}
		var count int64
		if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteRestoreIdentifier(physical, dialect)).Scan(&count); err != nil {
			return fmt.Errorf("check remote restore table %s: %w", canonical, err)
		}
		if count > 0 {
			return fmt.Errorf("remote database is not empty; restore seeding was refused because table %s has rows", canonical)
		}
	}
	createdTables := make([]string, 0, len(tables))
	createdIndexes := make([]string, 0, len(indexes))
	createdTriggers := make([]string, 0, len(triggers))
	initialRows := make(map[string]int64, len(tables))
	skippedSystemTables := make(map[string]bool)
	defer func() {
		if err == nil {
			return
		}
		for i := len(createdTriggers) - 1; i >= 0; i-- {
			_, _ = s.writeDB.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+quoteIdentifier(createdTriggers[i]))
		}
		for i := len(createdIndexes) - 1; i >= 0; i-- {
			_, _ = s.writeDB.ExecContext(context.Background(), `DROP INDEX IF EXISTS `+quoteIdentifier(createdIndexes[i]))
		}
		for i := len(createdTables) - 1; i >= 0; i-- {
			_, _ = s.writeDB.ExecContext(context.Background(), `DROP TABLE IF EXISTS `+quoteIdentifier(createdTables[i]))
		}
	}()
	order, err := tableCopyOrder(ctx, source, tables)
	if err != nil {
		return err
	}
	for _, object := range order {
		if existing, ok := remoteTables[object.name]; ok {
			var count int64
			if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteRestoreIdentifier(existing, dialect)).Scan(&count); err != nil {
				return fmt.Errorf("check remote restore table %s: %w", object.name, err)
			}
			initialRows[object.name] = count
			if count > 0 {
				if !IsRestoreSystemTable(object.name) {
					return fmt.Errorf("remote database is not empty; restore seeding was refused because table %s has rows", object.name)
				}
				skippedSystemTables[object.name] = true
			}
			continue
		}
		statement := object.sql
		if dialect == dialectMySQL && object.name == "api_tokens" {
			statement, err = mysqlRestoreTokenTableSQL(statement)
			if err != nil {
				return err
			}
		}
		if _, err := s.writeDB.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create remote table %s: %w", object.name, err)
		}
		createdTables = append(createdTables, object.name)
	}
	indexNames, err := restoreObjectNames(ctx, s.readDB, dialect, "index")
	if err != nil {
		return fmt.Errorf("check remote restore indexes: %w", err)
	}
	triggerNames, err := restoreObjectNames(ctx, s.readDB, dialect, "trigger")
	if err != nil {
		return fmt.Errorf("check remote restore triggers: %w", err)
	}
	for _, object := range indexes {
		if indexNames[strings.TrimPrefix(object.name, "srv_")] {
			continue
		}
		if _, err := s.writeDB.ExecContext(ctx, object.sql); err != nil {
			return fmt.Errorf("create remote index %s: %w", object.name, err)
		}
		createdIndexes = append(createdIndexes, object.name)
	}
	for _, object := range triggers {
		if triggerNames[strings.TrimPrefix(object.name, "srv_")] {
			continue
		}
		if _, err := s.writeDB.ExecContext(ctx, object.sql); err != nil {
			return fmt.Errorf("create remote trigger %s: %w", object.name, err)
		}
		createdTriggers = append(createdTriggers, object.name)
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remote restore seed: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for _, table := range order {
		if skippedSystemTables[table.name] {
			continue
		}
		identity := strings.Contains(strings.ToUpper(table.sql), "AUTOINCREMENT")
		if err := copySQLiteTableDialect(ctx, source, tx, table.name, dialect, identity); err != nil {
			return fmt.Errorf("copy restored table %s: %w", table.name, err)
		}
		if dialect == dialectPostgres && identity {
			var sequenceValue int64
			if err := tx.QueryRowContext(ctx, `SELECT setval(pg_get_serial_sequence(?, 'id'), COALESCE((SELECT MAX(id) FROM `+quoteIdentifier(table.name)+`), 1), EXISTS(SELECT 1 FROM `+quoteIdentifier(table.name)+`))`, "srv_"+table.name).Scan(&sequenceValue); err != nil {
				return fmt.Errorf("reset restored sequence for %s: %w", table.name, err)
			}
		}
	}
	for _, table := range tables {
		if skippedSystemTables[table.name] {
			continue
		}
		var sourceCount, remoteCount int64
		if err := source.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdentifier(table.name)).Scan(&sourceCount); err != nil {
			return fmt.Errorf("verify restored source table %s: %w", table.name, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdentifier(table.name)).Scan(&remoteCount); err != nil {
			return fmt.Errorf("verify remote table %s: %w", table.name, err)
		}
		if sourceCount+initialRows[table.name] != remoteCount {
			return fmt.Errorf("verify remote table %s: contains %d rows, expected %d", table.name, remoteCount, sourceCount+initialRows[table.name])
		}
	}
	if err := verifySQLiteForeignKeys(ctx, source, tx, tables); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit remote restore seed: %w", err)
	}
	committed = true
	s.mu.RUnlock()
	lockHeld = false
	s.refreshReadCacheAfterWrite(ctx)
	return nil
}

func mysqlRestoreTokenTableSQL(statement string) (string, error) {
	end := strings.LastIndex(statement, ")")
	if end < 0 || !strings.Contains(strings.ToLower(statement), "create table") {
		return "", errors.New("restored api_tokens table definition is invalid")
	}
	return statement[:end] + ", primary_owner_id VARCHAR(255) GENERATED ALWAYS AS (CASE WHEN kind = 'primary' AND revoked_at IS NULL THEN owner_id ELSE NULL END) STORED" + statement[end:], nil
}

type restoreForeignKey struct {
	parent string
	pairs  []restoreForeignKeyPair
}

type restoreForeignKeyPair struct {
	childColumn  string
	parentColumn string
}

type restoreQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type restoreExecutor interface {
	restoreQueryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func verifySQLiteForeignKeys(ctx context.Context, source *sql.DB, destination restoreQueryer, tables []sqliteObject) error {
	for _, table := range tables {
		rows, err := source.QueryContext(ctx, `PRAGMA foreign_key_list(`+quoteIdentifier(table.name)+`)`)
		if err != nil {
			return fmt.Errorf("read restore foreign keys for %s: %w", table.name, err)
		}
		groups := make(map[int]*restoreForeignKey)
		for rows.Next() {
			var id, seq int
			var parent, childColumn, parentColumn, onUpdate, onDelete, match string
			if err := rows.Scan(&id, &seq, &parent, &childColumn, &parentColumn, &onUpdate, &onDelete, &match); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan restore foreign keys for %s: %w", table.name, err)
			}
			group := groups[id]
			if group == nil {
				group = &restoreForeignKey{parent: parent}
				groups[id] = group
			}
			group.pairs = append(group.pairs, restoreForeignKeyPair{childColumn: childColumn, parentColumn: parentColumn})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate restore foreign keys for %s: %w", table.name, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close restore foreign keys for %s: %w", table.name, err)
		}
		for _, foreignKey := range groups {
			var joins, nonNull []string
			for _, pair := range foreignKey.pairs {
				joins = append(joins, "c."+quoteIdentifier(pair.childColumn)+" = p."+quoteIdentifier(pair.parentColumn))
				nonNull = append(nonNull, "c."+quoteIdentifier(pair.childColumn)+" IS NOT NULL")
			}
			query := `SELECT COUNT(*) FROM ` + quoteIdentifier(table.name) + ` c LEFT JOIN ` + quoteIdentifier(foreignKey.parent) + ` p ON ` + strings.Join(joins, " AND ") + ` WHERE ` + strings.Join(nonNull, " AND ") + ` AND p.` + quoteIdentifier(foreignKey.pairs[0].parentColumn) + ` IS NULL`
			var violations int64
			if err := destination.QueryRowContext(ctx, query).Scan(&violations); err != nil {
				return fmt.Errorf("check restored foreign key %s to %s: %w", table.name, foreignKey.parent, err)
			}
			if violations != 0 {
				return fmt.Errorf("restored foreign key %s to %s has %d orphan rows", table.name, foreignKey.parent, violations)
			}
		}
	}
	return nil
}

func readSQLiteObjects(ctx context.Context, db *sql.DB) ([]sqliteObject, error) {
	rows, err := db.QueryContext(ctx, `SELECT type, name, sql FROM sqlite_master WHERE type IN ('table', 'index', 'trigger') AND name NOT LIKE 'sqlite_%' AND sql IS NOT NULL ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 ELSE 2 END, name`)
	if err != nil {
		return nil, fmt.Errorf("read restore schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var objects []sqliteObject
	for rows.Next() {
		var kind string
		var object sqliteObject
		if err := rows.Scan(&kind, &object.name, &object.sql); err != nil {
			return nil, err
		}
		if strings.EqualFold(kind, "table") && strings.HasPrefix(strings.ToLower(object.sql), "create virtual table") {
			return nil, fmt.Errorf("restore source contains unsupported virtual table %s", object.name)
		}
		object.sql = strings.TrimSpace(object.sql)
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return objects, nil
}

func splitSQLiteObjects(objects []sqliteObject) (tables, indexes, triggers []sqliteObject) {
	for _, object := range objects {
		switch {
		case strings.HasPrefix(strings.ToUpper(object.sql), "CREATE TABLE"):
			tables = append(tables, object)
		case strings.HasPrefix(strings.ToUpper(object.sql), "CREATE INDEX"), strings.HasPrefix(strings.ToUpper(object.sql), "CREATE UNIQUE INDEX"):
			indexes = append(indexes, object)
		case strings.HasPrefix(strings.ToUpper(object.sql), "CREATE TRIGGER"):
			triggers = append(triggers, object)
		}
	}
	return
}

func tableCopyOrder(ctx context.Context, db *sql.DB, tables []sqliteObject) ([]sqliteObject, error) {
	byName := make(map[string]sqliteObject, len(tables))
	dependencies := make(map[string]map[string]bool, len(tables))
	for _, table := range tables {
		byName[table.name] = table
		rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_list(`+quoteIdentifier(table.name)+`)`)
		if err != nil {
			return nil, fmt.Errorf("read foreign keys for %s: %w", table.name, err)
		}
		dependencies[table.name] = make(map[string]bool)
		for rows.Next() {
			var id, seq int
			var target, from, to, onUpdate, onDelete, match string
			if err := rows.Scan(&id, &seq, &target, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if target != table.name {
				dependencies[table.name][target] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close foreign key rows for %s: %w", table.name, err)
		}
	}
	var ordered []sqliteObject
	remaining := make(map[string]bool, len(byName))
	for name := range byName {
		remaining[name] = true
	}
	for len(remaining) > 0 {
		var ready []string
		for name := range remaining {
			blocked := false
			for dependency := range dependencies[name] {
				if remaining[dependency] {
					blocked = true
					break
				}
			}
			if !blocked {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			return nil, errors.New("restore source has cyclic foreign-key dependencies")
		}
		sort.Strings(ready)
		for _, name := range ready {
			ordered = append(ordered, byName[name])
			delete(remaining, name)
		}
	}
	return ordered, nil
}

func copySQLiteTable(ctx context.Context, source *sql.DB, destination *sql.DB, table string) error {
	return copySQLiteTableDialect(ctx, source, destination, table, dialectSQLite, false)
}

func copySQLiteTableDialect(ctx context.Context, source *sql.DB, destination restoreExecutor, table string, dialect sqlDialect, identity bool) error {
	columns, err := sqliteTableColumns(ctx, source, table)
	if err != nil {
		return err
	}
	rows, err := source.QueryContext(ctx, `SELECT `+quoteIdentifiers(columns)+` FROM `+quoteIdentifier(table))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	placeholders := make([]string, len(columns))
	for index := range placeholders {
		placeholders[index] = "?"
	}
	query := `INSERT INTO ` + quoteIdentifier(table) + ` (` + quoteIdentifiers(columns) + `) VALUES (` + strings.Join(placeholders, ",") + `)`
	destinationExecutor := destination
	var destinationConn *sql.Conn
	if dialect == dialectMSSQL && identity {
		if connectionProvider, ok := destination.(interface {
			Conn(context.Context) (*sql.Conn, error)
		}); ok {
			destinationConn, err = connectionProvider.Conn(ctx)
			if err != nil {
				return fmt.Errorf("acquire MSSQL identity connection: %w", err)
			}
			destinationExecutor = destinationConn
		}
		if destinationConn != nil {
			defer func() { _ = destinationConn.Close() }()
		}
		identityTable := `dbo.` + quoteIdentifier(databaseObjectName(true, table))
		if _, err := destinationExecutor.ExecContext(ctx, `SET IDENTITY_INSERT `+identityTable+` ON`); err != nil {
			return fmt.Errorf("enable identity insert for %s: %w", table, err)
		}
		defer func() {
			_, _ = destinationExecutor.ExecContext(context.Background(), `SET IDENTITY_INSERT `+identityTable+` OFF`)
		}()
	}
	for rows.Next() {
		values := make([]any, len(columns))
		destinations := make([]any, len(columns))
		for index := range values {
			destinations[index] = &values[index]
		}
		if err := rows.Scan(destinations...); err != nil {
			return err
		}
		for index, value := range values {
			if raw, ok := value.([]byte); ok {
				values[index] = append([]byte(nil), raw...)
			}
		}
		var result sql.Result
		result, err = destinationExecutor.ExecContext(ctx, query, values...)
		_ = result
		if err != nil {
			return err
		}
	}
	return rows.Err()
}

func sqliteTableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+quoteIdentifier(table)+`)`)
	if err != nil {
		return nil, fmt.Errorf("read columns for %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	columns := make([]string, 0)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, kind string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, fmt.Errorf("scan columns for %s: %w", table, err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate columns for %s: %w", table, err)
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("table %s has no readable columns", table)
	}
	return columns, nil
}

func quoteIdentifiers(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = quoteIdentifier(value)
	}
	return strings.Join(quoted, ",")
}
