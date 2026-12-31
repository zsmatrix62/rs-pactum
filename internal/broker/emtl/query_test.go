package emtl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestOrdersTodayParsingStatusesAndRequest(t *testing.T) {
	rows := []string{
		`{"Wtrq":"20261208","Wtsj":"094244","Wtbh":"1","Zqdm":"002398","Market":"SA","Mmlb":"S","Wtsl":"100","Wtzt":"已报","Cjsl":"0","Cjjg":"3.720"}`,
		`{"Wtrq":"20261208","Wtsj":"094245","Wtbh":"2","Zqdm":"600519","Market":"HA","Mmlb":"B","Wtsl":"200","Wtzt":"部成","Cjsl":"100"}`,
		`{"Wtrq":"20261208","Wtsj":"094246","Wtbh":"3","Zqdm":"002398","Mmlb":"S","Wtsl":"300","Wtzt":"已成","Cjsl":"300"}`,
		`{"Wtrq":"20261208","Wtsj":"094247","Wtbh":"4","Zqdm":"002398","Mmlb":"B","Wtsl":"400","Wtzt":"已撤","Cjsl":"0"}`,
		`{"Wtrq":"20261208","Wtsj":"094248","Wtbh":"5","Zqdm":"002398","Mmlb":"B","Wtsl":"500","Wtzt":"废单","Cjsl":"0","Bzxx":"价格错误"}`,
		`{"Wtrq":"20261208","Wtsj":"094249","Wtbh":"6","Zqdm":"002398","Mmlb":"B","Wtsl":"600","Wtzt":"已拒绝"}`,
		`{"Wtrq":"20261208","Wtsj":"094250","Wtbh":"7","Zqdm":"002398","Mmlb":"B","Wtsl":"700","Wtzt":"已提交"}`,
		`{"Wtrq":"20261208","Wtsj":"094251","Wtbh":"8","Zqdm":"002398","Mmlb":"B","Wtsl":"800","Wtzt":"已撤销"}`,
		`{"Wtrq":"20261208","Wtsj":"094252","Wtbh":"9","Zqdm":"002398","Mmlb":"B","Wtsl":"900","Wtzt":"全部成交"}`,
		`{"Wtrq":"20261208","Wtsj":"094253","Wtbh":"10","Zqdm":"002398","Mmlb":"B","Wtsl":"1000","Wtzt":"部分成交"}`,
		`{"Wtrq":"20261208","Wtsj":"094254","Wtbh":"11","Zqdm":"002398","Mmlb":"B","Wtsl":"1100","Wtzt":"拒单","Bzxx":""}`,
		`{"Wtrq":"20261208","Wtsj":"094255","Wtbh":"12","Zqdm":"002398","Mmlb":"B","Wtsl":"1200","Wtzt":"已废单"}`,
		`{"Wtrq":"20261208","Wtsj":"094256","Wtbh":"13","Zqdm":"002398","Mmlb":"B","Wtsl":"1300","Wtzt":"奇怪状态"}`,
	}
	body := `{"Status":0,"Count":13,"Data":[` + strings.Join(rows, ",") + `]}`
	a, _, log := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	list, err := a.Orders(context.Background(), broker.OrderQuery{})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 13 {
		t.Fatalf("complete=%v len=%d", list.Complete, len(list.Items))
	}
	if len(log.all()) != 1 {
		t.Fatalf("requests = %d", len(log.all()))
	}
	req := log.all()[0]
	if req.Method != "POST" || req.Path != "/Search/GetOrdersData" || req.Query != "validatekey=K1" {
		t.Fatalf("req = %+v", req)
	}
	if req.RawBody != "qqhs=100&dwc=" {
		t.Fatalf("body = %q", req.RawBody)
	}
	if req.XRW != "XMLHttpRequest" {
		t.Fatalf("xrw = %q", req.XRW)
	}

	wants := []broker.OrderStatus{
		broker.StatusSubmitted, broker.StatusPartiallyFilled, broker.StatusFilled,
		broker.StatusCanceled, broker.StatusRejected, broker.StatusRejected,
		broker.StatusSubmitted, broker.StatusCanceled, broker.StatusFilled,
		broker.StatusPartiallyFilled, broker.StatusRejected, broker.StatusRejected,
		broker.StatusUnknown,
	}
	for i, want := range wants {
		if list.Items[i].Status != want {
			t.Errorf("item %d status=%s want=%s (raw=%s)", i, list.Items[i].Status, want, list.Items[i].RawStatus)
		}
	}
	first := list.Items[0]
	if first.Ref.ID != "20261208_1" || first.Ref.ShortID != "1" || first.Ref.Date != "20261208" ||
		first.Symbol != "002398.SZ" || first.Side != broker.SideSell || first.Qty != 100 ||
		first.RawStatus != "已报" || first.OrderTime.Hour() != 9 || first.OrderTime.Minute() != 42 {
		t.Fatalf("first item = %+v", first)
	}
	if first.AvgPriceCents == nil || *first.AvgPriceCents != 372 {
		t.Fatalf("avg price = %v", first.AvgPriceCents)
	}
	if list.Items[4].RejectReason != "价格错误" || list.Items[10].RejectReason != "拒单" ||
		list.Items[11].RejectReason != "已废单" {
		t.Fatalf("reject reasons: %q %q %q", list.Items[4].RejectReason, list.Items[10].RejectReason, list.Items[11].RejectReason)
	}
	if list.Items[12].RawStatus != "奇怪状态" || list.Items[12].Status != broker.StatusUnknown {
		t.Fatalf("unknown row = %+v", list.Items[12])
	}
	if list.Items[6].Status != broker.StatusSubmitted || list.Items[7].Status != broker.StatusCanceled ||
		list.Items[8].Status != broker.StatusFilled || list.Items[9].Status != broker.StatusPartiallyFilled {
		t.Fatalf("alias statuses wrong")
	}
}

