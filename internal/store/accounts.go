package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

type AccountUpsert struct {
	AccountKey               contract.AccountKey
	CallerID                 contract.CallerID
	BrokerType               contract.BrokerType
	IdentityFingerprint      [32]byte
	IdentityFingerprintKeyID string
	ClientAccountID          string
	Ciphertext               []byte
	KeyID                    string
	AuditPayload             json.RawMessage
	Now                      time.Time
}

func scanAccount(row interface{ Scan(...any) error }) (AccountRow, error) {
	var a AccountRow
	var fp []byte
	var locked sql.NullTime
	var broker string
	err := row.Scan(&a.AccountKey, &a.CallerID, &broker, &fp, &a.IdentityFingerprintKeyID, &a.ClientAccountID,
		&a.LoginFailedAttempts, &locked, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountRow{}, ErrNotFound
		}
		return AccountRow{}, err
	}
	a.BrokerType = contract.BrokerType(broker)
	if len(fp) == 32 {
		copy(a.IdentityFingerprint[:], fp)
	}
	a.LoginLockedAt = nt(locked)
	a.CreatedAt = a.CreatedAt.UTC()
	a.UpdatedAt = a.UpdatedAt.UTC()
	return a, nil
}

const accountColumns = `account_key, caller_id, broker_type, identity_fingerprint, identity_fingerprint_key_id, client_account_id, login_failed_attempts, login_locked_at, created_at, updated_at`

// UpsertAccountSecret atomically creates or reopens an account and stores its secret.
// On reopen, the same caller+broker+fingerprint returns the existing account_key and resets login lock counters.
func (s *Store) UpsertAccountSecret(ctx context.Context, up AccountUpsert) (AccountRow, bool, error) {
	var (
		result  AccountRow
		created bool
	)
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Lock alias owner first (consistent order: pctm_accounts rows).
		var aliasKey string
		err := tx.QueryRowContext(ctx, `SELECT account_key FROM pctm_accounts WHERE caller_id=? AND client_account_id=? FOR UPDATE`, up.CallerID, up.ClientAccountID).Scan(&aliasKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Lock identity owner.
		row := tx.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE broker_type=? AND identity_fingerprint=? FOR UPDATE`, up.BrokerType, up.IdentityFingerprint[:])
		existing, err := scanAccount(row)
		if err == nil {
			if existing.CallerID != up.CallerID {
				return ErrAccountConflict
			}
			if aliasKey != "" && aliasKey != string(existing.AccountKey) {
				return ErrAccountConflict
			}
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_accounts SET client_account_id=?, login_failed_attempts=0, login_locked_at=NULL, updated_at=? WHERE account_key=?`, up.ClientAccountID, up.Now.UTC(), existing.AccountKey); err != nil {
				return err
			}
			if err := upsertSecretTx(ctx, tx, existing.AccountKey, up.Ciphertext, up.KeyID, up.Now); err != nil {
				return err
			}
			payload := up.AuditPayload
			if len(payload) == 0 {
				payload = []byte(`{}`)
			}
			if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &up.CallerID, AccountKey: &existing.AccountKey, Kind: contract.AuditAccountCreated, Payload: payload, At: up.Now}); err != nil {
				return err
			}
			result = existing
			result.ClientAccountID = up.ClientAccountID
			result.LoginFailedAttempts = 0
			result.LoginLockedAt = nil
			result.UpdatedAt = up.Now.UTC()
			created = false
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if aliasKey != "" {
			return ErrAccountConflict
		}
		if up.AccountKey == "" || len(up.Ciphertext) == 0 || up.KeyID == "" || up.IdentityFingerprintKeyID == "" {
			return errors.New("incomplete account upsert")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pctm_accounts(account_key, caller_id, broker_type, identity_fingerprint, identity_fingerprint_key_id, client_account_id, login_failed_attempts, login_locked_at, created_at, updated_at) VALUES(?,?,?,?,?,?,0,NULL,?,?)`,
			up.AccountKey, up.CallerID, up.BrokerType, up.IdentityFingerprint[:], up.IdentityFingerprintKeyID, up.ClientAccountID, up.Now.UTC(), up.Now.UTC()); err != nil {
			return err
		}
		if err := upsertSecretTx(ctx, tx, up.AccountKey, up.Ciphertext, up.KeyID, up.Now); err != nil {
			return err
		}
		payload := up.AuditPayload
		if len(payload) == 0 {
			payload = []byte(`{}`)
		}
		if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &up.CallerID, AccountKey: &up.AccountKey, Kind: contract.AuditAccountCreated, Payload: payload, At: up.Now}); err != nil {
			return err
		}
		result = AccountRow{
			AccountKey: up.AccountKey, CallerID: up.CallerID, BrokerType: up.BrokerType,
			IdentityFingerprint: up.IdentityFingerprint, IdentityFingerprintKeyID: up.IdentityFingerprintKeyID,
			ClientAccountID: up.ClientAccountID, CreatedAt: up.Now.UTC(), UpdatedAt: up.Now.UTC(),
		}
		created = true
		return nil
	})
	if err != nil {
		if _, dup := isDup(err); dup {
			// Re-read after concurrent insert. The winning transaction committed account + secret.
			if existing, rerr := s.GetAccountByFingerprint(ctx, up.BrokerType, up.IdentityFingerprint); rerr == nil {
				if existing.CallerID != up.CallerID || (existing.ClientAccountID != up.ClientAccountID) {
					return AccountRow{}, false, ErrAccountConflict
				}
				return existing, false, nil
			}
			return AccountRow{}, false, ErrAccountConflict
		}
		return AccountRow{}, false, err
	}
	return result, created, nil
}

func upsertSecretTx(ctx context.Context, tx *sql.Tx, key contract.AccountKey, cipher []byte, keyID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO pctm_account_secrets(account_key, ciphertext, key_id, created_at, updated_at) VALUES(?,?,?,?,?)
 ON DUPLICATE KEY UPDATE ciphertext=VALUES(ciphertext), key_id=VALUES(key_id), updated_at=VALUES(updated_at)`, key, cipher, keyID, now.UTC(), now.UTC())
	return err
}

