package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func fixSetupContractFixture(t *testing.T, st *store.Store, caller contract.CallerID, account contract.AccountKey, clientID, sym string, now time.Time) contract.ContractID {
	t.Helper()
	spec := contract.Spec{
		ClientContractID: contract.ClientContractID(clientID), Type: contract.ContractBuy, TypeVersion: 1,
		AccountKey: account, Symbol: contract.Symbol(sym),
		Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:    contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 165000},
		Params:   contract.Params{}, ValidUntil: now.Add(2 * time.Hour),
	}
	fp, err := contract.ComputeFingerprint(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	id := contract.ContractID("ctr_" + clientID)
	if _, err := st.CreateContract(context.Background(), store.NewContract{CallerID: caller, ContractID: id, Spec: spec, Fingerprint: fp, FingerprintVersion: 1, Now: now}); err != nil {
		t.Fatal(err)
	}
	return id
}

func fixAcceptOrderFixture(t *testing.T, st *store.Store, caller contract.CallerID, contractID contract.ContractID, signalID contract.SignalID, orderID contract.OrderID, now time.Time) {
	t.Helper()
	in := contract.SignalInput{CallerID: caller, SignalID: signalID, ContractID: contractID, Kind: contract.SignalBuy, OccurredAt: now}
	_, _, err := st.AcceptSignal(context.Background(), caller, contractID, in, now, "2026-12-31", func(facts contract.SignalFacts) (contract.SignalPlan, error) {
		return contract.SignalPlan{Action: contract.SignalActionAccept, Order: &contract.OrderDraft{
			OrderID: orderID, Qty: 100, LimitPriceCents: 165000, PriceMode: contract.PriceLimit, TradeDate: "2026-12-31", ParamsJSON: []byte("{}"),
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStartSubmitRefusesTerminalContract(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	caller := contract.CallerID("clr_st")
	if err := st.CreateCaller(ctx, caller, [32]byte{21}, now); err != nil {
		t.Fatal(err)
	}
	var fp [32]byte
	fp[0] = 21
	if _, _, err := st.UpsertAccountSecret(ctx, store.AccountUpsert{AccountKey: "acc_st", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "a", Ciphertext: []byte("c"), KeyID: "enc_v1", Now: now}); err != nil {
		t.Fatal(err)
	}
	contractID := fixSetupContractFixture(t, st, caller, "acc_st", "st1", "600519.SH", now)
	fixAcceptOrderFixture(t, st, caller, contractID, "sig_st1", "ord_st1", now)
	if _, err := st.ControlContract(ctx, caller, contractID, now, func(c contract.Contract, unknown int64) (store.ControlDecision, error) {
		return store.ControlDecision{Status: contract.ContractTerminated, Event: contract.EventContractTerminated}, nil
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := st.StartSubmit(ctx, "ord_st1", now)
	if err != nil || changed {
		t.Fatalf("start submit under terminated contract: changed=%v err=%v", changed, err)
	}
	order, err := st.GetOrder(ctx, "ord_st1")
	if err != nil {
		t.Fatal(err)
	}
	if order.Status != contract.OrderPendingSubmit || order.SubmitStartedAt != nil {
		t.Fatalf("order must remain unstarted pending_submit: %+v", order)
	}
}

func TestListContractsSmallPoolNoDeadlock(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	caller := contract.CallerID("clr_lc")
	if err := st.CreateCaller(ctx, caller, [32]byte{22}, now); err != nil {
		t.Fatal(err)
	}
	var fp [32]byte
	fp[0] = 22
	if _, _, err := st.UpsertAccountSecret(ctx, store.AccountUpsert{AccountKey: "acc_lc", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "a", Ciphertext: []byte("c"), KeyID: "enc_v1", Now: now}); err != nil {
		t.Fatal(err)
	}
	c1 := fixSetupContractFixture(t, st, caller, "acc_lc", "lc1", "600519.SH", now)
	fixSetupContractFixture(t, st, caller, "acc_lc", "lc2", "600000.SH", now)
	fixSetupContractFixture(t, st, caller, "acc_lc", "lc3", "000001.SZ", now)
	fixAcceptOrderFixture(t, st, caller, c1, "sig_lc1", "ord_lc1", now)
	st.DB().SetMaxOpenConns(1)
	items, _, err := st.ListContracts(ctx, caller, store.ContractFilter{}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 contracts, got %d", len(items))
	}
	found := false
	for _, c := range items {
		if c.ContractID == c1 {
			found = true
			if c.AcceptedCount != 1 || c.InflightCount != 1 {
				t.Fatalf("derived counts wrong: %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("contract missing from list")
	}
}
