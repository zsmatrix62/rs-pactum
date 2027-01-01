package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/api"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestGatePReadOnlyEndpoints(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2027, 1, 4, 10, 0, 0, 0, market.BeijingLocation())
	clk := clock.NewFake(now)
	dir := t.TempDir()
	enc, err := account.ReadKeyFile(writeKeyFile(t, dir, "master.keys", "enc_v1"), "enc_v1")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := account.ReadKeyFile(writeKeyFile(t, dir, "fingerprint.keys", "fp_v1"), "fp_v1")
	if err != nil {
		t.Fatal(err)
	}
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{
		HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true,
		RichSnapshot: true, OrderHistory: true, TradeHistory: true, Fees: true,
	})
	mx := brokerfake.New(broker.KindMiaoxiang, broker.Capabilities{CancelIsAsync: true, RichSnapshot: true})
	factory := func(kind contract.BrokerType) (broker.Broker, error) {
		if kind == contract.BrokerMiaoxiang {
			return mx, nil
		}
		return bf, nil
	}
	acctSvc := account.NewService(st, enc, fp, clk, factory, account.Limits{})
	cfg := config.Default()
	cfg.Mode = "dev"
	cfg.DB.DSN = testkit.TestDSN(t)
	callerID := contract.CallerID("clr_gatep")
	apiKey := "pk_gatep_secret_key"
	hash := sha256.Sum256([]byte(apiKey))
	if err := st.CreateCaller(ctx, callerID, hash, now); err != nil {
		t.Fatal(err)
	}
	otherCaller := contract.CallerID("clr_other")
	otherKey := "pk_other_secret_key"
	otherHash := sha256.Sum256([]byte(otherKey))
	if err := st.CreateCaller(ctx, otherCaller, otherHash, now); err != nil {
		t.Fatal(err)
	}
	// Trading calendar covering the stats lookback window.
	days := []time.Time{
		time.Date(2026, 12, 29, 0, 0, 0, 0, market.BeijingLocation()),
		time.Date(2026, 12, 30, 0, 0, 0, 0, market.BeijingLocation()),
		time.Date(2026, 12, 31, 0, 0, 0, 0, market.BeijingLocation()),
		time.Date(2027, 1, 4, 0, 0, 0, 0, market.BeijingLocation()),
		time.Date(2027, 1, 5, 0, 0, 0, 0, market.BeijingLocation()),
	}
	if err := st.ReplaceCalendar(ctx, days,
		time.Date(2026, 1, 1, 0, 0, 0, 0, market.BeijingLocation()),
		time.Date(2027, 1, 5, 0, 0, 0, 0, market.BeijingLocation()), now.UTC()); err != nil {
		t.Fatal(err)
	}
	server := api.NewServer(*cfg, nil, acctSvc, st, clk, nil)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	do := func(key, method, path, body string) (*http.Response, []byte) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = bytes.NewBufferString(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}
	resp, b := do(apiKey, "POST", "/v1/accounts", `{"broker_type":"emtl","client_account_id":"gatep-1","credentials":{"username":"u","password":"p"}}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account status=%d body=%s", resp.StatusCode, b)
	}
	var acc struct {
		AccountKey string `json:"account_key"`
	}
	if err := json.Unmarshal(b, &acc); err != nil {
		t.Fatal(err)
	}
	accountKey := acc.AccountKey
	if accountKey == "" {
		t.Fatalf("empty account key: %s", b)
	}
	// Link a pactum order row to broker order 20261231_C.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO pctm_orders
		(order_id, contract_id, seq, account_key, symbol, side, qty, limit_price_cents, price_mode, params_json, trade_date, status, filled_qty, broker_order_id, broker_order_no, broker_order_date, created_at, updated_at)
		VALUES ('ord_link', 'ctr_test', 1, ?, '600519.SH', 'buy', 100, 165000, 'limit', '{}', '2026-12-31', 'filled', 100, '20261231_C', 'C', '2026-12-31', ?, ?)`, accountKey, now.UTC(), now.UTC())
	if err != nil {
		t.Fatal(err)
	}
	// Snapshot response (served twice because the second call hits cache).
	total := int64(10514469)
	mv := int64(6161068)
	float := int64(1398913)
	mvPos := int64(2173600)
	cost := broker.PriceMicros(16076000)
	last := broker.PriceMicros(16720000)
	pnl := int64(83700)
	bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{
		CashCents: 4353391, TotalAssetsCents: &total, MarketValueCents: &mv, FloatingPnLCents: &float,
		Positions:  []broker.Position{{Symbol: "002935.SZ", Name: "天奥电子", TotalQty: 1300, SellableQty: 1300, MarketValueCents: &mvPos, LastPriceMicros: &last, CostPriceMicros: &cost, PositionPnLCents: &pnl}},
		ObservedAt: now,
	}})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/snapshot", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("snapshot status=%d body=%s", resp.StatusCode, b)
	}
	var snap map[string]any
	_ = json.Unmarshal(b, &snap)
	if snap["total_assets_cents"].(float64) != 10514469 || snap["cash_cents"].(float64) != 4353391 {
		t.Fatalf("snapshot = %s", b)
	}
	pos := snap["positions"].([]any)[0].(map[string]any)
	if pos["symbol"] != "002935.SZ" || pos["name"] != "天奥电子" || pos["cost_price"].(float64) != 16.076 || pos["last_price"].(float64) != 16.72 {
		t.Fatalf("position = %v", pos)
	}
	if _, ok := snap["today_pnl_cents"]; !ok || snap["today_pnl_cents"] != nil {
		t.Fatalf("today_pnl_cents must be null: %s", b)
	}
	// Cached snapshot must not call broker again.
	if len(bf.CallsOf(brokerfake.MethodSnapshot)) != 1 {
		t.Fatalf("snapshot calls = %d", len(bf.CallsOf(brokerfake.MethodSnapshot)))
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/snapshot", "")
	if resp.StatusCode != http.StatusOK || len(bf.CallsOf(brokerfake.MethodSnapshot)) != 1 {
		t.Fatalf("cached snapshot status=%d calls=%d", resp.StatusCode, len(bf.CallsOf(brokerfake.MethodSnapshot)))
	}
	clk.Advance(4 * time.Second)
	bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 1, ObservedAt: now.Add(4 * time.Second)}})
	resp, _ = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/snapshot", "")
	if resp.StatusCode != http.StatusOK || len(bf.CallsOf(brokerfake.MethodSnapshot)) != 2 {
		t.Fatalf("refresh snapshot status=%d calls=%d", resp.StatusCode, len(bf.CallsOf(brokerfake.MethodSnapshot)))
	}

	// Orders: descending pagination with link lookup and external order.
	t1 := time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
	t2 := t1.Add(time.Minute)
	t3 := t1.Add(2 * time.Minute)
	ordResp := broker.OrderList{Complete: true, Items: []broker.RemoteOrder{
		{Ref: broker.OrderRef{ID: "20261231_A", ShortID: "A", Date: "20261231", Symbol: "000001.SZ"}, Symbol: "000001.SZ", Name: "平安银行", Side: broker.SideSell, Qty: 100, LimitPriceCents: ptrCents(1000), Status: broker.StatusCanceled, RawStatus: "已撤", OrderTime: t1},
		{Ref: broker.OrderRef{ID: "20261231_B", ShortID: "B", Date: "20261231", Symbol: "600519.SH"}, Symbol: "600519.SH", Name: "贵州茅台", Side: broker.SideBuy, Qty: 200, FilledQty: 100, LimitPriceCents: ptrCents(165000), AvgPriceCents: ptrCents(165050), AvgPriceMicros: ptrMicros(1650500000), Status: broker.StatusPartiallyFilled, RawStatus: "部成", OrderTime: t2},
		{Ref: broker.OrderRef{ID: "20261231_C", ShortID: "C", Date: "20261231", Symbol: "600519.SH"}, Symbol: "600519.SH", Name: "贵州茅台", Side: broker.SideBuy, Qty: 100, FilledQty: 100, LimitPriceCents: ptrCents(166000), AvgPriceCents: ptrCents(166000), AvgPriceMicros: ptrMicros(1660000000), Status: broker.StatusFilled, RawStatus: "已成", OrderTime: t3},
	}}
	bf.EnqueueOrders(brokerfake.OrdersResp{List: ordResp})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?from=2026-12-31&to=2026-12-31&limit=2", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("orders page1 status=%d body=%s", resp.StatusCode, b)
	}
	var page1 struct {
		Items []struct {
			BrokerOrderID string   `json:"broker_order_id"`
			ContractID    *string  `json:"contract_id"`
			AvgPrice      *float64 `json:"avg_price"`
			TradeDate     string   `json:"trade_date"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(b, &page1); err != nil {
		t.Fatal(err)
	}
	if len(page1.Items) != 2 || page1.Items[0].BrokerOrderID != "20261231_C" || page1.Items[1].BrokerOrderID != "20261231_B" || page1.NextCursor == nil {
		t.Fatalf("orders page1 = %s", b)
	}
	if page1.Items[0].ContractID == nil || *page1.Items[0].ContractID != "ctr_test" || page1.Items[1].ContractID != nil {
		t.Fatalf("orders link = %s", b)
	}
	if page1.Items[1].AvgPrice == nil || *page1.Items[1].AvgPrice != 1650.5 {
		t.Fatalf("avg price = %s", b)
	}
	ordRespPage2 := broker.OrderList{Complete: true, Items: append([]broker.RemoteOrder{{
		Ref: broker.OrderRef{ID: "20261231_D", ShortID: "D", Date: "20261231", Symbol: "600519.SH"}, Symbol: "600519.SH", Name: "贵州茅台", Side: broker.SideBuy, Qty: 100, LimitPriceCents: ptrCents(167000), Status: broker.StatusSubmitted, RawStatus: "已报", OrderTime: t3.Add(time.Minute),
	}}, ordResp.Items...)}
	bf.EnqueueOrders(brokerfake.OrdersResp{List: ordRespPage2})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?from=2026-12-31&to=2026-12-31&limit=2&cursor="+*page1.NextCursor, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("orders page2 status=%d body=%s", resp.StatusCode, b)
	}
	var page2 struct {
		Items []struct {
			BrokerOrderID string `json:"broker_order_id"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	_ = json.Unmarshal(b, &page2)
	if len(page2.Items) != 1 || page2.Items[0].BrokerOrderID != "20261231_A" || page2.NextCursor != nil {
		t.Fatalf("orders page2 = %s", b)
	}

	// Trades with fees and missing broker trade number.
	amt1 := int64(501900)
	feeTotal := int64(500)
	comm := int64(500)
	zero := int64(0)
	tr := broker.TradeList{Complete: true, Items: []broker.RemoteFill{
		{Ref: broker.OrderRef{ID: "20261231_C", ShortID: "C", Date: "20261231", Symbol: "600519.SH"}, TradeID: "T1", BrokerTradeNo: "T1", Symbol: "600519.SH", Name: "贵州茅台", Side: broker.SideBuy, PriceCents: 167300, PriceMicros: 16730000, Qty: 300, AmountCents: &amt1, TradedAt: time.Date(2026, 12, 31, 14, 52, 24, 0, market.BeijingLocation()), Fees: &broker.FillFees{CommissionCents: &comm, StampTaxCents: &zero, TransferFeeCents: &zero, OtherFeeCents: &zero, TotalCents: &feeTotal}},
		{Ref: broker.OrderRef{ID: "20261231_X", ShortID: "X", Date: "20261231", Symbol: "920076.BJ"}, TradeID: "~fallback", Symbol: "920076.BJ", Name: "某北交", Side: broker.SideBuy, PriceCents: 107600, PriceMicros: 10760000, Qty: 100, TradedAt: time.Date(2026, 12, 31, 15, 0, 0, 0, market.BeijingLocation())},
	}}
	bf.EnqueueTrades(brokerfake.TradesResp{List: tr})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/trades?from=2026-12-31&to=2026-12-31", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trades status=%d body=%s", resp.StatusCode, b)
	}
	var tradesResp struct {
		Items []struct {
			TradeID       string  `json:"trade_id"`
			BrokerTradeNo *string `json:"broker_trade_no"`
			ContractID    *string `json:"contract_id"`
			Price         float64 `json:"price"`
			Fees          *struct {
				TotalCents *int64 `json:"total_cents"`
			} `json:"fees"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &tradesResp); err != nil {
		t.Fatal(err)
	}
	if len(tradesResp.Items) != 2 || tradesResp.Items[0].TradeID != "~fallback" || tradesResp.Items[0].BrokerTradeNo != nil || tradesResp.Items[0].Fees != nil {
		t.Fatalf("trades = %s", b)
	}
	if tradesResp.Items[1].TradeID != "T1" || tradesResp.Items[1].Price != 16.73 || tradesResp.Items[1].ContractID == nil || *tradesResp.Items[1].ContractID != "ctr_test" || tradesResp.Items[1].Fees == nil || tradesResp.Items[1].Fees.TotalCents == nil || *tradesResp.Items[1].Fees.TotalCents != 500 {
		t.Fatalf("trades = %s", b)
	}

	// Incomplete broker data and unknown fill side fail closed.
	bf.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: false}})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?from=2026-12-31&to=2026-12-31", "")
	if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(b, []byte("BROKER_DATA_INCOMPLETE")) {
		t.Fatalf("incomplete orders status=%d body=%s", resp.StatusCode, b)
	}
	bf.EnqueueTrades(brokerfake.TradesResp{List: broker.TradeList{Complete: true, Items: []broker.RemoteFill{{
		Ref: broker.OrderRef{ID: "20261231_U", ShortID: "U", Date: "20261231", Symbol: "600519.SH"}, TradeID: "TU", Symbol: "600519.SH", Side: broker.SideOther, PriceMicros: 10000000, Qty: 100, TradedAt: time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation()),
	}}}})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/trades?from=2026-12-31&to=2026-12-31", "")
	if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(b, []byte("BROKER_DATA_INCOMPLETE")) {
		t.Fatalf("unknown-side trades status=%d body=%s", resp.StatusCode, b)
	}

	// Stats: FIFO across two fills, fees, zero-activity trading day.
	buyPrice := broker.PriceMicros(10000000)
	sellPrice := broker.PriceMicros(11000000)
	buyFee := int64(500)
	sellFee := int64(900)
	statsTrades := broker.TradeList{Complete: true, Items: []broker.RemoteFill{
		{Ref: broker.OrderRef{ID: "20261230_b", ShortID: "b", Date: "20261230", Symbol: "600519.SH"}, TradeID: "S1", BrokerTradeNo: "S1", Symbol: "600519.SH", Side: broker.SideBuy, PriceMicros: buyPrice, Qty: 100, TradedAt: time.Date(2026, 12, 30, 10, 0, 0, 0, market.BeijingLocation()), Fees: &broker.FillFees{TotalCents: &buyFee}},
		{Ref: broker.OrderRef{ID: "20261231_s", ShortID: "s", Date: "20261231", Symbol: "600519.SH"}, TradeID: "S2", BrokerTradeNo: "S2", Symbol: "600519.SH", Side: broker.SideSell, PriceMicros: sellPrice, Qty: 100, TradedAt: time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation()), Fees: &broker.FillFees{TotalCents: &sellFee}},
	}}
	bf.EnqueueTrades(brokerfake.TradesResp{List: statsTrades})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/stats?range=3", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats status=%d body=%s", resp.StatusCode, b)
	}
	var statsResp struct {
		Window           string `json:"window"`
		RealizedPnLCents int64  `json:"realized_pnl_cents"`
		Wins             int    `json:"wins"`
		FeesCents        *int64 `json:"fees_cents"`
		MaxDrawdownCents int64  `json:"max_drawdown_cents"`
		Range            struct {
			From        string `json:"from"`
			To          string `json:"to"`
			TradingDays int    `json:"trading_days"`
		} `json:"range"`
		Daily []struct {
			Date             string `json:"date"`
			RealizedPnLCents int64  `json:"realized_pnl_cents"`
			FeesCents        *int64 `json:"fees_cents"`
		} `json:"daily"`
	}
	if err := json.Unmarshal(b, &statsResp); err != nil {
		t.Fatal(err)
	}
	if statsResp.Window != "3" || statsResp.RealizedPnLCents != 10000 || statsResp.Wins != 1 || statsResp.FeesCents == nil || *statsResp.FeesCents != 1400 {
		t.Fatalf("stats = %s", b)
	}
	if statsResp.Range.From != "2026-12-30" || statsResp.Range.To != "2027-01-04" || statsResp.Range.TradingDays != 3 || len(statsResp.Daily) != 3 {
		t.Fatalf("stats range = %s", b)
	}
	if statsResp.Daily[0].RealizedPnLCents != 0 || statsResp.Daily[1].RealizedPnLCents != 10000 || statsResp.Daily[2].RealizedPnLCents != 0 {
		t.Fatalf("stats daily = %s", b)
	}
	bf.EnqueueTrades(brokerfake.TradesResp{List: statsTrades})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/stats?range=all", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats all status=%d body=%s", resp.StatusCode, b)
	}
	_ = json.Unmarshal(b, &statsResp)
	if statsResp.Window != "all" || statsResp.Range.From != "2026-12-30" || statsResp.Range.To != "2027-01-04" || statsResp.RealizedPnLCents != 10000 || statsResp.FeesCents == nil || *statsResp.FeesCents != 1400 {
		t.Fatalf("stats all = %s", b)
	}

	// Read calls must not trigger extra logins.
	if n := len(bf.CallsOf(brokerfake.MethodLogin)); n != 1 {
		t.Fatalf("login calls = %d, want 1", n)
	}
	// Validation and isolation checks.
	resp, b = do(otherKey, "GET", "/v1/accounts/"+accountKey+"/snapshot", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross caller snapshot status=%d body=%s", resp.StatusCode, b)
	}
	for _, path := range []string{"/orders", "/trades", "/stats"} {
		resp, b = do(otherKey, "GET", "/v1/accounts/"+accountKey+path, "")
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("cross caller %s status=%d body=%s", path, resp.StatusCode, b)
		}
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?cursor=bad", "")
	if resp.StatusCode != http.StatusBadRequest || !bytes.Contains(b, []byte("INVALID_CURSOR")) {
		t.Fatalf("bad cursor status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?from=2026-12-31", "")
	if resp.StatusCode != http.StatusBadRequest || !bytes.Contains(b, []byte("VALIDATION_ERROR")) {
		t.Fatalf("from-only status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/orders?symbol=bad", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad symbol status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/snapshot?x=1", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown query status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/stats?range=10", "")
	if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(b, []byte("CALENDAR_UNAVAILABLE")) {
		t.Fatalf("insufficient calendar stats status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+accountKey+"/stats?range=x", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad stats range status=%d body=%s", resp.StatusCode, b)
	}

	// Miaoxiang capability gap is explicit (501).
	resp, b = do(apiKey, "POST", "/v1/accounts", `{"broker_type":"miaoxiang","client_account_id":"gatep-mx","credentials":{"api_key":"mx-key"}}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create mx account status=%d body=%s", resp.StatusCode, b)
	}
	var mxAcc struct {
		AccountKey string `json:"account_key"`
	}
	_ = json.Unmarshal(b, &mxAcc)
	mxCash := int64(100000000)
	mx.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: broker.AccountSnapshot{CashCents: mxCash, ObservedAt: now}})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+mxAcc.AccountKey+"/snapshot", "")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(b, []byte("100000000")) {
		t.Fatalf("mx snapshot status=%d body=%s", resp.StatusCode, b)
	}
	mx.EnqueueOrders(brokerfake.OrdersResp{List: broker.OrderList{Complete: true}})
	resp, b = do(apiKey, "GET", "/v1/accounts/"+mxAcc.AccountKey+"/orders", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mx today orders status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+mxAcc.AccountKey+"/orders?from=2026-12-31&to=2026-12-31", "")
	if resp.StatusCode != http.StatusNotImplemented || !bytes.Contains(b, []byte("CAPABILITY_UNSUPPORTED")) {
		t.Fatalf("mx history orders status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+mxAcc.AccountKey+"/trades", "")
	if resp.StatusCode != http.StatusNotImplemented || !bytes.Contains(b, []byte("CAPABILITY_UNSUPPORTED")) {
		t.Fatalf("mx trades status=%d body=%s", resp.StatusCode, b)
	}
	resp, b = do(apiKey, "GET", "/v1/accounts/"+mxAcc.AccountKey+"/stats", "")
	if resp.StatusCode != http.StatusNotImplemented || !bytes.Contains(b, []byte("CAPABILITY_UNSUPPORTED")) {
		t.Fatalf("mx stats status=%d body=%s", resp.StatusCode, b)
	}
}

func ptrCents(v int64) *broker.PriceCents   { p := broker.PriceCents(v); return &p }
func ptrMicros(v int64) *broker.PriceMicros { p := broker.PriceMicros(v); return &p }
