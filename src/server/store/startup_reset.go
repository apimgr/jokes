package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// OpenSQLiteReadOnly opens an existing SQLite database without creating files
// or changing its permissions.
func OpenSQLiteReadOnly(path string, pool PoolConfig) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("SQLite database path is empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	resolvedPath, err := filepath.EvalSymlinks(absolutePath)
	if err != nil {
		return nil, fmt.Errorf("resolve read-only SQLite path: %w", err)
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("SQLite database %q is not a regular file", path)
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
	databaseURL := (&url.URL{Scheme: "file", Path: resolvedPath}).String()
	query := url.Values{}
	query.Set("mode", "ro")
	query.Add("_pragma", "busy_timeout(10000)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "query_only(1)")
	connector, err := sqlite.NewConnector(databaseURL + "?" + query.Encode())
	if err != nil {
		return nil, fmt.Errorf("create read-only SQLite connector: %w", err)
	}
	db := sql.OpenDB(debugConnector{Connector: connector})
	db.SetMaxOpenConns(pool.MaxOpen)
	db.SetMaxIdleConns(pool.MaxIdle)
	db.SetConnMaxLifetime(pool.MaxLifetime)
	db.SetConnMaxIdleTime(pool.MaxIdleTime)
	store := &Store{readDB: db, dialect: dialectSQLite}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping read-only SQLite database: %w", err)
	}
	return store, nil
}

// HasApplicationTables reports whether an existing store contains any table
// owned by this application.
func (s *Store) HasApplicationTables(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("database reader is unavailable")
	}
	s.mu.RLock()
	dialect := s.dialect
	s.mu.RUnlock()
	found := false
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		tables, err := restoreTableNames(ctx, db, dialect)
		if err != nil {
			return err
		}
		for _, table := range tables {
			if applicationTable(table) {
				found = true
				break
			}
		}
		return nil
	})
	return found, err
}

// DropApplicationTables drops only this application's tables, with dependent
// tables first and server_state last so an interrupted reset remains stale.
func (s *Store) DropApplicationTables(ctx context.Context) error {
	if s == nil {
		return errors.New("application table reset requires a database store")
	}
	s.mu.RLock()
	dialect := s.dialect
	s.mu.RUnlock()
	var tables []string
	if err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		var err error
		tables, err = restoreTableNames(ctx, db, dialect)
		return err
	}); err != nil {
		return err
	}
	order := applicationTableOrder()
	rank := make(map[string]int, len(order))
	for index, name := range order {
		rank[name] = index
	}
	var selected []string
	for _, name := range tables {
		if applicationTable(name) {
			selected = append(selected, name)
		}
	}
	sort.SliceStable(selected, func(left, right int) bool {
		leftName := strings.TrimPrefix(selected[left], "srv_")
		rightName := strings.TrimPrefix(selected[right], "srv_")
		if leftName == "server_state" {
			return false
		}
		if rightName == "server_state" {
			return true
		}
		return rank[leftName] > rank[rightName]
	})
	return s.Write(ctx, func(tx *sql.Tx) error {
		for _, table := range selected {
			if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+quoteRestoreIdentifier(table, dialect)); err != nil {
				return fmt.Errorf("drop application table %q: %w", table, err)
			}
		}
		return nil
	})
}

func applicationTable(name string) bool {
	if strings.HasPrefix(name, "usr_") {
		return false
	}
	name = strings.TrimPrefix(name, "srv_")
	if IsRestoreSystemTable(name) {
		return true
	}
	for _, statement := range createTables {
		fields := strings.Fields(statement)
		if len(fields) > 5 && strings.EqualFold(fields[0], "CREATE") && strings.EqualFold(fields[1], "TABLE") && fields[4] == "EXISTS" && strings.Trim(fields[5], "`\"") == name {
			return true
		}
	}
	return false
}

func applicationTableOrder() []string {
	order := make([]string, 0, len(createTables)+len(restoreSystemTables))
	for _, statement := range createTables {
		fields := strings.Fields(statement)
		if len(fields) > 5 && fields[4] == "EXISTS" {
			order = append(order, strings.Trim(fields[5], "`\""))
		}
	}
	for name := range restoreSystemTables {
		found := false
		for _, current := range order {
			if current == name {
				found = true
				break
			}
		}
		if !found {
			order = append(order, name)
		}
	}
	return order
}
