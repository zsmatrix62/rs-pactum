package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

var (
	ErrInvalidContractState = errors.New("invalid contract state")
	ErrResumeBlocked        = errors.New("resume blocked")
)

type NewContract struct {
	CallerID           contract.CallerID
	ContractID         contract.ContractID
	Spec               contract.Spec
	Fingerprint        [32]byte
	FingerprintVersion uint16
	Now                time.Time
	AuditPayload       json.RawMessage
}

type CreateResult struct {
	Created     bool
	Contract    contract.Contract
	Fingerprint [32]byte
}

type ContractFilter struct {
	Status           *contract.ContractStatus
	ClientContractID *string
	AccountKey       *contract.AccountKey
	Symbol           *contract.Symbol
}

type ControlDecision struct {
	Status       contract.ContractStatus
	PausedByUser bool
	Event        contract.EventType
	// Terminal queue clearing is handled by store.
}

func scanContract(row interface{ Scan(...any) error }) (contract.Contract, error) {
	var c contract.Contract
	var typ, status, caller string
	var params []byte
	var fp []byte
	var lockedByUser bool
	var ended sql.NullTime
	err := row.Scan(&c.ContractID, &caller, &c.Spec.ClientContractID, &typ, &c.Spec.TypeVersion,
		&c.Spec.AccountKey, &c.Spec.Symbol, &status, &lockedByUser, &params, &fp, &c.FingerprintVersion,
		&c.Spec.ValidUntil, &c.CreatedAt, &c.UpdatedAt, &ended)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return contract.Contract{}, ErrNotFound
		}
		return contract.Contract{}, err
	}
	c.CallerID = contract.CallerID(caller)
	c.Spec.Type = contract.ContractType(typ)
	c.Status = contract.ContractStatus(status)
	c.PausedByUser = lockedByUser
	if err := json.Unmarshal(params, &c.Spec); err != nil {
		return contract.Contract{}, fmt.Errorf("decode contract params_json: %w", err)
	}
	c.Spec.Type = contract.ContractType(typ)
	if len(fp) == 32 {
		copy(c.Fingerprint[:], fp)
	}
	c.Spec.ValidUntil = c.Spec.ValidUntil.UTC()
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	c.EndedAt = nt(ended)
	c.HasUnknownOrder = false
	return c, nil
}

const contractSelectColumns = `contract_id, caller_id, client_contract_id, type, type_version, account_key, symbol, status, paused_by_user, params_json, fingerprint, fingerprint_version, valid_until, created_at, updated_at, ended_at`

