// Package token implements anonymous owner and linked API tokens.
package token

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/jokes/src/metrics"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/google/uuid"
)

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func newPublicID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

var (
	ErrNotFound      = errors.New("token not found")
	ErrLinked        = errors.New("primary token required")
	ErrLimit         = errors.New("linked token limit reached")
	ErrDuplicateName = errors.New("token name already exists")
	ErrInvalid       = errors.New("invalid token")
)

type Manager struct {
	store         *database.Store
	keyMu         sync.RWMutex
	key           []byte
	previousKey   []byte
	previousUntil time.Time
	limit         int
	metrics       atomic.Pointer[metrics.Metrics]
	usageMu       sync.Mutex
	pendingUsage  map[int64]usageRecord
}

type usageRecord struct {
	ownerID string
	usedAt  int64
}

type Record struct {
	ID        int64      `json:"-"`
	PublicID  string     `json:"id"`
	OwnerID   string     `json:"-"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name,omitempty"`
	Scope     string     `json:"scope"`
	Prefix    string     `json:"prefix"`
	Last4     string     `json:"last4"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  *time.Time `json:"last_used_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

type Identity struct {
	OwnerID string
	TokenID int64
	Kind    string
	Record  Record
}

func NewManager(store *database.Store, encryptionKey []byte, maxLinked int) (*Manager, error) {
	if store == nil {
		return nil, errors.New("token database is required")
	}
	if len(encryptionKey) != 32 {
		return nil, errors.New("token encryption key must be 32 bytes")
	}
	if maxLinked <= 0 {
		maxLinked = 25
	}
	return &Manager{store: store, key: append([]byte(nil), encryptionKey...), limit: maxLinked, pendingUsage: make(map[int64]usageRecord)}, nil
}

// MaxLinked returns the configured per-owner limit for linked tokens.
func (m *Manager) MaxLinked() int {
	if m == nil {
		return 0
	}
	return m.limit
}

// PurgeIdleOwners deletes token owners that have no app resources and have not
// used a token within idleDays. This project stores no owner-owned resources,
// so every idle owner is eligible when the policy is enabled.
func (m *Manager) PurgeIdleOwners(ctx context.Context, idleDays int) (int64, error) {
	if m == nil || m.store == nil {
		return 0, errors.New("token manager is unavailable")
	}
	if idleDays <= 0 {
		return 0, nil
	}
	now := time.Now().UTC().Unix()
	cutoff := int64(0)
	if int64(idleDays) <= now/(24*60*60) {
		cutoff = now - int64(idleDays)*(24*60*60)
	}
	var deleted int64
	lastID := ""
	for {
		var batchLastID string
		var batchDeleted int64
		err := m.store.Write(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM owners WHERE last_seen_at < ? AND id > ? ORDER BY id LIMIT 500`, cutoff, lastID)
			if err != nil {
				return err
			}
			ownerIDs := make([]string, 0, 500)
			for rows.Next() {
				var ownerID string
				if err := rows.Scan(&ownerID); err != nil {
					_ = rows.Close()
					return err
				}
				ownerIDs = append(ownerIDs, ownerID)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if len(ownerIDs) > 0 {
				batchLastID = ownerIDs[len(ownerIDs)-1]
			}
			for _, ownerID := range ownerIDs {
				result, err := tx.ExecContext(ctx, `DELETE FROM owners WHERE id = ? AND last_seen_at < ?`, ownerID, cutoff)
				if err != nil {
					return err
				}
				count, err := result.RowsAffected()
				if err != nil {
					return err
				}
				batchDeleted += count
			}
			return nil
		})
		if err != nil {
			return deleted, err
		}
		if batchLastID == "" {
			return deleted, nil
		}
		deleted += batchDeleted
		lastID = batchLastID
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return deleted, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *Manager) Issue(ctx context.Context) (string, string, Record, error) {
	ownerID, err := randomString(32)
	if err != nil {
		return "", "", Record{}, err
	}
	raw, err := randomToken()
	if err != nil {
		return "", "", Record{}, err
	}
	enc, err := m.encrypt(raw)
	if err != nil {
		return "", "", Record{}, err
	}
	publicID, err := newPublicID()
	if err != nil {
		return "", "", Record{}, err
	}
	now := time.Now().UTC().Unix()
	var id int64
	err = m.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO owners(id, created_at, last_seen_at) VALUES(?, ?, ?)`, ownerID, now, now); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(owner_id,public_id,kind,scope,token_hash,token_prefix,token_last4,token_enc,created_at) VALUES(?,?,'primary','global',?,?,?,?,?)`, ownerID, publicID, hash(raw), raw[:12], raw[len(raw)-4:], enc, now)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		return err
	})
	if err != nil {
		return "", "", Record{}, err
	}
	return ownerID, raw, Record{ID: id, PublicID: publicID, OwnerID: ownerID, Kind: "primary", Scope: "global", Prefix: raw[:12], Last4: raw[len(raw)-4:], CreatedAt: time.Unix(now, 0).UTC()}, nil
}

func (m *Manager) Authenticate(ctx context.Context, raw string) (Identity, error) {
	started := time.Now()
	if !validFormat(raw) {
		m.recordAuth("api_token", "failed")
		padAuthenticationFailure(started)
		return Identity{}, ErrInvalid
	}
	result, err := m.Lookup(ctx, raw)
	if err != nil {
		m.recordAuth("api_token", "failed")
		padAuthenticationFailure(started)
		return Identity{}, err
	}
	// Keep per-request usage in memory; the application flushes it in one
	// transaction every 30 seconds and once more after requests drain.
	m.recordUsage(result, time.Now().UTC().Unix())
	method := "api_token"
	if result.Kind == "primary" {
		method = "owner_token"
	}
	m.recordAuth(method, "success")
	return result, nil
}

func padAuthenticationFailure(started time.Time) {
	const minimum = 100 * time.Millisecond
	if elapsed := time.Since(started); elapsed < minimum {
		time.Sleep(minimum - elapsed)
	}
}

func (m *Manager) recordUsage(identity Identity, usedAt int64) {
	if m == nil || identity.TokenID <= 0 || identity.OwnerID == "" {
		return
	}
	m.usageMu.Lock()
	defer m.usageMu.Unlock()
	if m.pendingUsage == nil {
		m.pendingUsage = make(map[int64]usageRecord)
	}
	previous := m.pendingUsage[identity.TokenID]
	if usedAt > previous.usedAt {
		m.pendingUsage[identity.TokenID] = usageRecord{ownerID: identity.OwnerID, usedAt: usedAt}
	}
}

// FlushUsage persists accumulated token and owner activity in one transaction.
// Rows last updated within 60 seconds are skipped to avoid frequent writes.
func (m *Manager) FlushUsage(ctx context.Context) error {
	if m == nil || m.store == nil {
		return errors.New("token manager is unavailable")
	}
	m.usageMu.Lock()
	pending := m.pendingUsage
	m.pendingUsage = make(map[int64]usageRecord)
	m.usageMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	usedAt := time.Now().UTC().Unix()
	owners := make(map[string]struct{})
	for _, record := range pending {
		owners[record.ownerID] = struct{}{}
	}
	err := m.store.Write(ctx, func(tx *sql.Tx) error {
		for tokenID := range pending {
			if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at < ?)`, usedAt, tokenID, usedAt-60); err != nil {
				return err
			}
		}
		for ownerID := range owners {
			if _, err := tx.ExecContext(ctx, `UPDATE owners SET last_seen_at=? WHERE id=? AND last_seen_at < ?`, usedAt, ownerID, usedAt-60); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		m.usageMu.Lock()
		for tokenID, record := range pending {
			if current := m.pendingUsage[tokenID]; current.usedAt < record.usedAt {
				m.pendingUsage[tokenID] = record
			}
		}
		m.usageMu.Unlock()
	}
	return err
}

