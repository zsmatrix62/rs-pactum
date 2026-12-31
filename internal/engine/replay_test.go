package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

type replayManifest struct {
	SchemaVersion int `json:"schema_version"`
	Scenarios     []struct {
		ID       string   `json:"id"`
		Priority string   `json:"priority"`
		File     string   `json:"file"`
		Refs     []string `json:"refs"`
	} `json:"scenarios"`
}

type replayScenario struct {
	SchemaVersion int    `json:"schema_version"`
	ScenarioID    string `json:"scenario_id"`
	Kind          string `json:"kind,omitempty"`
	Contract      struct {
		ClientContractID string `json:"client_contract_id"`
		Type             string `json:"type"`
		Symbol           string `json:"symbol"`
		Quantity         struct {
			Unit  string `json:"unit"`
			Value int64  `json:"value"`
		} `json:"quantity"`
		ValidUntil string `json:"valid_until"`
		Price      struct {
			Mode       string   `json:"mode"`
			LimitPrice *float64 `json:"limit_price"`
		} `json:"price"`
		Params struct {
			CancelAfterSeconds *int64 `json:"cancel_after_seconds,omitempty"`
		} `json:"params,omitempty"`
	} `json:"contract"`
	Signal struct {
		SignalID string `json:"signal_id"`
		Kind     string `json:"kind"`
	} `json:"signal"`
	Expect struct {
		SignalResult   string `json:"signal_result"`
		ContractStatus string `json:"contract_status"`
		OrderStatus    string `json:"order_status"`
		PauseReason    string `json:"pause_reason,omitempty"`
		CancelCalls    *int   `json:"cancel_calls,omitempty"`
	} `json:"expect"`
}

func TestReplayManifestScenarios(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "replay", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest replayManifest
	if err := decodeStrictJSON(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 1 || len(manifest.Scenarios) == 0 {
		t.Fatalf("invalid manifest: %+v", manifest)
	}
	for _, sc := range manifest.Scenarios {
		if sc.ID == "" || sc.File == "" || sc.Priority != "P0" && sc.Priority != "P1" {
			t.Fatalf("invalid scenario entry: %+v", sc)
		}
		raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "replay", sc.File))
		if err != nil {
			t.Fatal(err)
		}
		var scenario replayScenario
		if err := decodeStrictJSON(raw, &scenario); err != nil {
			t.Fatal(err)
		}
		if scenario.SchemaVersion != 1 || scenario.ScenarioID != sc.ID {
			t.Fatalf("invalid scenario: %+v", scenario)
		}
		runReplayScenario(t, scenario)
	}
}

func decodeStrictJSON(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing replay data")
	}
	return nil
}

