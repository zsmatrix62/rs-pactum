package engine

import (
	"context"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

// ScanOnce runs periodic maintenance: expired queues, stuck pending submits, expiry, max_days, and queue dispatch.
func (e *Engine) ScanOnce(ctx context.Context) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	today := market.BeijingDate(now)
	if _, err := e.st.DropExpiredQueued(ctx, now, 100); err != nil {
		e.log.Error("drop expired queued signals failed", "error", err)
	}
	cutoff := now.Add(-e.cfg.PendingSubmitTimeout.D())
	stuck, err := e.st.ListStuckPendingSubmits(ctx, cutoff)
	if err != nil {
		e.log.Error("list stuck pending submits failed", "error", err)
	}
	for _, o := range stuck {
		if _, err := e.st.ReclaimStuckPendingSubmit(ctx, o.OrderID, cutoff, now); err != nil {
			e.log.Warn("reclaim stuck pending submit failed", "error", err, "order_id", o.OrderID)
		}
	}
	started, serr := e.st.ListStartedPendingSubmits(ctx, now.Add(-e.cfg.SubmitTimeout.D()))
	if serr != nil {
		e.log.Error("list started pending submits failed", "error", serr)
	}
	for _, o := range started {
		o := o
		err := e.acct.WithBroker(ctx, o.AccountKey, func(b broker.Broker) error {
			fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
			if ferr != nil {
				return ferr
			}
			if fresh.Status != contract.OrderPendingSubmit || fresh.SubmitStartedAt == nil {
				return nil
			}
			bound, berr := e.st.BoundBrokerOrderIDs(ctx, o.AccountKey)
			if berr != nil {
				return berr
			}
			return e.reconcileUnboundOrder(ctx, b, fresh, bound, now)
		})
		if err != nil {
			e.log.Warn("reconcile started pending submit failed", "error", err, "order_id", o.OrderID)
		}
	}
	// Contract expiry (skip when unknown orders exist).
	due, err := e.st.ListContractsDue(ctx, now)
	if err != nil {
		e.log.Error("list due contracts failed", "error", err)
	}
	for _, c := range due {
		c := c
		if !e.isRecovered(c.Spec.AccountKey) {
			continue
		}
		_ = e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
			_, _, _, unknown, _, err := e.st.ContractCounts(ctx, c.ContractID, today)
			if err != nil || unknown > 0 {
				return nil
			}
			unresolved, uerr := e.st.ContractHasStartedPendingSubmit(ctx, c.ContractID)
			if uerr != nil || unresolved {
				return nil
			}
			updated, err := e.st.ControlContract(ctx, c.CallerID, c.ContractID, now, func(cur contract.Contract, unknown int64) (store.ControlDecision, error) {
				if cur.Status.Terminal() {
					return store.ControlDecision{Status: cur.Status}, nil
				}
				return store.ControlDecision{Status: contract.ContractExpired, PausedByUser: false, Event: contract.EventContractExpired}, nil
			})
			if err == nil {
				_ = e.cancelOpenOrdersLocked(ctx, b, updated, now)
			}
			return nil
		})
	}
	// max_days settlement.
	maxContracts, err := e.st.ListContractsForMaxDays(ctx, today)
	if err != nil {
		e.log.Error("list max_days contracts failed", "error", err)
	}
	for _, c := range maxContracts {
		if c.Spec.Params.MaxDays == nil {
			continue
		}
		if !e.isRecovered(c.Spec.AccountKey) {
			continue
		}
		_, _, _, _, days, err := e.st.ContractCounts(ctx, c.ContractID, today)
		if err != nil {
			continue
		}
		if days < *c.Spec.Params.MaxDays {
			continue
		}
		lastTrade, err := e.st.LastOrderTradeDate(ctx, c.ContractID)
		if err != nil || lastTrade == "" {
			continue
		}
		if !maxDaysEnded(lastTrade, today, now) {
			continue
		}
		c := c
		_ = e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
			_, _, _, unknown, _, err := e.st.ContractCounts(ctx, c.ContractID, today)
			if err != nil || unknown > 0 {
				return nil
			}
			unresolved, uerr := e.st.ContractHasStartedPendingSubmit(ctx, c.ContractID)
			if uerr != nil || unresolved {
				return nil
			}
			_, err = e.st.ControlContract(ctx, c.CallerID, c.ContractID, now, func(cur contract.Contract, unk int64) (store.ControlDecision, error) {
				if cur.Status.Terminal() {
					return store.ControlDecision{Status: cur.Status}, nil
				}
				return store.ControlDecision{Status: contract.ContractCompleted, PausedByUser: false, Event: contract.EventContractCompleted}, nil
			})
			return err
		})
	}
	// Dispatch queued signals.
	queued, err := e.st.ListQueuedContractIDs(ctx, 100)
	if err != nil {
		e.log.Error("list queued contracts failed", "error", err)
	}
	for _, id := range queued {
		c, err := e.st.GetContractByID(ctx, id)
		if err != nil || c.Status != contract.ContractActive {
			continue
		}
		e.DequeueOnce(ctx, c.CallerID, c.ContractID)
	}
}

func maxDaysEnded(lastTrade, today string, now time.Time) bool {
	if lastTrade == "" {
		return false
	}
	if lastTrade < today {
		return true
	}
	if lastTrade > today {
		return false
	}
	bt := now.In(market.BeijingLocation())
	return bt.Hour()*60+bt.Minute() >= 15*60
}
