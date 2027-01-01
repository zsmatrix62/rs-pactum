package emtl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Field is one ordered form field.
type Field struct {
	Name  string
	Value string
}

type FormData []Field

func encodeForm(fields FormData) string {
	if len(fields) == 0 {
		return ""
	}
	var b strings.Builder
	for i, f := range fields {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(f.Name))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(f.Value))
	}
	return b.String()
}

func defaultQueryForm() FormData {
	return FormData{{Name: "qqhs", Value: "100"}, {Name: "dwc", Value: ""}}
}

func historyForm(size int64, startTime, endTime string) FormData {
	return FormData{
		{Name: "qqhs", Value: strconv.FormatInt(size, 10)},
		{Name: "dwc", Value: ""},
		{Name: "st", Value: startTime},
		{Name: "et", Value: endTime},
	}
}

type headerKV struct {
	name  string
	value string
}

// HTTPResponse is a fully-read HTTP response.
type HTTPResponse struct {
	StatusCode  int
	URL         string
	ContentType string
	RetryAfter  time.Duration
	Body        []byte
}

func (r *HTTPResponse) Text() string {
	return string(r.Body)
}

type storedCreds struct {
	username string
	password string
}

// Client is an in-memory EMTL protocol client. Each instance has its own
// cookie jar and validate key.
type Client struct {
	endpoints      Endpoints
	httpClient     *http.Client
	captchaHTTP    *http.Client
	captcha        CaptchaSolver
	sleep          func(context.Context, time.Duration) error
	captchaTimeout time.Duration

	mu          sync.Mutex
	validateKey string
	username    string
	creds       *storedCreds
	epoch       uint64
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func New(cfg ClientConfig) *Client {
	return NewClient(cfg)
}

func NewClient(cfg ClientConfig) *Client {
	baseURL := cfg.BaseURL
	if strings.TrimSpace(baseURL) == "" {
		baseURL = JYWGBase
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	var base *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		base = &cloned
	} else {
		base = &http.Client{}
	}
	jar, _ := cookiejar.New(nil)
	captchaTimeout := cfg.CaptchaTimeout
	if captchaTimeout <= 0 {
		captchaTimeout = 3 * time.Second
	}
	sessionClient := *base
	sessionClient.Jar = jar
	if cfg.Timeout > 0 || sessionClient.Timeout <= 0 {
		sessionClient.Timeout = timeout
	}
	captchaClient := *base
	captchaClient.Jar = nil
	if cfg.Timeout > 0 || captchaClient.Timeout <= 0 {
		captchaClient.Timeout = timeout
	}
	solver := cfg.Captcha
	if solver == nil {
		solver = UnavailableSolver{}
	}
	sleeper := cfg.Sleep
	if sleeper == nil {
		sleeper = defaultSleep
	}
	return &Client{
		endpoints:      newEndpoints(baseURL),
		httpClient:     &sessionClient,
		captchaHTTP:    &captchaClient,
		captcha:        solver,
		sleep:          sleeper,
		captchaTimeout: captchaTimeout,
	}
}

func (c *Client) Endpoints() Endpoints {
	return c.endpoints
}

func (c *Client) ValidateKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.validateKey
}

func (c *Client) Username() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.username
}

func (c *Client) clearValidateKey() {
	c.mu.Lock()
	c.validateKey = ""
	c.mu.Unlock()
}

func (c *Client) setSession(key, username, password string) {
	c.mu.Lock()
	c.validateKey = key
	c.username = username
	c.creds = &storedCreds{username: username, password: password}
	c.epoch++
	c.mu.Unlock()
}

func (c *Client) credentials() (string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.creds == nil {
		return "", "", false
	}
	return c.creds.username, c.creds.password, true
}

func (c *Client) sessionEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

func (c *Client) newRequest(ctx context.Context, method, rawURL string, fields FormData, extra []headerKV) (*http.Request, error) {
	var body io.Reader
	if fields != nil {
		body = strings.NewReader(encodeForm(fields))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, invalidInputError("build request: " + err.Error())
	}
	c.endpoints.setBaseHeaders(req)
	for _, h := range extra {
		req.Header.Set(h.name, h.value)
	}
	if fields != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, nil
}

func sanitizeTransportErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

func (c *Client) do(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportError("transport error: " + sanitizeTransportErr(err))
	}
	return resp, nil
}