// Lookup validates a token without updating last-used state or authentication metrics.
func (m *Manager) Lookup(ctx context.Context, raw string) (Identity, error) {
	if m == nil || !validFormat(raw) {
		return Identity{}, ErrInvalid
	}
	var result Identity
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		r := Record{}
		var created int64
		var rotated, expires, used, revoked sql.NullInt64
		var owner string
		var kind string
		err := db.QueryRowContext(ctx, `SELECT id,public_id,owner_id,kind,COALESCE(name,''),scope,token_prefix,token_last4,created_at,rotated_at,expires_at,last_used_at,revoked_at FROM api_tokens WHERE token_hash=?`, hash(raw)).Scan(&r.ID, &r.PublicID, &owner, &kind, &r.Name, &r.Scope, &r.Prefix, &r.Last4, &created, &rotated, &expires, &used, &revoked)
		if err != nil {
			if err == sql.ErrNoRows {
				return ErrInvalid
			}
			return err
		}
		now := time.Now().UTC().Unix()
		if revoked.Valid || expires.Valid && expires.Int64 <= now {
			return ErrInvalid
		}
		r.OwnerID = owner
		r.Kind = kind
		r.CreatedAt = time.Unix(created, 0).UTC()
		r.RotatedAt = nullableTime(rotated)
		r.ExpiresAt = nullableTime(expires)
		r.LastUsed = nullableTime(used)
		r.RevokedAt = nullableTime(revoked)
		result = Identity{OwnerID: owner, TokenID: r.ID, Kind: kind, Record: r}
		return nil
	})
	if err != nil {
		return Identity{}, err
	}
	return result, nil
}

