package emtl

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestSubmitSuccessFormAndFullRef(t *testing.T) {
	log := &reqLog{}
	srv := newTestServerWithLog(t, log, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Trade/SubmitTradeV2" {
			writeJSON(w, `{"Status":0,"Count":1,"Data":[{"Wtrq":"20261208","Wtbh":"264445"}],"Errcode":0}`)
			return
		}
		http.NotFound(w, r)
	})
	defer srv.Close()
	a := newAdapterForServer(t, srv.URL, "K1")
	res, err := a.Submit(context.Background(), broker.OrderRequest{
		Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1000, TradeDate: "2026-12-08",
	})
	requireNoError(t, err)
	if res.Outcome != broker.SubmitAccepted || res.Ref.ID != "20261208_264445" ||
		res.Ref.Date != "20261208" || res.Ref.ShortID != "264445" || res.Ref.Symbol != "600519.SH" {
		t.Fatalf("result = %+v", res)
	}
	if len(log.all()) != 1 || log.countPath("/Search/GetOrdersData") != 0 {
		t.Fatalf("requests = %+v", log.all())
	}
	rec := log.all()[0]
	if rec.Method != "POST" || rec.Path != "/Trade/SubmitTradeV2" || rec.Query != "validatekey=K1" {
		t.Fatalf("request = %+v", rec)
	}
	wantOrder := []string{"stockCode", "tradeType", "zqmc", "market", "price", "amount"}
	if got := joinString(rec.Order, ","); got != joinString(wantOrder, ",") {
		t.Fatalf("form order = %q", got)
	}
	if rec.Form["stockCode"] != "600519" || rec.Form["tradeType"] != "B" || rec.Form["zqmc"] != "" ||
		rec.Form["market"] != "HA" || rec.Form["price"] != "10.0" || rec.Form["amount"] != "100" {
		t.Fatalf("form = %+v", rec.Form)
	}
	if rec.XRW != "XMLHttpRequest" {
		t.Fatalf("xrw = %q", rec.XRW)
	}
}

func TestSubmitTopLevelRefAndLookupUnique(t *testing.T) {
	t.Run("top-level", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"retcode":0,"Wtrq":"20261208","Wtbh":"9"}`)
		})
		defer srv.Close()
		a := newAdapterForServer(t, srv.URL, "K1")
		res, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "000001.SZ", Side: broker.SideSell, Qty: 200, PriceCents: 372})
		requireNoError(t, err)
		if res.Outcome != broker.SubmitAccepted || res.Ref.ID != "20261208_9" || res.Ref.Symbol != "000001.SZ" {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("only-wtbh-unique-lookup", func(t *testing.T) {
		log := &reqLog{}
		srv := newTestServerWithLog(t, log, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Trade/SubmitTradeV2":
				writeJSON(w, `{"Status":0,"Data":[{"Wtbh":"264445"}]}`)
			case "/Search/GetOrdersData":
				writeJSON(w, `{"Status":0,"Data":[{"Wtrq":"20261208","Wtbh":"264445","Wtsj":"094244","Zqdm":"002398","Mmlb":"S","Wtsl":"100","Wtzt":"已报"}]}`)
			default:
				http.NotFound(w, r)
			}
		})
		defer srv.Close()
		a := newAdapterForServer(t, srv.URL, "K1")
		res, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "002398.SZ", Side: broker.SideSell, Qty: 100, PriceCents: 372})
		requireNoError(t, err)
		if res.Outcome != broker.SubmitAccepted || res.Ref.ID != "20261208_264445" || res.Ref.Date != "20261208" || res.Ref.ShortID != "264445" {
			t.Fatalf("res = %+v", res)
		}
		if log.countPath("/Trade/SubmitTradeV2") != 1 || log.countPath("/Search/GetOrdersData") != 1 {
			t.Fatalf("requests = %+v", log.all())
		}
	})

	for _, tc := range []struct {
		name   string
		lookup string
	}{
		{"zero-match", `{"Status":0,"Data":[{"Wtrq":"20261208","Wtbh":"111"}]}`},
		{"lookup-error", `not-json`},
	} {
		t.Run("only-wtbh-"+tc.name, func(t *testing.T) {
			srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Trade/SubmitTradeV2":
					writeJSON(w, `{"Status":0,"Data":[{"Wtbh":"264445"}]}`)
				case "/Search/GetOrdersData":
					_, _ = io.WriteString(w, tc.lookup)
				default:
					http.NotFound(w, r)
				}
			})
			defer srv.Close()
			a := newAdapterForServer(t, srv.URL, "K1")
			res, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "002398.SZ", Side: broker.SideSell, Qty: 100, PriceCents: 372})
			requireNoError(t, err)
			if res.Outcome != broker.SubmitAccepted || res.Ref.ShortID != "264445" || res.Ref.Date != "" || res.Ref.ID != "" || res.Ref.Symbol != "002398.SZ" {
				t.Fatalf("res = %+v", res)
			}
		})
	}
}

func TestSubmitExplicitRejections(t *testing.T) {
	// Rust check_resp maps upstream Status:-1 to an Api error before outcome parsing.
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"status-minus1", `{"Status":-1,"Message":"委托价格超过跌停价格"}`, "委托价格超过跌停价格"},
		{"status-minus1-error", `{"Status":-1,"error":"拒绝"}`, `upstream returned Status -1: {"Status":-1,"error":"拒绝"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tc.body)
			}, "K1")
			_, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != broker.ErrBrokerAPI || !be.MaybeSent || be.RawSummary != tc.want {
				t.Fatalf("err = %#v want summary %q", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"retcode-minus1", `{"retcode":-1,"error":"bad"}`, "bad"},
		{"missing-status", `{}`, "Order creation failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tc.body)
			}, "K1")
			res, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
			requireNoError(t, err)
			if res.Outcome != broker.SubmitRejected || res.RejectReason != tc.want || res.RawSummary != tc.want {
				t.Fatalf("res = %+v want reason %q", res, tc.want)
			}
		})
	}
	t.Run("errcode-success-missing-wtbh", func(t *testing.T) {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":0,"Errcode":5,"Message":"错误码"}`)
		}, "K1")
		_, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrDecode || !be.MaybeSent {
			t.Fatalf("err = %#v", err)
		}
	})
}

