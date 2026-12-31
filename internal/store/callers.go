package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func scanCaller(row interface{ Scan(...any) error }) (CallerRow, error) {
	var c CallerRow
	var hash []byte
	err := row.Scan(&c.CallerID, &hash, &c.APIKeyHashAlgo, &c.LastEventSeq, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CallerRow{}, ErrNotFound
		}
		return CallerRow{}, err
	}
	if len(hash) == 32 {
		copy(c.APIKeyHash[:], hash)
	}
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, nil
}

// CallerByAPIKeyHash finds a caller and performs a constant-time hash check.
func (s *Store) CallerByAPIKeyHash(ctx context.Context, hash [32]byte) (CallerRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT caller_id, api_key_hash, api_key_hash_algo, last_event_seq, created_at, updated_at FROM pctm_callers WHERE api_key_hash=?`, hash[:])
	c, err := scanCaller(row)
	if err != nil {
		return CallerRow{}, err
	}
	if subtle.ConstantTimeCompare(c.APIKeyHash[:], hash[:]) != 1 {
		return CallerRow{}, ErrNotFound
	}
	return c, nil
}

func (s *Store) CreateCaller(ctx context.Context, callerID contract.CallerID, hash [32]byte, now time.Time) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO pctm_callers(caller_id, api_key_hash, api_key_hash_algo, last_event_seq, created_at, updated_at) VALUES(?,?, 'sha256', 0, ?, ?)`, callerID, hash[:], now.UTC(), now.UTC())
		if msg, ok := isDup(err); ok {
			if contains(msg, "uk_callers_api_key") {
				return &UniqueConflict{Constraint: "uk_callers_api_key"}
			}
			return &UniqueConflict{Constraint: "callers_pk"}
		}
		return err
	})
}

func (s *Store) RotateCallerKey(ctx context.Context, callerID contract.CallerID, hash [32]byte, now time.Time) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE pctm_callers SET api_key_hash=?, api_key_hash_algo='sha256', updated_at=? WHERE caller_id=?`, hash[:], now.UTC(), callerID)
		if err != nil {
			if msg, ok := isDup(err); ok {
				if contains(msg, "uk_callers_api_key") {
					return &UniqueConflict{Constraint: "uk_callers_api_key"}
				}
			}
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) GetCaller(ctx context.Context, callerID contract.CallerID) (CallerRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT caller_id, api_key_hash, api_key_hash_algo, last_event_seq, created_at, updated_at FROM pctm_callers WHERE caller_id=?`, callerID)
	return scanCaller(row)
}

func (s *Store) ListCallers(ctx context.Context) ([]CallerRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT caller_id, api_key_hash, api_key_hash_algo, last_event_seq, created_at, updated_at FROM pctm_callers ORDER BY caller_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallerRow
	for rows.Next() {
		c, err := scanCaller(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
