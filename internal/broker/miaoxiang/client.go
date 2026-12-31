package miaoxiang

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
)

const (
	defaultBaseURL   = "https://mkapi2.dfcfs.com/finskillshub"
	defaultTimeout   = 10 * time.Second
	maxResponseBytes = 4 << 20
	baseBackoff      = 2 * time.Second
	maxBackoff       = 30 * time.Second
)

type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	Timeout    time.Duration
	Clock      clock.Clock
}

type client struct {
	baseURL        string
	httpClient     *http.Client
	timeout        time.Duration
	clock          clock.Clock
	rateLimitUntil time.Time
	backoff        time.Duration
}

func newClient(cfg Config) *client {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	var hc *http.Client
	if cfg.HTTPClient != nil {
		copied := *cfg.HTTPClient
		copied.Jar = nil
		hc = &copied
	} else {
		hc = &http.Client{}
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.System()
	}
	return &client{
		baseURL:    base,
		httpClient: hc,
		timeout:    timeout,
		clock:      clk,
	}
}

func (c *client) noteRateLimited(now time.Time, retryAfterHeader string) time.Duration {
	if c.backoff <= 0 {
		c.backoff = baseBackoff
	} else {
		c.backoff *= 2
		if c.backoff > maxBackoff {
			c.backoff = maxBackoff
		}
	}
	wait := c.backoff
	if d, ok := parseRetryAfter(retryAfterHeader, now); ok {
		wait = d
	}
	c.rateLimitUntil = now.Add(wait)
	return wait
}

func (c *client) resetRateLimit() {
	c.backoff = 0
	c.rateLimitUntil = time.Time{}
}

func post[T any](c *client, ctx context.Context, endpoint, apiKey string, payload []byte, maybeSent bool) (*Envelope[T], *broker.BrokerError) {
	now := c.clock.Now()
	if !c.rateLimitUntil.IsZero() && now.Before(c.rateLimitUntil) {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrRateLimited,
			MaybeSent:  false,
			RetryAfter: c.rateLimitUntil.Sub(now),
			RawSummary: "local rate limit cooldown",
		}
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if c.timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	url := c.baseURL + "/api/claw/mockTrading/" + endpoint
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrInvalidInput,
			MaybeSent:  false,
			RawSummary: sanitizeRaw("build request: "+err.Error(), apiKey),
		}
	}
	req.Header.Set("apikey", apiKey)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrTransport,
			MaybeSent:  maybeSent,
			RawSummary: sanitizeRaw(err.Error(), apiKey),
		}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrTransport,
			MaybeSent:  maybeSent,
			RawSummary: sanitizeRaw("read response: "+err.Error(), apiKey),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		summary := sanitizeRaw(fmt.Sprintf("http %d: %s", resp.StatusCode, string(body)), apiKey)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			wait := c.noteRateLimited(c.clock.Now(), resp.Header.Get("Retry-After"))
			return nil, &broker.BrokerError{
				Kind:       broker.ErrRateLimited,
				MaybeSent:  maybeSent,
				RetryAfter: wait,
				RawSummary: summary,
			}
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return nil, &broker.BrokerError{
				Kind:       broker.ErrAuthFailed,
				MaybeSent:  false,
				RawSummary: summary,
			}
		default:
			return nil, &broker.BrokerError{
				Kind:       broker.ErrBrokerAPI,
				MaybeSent:  maybeSent,
				RawSummary: summary,
			}
		}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  maybeSent,
			RawSummary: "empty response body",
		}
	}
	var env Envelope[T]
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  maybeSent,
			RawSummary: sanitizeRaw(fmt.Sprintf("decode response: %v body=%s", err, string(trimmed)), apiKey),
		}
	}
	if env.Code == nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  maybeSent,
			RawSummary: "missing code",
		}
	}
	code := int64(*env.Code)
	if code == 200 || code == 0 {
		c.resetRateLimit()
		return &env, nil
	}
	msg := string(env.Message)
	summary := sanitizeRaw(envelopeSummary(code, msg), apiKey)
	if hasRateLimitKeyword(msg) {
		wait := c.noteRateLimited(c.clock.Now(), resp.Header.Get("Retry-After"))
		return nil, &broker.BrokerError{
			Kind:       broker.ErrRateLimited,
			MaybeSent:  false,
			RetryAfter: wait,
			RawSummary: summary,
		}
	}
	if hasAuthKeyword(msg) {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrAuthFailed,
			MaybeSent:  false,
			RawSummary: summary,
		}
	}
	return &env, nil
}

var errMissingKey = errors.New("missing api key")
