package account_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func makeKeyring(t *testing.T, id string) *account.Keyring {
	t.Helper()
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	content := id + "=" + base64.StdEncoding.EncodeToString(k[:]) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := account.ReadKeyFile(path, "PACTUM_MASTER_KEY_", "dev", id)
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func TestCipherRoundTripAndTamper(t *testing.T) {
	enc := makeKeyring(t, "enc_v1")
	fp := makeKeyring(t, "fp_v1")
	cred := broker.Credential{Username: "user", Password: "pass"}
	cipher, keyID, err := account.EncryptSecret(enc, contract.BrokerEMTL, "acc_1", cred)
	if err != nil {
		t.Fatal(err)
	}
	if keyID != "enc_v1" {
		t.Fatalf("key id = %s", keyID)
	}
	got, err := account.DecryptSecret(enc, contract.BrokerEMTL, "acc_1", cipher, "enc_v1")
	if err != nil || got != cred {
		t.Fatalf("decrypt: %+v %v", got, err)
	}
	// AAD mismatch (other account / broker / key id) fails.
	if _, err := account.DecryptSecret(enc, contract.BrokerEMTL, "acc_2", cipher, "enc_v1"); err == nil {
		t.Fatal("expected AAD mismatch")
	}
	if _, err := account.DecryptSecret(enc, contract.BrokerMiaoxiang, "acc_1", cipher, "enc_v1"); err == nil {
		t.Fatal("expected broker mismatch")
	}
	if _, err := account.DecryptSecret(enc, contract.BrokerEMTL, "acc_1", cipher, "other"); err == nil {
		t.Fatal("expected key_id mismatch")
	}
	// Tamper any bit.
	bad := append([]byte(nil), cipher...)
	bad[len(bad)-1] ^= 1
	if _, err := account.DecryptSecret(enc, contract.BrokerEMTL, "acc_1", bad, "enc_v1"); err == nil {
		t.Fatal("expected tamper failure")
	}
	// Different random nonce each encryption.
	cipher2, _, err := account.EncryptSecret(enc, contract.BrokerEMTL, "acc_1", cred)
	if err != nil || string(cipher) == string(cipher2) {
		t.Fatal("ciphertext must be randomized")
	}
	// Fingerprint domain separation and stability.
	cands := account.FingerprintCandidates(fp, contract.BrokerEMTL, "user")
	if len(cands) != 1 {
		t.Fatalf("expected one fingerprint candidate, got %d", len(cands))
	}
	if cands[0].Value == account.FingerprintCandidates(fp, contract.BrokerEMTL, "other")[0].Value {
		t.Fatal("different identities must not collide")
	}
	if _, err := account.ReadKeyFile(filepath.Join(t.TempDir(), "none"), "", "dev", "x"); err == nil {
		t.Fatal("missing key file should fail")
	}
}

func TestLoginBudgetHardLockAndReopen(t *testing.T) {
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
	caller := contract.CallerID("clr_budget")
	cred := broker.Credential{Username: "user", Password: "pass"}
	row, created, err := svc.CreateOrReopen(ctx, caller, contract.BrokerEMTL, "alias", cred, now)
	if err != nil || !created {
		t.Fatalf("create account: %v %v", created, err)
	}
	// Simulate four failed batches of 5 attempts (reaching hard limit 20).
	for i := 0; i < 4; i++ {
		bf.EnqueueLogin(brokerfake.LoginResp{Err: &broker.BrokerError{Kind: broker.ErrCaptchaFailed, LoginAttempts: 5}})
		svc2 := account.NewService(st, enc, fp, clk, factory, limits)
		if _, err := svc2.LoadAccounts(ctx); err != nil {
			t.Fatal(err)
		}
		stt, err := svc2.AutoLogin(ctx, row.AccountKey)
		if err == nil {
			t.Fatal("expected login failure")
		}
		if i < 3 && stt.OfflineReason != broker.OfflineAuthFailed {
			t.Fatalf("expected auth_failed state, got %+v", stt)
		}
		clk.Advance(15 * time.Minute)
	}
	rowAfter, err := st.GetAccountByKey(ctx, row.AccountKey)
	if err != nil {
		t.Fatal(err)
	}
	if rowAfter.LoginLockedAt == nil || rowAfter.LoginFailedAttempts != 20 {
		t.Fatalf("expected hard lock at 20, got %+v", rowAfter)
	}
	// Restart must not auto-login a locked account.
	before := len(bf.CallsOf(brokerfake.MethodLogin))
	svc3 := account.NewService(st, enc, fp, clk, factory, limits)
	if _, err := svc3.LoadAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := svc3.AutoLogin(ctx, row.AccountKey)
	if err == nil || state.OfflineReason != broker.OfflineAuthFailed {
		t.Fatalf("locked account should stay offline: %+v %v", state, err)
	}
	if len(bf.CallsOf(brokerfake.MethodLogin)) != before {
		t.Fatal("locked account must not call broker login on restart")
	}
	// Explicit reopen with valid credential succeeds and clears the lock.
	bf.EnqueueLogin(brokerfake.LoginResp{State: broker.SessionState{Status: broker.SessionOnline}})
	clk.Advance(15 * time.Minute)
	rowReopen, created2, err := svc3.CreateOrReopen(ctx, caller, contract.BrokerEMTL, "alias", cred, clk.Now().UTC())
	if err != nil || created2 || rowReopen.AccountKey != row.AccountKey {
		t.Fatalf("reopen: created=%v key=%s err=%v", created2, rowReopen.AccountKey, err)
	}
	rowAfter, _ = st.GetAccountByKey(ctx, row.AccountKey)
	if rowAfter.LoginLockedAt != nil || rowAfter.LoginFailedAttempts != 0 {
		t.Fatalf("reopen should clear lock: %+v", rowAfter)
	}
}

func TestReencryptAllCAS(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Now().UTC()
	// Two key files: creation uses old-only; rekey service uses old+new default new.
	var oldKey, newKey [32]byte
	if _, err := rand.Read(oldKey[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(newKey[:]); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old")
	if err := os.WriteFile(oldPath, []byte("enc_old="+base64.StdEncoding.EncodeToString(oldKey[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldKR, err := account.ReadKeyFile(oldPath, "", "dev", "enc_old")
	if err != nil {
		t.Fatal(err)
	}
	bothPath := filepath.Join(dir, "both")
	content := "enc_old=" + base64.StdEncoding.EncodeToString(oldKey[:]) + "\nenc_new=" + base64.StdEncoding.EncodeToString(newKey[:]) + "\n"
	if err := os.WriteFile(bothPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	bothKR, err := account.ReadKeyFile(bothPath, "", "dev", "enc_new")
	if err != nil {
		t.Fatal(err)
	}
	fp := makeKeyring(t, "fp_v1")
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true})
	factory := func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }
	clk := clock.NewFake(now)
	caller := contract.CallerID("clr_rekey")
	if err := st.CreateCaller(ctx, caller, [32]byte{2}, now); err != nil {
		t.Fatal(err)
	}
	svcOld := account.NewService(st, oldKR, fp, clk, factory, account.Limits{})
	row, _, err := svcOld.CreateOrReopen(ctx, caller, contract.BrokerEMTL, "a", broker.Credential{Username: "u", Password: "p"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountSecretsByKeyID(ctx, "enc_old"); n != 1 {
		t.Fatalf("expected old key row, got %d", n)
	}
	svcNew := account.NewService(st, bothKR, fp, clk, factory, account.Limits{})
	rep, err := svcNew.ReencryptAll(ctx, "enc_old", "enc_new", 10, now)
	if err != nil || rep.Changed != 1 || rep.Failed != 0 {
		t.Fatalf("rekey: %+v %v", rep, err)
	}
	if n, _ := st.CountSecretsByKeyID(ctx, "enc_old"); n != 0 {
		t.Fatalf("old key rows=%d", n)
	}
	if n, _ := st.CountSecretsByKeyID(ctx, "enc_new"); n != 1 {
		t.Fatalf("new key rows=%d", n)
	}
	sec, err := st.GetAccountSecret(ctx, row.AccountKey)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := account.DecryptSecret(bothKR, contract.BrokerEMTL, row.AccountKey, sec.Ciphertext, sec.KeyID)
	if err != nil || cred.Username != "u" {
		t.Fatalf("decrypt after rekey: %+v %v", cred, err)
	}
	// Idempotent rerun: nothing left to change.
	rep, err = svcNew.ReencryptAll(ctx, "enc_old", "enc_new", 10, now)
	if err != nil || rep.Changed != 0 || rep.Failed != 0 {
		t.Fatalf("rekey rerun: %+v %v", rep, err)
	}
}
