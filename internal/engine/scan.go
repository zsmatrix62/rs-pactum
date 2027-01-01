package engine

import (
	"context"
	"errors"
	"sort"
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
		if werr := e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
			_, _, _, unknown, _, err := e.st.ContractCounts(ctx, c.ContractID, today)
			if err != nil || unknown > 0 {
				return nil
			}
			unresolved, uerr := e.st.ContractHasStartedPendingSubmit(ctx, c.ContractID)
			if uerr != nil || unresolved {
				return nil
			}
			transitioned := false
			updated, err := e.st.ControlContract(ctx, c.CallerID, c.ContractID, now, func(cur contract.Contract, unknown int64) (store.ControlDecision, error) {
				transitioned = false
				if cur.Status.Terminal() {
					return store.ControlDecision{Status: cur.Status}, nil
				}
				transitioned = cur.Status != contract.ContractExpired
				return store.ControlDecision{Status: contract.ContractExpired, PausedByUser: false, Event: contract.EventContractExpired}, nil
			})
			if err != nil {
				return err
			}
			if transitioned && updated.Status == contract.ContractExpired {
				if cerr := e.cancelOpenOrdersLocked(ctx, b, updated, now); cerr != nil {
					e.log.Warn("expiry cancel open orders failed", "contract_id", updated.ContractID, "error", cerr)
				}
			}
			return nil
		}); werr != nil {
			e.log.Warn("expiry scan failed", "contract_id", c.ContractID, "error", werr)
		}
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
		if werr := e.acct.WithBroker(ctx, c.Spec.AccountKey, func(b broker.Broker) error {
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
		}); werr != nil {
			e.log.Warn("max_days scan failed", "contract_id", c.ContractID, "error", werr)
		}
	}
	// Converge cancels for orders under terminated/expired contracts.
	e.sweepTerminalCancels(ctx, "")
	// Dispatch queued signals with keyset pagination.
	e.dispatchQueued(ctx)
}

func (e *Engine) sweepTerminalCancels(ctx context.Context, accountFilter contract.AccountKey) {
	now := e.clk.Now().UTC()
	cancelCutoff := now.Add(-e.cfg.CancelRetryCooldown.D())
	orders, err := e.st.ListOrdersForTerminalCancel(ctx, accountFilter, cancelCutoff, 100)
	if err != nil {
		e.log.Warn("list terminal contract orders failed", "error", err)
		return
	}
	if len(orders) == 0 {
		return
	}
	groups := map[contract.AccountKey][]store.OrderRow{}
	for _, o := range orders {
		if o.Status == contract.OrderPendingSubmit && o.SubmitStartedAt == nil {
			// Reclaim unstarted pending orders without requiring a broker session.
			fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
			if ferr != nil {
				if !errors.Is(ferr, store.ErrNotFound) {
					e.log.Warn("terminal sweep get pending order failed", "error", ferr, "order_id", o.OrderID)
				}
				continue
			}
			if fresh.Status == contract.OrderPendingSubmit && fresh.SubmitStartedAt == nil {
				if _, rerr := e.st.ReclaimStuckPendingSubmit(ctx, fresh.OrderID, now, now); rerr != nil {
					e.log.Warn("terminal sweep reclaim failed", "error", rerr, "order_id", fresh.OrderID)
				}
			}
			continue
		}
		groups[o.AccountKey] = append(groups[o.AccountKey], o)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, string(k))
	}
	sort.Strings(keys)
	for _, rawKey := range keys {
		acct := contract.AccountKey(rawKey)
		if accountFilter == "" && e.rootCtx != nil && !e.isRecovered(acct) {
			continue
		}
		acctOrders := groups[acct]
		withErr := e.acct.WithBroker(ctx, acct, func(b broker.Broker) error {
			var errs []error
			for _, o := range acctOrders {
				fresh, ferr := e.st.GetOrder(ctx, o.OrderID)
				if ferr != nil {
					if errors.Is(ferr, store.ErrNotFound) {
						continue
					}
					e.log.Warn("terminal sweep get order failed", "error", ferr, "order_id", o.OrderID)
					errs = append(errs, ferr)
					continue
				}
				if fresh.Status != contract.OrderSubmitted && fresh.Status != contract.OrderPartiallyFilled {
					continue
				}
				c, cerr := e.st.GetContractByID(ctx, fresh.ContractID)
				if cerr != nil {
					e.log.Warn("terminal sweep get contract failed", "error", cerr, "contract_id", fresh.ContractID)
					errs = append(errs, cerr)
					continue
				}
				if c.Status != contract.ContractTerminated && c.Status != contract.ContractExpired {
					continue
				}
				if fresh.CancelLastAttemptAt != nil && now.Sub(*fresh.CancelLastAttemptAt) < e.cfg.CancelRetryCooldown.D() {
					continue
				}
				if cerr := e.cancelOrderOpenLocked(ctx, b, fresh, now); cerr != nil {
					e.log.Warn("terminal sweep cancel failed", "error", cerr, "order_id", fresh.OrderID)
					errs = append(errs, cerr)
				}
			}
			return errors.Join(errs...)
		})
		if withErr != nil {
			e.log.Warn("terminal cancel sweep failed", "account_key", acct, "error", withErr)
		}
	}
}

func (e *Engine) dispatchQueued(ctx context.Context) {
	var afterSeq uint64
	var afterID contract.ContractID
	for {
		page, err := e.st.ListQueuedContractRefs(ctx, afterSeq, afterID, 100)
		if err != nil {
			e.log.Error("list queued contracts failed", "error", err)
			return
		}
		if len(page) == 0 {
			return
		}
		for _, ref := range page {
			c, err := e.st.GetContractByID(ctx, ref.ContractID)
			if err != nil || c.Status != contract.ContractActive {
				continue
			}
			e.DequeueOnce(ctx, c.CallerID, c.ContractID)
		}
		last := page[len(page)-1]
		afterSeq, afterID = last.QueueSeq, last.ContractID
	}
}

func (e *Engine) dispatchQueuedForAccount(ctx context.Context, key contract.AccountKey, allowUnrecovered bool) {
	var afterSeq uint64
	var afterID contract.ContractID
	for {
		page, err := e.st.ListQueuedContractRefs(ctx, afterSeq, afterID, 100)
		if err != nil {
			e.log.Warn("list queued contracts for account failed", "error", err, "account_key", key)
			return
		}
		if len(page) == 0 {
			return
		}
		for _, ref := range page {
			c, err := e.st.GetContractByID(ctx, ref.ContractID)
			if err != nil || c.Status != contract.ContractActive || c.Spec.AccountKey != key {
				continue
			}
			e.dequeueOnce(ctx, c.CallerID, c.ContractID, allowUnrecovered)
		}
		last := page[len(page)-1]
		afterSeq, afterID = last.QueueSeq, last.ContractID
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
