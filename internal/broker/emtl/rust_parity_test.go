package emtl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestSessionExpiryTriggersReloginAndRetryOnce(t *testing.T) {
	png := tinyPNG(t)
	var logins atomic.Int32
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		switch r.URL.Path {
		case "/Login/YZM":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/Login/Authentication":
			n := logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "s", Path: "/"})
			writeJSON(w, `{"Status":0}`)
			_ = n
		case "/Trade/Buy":
			_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="K%d">`, logins.Load())
		case "/Search/GetOrdersData":
			if logins.Load() == 1 {
				writeJSON(w, `{"Status":-2}`)
				return
			}
			writeJSON(w, `{"Status":0,"Data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "1234"}, Sleep: noopSleep(nil)})
	if _, err := c.Login(context.Background(), "alice", "hunter2"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.QueryOrders(context.Background()); err != nil {
		t.Fatalf("query after relogin: %v", err)
	}
	if logins.Load() != 2 {
		t.Fatalf("logins = %d, want 2", logins.Load())
	}
	if log.countPath("/Search/GetOrdersData") != 2 {
		t.Fatalf("orders requests = %d, want 2", log.countPath("/Search/GetOrdersData"))
	}
	if c.ValidateKey() != "K2" {
		t.Fatalf("validate key = %q, want K2", c.ValidateKey())
	}
}

func TestSessionExpirySecondFailureNotRetried(t *testing.T) {
	png := tinyPNG(t)
	var logins atomic.Int32
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		switch r.URL.Path {
		case "/Login/YZM":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/Login/Authentication":
			logins.Add(1)
			writeJSON(w, `{"Status":0}`)
		case "/Trade/Buy":
			_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="K%d">`, logins.Load())
		case "/Search/GetOrdersData":
			writeJSON(w, `{"Status":-2}`)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "1234"}, Sleep: noopSleep(nil)})
	if _, err := c.Login(context.Background(), "alice", "hunter2"); err != nil {
		t.Fatal(err)
	}
	_, err := c.QueryOrders(context.Background())
	if !isKind(err, ErrorKindSession) {
		t.Fatalf("err = %v, want SessionExpired", err)
	}
	if logins.Load() != 2 || log.countPath("/Search/GetOrdersData") != 2 {
		t.Fatalf("logins=%d orders=%d", logins.Load(), log.countPath("/Search/GetOrdersData"))
	}
}

func TestConcurrentExpiryReloginOnce(t *testing.T) {
	png := tinyPNG(t)
	var logins atomic.Int32
	var initialQueries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Login/YZM":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/Login/Authentication":
			n := logins.Add(1)
			if n > 1 {
				// Ensure both concurrent queries observed expiry before relogin completes.
				for initialQueries.Load() < 2 {
					time.Sleep(time.Millisecond)
				}
			}
			writeJSON(w, `{"Status":0}`)
		case "/Trade/Buy":
			_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="K%d">`, logins.Load())
		case "/Com/queryAssetAndPositionV1":
			if initialQueries.Add(1) <= 2 {
				writeJSON(w, `{"Status":-2}`)
				return
			}
			writeJSON(w, `{"Status":0,"Data":[]}`)
		case "/MarginSearch/queryCreditNewPosV2":
			if initialQueries.Add(1) <= 2 {
				writeJSON(w, `{"Status":-2}`)
				return
			}
			writeJSON(w, `{"Status":0,"Data":[]}`)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "1234"}, Sleep: noopSleep(nil)})
	if _, err := c.Login(context.Background(), "alice", "hunter2"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, fn := range []func(context.Context) (*Response[json.RawMessage], error){c.QueryAssetAndPosition, c.QueryCreditAssetAndPosition} {
		wg.Add(1)
		go func(fn func(context.Context) (*Response[json.RawMessage], error)) {
			defer wg.Done()
			if _, err := fn(context.Background()); err != nil {
				errs <- err
			}
		}(fn)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("query error: %v", err)
	}
	if logins.Load() != 2 {
		t.Fatalf("logins = %d, want 2 (initial + one relogin)", logins.Load())
	}
}