func TestOrdersFilteringDedupLimitAndComplete(t *testing.T) {
	body := `{"Status":0,"Data":[{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已报"},{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已报"},{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"2","Zqdm":"600519","Mmlb":"S","Wtsl":"200","Wtzt":"已成"},{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"3","Zqdm":"002398","Mmlb":"B","Wtsl":"300","Wtzt":"奇怪"}]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	list, err := a.Orders(context.Background(), broker.OrderQuery{Symbol: "002398.SZ"})
	requireNoError(t, err)
	if len(list.Items) != 2 || !list.Complete {
		t.Fatalf("symbol filter: len=%d complete=%v items=%+v", len(list.Items), list.Complete, list.Items)
	}
	list, err = a.Orders(context.Background(), broker.OrderQuery{OpenOnly: true})
	requireNoError(t, err)
	if len(list.Items) != 2 || !list.Complete { // dedup row1 + unknown row3; filled row2 excluded
		t.Fatalf("open filter: len=%d complete=%v", len(list.Items), list.Complete)
	}
	ref := broker.OrderRef{ID: "20261208_3"}
	list, err = a.Orders(context.Background(), broker.OrderQuery{Ref: &ref})
	requireNoError(t, err)
	if len(list.Items) != 1 || list.Items[0].Ref.ShortID != "3" || !list.Complete {
		t.Fatalf("ref filter: %+v", list)
	}
	// Limit truncation makes Complete false even after filtering.
	list, err = a.Orders(context.Background(), broker.OrderQuery{Limit: 1, Symbol: "002398.SZ"})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 1 {
		t.Fatalf("limit result: %+v", list)
	}
	// Raw count >= 100 forces Complete=false even with Limit 1000.
	var rows []string
	for i := 0; i < 100; i++ {
		rows = append(rows, fmt.Sprintf(`{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"%d","Zqdm":"002398","Mmlb":"B","Wtsl":"1","Wtzt":"已报"}`, i))
	}
	body100 := `{"Status":0,"Data":[` + strings.Join(rows, ",") + `]}`
	a2, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body100)
	}, "K1")
	list, err = a2.Orders(context.Background(), broker.OrderQuery{Limit: 1000})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 100 {
		t.Fatalf("100 rows complete=%v len=%d", list.Complete, len(list.Items))
	}
}

func TestOrdersErrorsAndIncomplete(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		status   int
		header   string
		wantKind broker.ErrorKind
	}{
		{"non-json", "plain text", 200, "", broker.ErrDecode},
		{"empty", "", 200, "", broker.ErrDecode},
		{"empty-object", "{}", 200, "", broker.ErrDecode},
		{"errcode", `{"Status":0,"Errcode":7,"Message":"bad"}`, 200, "", broker.ErrBrokerAPI},
		{"429", "busy", 429, "5", broker.ErrRateLimited},
		{"500", "oops", 500, "", broker.ErrBrokerAPI},
		{"status-minus2", `{"Status":-2}`, 200, "", broker.ErrSessionExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "K1")
			_, err := a.Orders(context.Background(), broker.OrderQuery{})
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != tc.wantKind || be.MaybeSent {
				t.Fatalf("err = %#v, want %s", err, tc.wantKind)
			}
			if tc.wantKind == broker.ErrRateLimited && be.RetryAfter != 5*time.Second {
				t.Fatalf("retryAfter = %v", be.RetryAfter)
			}
			if tc.wantKind == broker.ErrSessionExpired && a.client.ValidateKey() != "" {
				t.Fatal("SessionExpired should clear key")
			}
			if tc.wantKind != broker.ErrSessionExpired && tc.name != "non-json" && tc.name != "empty" && tc.name != "empty-object" && a.client.ValidateKey() != "K1" {
				t.Fatal("API error should preserve key")
			}
		})
	}

	t.Run("count-gt-len-incomplete", func(t *testing.T) {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":0,"Count":3,"Data":[{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"1","Wtzt":"已报"}]}`)
		}, "K1")
		list, err := a.Orders(context.Background(), broker.OrderQuery{})
		requireNoError(t, err)
		if list.Complete || len(list.Items) != 1 {
			t.Fatalf("list = %+v", list)
		}
	})

	t.Run("skipped-row-incomplete", func(t *testing.T) {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":0,"Data":[{"Wtrq":"20261208","Wtsl":"1","Wtzt":"已报"},{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"2","Zqdm":"002398","Mmlb":"B","Wtsl":"1","Wtzt":"已报"}]}`)
		}, "K1")
		list, err := a.Orders(context.Background(), broker.OrderQuery{})
		requireNoError(t, err)
		if list.Complete || len(list.Items) != 1 || list.Items[0].Ref.ShortID != "2" {
			t.Fatalf("list = %+v", list)
		}
	})
}