func TestSubmitSuccessMissingWtbhIsDecodeMaybeSent(t *testing.T) {
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0,"Data":[{"Htxh":"1"}]}`)
	}, "K1")
	res, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
	be, ok := err.(*broker.BrokerError)
	if !ok || be.Kind != broker.ErrDecode || !be.MaybeSent {
		t.Fatalf("err = %#v res=%+v", err, res)
	}
}

func TestSubmitPostSendErrorsMaybeSent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		header     string
		wantKind   broker.ErrorKind
		retryAfter time.Duration
	}{
		{"429", 429, "busy", "9", broker.ErrRateLimited, 9 * time.Second},
		{"500", 500, "oops", "", broker.ErrBrokerAPI, 0},
		{"non-json", 200, "not-json", "", broker.ErrDecode, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "K1")
			_, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != tc.wantKind || !be.MaybeSent {
				t.Fatalf("err = %#v", err)
			}
			if tc.retryAfter > 0 && be.RetryAfter != tc.retryAfter {
				t.Fatalf("retryAfter = %v", be.RetryAfter)
			}
		})
	}

	t.Run("transport", func(t *testing.T) {
		a, srv, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":0,"Wtrq":"20261208","Wtbh":"1"}`)
		}, "K1")
		srv.Close()
		_, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrTransport || !be.MaybeSent {
			t.Fatalf("err = %#v", err)
		}
	})

	t.Run("status-minus2-session-expired-not-maybe-sent", func(t *testing.T) {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":-2}`)
		}, "K1")
		_, err := a.Submit(context.Background(), broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 372})
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrSessionExpired || be.MaybeSent {
			t.Fatalf("err = %#v", err)
		}
		if a.client.ValidateKey() != "K1" {
			t.Fatalf("SessionExpired without credentials preserves key, got %q", a.client.ValidateKey())
		}
	})
}

