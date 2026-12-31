package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestDropExpiredQueued(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	caller := contract.CallerID("clr_q")
	if err := st.CreateCaller(ctx, caller, [32]byte{4}, now); err != nil {
		t.Fatal(err)
	}
	var fp [32]byte
	fp[0] = 4
	if _, _, err := st.UpsertAccountSecret(ctx, store.AccountUpsert{AccountKey: "acc_q", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "a", Ciphertext: []byte("c"), KeyID: "enc_v1", Now: now}); err != nil {
		t.Fatal(err)
	}
	spec := contract.Spec{ClientContractID: "ct-q", Type: contract.ContractRepeatBuy, TypeVersion: 1, AccountKey: "acc_q", Symbol: "600519.SH", Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100}, Price: contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 1000}, Params: contract.Params{MaxCount: 2, InflightPolicy: contract.InflightQueue}, ValidUntil: now.Add(5 * time.Hour)}
	fpC, _ := contract.ComputeFingerprint(spec, 1)
	if _, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_q", Spec: spec, Fingerprint: fpC, FingerprintVersion: 1, Now: now}); err != nil {
		t.Fatal(err)
	}
	exp := now.Add(time.Minute)
	in := contract.SignalInput{CallerID: caller, SignalID: "sig-q", ContractID: "ctr_q", Kind: contract.SignalBuy, OccurredAt: now, ExpiresAt: &exp}
	receipt, _, err := st.AcceptSignal(ctx, caller, "ctr_q", in, now, "2026-12-31", func(facts contract.SignalFacts) (contract.SignalPlan, error) {
		return contract.SignalPlan{Action: contract.SignalActionQueue, QueueExpiresAt: &exp}, nil
	})
	if err != nil || receipt.Result != contract.SignalQueued {
		t.Fatalf("queue signal: %+v %v", receipt, err)
	}
	n, err := st.DropExpiredQueued(ctx, now.Add(2*time.Minute), 10)
	if err != nil || n != 1 {
		t.Fatalf("drop expired: n=%d err=%v", n, err)
	}
	sig, err := st.GetSignalByCallerID(ctx, caller, "sig-q")
	if err != nil || sig.QueueStatus == nil || *sig.QueueStatus != contract.QueueDropped {
		t.Fatalf("signal after drop: %+v %v", sig, err)
	}
	// A second run should be a no-op.
	n, err = st.DropExpiredQueued(ctx, now.Add(3*time.Minute), 10)
	if err != nil || n != 0 {
		t.Fatalf("second drop: n=%d err=%v", n, err)
	}
	_ = errors.Is
}