func (m *Manager) SetMetrics(recorder *metrics.Metrics) { m.metrics.Store(recorder) }

func (m *Manager) recordAuth(method, status string) {
	if recorder := m.metrics.Load(); recorder != nil {
		recorder.RecordAuthentication(method, status)
	}
}

func (m *Manager) UpdateMetrics(ctx context.Context) {
	recorder := m.metrics.Load()
	if recorder == nil {
		return
	}
	var primary, linked int
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(CASE WHEN kind='primary' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>strftime('%s','now')) THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN kind='linked' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>strftime('%s','now')) THEN 1 ELSE 0 END),0)
			FROM api_tokens`).Scan(&primary, &linked)
	})
	if err == nil {
		recorder.SetOwnerTokenCounts(primary, linked)
	}
}

func (m *Manager) List(ctx context.Context, owner string) ([]Record, error) {
	out := []Record{}
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT id,public_id,owner_id,kind,COALESCE(name,''),scope,token_prefix,token_last4,created_at,rotated_at,expires_at,last_used_at,revoked_at FROM api_tokens WHERE owner_id=? ORDER BY kind DESC,id`, owner)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			r := Record{}
			var created int64
			var rotated, expires, used, revoked sql.NullInt64
			if err := rows.Scan(&r.ID, &r.PublicID, &r.OwnerID, &r.Kind, &r.Name, &r.Scope, &r.Prefix, &r.Last4, &created, &rotated, &expires, &used, &revoked); err != nil {
				return err
			}
			r.CreatedAt = time.Unix(created, 0).UTC()
			r.RotatedAt = nullableTime(rotated)
			r.ExpiresAt = nullableTime(expires)
			r.LastUsed = nullableTime(used)
			r.RevokedAt = nullableTime(revoked)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func (m *Manager) Reveal(ctx context.Context, owner string, id int64) (string, error) {
	var encrypted string
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT token_enc FROM api_tokens WHERE owner_id=? AND id=? AND revoked_at IS NULL`, owner, id).Scan(&encrypted)
	})
	if err != nil {
		return "", ErrNotFound
	}
	plain, usedPrevious, err := m.decryptWithSource(encrypted)
	if err != nil {
		log.Printf("ERROR security.decrypt_failed table=api_tokens row_id=%d", id)
	}
	if err == nil && usedPrevious {
		updated, encryptErr := m.encrypt(plain)
		if encryptErr == nil {
			err = m.store.Write(ctx, func(tx *sql.Tx) error {
				_, updateErr := tx.ExecContext(ctx, `UPDATE api_tokens SET token_enc=? WHERE owner_id=? AND id=? AND token_enc=?`, updated, owner, id, encrypted)
				return updateErr
			})
		}
	}
	return plain, err
}

func (m *Manager) CreateLinked(ctx context.Context, owner, name, expiry string, requestedScope ...string) (string, Record, error) {
	name = strings.TrimSpace(name)
	if len(name) < 1 || len(name) > 64 {
		return "", Record{}, errors.New("name must contain 1 to 64 characters")
	}
	scope := "read-write"
	if len(requestedScope) > 0 && strings.TrimSpace(requestedScope[0]) != "" {
		scope = strings.TrimSpace(requestedScope[0])
	}
	if scope != "read" && scope != "read-write" {
		return "", Record{}, errors.New("scope must be read or read-write")
	}
	var expires *int64
	now := time.Now().UTC()
	switch expiry {
	case "", "never":
	case "7d":
		v := now.Add(7 * 24 * time.Hour).Unix()
		expires = &v
	case "30d":
		v := now.Add(30 * 24 * time.Hour).Unix()
		expires = &v
	case "90d":
		v := now.Add(90 * 24 * time.Hour).Unix()
		expires = &v
	case "1y":
		v := now.AddDate(1, 0, 0).Unix()
		expires = &v
	default:
		d, e := time.Parse("2006-01-02", expiry)
		if e != nil || !d.After(now) {
			return "", Record{}, errors.New("invalid expiry")
		}
		v := d.UTC().Unix()
		expires = &v
	}
	raw, err := randomToken()
	if err != nil {
		return "", Record{}, err
	}
	enc, err := m.encrypt(raw)
	if err != nil {
		return "", Record{}, err
	}
	publicID, err := newPublicID()
	if err != nil {
		return "", Record{}, err
	}
	var rec Record
	err = m.store.Write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)`, owner, now.Unix()).Scan(&count); err != nil {
			return err
		}
		if count >= m.limit {
			return ErrLimit
		}
		var dup int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND lower(name)=lower(?) AND revoked_at IS NULL`, owner, name).Scan(&dup); err != nil {
			return err
		}
		if dup > 0 {
			return ErrDuplicateName
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(owner_id,public_id,kind,name,scope,token_hash,token_prefix,token_last4,token_enc,created_at,expires_at) VALUES(?,?,'linked',?,?,?,?,?,?,?,?)`, owner, publicID, name, scope, hash(raw), raw[:12], raw[len(raw)-4:], enc, now.Unix(), expires)
		if err != nil {
			return err
		}
		id, e := res.LastInsertId()
		if e != nil {
			return e
		}
		rec = Record{ID: id, PublicID: publicID, OwnerID: owner, Kind: "linked", Name: name, Scope: scope, Prefix: raw[:12], Last4: raw[len(raw)-4:], CreatedAt: now}
		if expires != nil {
			rec.ExpiresAt = nullableTime(sql.NullInt64{Int64: *expires, Valid: true})
		}
		return nil
	})
	return raw, rec, err
}

