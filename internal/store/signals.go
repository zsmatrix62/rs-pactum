package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

type SignalDecider func(facts contract.SignalFacts) (contract.SignalPlan, error)

type DequeueDecider func(facts contract.SignalFacts, head SignalRow) (contract.SignalPlan, error)

type DequeueResult struct {
	Head   SignalRow
	Plan   contract.SignalPlan
	Action contract.SignalAction
}

func scanSignal(row interface{ Scan(...any) error }) (SignalRow, error) {
	var s SignalRow
	var caller string
	var kind, result string
	var expires sql.NullTime
	var queueStatus, reasonCode sql.NullString
	var reason, orderID sql.NullString
	var queueSeq sql.NullInt64
	var occurred, createdAt, updatedAt time.Time
	err := row.Scan(&s.ID, &caller, &s.SignalID, &s.ContractID, &kind, &occurred, &expires, &result, &reasonCode, &reason, &orderID, &queueSeq, &queueStatus, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SignalRow{}, ErrNotFound
		}
		return SignalRow{}, err
	}
	s.CallerID = contract.CallerID(caller)
	s.Kind = contract.SignalKind(kind)
	s.OccurredAt = occurred.UTC()
	s.ExpiresAt = nt(expires)
	s.Result = contract.SignalResult(result)
	if reasonCode.Valid {
		v := contract.ReasonCode(reasonCode.String)
		s.ReasonCode = &v
	}
	s.Reason = ns(reason)
	if orderID.Valid {
		v := contract.OrderID(orderID.String)
		s.OrderID = &v
	}
	if queueSeq.Valid {
		v := uint64(queueSeq.Int64)
		s.QueueSeq = &v
	}
	if queueStatus.Valid {
		v := contract.QueueStatus(queueStatus.String)
		s.QueueStatus = &v
	}
	s.CreatedAt = createdAt.UTC()
	s.UpdatedAt = updatedAt.UTC()
	return s, nil
}

const signalColumns = `id, caller_id, signal_id, contract_id, kind, occurred_at, expires_at, result, reason_code, reason, order_id, queue_seq, queue_status, created_at, updated_at`

func (s *Store) GetSignalByCallerID(ctx context.Context, callerID contract.CallerID, signalID contract.SignalID) (SignalRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+signalColumns+` FROM pctm_signals WHERE caller_id=? AND signal_id=?`, callerID, signalID)
	return scanSignal(row)
}

func (s *Store) AcceptSignal(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, input contract.SignalInput, now time.Time, tradeDate string, decide SignalDecider) (SignalRow, contract.SignalPlan, error) {
	// Fast duplicate path.
	if existing, err := s.GetSignalByCallerID(ctx, callerID, input.SignalID); err == nil {
		return existing, contract.SignalPlan{}, nil
	} else if !errors.Is(err, ErrNotFound) {
		return SignalRow{}, contract.SignalPlan{}, err
	}
	var (
		receipt SignalRow
		plan    contract.SignalPlan
		mutated bool
	)
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Lock pctm_callers row first to establish event sequence order.
		if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
			return err
		}
		// We consumed one sequence slot; pctm_events will allocate subsequent slots. Keep a valid row lock.
		row := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? AND caller_id=? FOR UPDATE`, contractID, callerID)
		c, err := scanContract(row)
		if err != nil {
			return err
		}
		if existing, err := getSignalTx(ctx, tx, callerID, input.SignalID); err == nil {
			receipt = existing
			plan = contract.SignalPlan{}
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		accepted, daily, inflight, unknown, days, err := countsTx(ctx, tx, contractID, tradeDate)
		if err != nil {
			return err
		}
		var qlen int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_signals WHERE contract_id=? AND queue_status='queued'`, contractID).Scan(&qlen); err != nil {
			return err
		}
		c.AcceptedCount, c.DailyCount, c.InflightCount, c.ExecutedDays = accepted, daily, inflight, days
		c.HasUnknownOrder = unknown > 0
		if lastTrade, lerr := lastTradeDateTx(ctx, tx, contractID); lerr == nil {
			c.LastExecTradeDate = lastTrade
		}
		facts := contract.SignalFacts{Contract: c, Accepted: accepted, Daily: daily, Inflight: inflight, Unknown: unknown, ExecutedDays: days, QueueLen: qlen, Now: now.UTC(), TradeDate: tradeDate}
		plan, err = decide(facts)
		if err != nil {
			return err
		}
		if plan.Action == contract.SignalActionAccept && plan.Order == nil {
			return errors.New("accept plan missing order")
		}
		if plan.Action == contract.SignalActionKeep {
			return nil
		}
		receipt, err = s.applySignalPlanTx(ctx, tx, callerID, c, input, now, &plan, nil)
		if err != nil {
			return err
		}
		mutated = true
		runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeSignalAcceptCommit }))
		return nil
	})
	if err != nil {
		if _, dup := isDup(err); dup {
			if existing, rerr := s.GetSignalByCallerID(ctx, callerID, input.SignalID); rerr == nil {
				return existing, contract.SignalPlan{}, nil
			}
		}
		return SignalRow{}, contract.SignalPlan{}, err
	}
	if mutated {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterSignalAcceptCommit }))
	}
	return receipt, plan, nil
}

