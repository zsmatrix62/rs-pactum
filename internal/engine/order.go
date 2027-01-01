package engine

import (
	"context"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

// ErrOrderListIncomplete signals a broker order listing that is not complete.
var ErrOrderListIncomplete = errors.New("broker order list incomplete")

type orderGroupKey struct {
	account contract.AccountKey
	symbol  contract.Symbol
}

// PollOrdersOnce polls submitted/partially_filled orders, advances fills and sends timeout cancels.
func (e *Engine) PollOrdersOnce(ctx context.Context) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	if !market.IsTradingSession(now) {
		return
	}
	due, err := e.st.ListDueOrders(ctx)
	if err != nil {
		e.log.Error("list due orders failed", "error", err)
		return
	}
	if len(due) == 0 {
		return
	}
	tradingDay, err := e.st.IsTradingDay(ctx, market.DateOnly(now))
	if err != nil {
		e.log.Warn("poll orders trading day check failed", "error", err)
		return
	}
	if !tradingDay {
		return
	}
	groups := map[orderGroupKey][]store.OrderRow{}
	for _, o := range due {
		k := orderGroupKey{account: o.AccountKey, symbol: o.Symbol}
		groups[k] = append(groups[k], o)
	}
	today := market.BeijingDate(now)
	for k, orders := range groups {
		orders := orders
		triggers := map[contract.ContractID]struct{}{}
		withErr := e.acct.WithBroker(ctx, k.account, func(b broker.Broker) error {
			freshOrders := make([]store.OrderRow, 0, len(orders))
			for _, o := range orders {
				fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
				if ferr != nil {
					if !errors.Is(ferr, store.ErrNotFound) {
						e.log.Warn("poll get order failed", "error", ferr, "order_id", o.OrderID)
					}
					continue
				}
				if fresh.Status != contract.OrderSubmitted && fresh.Status != contract.OrderPartiallyFilled {
					continue
				}
				freshOrders = append(freshOrders, fresh)
			}
			var pollErr error
			var applyErr error
			list, oerr := b.Orders(ctx, broker.OrderQuery{Symbol: broker.Symbol(k.symbol)})
			if oerr != nil {
				pollErr = oerr
			} else if !list.Complete {
				pollErr = ErrOrderListIncomplete
			} else {
				for _, fresh := range freshOrders {
					ro := findRemoteByOrder(list.Items, fresh)
					if ro == nil {
						continue
					}
					if err := e.applyPolledOrderLocked(ctx, b, fresh, ro, now); err != nil {
						e.log.Warn("apply polled order failed", "error", err, "order_id", fresh.OrderID)
						if !errors.Is(err, store.ErrStaleTransition) && applyErr == nil {
							applyErr = err
						}
						continue
					}
					if mapBrokerStatus(ro.Status).Terminal() {
						triggers[fresh.ContractID] = struct{}{}
					}
				}
			}
			var cancelErr error
			if market.IsTradingSession(now) {
				for _, o := range freshOrders {
					if err := e.maybeTimeoutCancelLocked(ctx, b, o, now, today); err != nil {
						e.log.Warn("cancel_after_seconds failed", "error", err, "order_id", o.OrderID)
						if cancelErr == nil {
							cancelErr = err
						}
					}
				}
			}
			if pollErr != nil {
				return pollErr
			}
			if cancelErr != nil {
				var be *broker.BrokerError
				if errors.As(cancelErr, &be) && (be.Kind == broker.ErrSessionExpired || be.Kind == broker.ErrAuthFailed || be.Kind == broker.ErrRateLimited) {
					return cancelErr
				}
			}
			if applyErr != nil {
				return applyErr
			}
			if cancelErr != nil {
				return cancelErr
			}
			return nil
		})
		if withErr != nil {
			e.log.Warn("poll orders failed", "account_key", k.account, "error", withErr)
		}
		e.triggerDequeueContracts(ctx, triggers)
	}
}

func findRemoteByOrder(items []broker.RemoteOrder, o store.OrderRow) *broker.RemoteOrder {
	if o.BrokerOrderID != nil && *o.BrokerOrderID != "" {
		for i := range items {
			if items[i].Ref.ID == *o.BrokerOrderID {
				return &items[i]
			}
		}
	}
	if o.BrokerOrderNo != nil && *o.BrokerOrderNo != "" {
		for i := range items {
			if items[i].Ref.ShortID == *o.BrokerOrderNo && orderDateMatches(items[i].Ref.Date, o.BrokerOrderDate) {
				return &items[i]
			}
		}
	}
	return nil
}

