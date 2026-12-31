package engine

import (
	"context"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func (e *Engine) recoverAccount(ctx context.Context, key contract.AccountKey) bool {
	state, err := e.acct.AutoLogin(ctx, key)
	if err != nil {
		e.log.Warn("startup account login failed", "account_key", key, "error", err)
		return false
	}
	if state.Status != broker.SessionOnline {
		return false
	}
	if err := e.reconcileAccountStartup(ctx, key); err != nil {
		e.log.Warn("startup reconcile failed", "account_key", key, "error", err)
		return false
	}
	e.markRecovered(key)
	return true
}

func (e *Engine) reconcileAccountStartup(ctx context.Context, key contract.AccountKey) error {
	ctx = e.withHooks(ctx)
	orders, err := e.st.ListNonTerminalOrdersByAccount(ctx, key)
	if err != nil {
		return err
	}
	if len(orders) == 0 {
		return nil
	}
	now := e.clk.Now().UTC()
	return e.acct.WithBroker(ctx, key, func(b broker.Broker) error {
		for _, snap := range orders {
			o, ferr := e.st.GetOrder(ctx, snap.OrderID)
			if ferr != nil {
				return ferr
			}
			if o.Status.Terminal() {
				continue
			}
			if o.Status == contract.OrderPendingSubmit && o.SubmitStartedAt == nil {
				_, _ = e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, now.Add(24*time.Hour), now)
				continue
			}
			if o.BrokerOrderID != nil && *o.BrokerOrderID != "" {
				if err := e.reconcileBoundOrder(ctx, b, o, now); err != nil {
					e.log.Warn("reconcile bound order failed", "error", err, "order_id", o.OrderID)
				}
				continue
			}
			if o.SubmitStartedAt == nil && o.Status != contract.OrderUnknown {
				continue
			}
			bound, berr := e.st.BoundBrokerOrderIDs(ctx, key)
			if berr != nil {
				return berr
			}
			if err := e.reconcileUnboundOrder(ctx, b, o, bound, now); err != nil {
				e.log.Warn("reconcile unbound order failed", "error", err, "order_id", o.OrderID)
			}
		}
		return nil
	})
}

func (e *Engine) reconcileBoundOrder(ctx context.Context, b broker.Broker, o store.OrderRow, now time.Time) error {
	ref, ok := orderRef(o)
	if !ok {
		return nil
	}
	q := broker.OrderQuery{Ref: &ref, Symbol: broker.Symbol(o.Symbol)}
	// Add trade-date window for old orders so EMTL can use history; Miaoxiang returns Unsupported for range.
	today := market.BeijingDate(now)
	if o.TradeDate != "" && o.TradeDate != today {
		from, err := market.ParseBeijingDate(o.TradeDate)
		if err == nil {
			to := from
			q.From, q.To = &from, &to
		}
	}
	list, err := b.Orders(ctx, q)
	if err != nil {
		return nil // keep existing state; retry later
	}
	if !list.Complete {
		return nil
	}
	ro := findRemoteOrder(list.Items, *o.BrokerOrderID, o)
	if ro == nil {
		if o.Status == contract.OrderUnknown {
			return nil
		}
		return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &o.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: o.Status == contract.OrderUnknown})
	}
	if ro.Status == broker.StatusUnknown {
		return nil
	}
	return e.applyPolledOrderLocked(ctx, b, o, ro, now)
}

func (e *Engine) reconcileUnboundOrder(ctx context.Context, b broker.Broker, o store.OrderRow, bound map[string]struct{}, now time.Time) error {
	side := broker.SideBuy
	if o.Side == contract.DirectionSell {
		side = broker.SideSell
	}
	q := broker.OrderQuery{Symbol: broker.Symbol(o.Symbol)}
	today := market.BeijingDate(now)
	if o.TradeDate != "" && o.TradeDate != today {
		from, err := market.ParseBeijingDate(o.TradeDate)
		if err == nil {
			to := from
			q.From, q.To = &from, &to
		}
	}
	list, err := b.Orders(ctx, q)
	if err != nil || !list.Complete {
		return nil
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
	var cands []broker.RemoteOrder
	for _, ro := range list.Items {
		if string(ro.Symbol) != string(o.Symbol) || string(ro.Side) != string(side) || int64(ro.Qty) != int64(o.Qty) {
			continue
		}
		if ro.LimitPriceCents == nil || int64(*ro.LimitPriceCents) != int64(o.LimitPriceCents) {
			continue
		}
		if !start.IsZero() && ro.OrderTime.Before(start) {
			continue
		}
		if ro.OrderTime.After(end.Add(5 * time.Second)) {
			continue
		}
		if _, used := bound[string(ro.Ref.ID)]; used {
			continue
		}
		cands = append(cands, ro)
	}
	if len(cands) > 1 {
		e.auditUnknownCandidates(ctx, o, cands, now)
	}
	if len(cands) == 1 {
		ro := cands[0]
		if ro.Status == broker.StatusUnknown {
			bid := ro.Ref.ID
			return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &o.FilledQty, BrokerOrderID: &bid, EventType: contract.EventOrderUnknown, PreserveContractStatus: o.Status == contract.OrderUnknown})
		}
		return e.applyRemoteOrderLocked(ctx, "", contract.Contract{}, o, &ro, o.Status == contract.OrderUnknown, now)
	}
	if o.Status != contract.OrderUnknown {
		return e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: o.OrderID, Now: now, NewStatus: contract.OrderUnknown, FilledQty: &o.FilledQty, EventType: contract.EventOrderUnknown, PreserveContractStatus: false})
	}
	return nil
}
