package miaoxiang

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type recordedReq struct {
	method, path, apikey, contentType, body string
}

type harness struct {
	t       *testing.T
	adapter *Adapter
	clk     *clock.Fake
	mu      sync.Mutex
	reqs    []recordedReq
	respond func(req *http.Request, body string) (*http.Response, error)
}

func newHarnessWithKey(t *testing.T, key string, respond func(req *http.Request, body string) (*http.Response, error)) *harness {
	t.Helper()
	h := &harness{t: t, respond: respond}
	h.clk = clock.NewFake(time.Date(2026, 12, 31, 10, 0, 0, 0, beijingLocation))
	h.adapter = NewAdapter(Config{
		BaseURL: "http://mock.invalid/base/",
		Clock:   h.clk,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			h.mu.Lock()
			h.reqs = append(h.reqs, recordedReq{
				method:      req.Method,
				path:        req.URL.Path,
				apikey:      req.Header.Get("apikey"),
				contentType: req.Header.Get("Content-Type"),
				body:        string(b),
			})
			h.mu.Unlock()
			if h.respond == nil {
				return nil, errors.New("no responder")
			}
			return h.respond(req, string(b))
		})},
	})
	h.adapter.apiKey = key
	return h
}

func newHarness(t *testing.T, respond func(req *http.Request, body string) (*http.Response, error)) *harness {
	return newHarnessWithKey(t, "test-key", respond)
}

func (h *harness) requests() []recordedReq {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedReq, len(h.reqs))
	copy(out, h.reqs)
	return out
}

func jsonResponse(body string) *http.Response {
	return rawResponse(http.StatusOK, body)
}

func rawResponse(status int, body string, headers ...string) *http.Response {
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		hdr.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: hdr, Body: io.NopCloser(strings.NewReader(body))}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "miaoxiang", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func requireBrokerErr(t *testing.T, err error, kind broker.ErrorKind) *broker.BrokerError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error kind %s, got nil", kind)
	}
	var be *broker.BrokerError
	if !errors.As(err, &be) {
		t.Fatalf("expected *broker.BrokerError, got %T: %v", err, err)
	}
	if be.Kind != kind {
		t.Fatalf("expected kind %s, got %s (raw=%q)", kind, be.Kind, be.RawSummary)
	}
	return be
}

func orderJSON(id, sec string, status, drt, priceDec, price, count, tradeCount, tradePrice int, unix int64) string {
	return fmt.Sprintf(`{"id":%q,"secCode":%q,"status":%d,"drt":%d,"priceDec":%d,"price":%d,"count":%d,"tradeCount":%d,"tradePrice":%d,"time":%d}`,
		id, sec, status, drt, priceDec, price, count, tradeCount, tradePrice, unix)
}

func ordersEnvelope(rows ...string) string {
	return `{"code":200,"message":"ok","data":{"orders":[` + strings.Join(rows, ",") + `]}}`
}

func TestCompileContractAndCapabilities(t *testing.T) {
	var _ broker.Broker = (*Adapter)(nil)
	a := NewAdapter(Config{})
	if a.Kind() != broker.KindMiaoxiang {
		t.Fatalf("kind = %q", a.Kind())
	}
	caps := a.Capabilities()
	if caps != (broker.Capabilities{HasSession: false, OddLotSellAllowed: false, CancelIsAsync: true, OrderReportsComplete: false, RichSnapshot: true}) {
		t.Fatalf("capabilities = %+v", caps)
	}
	if st := a.SessionState(); st.Status != broker.SessionOffline {
		t.Fatalf("initial session = %+v", st)
	}
}