func TestSubmitInvalidInputBeforeSend(t *testing.T) {
	log := &reqLog{}
	srv := newTestServerWithLog(t, log, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	defer srv.Close()
	a := newAdapterForServer(t, srv.URL, "K1")
	for _, req := range []broker.OrderRequest{
		{Symbol: "830799.BJ", Side: broker.SideBuy, Qty: 100, PriceCents: 100},
		{Symbol: "600519.SH", Side: "hold", Qty: 100, PriceCents: 100},
		{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 0, PriceCents: 100},
		{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 0},
	} {
		_, err := a.Submit(context.Background(), req)
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrInvalidInput || be.MaybeSent {
			t.Fatalf("req %+v err = %#v", req, err)
		}
	}
	if len(log.all()) != 0 {
		t.Fatalf("invalid input must not send: %+v", log.all())
	}
}

func TestCancelReferencesAndForms(t *testing.T) {
	log := &reqLog{}
	srv := newTestServerWithLog(t, log, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Trade/RevokeOrders" {
			_, _ = io.WriteString(w, "0: 您的撤单委托已提交，可至当日委托查看撤单结果")
			return
		}
		http.NotFound(w, r)
	})
	defer srv.Close()
	a := newAdapterForServer(t, srv.URL, "K1")

	cases := []struct {
		name string
		ref  broker.OrderRef
	}{
		{"date-short", broker.OrderRef{Date: "20261208", ShortID: "264445"}},
		{"id-only", broker.OrderRef{ID: "20261208_264445"}},
		{"all-consistent", broker.OrderRef{ID: "20261208_264445", Date: "20261208", ShortID: "264445"}},
	}
	for _, tc := range cases {
		res, err := a.Cancel(context.Background(), tc.ref)
		requireNoError(t, err)
		if res.Outcome != broker.CancelSubmitted {
			t.Fatalf("%s result = %+v", tc.name, res)
		}
	}
	reqs := log.all()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d", len(reqs))
	}
	for _, rec := range reqs {
		if rec.Path != "/Trade/RevokeOrders" || rec.Query != "validatekey=K1" || rec.Form["revokes"] != "20261208_264445" {
			t.Fatalf("cancel request = %+v", rec)
		}
		if got := joinString(rec.Order, ","); got != "revokes" {
			t.Fatalf("order = %q", got)
		}
	}

	before := len(log.all())
	for _, ref := range []broker.OrderRef{
		{},
		{ShortID: "1"},
		{Date: "20261208"},
		{ID: "bad"},
		{ID: "20261208_264445", Date: "20261209", ShortID: "264445"},
		{ID: "20261208_264445", Date: "20261208", ShortID: "999"},
	} {
		_, err := a.Cancel(context.Background(), ref)
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrInvalidInput || be.MaybeSent {
			t.Fatalf("ref %+v err = %#v", ref, err)
		}
	}
	if len(log.all()) != before {
		t.Fatal("invalid refs must not send")
	}
}

func TestCancelOutcomeRejectedAndErrors(t *testing.T) {
	t.Run("rejected-keywords", func(t *testing.T) {
		for _, text := range []string{"撤单失败", "已成交无法撤销", "部分成交后撤单", ""} {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, text)
			}, "K1")
			res, err := a.Cancel(context.Background(), broker.OrderRef{ID: "20261208_1"})
			requireNoError(t, err)
			if res.Outcome != broker.CancelRejected || res.RejectReason != text {
				t.Fatalf("text %q result = %+v", text, res)
			}
		}
	})

	for _, tc := range []struct {
		name     string
		status   int
		body     string
		header   string
		wantKind broker.ErrorKind
		headerWA bool
	}{
		{"429", 429, "busy", "4", broker.ErrRateLimited, true},
		{"500", 500, "oops", "", broker.ErrBrokerAPI, true},
		{"status-minus2", 200, `{"Status":-2}`, "", broker.ErrSessionExpired, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "K1")
			_, err := a.Cancel(context.Background(), broker.OrderRef{ID: "20261208_1"})
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != tc.wantKind || be.MaybeSent != tc.headerWA {
				t.Fatalf("err = %#v", err)
			}
			if tc.wantKind == broker.ErrRateLimited && be.RetryAfter != 4*time.Second {
				t.Fatalf("retryAfter = %v", be.RetryAfter)
			}
		})
	}

	t.Run("transport", func(t *testing.T) {
		a, srv, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {}, "K1")
		srv.Close()
		_, err := a.Cancel(context.Background(), broker.OrderRef{ID: "20261208_1"})
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrTransport || !be.MaybeSent {
			t.Fatalf("err = %#v", err)
		}
	})
}

func joinString(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}
