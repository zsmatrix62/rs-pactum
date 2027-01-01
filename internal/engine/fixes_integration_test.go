package engine_test

import (
	"context"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
)

func TestTerminalCancelSweepRetriesAfterCooldown(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-sweep", contract.ContractRepeatBuy, contract.Params{MaxCount: 5})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_sweep_1", ShortID: "sweep_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-sw", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	e.bf.EnqueueCancel(brokerfake.CancelResp{Err: &broker.BrokerError{Kind: broker.ErrTransport}})
	if term, err := e.eng.TerminateContract(ctx, e.caller, c.ContractID); err != nil || term.Status != contract.ContractTerminated {
		t.Fatalf("terminate: %+v %v", term, err)
	}
	if n := len(e.bf.CallsOf(brokerfake.MethodCancel)); n != 1 {
		t.Fatalf("expected initial cancel attempt, got %d", n)
	}
	e.clk.Advance(31 * time.Second)
	e.bf.EnqueueCancel(brokerfake.CancelResp{Result: broker.CancelResult{Outcome: broker.CancelSubmitted}})
	e.eng.ScanOnce(ctx)
	if n := len(e.bf.CallsOf(brokerfake.MethodCancel)); n != 2 {
		t.Fatalf("expected sweep retry, got %d cancel calls", n)
	}
}

func TestAccountReadyNoOrdersFastPath(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	loginsBefore := len(e.bf.CallsOf(brokerfake.MethodLogin))
	if err := e.eng.AccountReady(ctx, e.acc); err != nil {
		t.Fatal(err)
	}
	if !e.eng.WaitRecoveredForTest(e.acc, time.Second) {
		t.Fatal("account should be marked recovered")
	}
	if got := len(e.bf.CallsOf(brokerfake.MethodLogin)); got != loginsBefore {
		t.Fatalf("no-order AccountReady should not login: %d -> %d", loginsBefore, got)
	}
}

func TestPollOrdersSessionExpiredRelogins(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-poll-relogin", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_pr_1", ShortID: "pr_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-pr", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	loginsBefore := len(e.bf.CallsOf(brokerfake.MethodLogin))
	e.clk.Advance(2 * time.Second)
	price := broker.PriceCents(165000)
	e.bf.EnqueueOrders(brokerfake.OrdersResp{Err: &broker.BrokerError{Kind: broker.ErrSessionExpired}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
		Ref: broker.OrderRef{ID: "20261231_pr_1", ShortID: "pr_1", Date: "20261231"}, Symbol: "600519.SH", Side: broker.SideBuy,
		Qty: 100, FilledQty: 100, LimitPriceCents: &price, Status: broker.StatusFilled, RawStatus: "filled", OrderTime: now,
	}}}})
	e.eng.PollOrdersOnce(ctx)
	if got := len(e.bf.CallsOf(brokerfake.MethodLogin)); got != loginsBefore+1 {
		t.Fatalf("expected one relogin, got %d -> %d", loginsBefore, got)
	}
	orders, _ := e.st.ListOrders(ctx, e.caller, c.ContractID)
	if len(orders) != 1 || orders[0].Status != contract.OrderFilled {
		t.Fatalf("order after poll relogin: %+v", orders)
	}
}

func TestPollOrdersIncompleteStillCancelsTimeout(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	cancelAfter := int64(1)
	spec := contract.Spec{
		ClientContractID: "ct-poll-incomplete", Type: contract.ContractBuy, TypeVersion: 1, AccountKey: e.acc,
		Symbol: "600519.SH", Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:  contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 165000},
		Params: contract.Params{}, ValidUntil: now.Add(5 * time.Hour).UTC(), CancelAfterSeconds: &cancelAfter,
	}
	created, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	c := created.Contract
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_pi_1", ShortID: "pi_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-pi", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	e.clk.Advance(5 * time.Second)
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: false}})
	e.bf.EnqueueCancel(brokerfake.CancelResp{Result: broker.CancelResult{Outcome: broker.CancelSubmitted}})
	e.eng.PollOrdersOnce(ctx)
	if n := len(e.bf.CallsOf(brokerfake.MethodCancel)); n != 1 {
		t.Fatalf("expected timeout cancel despite incomplete list, got %d", n)
	}
}

func TestPollOrdersSkipsOutsideSession(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-poll-off", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_po_1", ShortID: "po_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-po", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	ordersBefore := len(e.bf.CallsOf(brokerfake.MethodOrders))
	e.clk.Set(time.Date(2026, 12, 31, 15, 1, 0, 0, market.BeijingLocation()))
	e.eng.PollOrdersOnce(ctx)
	if got := len(e.bf.CallsOf(brokerfake.MethodOrders)); got != ordersBefore {
		t.Fatalf("off-session poll must not call broker: %d -> %d", ordersBefore, got)
	}
}

func TestCreateContractReplayAfterValidUntil(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	spec := contract.Spec{
		ClientContractID: "ct-replay-expired", Type: contract.ContractBuy, TypeVersion: 1, AccountKey: e.acc,
		Symbol: "600519.SH", Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:  contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 165000},
		Params: contract.Params{}, ValidUntil: now.Add(time.Hour).UTC(),
	}
	first, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil || !first.Created {
		t.Fatalf("create: %+v %v", first, err)
	}
	e.clk.Advance(2 * time.Hour)
	replay, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil || replay.Created || replay.Contract.ContractID != first.Contract.ContractID {
		t.Fatalf("replay after valid_until: %+v %v", replay, err)
	}
}

func TestSendSignalBrokerRateLimitReturnsRejectedReceipt(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-signal-ratelimit", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{Err: &broker.BrokerError{Kind: broker.ErrRateLimited, RetryAfter: time.Second}})
	sig := contract.SignalInput{SignalID: "s-rl", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig)
	if err != nil {
		t.Fatalf("rate-limited signal should return a receipt, got error: %v", err)
	}
	if r.Result != contract.SignalRejected || r.ReasonCode == nil || *r.ReasonCode != contract.ReasonBrokerUnavailable {
		t.Fatalf("unexpected receipt: %+v", r)
	}
}

func TestClosingReconcileClaimsUnboundStartedPending(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-closing-claim", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_cc_1", ShortID: "cc_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-cc", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	started := now.Add(-2 * time.Second).UTC()
	if _, err := e.st.DB().ExecContext(ctx, `UPDATE pctm_orders SET status='pending_submit', broker_order_id=NULL, broker_order_no=NULL, broker_order_date=NULL, submit_started_at=?, submit_ended_at=NULL, submitted_at=NULL, reject_reason=NULL WHERE contract_id=?`, started, c.ContractID); err != nil {
		t.Fatal(err)
	}
	e.clk.Set(time.Date(2026, 12, 31, 15, 1, 0, 0, market.BeijingLocation()))
	price := broker.PriceCents(165000)
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
		Ref: broker.OrderRef{ID: "20261231_cc_1", ShortID: "cc_1", Date: "20261231"}, Symbol: "600519.SH", Side: broker.SideBuy,
		Qty: 100, LimitPriceCents: &price, Status: broker.StatusSubmitted, RawStatus: "reported", OrderTime: started,
	}}}})
	e.eng.ClosingReconcileOnce(ctx)
	orders, err := e.st.ListOrders(ctx, e.caller, c.ContractID)
	if err != nil || len(orders) != 1 || orders[0].Status != contract.OrderSubmitted || orders[0].BrokerOrderID == nil || *orders[0].BrokerOrderID != "20261231_cc_1" {
		t.Fatalf("claimed order: %+v err=%v", orders, err)
	}
}
