package account_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestIdentityNormalizationAndFingerprintKeyGuard(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(now)
	enc := makeKeyring(t, "enc_v1")
	fp := makeKeyring(t, "fp_v1")
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true})
	factory := func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }
	limits := account.Limits{LoginFailThreshold: 5, LoginHardLimit: 20, CooldownBase: time.Minute, CooldownMax: 15 * time.Minute}
	svc := account.NewService(st, enc, fp, clk, factory, limits)
	bf.EnqueueLogin(brokerfake.LoginResp{State: broker.SessionState{Status: broker.SessionOnline}})
	row, created, err := svc.CreateOrReopen(ctx, "clr_a", contract.BrokerEMTL, "alias-a", broker.Credential{Username: " user ", Password: " pass "}, now)
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	// Password preserves leading/trailing whitespace.
	sec, err := st.GetAccountSecret(ctx, row.AccountKey)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := account.DecryptSecret(enc, contract.BrokerEMTL, row.AccountKey, sec.Ciphertext, sec.KeyID)
	if err != nil || cred.Username != "user" || cred.Password != " pass " {
		t.Fatalf("decrypted cred = %+v err=%v", cred, err)
	}
	// Same broker username with surrounding whitespace from another caller is a conflict.
	bf.EnqueueLogin(brokerfake.LoginResp{State: broker.SessionState{Status: broker.SessionOnline}})
	if _, _, err := svc.CreateOrReopen(ctx, "clr_b", contract.BrokerEMTL, "alias-b", broker.Credential{Username: "user", Password: "x"}, now); !errors.Is(err, store.ErrAccountConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	// Same caller reopens the same normalized identity.
	bf.EnqueueLogin(brokerfake.LoginResp{State: broker.SessionState{Status: broker.SessionOnline}})
	row2, created2, err := svc.CreateOrReopen(ctx, "clr_a", contract.BrokerEMTL, "alias-a", broker.Credential{Username: "user", Password: " pass "}, now)
	if err != nil || created2 || row2.AccountKey != row.AccountKey {
		t.Fatalf("reopen: created=%v key=%s err=%v", created2, row2.AccountKey, err)
	}
	// Missing fingerprint key referenced by an account rejects startup loading.
	fp2 := makeKeyring(t, "fp_v2")
	svc2 := account.NewService(st, enc, fp2, clk, factory, limits)
	if _, err := svc2.LoadAccounts(ctx); err == nil {
		t.Fatal("expected missing fingerprint key error")
	}
}