func TestEnvelopeAndHTTPErrorMapping(t *testing.T) {
	pos := fixture(t, "positions_ok.json")
	cases := []struct {
		name     string
		respond  func() (*http.Response, error)
		wantKind broker.ErrorKind
		wantCash *int64
	}{
		{"code string 200", func() (*http.Response, error) { return jsonResponse(pos), nil }, "", ptrCash(1234567)},
		{"code number 0", func() (*http.Response, error) { return jsonResponse(fixture(t, "positions_empty.json")), nil }, "", ptrCash(10050)},
		{"business error", func() (*http.Response, error) {
			return jsonResponse(`{"code":500,"message":"系统繁忙","data":{}}`), nil
		}, broker.ErrBrokerAPI, nil},
		{"rate keyword business error", func() (*http.Response, error) {
			return jsonResponse(`{"code":500,"message":"apikey invalid rate limit exceeded","data":null}`), nil
		}, broker.ErrBrokerAPI, nil},
		{"auth keyword business error", func() (*http.Response, error) {
			return jsonResponse(`{"code":401,"message":"apikey无效，未授权","data":null}`), nil
		}, broker.ErrBrokerAPI, nil},
		{"missing code is non-success", func() (*http.Response, error) {
			return jsonResponse(`{"message":"ok","data":{"availBalance":"1","posList":[]}}`), nil
		}, broker.ErrBrokerAPI, nil},
		{"invalid code is non-success", func() (*http.Response, error) {
			return jsonResponse(`{"code":"abc","data":{}}`), nil
		}, broker.ErrBrokerAPI, nil},
		{"data null is zero snapshot", func() (*http.Response, error) { return jsonResponse(`{"code":200,"data":null}`), nil }, "", ptrCash(0)},
		{"data missing is zero snapshot", func() (*http.Response, error) { return jsonResponse(`{"code":200}`), nil }, "", ptrCash(0)},
		{"success envelope on HTTP 500 still succeeds", func() (*http.Response, error) { return rawResponse(500, pos), nil }, "", ptrCash(1234567)},
		{"http 401", func() (*http.Response, error) { return rawResponse(401, `{"msg":"unauthorized"}`), nil }, broker.ErrAuthFailed, nil},
		{"http 403", func() (*http.Response, error) { return rawResponse(403, `forbidden`), nil }, broker.ErrAuthFailed, nil},
		{"http 429", func() (*http.Response, error) { return rawResponse(429, `slow down`), nil }, broker.ErrRateLimited, nil},
		{"http 500", func() (*http.Response, error) { return rawResponse(500, `oops test-key`), nil }, broker.ErrBrokerAPI, nil},
		{"non json", func() (*http.Response, error) { return jsonResponse("not json"), nil }, broker.ErrDecode, nil},
		{"empty body", func() (*http.Response, error) { return jsonResponse(""), nil }, broker.ErrDecode, nil},
		{"transport", func() (*http.Response, error) { return nil, errors.New("connection reset") }, broker.ErrTransport, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) { return tc.respond() })
			snap, err := h.adapter.Snapshot(context.Background())
			if tc.wantKind == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.wantCash == nil || snap.CashCents != *tc.wantCash {
					t.Fatalf("cash=%d want %v snap=%+v", snap.CashCents, tc.wantCash, snap)
				}
				if snap.ObservedAt.IsZero() {
					t.Fatalf("missing observed_at")
				}
			} else {
				be := requireBrokerErr(t, err, tc.wantKind)
				if strings.Contains(be.RawSummary, "test-key") {
					t.Fatalf("raw summary leaks key: %q", be.RawSummary)
				}
				if strings.Contains(be.RawSummary, "apikey:") || strings.Contains(be.RawSummary, "Content-Type") {
					t.Fatalf("raw summary leaks headers: %q", be.RawSummary)
				}
			}
		})
	}
}

func ptrCash(v int64) *int64 { return &v }

