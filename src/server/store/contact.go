package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrContactCaptchaNotFound = errors.New("contact CAPTCHA challenge not found")

func (s *Store) CreateContactCaptchaChallenge(ctx context.Context, id, answerHash string, expiresAt time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM captcha_challenges WHERE expires_at <= ?`, time.Now().Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO captcha_challenges(id, answer_hash, expires_at) VALUES(?, ?, ?)`, id, answerHash, expiresAt.Unix())
		return err
	})
}

func (s *Store) ConsumeContactCaptchaChallenge(ctx context.Context, id string, now time.Time) (string, error) {
	var answerHash string
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var expiresAt int64
		if err := tx.QueryRowContext(ctx, `SELECT answer_hash, expires_at FROM captcha_challenges WHERE id = ?`, id).Scan(&answerHash, &expiresAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrContactCaptchaNotFound
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM captcha_challenges WHERE id = ?`, id); err != nil {
			return err
		}
		if expiresAt <= now.Unix() {
			return ErrContactCaptchaNotFound
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return answerHash, nil
}

func (s *Store) DeleteExpiredContactCaptchaChallenges(ctx context.Context, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM captcha_challenges WHERE expires_at <= ?`, now.Unix())
		return err
	})
}
