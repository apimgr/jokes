package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// MirrorConflict records safe row identity and timestamps for an unapplied
// local write whose remote row changed during the outage.
type MirrorConflict struct {
	Table         string
	RowKey        string
	LocalUpdated  string
	RemoteUpdated string
}

// ReplaySummary reports journal mutations reconciled with the remote primary.
type ReplaySummary struct {
	Applied   int
	Skipped   int
	Conflicts []MirrorConflict
}

type mirrorJournalEntry struct {
	Sequence      int64
	Table         string
	RowKey        string
	Operation     string
	RowData       sql.NullString
	BaseUpdatedAt sql.NullString
	BaseRow       sql.NullString
}

// ReplayJournal applies committed outage writes in sequence, retaining remote
// values when a row no longer matches the local write's recorded base.
func (cache *ReadCache) ReplayJournal(ctx context.Context, remote *Store) (ReplaySummary, error) {
	var summary ReplaySummary
	if cache == nil || remote == nil || !remote.IsRemote() {
		return summary, errors.New("journal replay requires an active remote database")
	}
	mode, err := cache.Mode(ctx)
	if err != nil {
		return summary, fmt.Errorf("read local mirror mode: %w", err)
	}
	if mode != "degraded" {
		return summary, fmt.Errorf("journal replay requires degraded mode, got %q", mode)
	}
	secretKey, err := cache.copySecretEncryptionKey()
	if err != nil {
		return summary, fmt.Errorf("load local mirror encryption key: %w", err)
	}
	defer wipeMirrorSecret(secretKey)
	for {
		entry, found, err := cache.nextJournalEntry(ctx)
		if err != nil {
			return summary, err
		}
		if !found {
			return summary, nil
		}
		conflict, applied, err := remote.replayMirrorEntry(ctx, entry, secretKey)
		if err != nil {
			return summary, fmt.Errorf("replay local database journal sequence %d: %w", entry.Sequence, err)
		}
		if err := cache.removeJournalEntry(ctx, entry.Sequence); err != nil {
			return summary, fmt.Errorf("remove replayed local database journal sequence %d: %w", entry.Sequence, err)
		}
		if conflict != nil {
			summary.Conflicts = append(summary.Conflicts, *conflict)
		} else if applied {
			summary.Applied++
		} else {
			summary.Skipped++
		}
	}
}

func (cache *ReadCache) nextJournalEntry(ctx context.Context) (mirrorJournalEntry, bool, error) {
	var entry mirrorJournalEntry
	err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT seq, table_name, row_key, op, row_data, base_updated_at, base_row
			FROM mirror_journal ORDER BY seq LIMIT 1`).Scan(
			&entry.Sequence, &entry.Table, &entry.RowKey, &entry.Operation,
			&entry.RowData, &entry.BaseUpdatedAt, &entry.BaseRow,
		)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorJournalEntry{}, false, nil
	}
	if err != nil {
		return mirrorJournalEntry{}, false, fmt.Errorf("read next local database journal entry: %w", err)
	}
	return entry, true, nil
}

func (cache *ReadCache) removeJournalEntry(ctx context.Context, sequence int64) error {
	return cache.store.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM mirror_journal WHERE seq=?`, sequence)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("journal entry changed during replay")
		}
		return nil
	})
}

func (remote *Store) replayMirrorEntry(ctx context.Context, entry mirrorJournalEntry, secretKey []byte) (*MirrorConflict, bool, error) {
	if !isCachedTable(entry.Table) {
		return nil, false, fmt.Errorf("journal table %q is not mirrored", entry.Table)
	}
	if entry.Operation != "insert" && entry.Operation != "update" && entry.Operation != "delete" {
		return nil, false, fmt.Errorf("journal operation %q is invalid", entry.Operation)
	}
	var conflict *MirrorConflict
	applied := false
	transactionContext, cancel := context.WithTimeout(ctx, remoteWriteTimeout)
	defer cancel()
	remote.mu.RLock()
	defer remote.mu.RUnlock()
	if remote.writeDB == nil {
		return nil, false, errors.New("remote database writer is unavailable")
	}
	_, err := remote.writeOnce(transactionContext, func(tx *sql.Tx) error {
		columns, primaryKey, err := tableDefinition(transactionContext, tx, entry.Table)
		if err != nil {
			return err
		}
		if !containsColumn(columns, primaryKey) {
			return errors.New("remote table primary key is unavailable")
		}
		var desired map[string]any
		if entry.RowData.Valid {
			desired, err = decodeJournalRow(entry.RowData.String)
			if err != nil {
				return err
			}
			if entry.Table == "app_secrets" {
				value, ok := desired["value"].(string)
				if !ok {
					return errors.New("journaled application secret is invalid")
				}
				plain, decryptErr := decryptMirrorSecret(value, secretKey)
				if decryptErr != nil {
					return errors.New("journaled application secret could not be decrypted")
				}
				desired["value"] = plain
			}
		}
		base := map[string]any(nil)
		if entry.BaseRow.Valid {
			base, err = decodeJournalRow(entry.BaseRow.String)
			if err != nil {
				return err
			}
		}
		current, exists, err := readRemoteJournalRow(transactionContext, tx, remote.dialect, entry.Table, primaryKey, entry.RowKey, columns)
		if err != nil {
			return err
		}
		if entry.Operation == "delete" && !exists || entry.Operation != "delete" && exists && rowsEqual(current, desired, columns) {
			applied = false
			return nil
		}
		if journalBaseMatches(columns, current, exists, base, entry.BaseUpdatedAt) {
			if entry.Operation == "delete" {
				_, err = tx.ExecContext(transactionContext, `DELETE FROM `+quoteIdentifier(entry.Table)+` WHERE `+quoteIdentifier(primaryKey)+`=?`, journalKeyValue(entry.RowKey, current[primaryKey]))
			} else {
				statement, values, buildErr := journalUpsert(entry.Table, columns, primaryKey, desired)
				if buildErr != nil {
					return buildErr
				}
				_, err = tx.ExecContext(transactionContext, statement, values...)
			}
			if err == nil {
				applied = true
			}
			return err
		}
		localUpdated := updatedAtValue(desired)
		if localUpdated == "" {
			localUpdated = updatedAtValue(base)
		}
		conflict = &MirrorConflict{Table: entry.Table, RowKey: entry.RowKey, LocalUpdated: localUpdated, RemoteUpdated: updatedAtValue(current)}
		return nil
	})
	return conflict, applied, err
}

