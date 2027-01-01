package market

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFuyaoBaseURLTrimAndBusinessCode(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"code":0,"message":"ok","data":{"item":[{"date":"2026-01-05"}]}}`))
	}))
	defer ts.Close()
	f := NewFuyao(FuyaoConfig{BaseURL: " " + ts.URL + "/// ", APIKey: "secret"})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, BeijingLocation())
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, BeijingLocation())
	days, err := f.TradingDays(context.Background(), start, end)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/a-share/calendar/trading-days" {
		t.Fatalf("path = %q", gotPath)
	}
	if len(days) != 1 || days[0].Format("2006-01-02") != "2026-01-05" || days[0].Location() != time.UTC {
		t.Fatalf("days = %v", days)
	}

	for _, body := range []string{
		`{"data":{"item":[{"date":"20260105"}]}}`,
		`{"code":"0","data":{"item":[{"date":"20260105"}]}}`,
		`{"code":0,"data":{"item":[{"date":"20260105"}]}}`,
	} {
		ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		f2 := NewFuyao(FuyaoConfig{BaseURL: ts2.URL, APIKey: "secret"})
		if _, err := f2.TradingDays(context.Background(), start, end); err != nil {
			t.Fatalf("body %s: %v", body, err)
		}
		ts2.Close()
	}

	tsBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":"1001","message":"api quota exceeded","data":{"item":[{"date":"20260105"}]}}`))
	}))
	defer tsBad.Close()
	fBad := NewFuyao(FuyaoConfig{BaseURL: tsBad.URL, APIKey: "secret"})
	_, err = fBad.TradingDays(context.Background(), start, end)
	if err == nil || !strings.Contains(err.Error(), "1001") || !strings.Contains(err.Error(), "api quota exceeded") {
		t.Fatalf("err = %v", err)
	}
}

func TestFuyaoDateValidation(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, BeijingLocation())
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, BeijingLocation())
	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty", `{"data":{"item":[]}}`, "no trading days"},
		{"empty date", `{"data":{"item":[{"date":""}]}}`, "empty date"},
		{"invalid date", `{"data":{"item":[{"date":"20260230"}]}}`, "invalid date"},
		{"out of range", `{"data":{"item":[{"date":"2025-12-31"}]}}`, "outside requested range"},
		{"duplicate", `{"data":{"item":[{"date":"20260105"},{"date":"2026-01-05"}]}}`, "duplicate"},
		{"unsorted", `{"data":{"item":[{"date":"20260105"},{"date":"20260107"},{"date":"20260106"}]}}`, "not sorted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			f := NewFuyao(FuyaoConfig{BaseURL: ts.URL, APIKey: "secret"})
			_, err := f.TradingDays(context.Background(), start, end)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"item":[{"date":"2026-12-31"},{"date":"20260105"}]}}`))
	}))
	defer ts.Close()
	f := NewFuyao(FuyaoConfig{BaseURL: ts.URL, APIKey: "secret"})
	days, err := f.TradingDays(context.Background(), start, end)
	if err != nil || len(days) != 2 || days[0].Format("2006-01-02") != "2026-12-31" || days[1].Format("2006-01-02") != "2026-01-05" {
		t.Fatalf("descending days=%v err=%v", days, err)
	}
}
