package miaoxiang

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func positionsEnvelope(data string) string {
	return `{"code":200,"message":"ok","data":` + data + `}`
}

func TestSnapshotPositions(t *testing.T) {
	t.Run("fixture parses string balance and clamps sellable", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		snap, err := h.adapter.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.CashCents != 1234567 || !snap.ObservedAt.Equal(h.clk.Now()) {
			t.Fatalf("snapshot = %+v", snap)
		}
		want := []broker.Position{
			{Symbol: "600000.SH", TotalQty: 1000, SellableQty: 800},
			{Symbol: "000001.SZ", TotalQty: 200, SellableQty: 200},
		}
		if len(snap.Positions) != len(want) {
			t.Fatalf("positions = %+v", snap.Positions)
		}
		for i := range want {
			if snap.Positions[i] != want[i] {
				t.Fatalf("position %d = %+v, want %+v", i, snap.Positions[i], want[i])
			}
		}
	})

	t.Run("numeric balance and empty posList", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_empty.json")), nil
		})
		snap, err := h.adapter.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.CashCents != 10050 || snap.Positions == nil || len(snap.Positions) != 0 {
			t.Fatalf("snapshot = %+v", snap)
		}
	})

	cases := []struct {
		name string
		data string
	}{
		{"negative balance", `{"availBalance":"-1.00","posList":[]}`},
		{"sub cent balance", `{"availBalance":"1.234","posList":[]}`},
		{"missing balance", `{"posList":[]}`},
		{"null balance", `{"availBalance":null,"posList":[]}`},
		{"missing posList", `{"availBalance":"1"}`},
		{"null posList", `{"availBalance":"1","posList":null}`},
		{"missing count", `{"availBalance":"1","posList":[{"secCode":"600000","availCount":1}]}`},
		{"missing availCount", `{"availBalance":"1","posList":[{"secCode":"600000","count":1}]}`},
		{"missing secCode", `{"availBalance":"1","posList":[{"count":1,"availCount":1}]}`},
		{"invalid secCode length", `{"availBalance":"1","posList":[{"secCode":"60000","count":1,"availCount":1}]}`},
		{"BJ secCode", `{"availBalance":"1","posList":[{"secCode":"830799","count":1,"availCount":1}]}`},
		{"duplicate secCode", `{"availBalance":"1","posList":[{"secCode":"600000","count":1,"availCount":1},{"secCode":"600000","count":2,"availCount":1}]}`},
		{"negative count", `{"availBalance":"1","posList":[{"secCode":"600000","count":-1,"availCount":0}]}`},
		{"negative availCount", `{"availBalance":"1","posList":[{"secCode":"600000","count":1,"availCount":-1}]}`},
		{"invalid balance type", `{"availBalance":true,"posList":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
				return jsonResponse(positionsEnvelope(tc.data)), nil
			})
			_, err := h.adapter.Snapshot(context.Background())
			requireBrokerErr(t, err, broker.ErrDecode)
		})
	}
}

func TestOrderStatusMappingAndRows(t *testing.T) {
	ts := time.Date(2026, 12, 31, 9, 30, 0, 0, beijingLocation).Unix()
	t.Run("status mapping table", func(t *testing.T) {
		cases := []struct {
			name       string
			status     int
			count      int
			filled     int
			wantStatus broker.OrderStatus
			wantReason string
			wantAvg    *broker.PriceCents
		}{
			{"1 submitted", 1, 100, 0, broker.StatusSubmitted, "", nil},
			{"2 submitted", 2, 100, 0, broker.StatusSubmitted, "", nil},
			{"6 no fill submitted", 6, 100, 0, broker.StatusSubmitted, "", nil},
			{"6 partial", 6, 100, 20, broker.StatusPartiallyFilled, "", pricePtr(1234)},
			{"3 no fill submitted", 3, 100, 0, broker.StatusSubmitted, "", nil},
			{"3 partial", 3, 100, 20, broker.StatusPartiallyFilled, "", pricePtr(1234)},
			{"5 no fill submitted", 5, 100, 0, broker.StatusSubmitted, "", nil},
			{"5 partial", 5, 100, 20, broker.StatusPartiallyFilled, "", pricePtr(1234)},
			{"4 filled", 4, 100, 100, broker.StatusFilled, "", pricePtr(1234)},
			{"7 canceled", 7, 100, 0, broker.StatusCanceled, "", nil},
			{"8 canceled", 8, 100, 0, broker.StatusCanceled, "", nil},
			{"9 rejected", 9, 100, 0, broker.StatusRejected, "废单", nil},
			{"10 filled", 10, 100, 100, broker.StatusFilled, "", pricePtr(1234)},
			{"10 partial", 10, 100, 20, broker.StatusPartiallyFilled, "", pricePtr(1234)},
			{"10 untouched submitted", 10, 100, 0, broker.StatusSubmitted, "", nil},
			{"unknown 11", 11, 100, 0, broker.StatusUnknown, "", nil},
			{"unknown 0", 0, 100, 0, broker.StatusUnknown, "", nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tradePrice := 0
				if tc.filled > 0 {
					tradePrice = 1234
				}
				row := orderJSON("o1", "600000", tc.status, 1, 2, 1234, tc.count, tc.filled, tradePrice, ts)
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(ordersEnvelope(row)), nil
				})
				list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
				if err != nil {
					t.Fatalf("orders: %v", err)
				}
				if !list.Complete || len(list.Items) != 1 {
					t.Fatalf("list = %+v", list)
				}
				it := list.Items[0]
				if it.Status != tc.wantStatus || it.RawStatus != fmt.Sprint(tc.status) || it.RejectReason != tc.wantReason {
					t.Fatalf("item = %+v, want status=%s reason=%q", it, tc.wantStatus, tc.wantReason)
				}
				if tc.wantAvg == nil {
					if it.AvgPriceCents != nil {
						t.Fatalf("avg = %v, want nil", *it.AvgPriceCents)
					}
				} else if it.AvgPriceCents == nil || *it.AvgPriceCents != *tc.wantAvg {
					t.Fatalf("avg = %v, want %v", it.AvgPriceCents, *tc.wantAvg)
				}
				if it.Ref.ID != "o1" || it.Ref.Symbol != "600000.SH" || it.Symbol != "600000.SH" || it.Side != broker.SideBuy {
					t.Fatalf("identity = %+v", it)
				}
				if !it.OrderTime.Equal(time.Unix(ts, 0)) || it.OrderTime.In(beijingLocation).Hour() != 9 {
					t.Fatalf("time = %v", it.OrderTime)
				}
			})
		}
	})

	t.Run("invalid rows skipped and Complete false", func(t *testing.T) {
		base := orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 0, ts)
		rows := []struct {
			name string
			row  string
		}{
			{"status4 insufficient", orderJSON("o1", "600000", 4, 1, 2, 1234, 100, 50, 1234, ts)},
			{"tradeCount over count", orderJSON("o1", "600000", 1, 1, 2, 1234, 10, 11, 0, ts)},
			{"bad drt", orderJSON("o1", "600000", 1, 3, 2, 1234, 100, 0, 0, ts)},
			{"BJ secCode", orderJSON("o1", "830799", 1, 1, 2, 1234, 100, 0, 0, ts)},
			{"priceDec high", orderJSON("o1", "600000", 1, 1, 4, 1234, 100, 0, 0, ts)},
			{"priceDec negative", orderJSON("o1", "600000", 1, 1, -1, 1234, 100, 0, 0, ts)},
			{"sub-cent avg", orderJSON("o1", "600000", 1, 1, 3, 12345, 100, 1, 12345, ts)},
			{"negative count", orderJSON("o1", "600000", 1, 1, 2, 1234, -1, 0, 0, ts)},
			{"negative tradePrice", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 1, -1, ts)},
		}
		missing := []struct {
			field string
			old   string
		}{
			{"id", `"id":"o1",`},
			{"secCode", `"secCode":"600000",`},
			{"status", `"status":1,`},
			{"drt", `"drt":1,`},
			{"priceDec", `"priceDec":2,`},
			{"price", `"price":1234,`},
			{"count", `"count":100,`},
			{"tradeCount", `"tradeCount":0,`},
			{"time", fmt.Sprintf(`,"time":%d`, ts)},
		}
		for _, m := range missing {
			rows = append(rows, struct {
				name string
				row  string
			}{"missing " + m.field, strings.Replace(base, m.old, "", 1)})
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(ordersEnvelope(tc.row)), nil
				})
				list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
				if err != nil {
					t.Fatalf("orders: %v", err)
				}
				if list.Complete || len(list.Items) != 0 {
					t.Fatalf("list = %+v", list)
				}
			})
		}
	})

	t.Run("optional tradePrice and priceDec scaling", func(t *testing.T) {
		base := orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 0, ts)
		cases := []struct {
			name     string
			row      string
			wantAvg  *broker.PriceCents
			complete bool
		}{
			{"tradePrice zero with fills", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 10, 0, ts), nil, true},
			{"no fills with tradePrice", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 5000, ts), nil, true},
			{"tradePrice missing", `{"id":"o1","secCode":"600000","status":1,"drt":1,"priceDec":2,"price":1234,"count":100,"tradeCount":10,"time":` + fmt.Sprint(ts) + `}`, nil, true},
			{"priceDec 0", orderJSON("o1", "600000", 1, 1, 0, 1234, 100, 1, 1234, ts), pricePtr(123400), true},
			{"priceDec 1", orderJSON("o1", "600000", 1, 1, 1, 1234, 100, 1, 1234, ts), pricePtr(12340), true},
			{"priceDec 2", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 1, 1234, ts), pricePtr(1234), true},
			{"priceDec 3 exact", orderJSON("o1", "600000", 1, 1, 3, 12340, 100, 1, 12340, ts), pricePtr(1234), true},
			{"priceDec 3 subcent", orderJSON("o1", "600000", 1, 1, 3, 1234, 100, 1, 12345, ts), nil, false},
			{"tradeAmount ignored", strings.Replace(base, `"id":"o1",`, `"id":"o1","tradeAmount":{"any":123},`, 1), nil, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(ordersEnvelope(tc.row)), nil
				})
				list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
				if err != nil {
					t.Fatalf("orders: %v", err)
				}
				if list.Complete != tc.complete {
					t.Fatalf("complete=%v want %v", list.Complete, tc.complete)
				}
				if !tc.complete {
					if len(list.Items) != 0 {
						t.Fatalf("expected skipped row, got %+v", list.Items)
					}
					return
				}
				if len(list.Items) != 1 {
					t.Fatalf("items = %+v", list.Items)
				}
				got := list.Items[0].AvgPriceCents
				if tc.wantAvg == nil {
					if got != nil {
						t.Fatalf("avg = %v want nil", *got)
					}
				} else if got == nil || *got != *tc.wantAvg {
					t.Fatalf("avg = %v want %v", got, *tc.wantAvg)
				}
			})
		}
	})

	t.Run("orders field missing or null is decode error, [] is valid", func(t *testing.T) {
		cases := []struct {
			name      string
			body      string
			wantKind  broker.ErrorKind
			wantEmpty bool
		}{
			{"missing orders", `{"code":200,"data":{}}`, broker.ErrDecode, false},
			{"null orders", `{"code":200,"data":{"orders":null}}`, broker.ErrDecode, false},
			{"wrong orders type", `{"code":200,"data":{"orders":"x"}}`, broker.ErrDecode, false},
			{"empty orders", `{"code":200,"data":{"orders":[]}}`, "", true},
			{"data null", `{"code":200,"data":null}`, broker.ErrDecode, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(tc.body), nil
				})
				list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
				if tc.wantKind != "" {
					requireBrokerErr(t, err, tc.wantKind)
					if list.Complete {
						t.Fatalf("expected Complete=false on error")
					}
					return
				}
				if err != nil {
					t.Fatalf("orders: %v", err)
				}
				if !list.Complete || list.Items == nil || len(list.Items) != 0 {
					t.Fatalf("list = %+v", list)
				}
			})
		}
	})

	t.Run("mixed valid and invalid rows", func(t *testing.T) {
		valid := orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 0, ts)
		invalid := orderJSON("o2", "000001", 1, 1, 4, 1234, 100, 0, 0, ts)
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(valid, invalid)), nil
		})
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
		if err != nil {
			t.Fatalf("orders: %v", err)
		}
		if list.Complete || len(list.Items) != 1 || list.Items[0].Ref.ID != "o1" {
			t.Fatalf("list = %+v", list)
		}
	})
}

func pricePtr(v int64) *broker.PriceCents {
	p := broker.PriceCents(v)
	return &p
}

func TestOrdersQueryFiltersSortLimit(t *testing.T) {
	ts := func(d, h, m int) int64 {
		return time.Date(2026, 12, d, h, m, 0, 0, beijingLocation).Unix()
	}
	rows := []string{
		orderJSON("b", "600000", 1, 1, 2, 100, 100, 0, 0, ts(31, 9, 30)),
		orderJSON("a", "000001", 1, 1, 2, 100, 100, 0, 0, ts(31, 9, 30)),
		orderJSON("c", "600000", 4, 1, 2, 100, 100, 100, 10000, ts(31, 10, 0)),
		orderJSON("d", "600000", 9, 1, 2, 100, 100, 0, 0, ts(31, 10, 1)),
		orderJSON("e", "600000", 11, 1, 2, 100, 100, 0, 0, ts(31, 10, 2)),
		orderJSON("f", "000001", 7, 1, 2, 100, 100, 0, 0, ts(31, 10, 3)),
		orderJSON("old", "600000", 1, 1, 2, 100, 100, 0, 0, ts(30, 23, 30)),
		orderJSON("future", "600000", 1, 1, 2, 100, 100, 0, 0, time.Date(2027, 1, 1, 0, 10, 0, 0, beijingLocation).Unix()),
	}
	body := ordersEnvelope(rows...)
	newOrdersHarness := func() *harness {
		return newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			if b != `{"fltOrderDrt":0,"fltOrderStatus":0}` {
				t.Fatalf("payload = %s", b)
			}
			return jsonResponse(body), nil
		})
	}
	ids := func(list broker.OrderList) string {
		out := make([]string, len(list.Items))
		for i, it := range list.Items {
			out[i] = it.Ref.ID
		}
		return strings.Join(out, ",")
	}

	t.Run("today default sorted", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
		if err != nil || !list.Complete || ids(list) != "a,b,c,d,e,f" {
			t.Fatalf("list=%+v err=%v ids=%s", list, err, ids(list))
		}
	})
	t.Run("symbol filter", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{Symbol: "600000.SH"})
		if err != nil || !list.Complete || ids(list) != "b,c,d,e" {
			t.Fatalf("list=%+v err=%v ids=%s", list, err, ids(list))
		}
	})
	t.Run("open only includes unknown", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{OpenOnly: true})
		if err != nil || !list.Complete || ids(list) != "a,b,e" {
			t.Fatalf("list=%+v err=%v ids=%s", list, err, ids(list))
		}
	})
	t.Run("ref id and symbol AND", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{Ref: &broker.OrderRef{ID: "b", Symbol: "600000.SH"}})
		if err != nil || !list.Complete || ids(list) != "b" {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		h = newOrdersHarness()
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{Ref: &broker.OrderRef{ID: "b", Symbol: "000001.SZ"}})
		if err != nil || !list.Complete || len(list.Items) != 0 {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		h = newOrdersHarness()
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{Ref: &broker.OrderRef{ID: "nope"}})
		if err != nil || !list.Complete || len(list.Items) != 0 {
			t.Fatalf("list=%+v err=%v", list, err)
		}
	})
	t.Run("validation errors no request", func(t *testing.T) {
		from := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		to := time.Date(2026, 12, 31, 0, 0, 0, 0, beijingLocation)
		cases := []struct {
			name string
			q    broker.OrderQuery
			kind broker.ErrorKind
		}{
			{"only from", broker.OrderQuery{From: &from}, broker.ErrInvalidInput},
			{"only to", broker.OrderQuery{To: &to}, broker.ErrInvalidInput},
			{"range unsupported", broker.OrderQuery{From: &from, To: &to}, broker.ErrUnsupported},
			{"empty ref id", broker.OrderQuery{Ref: &broker.OrderRef{ID: " "}}, broker.ErrInvalidInput},
			{"invalid ref symbol", broker.OrderQuery{Ref: &broker.OrderRef{ID: "x", Symbol: "830799.BJ"}}, broker.ErrInvalidInput},
			{"invalid symbol filter", broker.OrderQuery{Symbol: "600000.SZ"}, broker.ErrInvalidInput},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newOrdersHarness()
				_, err := h.adapter.Orders(context.Background(), tc.q)
				requireBrokerErr(t, err, tc.kind)
				if len(h.requests()) != 0 {
					t.Fatalf("issued %d requests", len(h.requests()))
				}
			})
		}
	})
	t.Run("limit truncation and defaults", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{Limit: 2})
		if err != nil || list.Complete || ids(list) != "a,b" {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		h = newOrdersHarness()
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{Limit: 6})
		if err != nil || !list.Complete || ids(list) != "a,b,c,d,e,f" {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		h = newOrdersHarness()
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{Limit: -5})
		if err != nil || !list.Complete || len(list.Items) != 6 {
			t.Fatalf("list=%+v err=%v", list, err)
		}
	})
	t.Run("ref not found with invalid row stays incomplete", func(t *testing.T) {
		valid := orderJSON("o1", "600000", 1, 1, 2, 100, 100, 0, 0, ts(31, 9, 30))
		invalid := orderJSON("o2", "600000", 1, 1, 5, 100, 100, 0, 0, ts(31, 9, 30))
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(valid, invalid)), nil
		})
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{Ref: &broker.OrderRef{ID: "missing"}})
		if err != nil || list.Complete || len(list.Items) != 0 {
			t.Fatalf("list=%+v err=%v", list, err)
		}
	})
	t.Run("default 100 and cap 1000", func(t *testing.T) {
		many := make([]string, 101)
		for i := range many {
			many[i] = orderJSON(fmt.Sprintf("id%03d", i), "600000", 1, 1, 2, 100, 100, 0, 0, ts(31, 9, 30))
		}
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(many...)), nil
		})
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
		if err != nil || list.Complete || len(list.Items) != 100 {
			t.Fatalf("default len=%d complete=%v err=%v", len(list.Items), list.Complete, err)
		}
		many = make([]string, 1001)
		for i := range many {
			many[i] = orderJSON(fmt.Sprintf("id%04d", i), "600000", 1, 1, 2, 100, 100, 0, 0, ts(31, 9, 30))
		}
		h = newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(many...)), nil
		})
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{Limit: 5000})
		if err != nil || list.Complete || len(list.Items) != 1000 {
			t.Fatalf("cap len=%d complete=%v err=%v", len(list.Items), list.Complete, err)
		}
	})
	t.Run("business error mapping", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(`{"code":500,"message":"系统繁忙","data":null}`), nil
		})
		_, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
		requireBrokerErr(t, err, broker.ErrBrokerAPI)
	})
	t.Run("trades unsupported", func(t *testing.T) {
		h := newOrdersHarness()
		_, err := h.adapter.Trades(context.Background(), broker.TradeQuery{Symbol: "600000.SH"})
		requireBrokerErr(t, err, broker.ErrUnsupported)
		if len(h.requests()) != 0 {
			t.Fatalf("trades should not request")
		}
	})
}

func TestSubmitPayloadAndResponses(t *testing.T) {
	t.Run("payload exact number and headers", func(t *testing.T) {
		prices := []struct {
			cents int64
			want  string
		}{
			{5, "0.05"},
			{1200, "12"},
			{1201, "12.01"},
			{1005, "10.05"},
			{12345, "123.45"},
			{123456789, "1234567.89"},
		}
		for _, tc := range prices {
			t.Run(tc.want, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
					return jsonResponse(fixture(t, "trade_ok.json")), nil
				})
				res, err := h.adapter.Submit(context.Background(), broker.OrderRequest{
					Symbol:     "600000.SH",
					Side:       broker.SideSell,
					Qty:        100,
					PriceCents: broker.PriceCents(tc.cents),
				})
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if res.Outcome != broker.SubmitAccepted || res.Ref.ID != "ORD-123" || res.Ref.Symbol != "600000.SH" {
					t.Fatalf("result = %+v", res)
				}
				reqs := h.requests()
				if len(reqs) != 1 {
					t.Fatalf("requests = %d", len(reqs))
				}
				r := reqs[0]
				if r.method != http.MethodPost || r.path != "/base/api/claw/mockTrading/trade" || r.apikey != "test-key" || r.contentType != "application/json; charset=UTF-8" {
					t.Fatalf("request = %+v", r)
				}
				var p struct {
					Type           string          `json:"type"`
					StockCode      string          `json:"stockCode"`
					Quantity       int64           `json:"quantity"`
					UseMarketPrice *bool           `json:"useMarketPrice"`
					Price          json.RawMessage `json:"price"`
				}
				if err := json.Unmarshal([]byte(r.body), &p); err != nil {
					t.Fatalf("payload json: %v", err)
				}
				if p.Type != "sell" || p.StockCode != "600000" || p.Quantity != 100 || p.UseMarketPrice == nil || *p.UseMarketPrice {
					t.Fatalf("payload = %+v body=%s", p, r.body)
				}
				if string(p.Price) != tc.want || strings.Contains(r.body, `"price":"`) {
					t.Fatalf("price token = %s body=%s want=%s", p.Price, r.body, tc.want)
				}
				var num json.Number
				if err := json.Unmarshal(p.Price, &num); err != nil {
					t.Fatalf("price not number token: %v", err)
				}
			})
		}
	})

	t.Run("success id forms", func(t *testing.T) {
		cases := []struct {
			name string
			data string
			want string
		}{
			{"string", `"abc"`, "abc"},
			{"number", `12345`, "12345"},
			{"orderID", `{"orderID":"o1"}`, "o1"},
			{"orderId", `{"orderId":"o2"}`, "o2"},
			{"id", `{"id":"o3"}`, "o3"},
			{"result orderID", `{"result":{"orderID":"o4"}}`, "o4"},
			{"precedence", `{"orderID":"first","orderId":"second","id":"third"}`, "first"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
					return jsonResponse(`{"code":200,"message":"ok","data":` + tc.data + `}`), nil
				})
				res, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "000001.SZ", Side: broker.SideBuy, Qty: 1, PriceCents: 100})
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if res.Outcome != broker.SubmitAccepted || res.Ref.ID != tc.want || res.Ref.Symbol != "000001.SZ" || res.Ref.ShortID != "" || res.Ref.Date != "" {
					t.Fatalf("res = %+v", res)
				}
			})
		}
	})

	t.Run("missing or invalid id is decode maybe sent", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{"empty object", `{"code":200,"data":{}}`},
			{"empty id", `{"code":200,"data":{"orderID":""}}`},
			{"null data", `{"code":200,"data":null}`},
			{"missing data", `{"code":200,"message":"ok"}`},
			{"array data", `{"code":200,"data":[]}`},
			{"bool data", `{"code":200,"data":true}`},
		}
		for _, tc := range bodies {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
					return jsonResponse(tc.body), nil
				})
				_, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 1, PriceCents: 100})
				be := requireBrokerErr(t, err, broker.ErrDecode)
				if !be.MaybeSent {
					t.Fatalf("expected MaybeSent=true")
				}
			})
		}
	})

	t.Run("prevalidation invalid input no request", func(t *testing.T) {
		cases := []broker.OrderRequest{
			{Symbol: "600000.SH", Side: "hold", Qty: 1, PriceCents: 100},
			{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 0, PriceCents: 100},
			{Symbol: "600000.SH", Side: broker.SideBuy, Qty: -1, PriceCents: 100},
			{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 1, PriceCents: 0},
			{Symbol: "830799.BJ", Side: broker.SideBuy, Qty: 1, PriceCents: 100},
			{Symbol: "600000.SZ", Side: broker.SideBuy, Qty: 1, PriceCents: 100},
			{Symbol: "600000", Side: broker.SideBuy, Qty: 1, PriceCents: 100},
			{Symbol: "", Side: broker.SideBuy, Qty: 1, PriceCents: 100},
		}
		for i, req := range cases {
			h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
				t.Fatalf("unexpected request")
				return nil, nil
			})
			_, err := h.adapter.Submit(context.Background(), req)
			be := requireBrokerErr(t, err, broker.ErrInvalidInput)
			if be.MaybeSent || len(h.requests()) != 0 {
				t.Fatalf("case %d: maybeSent=%v reqs=%d", i, be.MaybeSent, len(h.requests()))
			}
		}
	})

	t.Run("errors mapping", func(t *testing.T) {
		cases := []struct {
			name      string
			respond   func() (*http.Response, error)
			kind      broker.ErrorKind
			maybeSent bool
			rejected  bool
			rejectMsg string
		}{
			{"business rejected", func() (*http.Response, error) {
				return jsonResponse(`{"code":500,"message":"资金不足","data":null}`), nil
			}, "", false, true, "资金不足"},
			{"rate code", func() (*http.Response, error) { return jsonResponse(fixture(t, "rate_limited.json")), nil }, broker.ErrRateLimited, false, false, ""},
			{"rate wins auth", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey无效 too many requests"}`), nil
			}, broker.ErrRateLimited, false, false, ""},
			{"auth code", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey无效","data":null}`), nil
			}, broker.ErrAuthFailed, false, false, ""},
			{"http 500", func() (*http.Response, error) { return rawResponse(500, "bad test-key"), nil }, broker.ErrBrokerAPI, true, false, ""},
			{"http 503", func() (*http.Response, error) { return rawResponse(503, "down"), nil }, broker.ErrBrokerAPI, true, false, ""},
			{"http 429", func() (*http.Response, error) { return rawResponse(429, "slow", "Retry-After", "3"), nil }, broker.ErrRateLimited, true, false, ""},
			{"http 401", func() (*http.Response, error) { return rawResponse(401, "no"), nil }, broker.ErrAuthFailed, false, false, ""},
			{"transport", func() (*http.Response, error) { return nil, errors.New("connection reset") }, broker.ErrTransport, true, false, ""},
			{"malformed", func() (*http.Response, error) { return jsonResponse("not json"), nil }, broker.ErrDecode, true, false, ""},
			{"missing code", func() (*http.Response, error) { return jsonResponse(`{"data":"x"}`), nil }, broker.ErrDecode, true, false, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) { return tc.respond() })
				res, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1234})
				if tc.rejected {
					if err != nil {
						t.Fatalf("unexpected err: %v", err)
					}
					if res.Outcome != broker.SubmitRejected || res.RejectReason != tc.rejectMsg {
						t.Fatalf("res = %+v", res)
					}
					return
				}
				be := requireBrokerErr(t, err, tc.kind)
				if be.MaybeSent != tc.maybeSent {
					t.Fatalf("maybeSent = %v, want %v", be.MaybeSent, tc.maybeSent)
				}
				if strings.Contains(be.RawSummary, "test-key") || strings.Contains(res.RawSummary, "test-key") {
					t.Fatalf("key leaked")
				}
				if h.adapter.apiKey != "test-key" {
					t.Fatalf("submit errors must not clear key")
				}
			})
		}
	})

	t.Run("success text does not turn into rejection", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(`{"code":200,"message":"撤单失败 too many requests","data":"id-1"}`), nil
		})
		res, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1234})
		if err != nil || res.Outcome != broker.SubmitAccepted {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
}

