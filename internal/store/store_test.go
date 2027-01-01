package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestCallerAccountContractEventsAudit(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	caller := contract.CallerID("clr_a")
	h1 := sha256.Sum256([]byte("key1"))
	if err := st.CreateCaller(ctx, caller, h1, now); err != nil {
		t.Fatal(err)
	}
	gotCaller, err := st.CallerByAPIKeyHash(ctx, h1)
	if err != nil || gotCaller.CallerID != caller {
		t.Fatalf("caller lookup: %+v %v", gotCaller, err)
	}
	h2 := sha256.Sum256([]byte("key2"))
	if err := st.RotateCallerKey(ctx, caller, h2, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CallerByAPIKeyHash(ctx, h1); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("old key should fail")
	}
	if _, err := st.CallerByAPIKeyHash(ctx, h2); err != nil {
		t.Fatal("new key should work")
	}
	// Calendar.
	dates := []time.Time{time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
	if err := st.ReplaceCalendar(ctx, dates, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC), now); err != nil {
		t.Fatal(err)
	}
	meta, err := st.CalendarMeta(ctx)
	if err != nil || meta.RangeStart != "2026-01-01" || meta.RangeEnd != "2026-12-31" {
		t.Fatalf("meta: %+v %v", meta, err)
	}
	if ok, err := st.IsTradingDay(ctx, dates[0]); err != nil || !ok {
		t.Fatal("should be trading day")
	}
	// Account create/reopen/alias conflict.
	var fp [32]byte
	fp[0] = 7
	up := store.AccountUpsert{AccountKey: "acc_1", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "alias-1", Ciphertext: []byte("cipher-1"), KeyID: "enc_v1", Now: now}
	row, created, err := st.UpsertAccountSecret(ctx, up)
	if err != nil || !created || row.AccountKey != "acc_1" {
		t.Fatalf("upsert: %+v %v %v", row, created, err)
	}
	// Reopen same identity resets lock and returns same key.
	locked, attempts, err := st.RecordLoginFailure(ctx, "acc_1", 20, 20, now)
	if err != nil || !locked || attempts != 20 {
		t.Fatalf("record failure: %v %d %v", locked, attempts, err)
	}
	up.Ciphertext = []byte("cipher-2")
	up.AccountKey = "acc_ignored"
	row2, created2, err := st.UpsertAccountSecret(ctx, up)
	if err != nil || created2 || row2.AccountKey != "acc_1" || row2.LoginLockedAt != nil || row2.LoginFailedAttempts != 0 {
		t.Fatalf("reopen: %+v %v %v", row2, created2, err)
	}
	// Alias conflict with a different identity.
	fp2 := fp
	fp2[1] = 9
	up2 := store.AccountUpsert{AccountKey: "acc_2", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp2, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "alias-1", Ciphertext: []byte("cipher-x"), KeyID: "enc_v1", Now: now}
	if _, _, err := st.UpsertAccountSecret(ctx, up2); !errors.Is(err, store.ErrAccountConflict) {
		t.Fatalf("expected alias conflict, got %v", err)
	}
	// Cross caller conflict.
	other := contract.CallerID("clr_b")
	if err := st.CreateCaller(ctx, other, sha256.Sum256([]byte("key3")), now); err != nil {
		t.Fatal(err)
	}
	up3 := up
	up3.CallerID = other
	up3.AccountKey = "acc_3"
	up3.ClientAccountID = "alias-2"
	if _, _, err := st.UpsertAccountSecret(ctx, up3); !errors.Is(err, store.ErrAccountConflict) {
		t.Fatalf("expected cross-caller conflict, got %v", err)
	}
	// Reencrypt CAS.
	sec, err := st.GetAccountSecret(ctx, "acc_1")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := st.ReencryptSecret(ctx, "acc_1", sec.Ciphertext, []byte("cipher-3"), "enc_v1", "enc_v2", now)
	if err != nil || !changed {
		t.Fatalf("reencrypt: %v %v", changed, err)
	}
	changed, err = st.ReencryptSecret(ctx, "acc_1", sec.Ciphertext, []byte("cipher-stale"), "enc_v1", "enc_v2", now)
	if err != nil || changed {
		t.Fatalf("stale CAS should skip: %v %v", changed, err)
	}

	// Contract create/replay/conflict/direction conflict.
	spec := contract.Spec{
		ClientContractID: "ct-1", Type: contract.ContractBuy, TypeVersion: 1, AccountKey: "acc_1", Symbol: "600519.SH",
		Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:    contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 1000},
		Params:   contract.Params{}, CancelAfterSeconds: nil,
		ValidUntil: now.Add(2 * time.Hour),
	}
	fpContract, _ := contract.ComputeFingerprint(spec, 1)
	createdRes, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_1", Spec: spec, Fingerprint: fpContract, FingerprintVersion: 1, Now: now})
	if err != nil || !createdRes.Created {
		t.Fatalf("create contract: %+v %v", createdRes, err)
	}
	replay, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_2", Spec: spec, Fingerprint: fpContract, FingerprintVersion: 1, Now: now})
	if err != nil || replay.Created || replay.Contract.ContractID != "ctr_1" {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	conflictSpec := spec
	conflictSpec.Quantity.Value = 200
	_, err = st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_3", Spec: conflictSpec, Fingerprint: [32]byte{1}, FingerprintVersion: 1, Now: now})
	if !errors.Is(err, store.ErrContractIDConflict) {
		t.Fatalf("expected contract id conflict, got %v", err)
	}
	spec2 := spec
	spec2.ClientContractID = "ct-2"
	fp2Contract, _ := contract.ComputeFingerprint(spec2, 1)
	_, err = st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_4", Spec: spec2, Fingerprint: fp2Contract, FingerprintVersion: 1, Now: now})
	var dc *store.DirectionConflict
	if !errors.As(err, &dc) || dc.Direction != contract.DirectionBuy || dc.ContractID != "ctr_1" {
		t.Fatalf("expected direction conflict, got %v", err)
	}
	list, next, err := st.ListContracts(ctx, caller, store.ContractFilter{}, "", 1)
	if err != nil || len(list) != 1 || next != "" {
		t.Fatalf("list contracts: %d %q %v", len(list), next, err)
	}
	// Audit truncation.
	big := json.RawMessage(`{"reason_code":"X","symbol":"600519.SH","blob":"` + strings.Repeat("a", 20000) + `"}`)
	if err := st.AppendAudit(ctx, store.AuditInput{CallerID: &caller, ContractID: func() *contract.ContractID { v := contract.ContractID("ctr_1"); return &v }(), Kind: contract.AuditContractCreated, Payload: big, At: now}); err != nil {
		t.Fatal(err)
	}
	audits, err := st.AuditQuery(ctx, store.AuditFilter{ContractID: func() *contract.ContractID { v := contract.ContractID("ctr_1"); return &v }()})
	if err != nil || len(audits) == 0 {
		t.Fatalf("audit query: %v", err)
	}
	foundTruncated := false
	for _, a := range audits {
		if a.Truncated {
			foundTruncated = true
			if !strings.Contains(string(a.Data), "reason_code") {
				t.Fatalf("required field dropped: %s", a.Data)
			}
		}
	}
	if !foundTruncated {
		t.Fatal("expected truncated audit")
	}
	// Events: after nil returns latest cursor and no items.
	page, err := st.ListEvents(ctx, caller, nil, 100, store.EventFilter{})
	if err != nil || len(page.Items) != 0 || !strings.HasPrefix(page.NextCursor, "ev_") {
		t.Fatalf("events without after: %+v %v", page, err)
	}
	page2, err := st.ListEvents(ctx, caller, ptrU64(0), 100, store.EventFilter{})
	if err != nil || len(page2.Items) == 0 {
		t.Fatalf("events after 0: %+v %v", page2, err)
	}
	if _, err := store.ParseEventCursor("bad"); !errors.Is(err, store.ErrInvalidCursor) {
		t.Fatal("expected invalid cursor")
	}
}