func (s *Store) GetAccount(ctx context.Context, callerID contract.CallerID, key contract.AccountKey) (AccountRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE account_key=? AND caller_id=?`, key, callerID)
	return scanAccount(row)
}

func (s *Store) GetAccountByKey(ctx context.Context, key contract.AccountKey) (AccountRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE account_key=?`, key)
	return scanAccount(row)
}

func (s *Store) GetAccountByFingerprint(ctx context.Context, brokerType contract.BrokerType, fp [32]byte) (AccountRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE broker_type=? AND identity_fingerprint=?`, brokerType, fp[:])
	return scanAccount(row)
}

func (s *Store) GetAccountByAlias(ctx context.Context, callerID contract.CallerID, alias string) (AccountRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE caller_id=? AND client_account_id=?`, callerID, alias)
	return scanAccount(row)
}

func (s *Store) GetAccountSecret(ctx context.Context, key contract.AccountKey) (AccountSecretRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT account_key, ciphertext, key_id, created_at, updated_at FROM pctm_account_secrets WHERE account_key=?`, key)
	var r AccountSecretRow
	var cipher []byte
	err := row.Scan(&r.AccountKey, &cipher, &r.KeyID, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountSecretRow{}, ErrNotFound
	}
	if err != nil {
		return AccountSecretRow{}, err
	}
	r.Ciphertext = append([]byte(nil), cipher...)
	r.CreatedAt = r.CreatedAt.UTC()
	r.UpdatedAt = r.UpdatedAt.UTC()
	return r, nil
}

func (s *Store) ListAccountKeys(ctx context.Context, callerID contract.CallerID) ([]AccountRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts WHERE caller_id=? ORDER BY created_at, account_key`, callerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountRow
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) RecordLoginFailure(ctx context.Context, key contract.AccountKey, attempts int, hardLimit uint64, now time.Time) (bool, uint64, error) {
	if attempts <= 0 {
		return false, 0, nil
	}
	var locked bool
	var total uint64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var current uint64
		var lockedAt sql.NullTime
		err := tx.QueryRowContext(ctx, `SELECT login_failed_attempts, login_locked_at FROM pctm_accounts WHERE account_key=? FOR UPDATE`, key).Scan(&current, &lockedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if current > ^uint64(0)-uint64(attempts) {
			current = ^uint64(0)
		} else {
			current += uint64(attempts)
		}
		if current >= hardLimit && !lockedAt.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_accounts SET login_failed_attempts=?, login_locked_at=?, updated_at=? WHERE account_key=?`, current, now.UTC(), now.UTC(), key); err != nil {
				return err
			}
			lockedAt = sql.NullTime{Time: now.UTC(), Valid: true}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_accounts SET login_failed_attempts=?, updated_at=? WHERE account_key=?`, current, now.UTC(), key); err != nil {
				return err
			}
		}
		total = current
		locked = lockedAt.Valid
		payload, _ := json.Marshal(struct {
			Attempts int    `json:"attempts"`
			Total    uint64 `json:"total_attempts"`
			Locked   bool   `json:"locked"`
		}{Attempts: attempts, Total: total, Locked: locked})
		return s.appendAuditTx(ctx, tx, AuditInput{AccountKey: &key, Kind: contract.AuditLoginFailed, Payload: payload, At: now})
	})
	return locked, total, err
}

