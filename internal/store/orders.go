package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

type FillInput struct {
	OrderID       contract.OrderID
	BrokerOrderID string
	TradeID       string
	Qty           contract.Shares
	PriceCents    contract.PriceCents
	TradedAt      time.Time
}

type SubmitObservation struct {
	OrderID         contract.OrderID
	Now             time.Time
	Status          contract.OrderStatus
	BrokerOrderID   *string
	BrokerOrderNo   *string
	BrokerOrderDate *string
	BrokerRawStatus *string
	RejectReason    *string
	SubmittedAt     *time.Time
	EventType       contract.EventType
	AuditPayload    json.RawMessage
}

type OrderUpdateInput struct {
	OrderID         contract.OrderID
	Now             time.Time
	NewStatus       contract.OrderStatus
	FilledQty       *contract.Shares
	BrokerOrderID   *string
	BrokerOrderNo   *string
	BrokerOrderDate *string
	BrokerRawStatus *string
	RejectReason    *string
	SubmittedAt     *time.Time
	Fills           []FillInput
	EventType       contract.EventType
	AuditPayload    json.RawMessage
	// PreserveContractStatus prevents unknown->paused logic (used for read-only bound unknown polls).
	PreserveContractStatus bool
}

const orderColumns = `order_id, contract_id, seq, account_key, symbol, side, qty, limit_price_cents, price_mode, params_json, DATE_FORMAT(trade_date, '%Y-%m-%d') AS trade_date, status, filled_qty, broker_order_id, broker_order_no, broker_order_date, broker_raw_status, reject_reason, cancel_last_attempt_at, submit_started_at, submit_ended_at, created_at, submitted_at, updated_at`

func scanOrder(row interface{ Scan(...any) error }) (OrderRow, error) {
	var o OrderRow
	var account, symbol, side, priceMode, tradeDate, status string
	var params []byte
	var brokerID, brokerNo, brokerRaw, rejectReason sql.NullString
	var brokerDate, cancelAt, submitStart, submitEnd, submittedAt sql.NullTime
	var created, updated time.Time
	err := row.Scan(&o.OrderID, &o.ContractID, &o.Seq, &account, &symbol, &side, &o.Qty, &o.LimitPriceCents, &priceMode, &params, &tradeDate, &status, &o.FilledQty,
		&brokerID, &brokerNo, &brokerDate, &brokerRaw, &rejectReason, &cancelAt, &submitStart, &submitEnd, &created, &submittedAt, &updated)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return OrderRow{}, ErrNotFound
		}
		return OrderRow{}, err
	}
	o.AccountKey = contract.AccountKey(account)
	o.Symbol = contract.Symbol(symbol)
	o.Side = contract.Direction(side)
	o.PriceMode = contract.PriceMode(priceMode)
	o.ParamsJSON = append(json.RawMessage(nil), params...)
	o.TradeDate = tradeDate
	o.Status = contract.OrderStatus(status)
	o.BrokerOrderID = ns(brokerID)
	o.BrokerOrderNo = ns(brokerNo)
	o.BrokerOrderDate = dateStr(brokerDate)
	o.BrokerRawStatus = ns(brokerRaw)
	o.RejectReason = ns(rejectReason)
	o.CancelLastAttemptAt = nt(cancelAt)
	o.SubmitStartedAt = nt(submitStart)
	o.SubmitEndedAt = nt(submitEnd)
	o.CreatedAt = created.UTC()
	o.SubmittedAt = nt(submittedAt)
	o.UpdatedAt = updated.UTC()
	return o, nil
}

func (s *Store) GetOrder(ctx context.Context, orderID contract.OrderID) (OrderRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE order_id=?`, orderID)
	return scanOrder(row)
}

func (s *Store) ListOrders(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) ([]OrderRow, error) {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_contracts WHERE contract_id=? AND caller_id=?`, contractID, callerID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE contract_id=? ORDER BY seq ASC`, contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrderRow
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) ListOpenOrdersByAccount(ctx context.Context, accountKey contract.AccountKey) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE account_key=? AND status IN ('pending_submit','submitted','partially_filled','unknown') ORDER BY created_at, order_id`, accountKey)
}