func (m *Manager) Rotate(ctx context.Context, owner string, id int64) (string, error) {
	raw, err := randomToken()
	if err != nil {
		return "", err
	}
	enc, err := m.encrypt(raw)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Unix()
	err = m.store.Write(ctx, func(tx *sql.Tx) error {
		res, e := tx.ExecContext(ctx, `UPDATE api_tokens SET token_hash=?,token_prefix=?,token_last4=?,token_enc=?,rotated_at=? WHERE owner_id=? AND id=? AND revoked_at IS NULL`, hash(raw), raw[:12], raw[len(raw)-4:], enc, now, owner, id)
		if e != nil {
			return e
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	return raw, err
}

func (m *Manager) Update(ctx context.Context, owner string, id int64, name, expiry string) error {
	name = strings.TrimSpace(name)
	if len(name) < 1 || len(name) > 64 {
		return errors.New("name must contain 1 to 64 characters")
	}
	var expires any
	if expiry != "" && expiry != "never" {
		var t time.Time
		var err error
		switch expiry {
		case "7d":
			t = time.Now().Add(7 * 24 * time.Hour)
		case "30d":
			t = time.Now().Add(30 * 24 * time.Hour)
		case "90d":
			t = time.Now().Add(90 * 24 * time.Hour)
		case "1y":
			t = time.Now().AddDate(1, 0, 0)
		default:
			t, err = time.Parse("2006-01-02", expiry)
		}
		if err != nil || !t.After(time.Now()) {
			return errors.New("invalid expiry")
		}
		expires = t.UTC().Unix()
	}
	return m.store.Write(ctx, func(tx *sql.Tx) error {
		var dup int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND id<>? AND lower(name)=lower(?) AND revoked_at IS NULL`, owner, id, name).Scan(&dup); err != nil {
			return err
		}
		if dup > 0 {
			return ErrDuplicateName
		}
		res, err := tx.ExecContext(ctx, `UPDATE api_tokens SET name=?,expires_at=? WHERE owner_id=? AND id=? AND kind='linked' AND revoked_at IS NULL`, name, expires, owner, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (m *Manager) RevokeLinked(ctx context.Context, owner string, id int64) error {
	return m.store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=?,revoked_reason='owner' WHERE owner_id=? AND id=? AND kind='linked' AND revoked_at IS NULL`, time.Now().UTC().Unix(), owner, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (m *Manager) RevealLinked(ctx context.Context, owner string, id int64) (string, error) {
	var encrypted string
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT token_enc FROM api_tokens WHERE owner_id=? AND id=? AND kind='linked' AND revoked_at IS NULL`, owner, id).Scan(&encrypted)
	})
	if err != nil {
		return "", ErrNotFound
	}
	plain, usedPrevious, err := m.decryptWithSource(encrypted)
	if err != nil {
		log.Printf("ERROR security.decrypt_failed table=api_tokens row_id=%d", id)
	}
	if err == nil && usedPrevious {
		updated, encryptErr := m.encrypt(plain)
		if encryptErr == nil {
			err = m.store.Write(ctx, func(tx *sql.Tx) error {
				_, updateErr := tx.ExecContext(ctx, `UPDATE api_tokens SET token_enc=? WHERE owner_id=? AND id=? AND token_enc=?`, updated, owner, id, encrypted)
				return updateErr
			})
		}
	}
	return plain, err
}

func (m *Manager) RotateLinked(ctx context.Context, owner string, id int64) (string, error) {
	var kind string
	err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT kind FROM api_tokens WHERE owner_id=? AND id=? AND revoked_at IS NULL`, owner, id).Scan(&kind)
	})
	if err != nil || kind != "linked" {
		return "", ErrNotFound
	}
	return m.Rotate(ctx, owner, id)
}

// Audit records token lifecycle metadata without including credential values.
func (m *Manager) Audit(ctx context.Context, action, owner, prefix, source, scope string) error {
	details, _ := json.Marshal(map[string]string{"source": source, "token_prefix": prefix, "scope": scope})
	return m.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO audit_log(timestamp,level,category,action,target_type,target_id,details,success) VALUES(?, 'info','token',?,'owner',?,?,1)`, time.Now().UTC().Unix(), action, owner, string(details))
		return err
	})
}

// AuditEvent records a non-token operational event without attaching an owner identity.
func (m *Manager) AuditEvent(ctx context.Context, category, action string, details map[string]string) error {
	encoded, err := json.Marshal(details)
	if err != nil {
		return err
	}
	return m.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO audit_log(timestamp,level,category,action,target_type,target_id,details,success) VALUES(?, 'info',?,?,'server','',?,1)`, time.Now().UTC().Unix(), category, action, string(encoded))
		return err
	})
}

