package miaoxiang

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestRustParityEnvelopeReply(t *testing.T) {
	t.Run("non-string message is serialized and missing code is non-success", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(`{"code":500,"message":{"detail":"busy"},"data":null}`), nil
		})
		_, err := h.adapter.Snapshot(context.Background())
		be := requireBrokerErr(t, err, broker.ErrBrokerAPI)
		if !strings.Contains(be.RawSummary, `{"detail":"busy"}`) {
			t.Fatalf("raw summary=%q", be.RawSummary)
		}
	})
	t.Run("numeric code formatting only accepts exact 200 or 0", func(t *testing.T) {
		for _, body := range []string{
			`{"code":200.0,"message":"ok","data":null}`,
			`{"code":"200.0","data":null}`,
			`{"code":201,"data":null}`,
			`{"code":true,"data":null}`,
		} {
			h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
				return jsonResponse(body), nil
			})
			_, err := h.adapter.Snapshot(context.Background())
			requireBrokerErr(t, err, broker.ErrBrokerAPI)
		}
	})
	t.Run("null message becomes empty", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(`{"code":500,"message":null,"data":null}`), nil
		})
		_, err := h.adapter.Snapshot(context.Background())
		be := requireBrokerErr(t, err, broker.ErrBrokerAPI)
		if be.RawSummary != "妙想持仓查询失败" {
			t.Fatalf("raw summary=%q", be.RawSummary)
		}
	})
	t.Run("valid JSON non-object is a non-success reply", func(t *testing.T) {
		for _, body := range []string{`[]`, `123`, `"x"`, `true`} {
			h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
				return jsonResponse(body), nil
			})
			_, err := h.adapter.Snapshot(context.Background())
			requireBrokerErr(t, err, broker.ErrBrokerAPI)
		}
	})
}

func TestRustParityQuoteCache(t *testing.T) {
	t.Run("positions cached for two seconds", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		h.clk.Advance(1900 * time.Millisecond)
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatalf("snapshot cached: %v", err)
		}
		if len(h.requests()) != 1 {
			t.Fatalf("cached snapshot issued requests: %d", len(h.requests()))
		}
		h.clk.Advance(200 * time.Millisecond)
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatalf("snapshot refresh: %v", err)
		}
		if len(h.requests()) != 2 {
			t.Fatalf("expired cache issued requests: %d", len(h.requests()))
		}
	})

	t.Run("orders cache shared by trades and refreshed after ttl", func(t *testing.T) {
		ts := time.Date(2026, 12, 31, 10, 0, 0, 0, beijingLocation).Unix()
		body := ordersEnvelope(orderJSON("o1", "600000", 4, 1, 2, 1234, 100, 100, 1234, ts))
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(body), nil
		})
		if _, err := h.adapter.Orders(context.Background(), broker.OrderQuery{}); err != nil {
			t.Fatalf("orders: %v", err)
		}
		if _, err := h.adapter.Trades(context.Background(), broker.TradeQuery{}); err != nil {
			t.Fatalf("trades: %v", err)
		}
		if len(h.requests()) != 1 {
			t.Fatalf("orders/trades should share cache, requests=%d", len(h.requests()))
		}
		h.clk.Advance(2 * time.Second)
		if _, err := h.adapter.Orders(context.Background(), broker.OrderQuery{}); err != nil {
			t.Fatalf("orders refresh: %v", err)
		}
		if len(h.requests()) != 2 {
			t.Fatalf("expired orders cache requests=%d", len(h.requests()))
		}
	})

	t.Run("submit invalidates positions and orders cache", func(t *testing.T) {
		ts := time.Date(2026, 12, 31, 10, 0, 0, 0, beijingLocation).Unix()
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			switch req.URL.Path {
			case "/base/api/claw/mockTrading/positions":
				return jsonResponse(fixture(t, "positions_ok.json")), nil
			case "/base/api/claw/mockTrading/orders":
				return jsonResponse(ordersEnvelope(orderJSON("o1", "600000", 2, 1, 2, 1234, 100, 0, 0, ts))), nil
			case "/base/api/claw/mockTrading/trade":
				return jsonResponse(fixture(t, "trade_ok.json")), nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
		})
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Orders(context.Background(), broker.OrderQuery{}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1234}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Orders(context.Background(), broker.OrderQuery{}); err != nil {
			t.Fatal(err)
		}
		paths := make([]string, 0, len(h.requests()))
		for _, r := range h.requests() {
			paths = append(paths, r.path)
		}
		want := "/base/api/claw/mockTrading/positions,/base/api/claw/mockTrading/orders,/base/api/claw/mockTrading/trade,/base/api/claw/mockTrading/positions,/base/api/claw/mockTrading/orders"
		if strings.Join(paths, ",") != want {
			t.Fatalf("paths=%v", paths)
		}
	})

	t.Run("cancel invalidates quote cache before request", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			switch req.URL.Path {
			case "/base/api/claw/mockTrading/positions":
				return jsonResponse(fixture(t, "positions_ok.json")), nil
			case "/base/api/claw/mockTrading/cancel":
				return jsonResponse(`{"code":200,"data":{}}`), nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
		})
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.requests()) != 3 {
			t.Fatalf("requests=%d", len(h.requests()))
		}
	})

	t.Run("login cache is isolated by api key", func(t *testing.T) {
		h := newHarnessWithKey(t, "key-a", func(req *http.Request, body string) (*http.Response, error) {
			if req.Header.Get("apikey") == "key-b" {
				return jsonResponse(fixture(t, "positions_ok.json")), nil
			}
			return jsonResponse(fixture(t, "positions_empty.json")), nil
		})
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.clk.Advance(500 * time.Millisecond)
		if _, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "key-b"}}); err != nil {
			t.Fatalf("login: %v", err)
		}
		reqs := h.requests()
		if len(reqs) != 2 || reqs[1].apikey != "key-b" {
			t.Fatalf("key change reused cache: reqs=%+v", reqs)
		}
	})

	t.Run("renew reuses cached positions for same key", func(t *testing.T) {
		h := newHarnessWithKey(t, "", func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		if _, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "key-a"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.adapter.Renew(context.Background(), broker.RenewRequest{}); err != nil {
			t.Fatal(err)
		}
		if len(h.requests()) != 1 {
			t.Fatalf("renew should use cached positions, requests=%d", len(h.requests()))
		}
	})
}