func TestUnifiedAssetsMergesAndToleratesFailures(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://127.0.0.1:1", Sleep: noopSleep(nil)})
	_ = c
	writeBoth := func(normal, credit string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Com/queryAssetAndPositionV1":
				if normal == "" {
					http.NotFound(w, r)
					return
				}
				writeJSON(w, normal)
			case "/MarginSearch/queryCreditNewPosV2":
				if credit == "" {
					http.NotFound(w, r)
					return
				}
				writeJSON(w, credit)
			}
		}))
	}
	t.Run("both", func(t *testing.T) {
		srv := writeBoth(`{"Status":0,"Data":["normal"]}`, `{"Status":0,"Data":["credit"]}`)
		defer srv.Close()
		cl := NewClient(Config{BaseURL: srv.URL})
		cl.setValidateKey("K")
		assets := cl.UnifiedAssetsAndPositions(context.Background())
		if assets.Normal == nil || assets.Credit == nil || len(assets.Normal.Data) != 1 || len(assets.Credit.Data) != 1 {
			t.Fatalf("assets = %+v", assets)
		}
	})
	t.Run("one-fails", func(t *testing.T) {
		srv := writeBoth(`{"Status":0,"Data":["normal"]}`, "")
		defer srv.Close()
		cl := NewClient(Config{BaseURL: srv.URL})
		cl.setValidateKey("K")
		assets := cl.UnifiedAssetsAndPositions(context.Background())
		if assets.Normal == nil || assets.Credit != nil {
			t.Fatalf("assets = %+v", assets)
		}
	})
	t.Run("both-fail", func(t *testing.T) {
		srv := writeBoth("", "")
		defer srv.Close()
		cl := NewClient(Config{BaseURL: srv.URL})
		cl.setValidateKey("K")
		assets := cl.UnifiedAssetsAndPositions(context.Background())
		if assets.Normal != nil || assets.Credit != nil {
			t.Fatalf("assets = %+v", assets)
		}
	})
}