func lastTradeDateTx(ctx context.Context, tx *sql.Tx, contractID contract.ContractID) (string, error) {
	var d sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT DATE_FORMAT(MAX(trade_date), '%Y-%m-%d') FROM pctm_orders WHERE contract_id=?`, contractID).Scan(&d); err != nil {
		return "", err
	}
	return d.String, nil
}

func getSignalTx(ctx context.Context, tx *sql.Tx, callerID contract.CallerID, signalID contract.SignalID) (SignalRow, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+signalColumns+` FROM pctm_signals WHERE caller_id=? AND signal_id=?`, callerID, signalID)
	return scanSignal(row)
}

func (s *Store) applySignalPlanTx(ctx context.Context, tx *sql.Tx, callerID contract.CallerID, c contract.Contract, input contract.SignalInput, now time.Time, plan *contract.SignalPlan, queued *SignalRow) (SignalRow, error) {
	var receipt SignalRow
	var evType contract.EventType
	var evData contract.SignalEventData
	switch plan.Action {
	case contract.SignalActionReject, contract.SignalActionDrop:
		reason := plan.Reason
		if reason == "" {
			reason = plan.ReasonCode.Message()
		}
		rc := plan.ReasonCode
		if queued != nil {
			if plan.Action == contract.SignalActionDrop {
				if _, err := tx.ExecContext(ctx, `UPDATE pctm_signals SET queue_status='dropped', updated_at=? WHERE id=?`, now.UTC(), queued.ID); err != nil {
					return SignalRow{}, err
				}
				evType = contract.EventSignalDropped
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE pctm_signals SET queue_status='rejected', updated_at=? WHERE id=?`, now.UTC(), queued.ID); err != nil {
					return SignalRow{}, err
				}
				evType = contract.EventSignalRejected
			}
			receipt = *queued
			evData = contract.SignalEventData{SignalID: queued.SignalID, ContractID: c.ContractID, Kind: queued.Kind, Result: contract.SignalRejected, ReasonCode: &rc, Reason: &reason, ExpiresAt: queued.ExpiresAt}
		} else {
			res := contract.SignalRejected
			result, err := tx.ExecContext(ctx, `INSERT INTO pctm_signals(caller_id, signal_id, contract_id, kind, occurred_at, expires_at, result, reason_code, reason, order_id, queue_seq, queue_status, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,NULL,NULL,NULL,?,?)`,
				callerID, input.SignalID, c.ContractID, string(input.Kind), input.OccurredAt.UTC(), ptrTime(input.ExpiresAt), string(res), string(rc), reason, now.UTC(), now.UTC())
			if err != nil {
				return SignalRow{}, err
			}
			id, _ := result.LastInsertId()
			receipt = SignalRow{ID: uint64(id), CallerID: callerID, SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, OccurredAt: input.OccurredAt.UTC(), ExpiresAt: input.ExpiresAt, Result: res, ReasonCode: &rc, Reason: &reason, CreatedAt: now.UTC(), UpdatedAt: now.UTC()}
			evType = contract.EventSignalRejected
			evData = contract.SignalEventData{SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, Result: res, ReasonCode: &rc, Reason: &reason, ExpiresAt: input.ExpiresAt}
		}
	case contract.SignalActionQueue:
		if !c.Spec.Type.IsRepeat() {
			return SignalRow{}, errors.New("queue only for repeat contracts")
		}
		expires := plan.QueueExpiresAt
		if expires == nil {
			expires = input.ExpiresAt
		}
		if expires == nil {
			v := c.Spec.ValidUntil
			expires = &v
		}
		var nextSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(queue_seq),0)+1 FROM pctm_signals WHERE contract_id=? FOR UPDATE`, c.ContractID).Scan(&nextSeq); err != nil {
			return SignalRow{}, err
		}
		if queued != nil {
			// Already queued; this path is only used for new pctm_signals.
			return SignalRow{}, errors.New("already queued signal")
		}
		res := contract.SignalQueued
		q := contract.QueueQueued
		result, err := tx.ExecContext(ctx, `INSERT INTO pctm_signals(caller_id, signal_id, contract_id, kind, occurred_at, expires_at, result, reason_code, reason, order_id, queue_seq, queue_status, created_at, updated_at) VALUES(?,?,?,?,?,?,?,NULL,NULL,NULL,?,?,?,?)`,
			callerID, input.SignalID, c.ContractID, string(input.Kind), input.OccurredAt.UTC(), expires.UTC(), string(res), nextSeq, string(q), now.UTC(), now.UTC())
		if err != nil {
			return SignalRow{}, err
		}
		id, _ := result.LastInsertId()
		qseq := uint64(nextSeq)
		qs := contract.QueueQueued
		receipt = SignalRow{ID: uint64(id), CallerID: callerID, SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, OccurredAt: input.OccurredAt.UTC(), ExpiresAt: expires, Result: res, QueueSeq: &qseq, QueueStatus: &qs, CreatedAt: now.UTC(), UpdatedAt: now.UTC()}
		evType = contract.EventSignalQueued
		evData = contract.SignalEventData{SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, Result: res, ExpiresAt: expires}
	case contract.SignalActionAccept:
		o := plan.Order
		if o == nil {
			return SignalRow{}, errors.New("accept plan missing order")
		}
		var nextSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM pctm_orders WHERE contract_id=? FOR UPDATE`, c.ContractID).Scan(&nextSeq); err != nil {
			return SignalRow{}, err
		}
		accepted := contract.SignalAccepted
		var result sql.Result
		var err error
		if queued != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_signals SET queue_status='processed', order_id=?, updated_at=? WHERE id=?`, o.OrderID, now.UTC(), queued.ID); err != nil {
				return SignalRow{}, err
			}
			receipt = *queued
			receipt.Result = accepted
			receipt.OrderID = &o.OrderID
			receipt.UpdatedAt = now.UTC()
			evData = contract.SignalEventData{SignalID: queued.SignalID, ContractID: c.ContractID, Kind: queued.Kind, Result: accepted, OrderID: &o.OrderID}
		} else {
			result, err = tx.ExecContext(ctx, `INSERT INTO pctm_signals(caller_id, signal_id, contract_id, kind, occurred_at, expires_at, result, reason_code, reason, order_id, queue_seq, queue_status, created_at, updated_at) VALUES(?,?,?,?,?,?,?,NULL,NULL,?,NULL,NULL,?,?)`,
				callerID, input.SignalID, c.ContractID, string(input.Kind), input.OccurredAt.UTC(), ptrTime(input.ExpiresAt), string(accepted), o.OrderID, now.UTC(), now.UTC())
			if err != nil {
				return SignalRow{}, err
			}
			id, _ := result.LastInsertId()
			receipt = SignalRow{ID: uint64(id), CallerID: callerID, SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, OccurredAt: input.OccurredAt.UTC(), ExpiresAt: input.ExpiresAt, Result: accepted, OrderID: &o.OrderID, CreatedAt: now.UTC(), UpdatedAt: now.UTC()}
			evData = contract.SignalEventData{SignalID: input.SignalID, ContractID: c.ContractID, Kind: input.Kind, Result: accepted, OrderID: &o.OrderID}
		}
		params := o.ParamsJSON
		if len(params) == 0 {
			params = []byte("{}")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pctm_orders(order_id, contract_id, seq, account_key, symbol, side, qty, limit_price_cents, price_mode, params_json, trade_date, status, filled_qty, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
			o.OrderID, c.ContractID, nextSeq, c.Spec.AccountKey, c.Spec.Symbol, string(c.Spec.Type.Directions()[0]), int64(o.Qty), int64(o.LimitPriceCents), string(o.PriceMode), params, o.TradeDate, string(contract.OrderPendingSubmit), now.UTC(), now.UTC()); err != nil {
			return SignalRow{}, err
		}
		evType = contract.EventSignalAccepted
	default:
		return SignalRow{}, errors.New("signal plan action not applicable")
	}
	if _, err := appendEventTx(ctx, tx, callerID, evType, c.Spec.AccountKey, c.ContractID, evData, now); err != nil {
		return SignalRow{}, err
	}
	auditPayload := plan.AuditPayload
	if len(auditPayload) == 0 {
		auditPayload = mustJSON(evData)
	}
	kind := contract.AuditSignalRejected
	switch plan.Action {
	case contract.SignalActionAccept:
		kind = contract.AuditSignalAccepted
	case contract.SignalActionQueue:
		kind = contract.AuditSignalQueued
	}
	signalID := string(input.SignalID)
	if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &callerID, AccountKey: &c.Spec.AccountKey, ContractID: &c.ContractID, OrderID: receipt.OrderID, SignalID: &signalID, Kind: kind, Payload: auditPayload, At: now}); err != nil {
		return SignalRow{}, err
	}
	return receipt, nil
}

// Dequeue locks the queue head and applies an engine decider.
func (s *Store) Dequeue(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, now time.Time, tradeDate string, decide DequeueDecider) (DequeueResult, error) {
	var out DequeueResult
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? AND caller_id=? FOR UPDATE`, contractID, callerID)
		c, err := scanContract(row)
		if err != nil {
			return err
		}
		headRow := tx.QueryRowContext(ctx, `SELECT `+signalColumns+` FROM pctm_signals WHERE contract_id=? AND queue_status='queued' ORDER BY queue_seq LIMIT 1 FOR UPDATE`, contractID)
		head, err := scanSignal(headRow)
		if errors.Is(err, ErrNotFound) {
			out.Action = contract.SignalActionKeep
			return nil
		}
		if err != nil {
			return err
		}
		accepted, daily, inflight, unknown, days, err := countsTx(ctx, tx, contractID, tradeDate)
		if err != nil {
			return err
		}
		var qlen int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_signals WHERE contract_id=? AND queue_status='queued'`, contractID).Scan(&qlen); err != nil {
			return err
		}
		c.AcceptedCount, c.DailyCount, c.InflightCount, c.ExecutedDays = accepted, daily, inflight, days
		c.HasUnknownOrder = unknown > 0
		if lastTrade, lerr := lastTradeDateTx(ctx, tx, contractID); lerr == nil {
			c.LastExecTradeDate = lastTrade
		}
		facts := contract.SignalFacts{Contract: c, Accepted: accepted, Daily: daily, Inflight: inflight, Unknown: unknown, ExecutedDays: days, QueueLen: qlen, Now: now.UTC(), TradeDate: tradeDate}
		plan, err := decide(facts, head)
		if err != nil {
			return err
		}
		out.Head = head
		out.Plan = plan
		out.Action = plan.Action
		if plan.Action == contract.SignalActionKeep {
			return nil
		}
		input := contract.SignalInput{CallerID: callerID, SignalID: head.SignalID, ContractID: contractID, Kind: head.Kind, OccurredAt: head.OccurredAt, ExpiresAt: head.ExpiresAt}
		if _, err := s.applySignalPlanTx(ctx, tx, callerID, c, input, now, &plan, &head); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return DequeueResult{}, err
	}
	return out, nil
}

type QueuedContractRef struct {
	ContractID contract.ContractID
	QueueSeq   uint64
}

// ListQueuedContractRefs returns active contracts with queued signals in a
// deterministic keyset order (MIN(queue_seq), contract_id) for pagination.
func (s *Store) ListQueuedContractRefs(ctx context.Context, afterSeq uint64, afterContractID contract.ContractID, limit int) ([]QueuedContractRef, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.contract_id, MIN(s.queue_seq) FROM pctm_signals s JOIN pctm_contracts c ON c.contract_id=s.contract_id
 WHERE s.queue_status='queued' AND c.status='active'
 GROUP BY s.contract_id
 HAVING MIN(s.queue_seq) > ? OR (MIN(s.queue_seq) = ? AND s.contract_id > ?)
 ORDER BY MIN(s.queue_seq), s.contract_id LIMIT ?`, afterSeq, afterSeq, string(afterContractID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueuedContractRef
	for rows.Next() {
		var id string
		var seq uint64
		if err := rows.Scan(&id, &seq); err != nil {
			return nil, err
		}
		out = append(out, QueuedContractRef{ContractID: contract.ContractID(id), QueueSeq: seq})
	}
	return out, rows.Err()
}