func TestRustParityTrades(t *testing.T) {
	ts := time.Date(2026, 12, 30, 10, 0, 0, 0, beijingLocation).Unix()
	rows := []string{
		orderJSON("p", "600000", 3, 1, 2, 1000, 100, 40, 1001, ts),
		orderJSON("f", "000001", 4, 2, 2, 1234, 100, 100, 0, ts),
		orderJSON("z", "600000", 1, 1, 2, 1000, 100, 0, 0, ts),
		orderJSON("d3", "600000", 4, 1, 3, 1234, 10, 5, 12345, ts),
		orderJSON("bad", "600000", 4, 1, 2, 0, 10, 5, 0, ts),
	}
	body := ordersEnvelope(rows...)
	newTradesHarness := func() *harness {
		return newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(body), nil
		})
	}

	t.Run("synthesizes fills with fallback price and rounding", func(t *testing.T) {
		h := newTradesHarness()
		list, err := h.adapter.Trades(context.Background(), broker.TradeQuery{})
		if err != nil {
			t.Fatalf("trades: %v", err)
		}
		if !list.Complete || len(list.Items) != 3 {
			t.Fatalf("list=%+v", list)
		}
		byID := map[string]broker.RemoteFill{}
		for _, f := range list.Items {
			byID[f.Ref.ID] = f
		}
		p := byID["p"]
		if p.TradeID != "p-40" || p.PriceCents != 1001 || p.Qty != 40 || p.Ref.Symbol != "600000.SH" || !p.TradedAt.Equal(time.Unix(ts, 0)) {
			t.Fatalf("p=%+v", p)
		}
		f := byID["f"]
		if f.TradeID != "f-100" || f.PriceCents != 1234 || f.Qty != 100 || f.Ref.Symbol != "000001.SZ" {
			t.Fatalf("f=%+v", f)
		}
		d3 := byID["d3"]
		if d3.TradeID != "d3-5" || d3.PriceCents != 1235 || d3.Qty != 5 {
			t.Fatalf("d3=%+v", d3)
		}
		if _, ok := byID["bad"]; ok {
			t.Fatalf("zero price fill should be dropped: %+v", byID["bad"])
		}
	})

	t.Run("filters and history range", func(t *testing.T) {
		h := newTradesHarness()
		list, err := h.adapter.Trades(context.Background(), broker.TradeQuery{Symbol: "600000.SH"})
		if err != nil || !list.Complete || len(list.Items) != 2 {
			t.Fatalf("symbol list=%+v err=%v", list, err)
		}
		ref := broker.OrderRef{ID: "f"}
		list, err = h.adapter.Trades(context.Background(), broker.TradeQuery{Ref: &ref})
		if err != nil || !list.Complete || len(list.Items) != 1 || list.Items[0].Ref.ID != "f" {
			t.Fatalf("ref list=%+v err=%v", list, err)
		}
		from := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		to := from
		list, err = h.adapter.Trades(context.Background(), broker.TradeQuery{From: &from, To: &to})
		if err != nil || !list.Complete || len(list.Items) != 3 {
			t.Fatalf("range list=%+v err=%v", list, err)
		}
		otherDay := time.Date(2026, 12, 31, 0, 0, 0, 0, beijingLocation)
		list, err = h.adapter.Trades(context.Background(), broker.TradeQuery{From: &otherDay, To: &otherDay})
		if err != nil || !list.Complete || len(list.Items) != 0 {
			t.Fatalf("other day list=%+v err=%v", list, err)
		}
	})

	t.Run("limit truncation and validation", func(t *testing.T) {
		h := newTradesHarness()
		list, err := h.adapter.Trades(context.Background(), broker.TradeQuery{Limit: 1})
		if err != nil || list.Complete || len(list.Items) != 1 {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		from := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		_, err = h.adapter.Trades(context.Background(), broker.TradeQuery{From: &from})
		requireBrokerErr(t, err, broker.ErrInvalidInput)
		_, err = h.adapter.Trades(context.Background(), broker.TradeQuery{Symbol: "830799.BJ"})
		requireBrokerErr(t, err, broker.ErrInvalidInput)
	})
}

