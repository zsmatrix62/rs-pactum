package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/zsmatrix62/rs-pactum/internal/market"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func writeKeyFile(t *testing.T, dir, name, id string) string {
	t.Helper()
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	path := filepath.Join(dir, name)
	content := id + "=" + base64.StdEncoding.EncodeToString(key[:]) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAPIEndToEnd(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	clk := clock.NewFake(now)
	dir := t.TempDir()
	encPath := writeKeyFile(t, dir, "master.keys", "enc_v1")
	fpPath := writeKeyFile(t, dir, "fingerprint.keys", "fp_v1")
	enc, err := account.ReadKeyFile(encPath, "PACTUM_MASTER_KEY_", "dev", "enc_v1")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := account.ReadKeyFile(fpPath, "PACTUM_FINGERPRINT_KEY_", "dev", "fp_v1")
	if err != nil {
		t.Fatal(err)
	}
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true})
	bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 100_000_000}})
	bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	ref := "20261231_1"
	short := "1"
	date := "20261231"
	bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: ref, ShortID: short, Date: date}}})
	factory := func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }
	acctSvc := account.NewService(st, enc, fp, clk, factory, account.Limits{})
	mf := marketfake.New()
	day := time.Date(2026, 12, 31, 0, 0, 0, 0, market.BeijingLocation())
	next := time.Date(2027, 1, 1, 0, 0, 0, 0, market.BeijingLocation())
	mf.SetCalendar([]time.Time{day, next}, nil)
	off := false
	mf.SetInfo(market.SecurityInfo{Symbol: "600519.SH", Board: market.BoardMain, TickCents: 1, PreCloseCents: 160000})
	mf.SetQuote(market.Quote{Symbol: "600519.SH", TradeDate: "2026-12-31", Last: 165000, Ask1: 165100, Bid1: 164900, Suspended: &off, ObservedAt: now})
	cfg := config.Default()
	cfg.Mode = "dev"
	cfg.DB.DSN = os.Getenv("PACTUM_TEST_MYSQL_DSN")
	eng := engine.New(st, acctSvc, mf, mf, clk, cfg.Engine, nil)
	if err := eng.RefreshCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	callerID := contract.CallerID("clr_test")
	apiKey := "pk_test_secret_key_123"
	hash := sha256.Sum256([]byte(apiKey))
	if err := st.CreateCaller(ctx, callerID, hash, now); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(*cfg, eng, acctSvc, st, clk, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req := func(method, path, body, contentType string) (*http.Response, []byte) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = bytes.NewBufferString(body)
		}
		r, err := http.NewRequest(method, ts.URL+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" && contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		r.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}
	// Unauthenticated
	r, _ := http.Get(ts.URL + "/v1/contracts")
	if r.StatusCode != 401 {
		t.Fatalf("expected 401 got %d", r.StatusCode)
	}
	// Create account
	body := `{"broker_type":"emtl","client_account_id":"acct-1","credentials":{"username":"u","password":"p"}}`
	resp, b := req("POST", "/v1/accounts", body, "application/json")
	if resp.StatusCode != 201 {
		t.Fatalf("create account status=%d body=%s", resp.StatusCode, b)
	}
	var acc struct {
		AccountKey string `json:"account_key"`
	}
	if err := json.Unmarshal(b, &acc); err != nil {
		t.Fatal(err)
	}
	if acc.AccountKey == "" {
		t.Fatalf("empty account key: %s", b)
	}
	// Strict JSON unknown field
	resp, b = req("POST", "/v1/contracts", `{"unknown":1}`, "application/json")
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 got %d %s", resp.StatusCode, b)
	}
	// Create contract
	contractBody := `{"client_contract_id":"ct-1","type":"buy","account_key":"` + acc.AccountKey + `","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":1650.00}}`
	resp, b = req("POST", "/v1/contracts", contractBody, "application/json")
	if resp.StatusCode != 201 {
		t.Fatalf("create contract status=%d body=%s", resp.StatusCode, b)
	}
	var ctr struct {
		ContractID string `json:"contract_id"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(b, &ctr); err != nil {
		t.Fatal(err)
	}
	// Replay
	resp, b = req("POST", "/v1/contracts", contractBody, "application/json")
	if resp.StatusCode != 200 {
		t.Fatalf("replay status=%d body=%s", resp.StatusCode, b)
	}
	// Signal
	sigBody := `{"signal_id":"sig-1","kind":"buy","occurred_at":"2026-12-31T10:00:00+08:00"}`
	resp, b = req("POST", "/v1/contracts/"+ctr.ContractID+"/signals", sigBody, "application/json")
	if resp.StatusCode != 200 {
		t.Fatalf("signal status=%d body=%s", resp.StatusCode, b)
	}
	var receipt struct {
		Result  string `json:"result"`
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(b, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Result != "accepted" || receipt.OrderID == "" {
		t.Fatalf("unexpected receipt: %s", b)
	}
	// Orders
	resp, b = req("GET", "/v1/contracts/"+ctr.ContractID+"/orders", "", "")
	if resp.StatusCode != 200 {
		t.Fatalf("orders status=%d body=%s", resp.StatusCode, b)
	}
	if !bytes.Contains(b, []byte("\"status\":\"submitted\"")) {
		t.Fatalf("order not submitted: %s", b)
	}
	// Events after cursor
	resp, b = req("GET", "/v1/events?after=ev_000000", "", "")
	if resp.StatusCode != 200 {
		t.Fatalf("events status=%d body=%s", resp.StatusCode, b)
	}
	if !bytes.Contains(b, []byte("contract.created")) || !bytes.Contains(b, []byte("signal.accepted")) {
		t.Fatalf("events missing expected types: %s", b)
	}
	// Complete contract
	resp, b = req("GET", "/v1/contracts/"+ctr.ContractID, "", "")
	if resp.StatusCode != 200 || !bytes.Contains(b, []byte("\"status\":\"completed\"")) {
		t.Fatalf("contract should be completed: %d %s", resp.StatusCode, b)
	}
	// Pause on terminal contract is 409 INVALID_CONTRACT_STATE.
	resp, b = req("POST", "/v1/contracts/"+ctr.ContractID+"/pause", "", "")
	if resp.StatusCode != 409 || !bytes.Contains(b, []byte("INVALID_CONTRACT_STATE")) {
		t.Fatalf("pause terminal contract: %d %s", resp.StatusCode, b)
	}
	// Events without after return empty items + current cursor.
	resp, b = req("GET", "/v1/events", "", "")
	if resp.StatusCode != 200 || !bytes.Contains(b, []byte("\"items\":[]")) || !bytes.Contains(b, []byte("next_cursor")) {
		t.Fatalf("events without after: %d %s", resp.StatusCode, b)
	}
	_ = store.ErrNotFound
}