func (s *Store) ListNonTerminalOrdersByAccount(ctx context.Context, accountKey contract.AccountKey) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE account_key=? AND status IN ('pending_submit','submitted','partially_filled','unknown') ORDER BY created_at, order_id`, accountKey)
}

func (s *Store) ListDueOrders(ctx context.Context) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE status IN ('submitted','partially_filled') ORDER BY account_key, updated_at, order_id`)
}

func (s *Store) ListUnknownOrders(ctx context.Context) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE status='unknown' ORDER BY account_key, updated_at, order_id`)
}

func (s *Store) ListOrdersForClosing(ctx context.Context, tradeDate string) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE trade_date<=? AND submit_started_at IS NOT NULL AND status IN ('pending_submit','submitted','partially_filled') ORDER BY account_key, order_id`, tradeDate)
}

// ListOrdersForTerminalCancel lists open or unstarted-pending orders whose contract
// is terminated/expired, so the engine can converge cancels/reclaims. Completed
// contracts are intentionally excluded.
func (s *Store) ListOrdersForTerminalCancel(ctx context.Context, accountKey contract.AccountKey, cancelAttemptBefore time.Time, limit int) ([]OrderRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := `SELECT ` + orderColumns + ` FROM pctm_orders WHERE contract_id IN (SELECT contract_id FROM pctm_contracts WHERE status IN ('terminated','expired')) AND (status IN ('submitted','partially_filled') OR (status='pending_submit' AND submit_started_at IS NULL)) AND (cancel_last_attempt_at IS NULL OR cancel_last_attempt_at <= ?)`
	args := []any{cancelAttemptBefore.UTC()}
	if accountKey != "" {
		q += " AND account_key=?"
		args = append(args, string(accountKey))
	}
	q += " ORDER BY updated_at, order_id LIMIT ?"
	args = append(args, limit)
	return s.queryOrders(ctx, q, args...)
}

func (s *Store) LastOrderTradeDate(ctx context.Context, contractID contract.ContractID) (string, error) {
	var d sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT DATE_FORMAT(MAX(trade_date), '%Y-%m-%d') FROM pctm_orders WHERE contract_id=?`, contractID).Scan(&d); err != nil {
		return "", err
	}
	return d.String, nil
}

func (s *Store) BoundBrokerOrderIDs(ctx context.Context, accountKey contract.AccountKey) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT broker_order_id FROM pctm_orders WHERE account_key=? AND broker_order_id IS NOT NULL`, accountKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// BrokerOrderLink maps a broker-assigned order reference back to the pactum
// contract/order that submitted it. External/manual broker orders have no link.
type BrokerOrderLink struct {
	ContractID      contract.ContractID
	OrderID         contract.OrderID
	BrokerOrderID   string
	BrokerOrderNo   string
	BrokerOrderDate string
}

func (s *Store) ListBrokerOrderLinks(ctx context.Context, accountKey contract.AccountKey) ([]BrokerOrderLink, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT contract_id, order_id, broker_order_id, broker_order_no, broker_order_date FROM pctm_orders WHERE account_key=? AND broker_order_id IS NOT NULL`, accountKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]BrokerOrderLink, 0)
	for rows.Next() {
		var link BrokerOrderLink
		var brokerID, brokerNo sql.NullString
		var brokerDate sql.NullTime
		if err := rows.Scan(&link.ContractID, &link.OrderID, &brokerID, &brokerNo, &brokerDate); err != nil {
			return nil, err
		}
		link.BrokerOrderID = brokerID.String
		link.BrokerOrderNo = brokerNo.String
		if brokerDate.Valid {
			link.BrokerOrderDate = brokerDate.Time.Format("20060102")
		}
		out = append(out, link)
	}
	return out, rows.Err()
}

func (s *Store) ContractHasStartedPendingSubmit(ctx context.Context, contractID contract.ContractID) (bool, error) {
	var n int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_orders WHERE contract_id=? AND status='pending_submit' AND submit_started_at IS NOT NULL`, contractID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) ListStartedPendingSubmits(ctx context.Context, cutoff time.Time) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE status='pending_submit' AND submit_started_at IS NOT NULL AND submit_started_at<=? ORDER BY submit_started_at, order_id`, cutoff.UTC())
}

func (s *Store) ListStuckPendingSubmits(ctx context.Context, cutoff time.Time) ([]OrderRow, error) {
	return s.queryOrders(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE status='pending_submit' AND submit_started_at IS NULL AND created_at<=? ORDER BY created_at, order_id`, cutoff.UTC())
}