func TestCancelPayloadAndResponses(t *testing.T) {
	t.Run("success payload", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(`{"code":200,"message":"成功","data":{}}`), nil
		})
		res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "order-9", Symbol: "000001.SZ"})
		if err != nil || res.Outcome != broker.CancelSubmitted {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		reqs := h.requests()
		if len(reqs) != 1 || reqs[0].path != "/base/api/claw/mockTrading/cancel" || reqs[0].apikey != "test-key" {
			t.Fatalf("reqs=%+v", reqs)
		}
		var p struct {
			Type      string `json:"type"`
			OrderID   string `json:"orderId"`
			StockCode string `json:"stockCode"`
		}
		if err := json.Unmarshal([]byte(reqs[0].body), &p); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if p.Type != "order" || p.OrderID != "order-9" || p.StockCode != "000001" {
			t.Fatalf("payload=%+v body=%s", p, reqs[0].body)
		}
	})

	t.Run("prevalidation", func(t *testing.T) {
		cases := []broker.OrderRef{
			{ID: "", Symbol: "600000.SH"},
			{ID: "  ", Symbol: "600000.SH"},
			{ID: "o1", Symbol: ""},
			{ID: "o1", Symbol: "830799.BJ"},
			{ID: "o1", Symbol: "600000.SZ"},
			{ID: "o1", Symbol: "600000"},
		}
		for _, ref := range cases {
			h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
				t.Fatalf("unexpected request")
				return nil, nil
			})
			_, err := h.adapter.Cancel(context.Background(), ref)
			be := requireBrokerErr(t, err, broker.ErrInvalidInput)
			if be.MaybeSent || len(h.requests()) != 0 {
				t.Fatalf("ref=%+v", ref)
			}
		}
	})

	t.Run("rejections use rmsg then message", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{"fixture rmsg", fixture(t, "cancel_reject.json"), "订单已成交"},
			{"fallback message", `{"code":500,"message":"撤单失败","data":{}}`, "撤单失败"},
			{"rmsg empty falls back", `{"code":500,"message":"撤单失败","data":{"rmsg":""}}`, "撤单失败"},
			{"data null falls back", `{"code":500,"message":"撤单失败","data":null}`, "撤单失败"},
			{"data missing falls back", `{"code":500,"message":"撤单失败"}`, "撤单失败"},
			{"string data rmsg", `{"code":500,"message":"msg","data":"rmsg string"}`, "rmsg string"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
					return jsonResponse(tc.body), nil
				})
				res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
				if err != nil {
					t.Fatalf("cancel: %v", err)
				}
				if res.Outcome != broker.CancelRejected || res.RejectReason != tc.want {
					t.Fatalf("res=%+v want reason %q", res, tc.want)
				}
			})
		}
	})

	t.Run("success ignores failure text but requires data", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(`{"code":0,"message":"操作失败","data":{"rmsg":"失败"}}`), nil
		})
		res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
		if err != nil || res.Outcome != broker.CancelSubmitted {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		h = newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			return jsonResponse(`{"code":200,"message":"成功","data":null}`), nil
		})
		_, err = h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
		be := requireBrokerErr(t, err, broker.ErrDecode)
		if !be.MaybeSent {
			t.Fatalf("cancel decode should be MaybeSent=true")
		}
	})

	t.Run("error mapping", func(t *testing.T) {
		cases := []struct {
			name      string
			respond   func() (*http.Response, error)
			kind      broker.ErrorKind
			maybeSent bool
		}{
			{"rate code", func() (*http.Response, error) { return jsonResponse(fixture(t, "rate_limited.json")), nil }, broker.ErrRateLimited, false},
			{"http 429", func() (*http.Response, error) { return rawResponse(429, "slow"), nil }, broker.ErrRateLimited, true},
			{"http 500", func() (*http.Response, error) { return rawResponse(500, "bad test-key"), nil }, broker.ErrBrokerAPI, true},
			{"transport", func() (*http.Response, error) { return nil, errors.New("reset") }, broker.ErrTransport, true},
			{"malformed", func() (*http.Response, error) { return jsonResponse("not json"), nil }, broker.ErrDecode, true},
			{"auth", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey 无效","data":null}`), nil
			}, broker.ErrAuthFailed, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) { return tc.respond() })
				_, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
				be := requireBrokerErr(t, err, tc.kind)
				if be.MaybeSent != tc.maybeSent {
					t.Fatalf("maybeSent=%v want %v", be.MaybeSent, tc.maybeSent)
				}
				if strings.Contains(be.RawSummary, "test-key") {
					t.Fatalf("key leaked in summary: %q", be.RawSummary)
				}
				if h.adapter.apiKey != "test-key" {
					t.Fatalf("cancel errors must not clear key")
				}
			})
		}
	})
}