func parseRetryAfter(value string) time.Duration {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0
	}
	if sec, err := strconv.Atoi(s); err == nil {
		if sec > 0 {
			return time.Duration(sec) * time.Second
		}
		return 0
	}
	if t, err := http.ParseTime(s); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func readHTTPResponse(resp *http.Response) (*HTTPResponse, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, transportError("transport error: read body: " + err.Error())
	}
	rawURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		rawURL = resp.Request.URL.String()
	}
	return &HTTPResponse{
		StatusCode:  resp.StatusCode,
		URL:         rawURL,
		ContentType: resp.Header.Get("Content-Type"),
		RetryAfter:  parseRetryAfter(resp.Header.Get("Retry-After")),
		Body:        body,
	}, nil
}

func httpStatusError(status int, retryAfter time.Duration, body []byte) *Error {
	msg := fmt.Sprintf("HTTP error: %d", status)
	if status == http.StatusTooManyRequests {
		e := apiError(status, msg, string(body))
		e.RetryAfter = retryAfter
		return e
	}
	return apiError(status, msg, string(body))
}

func (c *Client) checkResp(hr *HTTPResponse) error {
	if hr.StatusCode != http.StatusOK {
		return httpStatusError(hr.StatusCode, hr.RetryAfter, hr.Body)
	}
	trimmed := bytes.TrimSpace(hr.Body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil
	}
	var st struct {
		Status  *IntLike    `json:"Status"`
		Message *FlexString `json:"Message"`
	}
	if err := json.Unmarshal(trimmed, &st); err != nil {
		return nil
	}
	if st.Status != nil && st.Status.Valid {
		switch st.Status.Value {
		case -2:
			return sessionError("Session expired, please login again")
		case -1:
			msg := ""
			if st.Message != nil {
				msg = strings.TrimSpace(string(*st.Message))
			}
			if msg == "" {
				msg = "upstream returned Status -1: " + string(trimmed)
			}
			return apiError(hr.StatusCode, msg, string(trimmed))
		}
	}
	return nil
}

func (c *Client) handleSessionError(err error) error {
	if isKind(err, ErrorKindSession) {
		c.clearValidateKey()
	}
	return err
}

func (c *Client) checkRespHandle(hr *HTTPResponse) error {
	return c.handleSessionError(c.checkResp(hr))
}

func parseAPIResponse(body []byte) (*Response[json.RawMessage], error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, decodeError("empty response")
	}
	if !json.Valid(trimmed) {
		return nil, decodeError("invalid JSON response")
	}
	var resp Response[json.RawMessage]
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, decodeError("invalid JSON response: " + err.Error())
	}
	if resp.Status == nil && resp.Message == nil && resp.Errcode == nil && resp.Count == nil && resp.Data == nil {
		return nil, decodeError("empty JSON response")
	}
	return &resp, nil
}

func validateAPIResponse(resp *Response[json.RawMessage], body []byte) error {
	if resp.Status != nil && resp.Status.Valid {
		switch resp.Status.Value {
		case -2:
			return sessionError("Session expired, please login again")
		case -1:
			msg := ""
			if resp.Message != nil {
				msg = strings.TrimSpace(string(*resp.Message))
			}
			if msg == "" {
				msg = "upstream returned Status -1: " + string(body)
			}
			return apiError(http.StatusOK, msg, string(body))
		}
	}
	if resp.Errcode != nil && resp.Errcode.Valid && resp.Errcode.Value != 0 {
		msg := ""
		if resp.Message != nil {
			msg = strings.TrimSpace(string(*resp.Message))
		}
		if msg == "" {
			msg = fmt.Sprintf("upstream returned Errcode %d", resp.Errcode.Value)
		}
		return apiError(http.StatusOK, msg, string(body))
	}
	return nil
}

// QueryRaw performs a raw query POST. It never auto-relogs in.
func (c *Client) QueryRaw(ctx context.Context, tag Tag, form FormData) (*HTTPResponse, error) {
	key := c.ValidateKey()
	if key == "" {
		return nil, sessionError("not logged in: no validate key")
	}
	if form == nil {
		form = defaultQueryForm()
	}
	rawURL := c.endpoints.Query(tag) + key
	req, err := c.newRequest(ctx, http.MethodPost, rawURL, form, []headerKV{{name: "X-Requested-With", value: "XMLHttpRequest"}})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(c.httpClient, req)
	if err != nil {
		return nil, err
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return nil, err
	}
	if err := c.checkRespHandle(hr); err != nil {
		return nil, err
	}
	return hr, nil
}