func nextEventSeqTx(ctx context.Context, tx *sql.Tx, callerID contract.CallerID, now time.Time) (uint64, error) {
	var seq uint64
	err := tx.QueryRowContext(ctx, `SELECT last_event_seq FROM pctm_callers WHERE caller_id=? FOR UPDATE`, callerID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	seq++
	if _, err := tx.ExecContext(ctx, `UPDATE pctm_callers SET last_event_seq=?, updated_at=? WHERE caller_id=?`, seq, now.UTC(), callerID); err != nil {
		return 0, err
	}
	return seq, nil
}

func appendEventTx[T any](ctx context.Context, tx *sql.Tx, callerID contract.CallerID, typ contract.EventType, accountKey contract.AccountKey, contractID contract.ContractID, data T, now time.Time) (uint64, error) {
	seq, err := nextEventSeqTx(ctx, tx, callerID, now)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pctm_events(caller_id, seq, type, account_key, contract_id, data_json, created_at) VALUES(?,?,?,?,?,?,?)`,
		callerID, seq, string(typ), accountKey, contractID, raw, now.UTC()); err != nil {
		return 0, err
	}
	return seq, nil
}

func contractEvent(c contract.Contract, typ contract.EventType, ended *time.Time) contract.ContractEventData {
	var pr *string
	if c.Status == contract.ContractPaused {
		v := c.PauseReason()
		pr = &v
	}
	return contract.ContractEventData{ContractID: c.ContractID, Status: c.Status, TypeVersion: c.Spec.TypeVersion, PauseReason: pr, EndedAt: ended}
}

func (s *Store) CreateContract(ctx context.Context, in NewContract) (CreateResult, error) {
	if in.FingerprintVersion == 0 {
		in.FingerprintVersion = contract.FingerprintVersion1
	}
	// Fast read path: replay/conflict check before writing.
	if existing, err := s.getContractByClientID(ctx, in.CallerID, in.Spec.ClientContractID); err == nil {
		if equalFingerprint(existing, in.Spec, in.Fingerprint) {
			return CreateResult{Created: false, Contract: existing}, nil
		}
		return CreateResult{}, ErrContractIDConflict
	} else if !errors.Is(err, ErrNotFound) {
		return CreateResult{}, err
	}
	var result CreateResult
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Lock callers first for event sequence and caller existence.
		if err := lockCallerRowTx(ctx, tx, in.CallerID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE caller_id=? AND client_contract_id=? FOR UPDATE`, in.CallerID, in.Spec.ClientContractID)
		existing, err := scanContract(row)
		if err == nil {
			if equalFingerprint(existing, in.Spec, in.Fingerprint) {
				result = CreateResult{Created: false, Contract: existing}
				return nil
			}
			return ErrContractIDConflict
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		// Check direction occupancy (rows exist only for active/paused pctm_contracts).
		dirs := in.Spec.Type.Directions()
		for _, d := range dirs {
			var holder string
			err := tx.QueryRowContext(ctx, `SELECT contract_id FROM pctm_contract_directions WHERE account_key=? AND symbol=? AND direction=? FOR UPDATE`, in.Spec.AccountKey, in.Spec.Symbol, string(d)).Scan(&holder)
			if err == nil {
				return &DirectionConflict{Direction: d, ContractID: contract.ContractID(holder)}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		paramsJSON, err := json.Marshal(in.Spec)
		if err != nil {
			return err
		}
		status := contract.ContractActive
		_, err = tx.ExecContext(ctx, `INSERT INTO pctm_contracts(contract_id, caller_id, client_contract_id, type, type_version, account_key, symbol, status, paused_by_user, params_json, fingerprint, fingerprint_version, valid_until, created_at, updated_at, ended_at) VALUES(?,?,?,?,?,?,?,?,FALSE,?,?,?,?,?,?,NULL)`,
			in.ContractID, in.CallerID, in.Spec.ClientContractID, string(in.Spec.Type), in.Spec.TypeVersion, in.Spec.AccountKey, in.Spec.Symbol, string(status), paramsJSON, in.Fingerprint[:], in.FingerprintVersion, in.Spec.ValidUntil.UTC(), in.Now.UTC(), in.Now.UTC())
		if err != nil {
			return err
		}
		for _, d := range dirs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO pctm_contract_directions(account_key, symbol, direction, contract_id, created_at) VALUES(?,?,?,?,?)`, in.Spec.AccountKey, in.Spec.Symbol, string(d), in.ContractID, in.Now.UTC()); err != nil {
				return err
			}
		}
		c := contract.Contract{ContractID: in.ContractID, CallerID: in.CallerID, Spec: in.Spec, Status: status, Fingerprint: in.Fingerprint, FingerprintVersion: in.FingerprintVersion, CreatedAt: in.Now.UTC(), UpdatedAt: in.Now.UTC()}
		ev := contractEvent(c, contract.EventContractCreated, nil)
		if _, err := appendEventTx(ctx, tx, in.CallerID, contract.EventContractCreated, in.Spec.AccountKey, in.ContractID, ev, in.Now); err != nil {
			return err
		}
		auditPayload := in.AuditPayload
		if len(auditPayload) == 0 {
			auditPayload = mustJSON(struct {
				ContractID contract.ContractID   `json:"contract_id"`
				Type       contract.ContractType `json:"type"`
				Symbol     contract.Symbol       `json:"symbol"`
			}{in.ContractID, in.Spec.Type, in.Spec.Symbol})
		}
		if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &in.CallerID, AccountKey: &in.Spec.AccountKey, ContractID: &in.ContractID, Kind: contract.AuditContractCreated, Payload: auditPayload, At: in.Now}); err != nil {
			return err
		}
		result = CreateResult{Created: true, Contract: c}
		runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeCreateContractCommit }))
		return nil
	})
	if err != nil {
		if _, dup := isDup(err); dup {
			if existing, rerr := s.getContractByClientID(ctx, in.CallerID, in.Spec.ClientContractID); rerr == nil {
				if equalFingerprint(existing, in.Spec, in.Fingerprint) {
					return CreateResult{Created: false, Contract: existing}, nil
				}
				return CreateResult{}, ErrContractIDConflict
			}
			// Possibly direction unique collision: re-read occupancy.
			for _, d := range in.Spec.Type.Directions() {
				var holder string
				if qerr := s.db.QueryRowContext(ctx, `SELECT contract_id FROM pctm_contract_directions WHERE account_key=? AND symbol=? AND direction=?`, in.Spec.AccountKey, in.Spec.Symbol, string(d)).Scan(&holder); qerr == nil {
					return CreateResult{}, &DirectionConflict{Direction: d, ContractID: contract.ContractID(holder)}
				}
			}
		}
		if _, ok := err.(*DirectionConflict); ok {
			return CreateResult{}, err
		}
		return CreateResult{}, err
	}
	if result.Created {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterCreateContractCommitBeforeResponse }))
	}
	return result, nil
}

func appendEventWithSeqTx[T any](ctx context.Context, tx *sql.Tx, callerID contract.CallerID, seq uint64, typ contract.EventType, accountKey contract.AccountKey, contractID contract.ContractID, data T, now time.Time) (uint64, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pctm_events(caller_id, seq, type, account_key, contract_id, data_json, created_at) VALUES(?,?,?,?,?,?,?)`, callerID, seq, string(typ), accountKey, contractID, raw, now.UTC())
	return seq, err
}

func mustJSON[T any](v T) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func equalFingerprint(existing contract.Contract, spec contract.Spec, requested [32]byte) bool {
	ver := existing.FingerprintVersion
	if ver == 0 {
		ver = contract.FingerprintVersion1
	}
	computed, err := contract.ComputeFingerprint(spec, ver)
	if err == nil && computed == existing.Fingerprint {
		return true
	}
	return existing.Fingerprint == requested
}

func (s *Store) getContractByClientID(ctx context.Context, callerID contract.CallerID, clientID contract.ClientContractID) (contract.Contract, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE caller_id=? AND client_contract_id=?`, callerID, clientID)
	return scanContract(row)
}

// LookupContractReplay checks whether (caller_id, client_contract_id) already exists
// before create-time/calendar checks. found=false means no existing row.
func (s *Store) LookupContractReplay(ctx context.Context, callerID contract.CallerID, spec contract.Spec, fingerprint [32]byte) (CreateResult, bool, error) {
	existing, err := s.getContractByClientID(ctx, callerID, spec.ClientContractID)
	if errors.Is(err, ErrNotFound) {
		return CreateResult{}, false, nil
	}
	if err != nil {
		return CreateResult{}, false, err
	}
	if equalFingerprint(existing, spec, fingerprint) {
		return CreateResult{Created: false, Contract: existing}, true, nil
	}
	return CreateResult{}, true, ErrContractIDConflict
}

func (s *Store) GetContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) (contract.Contract, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? AND caller_id=?`, contractID, callerID)
	c, err := scanContract(row)
	if err != nil {
		return contract.Contract{}, err
	}
	if err := s.fillContractDerived(ctx, &c); err != nil {
		return contract.Contract{}, err
	}
	return c, nil
}

func (s *Store) GetContractByID(ctx context.Context, contractID contract.ContractID) (contract.Contract, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=?`, contractID)
	c, err := scanContract(row)
	if err != nil {
		return contract.Contract{}, err
	}
	if err := s.fillContractDerived(ctx, &c); err != nil {
		return contract.Contract{}, err
	}
	return c, nil
}

func (s *Store) fillContractDerived(ctx context.Context, c *contract.Contract) error {
	var unknown, accepted, inflight int64
	if err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status='unknown'),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=?),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status IN ('pending_submit','submitted','partially_filled'))`,
		c.ContractID, c.ContractID, c.ContractID).Scan(&unknown, &accepted, &inflight); err != nil {
		return err
	}
	c.HasUnknownOrder = unknown > 0
	c.AcceptedCount = accepted
	c.InflightCount = inflight
	return nil
}