func (s *Store) queryOrders(ctx context.Context, q string, args ...any) ([]OrderRow, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrderRow
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) ListContractsDue(ctx context.Context, now time.Time) ([]contract.Contract, error) {
	q := `SELECT ` + contractSelectColumns + ` FROM pctm_contracts WHERE status IN ('active','paused') AND valid_until<=? ORDER BY valid_until, contract_id`
	rows, err := s.db.QueryContext(ctx, q, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contract.Contract
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ListContractsForMaxDays(ctx context.Context, today string) ([]contract.Contract, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE type IN ('repeat_buy','repeat_sell') AND status IN ('active','paused') ORDER BY contract_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contract.Contract
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) StartSubmit(ctx context.Context, orderID contract.OrderID, now time.Time) (bool, error) {
	var changed bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		callerID, contractID, err := lockCallerForOrder(ctx, tx, orderID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
			return err
		}
		crow := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? FOR UPDATE`, contractID)
		c, err := scanContract(crow)
		if err != nil {
			return err
		}
		orow := tx.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE order_id=? FOR UPDATE`, orderID)
		cur, err := scanOrder(orow)
		if err != nil {
			return err
		}
		if cur.Status != contract.OrderPendingSubmit || cur.SubmitStartedAt != nil {
			return nil
		}
		if c.Status.Terminal() {
			// Contract is already terminated/expired/completed; leave the order
			// unstarted for terminal cancel sweep/reclaim.
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE pctm_orders SET submit_started_at=?, updated_at=? WHERE order_id=? AND status='pending_submit' AND submit_started_at IS NULL`, now.UTC(), now.UTC(), orderID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n == 1
		if changed {
			payload := mustJSON(struct {
				OrderID contract.OrderID `json:"order_id"`
			}{OrderID: orderID})
			var oid = orderID
			if err := s.appendAuditTx(ctx, tx, AuditInput{OrderID: &oid, Kind: contract.AuditOrderSubmitStarted, Payload: payload, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

func lockCallerForOrder(ctx context.Context, tx *sql.Tx, orderID contract.OrderID) (contract.CallerID, contract.ContractID, error) {
	var caller string
	var contractID string
	err := tx.QueryRowContext(ctx, `SELECT c.caller_id, o.contract_id FROM pctm_orders o JOIN pctm_contracts c ON c.contract_id=o.contract_id WHERE o.order_id=?`, orderID).Scan(&caller, &contractID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	return contract.CallerID(caller), contract.ContractID(contractID), nil
}

func lockCallerRowTx(ctx context.Context, tx *sql.Tx, callerID contract.CallerID) error {
	var seq uint64
	err := tx.QueryRowContext(ctx, `SELECT last_event_seq FROM pctm_callers WHERE caller_id=? FOR UPDATE`, callerID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// finishSubmitTx updates order and contract after a submit result.
func (s *Store) finishSubmitTx(ctx context.Context, tx *sql.Tx, in SubmitObservation) (bool, error) {
	callerID, contractID, err := lockCallerForOrder(ctx, tx, in.OrderID)
	if err != nil {
		return false, err
	}
	if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
		return false, err
	}
	crow := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? FOR UPDATE`, contractID)
	c, err := scanContract(crow)
	if err != nil {
		return false, err
	}
	orow := tx.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE order_id=? FOR UPDATE`, in.OrderID)
	cur, err := scanOrder(orow)
	if err != nil {
		return false, err
	}
	if cur.Status != contract.OrderPendingSubmit || cur.BrokerOrderID != nil {
		return false, ErrStaleTransition
	}
	status := in.Status
	filled := cur.FilledQty
	if status == contract.OrderFilled {
		filled = cur.Qty
	}
	submittedAt := in.SubmittedAt
	if status == contract.OrderSubmitted || status == contract.OrderPartiallyFilled {
		if submittedAt == nil {
			t := in.Now.UTC()
			submittedAt = &t
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pctm_orders SET status=?, filled_qty=?, broker_order_id=?, broker_order_no=?, broker_order_date=?, broker_raw_status=?, reject_reason=?, submitted_at=?, submit_ended_at=?, updated_at=? WHERE order_id=? AND status='pending_submit' AND broker_order_id IS NULL`,
		string(status), int64(filled), ptrStr(in.BrokerOrderID), ptrStr(in.BrokerOrderNo), ptrStr(in.BrokerOrderDate), ptrStr(in.BrokerRawStatus), ptrStr(in.RejectReason), ptrTime(submittedAt), in.Now.UTC(), in.Now.UTC(), in.OrderID); err != nil {
		if msg, dup := isDup(err); dup {
			if strings.Contains(msg, "uk_orders_broker_id") {
				return false, &UniqueConflict{Constraint: "uk_orders_broker_id"}
			}
			if strings.Contains(msg, "uk_orders_emtl_ref") {
				return false, &UniqueConflict{Constraint: "uk_orders_emtl_ref"}
			}
			return false, &UniqueConflict{Constraint: "orders_unique"}
		}
		return false, err
	}
	cur.Status = status
	cur.FilledQty = filled
	cur.BrokerOrderID = in.BrokerOrderID
	cur.BrokerOrderNo = in.BrokerOrderNo
	cur.BrokerOrderDate = in.BrokerOrderDate
	cur.BrokerRawStatus = in.BrokerRawStatus
	cur.RejectReason = in.RejectReason
	cur.SubmittedAt = submittedAt
	cur.SubmitEndedAt = &in.Now
	cur.UpdatedAt = in.Now.UTC()
	// contract progression
	newContractStatus := c.Status
	terminalTransition := false
	if !c.Status.Terminal() {
		if status == contract.OrderUnknown {
			if c.Status == contract.ContractActive {
				newContractStatus = contract.ContractPaused
			}
		} else {
			acceptedCount, _, _, _, _, cerr := countsTx(ctx, tx, c.ContractID, cur.TradeDate)
			if cerr != nil {
				return false, cerr
			}
			if !c.Spec.Type.IsRepeat() || acceptedCount >= c.Spec.Params.MaxCount {
				newContractStatus = contract.ContractCompleted
			} else if c.Status == contract.ContractActive || c.Status == contract.ContractPaused {
				newContractStatus = c.Status
			}
			if newContractStatus == contract.ContractCompleted && c.Status != contract.ContractCompleted {
				now := in.Now.UTC()
				c.EndedAt = &now
			}
		}
	}
	if newContractStatus != c.Status {
		var ended *time.Time
		if newContractStatus.Terminal() {
			t := in.Now.UTC()
			ended = &t
			terminalTransition = true
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pctm_contracts SET status=?, updated_at=?, ended_at=COALESCE(?, ended_at) WHERE contract_id=?`, string(newContractStatus), in.Now.UTC(), ended, c.ContractID); err != nil {
			return false, err
		}
		c.Status = newContractStatus
		if newContractStatus.Terminal() {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pctm_contract_directions WHERE contract_id=?`, c.ContractID); err != nil {
				return false, err
			}
			if err := dropQueuedSignalsTx(ctx, tx, c, in.Now, contract.EventSignalDropped); err != nil {
				return false, err
			}
		}
		if newContractStatus == contract.ContractPaused {
			ev := contractEvent(c, contract.EventContractPaused, ended)
			if _, err := appendEventTx(ctx, tx, callerID, contract.EventContractPaused, c.Spec.AccountKey, c.ContractID, ev, in.Now); err != nil {
				return false, err
			}
		} else if newContractStatus == contract.ContractCompleted {
			ev := contractEvent(c, contract.EventContractCompleted, ended)
			if _, err := appendEventTx(ctx, tx, callerID, contract.EventContractCompleted, c.Spec.AccountKey, c.ContractID, ev, in.Now); err != nil {
				return false, err
			}
		}
	}
	if in.EventType != "" {
		data := contract.OrderEventData{OrderID: cur.OrderID, ContractID: cur.ContractID, Status: cur.Status, FilledQty: cur.FilledQty, BrokerOrderID: cur.BrokerOrderID, BrokerOrderNo: cur.BrokerOrderNo, RejectReason: cur.RejectReason, TradeDate: cur.TradeDate}
		if _, err := appendEventTx(ctx, tx, callerID, in.EventType, c.Spec.AccountKey, c.ContractID, data, in.Now); err != nil {
			return false, err
		}
	}
	auditPayload := in.AuditPayload
	if len(auditPayload) == 0 {
		auditPayload = mustJSON(cur)
	}
	oid := cur.OrderID
	if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &callerID, AccountKey: &c.Spec.AccountKey, ContractID: &c.ContractID, OrderID: &oid, Kind: contract.AuditOrderSubmitResult, Payload: auditPayload, At: in.Now}); err != nil {
		return false, err
	}
	if terminalTransition {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeTerminalReleaseCommit }))
	}
	return terminalTransition, nil
}

