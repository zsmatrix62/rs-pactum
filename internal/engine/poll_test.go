package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func TestPollOrdersAppliesTerminalFilledStatus(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-poll-filled", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_fill_1", ShortID: "fill_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-fill", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	limit := contract.PriceCents(165000)
	_ = limit
	e.clk.Advance(2 * time.Second)
	price := broker.PriceCents(165000)
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
		Ref:    broker.OrderRef{ID: "20261231_fill_1", ShortID: "fill_1", Date: "20261231", Symbol: "600519.SH"},
		Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, FilledQty: 100,
		LimitPriceCents: &price, AvgPriceCents: &price, Status: broker.StatusFilled, RawStatus: "已成", OrderTime: now,
	}}}})
	e.eng.PollOrdersOnce(ctx)
	orders, err := e.st.ListOrders(ctx, e.caller, c.ContractID)
	if err != nil || len(orders) != 1 || orders[0].Status != contract.OrderFilled || orders[0].FilledQty != 100 {
		t.Fatalf("orders after poll: %+v err=%v", orders, err)
	}
	lower := contract.Shares(50)
	if err := e.st.ApplyOrderUpdate(ctx, store.OrderUpdateInput{OrderID: orders[0].OrderID, Now: now, NewStatus: contract.OrderSubmitted, FilledQty: &lower}); !errors.Is(err, store.ErrStaleTransition) {
		t.Fatalf("terminal regression must be rejected, got %v", err)
	}
}

func TestSignalRejectsNonTradingDay(t *testing.T) {
	sat := time.Date(2027, 1, 2, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, sat)
	ctx := context.Background()
	friday := time.Date(2027, 1, 1, 0, 0, 0, 0, market.BeijingLocation())
	monday := time.Date(2027, 1, 4, 0, 0, 0, 0, market.BeijingLocation())
	e.mf.SetCalendar([]time.Time{friday, monday}, nil)
	if err := e.eng.RefreshCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	c := e.contract(t, "ct-weekend", contract.ContractBuy, contract.Params{})
	sig := contract.SignalInput{SignalID: "s-weekend", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: sat}
	r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig)
	if err != nil || r.Result != contract.SignalRejected || r.ReasonCode == nil || *r.ReasonCode != contract.ReasonNonTradingTime {
		t.Fatalf("weekend signal: %+v %v", r, err)
	}
}