func ptrU64(v uint64) *uint64 { return &v }

func TestConcurrentCreateContract(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	caller := contract.CallerID("clr_cc")
	if err := st.CreateCaller(ctx, caller, [32]byte{3}, now); err != nil {
		t.Fatal(err)
	}
	var fp [32]byte
	fp[0] = 1
	up := store.AccountUpsert{AccountKey: "acc_cc", CallerID: caller, BrokerType: contract.BrokerEMTL, IdentityFingerprint: fp, IdentityFingerprintKeyID: "fp_v1", ClientAccountID: "a", Ciphertext: []byte("c"), KeyID: "enc_v1", Now: now}
	if _, _, err := st.UpsertAccountSecret(ctx, up); err != nil {
		t.Fatal(err)
	}
	spec := contract.Spec{ClientContractID: "same", Type: contract.ContractBuy, TypeVersion: 1, AccountKey: "acc_cc", Symbol: "600519.SH", Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100}, Price: contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 1000}, Params: contract.Params{}, ValidUntil: now.Add(time.Hour)}
	fpContract, _ := contract.ComputeFingerprint(spec, 1)
	type res struct {
		r   store.CreateResult
		err error
	}
	ch := make(chan res, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			r, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: contract.ContractID("ctr_cc_" + string(rune('a'+i))), Spec: spec, Fingerprint: fpContract, FingerprintVersion: 1, Now: now})
			ch <- res{r, err}
		}(i)
	}
	a := <-ch
	b := <-ch
	if a.err != nil || b.err != nil {
		t.Fatalf("concurrent replay errors: %v / %v", a.err, b.err)
	}
	if a.r.Created == b.r.Created || a.r.Contract.ContractID != b.r.Contract.ContractID {
		t.Fatalf("expected one create and one replay: %+v / %+v", a.r, b.r)
	}
	// Concurrent direction conflict: one wins, one gets DirectionConflict.
	specA := spec
	specA.ClientContractID = "dir-a"
	specA.Symbol = "600000.SH"
	specB := specA
	specB.ClientContractID = "dir-b"
	fpA, _ := contract.ComputeFingerprint(specA, 1)
	fpB, _ := contract.ComputeFingerprint(specB, 1)
	ch2 := make(chan error, 2)
	go func() {
		_, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_dir_1", Spec: specA, Fingerprint: fpA, FingerprintVersion: 1, Now: now})
		ch2 <- err
	}()
	go func() {
		_, err := st.CreateContract(ctx, store.NewContract{CallerID: caller, ContractID: "ctr_dir_2", Spec: specB, Fingerprint: fpB, FingerprintVersion: 1, Now: now})
		ch2 <- err
	}()
	err1, err2 := <-ch2, <-ch2
	okCount := 0
	conflictCount := 0
	var dc *store.DirectionConflict
	for _, err := range []error{err1, err2} {
		if err == nil {
			okCount++
		} else if errors.As(err, &dc) {
			conflictCount++
		} else {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected one success and one direction conflict, got ok=%d conflict=%d (%v / %v)", okCount, conflictCount, err1, err2)
	}
}