func (s *Store) FinishSubmit(ctx context.Context, in SubmitObservation) error {
	terminal := false
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var hookTerminal bool
		var terr error
		hookTerminal, terr = s.finishSubmitTx(ctx, tx, in)
		terminal = hookTerminal
		return terr
	})
	if err == nil && terminal {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterTerminalReleaseCommit }))
	}
	return err
}

func validOrderTransition(from, to contract.OrderStatus) bool {
	if from == to {
		return true
	}
	if from.Terminal() {
		return false
	}
	switch from {
	case contract.OrderPendingSubmit:
		return to == contract.OrderSubmitted || to == contract.OrderRejected || to == contract.OrderUnknown || to == contract.OrderCanceled
	case contract.OrderSubmitted:
		return to == contract.OrderPartiallyFilled || to == contract.OrderFilled || to == contract.OrderCanceled || to == contract.OrderRejected || to == contract.OrderUnknown
	case contract.OrderPartiallyFilled:
		return to == contract.OrderFilled || to == contract.OrderCanceled || to == contract.OrderUnknown
	case contract.OrderUnknown:
		return to == contract.OrderSubmitted || to == contract.OrderPartiallyFilled || to == contract.OrderFilled || to == contract.OrderCanceled || to == contract.OrderRejected || to == contract.OrderUnknown
	}
	return false
}