func TestTradesParsingFallbackTimeAndDedup(t *testing.T) {
	body := `{"Status":0,"Count":6,"Data":[{"Wtrq":"20261208","Cjrq":"20261208","Cjsj":"094244","Cjbh":"T1","Wtbh":"264445","Zqdm":"002398","Market":"SA","Cjjg":"3.725","Cjsl":"100","Wtjg":"3.720"},{"Cjrq":"20261208","Cjsj2":"094250","Cjbh":"T2","Wtbh":"264445","Wtrq":"20261207","Zqdm":"002398","Cjjg":"","Wtjg":"3.710","Cjsl":"200"},{"Cjrq":"20261208","Cjsj":"094300","Cjbh":"T3","Wtbh":"111111","Cjjg":"9.990","Cjsl":"100"},{"Wtrq":"20261208","Cjrq":"20261208","Cjsj":"094300","Cjbh":"T1","Wtbh":"264445","Zqdm":"002398","Market":"SA","Cjjg":"3.725","Cjsl":"100"},{"Cjrq":"20261208","Cjsj":"094300","Wtbh":"222","Cjjg":"1.00","Cjsl":"1"},{"Cjrq":"20261208","Cjsj":"094300","Cjbh":"T4","Cjjg":"1.00","Cjsl":"1"}]}`
	a, _, log := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	list, err := a.Trades(context.Background(), broker.TradeQuery{})
	requireNoError(t, err)
	if len(list.Items) != 2 {
		t.Fatalf("items = %+v", list.Items)
	}
	// Skipped two invalid rows => Complete=false.
	if list.Complete {
		t.Fatal("skipped rows must set Complete=false")
	}
	if log.countPath("/Search/GetDealData") != 1 || log.all()[0].RawBody != "qqhs=100&dwc=" {
		t.Fatalf("request = %+v", log.all())
	}
	f1 := list.Items[0]
	if f1.TradeID != "T1" || f1.PriceCents != 373 || f1.Qty != 100 || f1.Ref.ID != "20261208_264445" ||
		f1.Ref.Symbol != "002398.SZ" || f1.TradedAt.Hour() != 9 || f1.TradedAt.Minute() != 42 || f1.TradedAt.Second() != 44 {
		t.Fatalf("fill1 = %+v", f1)
	}
	f2 := list.Items[1]
	if f2.PriceCents != 371 || f2.Qty != 200 || f2.Ref.Date != "20261207" || f2.Ref.ID != "20261207_264445" ||
		f2.TradedAt.Second() != 50 {
		t.Fatalf("fill2 = %+v", f2)
	}
}