func (s *Store) ResetLoginFailure(ctx context.Context, key contract.AccountKey, now time.Time) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE pctm_accounts SET login_failed_attempts=0, login_locked_at=NULL, updated_at=? WHERE account_key=?`, now.UTC(), key)
		return err
	})
}

func (s *Store) ReencryptSecret(ctx context.Context, key contract.AccountKey, oldCipher, newCipher []byte, oldKeyID, newKeyID string, now time.Time) (bool, error) {
	var changed bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE pctm_account_secrets SET ciphertext=?, key_id=?, updated_at=? WHERE account_key=? AND ciphertext=? AND key_id=?`,
			newCipher, newKeyID, now.UTC(), key, oldCipher, oldKeyID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n == 1
		if changed {
			payload, _ := json.Marshal(struct {
				FromKeyID string `json:"from_key_id"`
				ToKeyID   string `json:"to_key_id"`
			}{FromKeyID: oldKeyID, ToKeyID: newKeyID})
			if err := s.appendAuditTx(ctx, tx, AuditInput{AccountKey: &key, Kind: contract.AuditSecretReencrypted, Payload: payload, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

type AccountSecretBatchItem struct {
	AccountKey contract.AccountKey
	Ciphertext []byte
	KeyID      string
}

func (s *Store) ListAccountSecretsAfter(ctx context.Context, after contract.AccountKey, limit int) ([]AccountSecretBatchItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT account_key, ciphertext, key_id FROM pctm_account_secrets WHERE account_key>? ORDER BY account_key LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountSecretBatchItem
	for rows.Next() {
		var it AccountSecretBatchItem
		var cipher []byte
		if err := rows.Scan(&it.AccountKey, &cipher, &it.KeyID); err != nil {
			return nil, err
		}
		it.Ciphertext = append([]byte(nil), cipher...)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) CountSecretsByKeyID(ctx context.Context, keyID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_account_secrets WHERE key_id=?`, keyID).Scan(&n)
	return n, err
}

// ListAccountKeysForStartup lists all pctm_accounts for recovery.
func (s *Store) ListStartupAccounts(ctx context.Context) ([]AccountRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+accountColumns+` FROM pctm_accounts ORDER BY account_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountRow
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