// fillContractDerivedBatch loads derived order counts for all contracts in one query.
func (s *Store) fillContractDerivedBatch(ctx context.Context, items []contract.Contract) error {
	if len(items) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(items)), ",")
	args := make([]any, len(items))
	for i := range items {
		args[i] = items[i].ContractID
	}
	rows, err := s.db.QueryContext(ctx, `SELECT contract_id,
		COUNT(CASE WHEN status='unknown' THEN 1 END),
		COUNT(*),
		COUNT(CASE WHEN status IN ('pending_submit','submitted','partially_filled') THEN 1 END)
		FROM pctm_orders WHERE contract_id IN (`+placeholders+`) GROUP BY contract_id`, args...)
	if err != nil {
		return err
	}
	type counts struct{ unknown, accepted, inflight int64 }
	found := make(map[contract.ContractID]counts, len(items))
	for rows.Next() {
		var id string
		var c counts
		if err := rows.Scan(&id, &c.unknown, &c.accepted, &c.inflight); err != nil {
			rows.Close()
			return err
		}
		found[contract.ContractID(id)] = c
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for i := range items {
		c := found[items[i].ContractID]
		items[i].HasUnknownOrder = c.unknown > 0
		items[i].AcceptedCount = c.accepted
		items[i].InflightCount = c.inflight
	}
	return nil
}

