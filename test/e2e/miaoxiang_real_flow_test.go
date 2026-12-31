//go:build integration

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

// TestMiaoxiangRealSimulatedFlow runs the complete API flow against a controlled
// real Miaoxiang simulated account. It is gated by PACTUM_MIAOXIANG_FULL_E2E=1
// and requires credentials plus safe order parameters through environment:
// PACTUM_MIAOXIANG_API_KEY, PACTUM_MIAOXIANG_BASE_URL (optional),
// PACTUM_MIAOXIANG_E2E_SYMBOL, PACTUM_MIAOXIANG_E2E_LIMIT_CENTS,
// PACTUM_MIAOXIANG_E2E_QUANTITY.
func TestMiaoxiangRealSimulatedFlow(t *testing.T) {
	if os.Getenv("PACTUM_MIAOXIANG_FULL_E2E") != "1" {
		t.Skip("integration: PACTUM_MIAOXIANG_FULL_E2E not enabled")
	}
	requireE2E := os.Getenv("PACTUM_TEST_REQUIRE_E2E") == "1"
	apiKey := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_API_KEY"))
	if apiKey == "" {
		if requireE2E {
			t.Fatal("PACTUM_MIAOXIANG_API_KEY is required")
		}
		t.Skip("integration: PACTUM_MIAOXIANG_API_KEY not set")
	}
	baseURL := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_BASE_URL"))
	symbol := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_E2E_SYMBOL"))
	limitRaw := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_E2E_LIMIT_CENTS"))
	qtyRaw := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_E2E_QUANTITY"))
	if symbol == "" || limitRaw == "" || qtyRaw == "" {
		t.Fatal("PACTUM_MIAOXIANG_E2E_SYMBOL, PACTUM_MIAOXIANG_E2E_LIMIT_CENTS and PACTUM_MIAOXIANG_E2E_QUANTITY are required for real simulated flow")
	}
	limitCents, err := strconv.ParseInt(limitRaw, 10, 64)
	if err != nil || limitCents <= 0 {
		t.Fatalf("invalid PACTUM_MIAOXIANG_E2E_LIMIT_CENTS %q", limitRaw)
	}
	qty, err := strconv.ParseInt(qtyRaw, 10, 64)
	if err != nil || qty <= 0 {
		t.Fatalf("invalid PACTUM_MIAOXIANG_E2E_QUANTITY %q", qtyRaw)
	}
	dsn := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if dsn == "" {
		if os.Getenv("PACTUM_TEST_REQUIRE_DB") == "1" {
			t.Fatal("PACTUM_TEST_MYSQL_DSN is required")
		}
		t.Skip("integration: PACTUM_TEST_MYSQL_DSN not set")
	}

	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	enc, fp := writeE2EKeyFiles(t, t.TempDir())
	realNow := time.Now().In(market.BeijingLocation())
	now := time.Date(realNow.Year(), realNow.Month(), realNow.Day(), 10, 0, 0, 0, market.BeijingLocation())
	clk := clock.NewFake(now)
	mf := marketfake.New()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, market.BeijingLocation())
	mf.SetCalendar([]time.Time{day, day.AddDate(0, 0, 1)}, nil)
	off := false
	mf.SetInfo(market.SecurityInfo{Symbol: symbol, Board: market.BoardMain, TickCents: 1, PreCloseCents: limitCents})
	mf.SetQuote(market.Quote{
		Symbol: symbol, TradeDate: market.BeijingDate(now), Last: limitCents,
		Ask1: limitCents + 1, Bid1: limitCents - 1, Suspended: &off, ObservedAt: now,
	})
	cfg := *config.Default()
	cfg.Mode = "dev"
	cfg.DB.DSN = dsn
	cfg.HTTP.Listen = "127.0.0.1:0"
	cfg.HTTP.RateLimit.CallerPerMinute = 600
	cfg.HTTP.RateLimit.CallerBurst = 100
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	stack := newE2EStack(t, st, enc, fp, clk, mf, baseURL, cfg, logger)
	defer stack.apiSrv.Close()
	ctx := context.Background()
	if err := stack.eng.RefreshCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	keyA, keyB := "real-e2e-a", "real-e2e-b"
	if err := st.CreateCaller(ctx, "clr_real_a", sha256.Sum256([]byte(keyA)), now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCaller(ctx, "clr_real_b", sha256.Sum256([]byte(keyB)), now); err != nil {
		t.Fatal(err)
	}
	accPayload, _ := json.Marshal(struct {
		BrokerType      string `json:"broker_type"`
		ClientAccountID string `json:"client_account_id"`
		Credentials     struct {
			APIKey string `json:"api_key"`
		} `json:"credentials"`
	}{BrokerType: "miaoxiang", ClientAccountID: "mx-real-e2e", Credentials: struct {
		APIKey string `json:"api_key"`
	}{APIKey: apiKey}})
	status, b := stack.do(t, "POST", "/v1/accounts", string(accPayload), keyA)
	if status != 200 && status != 201 {
		t.Fatalf("real account create status=%d body=%s", status, b)
	}
	var accResp struct {
		AccountKey string `json:"account_key"`
	}
	if err := json.Unmarshal(b, &accResp); err != nil || accResp.AccountKey == "" {
		t.Fatalf("account response: %s err=%v", b, err)
	}
	if status, _ := stack.do(t, "GET", "/v1/accounts/"+accResp.AccountKey, "", keyB); status != 404 {
		t.Fatalf("cross-caller account status=%d", status)
	}
	clientID := "mx-real-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	contractPayload, _ := json.Marshal(struct {
		ClientContractID string `json:"client_contract_id"`
		Type             string `json:"type"`
		AccountKey       string `json:"account_key"`
		Symbol           string `json:"symbol"`
		Quantity         struct {
			Unit  string `json:"unit"`
			Value int64  `json:"value"`
		} `json:"quantity"`
		ValidUntil string `json:"valid_until"`
		Price      struct {
			Mode       string  `json:"mode"`
			LimitPrice float64 `json:"limit_price"`
		} `json:"price"`
		CancelAfterSeconds int64 `json:"cancel_after_seconds"`
	}{
		ClientContractID: clientID, Type: "buy", AccountKey: accResp.AccountKey, Symbol: symbol,
		Quantity: struct {
			Unit  string `json:"unit"`
			Value int64  `json:"value"`
		}{Unit: "shares", Value: qty},
		ValidUntil: now.Add(5 * time.Hour).Format(time.RFC3339),
		Price: struct {
			Mode       string  `json:"mode"`
			LimitPrice float64 `json:"limit_price"`
		}{Mode: "limit", LimitPrice: float64(limitCents) / 100},
		CancelAfterSeconds: 3,
	})
	status, b = stack.do(t, "POST", "/v1/contracts", string(contractPayload), keyA)
	if status != 201 {
		t.Fatalf("real contract create status=%d body=%s", status, b)
	}
	var ctrResp struct {
		ContractID string `json:"contract_id"`
	}
	_ = json.Unmarshal(b, &ctrResp)
	sigPayload, _ := json.Marshal(struct {
		SignalID   string `json:"signal_id"`
		Kind       string `json:"kind"`
		OccurredAt string `json:"occurred_at"`
	}{SignalID: "real-sig-" + strconv.FormatInt(time.Now().UnixNano(), 10), Kind: "buy", OccurredAt: now.Format(time.RFC3339)})
	status, b = stack.do(t, "POST", "/v1/contracts/"+ctrResp.ContractID+"/signals", string(sigPayload), keyA)
	if status != 200 || !strings.Contains(string(b), `"result":"accepted"`) {
		t.Fatalf("real signal status=%d body=%s", status, b)
	}
	// Poll real orders until filled/partially filled/canceled; timeout cancel is armed.
	deadline := time.Now().Add(30 * time.Second)
	cancelSent := false
	finalStatus := ""
	var lastBody []byte
	for time.Now().Before(deadline) {
		stack.eng.PollOrdersOnce(ctx)
		status, b = stack.do(t, "GET", "/v1/contracts/"+ctrResp.ContractID+"/orders", "", keyA)
		if status != 200 {
			t.Fatalf("real orders status=%d body=%s", status, b)
		}
		lastBody = b
		var list struct {
			Items []struct {
				Status string `json:"status"`
				Filled int64  `json:"filled_qty"`
			} `json:"items"`
		}
		_ = json.Unmarshal(b, &list)
		if len(list.Items) > 0 {
			finalStatus = list.Items[0].Status
			if finalStatus == "filled" || finalStatus == "canceled" || finalStatus == "partially_filled" {
				break
			}
			if finalStatus == "rejected" {
				t.Fatalf("real broker rejected order: %s", b)
			}
		}
		if !cancelSent && time.Since(deadline.Add(-30*time.Second)) > 8*time.Second {
			clk.Advance(5 * time.Second)
			cancelSent = true
		}
		time.Sleep(500 * time.Millisecond)
	}
	if finalStatus != "filled" && finalStatus != "partially_filled" && finalStatus != "canceled" {
		t.Fatalf("real order did not reach a verifiable state, status=%q body=%s", finalStatus, lastBody)
	}
	status, b = stack.do(t, "GET", "/v1/events?after=ev_000000&limit=200", "", keyA)
	if status != 200 {
		t.Fatalf("real events status=%d body=%s", status, b)
	}
	if !strings.Contains(string(b), "contract.created") || !strings.Contains(string(b), "signal.accepted") || !strings.Contains(string(b), "order.submitted") {
		t.Fatalf("real events missing core types: %s", b)
	}
	if !strings.Contains(string(b), "order.filled") && !strings.Contains(string(b), "order.partially_filled") && !strings.Contains(string(b), "order.canceled") {
		t.Fatalf("real events missing terminal order state: %s", b)
	}
	stack2 := newE2EStack(t, st, enc, fp, clk, mf, baseURL, cfg, logger)
	defer stack2.apiSrv.Close()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := stack2.eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer stack2.eng.Stop()
	if !stack2.eng.WaitRecovered(contract.AccountKey(accResp.AccountKey), 5*time.Second) {
		t.Fatal("real account did not recover after restart")
	}
	if status, b := stack2.do(t, "GET", "/v1/accounts/"+accResp.AccountKey, "", keyA); status != 200 || strings.Contains(string(b), apiKey) {
		t.Fatalf("real account after restart status=%d body=%s", status, b)
	}
	if strings.Contains(logBuf.String(), apiKey) {
		t.Fatalf("logs leaked API key: %s", logBuf.String())
	}
}
