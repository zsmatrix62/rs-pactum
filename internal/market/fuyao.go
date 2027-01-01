package market

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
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
	return &Fuyao{base: strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"), key: cfg.APIKey, hc: hc}
}

type fuyaoResponse struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Data    struct {
		Item []struct {
			Date string `json:"date"`
		} `json:"item"`
	} `json:"data"`
}

// validateFuyaoCode accepts an absent code or 0/"0" and rejects nonzero codes.
func validateFuyaoCode(raw json.RawMessage, message string) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	codeText := trimmed
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			codeText = strings.TrimSpace(s)
			if codeText == "0" {
				return nil
			}
		}
	} else {
		var n float64
		if err := json.Unmarshal(raw, &n); err == nil && n == 0 {
			return nil
		}
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		return fmt.Errorf("fuyao business error code %s", codeText)
	}
	return fmt.Errorf("fuyao business error code %s: %s", codeText, msg)
}

func parseFuyaoDate(raw string) (time.Time, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, "", fmt.Errorf("fuyao returned an empty date")
	}
	var (
		t   time.Time
		err error
	)
	switch len(s) {
	case 8:
		t, err = time.ParseInLocation("20060102", s, beijingLoc)
	case 10:
		t, err = time.ParseInLocation("2006-01-02", s, beijingLoc)
	default:
		err = fmt.Errorf("unsupported layout")
	}
	if err != nil {
		return time.Time{}, "", fmt.Errorf("fuyao invalid date %q", raw)
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), t.Format("20060102"), nil
}

func (f *Fuyao) TradingDays(ctx context.Context, start, end time.Time) ([]time.Time, error) {
	if f.base == "" {
		return nil, fmt.Errorf("fuyao base url missing")
	}
	startDate := start.In(beijingLoc).Format("20060102")
	endDate := end.In(beijingLoc).Format("20060102")
	u := f.base + "/api/a-share/calendar/trading-days?" + url.Values{
		"start_date": {startDate},
		"end_date":   {endDate},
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
	if err := validateFuyaoCode(out.Code, out.Message); err != nil {
		return nil, err
	}
	if len(out.Data.Item) == 0 {
		return nil, fmt.Errorf("fuyao returned no trading days")
	}
	dates := make([]time.Time, 0, len(out.Data.Item))
	seen := make(map[string]struct{}, len(out.Data.Item))
	ascending, descending := true, true
	prev := ""
	for _, it := range out.Data.Item {
		t, ymd, err := parseFuyaoDate(it.Date)
		if err != nil {
			return nil, err
		}
		if ymd < startDate || ymd > endDate {
			return nil, fmt.Errorf("fuyao date %s outside requested range %s..%s", ymd, startDate, endDate)
		}
		if _, dup := seen[ymd]; dup {
			return nil, fmt.Errorf("fuyao duplicate trading day %s", ymd)
		}
		seen[ymd] = struct{}{}
		if prev != "" {
			if ymd < prev {
				ascending = false
			}
			if ymd > prev {
				descending = false
			}
		}
		prev = ymd
		dates = append(dates, t)
	}
	if !ascending && !descending {
		return nil, fmt.Errorf("fuyao trading days are not sorted")
	}
	return dates, nil
}