func encodeContractCursor(createdAt time.Time, id contract.ContractID) string {
	return base64.RawURLEncoding.EncodeToString([]byte("v1|" + createdAt.UTC().Format(time.RFC3339Nano) + "|" + string(id)))
}

func decodeContractCursor(cursor string) (time.Time, contract.ContractID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	parts := strings.SplitN(string(raw), "|", 3)
	if len(parts) != 3 || parts[0] != "v1" || parts[2] == "" {
		return time.Time{}, "", ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, parts[1])
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	return t.UTC(), contract.ContractID(parts[2]), nil
}

func (s *Store) ListContracts(ctx context.Context, callerID contract.CallerID, f ContractFilter, cursor string, limit int) ([]contract.Contract, string, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	q := `SELECT ` + contractSelectColumns + ` FROM pctm_contracts WHERE caller_id=?`
	args := []any{callerID}
	if f.Status != nil {
		q += " AND status=?"
		args = append(args, string(*f.Status))
	}
	if f.ClientContractID != nil {
		q += " AND client_contract_id=?"
		args = append(args, *f.ClientContractID)
	}
	if f.AccountKey != nil {
		q += " AND account_key=?"
		args = append(args, string(*f.AccountKey))
	}
	if f.Symbol != nil {
		q += " AND symbol=?"
		args = append(args, string(*f.Symbol))
	}
	if cursor != "" {
		t, id, err := decodeContractCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		q += " AND (created_at < ? OR (created_at = ? AND contract_id < ?))"
		args = append(args, t, t, id)
	}
	q += " ORDER BY created_at DESC, contract_id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	var items []contract.Contract
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			rows.Close()
			return nil, "", err
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, "", err
	}
	rows.Close()
	var next string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = encodeContractCursor(last.CreatedAt, last.ContractID)
	}
	if err := s.fillContractDerivedBatch(ctx, items); err != nil {
		return nil, "", err
	}
	return items, next, nil
}

func countsTx(ctx context.Context, tx *sql.Tx, contractID contract.ContractID, tradeDate string) (accepted, daily, inflight, unknown, executedDays int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=?),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND trade_date=?),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status IN ('pending_submit','submitted','partially_filled')),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status='unknown'),
		(SELECT COUNT(DISTINCT trade_date) FROM pctm_orders WHERE contract_id=?)`,
		contractID, contractID, tradeDate, contractID, contractID, contractID).Scan(&accepted, &daily, &inflight, &unknown, &executedDays)
	return
}

func (s *Store) ContractCounts(ctx context.Context, contractID contract.ContractID, tradeDate string) (accepted, daily, inflight, unknown, executedDays int64, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=?),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND trade_date=?),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status IN ('pending_submit','submitted','partially_filled')),
		(SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status='unknown'),
		(SELECT COUNT(DISTINCT trade_date) FROM pctm_orders WHERE contract_id=?)`,
		contractID, contractID, tradeDate, contractID, contractID, contractID)
	err = row.Scan(&accepted, &daily, &inflight, &unknown, &executedDays)
	return
}