func (c *Client) queryParsed(ctx context.Context, tag Tag, form FormData) (*Response[json.RawMessage], error) {
	hr, err := c.QueryRaw(ctx, tag, form)
	if err != nil {
		return nil, err
	}
	resp, err := parseAPIResponse(hr.Body)
	if err != nil {
		return nil, err
	}
	if err := validateAPIResponse(resp, hr.Body); err != nil {
		return nil, c.handleSessionError(err)
	}
	return resp, nil
}

func (c *Client) Query(ctx context.Context, tag Tag, form FormData) (json.RawMessage, error) {
	hr, err := c.QueryRaw(ctx, tag, form)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(hr.Body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, decodeError("invalid JSON response")
	}
	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return json.RawMessage(out), nil
}

func (c *Client) QueryOrders(ctx context.Context) (*Response[json.RawMessage], error) {
	return c.queryParsed(ctx, TagQueryOrders, nil)
}

func (c *Client) QueryTrades(ctx context.Context) (*Response[json.RawMessage], error) {
	return c.queryParsed(ctx, TagQueryTrades, nil)
}

func (c *Client) QueryAssetAndPosition(ctx context.Context) (*Response[json.RawMessage], error) {
	return c.queryParsed(ctx, TagQueryAssetAndPos, nil)
}

func (c *Client) QueryCreditAssetAndPosition(ctx context.Context) (*Response[json.RawMessage], error) {
	return c.queryParsed(ctx, TagQueryCreditPosition, nil)
}

func (c *Client) QueryPositions(ctx context.Context) (*Response[json.RawMessage], error) {
	return c.queryParsed(ctx, TagQueryPositions, nil)
}

func (c *Client) QueryHistoryOrders(ctx context.Context, size int64, startTime, endTime string) (*Response[json.RawMessage], error) {
	if err := CheckQuerySize(size); err != nil {
		return nil, err
	}
	return c.queryParsed(ctx, TagQueryHisOrders, historyForm(size, startTime, endTime))
}

func (c *Client) QueryHistoryTrades(ctx context.Context, size int64, startTime, endTime string) (*Response[json.RawMessage], error) {
	if err := CheckQuerySize(size); err != nil {
		return nil, err
	}
	return c.queryParsed(ctx, TagQueryHisTrades, historyForm(size, startTime, endTime))
}

func (c *Client) QueryFundsFlow(ctx context.Context, size int64, startTime, endTime string) (*Response[json.RawMessage], error) {
	if err := CheckQuerySize(size); err != nil {
		return nil, err
	}
	return c.queryParsed(ctx, TagQueryFundsFlow, historyForm(size, startTime, endTime))
}

// CheckSession performs an asset/position query and reports whether the
// session is valid. Only SessionExpired clears the in-memory validate key.
func (c *Client) CheckSession(ctx context.Context) error {
	if c.ValidateKey() == "" {
		return sessionError("no validate key stored")
	}
	_, err := c.QueryAssetAndPosition(ctx)
	return err
}

func (c *Client) createOrderRaw(ctx context.Context, stockCode, tradeType, market, priceText string, amount int64) (*HTTPResponse, error) {
	if err := CheckStockCode(stockCode); err != nil {
		return nil, err
	}
	if err := CheckTradeType(tradeType); err != nil {
		return nil, err
	}
	if err := CheckMarket(market); err != nil {
		return nil, err
	}
	cents, ok := ParseDecimalCents(priceText)
	if !ok || cents <= 0 {
		return nil, invalidInputError("委托价格必须大于 0")
	}
	if err := CheckAmount(amount); err != nil {
		return nil, err
	}
	key := c.ValidateKey()
	if key == "" {
		return nil, sessionError("not logged in: no validate key")
	}
	form := FormData{
		{Name: "stockCode", Value: stockCode},
		{Name: "tradeType", Value: tradeType},
		{Name: "zqmc", Value: ""},
		{Name: "market", Value: market},
		{Name: "price", Value: priceText},
		{Name: "amount", Value: strconv.FormatInt(amount, 10)},
	}
	req, err := c.newRequest(ctx, http.MethodPost, c.endpoints.Query(TagCreateOrder)+key, form, []headerKV{{name: "X-Requested-With", value: "XMLHttpRequest"}})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(c.httpClient, req)
	if err != nil {
		return nil, err
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return nil, err
	}
	if hr.StatusCode != http.StatusOK {
		return nil, httpStatusError(hr.StatusCode, hr.RetryAfter, hr.Body)
	}
	return hr, nil
}