func TestLoginRenewLifecycle(t *testing.T) {
	t.Run("login success stores key and confirms candidate", func(t *testing.T) {
		h := newHarnessWithKey(t, "", func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		st, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "candidate-key"}, MaxAttempts: 7})
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		if st.Status != broker.SessionOnline || h.adapter.SessionState().Status != broker.SessionOnline {
			t.Fatalf("state = %+v / %+v", st, h.adapter.SessionState())
		}
		reqs := h.requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d", len(reqs))
		}
		r := reqs[0]
		if r.method != http.MethodPost || r.path != "/base/api/claw/mockTrading/positions" || r.apikey != "candidate-key" || r.contentType != "application/json; charset=UTF-8" || r.body != `{"moneyUnit":1}` {
			t.Fatalf("request = %+v", r)
		}
	})

	t.Run("login success only requires envelope success", func(t *testing.T) {
		h := newHarnessWithKey(t, "", func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(`{"code":200,"message":"ok","data":null}`), nil
		})
		st, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "candidate-key"}})
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		if st.Status != broker.SessionOnline || h.adapter.apiKey != "candidate-key" {
			t.Fatalf("state=%+v key=%q", st, h.adapter.apiKey)
		}
	})

	t.Run("login failure clears key and goes offline", func(t *testing.T) {
		cases := []struct {
			name     string
			resp     *http.Response
			wantKind broker.ErrorKind
		}{
			{"auth", jsonResponse(`{"code":401,"message":"apikey无效","data":null}`), broker.ErrAuthFailed},
			{"empty message auth default", jsonResponse(`{"code":401,"data":null}`), broker.ErrAuthFailed},
			{"rate keyword", jsonResponse(fixture(t, "rate_limited.json")), broker.ErrBrokerAPI},
			{"temporary business", jsonResponse(`{"code":500,"message":"系统繁忙","data":null}`), broker.ErrBrokerAPI},
			{"malformed success", jsonResponse("not json"), broker.ErrDecode},
			{"transport", &http.Response{StatusCode: 0}, broker.ErrTransport},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarnessWithKey(t, "old-key", func(req *http.Request, body string) (*http.Response, error) {
					if tc.name == "transport" {
						return nil, errors.New("dial failed")
					}
					return tc.resp, nil
				})
				st, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "new-key"}, MaxAttempts: 9})
				be := requireBrokerErr(t, err, tc.wantKind)
				if be.LoginAttempts != 1 || be.MaybeSent {
					t.Fatalf("login err = %+v", be)
				}
				if h.adapter.apiKey != "" || st.Status != broker.SessionOffline || h.adapter.SessionState().Status != broker.SessionOffline {
					t.Fatalf("login failure did not clear key/state: key=%q st=%+v", h.adapter.apiKey, st)
				}
			})
		}
	})

	t.Run("candidate failure leaves old adapter untouched", func(t *testing.T) {
		old := newHarnessWithKey(t, "old-key", nil)
		candidate := newHarnessWithKey(t, "", func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(`{"code":401,"message":"apikey无效","data":null}`), nil
		})
		_, err := candidate.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "bad"}})
		requireBrokerErr(t, err, broker.ErrAuthFailed)
		if old.adapter.apiKey != "old-key" || candidate.adapter.apiKey != "" {
			t.Fatalf("old=%q candidate=%q", old.adapter.apiKey, candidate.adapter.apiKey)
		}
		if candidate.adapter.SessionState().Status != broker.SessionOffline {
			t.Fatalf("candidate should stay offline")
		}
	})

	t.Run("login empty key rejected locally", func(t *testing.T) {
		h := newHarnessWithKey(t, "", nil)
		_, err := h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "   "}})
		be := requireBrokerErr(t, err, broker.ErrInvalidInput)
		if be.LoginAttempts != 1 || len(h.requests()) != 0 {
			t.Fatalf("login empty: attempts=%d reqs=%d", be.LoginAttempts, len(h.requests()))
		}
	})

	t.Run("renew no key auth failed", func(t *testing.T) {
		h := newHarnessWithKey(t, "", nil)
		st, err := h.adapter.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 3})
		be := requireBrokerErr(t, err, broker.ErrAuthFailed)
		if be.LoginAttempts != 1 || st.Status != broker.SessionOffline || len(h.requests()) != 0 {
			t.Fatalf("renew no key: err=%+v st=%+v reqs=%d", be, st, len(h.requests()))
		}
	})

	t.Run("renew uses instance key and never clears it", func(t *testing.T) {
		cases := []struct {
			name         string
			respond      func() (*http.Response, error)
			wantKind     broker.ErrorKind
			wantKey      string
			wantStatus   broker.SessionStatus
			wantLoginAtt int
		}{
			{"success", func() (*http.Response, error) { return jsonResponse(fixture(t, "positions_ok.json")), nil }, "", "existing-key", broker.SessionOnline, 0},
			{"success ignores null data", func() (*http.Response, error) {
				return jsonResponse(`{"code":200,"data":null}`), nil
			}, "", "existing-key", broker.SessionOnline, 0},
			{"auth keeps key", func() (*http.Response, error) {
				return jsonResponse(`{"code":401,"message":"apikey 无效","data":null}`), nil
			}, broker.ErrAuthFailed, "existing-key", broker.SessionOnline, 1},
			{"rate keyword keeps key", func() (*http.Response, error) { return jsonResponse(fixture(t, "rate_limited.json")), nil }, broker.ErrBrokerAPI, "existing-key", broker.SessionOnline, 1},
			{"transport keeps", func() (*http.Response, error) { return nil, errors.New("reset") }, broker.ErrTransport, "existing-key", broker.SessionOnline, 1},
			{"business keeps", func() (*http.Response, error) {
				return jsonResponse(`{"code":500,"message":"系统繁忙","data":null}`), nil
			}, broker.ErrBrokerAPI, "existing-key", broker.SessionOnline, 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarnessWithKey(t, "existing-key", func(req *http.Request, body string) (*http.Response, error) {
					return tc.respond()
				})
				st, err := h.adapter.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 99})
				if tc.wantKind == "" {
					if err != nil {
						t.Fatalf("renew: %v", err)
					}
				} else {
					be := requireBrokerErr(t, err, tc.wantKind)
					if be.LoginAttempts != tc.wantLoginAtt {
						t.Fatalf("attempts = %d, want %d", be.LoginAttempts, tc.wantLoginAtt)
					}
				}
				if h.adapter.apiKey != tc.wantKey || st.Status != tc.wantStatus {
					t.Fatalf("key=%q status=%q, want key=%q status=%q", h.adapter.apiKey, st.Status, tc.wantKey, tc.wantStatus)
				}
				reqs := h.requests()
				if len(reqs) != 1 || reqs[0].apikey != "existing-key" || reqs[0].path != "/base/api/claw/mockTrading/positions" {
					t.Fatalf("requests = %+v", reqs)
				}
			})
		}
	})

	t.Run("session state never probes network", func(t *testing.T) {
		h := newHarnessWithKey(t, "k", func(req *http.Request, body string) (*http.Response, error) {
			t.Fatalf("unexpected network")
			return nil, nil
		})
		if h.adapter.SessionState().Status != broker.SessionOnline {
			t.Fatalf("expected online")
		}
	})
}