func orderDateMatches(remote string, stored *string) bool {
	if stored == nil {
		return true
	}
	if remote == *stored {
		return true
	}
	nr := normalizeDate(remote)
	return nr != "" && nr == normalizeDate(*stored)
}

func (e *Engine) fillInputsFromTrades(ctx context.Context, b broker.Broker, o store.OrderRow, ro *broker.RemoteOrder, status contract.OrderStatus, filled contract.Shares, now time.Time) []store.FillInput {
	if !b.Capabilities().OrderReportsComplete || ro.Ref.ID == "" || !(status == contract.OrderPartiallyFilled || status == contract.OrderFilled || filled > o.FilledQty) {
		return nil
	}
	ref := ro.Ref
	tq := broker.TradeQuery{Ref: &ref, Symbol: broker.Symbol(o.Symbol)}
	today := market.BeijingDate(now)
	if o.TradeDate != "" && o.TradeDate != today {
		if from, perr := market.ParseBeijingDate(o.TradeDate); perr == nil {
			to := from
			tq.From, tq.To = &from, &to
		}
	}
	tl, terr := b.Trades(ctx, tq)
	if terr != nil || !tl.Complete {
		return nil
	}
	var fills []store.FillInput
	for _, f := range tl.Items {
		if f.TradeID == "" {
			continue
		}
		fills = append(fills, store.FillInput{OrderID: o.OrderID, BrokerOrderID: ro.Ref.ID, TradeID: f.TradeID, Qty: contract.Shares(f.Qty), PriceCents: contract.PriceCents(f.PriceCents), TradedAt: f.TradedAt})
	}
	return fills
}

func (e *Engine) applyPolledOrderLocked(ctx context.Context, b broker.Broker, o store.OrderRow, ro *broker.RemoteOrder, now time.Time) error {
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
	changed := status != o.Status || filled != o.FilledQty ||
		!samePtr(o.BrokerOrderID, brokerID) || !samePtr(o.BrokerOrderNo, brokerNo) ||
		!samePtr(o.BrokerOrderDate, brokerDate) || !samePtr(o.BrokerRawStatus, raw) ||
		!samePtr(o.RejectReason, reject)
	if !changed {
		return nil
	}
	ev := eventForOrderStatus(status)
	preserve := false
	if status == contract.OrderUnknown && o.Status == contract.OrderUnknown {
		preserve = true
	}
	fills := e.fillInputsFromTrades(ctx, b, o, ro, status, filled, now)
	var submittedAt *time.Time
	if !ro.OrderTime.IsZero() && o.SubmittedAt == nil {
		v := ro.OrderTime.UTC()
		submittedAt = &v
	}
	var fillQtyPtr *contract.Shares
	if len(fills) == 0 {
		fillQtyPtr = &filled
	}
	return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{
		OrderID: o.OrderID, Now: now, NewStatus: status, FilledQty: fillQtyPtr,
		BrokerOrderID: brokerID, BrokerOrderNo: brokerNo, BrokerOrderDate: brokerDate,
		BrokerRawStatus: raw, RejectReason: reject, SubmittedAt: submittedAt, Fills: fills,
		EventType: ev, PreserveContractStatus: preserve,
	})
}

type cancelAuditPayload struct {
	OrderID      string `json:"order_id"`
	Outcome      string `json:"outcome"`
	RejectReason string `json:"reject_reason,omitempty"`
	ErrorKind    string `json:"error_kind,omitempty"`
}

