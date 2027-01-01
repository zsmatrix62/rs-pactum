package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func (e *Engine) PauseContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) (contract.Contract, error) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	return e.st.ControlContract(ctx, callerID, contractID, now, func(c contract.Contract, unknown int64) (store.ControlDecision, error) {
		if c.Status.Terminal() {
			return store.ControlDecision{}, store.ErrInvalidContractState
		}
		if c.Status == contract.ContractPaused {
			return store.ControlDecision{Status: contract.ContractPaused, PausedByUser: c.PausedByUser}, nil
		}
		return store.ControlDecision{Status: contract.ContractPaused, PausedByUser: true, Event: contract.EventContractPaused}, nil
	})
}

func (e *Engine) TerminateContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) (contract.Contract, error) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	c, err := e.st.ControlContract(ctx, callerID, contractID, now, func(c contract.Contract, unknown int64) (store.ControlDecision, error) {
		if c.Status == contract.ContractTerminated {
			return store.ControlDecision{Status: contract.ContractTerminated, PausedByUser: c.PausedByUser}, nil
		}
		if c.Status == contract.ContractCompleted || c.Status == contract.ContractExpired {
			return store.ControlDecision{}, store.ErrInvalidContractState
		}
		return store.ControlDecision{Status: contract.ContractTerminated, PausedByUser: false, Event: contract.EventContractTerminated}, nil
	})
	if err != nil {
		return contract.Contract{}, err
	}
	// Best-effort reclaim/cancel in-flight orders; terminal state is already committed.
	e.reclaimUnstartedPendingOrders(ctx, c, now)
	if err := e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
		return e.cancelOpenOrdersLocked(ctx, b, c, now)
	}); err != nil {
		e.log.Warn("terminate cancel open orders failed", "contract_id", c.ContractID, "error", err)
	}
	return c, nil
}

func (e *Engine) reclaimUnstartedPendingOrders(ctx context.Context, c contract.Contract, now time.Time) {
	orders, err := e.st.ListOrders(ctx, c.CallerID, c.ContractID)
	if err != nil {
		e.log.Warn("list orders for pending reclaim failed", "contract_id", c.ContractID, "error", err)
		return
	}
	for _, o := range orders {
		if o.Status != contract.OrderPendingSubmit || o.SubmitStartedAt != nil {
			continue
		}
		if _, rerr := e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, now, now); rerr != nil {
			e.log.Warn("reclaim pending submit failed", "order_id", o.OrderID, "error", rerr)
		}
	}
}

