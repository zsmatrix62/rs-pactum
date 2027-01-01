package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/api"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func newAPITest(t *testing.T, modify func(*config.Config)) (*httptest.Server, string, *engine.Engine) {
	t.Helper()
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	clk := clock.NewFake(now)
	dir := t.TempDir()
	enc, err := account.ReadKeyFile(writeKeyFile(t, dir, "m.keys", "enc_v1"), "enc_v1")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := account.ReadKeyFile(writeKeyFile(t, dir, "f.keys", "fp_v1"), "fp_v1")
	if err != nil {
		t.Fatal(err)
	}
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true})
	acct := account.NewService(st, enc, fp, clk, func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }, account.Limits{})
	mf := marketfake.New()
	cfg := config.Default()
	cfg.Mode = "dev"
	if modify != nil {
		modify(cfg)
	}
	eng := engine.New(st, acct, mf, mf, clk, cfg.Engine, nil)
	caller := contract.CallerID("clr_err")
	apiKey := "pk_err"
	hash := sha256.Sum256([]byte(apiKey))
	if err := st.CreateCaller(context.Background(), caller, hash, now); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(*cfg, eng, acct, st, clk, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, apiKey, eng
}

func doReq(t *testing.T, method, url, key, contentType string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func TestAPIErrorsStrictAndHealth(t *testing.T) {
	ts, key, eng := newAPITest(t, nil)
	// Health endpoints.
	resp, _ := doReq(t, "GET", ts.URL+"/healthz", "", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("healthz=%d", resp.StatusCode)
	}
	resp, _ = doReq(t, "GET", ts.URL+"/readyz", "", "", nil)
	if resp.StatusCode != 503 {
		t.Fatalf("readyz before start=%d", resp.StatusCode)
	}
	eng.SetReady(true)
	resp, _ = doReq(t, "GET", ts.URL+"/readyz", "", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("readyz after ready=%d", resp.StatusCode)
	}
	// Unauthenticated.
	resp, _ = doReq(t, "GET", ts.URL+"/v1/contracts", "", "", nil)
	if resp.StatusCode != 401 {
		t.Fatalf("unauth=%d", resp.StatusCode)
	}
	// Content-Type.
	resp, _ = doReq(t, "POST", ts.URL+"/v1/contracts", key, "text/plain", []byte("{}"))
	if resp.StatusCode != 415 {
		t.Fatalf("ct=%d", resp.StatusCode)
	}
	// Unknown / duplicate / null.
	for _, body := range []string{`{"unknown":1}`, `{"a":1,"a":2}`, `{"cancel_after_seconds":null}`} {
		resp, b := doReq(t, "POST", ts.URL+"/v1/contracts", key, "application/json", []byte(body))
		if resp.StatusCode != 400 || !strings.Contains(string(b), "VALIDATION_ERROR") {
			t.Fatalf("strict body=%s status=%d resp=%s", body, resp.StatusCode, b)
		}
	}
	// Too large body.
	big := []byte(`{"padding":"` + strings.Repeat("a", 1<<20) + `"}`)
	resp, _ = doReq(t, "POST", ts.URL+"/v1/contracts", key, "application/json", big)
	if resp.StatusCode != 413 {
		t.Fatalf("large body=%d", resp.StatusCode)
	}
	// 405 with Allow.
	resp, _ = doReq(t, "DELETE", ts.URL+"/v1/contracts", key, "", nil)
	if resp.StatusCode != 405 || resp.Header.Get("Allow") == "" {
		t.Fatalf("405 status=%d allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}
	// 404 unknown path.
	resp, _ = doReq(t, "GET", ts.URL+"/v1/unknown", key, "", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("404 got %d", resp.StatusCode)
	}
	// Invalid cursor.
	resp, b := doReq(t, "GET", ts.URL+"/v1/events?after=bad", key, "", nil)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "INVALID_CURSOR") {
		t.Fatalf("cursor status=%d body=%s", resp.StatusCode, b)
	}
	// Unknown query parameter.
	resp, b = doReq(t, "GET", ts.URL+"/v1/events?foo=1", key, "", nil)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "VALIDATION_ERROR") {
		t.Fatalf("query status=%d body=%s", resp.StatusCode, b)
	}
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &errBody)
}

func TestRouteTimeoutCoversAuthentication(t *testing.T) {
	ts, key, _ := newAPITest(t, func(cfg *config.Config) {
		cfg.HTTP.RouteTimeouts.Default = config.Duration(time.Nanosecond)
	})
	resp, b := doReq(t, "GET", ts.URL+"/v1/contracts", key, "", nil)
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(b), "REQUEST_TIMEOUT") {
		t.Fatalf("expected timeout from auth path, status=%d body=%s", resp.StatusCode, b)
	}
}

func TestAPIRateLimit(t *testing.T) {
	ts, key, _ := newAPITest(t, func(cfg *config.Config) {
		cfg.HTTP.RateLimit.CallerBurst = 1
		cfg.HTTP.RateLimit.CallerPerMinute = 1
		cfg.HTTP.RateLimit.IPBurst = 1000
		cfg.HTTP.RateLimit.IPPerMinute = 1000
	})
	// First authenticated request allowed (valid query), second limited.
	resp, _ := doReq(t, "GET", ts.URL+"/v1/contracts", key, "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("first request=%d", resp.StatusCode)
	}
	resp, b := doReq(t, "GET", ts.URL+"/v1/contracts", key, "", nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(b), "RATE_LIMITED") {
		t.Fatalf("rate limit status=%d retry=%q body=%s", resp.StatusCode, resp.Header.Get("Retry-After"), b)
	}
}
