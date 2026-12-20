package store

import (
	"context"
	"database/sql"
	"fmt"
)

// HealthRequestBucket is one UTC-hour bucket in the public health aggregate.
type HealthRequestBucket struct {
	Hour  int64
	Count int64
}

// LoadHealthRequestStats returns the persisted lifetime count and rolling buckets.
func (s *Store) LoadHealthRequestStats(ctx context.Context) (int64, []HealthRequestBucket, error) {
	var total int64
	buckets := make([]HealthRequestBucket, 0, 24)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT request_count FROM health_request_totals WHERE id=1`).Scan(&total); err != nil && err != sql.ErrNoRows {
			return err
		}
		rows, err := db.QueryContext(ctx, `SELECT bucket_hour, request_count FROM health_request_buckets ORDER BY bucket_hour`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var bucket HealthRequestBucket
			if err := rows.Scan(&bucket.Hour, &bucket.Count); err != nil {
				return err
			}
			buckets = append(buckets, bucket)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, nil, fmt.Errorf("load health request statistics: %w", err)
	}
	return total, buckets, nil
}

// SaveHealthRequestStats atomically replaces the lifetime count and rolling buckets.
func (s *Store) SaveHealthRequestStats(ctx context.Context, total int64, buckets []HealthRequestBucket) error {
	if total < 0 || len(buckets) > 24 {
		return fmt.Errorf("health request statistics are outside supported bounds")
	}
	for _, bucket := range buckets {
		if bucket.Hour < 0 || bucket.Count < 0 {
			return fmt.Errorf("health request bucket is outside supported bounds")
		}
	}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO health_request_totals(id, request_count) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET request_count=excluded.request_count`, total); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM health_request_buckets`); err != nil {
			return err
		}
		for _, bucket := range buckets {
			if _, err := tx.ExecContext(ctx, `INSERT INTO health_request_buckets(bucket_hour, request_count) VALUES (?, ?) ON CONFLICT(bucket_hour) DO UPDATE SET request_count=excluded.request_count`, bucket.Hour, bucket.Count); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save health request statistics: %w", err)
	}
	return nil
}
