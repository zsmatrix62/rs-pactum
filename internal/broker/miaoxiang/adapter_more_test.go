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

	t.Run("negative balance still fails", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(positionsEnvelope(`{"availBalance":"-1.00","posList":[]}`)), nil
		})
		_, err := h.adapter.Snapshot(context.Background())
		requireBrokerErr(t, err, broker.ErrDecode)
	})

	t.Run("lenient Rust-compatible parsing", func(t *testing.T) {
		cases := []struct {
			name  string
			data  string
			check func(t *testing.T, snap broker.AccountSnapshot)
		}{
			{"sub cent balance rounds", `{"availBalance":"1.234","posList":[]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 123 {
					t.Fatalf("cash=%d", snap.CashCents)
				}
			}},
			{"missing balance", `{"posList":[]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 0 {
					t.Fatalf("cash=%d", snap.CashCents)
				}
			}},
			{"null balance", `{"availBalance":null,"posList":[]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 0 {
					t.Fatalf("cash=%d", snap.CashCents)
				}
			}},
			{"invalid balance type", `{"availBalance":true,"posList":[]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 0 {
					t.Fatalf("cash=%d", snap.CashCents)
				}
			}},
			{"missing posList", `{"availBalance":"1"}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 100 || len(snap.Positions) != 0 {
					t.Fatalf("snap=%+v", snap)
				}
			}},
			{"null posList", `{"availBalance":"1","posList":null}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 100 || len(snap.Positions) != 0 {
					t.Fatalf("snap=%+v", snap)
				}
			}},
			{"missing count defaults zero", `{"availBalance":"1","posList":[{"secCode":"600000","availCount":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 1 || snap.Positions[0].TotalQty != 0 || snap.Positions[0].SellableQty != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"missing availCount defaults zero", `{"availBalance":"1","posList":[{"secCode":"600000","count":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 1 || snap.Positions[0].TotalQty != 1 || snap.Positions[0].SellableQty != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"missing secCode skipped", `{"availBalance":"1","posList":[{"count":1,"availCount":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"invalid secCode skipped", `{"availBalance":"1","posList":[{"secCode":"60000","count":1,"availCount":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"unsupported BJ secCode skipped", `{"availBalance":"1","posList":[{"secCode":"830799","count":1,"availCount":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"duplicate secCode retained", `{"availBalance":"1","posList":[{"secCode":"600000","count":1,"availCount":1},{"secCode":"600000","count":2,"availCount":1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 2 || snap.Positions[0].TotalQty != 1 || snap.Positions[1].TotalQty != 2 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"negative count clamps zero", `{"availBalance":"1","posList":[{"secCode":"600000","count":-1,"availCount":0}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 1 || snap.Positions[0].TotalQty != 0 || snap.Positions[0].SellableQty != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"negative availCount clamps zero", `{"availBalance":"1","posList":[{"secCode":"600000","count":1,"availCount":-1}]}`, func(t *testing.T, snap broker.AccountSnapshot) {
				if len(snap.Positions) != 1 || snap.Positions[0].TotalQty != 1 || snap.Positions[0].SellableQty != 0 {
					t.Fatalf("positions=%+v", snap.Positions)
				}
			}},
			{"empty top level data", `null`, func(t *testing.T, snap broker.AccountSnapshot) {
				if snap.CashCents != 0 || len(snap.Positions) != 0 {
					t.Fatalf("snap=%+v", snap)
				}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(positionsEnvelope(tc.data)), nil
				})
				snap, err := h.adapter.Snapshot(context.Background())
				if err != nil {
					t.Fatalf("snapshot: %v", err)
				}
				tc.check(t, snap)
			})
		}
	})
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
			wantLabel  string
			wantReason string
			wantAvg    *broker.PriceCents
		}{
			{"1 submitted", 1, 100, 0, broker.StatusSubmitted, "未报", "", nil},
			{"2 submitted", 2, 100, 0, broker.StatusSubmitted, "已报", "", nil},
			{"3 no fill partial", 3, 100, 0, broker.StatusPartiallyFilled, "部成", "", nil},
			{"3 partial", 3, 100, 20, broker.StatusPartiallyFilled, "部成", "", pricePtr(1234)},
			{"4 filled", 4, 100, 100, broker.StatusFilled, "已成", "", pricePtr(1234)},
			{"4 filled with short trade count", 4, 100, 50, broker.StatusFilled, "已成", "", pricePtr(1234)},
			{"5 no fill partial", 5, 100, 0, broker.StatusPartiallyFilled, "部成待撤", "", nil},
			{"5 partial", 5, 100, 20, broker.StatusPartiallyFilled, "部成待撤", "", pricePtr(1234)},
			{"6 no fill partial", 6, 100, 0, broker.StatusPartiallyFilled, "已报待撤", "", nil},
			{"6 partial", 6, 100, 20, broker.StatusPartiallyFilled, "已报待撤", "", pricePtr(1234)},
			{"7 canceled", 7, 100, 0, broker.StatusCanceled, "部撤", "", nil},
			{"8 canceled", 8, 100, 0, broker.StatusCanceled, "已撤", "", nil},
			{"9 rejected", 9, 100, 0, broker.StatusRejected, "废单", "废单", nil},
			{"10 submitted", 10, 100, 0, broker.StatusSubmitted, "撤单失败", "", nil},
			{"10 partial submitted", 10, 100, 20, broker.StatusSubmitted, "撤单失败", "", pricePtr(1234)},
			{"10 filled submitted", 10, 100, 100, broker.StatusSubmitted, "撤单失败", "", pricePtr(1234)},
			{"unknown 11", 11, 100, 0, broker.StatusSubmitted, "未知", "", nil},
			{"unknown 0", 0, 100, 0, broker.StatusSubmitted, "未知", "", nil},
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
				if it.Status != tc.wantStatus || it.RawStatus != tc.wantLabel || it.RejectReason != tc.wantReason {
					t.Fatalf("item = %+v, want status=%s label=%q reason=%q", it, tc.wantStatus, tc.wantLabel, tc.wantReason)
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

	t.Run("lenient field defaults and edge values", func(t *testing.T) {
		base := orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 0, ts)
		cases := []struct {
			name  string
			row   string
			check func(t *testing.T, list broker.OrderList)
		}{
			{"tradeCount over count kept", orderJSON("o1", "600000", 1, 1, 2, 1234, 10, 11, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].Qty != 10 || list.Items[0].FilledQty != 11 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"bad drt maps buy", orderJSON("o1", "600000", 1, 3, 2, 1234, 100, 0, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].Side != broker.SideBuy {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"priceDec 4 rounds cents", orderJSON("o1", "600000", 1, 1, 4, 1234, 100, 0, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].LimitPriceCents == nil || *list.Items[0].LimitPriceCents != 12 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"priceDec negative clamps zero", orderJSON("o1", "600000", 1, 1, -1, 1234, 100, 0, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].LimitPriceCents == nil || *list.Items[0].LimitPriceCents != 123400 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"priceDec 3 sub-cent rounds", orderJSON("o1", "600000", 1, 1, 3, 1234, 100, 1, 12345, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].AvgPriceCents == nil || *list.Items[0].AvgPriceCents != 1235 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"negative count clamps zero", orderJSON("o1", "600000", 1, 1, 2, 1234, -1, 0, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].Qty != 0 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"negative tradePrice falls back to limit", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 1, -1, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].AvgPriceCents == nil || *list.Items[0].AvgPriceCents != 1234 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"tradePrice zero with fills falls back", orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 10, 0, ts), func(t *testing.T, list broker.OrderList) {
				if !list.Complete || len(list.Items) != 1 || list.Items[0].AvgPriceCents == nil || *list.Items[0].AvgPriceCents != 1234 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"missing id invalid", `{"secCode":"600000","status":1}`, func(t *testing.T, list broker.OrderList) {
				if list.Complete || len(list.Items) != 0 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"missing secCode invalid", strings.Replace(base, `"secCode":"600000",`, "", 1), func(t *testing.T, list broker.OrderList) {
				if list.Complete || len(list.Items) != 0 {
					t.Fatalf("list=%+v", list)
				}
			}},
			{"unsupported BJ symbol skipped", orderJSON("o1", "830799", 1, 1, 2, 1234, 100, 0, 0, ts), func(t *testing.T, list broker.OrderList) {
				if list.Complete || len(list.Items) != 0 {
					t.Fatalf("list=%+v", list)
				}
			}},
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
				tc.check(t, list)
			})
		}
	})

	t.Run("missing numeric fields default to zero", func(t *testing.T) {
		row := `{"id":"o1","secCode":"600000"}`
		from := time.Date(1970, 1, 1, 0, 0, 0, 0, beijingLocation)
		to := from
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(row)), nil
		})
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
		if err != nil {
			t.Fatalf("orders: %v", err)
		}
		if !list.Complete || len(list.Items) != 1 {
			t.Fatalf("list=%+v", list)
		}
		it := list.Items[0]
		if it.Status != broker.StatusSubmitted || it.RawStatus != "未知" || it.Side != broker.SideBuy || it.Qty != 0 || it.FilledQty != 0 || it.LimitPriceCents != nil || it.AvgPriceCents != nil {
			t.Fatalf("item=%+v", it)
		}
		if it.OrderTime.In(beijingLocation).Format("20060102150405") != "19700101080000" {
			t.Fatalf("time=%v", it.OrderTime)
		}
	})

	t.Run("missing timestamp defaults to 1970 and is filtered from today", func(t *testing.T) {
		row := strings.Replace(orderJSON("o1", "600000", 1, 1, 2, 1234, 100, 0, 0, ts), fmt.Sprintf(`,"time":%d`, ts), "", 1)
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(ordersEnvelope(row)), nil
		})
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
		if err != nil {
			t.Fatalf("orders: %v", err)
		}
		if !list.Complete || len(list.Items) != 0 {
			t.Fatalf("list=%+v", list)
		}
	})

	t.Run("orders field missing or null is empty, [] is valid", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"missing orders", `{"code":200,"data":{}}`},
			{"null orders", `{"code":200,"data":{"orders":null}}`},
			{"wrong orders type", `{"code":200,"data":{"orders":"x"}}`},
			{"empty orders", `{"code":200,"data":{"orders":[]}}`},
			{"data null", `{"code":200,"data":null}`},
			{"data missing", `{"code":200}`},
			{"data array", `{"code":200,"data":[]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
					return jsonResponse(tc.body), nil
				})
				list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{})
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
		invalid := `{"secCode":"000001","status":1}`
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
	t.Run("history range filters locally", func(t *testing.T) {
		from30 := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		to30 := from30
		h := newOrdersHarness()
		list, err := h.adapter.Orders(context.Background(), broker.OrderQuery{From: &from30, To: &to30})
		if err != nil || !list.Complete || ids(list) != "old" {
			t.Fatalf("day30 list=%+v err=%v ids=%s", list, err, ids(list))
		}
		from := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		to := time.Date(2026, 12, 31, 0, 0, 0, 0, beijingLocation)
		h = newOrdersHarness()
		list, err = h.adapter.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
		if err != nil || !list.Complete || ids(list) != "old,a,b,c,d,e,f" {
			t.Fatalf("range list=%+v err=%v ids=%s", list, err, ids(list))
		}
	})
	t.Run("validation errors no request", func(t *testing.T) {
		from := time.Date(2026, 12, 30, 0, 0, 0, 0, beijingLocation)
		to := time.Date(2026, 12, 31, 0, 0, 0, 0, beijingLocation)
		reversedFrom := to
		reversedTo := from
		cases := []struct {
			name string
			q    broker.OrderQuery
			kind broker.ErrorKind
		}{
			{"only from", broker.OrderQuery{From: &from}, broker.ErrInvalidInput},
			{"only to", broker.OrderQuery{To: &to}, broker.ErrInvalidInput},
			{"from after to", broker.OrderQuery{From: &reversedFrom, To: &reversedTo}, broker.ErrInvalidInput},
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
		invalid := `{"secCode":"600000","status":1,"time":1798680600}`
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
	t.Run("trades synthesize fills from orders", func(t *testing.T) {
		h := newOrdersHarness()
		list, err := h.adapter.Trades(context.Background(), broker.TradeQuery{Symbol: "600000.SH"})
		if err != nil {
			t.Fatalf("trades: %v", err)
		}
		if !list.Complete || len(list.Items) != 1 {
			t.Fatalf("list=%+v", list)
		}
		fill := list.Items[0]
		if fill.Ref.ID != "c" || fill.Ref.Symbol != "600000.SH" || fill.TradeID != "c-100" || fill.PriceCents != 10000 || fill.Qty != 100 || !fill.TradedAt.Equal(time.Unix(ts(31, 10, 0), 0)) {
			t.Fatalf("fill=%+v", fill)
		}
		if len(h.requests()) != 1 {
			t.Fatalf("requests=%d", len(h.requests()))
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
			{"number ignored", `12345`, ""},
			{"orderID", `{"orderID":"o1"}`, "o1"},
			{"orderId", `{"orderId":"o2"}`, "o2"},
			{"id", `{"id":"o3"}`, "o3"},
			{"result orderID", `{"result":{"orderID":"o4"}}`, "o4"},
			{"precedence", `{"orderID":"first","orderId":"second","id":"third"}`, "first"},
			{"numeric orderID stops fallback", `{"orderID":123,"id":"x"}`, ""},
			{"whitespace trimmed", `{"orderID":"  o5  "}`, "o5"},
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

	t.Run("success without order id is accepted", func(t *testing.T) {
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
				res, err := h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 1, PriceCents: 100})
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				if res.Outcome != broker.SubmitAccepted || res.Ref.ID != "" || res.Ref.Symbol != "600000.SH" {
					t.Fatalf("res=%+v", res)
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
			{"business rejected default message", func() (*http.Response, error) {
				return jsonResponse(`{"code":500,"data":null}`), nil
			}, "", false, true, "妙想下单失败"},
			{"rate keyword rejected", func() (*http.Response, error) { return jsonResponse(fixture(t, "rate_limited.json")), nil }, "", false, true, "请求过于频繁，请稍后再试"},
			{"rate wins auth rejected", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey无效 too many requests"}`), nil
			}, "", false, true, "apikey无效 too many requests"},
			{"auth keyword rejected", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey无效","data":null}`), nil
			}, "", false, true, "apikey无效"},
			{"http 500", func() (*http.Response, error) { return rawResponse(500, "bad test-key"), nil }, broker.ErrBrokerAPI, true, false, ""},
			{"http 503", func() (*http.Response, error) { return rawResponse(503, "down"), nil }, broker.ErrBrokerAPI, true, false, ""},
			{"http 429", func() (*http.Response, error) { return rawResponse(429, "slow", "Retry-After", "3"), nil }, broker.ErrRateLimited, true, false, ""},
			{"http 401", func() (*http.Response, error) { return rawResponse(401, "no"), nil }, broker.ErrAuthFailed, false, false, ""},
			{"transport", func() (*http.Response, error) { return nil, errors.New("connection reset") }, broker.ErrTransport, true, false, ""},
			{"malformed", func() (*http.Response, error) { return jsonResponse("not json"), nil }, broker.ErrDecode, true, false, ""},
			{"missing code rejected default", func() (*http.Response, error) { return jsonResponse(`{"data":"x"}`), nil }, "", false, true, "妙想下单失败"},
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

	t.Run("cancel by id resolves stock code from orders", func(t *testing.T) {
		ts := time.Date(2026, 12, 31, 9, 30, 0, 0, beijingLocation).Unix()
		row := orderJSON("o1", "000001", 2, 1, 2, 100, 100, 0, 0, ts)
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			switch req.URL.Path {
			case "/base/api/claw/mockTrading/orders":
				return jsonResponse(ordersEnvelope(row)), nil
			case "/base/api/claw/mockTrading/cancel":
				return jsonResponse(`{"code":200,"message":"ok","data":{}}`), nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
		})
		if _, err := h.adapter.Orders(context.Background(), broker.OrderQuery{}); err != nil {
			t.Fatalf("orders: %v", err)
		}
		res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1"})
		if err != nil || res.Outcome != broker.CancelSubmitted {
			t.Fatalf("cancel res=%+v err=%v", res, err)
		}
		reqs := h.requests()
		if len(reqs) != 2 || reqs[1].path != "/base/api/claw/mockTrading/cancel" {
			t.Fatalf("reqs=%+v", reqs)
		}
		if !strings.Contains(reqs[1].body, `"stockCode":"000001"`) {
			t.Fatalf("payload=%s", reqs[1].body)
		}
	})

	t.Run("cancel by unknown id fails after one orders query", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
			if req.URL.Path != "/base/api/claw/mockTrading/orders" {
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return jsonResponse(ordersEnvelope()), nil
		})
		_, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "missing"})
		be := requireBrokerErr(t, err, broker.ErrInvalidInput)
		if be.MaybeSent || len(h.requests()) != 1 {
			t.Fatalf("err=%+v reqs=%d", be, len(h.requests()))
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
			{"string data ignored", `{"code":500,"message":"msg","data":"rmsg string"}`, "msg"},
			{"rate keyword", fixture(t, "rate_limited.json"), "请求过于频繁，请稍后再试"},
			{"auth keyword", `{"code":401,"message":"apikey 无效","data":null}`, "apikey 无效"},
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

	t.Run("success ignores message and data shape", func(t *testing.T) {
		for _, body := range []string{
			`{"code":0,"message":"操作失败","data":{"rmsg":"失败"}}`,
			`{"code":200,"message":"成功","data":null}`,
			`{"code":200,"message":"成功"}`,
			`{"code":200,"data":[]}`,
		} {
			h := newHarness(t, func(req *http.Request, b string) (*http.Response, error) {
				return jsonResponse(body), nil
			})
			res, err := h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
			if err != nil || res.Outcome != broker.CancelSubmitted {
				t.Fatalf("body=%s res=%+v err=%v", body, res, err)
			}
		}
	})

	t.Run("error mapping", func(t *testing.T) {
		cases := []struct {
			name      string
			respond   func() (*http.Response, error)
			kind      broker.ErrorKind
			maybeSent bool
		}{
			{"http 429", func() (*http.Response, error) { return rawResponse(429, "slow"), nil }, broker.ErrRateLimited, true},
			{"http 500", func() (*http.Response, error) { return rawResponse(500, "bad test-key"), nil }, broker.ErrBrokerAPI, true},
			{"transport", func() (*http.Response, error) { return nil, errors.New("reset") }, broker.ErrTransport, true},
			{"malformed", func() (*http.Response, error) { return jsonResponse("not json"), nil }, broker.ErrDecode, true},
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