func (e *Engine) ResumeContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) (contract.Contract, error) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	c, err := e.st.GetContract(ctx, callerID, contractID)
	if err != nil {
		return contract.Contract{}, err
	}
	if c.Status.Terminal() {
		return contract.Contract{}, store.ErrInvalidContractState
	}
	if c.Status == contract.ContractActive {
		e.DequeueOnce(ctx, callerID, contractID)
		return c, nil
	}
	// paused: resolve unknown orders under the account lock, then decide target state.
	var result contract.Contract
	withErr := e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
		now = e.clk.Now().UTC()
		orders, err := e.st.ListOrders(ctx, callerID, contractID)
		if err != nil {
			return err
		}
		for _, o := range orders {
			if o.Status != contract.OrderUnknown {
				continue
			}
			bound, berr := e.st.BoundBrokerOrderIDs(ctx, c.Spec.AccountKey)
			if berr != nil {
				return berr
			}
			if err := e.resolveUnknownOrderLocked(ctx, b, c, o, bound, now); err != nil {
				return err
			}
		}
		// Re-read counts after resolving.
		accepted, _, _, unknown, days, err := e.st.ContractCounts(ctx, contractID, market.BeijingDate(now))
		if err != nil {
			return err
		}
		if unknown > 0 {
			return store.ErrResumeBlocked
		}
		lastTrade, err := e.st.LastOrderTradeDate(ctx, contractID)
		if err != nil {
			return err
		}
		target := contract.ContractActive
		event := contract.EventContractResumed
		if !now.Before(c.Spec.ValidUntil) {
			target = contract.ContractExpired
			event = contract.EventContractExpired
		} else {
			if exhausted, _ := c.QuotaExhausted(accepted, 0); exhausted {
				// daily limit does not permanently complete; only total quota does
				if !c.Spec.Type.IsRepeat() || accepted >= c.Spec.Params.MaxCount {
					target = contract.ContractCompleted
					event = contract.EventContractCompleted
				}
			}
			if target == contract.ContractActive && c.ReachedMaxDays(days, market.BeijingDate(now), lastTrade) {
				target = contract.ContractCompleted
				event = contract.EventContractCompleted
			}
		}
		updated, err := e.st.ControlContract(ctx, callerID, contractID, now, func(cur contract.Contract, unknown int64) (store.ControlDecision, error) {
			if cur.Status.Terminal() {
				return store.ControlDecision{}, store.ErrInvalidContractState
			}
			if cur.Status == target && !cur.PausedByUser {
				return store.ControlDecision{Status: target, PausedByUser: false}, nil
			}
			return store.ControlDecision{Status: target, PausedByUser: false, Event: event}, nil
		})
		if err != nil {
			return err
		}
		result = updated
		if target == contract.ContractExpired && updated.Status == contract.ContractExpired {
			if cerr := e.cancelOpenOrdersLocked(ctx, b, result, now); cerr != nil {
				e.log.Warn("resume expiry cancel open orders failed", "contract_id", result.ContractID, "error", cerr)
			}
		}
		return nil
	})
	if withErr != nil {
		return contract.Contract{}, withErr
	}
	if result.Status == contract.ContractActive {
		e.DequeueOnce(ctx, callerID, contractID)
	}
	return result, nil
}

// resolveUnknownOrderLocked queries the broker and updates a single unknown order.
// Returns ErrResumeBlocked if it cannot be determined; broker errors propagate.
func (e *Engine) resolveUnknownOrderLocked(ctx context.Context, b broker.Broker, c contract.Contract, o store.OrderRow, bound map[string]struct{}, now time.Time) error {
	side := broker.SideBuy
	if o.Side == contract.DirectionSell {
		side = broker.SideSell
	}
	if o.BrokerOrderID != nil && *o.BrokerOrderID != "" {
		ref := broker.OrderRef{ID: *o.BrokerOrderID, Symbol: broker.Symbol(o.Symbol)}
		if o.BrokerOrderNo != nil {
			ref.ShortID = *o.BrokerOrderNo
		}
		if o.BrokerOrderDate != nil {
			ref.Date = *o.BrokerOrderDate
		}
		q := broker.OrderQuery{Ref: &ref}
		today := market.BeijingDate(now)
		if o.TradeDate != "" && o.TradeDate != today {
			if from, perr := market.ParseBeijingDate(o.TradeDate); perr == nil {
				to := from
				q.From, q.To = &from, &to
			}
		}
		list, err := b.Orders(ctx, q)
		if err != nil {
			return &account.BrokerUnavailableError{Reason: "broker_unavailable", Err: err}
		}
		if !list.Complete {
			return &account.BrokerUnavailableError{Reason: "broker_unavailable", Err: errors.New("incomplete order query")}
		}
		match := findRemoteOrder(list.Items, *o.BrokerOrderID, o)
		if match == nil {
			return store.ErrResumeBlocked
		}
		return e.applyRemoteOrderLocked(ctx, b, o, match, true, now)
	}
	q := broker.OrderQuery{Symbol: broker.Symbol(o.Symbol)}
	today := market.BeijingDate(now)
	if o.TradeDate != "" && o.TradeDate != today {
		if from, perr := market.ParseBeijingDate(o.TradeDate); perr == nil {
			to := from
			q.From, q.To = &from, &to
		}
	}
	list, err := b.Orders(ctx, q)
	if err != nil {
		return &account.BrokerUnavailableError{Reason: "broker_unavailable", Err: err}
	}
	if !list.Complete {
		return &account.BrokerUnavailableError{Reason: "broker_unavailable", Err: errors.New("incomplete order query")}
	}
	start := time.Time{}
	if o.SubmitStartedAt != nil {
		start = o.SubmitStartedAt.Add(-5 * time.Second)
	}
	end := o.SubmitEndedAt
	if end == nil {
		if o.SubmitStartedAt != nil {
			t := o.SubmitStartedAt.Add(e.cfg.SubmitTimeout.D() + 5*time.Second)
			end = &t
		} else {
			t := o.CreatedAt.Add(e.cfg.SubmitTimeout.D() + 5*time.Second)
			end = &t
		}
	}
	var candidates []broker.RemoteOrder
	for _, ro := range list.Items {
		if string(ro.Symbol) != string(o.Symbol) || string(ro.Side) != string(side) || int64(ro.Qty) != int64(o.Qty) {
			continue
		}
		if ro.LimitPriceCents == nil || int64(*ro.LimitPriceCents) != int64(o.LimitPriceCents) {
			continue
		}
		if ro.OrderTime.Before(start) || ro.OrderTime.After(end.Add(5*time.Second)) {
			continue
		}
		if _, ok := bound[string(ro.Ref.ID)]; ok {
			continue
		}
		candidates = append(candidates, ro)
	}
	if len(candidates) > 1 {
		e.auditUnknownCandidates(ctx, o, candidates, now)
	}
	if len(candidates) != 1 {
		return store.ErrResumeBlocked
	}
	return e.applyRemoteOrderLocked(ctx, b, o, &candidates[0], true, now)
}