func TestRateLimitBackoffAndCooldown(t *testing.T) {
	t.Run("backoff sequence caps at 30s and resets on success", func(t *testing.T) {
		mode := "limit"
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			if mode == "ok" {
				return jsonResponse(fixture(t, "positions_ok.json")), nil
			}
			return jsonResponse(fixture(t, "rate_limited.json")), nil
		})
		wants := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
		for i, want := range wants {
			if i > 0 {
				h.clk.Advance(want)
			}
			_, err := h.adapter.Snapshot(context.Background())
			requireBrokerErr(t, err, broker.ErrBrokerAPI)
			before := len(h.requests())
			_, err = h.adapter.Snapshot(context.Background())
			be := requireBrokerErr(t, err, broker.ErrRateLimited)
			if len(h.requests()) != before {
				t.Fatalf("cooldown issued a request")
			}
			if be.RetryAfter != want {
				t.Fatalf("cooldown remaining = %v, want %v", be.RetryAfter, want)
			}
		}
		// move past last cooldown and succeed
		h.clk.Advance(30 * time.Second)
		mode = "ok"
		if _, err := h.adapter.Snapshot(context.Background()); err != nil {
			t.Fatalf("recovery snapshot: %v", err)
		}
		// expire the 2s positions cache before forcing another request
		h.clk.Advance(2 * time.Second)
		mode = "limit"
		_, err := h.adapter.Snapshot(context.Background())
		requireBrokerErr(t, err, broker.ErrBrokerAPI)
		_, err = h.adapter.Snapshot(context.Background())
		be := requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.RetryAfter != 2*time.Second {
			t.Fatalf("backoff not reset: %v", be.RetryAfter)
		}
	})

	t.Run("retry-after seconds and http date", func(t *testing.T) {
		headerVal := "7"
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return rawResponse(429, `{"msg":"rate"}`, "Retry-After", headerVal), nil
		})
		_, err := h.adapter.Snapshot(context.Background())
		be := requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.RetryAfter != 7*time.Second {
			t.Fatalf("seconds retry = %v", be.RetryAfter)
		}
		h.clk.Advance(6 * time.Second)
		_, err = h.adapter.Snapshot(context.Background())
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.RetryAfter != time.Second {
			t.Fatalf("remaining retry = %v", be.RetryAfter)
		}
		h.clk.Advance(time.Second)
		headerVal = h.clk.Now().UTC().Add(11 * time.Second).Format(http.TimeFormat)
		_, err = h.adapter.Snapshot(context.Background())
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.RetryAfter != 11*time.Second {
			t.Fatalf("date retry = %v", be.RetryAfter)
		}
		// invalid header falls back to local backoff (2s -> 4s -> 8s)
		h.clk.Advance(11 * time.Second)
		headerVal = "bogus"
		_, err = h.adapter.Snapshot(context.Background())
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.RetryAfter != 8*time.Second {
			t.Fatalf("fallback retry = %v", be.RetryAfter)
		}
	})

	t.Run("cooldown applies across all methods and keeps key", func(t *testing.T) {
		h := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "rate_limited.json")), nil
		})
		_, err := h.adapter.Snapshot(context.Background())
		requireBrokerErr(t, err, broker.ErrBrokerAPI)
		before := len(h.requests())

		_, err = h.adapter.Renew(context.Background(), broker.RenewRequest{})
		be := requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.LoginAttempts != 1 {
			t.Fatalf("renew cooldown attempts=%d", be.LoginAttempts)
		}
		_, err = h.adapter.Orders(context.Background(), broker.OrderQuery{})
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.MaybeSent {
			t.Fatalf("orders cooldown maybeSent")
		}
		_, err = h.adapter.Submit(context.Background(), broker.OrderRequest{Symbol: "600000.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1234})
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.MaybeSent {
			t.Fatalf("submit cooldown should be MaybeSent=false")
		}
		_, err = h.adapter.Cancel(context.Background(), broker.OrderRef{ID: "o1", Symbol: "600000.SH"})
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.MaybeSent {
			t.Fatalf("cancel cooldown should be MaybeSent=false")
		}
		_, err = h.adapter.Trades(context.Background(), broker.TradeQuery{})
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.MaybeSent {
			t.Fatalf("trades cooldown should be MaybeSent=false")
		}
		if len(h.requests()) != before {
			t.Fatalf("cooldown issued %d requests", len(h.requests())-before)
		}
		if h.adapter.apiKey != "test-key" || h.adapter.SessionState().Status != broker.SessionOnline {
			t.Fatalf("cooldown cleared key/state")
		}

		_, err = h.adapter.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{APIKey: "new-key"}})
		be = requireBrokerErr(t, err, broker.ErrRateLimited)
		if be.MaybeSent || be.LoginAttempts != 1 {
			t.Fatalf("login cooldown err=%+v", be)
		}
		if h.adapter.apiKey != "" || h.adapter.SessionState().Status != broker.SessionOffline {
			t.Fatalf("login failure should clear key/state")
		}
		if len(h.requests()) != before {
			t.Fatalf("cooldown issued %d requests", len(h.requests())-before)
		}
	})

	t.Run("accounts isolated", func(t *testing.T) {
		limit := true
		h1 := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			if limit {
				return jsonResponse(fixture(t, "rate_limited.json")), nil
			}
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		h2 := newHarness(t, func(req *http.Request, body string) (*http.Response, error) {
			return jsonResponse(fixture(t, "positions_ok.json")), nil
		})
		_, err := h1.adapter.Snapshot(context.Background())
		requireBrokerErr(t, err, broker.ErrBrokerAPI)
		if _, err := h2.adapter.Snapshot(context.Background()); err != nil {
			t.Fatalf("h2 affected: %v", err)
		}
		if len(h2.requests()) != 1 {
			t.Fatalf("h2 requests = %d", len(h2.requests()))
		}
	})
}