// ControlContract atomically executes pause/resume/terminate using a pure decider.
func (s *Store) ControlContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, now time.Time, decide func(contract.Contract, int64) (ControlDecision, error)) (contract.Contract, error) {
	var out contract.Contract
	terminalTransition := false
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? AND caller_id=? FOR UPDATE`, contractID, callerID)
		c, err := scanContract(row)
		if err != nil {
			return err
		}
		var unknown int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status='unknown'`, contractID).Scan(&unknown); err != nil {
			return err
		}
		dec, err := decide(c, unknown)
		if err != nil {
			return err
		}
		if dec.Event == "" && dec.Status == c.Status && dec.PausedByUser == c.PausedByUser {
			out = c
			return nil
		}
		c.Status = dec.Status
		c.PausedByUser = dec.PausedByUser
		c.UpdatedAt = now.UTC()
		var ended *time.Time
		if dec.Status.Terminal() {
			if c.Status.Terminal() && c.EndedAt != nil {
				ended = c.EndedAt
			} else {
				t := now.UTC()
				ended = &t
				c.EndedAt = &t
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pctm_contracts SET status=?, paused_by_user=?, updated_at=?, ended_at=? WHERE contract_id=?`, string(c.Status), c.PausedByUser, c.UpdatedAt, ended, contractID); err != nil {
			return err
		}
		if dec.Status.Terminal() {
			terminalTransition = true
			if _, err := tx.ExecContext(ctx, `DELETE FROM pctm_contract_directions WHERE contract_id=?`, contractID); err != nil {
				return err
			}
			// Drop queued pctm_signals on termination/expiry.
			if err := dropQueuedSignalsTx(ctx, tx, c, now, contract.EventSignalDropped); err != nil {
				return err
			}
		}
		if dec.Event != "" {
			ev := contractEvent(c, dec.Event, ended)
			if _, err := appendEventTx(ctx, tx, callerID, dec.Event, c.Spec.AccountKey, contractID, ev, now); err != nil {
				return err
			}
		}
		payload := mustJSON(struct {
			ContractID contract.ContractID     `json:"contract_id"`
			Status     contract.ContractStatus `json:"status"`
		}{contractID, c.Status})
		if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &callerID, AccountKey: &c.Spec.AccountKey, ContractID: &contractID, Kind: contract.AuditContractControl, Payload: payload, At: now}); err != nil {
			return err
		}
		out = c
		if terminalTransition {
			runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeTerminalReleaseCommit }))
		}
		return nil
	})
	if err != nil {
		return contract.Contract{}, err
	}
	if terminalTransition {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterTerminalReleaseCommit }))
	}
	if err := s.fillContractDerived(ctx, &out); err != nil {
		return contract.Contract{}, err
	}
	return out, nil
}

func dropQueuedSignalsTx(ctx context.Context, tx *sql.Tx, c contract.Contract, now time.Time, evType contract.EventType) error {
	rows, err := tx.QueryContext(ctx, `SELECT signal_id, kind, expires_at, queue_seq FROM pctm_signals WHERE contract_id=? AND queue_status='queued' ORDER BY queue_seq FOR UPDATE`, c.ContractID)
	if err != nil {
		return err
	}
	type qrow struct {
		signalID string
		kind     string
		expires  sql.NullTime
		qseq     uint64
	}
	var qs []qrow
	for rows.Next() {
		var q qrow
		if err := rows.Scan(&q.signalID, &q.kind, &q.expires, &q.qseq); err != nil {
			rows.Close()
			return err
		}
		qs = append(qs, q)
	}
	rows.Close()
	for _, q := range qs {
		if _, err := tx.ExecContext(ctx, `UPDATE pctm_signals SET queue_status='dropped', updated_at=? WHERE contract_id=? AND queue_seq=?`, now.UTC(), c.ContractID, q.qseq); err != nil {
			return err
		}
		res := "dropped"
		ed := contract.SignalEventData{SignalID: contract.SignalID(q.signalID), ContractID: c.ContractID, Kind: contract.SignalKind(q.kind), Result: contract.SignalRejected, Reason: &res, ExpiresAt: nt(q.expires)}
		// result must be rejected for CHECK; queue status carries dropped; event type is signal.dropped.
		if _, err := appendEventTx(ctx, tx, c.CallerID, evType, c.Spec.AccountKey, c.ContractID, ed, now); err != nil {
			return err
		}
	}
	return nil
}