func findRemoteOrder(items []broker.RemoteOrder, id string, o store.OrderRow) *broker.RemoteOrder {
	for i := range items {
		if items[i].Ref.ID == id {
			return &items[i]
		}
	}
	// EMTL short id match when full id not bound yet.
	if o.BrokerOrderNo != nil && *o.BrokerOrderNo != "" {
		for i := range items {
			if items[i].Ref.ShortID == *o.BrokerOrderNo && orderDateMatches(items[i].Ref.Date, o.BrokerOrderDate) {
				return &items[i]
			}
		}
	}
	return nil
}

func (e *Engine) applyRemoteOrderLocked(ctx context.Context, b broker.Broker, o store.OrderRow, ro *broker.RemoteOrder, preserveContract bool, now time.Time) error {
	if ro.Status == broker.StatusUnknown {
		return store.ErrResumeBlocked
	}
	status := mapBrokerStatus(ro.Status)
	filled := contract.Shares(ro.FilledQty)
	if status == contract.OrderFilled && filled == 0 {
		filled = o.Qty
	}
	brokerID := ptrString(ro.Ref.ID)
	brokerNo := ptrString(ro.Ref.ShortID)
	brokerDate := ptrString(normalizeDate(ro.Ref.Date))
	raw := ptrString(ro.RawStatus)
	reject := ptrString(ro.RejectReason)
	ev := eventForOrderStatus(status)
	var submittedAt *time.Time
	if !ro.OrderTime.IsZero() && o.SubmittedAt == nil &&
		(status == contract.OrderSubmitted || status == contract.OrderPartiallyFilled || status == contract.OrderFilled || status == contract.OrderCanceled || status == contract.OrderRejected) {
		t := ro.OrderTime.UTC()
		submittedAt = &t
	}
	fills := e.fillInputsFromTrades(ctx, b, o, ro, status, filled, now)
	var fillQtyPtr *contract.Shares
	if len(fills) == 0 {
		fillQtyPtr = &filled
	}
	return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{
		OrderID: o.OrderID, Now: now, NewStatus: status, FilledQty: fillQtyPtr,
		BrokerOrderID: brokerID, BrokerOrderNo: brokerNo, BrokerOrderDate: brokerDate,
		BrokerRawStatus: raw, RejectReason: reject, SubmittedAt: submittedAt, Fills: fills,
		EventType: ev, PreserveContractStatus: preserveContract,
	})
}

