package market

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTradingSessionAndSeconds(t *testing.T) {
	loc := BeijingLocation()
	mk := func(h, m int) time.Time { return time.Date(2026, 12, 31, h, m, 0, 0, loc) }
	if IsTradingSession(mk(9, 29)) || !IsTradingSession(mk(9, 30)) || !IsTradingSession(mk(11, 29)) || IsTradingSession(mk(11, 30)) {
		t.Fatal("morning session boundaries wrong")
	}
	if IsTradingSession(mk(12, 30)) || !IsTradingSession(mk(13, 0)) || !IsTradingSession(mk(14, 56)) || IsTradingSession(mk(14, 57)) {
		t.Fatal("afternoon session boundaries wrong")
	}
	if got := TradeSecondsBetween(mk(9, 30), mk(10, 0), "2026-12-31"); got != 1800 {
		t.Fatalf("morning seconds=%d", got)
	}
	if got := TradeSecondsBetween(mk(11, 0), mk(13, 30), "2026-12-31"); got != 3600 {
		t.Fatalf("span lunch seconds=%d", got)
	}
	if got := TradeSecondsBetween(mk(14, 57), mk(15, 30), "2026-12-31"); got != 0 {
		t.Fatalf("close auction seconds=%d", got)
	}
	if got := TradeSecondsBetween(mk(9, 30), mk(10, 0), "2026-12-30"); got != 0 {
		t.Fatalf("other date seconds=%d", got)
	}
}

func TestFuyaoTradingDays(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-share/calendar/trading-days" || r.Header.Get("X-api-key") != "secret" {
			http.Error(w, "bad", 401)
			return
		}
		if r.URL.Query().Get("start_date") != "20260101" || r.URL.Query().Get("end_date") != "20261231" {
			http.Error(w, "bad range", 400)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"item":[{"date":"20261231"},{"date":"20260105"}]}}`))
	}))
	defer ts.Close()
	f := NewFuyao(FuyaoConfig{BaseURL: ts.URL, APIKey: "secret"})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, BeijingLocation())
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, BeijingLocation())
	days, err := f.TradingDays(context.Background(), start, end)
	if err != nil || len(days) != 2 || days[0].Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("days=%v err=%v", days, err)
	}
	bad := NewFuyao(FuyaoConfig{BaseURL: ts.URL, APIKey: "wrong"})
	if _, err := bad.TradingDays(context.Background(), start, end); err == nil {
		t.Fatal("expected auth error")
	}
}