// ApplyOrderUpdate applies polling/cancel/fill/claim/reconcile updates.
func (s *Store) ResetUnsentSubmit(ctx context.Context, orderID contract.OrderID, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pctm_orders SET submit_started_at=NULL, updated_at=? WHERE order_id=? AND status='pending_submit'`, now.UTC(), orderID)
	return err
}

func (s *Store) ApplyOrderUpdate(ctx context.Context, in OrderUpdateInput) error {
	// Query caller/contract without lock, then lock in required order inside tx.
	var callerStr, contractStr string
	if err := s.db.QueryRowContext(ctx, `SELECT c.caller_id, o.contract_id FROM pctm_orders o JOIN pctm_contracts c ON c.contract_id=o.contract_id WHERE o.order_id=?`, in.OrderID).Scan(&callerStr, &contractStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	insertedFill := false
	terminalRelease := false
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockCallerRowTx(ctx, tx, contract.CallerID(callerStr)); err != nil {
			return err
		}
		crow := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? FOR UPDATE`, contractStr)
		c, err := scanContract(crow)
		if err != nil {
			return err
		}
		orow := tx.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE order_id=? FOR UPDATE`, in.OrderID)
		cur, err := scanOrder(orow)
		if err != nil {
			return err
		}
		status := in.NewStatus
		if status == "" {
			status = cur.Status
		}
		filled := cur.FilledQty
		if in.FilledQty != nil {
			filled = *in.FilledQty
		}
		if filled < 0 || filled > cur.Qty {
			return fmt.Errorf("filled qty out of range: %d/%d", filled, cur.Qty)
		}
		for _, f := range in.Fills {
			res, err := tx.ExecContext(ctx, `INSERT IGNORE INTO pctm_fills(order_id, broker_order_id, trade_id, qty, price_cents, traded_at, created_at) VALUES(?,?,?,?,?,?,?)`,
				in.OrderID, f.BrokerOrderID, f.TradeID, int64(f.Qty), int64(f.PriceCents), f.TradedAt.UTC(), in.Now.UTC())
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				insertedFill = true
			}
		}
		if insertedFill && in.FilledQty == nil {
			var sum int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(qty),0) FROM pctm_fills WHERE order_id=?`, in.OrderID).Scan(&sum); err != nil {
				return err
			}
			if sum > int64(cur.Qty) {
				return fmt.Errorf("accumulated fills exceed order qty")
			}
			filled = contract.Shares(sum)
		}
		if status == contract.OrderFilled && filled != cur.Qty {
			return fmt.Errorf("filled order requires filled_qty=qty")
		}
		if !status.Valid() || !validOrderTransition(cur.Status, status) {
			return ErrStaleTransition
		}
		if filled < cur.FilledQty {
			return ErrStaleTransition
		}
		if cur.BrokerOrderID != nil && in.BrokerOrderID != nil && *in.BrokerOrderID != *cur.BrokerOrderID {
			return ErrStaleTransition
		}
		// Reject illegal same-terminal no-op? Keep idempotent on same status.
		newBrokerID := cur.BrokerOrderID
		if in.BrokerOrderID != nil {
			newBrokerID = in.BrokerOrderID
		}
		newBrokerNo := cur.BrokerOrderNo
		if in.BrokerOrderNo != nil {
			newBrokerNo = in.BrokerOrderNo
		}
		newBrokerDate := cur.BrokerOrderDate
		if in.BrokerOrderDate != nil {
			newBrokerDate = in.BrokerOrderDate
		}
		rawStatus := cur.BrokerRawStatus
		if in.BrokerRawStatus != nil {
			rawStatus = in.BrokerRawStatus
		}
		rejectReason := cur.RejectReason
		if in.RejectReason != nil {
			rejectReason = in.RejectReason
		}
		submittedAt := cur.SubmittedAt
		if in.SubmittedAt != nil {
			submittedAt = in.SubmittedAt
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pctm_orders SET status=?, filled_qty=?, broker_order_id=?, broker_order_no=?, broker_order_date=?, broker_raw_status=?, reject_reason=?, submitted_at=?, updated_at=? WHERE order_id=?`,
			string(status), int64(filled), ptrStr(newBrokerID), ptrStr(newBrokerNo), ptrStr(newBrokerDate), ptrStr(rawStatus), ptrStr(rejectReason), ptrTime(submittedAt), in.Now.UTC(), in.OrderID); err != nil {
			if msg, dup := isDup(err); dup {
				if strings.Contains(msg, "uk_orders_broker_id") {
					return &UniqueConflict{Constraint: "uk_orders_broker_id"}
				}
				if strings.Contains(msg, "uk_orders_emtl_ref") {
					return &UniqueConflict{Constraint: "uk_orders_emtl_ref"}
				}
				return &UniqueConflict{Constraint: "orders_unique"}
			}
			return err
		}
		prevStatus := cur.Status
		cur.Status = status
		cur.FilledQty = filled
		cur.BrokerOrderID = newBrokerID
		cur.BrokerOrderNo = newBrokerNo
		cur.BrokerOrderDate = newBrokerDate
		cur.BrokerRawStatus = rawStatus
		cur.RejectReason = rejectReason
		cur.SubmittedAt = submittedAt
		cur.UpdatedAt = in.Now.UTC()
		contractChanged := false
		if !in.PreserveContractStatus && prevStatus == contract.OrderPendingSubmit && status != contract.OrderPendingSubmit && status != contract.OrderUnknown && !c.Status.Terminal() {
			accepted, _, _, _, _, cerr := countsTx(ctx, tx, c.ContractID, cur.TradeDate)
			if cerr != nil {
				return cerr
			}
			newStatus := c.Status
			if !c.Spec.Type.IsRepeat() || accepted >= c.Spec.Params.MaxCount {
				newStatus = contract.ContractCompleted
			}
			if newStatus != c.Status {
				var ended *time.Time
				if newStatus.Terminal() {
					t := in.Now.UTC()
					ended = &t
					c.EndedAt = &t
				}
				if _, err := tx.ExecContext(ctx, `UPDATE pctm_contracts SET status=?, updated_at=?, ended_at=COALESCE(?, ended_at) WHERE contract_id=?`, string(newStatus), in.Now.UTC(), ended, c.ContractID); err != nil {
					return err
				}
				c.Status = newStatus
				if newStatus.Terminal() {
					terminalRelease = true
					if _, err := tx.ExecContext(ctx, `DELETE FROM pctm_contract_directions WHERE contract_id=?`, c.ContractID); err != nil {
						return err
					}
					if err := dropQueuedSignalsTx(ctx, tx, c, in.Now, contract.EventSignalDropped); err != nil {
						return err
					}
					ev := contractEvent(c, contract.EventContractCompleted, ended)
					if _, err := appendEventTx(ctx, tx, contract.CallerID(callerStr), contract.EventContractCompleted, c.Spec.AccountKey, c.ContractID, ev, in.Now); err != nil {
						return err
					}
				}
			}
		}
		if !in.PreserveContractStatus && status == contract.OrderUnknown && c.Status == contract.ContractActive {
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_contracts SET status='paused', updated_at=? WHERE contract_id=?`, in.Now.UTC(), c.ContractID); err != nil {
				return err
			}
			c.Status = contract.ContractPaused
			contractChanged = true
		}
		if contractChanged {
			ev := contractEvent(c, contract.EventContractPaused, nil)
			if _, err := appendEventTx(ctx, tx, contract.CallerID(callerStr), contract.EventContractPaused, c.Spec.AccountKey, c.ContractID, ev, in.Now); err != nil {
				return err
			}
		}
		if in.EventType != "" {
			data := contract.OrderEventData{OrderID: cur.OrderID, ContractID: cur.ContractID, Status: cur.Status, FilledQty: cur.FilledQty, BrokerOrderID: cur.BrokerOrderID, BrokerOrderNo: cur.BrokerOrderNo, RejectReason: cur.RejectReason, TradeDate: cur.TradeDate}
			if _, err := appendEventTx(ctx, tx, contract.CallerID(callerStr), in.EventType, c.Spec.AccountKey, c.ContractID, data, in.Now); err != nil {
				return err
			}
		}
		payload := in.AuditPayload
		if len(payload) == 0 {
			payload = mustJSON(cur)
		}
		oid := cur.OrderID
		if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: (*contract.CallerID)(&callerStr), AccountKey: &c.Spec.AccountKey, ContractID: &c.ContractID, OrderID: &oid, Kind: contract.AuditOrderUpdate, Payload: payload, At: in.Now}); err != nil {
			return err
		}
		if insertedFill {
			runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterFillWriteBeforeCommit }))
		}
		if terminalRelease {
			runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeTerminalReleaseCommit }))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if insertedFill {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterFillCommit }))
	}
	if terminalRelease {
		runHook(hookField(ctx, func(h *Hooks) func() { return h.AfterTerminalReleaseCommit }))
	}
	return nil
}