// cancelOrderOpenLocked records a cancel attempt, calls broker.Cancel, and audits the outcome.
func (e *Engine) cancelOrderOpenLocked(ctx context.Context, b broker.Broker, o store.OrderRow, now time.Time) error {
	ref, ok := orderRef(o)
	if !ok {
		e.log.Warn("cancel order missing broker reference", "order_id", o.OrderID)
		return nil
	}
	changed, err := e.st.RecordCancelAttempt(ctx, o.OrderID, now)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	res, cerr := b.Cancel(ctx, ref)
	var payload []byte
	if cerr != nil {
		payload = auditJSON(cancelAuditPayload{OrderID: string(o.OrderID), Outcome: "error", ErrorKind: string(brokerErrKind(cerr))})
		e.log.Warn("cancel order failed", "order_id", o.OrderID, "error", cerr)
	} else {
		payload = auditJSON(cancelAuditPayload{OrderID: string(o.OrderID), Outcome: string(res.Outcome), RejectReason: res.RejectReason})
		if res.Outcome == broker.CancelRejected {
			e.log.Warn("cancel order rejected", "order_id", o.OrderID, "reject_reason", res.RejectReason)
		} else {
			e.log.Info("cancel order submitted", "order_id", o.OrderID)
		}
	}
	oid := o.OrderID
	aerr := e.st.AppendAudit(ctx, store.AuditInput{OrderID: &oid, Kind: contract.AuditOrderCancelResult, Payload: payload, At: now})
	if cerr != nil {
		if aerr != nil {
			return errors.Join(cerr, aerr)
		}
		return cerr
	}
	return aerr
}

func (e *Engine) maybeTimeoutCancelLocked(ctx context.Context, b broker.Broker, o store.OrderRow, now time.Time, today string) error {
	fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
	if ferr != nil {
		return ferr
	}
	o = fresh
	if o.Status != contract.OrderSubmitted && o.Status != contract.OrderPartiallyFilled {
		return nil
	}
	if o.SubmittedAt == nil {
		return nil
	}
	c, err := e.st.GetContractByID(ctx, o.ContractID)
	if err != nil {
		return err
	}
	if c.Spec.CancelAfterSeconds == nil || *c.Spec.CancelAfterSeconds <= 0 {
		return nil
	}
	if o.TradeDate != today {
		return nil
	}
	elapsed := market.TradeSecondsBetween(*o.SubmittedAt, now, o.TradeDate)
	if elapsed < *c.Spec.CancelAfterSeconds {
		return nil
	}
	if o.CancelLastAttemptAt != nil && now.Sub(*o.CancelLastAttemptAt) < e.cfg.CancelRetryCooldown.D() {
		return nil
	}
	// Retry rule: query current status before re-sending cancel; the poll above already confirmed it is still open.
	return e.cancelOrderOpenLocked(ctx, b, o, now)
}

func brokerErrKind(err error) broker.ErrorKind {
	var be *broker.BrokerError
	if errors.As(err, &be) {
		return be.Kind
	}
	return broker.ErrOther
}

// PollUnknownOnce performs read-only polling for bound unknown orders (never unpauses contract).
func (e *Engine) PollUnknownOnce(ctx context.Context) {
	ctx = e.withHooks(ctx)
	list, err := e.st.ListUnknownOrders(ctx)
	if err != nil {
		e.log.Error("list unknown orders failed", "error", err)
		return
	}
	now := e.clk.Now().UTC()
	for _, o := range list {
		if o.BrokerOrderID == nil || *o.BrokerOrderID == "" {
			continue
		}
		o := o
		withErr := e.acct.WithBroker(ctx, o.AccountKey, func(b broker.Broker) error {
			fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
			if ferr != nil {
				if errors.Is(ferr, store.ErrNotFound) {
					return nil
				}
				return ferr
			}
			if fresh.Status != contract.OrderUnknown || fresh.BrokerOrderID == nil || *fresh.BrokerOrderID == "" {
				return nil
			}
			ref, ok := orderRef(fresh)
			if !ok {
				return nil
			}
			q := broker.OrderQuery{Ref: &ref}
			today := market.BeijingDate(now)
			if fresh.TradeDate != "" && fresh.TradeDate != today {
				if from, perr := market.ParseBeijingDate(fresh.TradeDate); perr == nil {
					to := from
					q.From, q.To = &from, &to
				}
			}
			res, err := b.Orders(ctx, q)
			if err != nil {
				return err
			}
			if !res.Complete {
				return ErrOrderListIncomplete
			}
			ro := findRemoteByOrder(res.Items, fresh)
			if ro == nil || ro.Status == broker.StatusUnknown {
				return nil
			}
			return e.applyPolledOrderLocked(ctx, b, fresh, ro, now)
		})
		if withErr != nil {
			e.log.Warn("poll unknown order failed", "error", withErr, "order_id", o.OrderID)
		}
	}
}