func mapBrokerStatus(s broker.OrderStatus) contract.OrderStatus {
	switch s {
	case broker.StatusPendingSubmit:
		return contract.OrderPendingSubmit
	case broker.StatusSubmitted:
		return contract.OrderSubmitted
	case broker.StatusPartiallyFilled:
		return contract.OrderPartiallyFilled
	case broker.StatusFilled:
		return contract.OrderFilled
	case broker.StatusCanceled:
		return contract.OrderCanceled
	case broker.StatusRejected:
		return contract.OrderRejected
	default:
		return contract.OrderUnknown
	}
}

func eventForOrderStatus(s contract.OrderStatus) contract.EventType {
	switch s {
	case contract.OrderSubmitted:
		return contract.EventOrderSubmitted
	case contract.OrderPartiallyFilled:
		return contract.EventOrderPartiallyFilled
	case contract.OrderFilled:
		return contract.EventOrderFilled
	case contract.OrderCanceled:
		return contract.EventOrderCanceled
	case contract.OrderRejected:
		return contract.EventOrderRejected
	case contract.OrderUnknown:
		return contract.EventOrderUnknown
	}
	return ""
}

func (e *Engine) cancelOpenOrdersLocked(ctx context.Context, b broker.Broker, c contract.Contract, now time.Time) error {
	orders, err := e.st.ListOrders(ctx, c.CallerID, c.ContractID)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range orders {
		if o.Status == contract.OrderPendingSubmit && o.SubmitStartedAt == nil {
			if _, rerr := e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, now, now); rerr != nil {
				e.log.Warn("reclaim pending submit failed", "order_id", o.OrderID, "error", rerr)
				errs = append(errs, rerr)
			}
			continue
		}
		if o.Status != contract.OrderSubmitted && o.Status != contract.OrderPartiallyFilled {
			// Started pending submits and unknown orders are handled by the
			// started-pending/unknown reconciliation and terminal cancel sweep.
			continue
		}
		if cerr := e.cancelOrderOpenLocked(ctx, b, o, now); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	return errors.Join(errs...)
}

func orderRef(o store.OrderRow) (broker.OrderRef, bool) {
	ref := broker.OrderRef{Symbol: broker.Symbol(o.Symbol)}
	if o.BrokerOrderID != nil {
		ref.ID = *o.BrokerOrderID
	}
	if o.BrokerOrderNo != nil {
		ref.ShortID = *o.BrokerOrderNo
	}
	if o.BrokerOrderDate != nil {
		ref.Date = *o.BrokerOrderDate
	}
	if ref.ID == "" && ref.ShortID == "" {
		return ref, false
	}
	return ref, true
}

type unknownCandidateAudit struct {
	CandidateCount int                     `json:"candidate_count"`
	Candidates     []unknownCandidateEntry `json:"candidates"`
}

type unknownCandidateEntry struct {
	ID         string `json:"id"`
	ShortID    string `json:"short_id,omitempty"`
	Status     string `json:"status"`
	Qty        int64  `json:"qty"`
	LimitCents int64  `json:"limit_cents"`
}

func (e *Engine) auditUnknownCandidates(ctx context.Context, o store.OrderRow, cands []broker.RemoteOrder, now time.Time) {
	entries := make([]unknownCandidateEntry, 0, len(cands))
	for _, ro := range cands {
		var lim int64
		if ro.LimitPriceCents != nil {
			lim = int64(*ro.LimitPriceCents)
		}
		entries = append(entries, unknownCandidateEntry{ID: ro.Ref.ID, ShortID: ro.Ref.ShortID, Status: ro.RawStatus, Qty: int64(ro.Qty), LimitCents: lim})
	}
	payload, err := json.Marshal(unknownCandidateAudit{CandidateCount: len(cands), Candidates: entries})
	if err != nil {
		return
	}
	oid := o.OrderID
	_ = e.st.AppendAudit(ctx, store.AuditInput{OrderID: &oid, Kind: contract.AuditOrderUnknownClaim, Payload: payload, At: now})
}
