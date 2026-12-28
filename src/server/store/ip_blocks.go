package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/apimgr/jokes/src/ipblock"
)

// LoadTemporaryIPBlocks returns persisted automatic blocks so the manager can release expired or allowlisted rows.
func (s *Store) LoadTemporaryIPBlocks(ctx context.Context, now time.Time) ([]ipblock.Block, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	blocks := make([]ipblock.Block, 0)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `
			SELECT ip, cidr, type, reason, blocked_at, expires_at, offense_count, auto_blocked
			FROM ip_blocks WHERE type = 'temporary' ORDER BY CASE WHEN expires_at IS NULL OR expires_at <= ? THEN 0 ELSE 1 END, ip`, now.UTC().Unix())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var block ipblock.Block
			var cidr, reason sql.NullString
			var blockedAt, expiresAt sql.NullInt64
			var autoBlocked bool
			if err := rows.Scan(&block.IP, &cidr, &block.Type, &reason, &blockedAt, &expiresAt, &block.OffenseCount, &autoBlocked); err != nil {
				return err
			}
			block.CIDR = cidr.String
			block.Reason = reason.String
			block.BlockedAt = fromUnixSeconds(blockedAt)
			expires := fromUnixSeconds(expiresAt)
			block.ExpiresAt = &expires
			block.AutoBlocked = autoBlocked
			blocks = append(blocks, block)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("load temporary IP blocks: %w", err)
	}
	return blocks, nil
}

// RecordTemporaryIPBlock stores a temporary block and increments its offense count atomically.
func (s *Store) RecordTemporaryIPBlock(ctx context.Context, block ipblock.Block) (ipblock.Block, error) {
	if block.IP == "" || block.ExpiresAt == nil || block.Type != ipblock.BlockTypeTemporary || !block.AutoBlocked {
		return ipblock.Block{}, fmt.Errorf("temporary IP block is invalid")
	}
	var saved ipblock.Block
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ip_blocks (ip, cidr, type, reason, blocked_at, expires_at, offense_count, auto_blocked)
			VALUES (?, NULL, 'temporary', ?, ?, ?, 1, ?)
			ON CONFLICT(ip) DO UPDATE SET
				type = 'temporary', reason = excluded.reason,
				expires_at = MAX(COALESCE(ip_blocks.expires_at, 0), excluded.expires_at),
				offense_count = ip_blocks.offense_count + 1, auto_blocked = excluded.auto_blocked`,
			block.IP, block.Reason, block.BlockedAt.UTC().Unix(), block.ExpiresAt.UTC().Unix(), s.sqlBoolean(block.AutoBlocked)); err != nil {
			return err
		}
		var cidr, reason sql.NullString
		var blockedAt, expiresAt sql.NullInt64
		var autoBlocked bool
		if err := tx.QueryRowContext(ctx, `
			SELECT ip, cidr, type, reason, blocked_at, expires_at, offense_count, auto_blocked
			FROM ip_blocks WHERE ip = ?`, block.IP).Scan(&saved.IP, &cidr, &saved.Type, &reason, &blockedAt, &expiresAt, &saved.OffenseCount, &autoBlocked); err != nil {
			return err
		}
		saved.CIDR = cidr.String
		saved.Reason = reason.String
		saved.BlockedAt = fromUnixSeconds(blockedAt)
		expires := fromUnixSeconds(expiresAt)
		saved.ExpiresAt = &expires
		saved.AutoBlocked = autoBlocked
		return nil
	})
	if err != nil {
		return ipblock.Block{}, fmt.Errorf("store temporary IP block: %w", err)
	}
	return saved, nil
}

// DeleteTemporaryIPBlocks removes the selected automatic block records.
func (s *Store) DeleteTemporaryIPBlocks(ctx context.Context, ips []string) error {
	if len(ips) == 0 {
		return nil
	}
	const batchSize = 500
	const batchYield = 10 * time.Millisecond
	for start := 0; start < len(ips); start += batchSize {
		end := start + batchSize
		if end > len(ips) {
			end = len(ips)
		}
		batch := ips[start:end]
		if err := s.Write(ctx, func(tx *sql.Tx) error {
			for _, ip := range batch {
				if _, err := tx.ExecContext(ctx, `DELETE FROM ip_blocks WHERE ip = ? AND type = 'temporary' AND auto_blocked = ?`, ip, s.sqlBoolean(true)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if end < len(ips) {
			timer := time.NewTimer(batchYield)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}