func TestTradesFilterLimitAndMissingCjbh(t *testing.T) {
	body := `{"Status":0,"Data":[{"Wtrq":"20261208","Cjrq":"20261208","Cjsj":"094244","Cjbh":"T1","Wtbh":"1","Zqdm":"002398","Cjjg":"3.72","Cjsl":"100"},{"Wtrq":"20261208","Cjrq":"20261208","Cjsj":"094245","Cjbh":"T2","Wtbh":"2","Zqdm":"600519","Cjjg":"10.00","Cjsl":"200"},{"Cjrq":"20261208","Cjsj":"094246","Wtbh":"3","Cjjg":"10.00","Cjsl":"300"}]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	list, err := a.Trades(context.Background(), broker.TradeQuery{Symbol: "002398.SZ"})
	requireNoError(t, err)
	if len(list.Items) != 1 || list.Items[0].TradeID != "T1" || list.Complete {
		t.Fatalf("symbol trade filter: %+v", list)
	}
	ref := broker.OrderRef{ShortID: "2"}
	list, err = a.Trades(context.Background(), broker.TradeQuery{Ref: &ref})
	requireNoError(t, err)
	if len(list.Items) != 1 || list.Items[0].TradeID != "T2" || list.Complete {
		t.Fatalf("ref trade filter: %+v", list)
	}
}

func TestTradesFailedRowOnlyCompleteFalse(t *testing.T) {
	body := `{"Status":0,"Data":[{"Cjrq":"20261208","Cjsj":"094244","Cjbh":"T1","Wtbh":"1","Cjjg":"3.72","Cjsl":"100"}]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	list, err := a.Trades(context.Background(), broker.TradeQuery{})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 0 {
		t.Fatalf("missing symbol/order-date row must be skipped: %+v", list)
	}
}

func TestHistoryOrdersWindowsDirectionAndForms(t *testing.T) {
	var reqs []recReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recordRequest(r)
		reqs = append(reqs, rec)
		if r.URL.Path != "/Search/GetHisOrdersData" {
			http.NotFound(w, r)
			return
		}
		// return one row per window using st as Wtrq
		date := rec.Form["st"]
		date = strings.ReplaceAll(date, "-", "")
		row := fmt.Sprintf(`{"Wtrq":"%s","Wtsj":"100000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已成"}`, date)
		writeJSON(w, "{\"Status\":0,\"Data\":["+row+"]}")
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	a.client.mu.Lock()
	a.client.validateKey = "K1"
	a.client.mu.Unlock()
	from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 31, 15, 30, 0, 0, time.UTC)
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
	requireNoError(t, err)
	if len(reqs) < 2 {
		t.Fatalf("expected multiple windows, got %d", len(reqs))
	}
	if !list.Complete {
		t.Fatalf("small windows should be complete: %+v", list)
	}
	if len(list.Items) != len(reqs) {
		t.Fatalf("items=%d reqs=%d", len(list.Items), len(reqs))
	}
	var prevStart string
	for i, rec := range reqs {
		if rec.Method != "POST" || rec.Path != "/Search/GetHisOrdersData" || rec.Query != "validatekey=K1" {
			t.Fatalf("req %d: %+v", i, rec)
		}
		if got := strings.Join(rec.Order, ","); got != "qqhs,dwc,st,et" {
			t.Fatalf("history form order = %q", got)
		}
		if rec.Form["qqhs"] == "" || rec.Form["dwc"] != "" {
			t.Fatalf("history form = %+v", rec.Form)
		}
		if i == 0 && rec.Form["et"] != "2026-12-31" {
			t.Fatalf("newest window et = %q", rec.Form["et"])
		}
		if i > 0 && rec.Form["et"] != prevStart {
			// previous window start is inclusive; older window must end the previous day
			// handled below via date math
		}
		start, _ := parseYMD(rec.Form["st"])
		end, _ := parseYMD(rec.Form["et"])
		if daysBetween(start, end) > 730 {
			t.Fatalf("window %d spans %d days", i, daysBetween(start, end))
		}
		if i > 0 {
			prev, ok := parseYMD(prevStart)
			if !ok {
				t.Fatal("bad prev start")
			}
			before, _ := previousDay(prev)
			if formatYMD(before) != rec.Form["et"] {
				t.Fatalf("windows overlap/gap: newer start=%s older end=%s", prevStart, rec.Form["et"])
			}
		}
		prevStart = rec.Form["st"]
	}
	last := reqs[len(reqs)-1]
	if last.Form["st"] != "2024-01-01" {
		t.Fatalf("oldest start = %q", last.Form["st"])
	}
}