func runReplayScenario(t *testing.T, sc replayScenario) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	kind := sc.Kind
	if kind == "" {
		kind = "basic_buy"
	}
	if sc.Contract.Price.LimitPrice == nil {
		t.Fatal("limit price required")
	}
	limitCents := contract.PriceCents(int64(*sc.Contract.Price.LimitPrice*100 + 0.5))
	params := contract.Params{}
	spec := contract.Spec{
		ClientContractID:   contract.ClientContractID(sc.Contract.ClientContractID),
		Type:               contract.ContractType(sc.Contract.Type),
		TypeVersion:        contract.ContractType(sc.Contract.Type).CurrentVersion(),
		AccountKey:         e.acc,
		Symbol:             contract.Symbol(sc.Contract.Symbol),
		Quantity:           contract.Quantity{Unit: contract.QuantityUnit(sc.Contract.Quantity.Unit), Value: sc.Contract.Quantity.Value},
		Price:              contract.Price{Mode: contract.PriceMode(sc.Contract.Price.Mode), LimitPriceCents: limitCents},
		Params:             params,
		CancelAfterSeconds: sc.Contract.Params.CancelAfterSeconds,
		ValidUntil:         now.Add(5 * time.Hour).UTC(),
	}
	res, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	contractID := res.Contract.ContractID
	sigNow := now
	if kind == "session_boundary_reject" {
		// 14:57:30 is after the continuous auction cut-off.
		e.clk.Set(time.Date(2026, 12, 31, 14, 57, 30, 0, market.BeijingLocation()))
		sigNow = e.clk.Now()
	}
	checkState := func() (contract.Contract, []store.OrderRow) {
		c, err := e.st.GetContract(ctx, e.caller, contractID)
		if err != nil || string(c.Status) != sc.Expect.ContractStatus {
			t.Fatalf("contract status: %+v %v", c, err)
		}
		if sc.Expect.PauseReason != "" && c.PauseReason() != sc.Expect.PauseReason {
			t.Fatalf("pause reason = %q want %q", c.PauseReason(), sc.Expect.PauseReason)
		}
		orders, err := e.st.ListOrders(ctx, e.caller, contractID)
		if err != nil {
			t.Fatal(err)
		}
		if sc.Expect.OrderStatus == "" {
			if len(orders) != 0 {
				t.Fatalf("unexpected orders: %+v", orders)
			}
		} else if len(orders) == 0 || string(orders[0].Status) != sc.Expect.OrderStatus {
			t.Fatalf("orders: %+v", orders)
		}
		return c, orders
	}
	send := func() store.SignalRow {
		sig := contract.SignalInput{SignalID: contract.SignalID(sc.Signal.SignalID), ContractID: contractID, Kind: contract.SignalKind(sc.Signal.Kind), OccurredAt: sigNow}
		receipt, err := e.eng.SendSignal(ctx, e.caller, contractID, sig)
		if err != nil || string(receipt.Result) != sc.Expect.SignalResult {
			t.Fatalf("signal: %+v %v", receipt, err)
		}
		return receipt
	}
	switch kind {
	case "basic_buy":
		e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
		e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_replay_1", ShortID: "replay_1", Date: "20261231"}}})
		send()
		checkState()
	case "session_boundary_reject":
		send()
		checkState()
	case "submit_unknown":
		e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
		e.bf.EnqueueSubmit(brokerfake.SubmitResp{Err: &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: true}})
		send()
		checkState()
	case "submit_unknown_resume":
		e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
		e.bf.EnqueueSubmit(brokerfake.SubmitResp{Err: &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: true}})
		send()
		pre, _ := e.st.GetContract(ctx, e.caller, contractID)
		preOrders, _ := e.st.ListOrders(ctx, e.caller, contractID)
		if pre.Status != contract.ContractPaused || len(preOrders) != 1 || preOrders[0].Status != contract.OrderUnknown {
			t.Fatalf("pre-resume state: %+v %+v", pre, preOrders)
		}
		last := contract.PriceCents(int64(*sc.Contract.Price.LimitPrice*100 + 0.5))
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
			Ref:    broker.OrderRef{ID: "20261231_claim_1", ShortID: "claim_1", Date: "20261231", Symbol: broker.Symbol(sc.Contract.Symbol)},
			Symbol: broker.Symbol(sc.Contract.Symbol), Side: broker.SideBuy, Qty: broker.Qty(sc.Contract.Quantity.Value),
			LimitPriceCents: (*broker.PriceCents)(&last), Status: broker.StatusSubmitted, RawStatus: "reported", OrderTime: now,
		}}}})
		if _, err := e.eng.ResumeContract(ctx, e.caller, contractID); err != nil {
			t.Fatalf("resume: %v", err)
		}
		checkState()
	case "cancel_after_timeout":
		e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
		e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_cancel_1", ShortID: "cancel_1", Date: "20261231"}}})
		send()
		e.clk.Advance(5 * time.Second)
		last := contract.PriceCents(int64(*sc.Contract.Price.LimitPrice*100 + 0.5))
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true, Items: []broker.RemoteOrder{{
			Ref:    broker.OrderRef{ID: "20261231_cancel_1", ShortID: "cancel_1", Date: "20261231", Symbol: broker.Symbol(sc.Contract.Symbol)},
			Symbol: broker.Symbol(sc.Contract.Symbol), Side: broker.SideBuy, Qty: broker.Qty(sc.Contract.Quantity.Value),
			LimitPriceCents: (*broker.PriceCents)(&last), Status: broker.StatusSubmitted, RawStatus: "reported", OrderTime: now,
		}}}})
		e.bf.EnqueueCancel(brokerfake.CancelResp{Result: broker.CancelResult{Outcome: broker.CancelSubmitted}})
		e.eng.PollOrdersOnce(ctx)
		if sc.Expect.CancelCalls != nil {
			if got := len(e.bf.CallsOf(brokerfake.MethodCancel)); got != *sc.Expect.CancelCalls {
				t.Fatalf("cancel calls = %d want %d", got, *sc.Expect.CancelCalls)
			}
		}
		checkState()
	default:
		t.Fatalf("unknown replay scenario kind %q", kind)
	}
}

var _ = broker.KindEMTL