func (m *Manager) RevokeOwner(ctx context.Context, owner string) (int, error) {
	count := 0
	err := m.store.Write(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id=?`, owner).Scan(&count); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM owners WHERE id=?`, owner)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	return count, err
}

func (m *Manager) encrypt(value string) (string, error) {
	key := m.currentKeySnapshot()
	defer wipeKey(key)
	return encryptWithKey(key, value)
}

func encryptWithKey(key []byte, value string) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(value), nil)
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (m *Manager) decrypt(value string) (string, error) {
	plain, _, err := m.decryptWithSource(value)
	return plain, err
}

// SetPreviousKey enables the documented read grace period during key rotation.
func (m *Manager) SetPreviousKey(key []byte, until time.Time) {
	if m == nil {
		return
	}
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	wipeKey(m.previousKey)
	m.previousKey = append(m.previousKey[:0], key...)
	m.previousUntil = until.UTC()
}

// SetEncryptionKeys atomically replaces the active key and its read grace key.
func (m *Manager) SetEncryptionKeys(current, previous []byte, until time.Time) error {
	if m == nil || len(current) != 32 || (len(previous) != 0 && len(previous) != 32) {
		return errors.New("token encryption keys must be 32 bytes")
	}
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	wipeKey(m.key)
	wipeKey(m.previousKey)
	m.key = append(m.key[:0], current...)
	m.previousKey = append(m.previousKey[:0], previous...)
	m.previousUntil = until.UTC()
	return nil
}

func (m *Manager) currentKeySnapshot() []byte {
	if m == nil {
		return nil
	}
	m.keyMu.RLock()
	defer m.keyMu.RUnlock()
	return append([]byte(nil), m.key...)
}

