package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/ipblock"
)

func TestTemporaryIPBlockPersistenceAndExpiry(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "ip-blocks.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	expires := now.Add(time.Hour)
	block := ipblock.Block{IP: "203.0.113.7", Type: ipblock.BlockTypeTemporary, Reason: "request flood", BlockedAt: now, ExpiresAt: &expires, OffenseCount: 1, AutoBlocked: true}
	first, err := store.RecordTemporaryIPBlock(ctx, block)
	if err != nil || first.OffenseCount != 1 || first.Reason != block.Reason || first.ExpiresAt == nil || !first.ExpiresAt.Equal(expires) {
		t.Fatalf("first RecordTemporaryIPBlock() = %+v, %v", first, err)
	}
	secondExpiry := now.Add(30 * time.Minute)
	block.ExpiresAt = &secondExpiry
	second, err := store.RecordTemporaryIPBlock(ctx, block)
	if err != nil || second.OffenseCount != 2 || second.ExpiresAt == nil || !second.ExpiresAt.Equal(expires) {
		t.Fatalf("repeat RecordTemporaryIPBlock() = %+v, %v; want count 2 and extended expiry", second, err)
	}
	loaded, err := store.LoadTemporaryIPBlocks(ctx, now.Add(10*time.Minute))
	if err != nil || len(loaded) != 1 || loaded[0].IP != block.IP || loaded[0].OffenseCount != 2 {
		t.Fatalf("LoadTemporaryIPBlocks() = %+v, %v", loaded, err)
	}
	loaded, err = store.LoadTemporaryIPBlocks(ctx, expires.Add(time.Second))
	if err != nil || len(loaded) != 1 || loaded[0].IP != block.IP {
		t.Fatalf("expired LoadTemporaryIPBlocks() = %+v, %v; want persisted expired row for manager cleanup", loaded, err)
	}
	if err := store.DeleteTemporaryIPBlocks(ctx, []string{block.IP}); err != nil {
		t.Fatalf("DeleteTemporaryIPBlocks() error = %v", err)
	}
}

func TestTemporaryIPBlockRepairsMissingExpiry(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "ip-block-missing-expiry.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO ip_blocks (ip, type, reason, blocked_at, expires_at, offense_count, auto_blocked) VALUES (?, 'temporary', ?, ?, NULL, 1, 1)`, "203.0.113.8", "request flood", now.Unix())
		return err
	}); err != nil {
		t.Fatalf("seed temporary block without expiry: %v", err)
	}
	expires := now.Add(time.Hour)
	block, err := store.RecordTemporaryIPBlock(ctx, ipblock.Block{IP: "203.0.113.8", Type: ipblock.BlockTypeTemporary, Reason: "request flood", BlockedAt: now, ExpiresAt: &expires, AutoBlocked: true})
	if err != nil || block.ExpiresAt == nil || !block.ExpiresAt.Equal(expires) {
		t.Fatalf("RecordTemporaryIPBlock() = %+v, %v; want expiry repaired", block, err)
	}
}

func TestDeleteTemporaryIPBlocksHandlesMultipleBatches(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "ip-block-batches.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	ips := make([]string, 501)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		for index := range ips {
			ips[index] = fmt.Sprintf("2001:db8::%x", index+1)
			if _, err := tx.ExecContext(ctx, `INSERT INTO ip_blocks (ip, type, reason, blocked_at, expires_at, offense_count, auto_blocked) VALUES (?, 'temporary', 'cleanup test', ?, ?, 1, 1)`, ips[index], time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed temporary blocks: %v", err)
	}
	if err := store.DeleteTemporaryIPBlocks(ctx, ips); err != nil {
		t.Fatalf("DeleteTemporaryIPBlocks() error = %v", err)
	}
	var remaining int
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM ip_blocks WHERE type = 'temporary' AND auto_blocked = 1`).Scan(&remaining)
	}); err != nil {
		t.Fatalf("count temporary blocks: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining temporary blocks = %d, want 0", remaining)
	}
}
