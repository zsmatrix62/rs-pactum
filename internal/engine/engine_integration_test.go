package engine_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func keyringForTest(t *testing.T, id string) *account.Keyring {
	t.Helper()
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), id)
	if err := os.WriteFile(p, []byte(id+"="+base64.StdEncoding.EncodeToString(k[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := account.ReadKeyFile(p, "PACTUM_MASTER_KEY_", "dev", id)
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

type env struct {
	st     *store.Store
	bf     *brokerfake.Fake
	mf     *marketfake.Fake
	clk    *clock.Fake
	acct   *account.Service
	eng    *engine.Engine
	caller contract.CallerID
	acc    contract.AccountKey
}

func newEnv(t *testing.T, now time.Time) *env {
	t.Helper()
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	clk := clock.NewFake(now)
	enc := keyringForTest(t, "enc_v1")
	fp := keyringForTest(t, "fp_v1")
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true})
	factory := func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }
	acct := account.NewService(st, enc, fp, clk, factory, account.Limits{LoginFailThreshold: 5, LoginHardLimit: 20, CooldownBase: time.Minute, CooldownMax: 15 * time.Minute})
	mf := marketfake.New()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, market.BeijingLocation())
	mf.SetCalendar([]time.Time{day, day.AddDate(0, 0, 1)}, nil)
	off := false
	mf.SetInfo(market.SecurityInfo{Symbol: "600519.SH", Board: market.BoardMain, TickCents: 1, PreCloseCents: 160000})
	mf.SetQuote(market.Quote{Symbol: "600519.SH", TradeDate: market.BeijingDate(now), Last: 165000, Ask1: 165100, Bid1: 164900, Suspended: &off, ObservedAt: now})
	cfg := config.Default()
	eng := engine.New(st, acct, mf, mf, clk, cfg.Engine, nil)
	if err := eng.RefreshCalendar(context.Background()); err != nil {
		t.Fatal(err)
	}
	caller := contract.CallerID("clr_eng")
	if err := st.CreateCaller(context.Background(), caller, [32]byte{1}, now); err != nil {
		t.Fatal(err)
	}
	cred := broker.Credential{Username: "u", Password: "p"}
	row, _, err := acct.CreateOrReopen(context.Background(), caller, contract.BrokerEMTL, "acct-1", cred, now)
	if err != nil {
		t.Fatal(err)
	}
	return &env{st: st, bf: bf, mf: mf, clk: clk, acct: acct, eng: eng, caller: caller, acc: row.AccountKey}
}

func (e *env) contract(t *testing.T, clientID string, typ contract.ContractType, params contract.Params) contract.Contract {
	t.Helper()
	spec := contract.Spec{
		ClientContractID: contract.ClientContractID(clientID), Type: typ, TypeVersion: 1, AccountKey: e.acc, Symbol: "600519.SH",
		Quantity:   contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:      contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 165000},
		Params:     params,
		ValidUntil: e.clk.Now().UTC().Add(5 * time.Hour),
	}
	if typ.IsRepeat() {
		spec.Params.InflightPolicy = contract.InflightQueue
	}
	res, err := e.eng.CreateContract(context.Background(), e.caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	return res.Contract
}

func TestRepeatQueueAndPollFills(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	max := int64(2)
	contractRow := e.contract(t, "ct-repeat", contract.ContractRepeatBuy, contract.Params{MaxCount: 2, DailyMaxCount: &max})
	// Signal 1 validation: snapshot + empty open orders + submit.
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_1", ShortID: "1", Date: "20261231"}}})
	sig1 := contract.SignalInput{SignalID: "s1", ContractID: contractRow.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r1, err := e.eng.SendSignal(ctx, e.caller, contractRow.ContractID, sig1)
	if err != nil || r1.Result != contract.SignalAccepted {
		t.Fatalf("signal1: %+v %v", r1, err)
	}
	// Signal 2 should queue while order 1 is inflight; must not call broker.
	sig2 := contract.SignalInput{SignalID: "s2", ContractID: contractRow.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r2, err := e.eng.SendSignal(ctx, e.caller, contractRow.ContractID, sig2)
	if err != nil || r2.Result != contract.SignalQueued {
		t.Fatalf("signal2: %+v %v", r2, err)
	}
	// Poll order 1 as filled.
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
		Ref: broker.OrderRef{ID: "20261231_1", ShortID: "1", Date: "20261231"}, Symbol: "600519.SH", Side: broker.SideBuy,
		Qty: 100, FilledQty: 100, Status: broker.StatusFilled, RawStatus: "已成", OrderTime: now,
	}}}})
	e.bf.EnqueueTrades(brokerfake.TradesResp{List: broker.TradeList{Complete: true, Items: []broker.RemoteFill{{
		Ref: broker.OrderRef{ID: "20261231_1", ShortID: "1", Date: "20261231", Symbol: "600519.SH"}, TradeID: "T1", Qty: 100, PriceCents: 165000, TradedAt: now,
	}}}})
	e.eng.PollOrdersOnce(ctx)
	orders, err := e.st.ListOrders(ctx, e.caller, contractRow.ContractID)
	if err != nil || len(orders) != 1 || orders[0].Status != contract.OrderFilled {
		t.Fatalf("order1 after poll: %+v %v", orders, err)
	}
	// Queue head should execute now: snapshot + open orders + submit ref 2.
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_2", ShortID: "2", Date: "20261231"}}})
	e.eng.DequeueOnce(ctx, e.caller, contractRow.ContractID)
	orders, _ = e.st.ListOrders(ctx, e.caller, contractRow.ContractID)
	if len(orders) != 2 {
		t.Fatalf("expected 2 orders, got %d", len(orders))
	}
	c, err := e.st.GetContract(ctx, e.caller, contractRow.ContractID)
	if err != nil || c.Status != contract.ContractCompleted {
		t.Fatalf("contract should complete after max_count: %+v %v", c, err)
	}
}

