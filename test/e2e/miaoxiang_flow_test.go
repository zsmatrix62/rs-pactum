//go:build integration

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/api"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/broker/miaoxiang"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

type mxFakeOrder struct {
	ID         string `json:"id"`
	SecCode    string `json:"secCode"`
	Status     int    `json:"status"`
	Drt        int    `json:"drt"`
	PriceDec   int    `json:"priceDec"`
	Price      int    `json:"price"`
	Count      int    `json:"count"`
	TradeCount int    `json:"tradeCount"`
	TradePrice int    `json:"tradePrice"`
	Time       int64  `json:"time"`
}

type mxFakeServer struct {
	mu         sync.Mutex
	apiKey     string
	nowUnix    int64
	orders     map[string]*mxFakeOrder
	nextID     int
	rejectAuth bool
}

func newMXFakeServer(apiKey string, now time.Time) *mxFakeServer {
	return &mxFakeServer{apiKey: apiKey, nowUnix: now.Unix(), orders: map[string]*mxFakeOrder{}}
}

func (m *mxFakeServer) writeEnvelope(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"code":200,"message":"ok","data":`+data+`}`)
}

func (m *mxFakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("apikey") != m.apiKey || m.rejectAuth {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	switch r.URL.Path {
	case "/api/claw/mockTrading/positions":
		m.writeEnvelope(w, `{"availBalance":"1000000.00","posList":[]}`)
	case "/api/claw/mockTrading/orders":
		m.mu.Lock()
		list := make([]mxFakeOrder, 0, len(m.orders))
		for _, o := range m.orders {
			list = append(list, *o)
		}
		m.mu.Unlock()
		data, _ := json.Marshal(struct {
			Orders []mxFakeOrder `json:"orders"`
		}{Orders: list})
		m.writeEnvelope(w, string(data))
	case "/api/claw/mockTrading/trade":
		var req struct {
			Type      string      `json:"type"`
			StockCode string      `json:"stockCode"`
			Quantity  int64       `json:"quantity"`
			Price     json.Number `json:"price"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad trade body", http.StatusBadRequest)
			return
		}
		f, _ := strconv.ParseFloat(req.Price.String(), 64)
		price := int64(f*100 + 0.5)
		drt := 1
		if strings.EqualFold(req.Type, "sell") {
			drt = 2
		}
		m.mu.Lock()
		m.nextID++
		id := fmt.Sprintf("MX%d", m.nextID)
		m.orders[id] = &mxFakeOrder{ID: id, SecCode: req.StockCode, Status: 1, Drt: drt, PriceDec: 2, Price: int(price), Count: int(req.Quantity), Time: m.nowUnix}
		m.mu.Unlock()
		m.writeEnvelope(w, fmt.Sprintf(`{"orderID":%q}`, id))
	case "/api/claw/mockTrading/cancel":
		var req struct {
			OrderID string `json:"orderId"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad cancel body", http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		if o, ok := m.orders[req.OrderID]; ok {
			o.Status = 8
		}
		m.mu.Unlock()
		m.writeEnvelope(w, `{"rmsg":"ok"}`)
	default:
		http.NotFound(w, r)
	}
}

func (m *mxFakeServer) markFilled(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.orders[id]; ok {
		o.Status = 4
		o.TradeCount = o.Count
		o.TradePrice = o.Price
	}
}

func (m *mxFakeServer) orderIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.orders))
	for id := range m.orders {
		out = append(out, id)
	}
	return out
}

type e2eStack struct {
	st     *store.Store
	acct   *account.Service
	eng    *engine.Engine
	clk    *clock.Fake
	mf     *marketfake.Fake
	cfg    config.Config
	apiSrv *httptest.Server
}

func writeE2EKeyFiles(t *testing.T, dir string) (*account.Keyring, *account.Keyring) {
	t.Helper()
	write := func(name, id string) string {
		key := sha256.Sum256([]byte("pactum-e2e:" + id))
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(id+"="+base64.StdEncoding.EncodeToString(key[:])+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	encPath := write("enc.keys", "enc_v1")
	fpPath := write("fp.keys", "fp_v1")
	enc, err := account.ReadKeyFile(encPath, "PACTUM_MASTER_KEY_", "dev", "enc_v1")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := account.ReadKeyFile(fpPath, "PACTUM_FINGERPRINT_KEY_", "dev", "fp_v1")
	if err != nil {
		t.Fatal(err)
	}
	return enc, fp
}

func newE2EStack(t *testing.T, st *store.Store, enc, fp *account.Keyring, clk *clock.Fake, mf *marketfake.Fake, baseURL string, cfg config.Config, logger *slog.Logger) *e2eStack {
	t.Helper()
	factory := func(kind contract.BrokerType) (broker.Broker, error) {
		return miaoxiang.NewAdapter(miaoxiang.Config{BaseURL: baseURL, Timeout: 5 * time.Second, Clock: clk}), nil
	}
	acct := account.NewService(st, enc, fp, clk, factory, account.Limits{LoginFailThreshold: 5, LoginHardLimit: 20, CooldownBase: time.Minute, CooldownMax: 15 * time.Minute})
	eng := engine.New(st, acct, mf, mf, clk, cfg.Engine, logger)
	srv := api.NewServer(cfg, eng, acct, st, clk, logger)
	return &e2eStack{st: st, acct: acct, eng: eng, clk: clk, mf: mf, cfg: cfg, apiSrv: httptest.NewServer(srv.Handler())}
}

func (e *e2eStack) do(t *testing.T, method, path, body, apiKey string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.apiSrv.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestMiaoxiangFullFlowAPIServer(t *testing.T) {
	dsn := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if dsn == "" {
		if os.Getenv("PACTUM_TEST_REQUIRE_DB") == "1" {
			t.Fatal("PACTUM_TEST_MYSQL_DSN is required")
		}
		t.Skip("integration: PACTUM_TEST_MYSQL_DSN not set")
	}
	apiKey := "e2e-miaoxiang-api-key"
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	fake := newMXFakeServer(apiKey, now)
	brokerSrv := httptest.NewServer(fake)
	defer brokerSrv.Close()

	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	enc, fp := writeE2EKeyFiles(t, t.TempDir())
	clk := clock.NewFake(now)
	mf := marketfake.New()
	mf.SetCalendar([]time.Time{time.Date(2026, 12, 31, 0, 0, 0, 0, market.BeijingLocation()), time.Date(2027, 1, 1, 0, 0, 0, 0, market.BeijingLocation())}, nil)
	off := false
	mf.SetInfo(market.SecurityInfo{Symbol: "600519.SH", Board: market.BoardMain, TickCents: 1, PreCloseCents: 160000})
	mf.SetQuote(market.Quote{Symbol: "600519.SH", TradeDate: "2026-12-31", Last: 165000, Ask1: 165100, Bid1: 164900, Suspended: &off, ObservedAt: now})
	cfg := *config.Default()
	cfg.Mode = "dev"
	cfg.DB.DSN = dsn
	cfg.HTTP.Listen = "127.0.0.1:0"
	cfg.HTTP.RateLimit.CallerPerMinute = 600
	cfg.HTTP.RateLimit.CallerBurst = 100
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	stack := newE2EStack(t, st, enc, fp, clk, mf, brokerSrv.URL, cfg, logger)
	defer stack.apiSrv.Close()
	ctx := context.Background()
	if err := stack.eng.RefreshCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	keyA, keyB := "e2e-operator-a", "e2e-operator-b"
	if err := st.CreateCaller(ctx, "clr_mx_a", sha256.Sum256([]byte(keyA)), now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCaller(ctx, "clr_mx_b", sha256.Sum256([]byte(keyB)), now); err != nil {
		t.Fatal(err)
	}

	// Account create/reopen and cross-caller isolation.
	accBody := `{"broker_type":"miaoxiang","client_account_id":"mx-e2e","credentials":{"api_key":"` + apiKey + `"}}`
	status, b := stack.do(t, "POST", "/v1/accounts", accBody, keyA)
	if status != 201 {
		t.Fatalf("create account status=%d body=%s", status, b)
	}
	var accResp struct {
		AccountKey string `json:"account_key"`
	}
	if err := json.Unmarshal(b, &accResp); err != nil || accResp.AccountKey == "" {
		t.Fatalf("account response: %s err=%v", b, err)
	}
	status, _ = stack.do(t, "POST", "/v1/accounts", accBody, keyA)
	if status != 200 {
		t.Fatalf("reopen account status=%d", status)
	}
	if status, _ := stack.do(t, "GET", "/v1/accounts/"+accResp.AccountKey, "", keyA); status != 200 {
		t.Fatalf("owner account get status=%d", status)
	}
	if status, _ := stack.do(t, "GET", "/v1/accounts/"+accResp.AccountKey, "", keyB); status != 404 {
		t.Fatalf("cross-caller account get status=%d, want 404", status)
	}

	// Buy contract: rejected direction signal, accepted signal/order, fill.
	contractBody := `{"client_contract_id":"mx-buy","type":"buy","account_key":"` + accResp.AccountKey + `","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":1650.00}}`
	status, b = stack.do(t, "POST", "/v1/contracts", contractBody, keyA)
	if status != 201 {
		t.Fatalf("create contract status=%d body=%s", status, b)
	}
	var ctrResp struct {
		ContractID string `json:"contract_id"`
	}
	if err := json.Unmarshal(b, &ctrResp); err != nil || ctrResp.ContractID == "" {
		t.Fatalf("contract response: %s err=%v", b, err)
	}
	if status, _ := stack.do(t, "POST", "/v1/contracts", contractBody, keyA); status != 200 {
		t.Fatalf("contract replay status=%d", status)
	}
	status, b = stack.do(t, "POST", "/v1/contracts/"+ctrResp.ContractID+"/signals", `{"signal_id":"sig-sell","kind":"sell","occurred_at":"2026-12-31T10:00:00+08:00"}`, keyA)
	if status != 200 {
		t.Fatalf("sell signal status=%d body=%s", status, b)
	}
	var sigResp struct {
		Result     string `json:"result"`
		ReasonCode string `json:"reason_code"`
	}
	_ = json.Unmarshal(b, &sigResp)
	if sigResp.Result != "rejected" || sigResp.ReasonCode != "DIRECTION_MISMATCH" {
		t.Fatalf("sell signal response: %s", b)
	}
	status, b = stack.do(t, "POST", "/v1/contracts/"+ctrResp.ContractID+"/signals", `{"signal_id":"sig-buy","kind":"buy","occurred_at":"2026-12-31T10:00:00+08:00"}`, keyA)
	if status != 200 {
		t.Fatalf("buy signal status=%d body=%s", status, b)
	}
	_ = json.Unmarshal(b, &sigResp)
	if sigResp.Result != "accepted" {
		t.Fatalf("buy signal response: %s", b)
	}
	ids := fake.orderIDs()
	if len(ids) != 1 {
		t.Fatalf("fake broker orders = %v, want 1", ids)
	}
	status, b = stack.do(t, "GET", "/v1/contracts/"+ctrResp.ContractID+"/orders", "", keyA)
	if status != 200 || !strings.Contains(string(b), `"status":"submitted"`) {
		t.Fatalf("orders after submit status=%d body=%s", status, b)
	}
	fake.markFilled(ids[0])
	stack.eng.PollOrdersOnce(ctx)
	status, b = stack.do(t, "GET", "/v1/contracts/"+ctrResp.ContractID+"/orders", "", keyA)
	if status != 200 || !strings.Contains(string(b), `"status":"filled"`) {
		t.Fatalf("orders after fill status=%d body=%s logs=%s", status, b, logBuf.String())
	}
	if status, _ := stack.do(t, "GET", "/v1/contracts/"+ctrResp.ContractID, "", keyB); status != 404 {
		t.Fatalf("cross-caller contract get status=%d", status)
	}
	if status, _ := stack.do(t, "GET", "/v1/contracts/"+ctrResp.ContractID+"/orders", "", keyB); status != 404 {
		t.Fatalf("cross-caller orders get status=%d", status)
	}

	// Cancel flow through cancel_after_seconds + polling.
	cancelBody := `{"client_contract_id":"mx-cancel","type":"buy","account_key":"` + accResp.AccountKey + `","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":1650.00},"cancel_after_seconds":1}`
	status, b = stack.do(t, "POST", "/v1/contracts", cancelBody, keyA)
	if status != 201 {
		t.Fatalf("create cancel contract status=%d body=%s", status, b)
	}
	var cancelCtr struct {
		ContractID string `json:"contract_id"`
	}
	_ = json.Unmarshal(b, &cancelCtr)
	status, b = stack.do(t, "POST", "/v1/contracts/"+cancelCtr.ContractID+"/signals", `{"signal_id":"sig-cancel","kind":"buy","occurred_at":"2026-12-31T10:00:00+08:00"}`, keyA)
	if status != 200 {
		t.Fatalf("cancel signal status=%d body=%s", status, b)
	}
	clk.Advance(5 * time.Second)
	stack.eng.PollOrdersOnce(ctx)
	stack.eng.PollOrdersOnce(ctx)
	status, b = stack.do(t, "GET", "/v1/contracts/"+cancelCtr.ContractID+"/orders", "", keyA)
	if status != 200 || !strings.Contains(string(b), `"status":"canceled"`) {
		t.Fatalf("orders after cancel status=%d body=%s", status, b)
	}

	// Queue flow on repeat contract.
	repeatBody := `{"client_contract_id":"mx-repeat","type":"repeat_buy","account_key":"` + accResp.AccountKey + `","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":1650.00},"params":{"max_count":2,"inflight_policy":"queue"}}`
	status, b = stack.do(t, "POST", "/v1/contracts", repeatBody, keyA)
	if status != 201 {
		t.Fatalf("create repeat contract status=%d body=%s", status, b)
	}
	var repeatCtr struct {
		ContractID string `json:"contract_id"`
	}
	_ = json.Unmarshal(b, &repeatCtr)
	status, b = stack.do(t, "POST", "/v1/contracts/"+repeatCtr.ContractID+"/signals", `{"signal_id":"sig-r1","kind":"buy","occurred_at":"2026-12-31T10:00:00+08:00"}`, keyA)
	if status != 200 || !strings.Contains(string(b), `"result":"accepted"`) {
		t.Fatalf("repeat signal 1 status=%d body=%s", status, b)
	}
	status, b = stack.do(t, "POST", "/v1/contracts/"+repeatCtr.ContractID+"/signals", `{"signal_id":"sig-r2","kind":"buy","occurred_at":"2026-12-31T10:00:00+08:00"}`, keyA)
	if status != 200 || !strings.Contains(string(b), `"result":"queued"`) {
		t.Fatalf("repeat signal 2 status=%d body=%s", status, b)
	}

	// Events + cursor and cross-caller isolation.
	status, b = stack.do(t, "GET", "/v1/events?after=ev_000000&limit=200", "", keyA)
	if status != 200 {
		t.Fatalf("events status=%d body=%s", status, b)
	}
	var evResp struct {
		Items []struct {
			Type string `json:"type"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(b, &evResp); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, it := range evResp.Items {
		seen[it.Type] = true
	}
	for _, want := range []string{"contract.created", "signal.accepted", "order.submitted", "order.filled", "order.canceled", "signal.queued"} {
		if !seen[want] {
			t.Fatalf("events missing %s: %s", want, b)
		}
	}
	if evResp.NextCursor == "" {
		t.Fatalf("events missing next_cursor: %s", b)
	}
	if status, _ := stack.do(t, "GET", "/v1/events?contract_id="+ctrResp.ContractID, "", keyB); status != 404 {
		t.Fatalf("cross-caller event filter status=%d", status)
	}

	// Restart auto-recovery with new service/engine instance.
	stack2 := newE2EStack(t, st, enc, fp, clk, mf, brokerSrv.URL, cfg, logger)
	defer stack2.apiSrv.Close()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := stack2.eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer stack2.eng.Stop()
	if !stack2.eng.WaitRecovered(contract.AccountKey(accResp.AccountKey), 3*time.Second) {
		t.Fatal("account did not recover after restart")
	}
	if status, b := stack2.do(t, "GET", "/v1/accounts/"+accResp.AccountKey, "", keyA); status != 200 || strings.Contains(string(b), apiKey) {
		t.Fatalf("account after restart status=%d body=%s", status, b)
	}

	// Invalid API key fails account creation without creating an account.
	fake.rejectAuth = true
	badBody := `{"broker_type":"miaoxiang","client_account_id":"mx-bad","credentials":{"api_key":"bad-key"}}`
	status, b = stack.do(t, "POST", "/v1/accounts", badBody, keyB)
	if status < 400 || status >= 500 {
		t.Fatalf("bad key account create status=%d body=%s", status, b)
	}
	fake.rejectAuth = false

	if strings.Contains(logBuf.String(), apiKey) {
		t.Fatalf("logs leaked API key: %s", logBuf.String())
	}
}