func (s *Store) ListQueuedContractIDs(ctx context.Context, limit int) ([]contract.ContractID, error) {
	refs, err := s.ListQueuedContractRefs(ctx, 0, "", limit)
	if err != nil {
		return nil, err
	}
	out := make([]contract.ContractID, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.ContractID)
	}
	return out, nil
}

func (s *Store) QueuedCount(ctx context.Context, contractID contract.ContractID) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_signals WHERE contract_id=? AND queue_status='queued'`, contractID).Scan(&n)
	return n, err
}

func (s *Store) PeekQueued(ctx context.Context, contractID contract.ContractID) (SignalRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+signalColumns+` FROM pctm_signals WHERE contract_id=? AND queue_status='queued' ORDER BY queue_seq LIMIT 1`, contractID)
	return scanSignal(row)
}

// DropExpiredQueued marks queued signals past expires_at as dropped (without broker dependency).
// It follows lock order callers -> contracts -> signals.
func (s *Store) DropExpiredQueued(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	// First collect candidate IDs without locks to avoid lock-order inversion.
	type cand struct {
		id         uint64
		contractID contract.ContractID
	}
	var cands []cand
	rows, err := s.db.QueryContext(ctx, `SELECT id, contract_id FROM pctm_signals WHERE queue_status='queued' AND expires_at IS NOT NULL AND expires_at<=? ORDER BY id LIMIT ?`, now.UTC(), limit)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.contractID); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	changed := 0
	for _, c := range cands {
		var didChange bool
		err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var callerID contract.CallerID
			var accountKey contract.AccountKey
			var contractStr string
			var createdAt time.Time
			if err := tx.QueryRowContext(ctx, `SELECT caller_id, account_key, contract_id, created_at FROM pctm_contracts WHERE contract_id=?`, c.contractID).Scan(&callerID, &accountKey, &contractStr, &createdAt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
				return err
			}
			var dummy string
			if err := tx.QueryRowContext(ctx, `SELECT contract_id FROM pctm_contracts WHERE contract_id=? FOR UPDATE`, c.contractID).Scan(&dummy); err != nil {
				return err
			}
			srow := tx.QueryRowContext(ctx, `SELECT `+signalColumns+` FROM pctm_signals WHERE id=? FOR UPDATE`, c.id)
			sig, err := scanSignal(srow)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					return nil
				}
				return err
			}
			if sig.QueueStatus == nil || *sig.QueueStatus != contract.QueueQueued || sig.ExpiresAt == nil || sig.ExpiresAt.After(now.UTC()) {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_signals SET queue_status='dropped', updated_at=? WHERE id=?`, now.UTC(), c.id); err != nil {
				return err
			}
			reason := "expired"
			ev := contract.SignalEventData{SignalID: sig.SignalID, ContractID: sig.ContractID, Kind: sig.Kind, Result: contract.SignalRejected, Reason: &reason, ExpiresAt: sig.ExpiresAt}
			if _, err := appendEventTx(ctx, tx, callerID, contract.EventSignalDropped, accountKey, sig.ContractID, ev, now); err != nil {
				return err
			}
			sid := string(sig.SignalID)
			if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &callerID, AccountKey: &accountKey, ContractID: &sig.ContractID, SignalID: &sid, Kind: contract.AuditSignalRejected, Payload: mustJSON(ev), At: now}); err != nil {
				return err
			}
			didChange = true
			return nil
		})
		if err != nil {
			return changed, err
		}
		if didChange {
			changed++
		}
	}
	return changed, nil
}

// Helper for tests/diagnostics: JSON encoding of signal receipt.
var _ = json.Marshal