func (m *Manager) keySnapshot() ([]byte, []byte, time.Time) {
	if m == nil {
		return nil, nil, time.Time{}
	}
	m.keyMu.RLock()
	defer m.keyMu.RUnlock()
	return append([]byte(nil), m.key...), append([]byte(nil), m.previousKey...), m.previousUntil
}

func wipeKey(key []byte) {
	for index := range key {
		key[index] = 0
	}
}

// ReencryptAll eagerly moves every saved token copy to the current key in bounded transactions.
func (m *Manager) ReencryptAll(ctx context.Context) error {
	if m == nil || m.store == nil {
		return errors.New("token manager is unavailable")
	}
	currentKey, previousKey, previousUntil := m.keySnapshot()
	defer wipeKey(currentKey)
	defer wipeKey(previousKey)
	if len(currentKey) != 32 {
		return errors.New("token manager is unavailable")
	}
	var lastID int64
	for {
		type row struct {
			id         int64
			ciphertext string
		}
		batch := make([]row, 0, 100)
		err := m.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
			rows, err := db.QueryContext(ctx, `SELECT id, token_enc FROM api_tokens WHERE id > ? ORDER BY id LIMIT 100`, lastID)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var item row
				if err := rows.Scan(&item.id, &item.ciphertext); err != nil {
					return err
				}
				batch = append(batch, item)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err := m.store.Write(ctx, func(tx *sql.Tx) error {
			for _, item := range batch {
				plain, usedPrevious, err := decryptWithKeySet(item.ciphertext, currentKey, previousKey, previousUntil, true)
				if err != nil {
					log.Printf("ERROR security.decrypt_failed table=api_tokens row_id=%d", item.id)
					return fmt.Errorf("security.decrypt_failed table=api_tokens row_id=%d", item.id)
				}
				if !usedPrevious {
					continue
				}
				ciphertext, err := encryptWithKey(currentKey, plain)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET token_enc=? WHERE id=? AND token_enc=?`, ciphertext, item.id, item.ciphertext); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		lastID = batch[len(batch)-1].id
	}
}

func (m *Manager) decryptWithSource(value string) (string, bool, error) {
	current, previous, until := m.keySnapshot()
	defer wipeKey(current)
	defer wipeKey(previous)
	return decryptWithKeySet(value, current, previous, until, false)
}

func decryptWithKeySet(value string, currentKey, previousKey []byte, previousUntil time.Time, allowExpiredPrevious bool) (string, bool, error) {
	sealed, err := base64.RawStdEncoding.DecodeString(value)
	if err != nil {
		return "", false, err
	}
	for index, key := range [][]byte{currentKey, previousKey} {
		if index == 1 && (len(key) != 32 || (!allowExpiredPrevious && time.Now().After(previousUntil))) {
			continue
		}
		block, cipherErr := aes.NewCipher(key)
		if cipherErr != nil {
			continue
		}
		gcm, cipherErr := cipher.NewGCM(block)
		if cipherErr != nil || len(sealed) < gcm.NonceSize()+gcm.Overhead() {
			continue
		}
		plain, openErr := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
		if openErr == nil {
			return string(plain), index == 1, nil
		}
	}
	return "", false, errors.New("could not decrypt token")
}
func randomToken() (string, error) { return randomFrom("own_", 32) }
func randomFrom(prefix string, length int) (string, error) {
	out := make([]byte, 0, length)
	buf := make([]byte, length*2)
	for len(out) < length {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= 256-(256%len(alphabet)) {
				continue
			}
			out = append(out, alphabet[int(b)%len(alphabet)])
			if len(out) == length {
				break
			}
		}
	}
	return prefix + string(out), nil
}
func randomString(length int) (string, error) { return randomFrom("", length) }
func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validFormat(value string) bool {
	if len(value) != 36 || !strings.HasPrefix(value, "own_") {
		return false
	}
	for _, r := range value[4:] {
		if !strings.ContainsRune(alphabet, r) {
			return false
		}
	}
	return true
}

func nullableTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(v.Int64, 0).UTC()
	return &t
}

func ConstantTimeEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (r Record) Masked() string { return fmt.Sprintf("own_%s%s", strings.Repeat("•", 28), r.Last4) }