func TestHistoryLimitStopsAndCompleteFalse(t *testing.T) {
	var reqs []recReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recordRequest(r)
		reqs = append(reqs, rec)
		// Always return qqhs rows to hit cap.
		n := 0
		_, _ = fmt.Sscanf(rec.Form["qqhs"], "%d", &n)
		var rows []string
		for i := 0; i < n; i++ {
			rows = append(rows, fmt.Sprintf(`{"Wtrq":"20261201","Wtsj":"100000","Wtbh":"%d","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已成"}`, i))
		}
		writeJSON(w, "{\"Status\":0,\"Data\":["+strings.Join(rows, ",")+"]}")
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	a.client.mu.Lock()
	a.client.validateKey = "K1"
	a.client.mu.Unlock()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to, Limit: 3})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 3 || len(reqs) != 1 || reqs[0].Form["qqhs"] != "3" {
		t.Fatalf("list=%+v reqs=%d form=%v", list, len(reqs), reqs[0].Form)
	}
}

func TestHistoryQueryErrorFailsWholeAndValidation(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		writeJSON(w, `{"Status":0,"Data":[{"Wtrq":"20261201","Wtsj":"100000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已成"}]}`)
		if hits == 1 {
			// first window fails
		}
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	a.client.mu.Lock()
	a.client.validateKey = "K1"
	a.client.mu.Unlock()
	from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	_, err := a.Orders(context.Background(), broker.OrderQuery{From: &from})
	be := err.(*broker.BrokerError)
	if be.Kind != broker.ErrInvalidInput || be.MaybeSent {
		t.Fatalf("from-only err = %+v", be)
	}
	_, err = a.Orders(context.Background(), broker.OrderQuery{To: &to})
	if err.(*broker.BrokerError).Kind != broker.ErrInvalidInput {
		t.Fatalf("to-only err = %v", err)
	}
	revFrom := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	revTo := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = a.Orders(context.Background(), broker.OrderQuery{From: &revFrom, To: &revTo})
	if err.(*broker.BrokerError).Kind != broker.ErrInvalidInput {
		t.Fatalf("reverse err = %v", err)
	}
	if hits != 0 {
		t.Fatal("validation errors must not query")
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer failSrv.Close()
	a2 := NewAdapter(Config{BaseURL: failSrv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	a2.client.mu.Lock()
	a2.client.validateKey = "K1"
	a2.client.mu.Unlock()
	list, err := a2.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
	be2, ok := err.(*broker.BrokerError)
	if !ok || be2.Kind != broker.ErrBrokerAPI {
		t.Fatalf("window failure err=%#v", err)
	}
	if len(list.Items) != 0 || list.Complete {
		t.Fatalf("partial result must not leak: %+v", list)
	}
}

func TestHistoryTradesAndTradeQueryValidation(t *testing.T) {
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		if r.URL.Path == "/Search/GetHisDealData" {
			writeJSON(w, `{"Status":0,"Data":[{"Wtrq":"20261208","Cjrq":"20261208","Cjsj":"094244","Cjbh":"T1","Wtbh":"1","Zqdm":"002398","Cjjg":"3.72","Cjsl":"100"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	a.client.mu.Lock()
	a.client.validateKey = "K1"
	a.client.mu.Unlock()
	from := time.Date(2026, 12, 8, 0, 0, 0, 0, beijingZone)
	to := time.Date(2026, 12, 8, 23, 0, 0, 0, beijingZone)
	list, err := a.Trades(context.Background(), broker.TradeQuery{From: &from, To: &to})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 1 || list.Items[0].TradeID != "T1" {
		t.Fatalf("history trades = %+v", list)
	}
	rec := log.all()[0]
	if rec.Path != "/Search/GetHisDealData" || rec.Form["st"] != "2026-12-08" || rec.Form["et"] != "2026-12-08" {
		t.Fatalf("request = %+v", rec)
	}
	if _, err := a.Trades(context.Background(), broker.TradeQuery{From: &from}); err.(*broker.BrokerError).Kind != broker.ErrInvalidInput {
		t.Fatalf("from only err = %v", err)
	}
}

func TestQueryUnmarshalRowsSkipsBadJSONType(t *testing.T) {
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0,"Data":[{"Wtrq":"20261208","Wtbh":{"bad":1},"Mmlb":"B","Wtsl":"1","Wtzt":"已报"},{"Wtrq":"20261208","Wtsj":"093000","Wtbh":"2","Zqdm":"002398","Mmlb":"B","Wtsl":"1","Wtzt":"已报"}]}`)
	}, "K1")
	list, err := a.Orders(context.Background(), broker.OrderQuery{})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 1 || list.Items[0].Ref.ShortID != "2" {
		t.Fatalf("list=%+v", list)
	}
}

var _ = json.Valid