// CreateOrder sends a create-order request and returns the upstream JSON.
func (c *Client) CreateOrder(ctx context.Context, stockCode, tradeType, market string, price float64, amount int64) (json.RawMessage, error) {
	hr, err := c.createOrderRaw(ctx, stockCode, tradeType, market, FormatFloat(price), amount)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(hr.Body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, decodeError("invalid JSON response")
	}
	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return json.RawMessage(out), nil
}

func (c *Client) createOrderOutcomePrice(ctx context.Context, stockCode, tradeType, market, priceText string, amount int64) (*OrderOutcome, error) {
	hr, err := c.createOrderRaw(ctx, stockCode, tradeType, market, priceText, amount)
	if err != nil {
		return nil, c.handleSessionError(err)
	}
	outcome, err := parseOrderOutcome(hr.Body)
	if err != nil {
		return nil, c.handleSessionError(err)
	}
	if outcome.Success && outcome.OrderNo == "" {
		return nil, decodeError("create-order response missing Wtbh")
	}
	if outcome.NeedsDateLookup() {
		rows, lookupErr := c.lookupTodayOrderRows(ctx)
		if lookupErr == nil {
			outcome.FillDateFromOrders(rows)
		}
	}
	return outcome, nil
}

func (c *Client) lookupTodayOrderRows(ctx context.Context) ([]OrderRow, error) {
	resp, err := c.QueryOrders(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]OrderRow, 0, len(resp.Data))
	for _, raw := range resp.Data {
		var row OrderRow
		if err := json.Unmarshal(raw, &row); err != nil {
			continue
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// CreateOrderOutcome creates an order and interprets the response.
func (c *Client) CreateOrderOutcome(ctx context.Context, stockCode, tradeType, market string, price float64, amount int64) (*OrderOutcome, error) {
	return c.createOrderOutcomePrice(ctx, stockCode, tradeType, market, FormatFloat(price), amount)
}

func (c *Client) cancelOrderRaw(ctx context.Context, orderStr string) (*HTTPResponse, error) {
	orderStr = strings.TrimSpace(orderStr)
	if err := CheckOrderStr(orderStr); err != nil {
		return nil, err
	}
	key := c.ValidateKey()
	if key == "" {
		return nil, sessionError("not logged in: no validate key")
	}
	form := FormData{{Name: "revokes", Value: orderStr}}
	req, err := c.newRequest(ctx, http.MethodPost, c.endpoints.Query(TagCancelOrder)+key, form, []headerKV{{name: "X-Requested-With", value: "XMLHttpRequest"}})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(c.httpClient, req)
	if err != nil {
		return nil, err
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return nil, err
	}
	if err := c.checkRespHandle(hr); err != nil {
		return nil, err
	}
	return hr, nil
}

func (c *Client) CancelOrder(ctx context.Context, orderStr string) (string, error) {
	hr, err := c.cancelOrderRaw(ctx, orderStr)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(hr.Text()), nil
}

func (c *Client) CancelOrderOutcome(ctx context.Context, orderStr string) (*CancelOutcome, error) {
	text, err := c.CancelOrder(ctx, orderStr)
	if err != nil {
		return nil, err
	}
	out := CancelOutcomeFromResponse(text)
	return &out, nil
}

var validateKeyPattern = regexp.MustCompile(`id="em_validatekey" type="hidden" value="(.*?)"`)

func (c *Client) getEmValidateKey(ctx context.Context) (string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, c.endpoints.TradeBuy(), nil, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.do(c.httpClient, req)
	if err != nil {
		return "", err
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return "", err
	}
	if err := c.checkRespHandle(hr); err != nil {
		return "", err
	}
	matches := validateKeyPattern.FindStringSubmatch(hr.Text())
	if len(matches) < 2 {
		return "", nil
	}
	key := strings.TrimSpace(matches[1])
	return key, nil
}

var errInvalidCaptchaImage = errors.New("invalid captcha image")

func (c *Client) fetchCaptchaImage(ctx context.Context) (float64, []byte, error) {
	randomNum := RandomUnit()
	rawURL := c.endpoints.Captcha() + FormatFloat(randomNum)
	req, err := c.newRequest(ctx, http.MethodGet, rawURL, nil, nil)
	if err != nil {
		return randomNum, nil, err
	}
	resp, err := c.do(c.captchaHTTP, req)
	if err != nil {
		return randomNum, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return randomNum, nil, httpStatusError(resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), body)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCaptchaImageBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return randomNum, nil, transportError("transport error: read captcha: " + err.Error())
	}
	if len(body) > maxCaptchaImageBytes {
		return randomNum, nil, fmt.Errorf("%w: exceeds 1 MiB", errInvalidCaptchaImage)
	}
	if err := ValidateCaptchaImage(body); err != nil {
		return randomNum, nil, fmt.Errorf("%w: %v", errInvalidCaptchaImage, err)
	}
	return randomNum, body, nil
}

func classifyLoginBody(body []byte) *Error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil
	}
	var st struct {
		Status  *IntLike    `json:"Status"`
		Retcode *IntLike    `json:"retcode"`
		Message *FlexString `json:"Message"`
	}
	if err := json.Unmarshal(trimmed, &st); err != nil {
		return nil
	}
	statusVal := int64(1)
	hasStatus := false
	if st.Status != nil && st.Status.Valid {
		statusVal = st.Status.Value
		hasStatus = true
	} else if st.Retcode != nil && st.Retcode.Valid {
		statusVal = st.Retcode.Value
		hasStatus = true
	}
	if !hasStatus {
		return nil
	}
	if statusVal == -2 {
		return sessionError("Session expired, please login again")
	}
	if statusVal == -1 {
		msg := ""
		if st.Message != nil {
			msg = strings.TrimSpace(string(*st.Message))
		}
		if msg == "" {
			msg = "login failed: " + string(trimmed)
		}
		return loginError(msg)
	}
	return nil
}