func TestRustParityHistoryRangeBoundaries(t *testing.T) {
	day := func(h, m, s int) int64 {
		return time.Date(2026, 12, 31, h, m, s, 0, beijingLocation).Unix()
	}
	rows := []string{
		orderJSON("start", "600000", 1, 1, 2, 100, 100, 0, 0, day(0, 0, 0)),
		orderJSON("mid", "600000", 1, 1, 2, 100, 100, 0, 0, day(10, 0, 0)),
		orderJSON("end", "600000", 1, 1, 2, 100, 100, 0, 0, day(23, 59, 59)),
		orderJSON("next", "600000", 1, 1, 2, 100, 100, 0, 0, time.Date(2027, 1, 1, 0, 0, 0, 0, beijingLocation).Unix()),
	}
	body := ordersEnvelope(rows...)
	ids := func(list broker.OrderList) string {
		parts := make([]string, len(list.Items))
		for i, it := range list.Items {
			parts[i] = it.Ref.ID
		}
		return strings.Join(parts, ",")
	}

	from := time.Date(2026, 12, 31, 0, 0, 0, 0, beijingLocation)
	to := from
	h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
		return jsonResponse(body), nil
	})
	list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
	if err != nil || !list.Complete || ids(list) != "start,mid,end" {
		t.Fatalf("date-only range list=%+v err=%v ids=%s", list, err, ids(list))
	}

	fromTime := time.Date(2026, 12, 31, 9, 0, 0, 0, beijingLocation)
	toTime := time.Date(2026, 12, 31, 10, 0, 1, 0, beijingLocation)
	h = newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
		return jsonResponse(body), nil
	})
	list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{From: &fromTime, To: &toTime})
	if err != nil || !list.Complete || ids(list) != "mid" {
		t.Fatalf("time range list=%+v err=%v ids=%s", list, err, ids(list))
	}
}

func TestRustParityOrderStringNumbersAndDefaults(t *testing.T) {
	ts := time.Date(2026, 12, 31, 10, 0, 0, 0, beijingLocation).Unix()
	row := `{"id":" o1 ","secCode":" 600000 ","status":"2","drt":"2","priceDec":"2","price":"1234","count":"100","tradeCount":"0","tradePrice":"0","time":"` + fmt.Sprint(ts) + `"}`
	h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
		return jsonResponse(ordersEnvelope(row)), nil
	})
	list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
	if err != nil {
		t.Fatalf("orders: %v", err)
	}
	if !list.Complete || len(list.Items) != 1 {
		t.Fatalf("list=%+v", list)
	}
	it := list.Items[0]
	if it.Ref.ID != "o1" || it.Symbol != "600000.SH" || it.Side != broker.SideSell || it.Status != broker.StatusSubmitted || it.RawStatus != "已报" || it.LimitPriceCents == nil || *it.LimitPriceCents != 1234 {
		t.Fatalf("item=%+v", it)
	}
}

func TestRustParityCancelResolvesOnFirstAttempt(t *testing.T) {
	ts := time.Date(2026, 12, 31, 10, 0, 0, 0, beijingLocation).Unix()
	var requests []string
	h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
		requests = append(requests, req.URL.Path)
		switch req.URL.Path {
		case "/base/api/claw/mockTrading/orders":
			return jsonResponse(ordersEnvelope(orderJSON("o1", "000001", 2, 1, 2, 100, 100, 0, 0, ts))), nil
		case "/base/api/claw/mockTrading/cancel":
			return jsonResponse(`{"code":200,"data":null}`), nil
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
			return nil, nil
		}
	})
	res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1"})
	if err != nil || res.Outcome != broker.CancelSubmitted {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(requests) != 2 || requests[0] != "/base/api/claw/mockTrading/orders" || requests[1] != "/base/api/claw/mockTrading/cancel" {
		t.Fatalf("requests=%v", requests)
	}
	reqs := h.requests()
	var payload struct {
		OrderID   string `json:"orderId"`
		StockCode string `json:"stockCode"`
	}
	if err := json.Unmarshal([]byte(reqs[1].body), &payload); err != nil || payload.OrderID != "o1" || payload.StockCode != "000001" {
		t.Fatalf("payload=%+v body=%s err=%v", payload, reqs[1].body, err)
	}
}
