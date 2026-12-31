package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/api"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestCanaryNoCredentialLeak(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(now)
	dir := t.TempDir()
	enc, err := account.ReadKeyFile(writeKeyFile(t, dir, "m.keys", "enc_v1"), "PACTUM_MASTER_KEY_", "dev", "enc_v1")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := account.ReadKeyFile(writeKeyFile(t, dir, "f.keys", "fp_v1"), "PACTUM_FINGERPRINT_KEY_", "dev", "fp_v1")
	if err != nil {
		t.Fatal(err)
	}
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true})
	acct := account.NewService(st, enc, fp, clk, func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }, account.Limits{})
	mf := newFakeMarket(now)
	cfg := config.Default()
	eng := engine.New(st, acct, mf, mf, clk, cfg.Engine, nil)
	caller := contract.CallerID("clr_canary")
	apiKey := "pk_CANARY_APIKEY_SENTINEL_123"
	hash := sha256.Sum256([]byte(apiKey))
	if err := st.CreateCaller(context.Background(), caller, hash, now); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	srv := api.NewServer(*cfg, eng, acct, st, clk, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	password := "CANARY_PASSWORD_SENTINEL_xyz"
	body := `{"broker_type":"emtl","client_account_id":"a1","credentials":{"username":"u","password":"${PASSWORD}"}}`
	body = strings.Replace(body, "${PASSWORD}", password, 1)
	req, _ := http.NewRequest("POST", ts.URL+"/v1/accounts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, respBody)
	}
	if strings.Contains(string(respBody), password) || strings.Contains(string(respBody), "CANARY_PASSWORD") {
		t.Fatal("credential leaked in response")
	}
	if strings.Contains(logBuf.String(), password) || strings.Contains(logBuf.String(), apiKey) {
		t.Fatalf("sensitive value leaked in logs: %s", logBuf.String())
	}
	audits, err := st.AuditQuery(context.Background(), store.AuditFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range audits {
		if strings.Contains(string(a.Data), password) || strings.Contains(string(a.Data), apiKey) {
			t.Fatal("credential leaked in audit")
		}
	}
	// Failed reopen must also not leak the attempted password.
	bf.EnqueueLogin(brokerfake.LoginResp{Err: &broker.BrokerError{Kind: broker.ErrAuthFailed, LoginAttempts: 1}})
	body2 := strings.Replace(body, "a1", "a2", 1)
	body2 = strings.Replace(body2, password, "CANARY_PASSWORD_SENTINEL_2", 1)
	req2, _ := http.NewRequest("POST", ts.URL+"/v1/accounts", strings.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+apiKey)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 422 {
		t.Fatalf("expected 422 got %d %s", resp2.StatusCode, b2)
	}
	if strings.Contains(string(b2), "CANARY_PASSWORD") || strings.Contains(logBuf.String(), "CANARY_PASSWORD_SENTINEL_2") {
		t.Fatal("failed login leaked credential")
	}
}

func newFakeMarket(now time.Time) *marketfake.Fake {
	mf := marketfake.New()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	mf.SetCalendar([]time.Time{day, day.AddDate(0, 0, 1)}, nil)
	return mf
}