func (c *Client) loginWithDurationAttempts(ctx context.Context, username, password string, duration, maxAttempts int) (key string, err error) {
	username = strings.TrimSpace(username)
	if duration <= 0 {
		duration = 1800
	}
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	if maxAttempts > 8 {
		maxAttempts = 8
	}
	if username == "" || password == "" {
		return "", invalidInputError("username and password must not be empty")
	}
	succeeded := false
	defer func() {
		if !succeeded {
			c.clearValidateKey()
		}
	}()
	switch c.captcha.(type) {
	case UnavailableSolver, *UnavailableSolver:
		return "", &Error{Kind: ErrorKindInvalidInput, Message: "no captcha solver configured", LoginAttempts: 0}
	}
	loginCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	submitted := 0
	consecutiveInvalid := 0
	var lastErr *Error
	const retryDelay = 300 * time.Millisecond

	for cycle := 0; cycle < 8; cycle++ {
		if loginCtx.Err() != nil {
			break
		}
		randomNum, image, imageErr := c.fetchCaptchaImage(loginCtx)
		if imageErr != nil {
			if errors.Is(imageErr, errInvalidCaptchaImage) {
				consecutiveInvalid++
				if consecutiveInvalid >= 3 {
					if submitted == 0 {
						return "", &Error{Kind: ErrorKindCaptchaUnavailable, Message: "captcha image invalid 3 times", LoginAttempts: submitted}
					}
					break
				}
				if cycle < 7 {
					if sleepErr := c.sleep(loginCtx, retryDelay); sleepErr != nil {
						break
					}
				}
				continue
			}
			e := asError(imageErr)
			e.LoginAttempts = submitted
			if e.Kind == ErrorKindSession {
				c.clearValidateKey()
			}
			return "", e
		}

		solveCtx, cancelSolve := context.WithTimeout(loginCtx, c.captchaTimeout)
		code, solveErr := c.captcha.Solve(solveCtx, image)
		cancelSolve()
		if solveErr != nil {
			if errors.Is(solveErr, ErrUnavailable) {
				return "", &Error{Kind: ErrorKindInvalidInput, Message: "no captcha solver configured", LoginAttempts: submitted}
			}
			return "", &Error{Kind: ErrorKindCaptchaUnavailable, Message: "captcha solver unavailable: " + solveErr.Error(), LoginAttempts: submitted}
		}
		code = strings.TrimSpace(code)
		if !validCaptchaCode(code) {
			consecutiveInvalid++
			if consecutiveInvalid >= 3 {
				if submitted == 0 {
					return "", &Error{Kind: ErrorKindCaptchaUnavailable, Message: "invalid captcha output 3 times", LoginAttempts: submitted}
				}
				break
			}
			if cycle < 7 {
				if sleepErr := c.sleep(loginCtx, retryDelay); sleepErr != nil {
					break
				}
			}
			continue
		}

		encrypted, encErr := EmtTradeEncrypt(password)
		if encErr != nil {
			e := asError(encErr)
			e.LoginAttempts = submitted
			return "", e
		}
		form := FormData{
			{Name: "userId", Value: username},
			{Name: "password", Value: encrypted},
			{Name: "randNumber", Value: FormatFloat(randomNum)},
			{Name: "identifyCode", Value: code},
			{Name: "duration", Value: strconv.Itoa(duration)},
			{Name: "authCode", Value: ""},
			{Name: "type", Value: "Z"},
			{Name: "secInfo", Value: ""},
		}
		req, reqErr := c.newRequest(loginCtx, http.MethodPost, c.endpoints.Login(), form, []headerKV{
			{name: "X-Requested-With", value: "XMLHttpRequest"},
			{name: "Referer", value: c.endpoints.LoginReferer()},
		})
		if reqErr != nil {
			e := asError(reqErr)
			e.LoginAttempts = submitted
			return "", e
		}
		submitted++
		resp, sendErr := c.do(c.httpClient, req)
		if sendErr != nil {
			e := asError(sendErr)
			e.LoginAttempts = submitted
			return "", e
		}
		hr, readErr := readHTTPResponse(resp)
		if readErr != nil {
			e := asError(readErr)
			e.LoginAttempts = submitted
			return "", e
		}
		if hr.StatusCode != http.StatusOK {
			e := httpStatusError(hr.StatusCode, hr.RetryAfter, hr.Body)
			e.LoginAttempts = submitted
			if e.Kind == ErrorKindSession {
				c.clearValidateKey()
			}
			return "", e
		}
		if loginErr := classifyLoginBody(hr.Body); loginErr != nil {
			loginErr.LoginAttempts = submitted
			if loginErr.Kind == ErrorKindSession {
				c.clearValidateKey()
				return "", loginErr
			}
			lastErr = loginErr
			consecutiveInvalid = 0
		} else {
			validateKey, keyErr := c.getEmValidateKey(loginCtx)
			if keyErr != nil {
				e := asError(keyErr)
				e.LoginAttempts = submitted
				if e.Kind == ErrorKindSession {
					c.clearValidateKey()
				}
				return "", e
			}
			if validateKey != "" {
				c.setSession(validateKey, username, password)
				succeeded = true
				return validateKey, nil
			}
			lastErr = loginError(fmt.Sprintf("Login failed for user '%s'. Please check username, password, and captcha.", username))
			lastErr.LoginAttempts = submitted
			consecutiveInvalid = 0
		}
		if submitted >= maxAttempts {
			break
		}
		if cycle == 7 {
			break
		}
		if sleepErr := c.sleep(loginCtx, retryDelay); sleepErr != nil {
			break
		}
	}

	if submitted == 0 {
		return "", &Error{Kind: ErrorKindCaptchaUnavailable, Message: "captcha cycles exhausted without submission", LoginAttempts: 0}
	}
	msg := "login failed"
	if lastErr != nil && lastErr.Message != "" {
		msg = lastErr.Message
	}
	return "", &Error{Kind: ErrorKindLogin, Message: msg, LoginAttempts: submitted}
}

func (c *Client) LoginWithDuration(ctx context.Context, username, password string, minutes int) (string, error) {
	return c.loginWithDurationAttempts(ctx, username, password, minutes, 8)
}

func (c *Client) Login(ctx context.Context, username, password string) (string, error) {
	return c.LoginWithDuration(ctx, username, password, 1800)
}
