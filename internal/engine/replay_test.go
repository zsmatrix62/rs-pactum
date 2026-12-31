package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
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
	} `json:"contract"`
	Signal struct {
		SignalID string `json:"signal_id"`
		Kind     string `json:"kind"`
	} `json:"signal"`
	Expect struct {
		SignalResult   string `json:"signal_result"`
		ContractStatus string `json:"contract_status"`
		OrderStatus    string `json:"order_status"`
	} `json:"expect"`
}

func TestReplayManifestScenarios(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "replay", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest replayManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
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
		if err := json.Unmarshal(raw, &scenario); err != nil {
			t.Fatal(err)
		}
		if scenario.SchemaVersion != 1 || scenario.ScenarioID != sc.ID {
			t.Fatalf("invalid scenario: %+v", scenario)
		}
		runReplayScenario(t, scenario)
	}
}

func runReplayScenario(t *testing.T, sc replayScenario) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	e := newEnv(t, now)
	ctx := context.Background()
	if sc.Contract.Price.LimitPrice == nil {
		t.Fatal("only limit price replay is supported in this baseline scenario")
	}
	limitCents := contract.PriceCents(int64(*sc.Contract.Price.LimitPrice*100 + 0.5))
	spec := contract.Spec{
		ClientContractID: contract.ClientContractID(sc.Contract.ClientContractID),
		Type:             contract.ContractType(sc.Contract.Type),
		TypeVersion:      contract.ContractType(sc.Contract.Type).CurrentVersion(),
		AccountKey:       e.acc,
		Symbol:           contract.Symbol(sc.Contract.Symbol),
		Quantity:         contract.Quantity{Unit: contract.QuantityUnit(sc.Contract.Quantity.Unit), Value: sc.Contract.Quantity.Value},
		Price:            contract.Price{Mode: contract.PriceMode(sc.Contract.Price.Mode), LimitPriceCents: limitCents},
		Params:           contract.Params{},
		ValidUntil:       now.Add(5 * time.Hour).UTC(),
	}
	res, err := e.eng.CreateContract(ctx, e.caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	e.bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "20261231_replay_1", ShortID: "replay_1", Date: "20261231"}}})
	sig := contract.SignalInput{SignalID: contract.SignalID(sc.Signal.SignalID), ContractID: res.Contract.ContractID, Kind: contract.SignalKind(sc.Signal.Kind), OccurredAt: now}
	receipt, err := e.eng.SendSignal(ctx, e.caller, res.Contract.ContractID, sig)
	if err != nil || string(receipt.Result) != sc.Expect.SignalResult {
		t.Fatalf("signal: %+v %v", receipt, err)
	}
	c, err := e.st.GetContract(ctx, e.caller, res.Contract.ContractID)
	if err != nil || string(c.Status) != sc.Expect.ContractStatus {
		t.Fatalf("contract status: %+v %v", c, err)
	}
	orders, err := e.st.ListOrders(ctx, e.caller, res.Contract.ContractID)
	if err != nil || len(orders) == 0 || string(orders[0].Status) != sc.Expect.OrderStatus {
		t.Fatalf("orders: %+v %v", orders, err)
	}
	_ = broker.KindEMTL
}
