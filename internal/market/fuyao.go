package market

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type FuyaoConfig struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	Timeout    time.Duration
}

type Fuyao struct {
	base string
	key  string
	hc   *http.Client
}

func NewFuyao(cfg FuyaoConfig) *Fuyao {
	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		hc = &http.Client{Timeout: timeout}
	}
	return &Fuyao{base: cfg.BaseURL, key: cfg.APIKey, hc: hc}
}

type fuyaoResponse struct {
	Data struct {
		Item []struct {
			Date string `json:"date"`
		} `json:"item"`
	} `json:"data"`
}

func (f *Fuyao) TradingDays(ctx context.Context, start, end time.Time) ([]time.Time, error) {
	if f.base == "" {
		return nil, fmt.Errorf("fuyao base url missing")
	}
	u := f.base + "/api/a-share/calendar/trading-days?" + url.Values{
		"start_date": {start.In(beijingLoc).Format("20060102")},
		"end_date":   {end.In(beijingLoc).Format("20060102")},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-api-key", f.key)
	resp, err := f.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("fuyao status %d", resp.StatusCode)
	}
	var out fuyaoResponse
	dec := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	dates := make([]time.Time, 0, len(out.Data.Item))
	for _, it := range out.Data.Item {
		t, err := time.ParseInLocation("20060102", it.Date, beijingLoc)
		if err != nil {
			return nil, fmt.Errorf("fuyao invalid date %q", it.Date)
		}
		dates = append(dates, time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))
	}
	if len(dates) == 0 {
		return nil, fmt.Errorf("fuyao returned no trading days")
	}
	return dates, nil
}