func TestSignalRejectAndControls(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-base", contract.ContractBuy, contract.Params{})
	// Non-trading time rejection.
	e.clk.Set(time.Date(2026, 12, 31, 14, 58, 0, 0, market.BeijingLocation()))
	sig := contract.SignalInput{SignalID: "s-non", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig)
	if err != nil || r.Result != contract.SignalRejected || r.ReasonCode == nil || *r.ReasonCode != contract.ReasonNonTradingTime {
		t.Fatalf("non-trading reject: %+v %v", r, err)
	}
	// Wrong direction reject.
	e.clk.Set(now)
	sigBad := contract.SignalInput{SignalID: "s-dir", ContractID: c.ContractID, Kind: contract.SignalSell, OccurredAt: now}
	r, err = e.eng.SendSignal(ctx, e.caller, c.ContractID, sigBad)
	if err != nil || r.Result != contract.SignalRejected || *r.ReasonCode != contract.ReasonDirectionMismatch {
		t.Fatalf("direction reject: %+v %v", r, err)
	}
	// Pause / resume / terminate.
	paused, err := e.eng.PauseContract(ctx, e.caller, c.ContractID)
	if err != nil || paused.Status != contract.ContractPaused || paused.PauseReason() != "user" {
		t.Fatalf("pause: %+v %v", paused, err)
	}
	resumed, err := e.eng.ResumeContract(ctx, e.caller, c.ContractID)
	if err != nil || resumed.Status != contract.ContractActive {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	term, err := e.eng.TerminateContract(ctx, e.caller, c.ContractID)
	if err != nil || term.Status != contract.ContractTerminated {
		t.Fatalf("terminate: %+v %v", term, err)
	}
	if _, err := e.eng.PauseContract(ctx, e.caller, c.ContractID); !errors.Is(err, store.ErrInvalidContractState) {
		t.Fatalf("expected invalid state for pause terminal, got %v", err)
	}
}

func TestSubmitUnknownPausesContract(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-unknown", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Err: &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: true}})
	sig := contract.SignalInput{SignalID: "s-unk", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig)
	if err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	orders, _ := e.st.ListOrders(ctx, e.caller, c.ContractID)
	if len(orders) != 1 || orders[0].Status != contract.OrderUnknown {
		t.Fatalf("expected unknown order: %+v", orders)
	}
	got, _ := e.st.GetContract(ctx, e.caller, c.ContractID)
	if got.Status != contract.ContractPaused || got.PauseReason() != "unknown" {
		t.Fatalf("contract should pause unknown: %+v reason=%s", got, got.PauseReason())
	}
	// Resume cannot proceed while the unbound unknown order cannot be claimed.
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	if _, err := e.eng.ResumeContract(ctx, e.caller, c.ContractID); !errors.Is(err, store.ErrResumeBlocked) {
		t.Fatalf("expected RESUME_BLOCKED, got %v", err)
	}
}

func TestStartRecoveryAndExpiryScan(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := e.contract(t, "ct-expire", contract.ContractBuy, contract.Params{})
	// Move past valid_until (15:00) and start engine so recovery marks account recovered.
	e.clk.Set(time.Date(2026, 12, 31, 15, 1, 0, 0, market.BeijingLocation()))
	if err := e.eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer e.eng.Stop()
	var got contract.Contract
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.eng.ScanOnce(ctx)
		got, _ = e.st.GetContract(ctx, e.caller, c.ContractID)
		if got.Status == contract.ContractExpired {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got.Status != contract.ContractExpired || got.EndedAt == nil {
		t.Fatalf("expected expired contract, got %+v", got)
	}
}

func TestSubmitSessionExpiredReloginAndResendOnce(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	c := e.contract(t, "ct-relogin", contract.ContractBuy, contract.Params{})
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Err: &broker.BrokerError{Kind: broker.ErrSessionExpired, MaybeSent: false}})
	e.bf.EnqueueLogin(brokerfake.LoginResp{State: broker.SessionState{Status: broker.SessionOnline}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_9", ShortID: "9", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-relogin", ContractID: c.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	r, err := e.eng.SendSignal(ctx, e.caller, c.ContractID, sig)
	if err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	orders, _ := e.st.ListOrders(ctx, e.caller, c.ContractID)
	if len(orders) != 1 || orders[0].Status != contract.OrderSubmitted {
		t.Fatalf("orders after relogin: %+v", orders)
	}
	if len(e.bf.CallsOf(brokerfake.MethodSubmit)) != 2 {
		t.Fatalf("expected exactly one resend after SessionExpired, got %d submit calls", len(e.bf.CallsOf(brokerfake.MethodSubmit)))
	}
}

func TestPendingSubmitRecoveryBindsWithoutResubmit(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	spec := contract.Spec{
		ClientContractID: "ct-pending-recover", Type: contract.ContractBuy, TypeVersion: 1, AccountKey: e.acc,
		Symbol: "600519.SH", Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:      contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 165000},
		Params:     contract.Params{},
		ValidUntil: now.Add(5 * time.Hour).UTC(),
	}
	created, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_recover_1", ShortID: "recover_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: "s-pending", ContractID: created.Contract.ContractID, Kind: contract.SignalBuy, OccurredAt: now}
	if r, err := e.eng.SendSignal(ctx, e.caller, created.Contract.ContractID, sig); err != nil || r.Result != contract.SignalAccepted {
		t.Fatalf("signal: %+v %v", r, err)
	}
	orders, err := e.st.ListOrders(ctx, e.caller, created.Contract.ContractID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders: %+v %v", orders, err)
	}
	// Simulate a crash after StartSubmit persisted but before the broker result was committed.
	started := now.Add(-2 * time.Second).UTC()
	if _, err := e.st.DB().ExecContext(ctx, `UPDATE pctm_orders SET status='pending_submit', broker_order_id=NULL, broker_order_no=NULL, broker_order_date=NULL, submit_started_at=?, submit_ended_at=NULL, submitted_at=NULL, reject_reason=NULL WHERE order_id=?`, started, orders[0].OrderID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB().ExecContext(ctx, `UPDATE pctm_contracts SET status='active', ended_at=NULL WHERE contract_id=?`, created.Contract.ContractID); err != nil {
		t.Fatal(err)
	}
	price := broker.PriceCents(165000)
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
		Ref:    broker.OrderRef{ID: "20261231_recover_1", ShortID: "recover_1", Date: "20261231", Symbol: "600519.SH"},
		Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, LimitPriceCents: &price,
		Status: broker.StatusSubmitted, RawStatus: "reported", OrderTime: now,
	}}}})
	submitsBefore := len(e.bf.CallsOf(brokerfake.MethodSubmit))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := e.eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer e.eng.Stop()
	deadline := time.Now().Add(3 * time.Second)
	var recovered []store.OrderRow
	for time.Now().Before(deadline) {
		recovered, _ = e.st.ListOrders(ctx, e.caller, created.Contract.ContractID)
		if len(recovered) == 1 && recovered[0].Status == contract.OrderSubmitted && recovered[0].BrokerOrderID != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(recovered) != 1 || recovered[0].Status != contract.OrderSubmitted || recovered[0].BrokerOrderID == nil || *recovered[0].BrokerOrderID != "20261231_recover_1" {
		t.Fatalf("recovered order: %+v", recovered)
	}
	if got := len(e.bf.CallsOf(brokerfake.MethodSubmit)); got != submitsBefore {
		t.Fatalf("recovery must not resubmit: submits %d -> %d", submitsBefore, got)
	}
	gotContract, err := e.st.GetContract(ctx, e.caller, created.Contract.ContractID)
	if err != nil || gotContract.Status != contract.ContractCompleted {
		t.Fatalf("single-shot contract should complete after pending_submit resolution: %+v err=%v", gotContract, err)
	}
}
