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

type orderGroupKey struct {
	account contract.AccountKey
	symbol  contract.Symbol
}

// PollOrdersOnce polls submitted/partially_filled orders, advances fills and sends timeout cancels.
func (e *Engine) PollOrdersOnce(ctx context.Context) {
	due, err := e.st.ListDueOrders(ctx)
	if err != nil {
		e.log.Error("list due orders failed", "error", err)
		return
	}
	groups := map[orderGroupKey][]store.OrderRow{}
	for _, o := range due {
		k := orderGroupKey{account: o.AccountKey, symbol: o.Symbol}
		groups[k] = append(groups[k], o)
	}
	now := e.clk.Now().UTC()
	today := market.BeijingDate(now)
	for k, orders := range groups {
		orders := orders
		_ = e.acct.WithBroker(ctx, k.account, func(b broker.Broker) error {
			list, err := b.Orders(ctx, broker.OrderQuery{Symbol: broker.Symbol(k.symbol), OpenOnly: true})
			if err != nil || !list.Complete {
				return nil
			}
			for _, o := range orders {
				ro := findRemoteByOrder(list.Items, o)
				if ro != nil {
					if err := e.applyPolledOrderLocked(ctx, b, o, ro, now); err != nil {
						e.log.Warn("apply polled order failed", "error", err, "order_id", o.OrderID)
					}
				}
			}
			// Timeout cancels after polling (only in continuous session).
			if market.IsTradingSession(now) {
				for _, o := range orders {
					if err := e.maybeTimeoutCancelLocked(ctx, b, o, now, today); err != nil {
						e.log.Warn("cancel_after_seconds failed", "error", err, "order_id", o.OrderID)
					}
				}
			}
			return nil
		})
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
			if items[i].Ref.ShortID == *o.BrokerOrderNo && (o.BrokerOrderDate == nil || items[i].Ref.Date == *o.BrokerOrderDate || normalizeDate(items[i].Ref.Date) == *o.BrokerOrderDate) {
				return &items[i]
			}
		}
	}
	return nil
}

func (e *Engine) applyPolledOrderLocked(ctx context.Context, b broker.Broker, o store.OrderRow, ro *broker.RemoteOrder, now time.Time) error {
	status := mapBrokerStatus(ro.Status)
	filled := contract.Shares(ro.FilledQty)
	if status == contract.OrderFilled && filled == 0 {
		filled = o.Qty
	}
	changed := status != o.Status || filled != o.FilledQty
	if !changed {
		return nil
	}
	ev := eventForOrderStatus(status)
	preserve := false
	if status == contract.OrderUnknown && o.Status == contract.OrderUnknown {
		preserve = true
	}
	var fills []store.FillInput
	if b.Capabilities().OrderReportsComplete && ro.Ref.ID != "" && (status == contract.OrderPartiallyFilled || status == contract.OrderFilled || filled > o.FilledQty) {
		ref := ro.Ref
		tl, terr := b.Trades(ctx, broker.TradeQuery{Ref: &ref, Symbol: broker.Symbol(o.Symbol)})
		if terr == nil && tl.Complete {
			for _, f := range tl.Items {
				if f.TradeID == "" {
					continue
				}
				fills = append(fills, store.FillInput{OrderID: o.OrderID, BrokerOrderID: ro.Ref.ID, TradeID: f.TradeID, Qty: contract.Shares(f.Qty), PriceCents: contract.PriceCents(f.PriceCents), TradedAt: f.TradedAt})
			}
		}
	}
	var brokerID, brokerNo, brokerDate, raw, reject *string
	if ro.Ref.ID != "" {
		v := ro.Ref.ID
		brokerID = &v
	}
	if ro.Ref.ShortID != "" {
		v := ro.Ref.ShortID
		brokerNo = &v
	}
	if ro.Ref.Date != "" {
		v := normalizeDate(ro.Ref.Date)
		brokerDate = &v
	}
	if ro.RawStatus != "" {
		v := ro.RawStatus
		raw = &v
	}
	if ro.RejectReason != "" {
		v := ro.RejectReason
		reject = &v
	}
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

func (e *Engine) maybeTimeoutCancelLocked(ctx context.Context, b broker.Broker, o store.OrderRow, now time.Time, today string) error {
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
	ref, ok := orderRef(o)
	if !ok {
		return nil
	}
	changed, err := e.st.RecordCancelAttempt(ctx, o.OrderID, now)
	if err != nil || !changed {
		return err
	}
	res, err := b.Cancel(ctx, ref)
	payload := auditJSON(struct {
		OrderID      string `json:"order_id"`
		Outcome      string `json:"outcome"`
		RejectReason string `json:"reject_reason,omitempty"`
		ErrorKind    string `json:"error_kind,omitempty"`
	}{OrderID: string(o.OrderID)})
	if err != nil {
		payload = auditJSON(struct {
			OrderID   string `json:"order_id"`
			Outcome   string `json:"outcome"`
			ErrorKind string `json:"error_kind"`
		}{OrderID: string(o.OrderID), Outcome: "error", ErrorKind: string(brokerErrKind(err))})
	} else {
		payload = auditJSON(struct {
			OrderID      string `json:"order_id"`
			Outcome      string `json:"outcome"`
			RejectReason string `json:"reject_reason,omitempty"`
		}{OrderID: string(o.OrderID), Outcome: string(res.Outcome), RejectReason: res.RejectReason})
	}
	_ = e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: o.Status, FilledQty: &o.FilledQty, EventType: "", AuditPayload: payload, PreserveContractStatus: true})
	return nil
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
		_ = e.acct.WithBroker(ctx, o.AccountKey, func(b broker.Broker) error {
			ref, ok := orderRef(o)
			if !ok {
				return nil
			}
			res, err := b.Orders(ctx, broker.OrderQuery{Ref: &ref})
			if err != nil || !res.Complete {
				return nil
			}
			ro := findRemoteByOrder(res.Items, o)
			if ro == nil || ro.Status == broker.StatusUnknown {
				return nil
			}
			_ = e.applyPolledOrderLocked(ctx, b, o, ro, now)
			return nil
		})
	}
}

// ClosingReconcileOnce handles 15:00+ and prior-day non-terminal orders.
func (e *Engine) ClosingReconcileOnce(ctx context.Context) {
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
	for _, o := range orders {
		if o.TradeDate == today && !afterClose {
			continue
		}
		if o.Status == contract.OrderPendingSubmit && o.SubmitStartedAt == nil {
			_, _ = e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, now.Add(24*time.Hour), now)
			continue
		}
		o := o
		_ = e.acct.WithBroker(ctx, o.AccountKey, func(b broker.Broker) error {
			ref, hasRef := orderRef(o)
			q := broker.OrderQuery{Symbol: broker.Symbol(o.Symbol)}
			if o.TradeDate != today {
				from, err1 := market.ParseBeijingDate(o.TradeDate)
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
			if err != nil || !res.Complete {
				return nil
			}
			ro := findRemoteByOrder(res.Items, o)
			if ro == nil {
				// Cannot determine: mark unknown and pause active contract.
				return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &o.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: false})
			}
			if ro.Status == broker.StatusUnknown {
				return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &o.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: o.Status == contract.OrderUnknown})
			}
			return e.applyPolledOrderLocked(ctx, b, o, ro, now)
		})
	}
}

var _ = account.BrokerUnavailableError{}