func isCachedTable(table string) bool {
	for _, candidate := range cachedTables {
		if candidate == table {
			return true
		}
	}
	return false
}

func containsColumn(columns []string, name string) bool {
	return columnIndex(columns, name) >= 0
}

func readRemoteJournalRow(ctx context.Context, tx *sql.Tx, dialect sqlDialect, table, primaryKey, rowKey string, columns []string) (map[string]any, bool, error) {
	query := `SELECT ` + quoteColumns(columns) + ` FROM ` + quoteIdentifier(table)
	if dialect == dialectMSSQL {
		query += ` WITH (UPDLOCK, ROWLOCK)`
	}
	query += ` WHERE ` + quoteIdentifier(primaryKey) + `=?`
	if dialect == dialectPostgres || dialect == dialectMySQL {
		query += ` FOR UPDATE`
	}
	values := make([]any, len(columns))
	destinations := make([]any, len(columns))
	for index := range values {
		destinations[index] = &values[index]
	}
	err := tx.QueryRowContext(ctx, query, rowKey).Scan(destinations...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	row := make(map[string]any, len(columns))
	for index, column := range columns {
		row[column] = comparableValue(values[index])
	}
	return row, true, nil
}

func journalBaseMatches(columns []string, current map[string]any, exists bool, base map[string]any, baseUpdatedAt sql.NullString) bool {
	if base == nil {
		return !exists
	}
	if !exists {
		return false
	}
	if containsColumn(columns, "updated_at") {
		return comparableString(current["updated_at"]) == baseUpdatedAt.String
	}
	return rowsEqual(current, base, columns)
}

func rowsEqual(left, right map[string]any, columns []string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	for _, column := range columns {
		if !reflect.DeepEqual(comparableValue(left[column]), comparableValue(right[column])) {
			return false
		}
	}
	return true
}

func decodeJournalRow(encoded string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(encoded))
	decoder.UseNumber()
	var raw map[string]json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode journal row: %w", err)
	}
	row := make(map[string]any, len(raw))
	for column, value := range raw {
		decoded, err := decodeJournalValue(value)
		if err != nil {
			return nil, fmt.Errorf("decode journal column %q: %w", column, err)
		}
		row[column] = decoded
	}
	return row, nil
}

func decodeJournalValue(encoded json.RawMessage) (any, error) {
	if bytes.Equal(encoded, []byte("null")) {
		return nil, nil
	}
	var blob struct {
		Hex string `json:"$blob"`
	}
	if len(encoded) > 0 && encoded[0] == '{' {
		if err := json.Unmarshal(encoded, &blob); err != nil {
			return nil, err
		}
		if blob.Hex == "" {
			return nil, errors.New("journal blob marker is empty")
		}
		decoded, err := hex.DecodeString(blob.Hex)
		if err != nil {
			return nil, errors.New("journal blob marker is invalid")
		}
		return decoded, nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if number, ok := value.(json.Number); ok {
		if integer, err := number.Int64(); err == nil {
			return integer, nil
		}
		floating, err := number.Float64()
		if err != nil {
			return nil, err
		}
		return floating, nil
	}
	return value, nil
}

func journalUpsert(table string, columns []string, primaryKey string, row map[string]any) (string, []any, error) {
	values := make([]any, len(columns))
	for index, column := range columns {
		value, exists := row[column]
		if !exists {
			return "", nil, fmt.Errorf("journal row is missing column %q", column)
		}
		values[index] = driverJournalValue(value)
	}
	return cacheUpsertSQL(table, columns, primaryKey), values, nil
}

func driverJournalValue(value any) any {
	if data, ok := value.([]byte); ok {
		return append([]byte(nil), data...)
	}
	return value
}

func journalKeyValue(key string, current any) any {
	if current == nil {
		return key
	}
	switch current.(type) {
	case int64, int32, int, uint64, uint32, uint:
		if value, err := strconv.ParseInt(key, 10, 64); err == nil {
			return value
		}
	}
	return key
}

func comparableValue(value any) any {
	switch value := value.(type) {
	case []byte:
		return append([]byte(nil), value...)
	case time.Time:
		return value.UTC().Format(time.RFC3339Nano)
	case json.Number:
		if integer, err := value.Int64(); err == nil {
			return integer
		}
		floating, _ := value.Float64()
		return floating
	default:
		return value
	}
}

func comparableString(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(comparableValue(value))
}

func updatedAtValue(row map[string]any) string {
	if row == nil {
		return ""
	}
	return comparableString(row["updated_at"])
}