func (s *Store) RecordCancelAttempt(ctx context.Context, orderID contract.OrderID, now time.Time) (bool, error) {
	var changed bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE pctm_orders SET cancel_last_attempt_at=?, updated_at=? WHERE order_id=? AND status IN ('submitted','partially_filled','pending_submit')`, now.UTC(), now.UTC(), orderID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n == 1
		if changed {
			oid := orderID
			payload := mustJSON(struct {
				OrderID contract.OrderID `json:"order_id"`
				At      time.Time        `json:"at"`
			}{orderID, now.UTC()})
			if err := s.appendAuditTx(ctx, tx, AuditInput{OrderID: &oid, Kind: contract.AuditOrderCancelAttempt, Payload: payload, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

// ReclaimStuckPendingSubmit cancels a pending_submit that never started submission.
func (s *Store) ReclaimStuckPendingSubmit(ctx context.Context, orderID contract.OrderID, cutoff, now time.Time) (bool, error) {
	var changed bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var callerStr, contractStr string
		if err := tx.QueryRowContext(ctx, `SELECT c.caller_id, o.contract_id FROM pctm_orders o JOIN pctm_contracts c ON c.contract_id=o.contract_id WHERE o.order_id=?`, orderID).Scan(&callerStr, &contractStr); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		callerID := contract.CallerID(callerStr)
		if err := lockCallerRowTx(ctx, tx, callerID); err != nil {
			return err
		}
		crow := tx.QueryRowContext(ctx, `SELECT `+contractSelectColumns+` FROM pctm_contracts WHERE contract_id=? FOR UPDATE`, contractStr)
		c, err := scanContract(crow)
		if err != nil {
			return err
		}
		orow := tx.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM pctm_orders WHERE order_id=? FOR UPDATE`, orderID)
		cur, err := scanOrder(orow)
		if err != nil {
			return err
		}
		if cur.Status != contract.OrderPendingSubmit || cur.SubmitStartedAt != nil || cur.CreatedAt.After(cutoff) {
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE pctm_orders SET status='canceled', submit_ended_at=?, updated_at=? WHERE order_id=? AND status='pending_submit' AND submit_started_at IS NULL`, now.UTC(), now.UTC(), orderID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		changed = true
		cur.Status = contract.OrderCanceled
		cur.SubmitEndedAt = &now
		cur.UpdatedAt = now.UTC()
		accepted, _, _, _, _, err := countsTx(ctx, tx, c.ContractID, cur.TradeDate)
		if err != nil {
			return err
		}
		newStatus := c.Status
		if !c.Status.Terminal() && (!c.Spec.Type.IsRepeat() || accepted >= c.Spec.Params.MaxCount) {
			newStatus = contract.ContractCompleted
		}
		if newStatus != c.Status {
			var ended *time.Time
			if newStatus.Terminal() {
				t := now.UTC()
				ended = &t
				c.EndedAt = &t
			}
			if _, err := tx.ExecContext(ctx, `UPDATE pctm_contracts SET status=?, updated_at=?, ended_at=COALESCE(?, ended_at) WHERE contract_id=?`, string(newStatus), now.UTC(), ended, c.ContractID); err != nil {
				return err
			}
			c.Status = newStatus
			if newStatus.Terminal() {
				if _, err := tx.ExecContext(ctx, `DELETE FROM pctm_contract_directions WHERE contract_id=?`, c.ContractID); err != nil {
					return err
				}
				// drop queued pctm_signals with seq 0 helper; event sequence handled inside appendEventTx (not dropQueued)
				if err := dropQueuedSignalsWithEventsTx(ctx, tx, c, now, contract.EventSignalDropped); err != nil {
					return err
				}
				ev := contractEvent(c, contract.EventContractCompleted, ended)
				if _, err := appendEventTx(ctx, tx, callerID, contract.EventContractCompleted, c.Spec.AccountKey, c.ContractID, ev, now); err != nil {
					return err
				}
			}
		}
		data := contract.OrderEventData{OrderID: cur.OrderID, ContractID: cur.ContractID, Status: cur.Status, FilledQty: cur.FilledQty, TradeDate: cur.TradeDate}
		if _, err := appendEventTx(ctx, tx, callerID, contract.EventOrderCanceled, c.Spec.AccountKey, c.ContractID, data, now); err != nil {
			return err
		}
		oid := cur.OrderID
		if err := s.appendAuditTx(ctx, tx, AuditInput{CallerID: &callerID, AccountKey: &c.Spec.AccountKey, ContractID: &c.ContractID, OrderID: &oid, Kind: contract.AuditOrderReclaimed, Payload: mustJSON(cur), At: now}); err != nil {
			return err
		}
		runHook(hookField(ctx, func(h *Hooks) func() { return h.BeforeReclaimCommit }))
		return nil
	})
	return changed, err
}

func dropQueuedSignalsWithEventsTx(ctx context.Context, tx *sql.Tx, c contract.Contract, now time.Time, evType contract.EventType) error {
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
		reason := "dropped"
		ed := contract.SignalEventData{SignalID: contract.SignalID(q.signalID), ContractID: c.ContractID, Kind: contract.SignalKind(q.kind), Result: contract.SignalRejected, Reason: &reason, ExpiresAt: nt(q.expires)}
		if _, err := appendEventTx(ctx, tx, c.CallerID, evType, c.Spec.AccountKey, c.ContractID, ed, now); err != nil {
			return err
		}
	}
	return nil
}