// ClosingReconcileOnce handles 15:00+ and prior-day non-terminal orders.
func (e *Engine) ClosingReconcileOnce(ctx context.Context) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	today := market.BeijingDate(now)
	bt := now.In(market.BeijingLocation())
	minutes := bt.Hour()*60 + bt.Minute()
	afterClose := minutes >= 15*60
	orders, err := e.st.ListOrdersForClosing(ctx, today)
	if err != nil {
		e.log.Error("list closing orders failed", "error", err)
		return
	}
	triggers := map[contract.ContractID]struct{}{}
	for _, o := range orders {
		if o.TradeDate == today && !afterClose {
			continue
		}
		if o.Status == contract.OrderPendingSubmit && o.SubmitStartedAt == nil {
			if _, rerr := e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, now, now); rerr != nil {
				e.log.Warn("closing reclaim pending submit failed", "error", rerr, "order_id", o.OrderID)
			}
			continue
		}
		o := o
		triggerTerminal := false
		withErr := e.acct.WithBroker(ctx, o.AccountKey, func(b broker.Broker) error {
			fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
			if ferr != nil {
				if errors.Is(ferr, store.ErrNotFound) {
					return nil
				}
				return ferr
			}
			if fresh.Status != contract.OrderPendingSubmit && fresh.Status != contract.OrderSubmitted && fresh.Status != contract.OrderPartiallyFilled {
				return nil
			}
			if fresh.Status == contract.OrderPendingSubmit && fresh.SubmitStartedAt == nil {
				return nil
			}
			if fresh.Status == contract.OrderPendingSubmit && fresh.SubmitStartedAt != nil &&
				(fresh.BrokerOrderID == nil || *fresh.BrokerOrderID == "") &&
				(fresh.BrokerOrderNo == nil || *fresh.BrokerOrderNo == "") {
				bound, berr := e.st.BoundBrokerOrderIDs(ctx, fresh.AccountKey)
				if berr != nil {
					return berr
				}
				if err := e.reconcileUnboundOrder(ctx, b, fresh, bound, now); err != nil {
					return err
				}
				if updated, uerr := e.st.GetOrder(ctx, fresh.OrderID); uerr == nil && updated.Status.Terminal() {
					triggerTerminal = true
				}
				return nil
			}
			ref, hasRef := orderRef(fresh)
			q := broker.OrderQuery{Symbol: broker.Symbol(fresh.Symbol)}
			if fresh.TradeDate != today {
				from, err1 := market.ParseBeijingDate(fresh.TradeDate)
				if err1 != nil {
					return nil
				}
				to := from
				q.From, q.To = &from, &to
			}
			if hasRef {
				q.Ref = &ref
			}
			res, err := b.Orders(ctx, q)
			if err != nil {
				return err
			}
			if !res.Complete {
				return ErrOrderListIncomplete
			}
			ro := findRemoteByOrder(res.Items, fresh)
			if ro == nil {
				// Cannot determine: mark unknown and pause active contract.
				return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: fresh.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &fresh.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: false})
			}
			if ro.Status == broker.StatusUnknown {
				return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: fresh.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &fresh.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: fresh.Status == contract.OrderUnknown})
			}
			if err := e.applyPolledOrderLocked(ctx, b, fresh, ro, now); err != nil {
				return err
			}
			if mapBrokerStatus(ro.Status).Terminal() {
				triggerTerminal = true
			}
			return nil
		})
		if withErr != nil {
			e.log.Warn("closing reconcile failed", "error", withErr, "order_id", o.OrderID)
		}
		if triggerTerminal {
			triggers[o.ContractID] = struct{}{}
		}
	}
	e.triggerDequeueContracts(ctx, triggers)
}

func (e *Engine) triggerDequeueContracts(ctx context.Context, triggers map[contract.ContractID]struct{}) {
	if len(triggers) == 0 {
		return
	}
	for contractID := range triggers {
		c, err := e.st.GetContractByID(ctx, contractID)
		if err != nil || c.Status != contract.ContractActive {
			continue
		}
		e.DequeueOnce(ctx, c.CallerID, c.ContractID)
	}
}

var _ = account.BrokerUnavailableError{}

func ptrString(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func samePtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