func TestQueryResponseRulesMatchRust(t *testing.T) {
	newClient := func(t *testing.T, handler http.HandlerFunc) *Client {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		c := NewClient(Config{BaseURL: srv.URL})
		c.setValidateKey("K")
		return c
	}
	t.Run("empty-object-accepted", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `{}`) })
		if _, err := c.QueryOrders(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("errcode-ignored", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":0,"Errcode":7,"Data":[]}`)
		})
		resp, err := c.QueryOrders(context.Background())
		if err != nil || resp.Errcode == nil || resp.Errcode.Value != 7 {
			t.Fatalf("resp=%+v err=%v", resp, err)
		}
	})
	t.Run("string-status-minus1", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":"-1","Message":"  您输入的信息有误  "}`)
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindAPI) || err.Error() != "您输入的信息有误" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("status-minus1-no-message", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":-1}`)
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindAPI) || !strings.Contains(err.Error(), "Status -1") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("image-404-bypasses-check-resp", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("\x89PNG"))
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindDecode) {
			t.Fatalf("err = %v, want Decode", err)
		}
	})
	t.Run("http-503", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "upstream down")
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindAPI) {
			t.Fatalf("err = %v", err)
		}
		e := err.(*Error)
		if e.StatusCode != 503 || e.Message != "HTTP error: 503" || e.Response != "upstream down" {
			t.Fatalf("api error = %+v", e)
		}
	})
	t.Run("float-status-minus2", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":-2.0}`)
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindSession) {
			t.Fatalf("err = %v, want SessionExpired", err)
		}
		if c.ValidateKey() != "K" {
			t.Fatal("session error without credentials must preserve key")
		}
	})
	t.Run("non-json-200-decode", func(t *testing.T) {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "not json")
		})
		_, err := c.QueryOrders(context.Background())
		if !isKind(err, ErrorKindDecode) || err.Error() != "invalid JSON response" {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestOrderOutcomeRustFieldRules(t *testing.T) {
	out, err := parseOrderOutcome([]byte(`{"Status":0,"Data":[{"Wtrq":20261208,"Wtbh":"9"}]}`))
	if err != nil || !out.Success || out.OrderDate != "" || out.OrderNo != "9" || out.DateConfirmed || out.OrderID != "" {
		t.Fatalf("numeric Wtrq ignored: %+v %v", out, err)
	}
	if !out.NeedsDateLookup() {
		t.Fatal("successful order with Wtbh and no Wtrq needs date lookup")
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Data":[{"Wtrq":"","Wtbh":"9"}]}`))
	if err != nil || !out.Success || !out.DateConfirmed || out.OrderID != "" || out.NeedsDateLookup() {
		t.Fatalf("empty Wtrq string sets date_confirmed in Rust: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"error":"","Wtrq":"20261208","Wtbh":"9"}`))
	if err != nil || !out.Success || out.Message != "" || out.OrderID != "20261208_9" {
		t.Fatalf("empty error field keeps empty message: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"error":42}`))
	if err != nil || out.Message != "42" {
		t.Fatalf("non-string error serialized: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Data":[],"Wtrq":"20261208","Wtbh":"9"}`))
	if err != nil || out.OrderID != "20261208_9" {
		t.Fatalf("empty Data falls back to top-level: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Message":"ignored"}`))
	if err != nil || out.Message != "Order created successfully" {
		t.Fatalf("Rust outcome ignores Message: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":-1,"error":"x","Data":[{"Wtrq":"20261208","Wtbh":"9"}]}`))
	if err != nil || out.Success || out.OrderDate != "20261208" || out.OrderNo != "9" || !out.DateConfirmed || out.OrderID != "20261208_9" {
		t.Fatalf("failure outcome still extracts fields: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Wtbh":""}`))
	if err != nil || !out.Success || out.OrderID != "" || !out.NeedsDateLookup() {
		t.Fatalf("empty Wtbh is Some(empty string) in Rust: needs lookup: %+v %v", out, err)
	}
}

func TestIntLikeMatchesRustAsIntLike(t *testing.T) {
	cases := []struct {
		raw   string
		want  int64
		valid bool
	}{
		{"-1", -1, true},
		{"-1.9", -1, true},
		{"0.0", 0, true},
		{"1e2", 100, true},
		{`" -2 "`, -2, true},
		{`"1.0"`, 0, false},
		{`"abc"`, 0, false},
		{"null", 0, false},
		{"true", 0, false},
		{"[1]", 0, false},
	}
	for _, tc := range cases {
		var v IntLike
		if err := json.Unmarshal([]byte(tc.raw), &v); err != nil {
			t.Fatalf("%s: unexpected error %v", tc.raw, err)
		}
		if v.Valid != tc.valid || (tc.valid && v.Value != tc.want) {
			t.Errorf("%s: got %+v, want value=%d valid=%v", tc.raw, v, tc.want, tc.valid)
		}
	}
}

func TestCheckPriceFinitePositive(t *testing.T) {
	if err := CheckPrice(10.5); err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{0, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := CheckPrice(v); !isKind(err, ErrorKindInvalidInput) {
			t.Errorf("CheckPrice(%v) = %v", v, err)
		}
	}
}

func TestHTTPResponseTextCharset(t *testing.T) {
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("撤单成功"))
	if err != nil {
		t.Fatal(err)
	}
	r := &HTTPResponse{ContentType: `text/plain; charset="GBK"`, Body: gbk}
	if got := r.Text(); got != "撤单成功" {
		t.Fatalf("Text() = %q", got)
	}
	utf := &HTTPResponse{ContentType: "text/plain; charset=utf-8", Body: []byte("ok")}
	if utf.Text() != "ok" {
		t.Fatalf("utf Text() = %q", utf.Text())
	}
}

func TestQueryRequestHeadersPinned(t *testing.T) {
	log := &reqLog{}
	srv := newTestServerWithLog(t, log, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0,"Data":[]}`)
	})
	a := newAdapterForServer(t, srv.URL, "K1")
	if _, err := a.Orders(context.Background(), broker.OrderQuery{}); err != nil {
		t.Fatal(err)
	}
	req := log.all()[0]
	if req.Host != "jywg.18.cn" || req.Origin != "https://jywg.18.cn" || req.XRW != "XMLHttpRequest" {
		t.Fatalf("headers = %+v", req)
	}
}
