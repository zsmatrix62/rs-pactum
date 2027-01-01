package emtl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
)

const (
	defaultSessionMinutes  = 180
	defaultMaxCaptchaTries = 8
	retryDelay             = 300 * time.Millisecond
	captchaHTTPTimeout     = 60 * time.Second
	connectTimeout         = 10 * time.Second
	requestTimeout         = 30 * time.Second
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

func charsetLabel(contentType string) string {
	for _, part := range strings.Split(contentType, ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "charset") {
			return strings.Trim(strings.TrimSpace(value), "\"")
		}
	}
	return ""
}

// Text decodes the body with Content-Type charset fallback UTF-8, matching
// emtl-rs HttpResponse::text.
func (r *HTTPResponse) Text() string {
	if utf8.Valid(r.Body) {
		return string(r.Body)
	}
	if label := charsetLabel(r.ContentType); label != "" {
		if enc, err := htmlindex.Get(label); err == nil {
			if decoded, err := enc.NewDecoder().Bytes(r.Body); err == nil {
				return string(decoded)
			}
		}
	}
	if enc, err := htmlindex.Get("utf-8"); err == nil {
		if decoded, err := enc.NewDecoder().Bytes(r.Body); err == nil {
			return string(decoded)
		}
	}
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
	maxAttempts    int
	reloginMu      sync.Mutex
	// disableAutoRelogin makes query retries surface session expiry to the
	// adapter so account login budgets stay in charge of re-auth.
	disableAutoRelogin bool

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
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = requestTimeout
	}
	var base *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		base = &cloned
	} else {
		dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = dialer.DialContext
		transport.TLSHandshakeTimeout = connectTimeout
		base = &http.Client{Transport: transport}
	}
	jar, _ := cookiejar.New(nil)
	sessionClient := *base
	sessionClient.Jar = jar
	if cfg.Timeout > 0 || sessionClient.Timeout <= 0 {
		sessionClient.Timeout = timeout
	}
	captchaClient := *base
	captchaClient.Jar = nil
	captchaClient.Timeout = captchaHTTPTimeout
	if base.Timeout > 0 && base.Timeout < captchaHTTPTimeout {
		captchaClient.Timeout = base.Timeout
	}
	solver := cfg.Captcha
	if solver == nil {
		if code := os.Getenv("EMTL_CAPTCHA_CODE"); code != "" {
			solver = FixedCodeSolver{Code: code}
		} else {
			solver = UnavailableSolver{}
		}
	}
	sleeper := cfg.Sleep
	if sleeper == nil {
		sleeper = defaultSleep
	}
	maxAttempts := defaultMaxCaptchaTries
	if cfg.MaxCaptchaAttempts > 0 {
		maxAttempts = cfg.MaxCaptchaAttempts
	}
	captchaTimeout := cfg.CaptchaTimeout
	if captchaTimeout <= 0 {
		captchaTimeout = 5 * time.Second
	}
	return &Client{
		endpoints:      newEndpoints(baseURL),
		httpClient:     &sessionClient,
		captchaHTTP:    &captchaClient,
		captcha:        solver,
		sleep:          sleeper,
		captchaTimeout: captchaTimeout,
		maxAttempts:    maxAttempts,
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

func (c *Client) setValidateKey(key string) {
	c.mu.Lock()
	c.validateKey = key
	c.mu.Unlock()
}

func (c *Client) clearValidateKey() {
	c.setValidateKey("")
}

func (c *Client) clearCredentials() {
	c.mu.Lock()
	c.validateKey = ""
	c.creds = nil
	c.mu.Unlock()
}

func (c *Client) setUsername(username string) {
	c.mu.Lock()
	c.username = username
	c.mu.Unlock()
}

func (c *Client) rememberCredentials(username, password string) {
	c.mu.Lock()
	c.creds = &storedCreds{username: username, password: password}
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

func (c *Client) bumpEpoch() {
	c.mu.Lock()
	c.epoch++
	c.mu.Unlock()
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
	e := apiError(status, msg, string(body))
	if status == http.StatusTooManyRequests {
		e.RetryAfter = retryAfter
	}
	return e
}

// checkResp mirrors emtl-rs _check_resp: image responses bypass every check,
// non-200 is an Api error, then only truthy JSON Status:-2/-1 are classified.
func (c *Client) checkResp(hr *HTTPResponse) error {
	if strings.Contains(hr.ContentType, "image") {
		return nil
	}
	if hr.StatusCode != http.StatusOK {
		return httpStatusError(hr.StatusCode, hr.RetryAfter, []byte(hr.Text()))
	}
	trimmed := bytes.TrimSpace(hr.Body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil
	}
	var st struct {
		Status  *IntLike     `json:"Status"`
		Message optionString `json:"Message"`
	}
	if err := json.Unmarshal(trimmed, &st); err != nil {
		return nil
	}
	if st.Status == nil || !st.Status.Valid {
		return nil
	}
	switch st.Status.Value {
	case -2:
		return sessionError("Session expired, please login again")
	case -1:
		msg := ""
		if st.Message.Set {
			msg = strings.TrimSpace(st.Message.Value)
		}
		if msg == "" {
			msg = "upstream returned Status -1: " + compactJSON(trimmed)
		}
		return apiError(hr.StatusCode, msg, compactJSON(trimmed))
	default:
		return nil
	}
}

func (c *Client) send(ctx context.Context, httpClient *http.Client, method, rawURL string, fields FormData, extra []headerKV) (*HTTPResponse, error) {
	req, err := c.newRequest(ctx, method, rawURL, fields, extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(httpClient, req)
	if err != nil {
		return nil, err
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return nil, err
	}
	if err := c.checkResp(hr); err != nil {
		return nil, err
	}
	return hr, nil
}

func parseAPIResponse(body []byte) (*Response[json.RawMessage], error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, decodeError("invalid JSON response")
	}
	var resp Response[json.RawMessage]
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, decodeError("invalid JSON response")
	}
	return &resp, nil
}

func (c *Client) querySomething(ctx context.Context, tag Tag, form FormData) (*HTTPResponse, error) {
	key := c.ValidateKey()
	if key == "" {
		return nil, sessionError("not logged in: no validate key")
	}
	if form == nil {
		form = defaultQueryForm()
	}
	rawURL := c.endpoints.Query(tag) + key
	return c.send(ctx, c.httpClient, http.MethodPost, rawURL, form, []headerKV{{name: "X-Requested-With", value: "XMLHttpRequest"}})
}

func (c *Client) querySomethingWithRetry(ctx context.Context, tag Tag, form FormData) (*HTTPResponse, error) {
	epoch := c.sessionEpoch()
	hr, err := c.querySomething(ctx, tag, form)
	if err == nil {
		return hr, nil
	}
	if !isKind(err, ErrorKindSession) {
		return nil, err
	}
	if c.sessionEpoch() != epoch {
		return c.querySomething(ctx, tag, form)
	}
	if c.disableAutoRelogin {
		return nil, err
	}
	if _, lerr := c.reLogin(ctx, epoch); lerr != nil {
		return nil, lerr
	}
	return c.querySomething(ctx, tag, form)
}

func (c *Client) reLogin(ctx context.Context, expectedEpoch uint64) (string, error) {
	return c.reLoginWithAttempts(ctx, expectedEpoch, c.maxAttempts)
}

func (c *Client) reLoginWithAttempts(ctx context.Context, expectedEpoch uint64, maxAttempts int) (string, error) {
	username, password, ok := c.credentials()
	if !ok {
		return "", sessionError("session expired and no credentials stored; call login() again")
	}
	c.reloginMu.Lock()
	defer c.reloginMu.Unlock()
	if c.sessionEpoch() != expectedEpoch {
		return c.ValidateKey(), nil
	}
	c.clearValidateKey()
	return c.loginWithDurationAttempts(ctx, username, password, defaultSessionMinutes, maxAttempts)
}

// QueryRaw performs a query POST, auto-relogging in once on session expiry.
func (c *Client) QueryRaw(ctx context.Context, tag Tag, form FormData) (*HTTPResponse, error) {
	return c.querySomethingWithRetry(ctx, tag, form)
}

func (c *Client) queryParsed(ctx context.Context, tag Tag, form FormData) (*Response[json.RawMessage], error) {
	hr, err := c.querySomethingWithRetry(ctx, tag, form)
	if err != nil {
		return nil, err
	}
	return parseAPIResponse(hr.Body)
}

func (c *Client) Query(ctx context.Context, tag Tag, form FormData) (json.RawMessage, error) {
	hr, err := c.querySomethingWithRetry(ctx, tag, form)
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

// UnifiedAssets mirrors emtl-rs UnifiedAssets: each side is nil on failure.
type UnifiedAssets struct {
	Normal *Response[json.RawMessage]
	Credit *Response[json.RawMessage]
}

func (c *Client) UnifiedAssetsAndPositions(ctx context.Context) UnifiedAssets {
	var normal, credit *Response[json.RawMessage]
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if resp, err := c.QueryAssetAndPosition(ctx); err == nil {
			normal = resp
		}
	}()
	go func() {
		defer wg.Done()
		if resp, err := c.QueryCreditAssetAndPosition(ctx); err == nil {
			credit = resp
		}
	}()
	wg.Wait()
	return UnifiedAssets{Normal: normal, Credit: credit}
}

// CheckSession does one raw asset/position query without auto re-login.
func (c *Client) CheckSession(ctx context.Context) error {
	if c.ValidateKey() == "" {
		return sessionError("no validate key stored")
	}
	_, err := c.querySomething(ctx, TagQueryAssetAndPos, nil)
	return err
}

func (c *Client) createOrderRequest(ctx context.Context, stockCode, tradeType, market, priceText string, amount int64) (*HTTPResponse, error) {
	if err := CheckStockCode(stockCode); err != nil {
		return nil, err
	}
	if err := CheckTradeType(tradeType); err != nil {
		return nil, err
	}
	if err := CheckMarket(market); err != nil {
		return nil, err
	}
	price, err := strconv.ParseFloat(strings.TrimSpace(priceText), 64)
	if err != nil {
		return nil, invalidInputError("委托价格必须是有限数")
	}
	if err := CheckPrice(price); err != nil {
		return nil, err
	}
	if err := CheckAmount(amount); err != nil {
		return nil, err
	}
	form := FormData{
		{Name: "stockCode", Value: stockCode},
		{Name: "tradeType", Value: tradeType},
		{Name: "zqmc", Value: ""},
		{Name: "market", Value: market},
		{Name: "price", Value: priceText},
		{Name: "amount", Value: strconv.FormatInt(amount, 10)},
	}
	return c.querySomethingWithRetry(ctx, TagCreateOrder, form)
}

// CreateOrder sends a create-order request and returns the upstream JSON.
func (c *Client) CreateOrder(ctx context.Context, stockCode, tradeType, market string, price float64, amount int64) (json.RawMessage, error) {
	hr, err := c.createOrderRequest(ctx, stockCode, tradeType, market, FormatFloat(price), amount)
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
	hr, err := c.createOrderRequest(ctx, stockCode, tradeType, market, priceText, amount)
	if err != nil {
		return nil, err
	}
	outcome, err := parseOrderOutcome(hr.Body)
	if err != nil {
		return nil, err
	}
	if outcome.NeedsDateLookup() {
		if resp, lookupErr := c.QueryOrders(ctx); lookupErr == nil {
			rows := make([]OrderRow, 0, len(resp.Data))
			for _, raw := range resp.Data {
				var row OrderRow
				if err := json.Unmarshal(raw, &row); err == nil {
					rows = append(rows, row)
				}
			}
			outcome.FillDateFromOrders(rows)
		}
	}
	return outcome, nil
}

// CreateOrderOutcome creates an order and interprets the response.
func (c *Client) CreateOrderOutcome(ctx context.Context, stockCode, tradeType, market string, price float64, amount int64) (*OrderOutcome, error) {
	return c.createOrderOutcomePrice(ctx, stockCode, tradeType, market, FormatFloat(price), amount)
}

// CancelOrder cancels an order; orderStr is YYYYMMDD_编号.
func (c *Client) CancelOrder(ctx context.Context, orderStr string) (string, error) {
	orderStr = strings.TrimSpace(orderStr)
	if err := CheckOrderStr(orderStr); err != nil {
		return "", err
	}
	form := FormData{{Name: "revokes", Value: orderStr}}
	hr, err := c.querySomethingWithRetry(ctx, TagCancelOrder, form)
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
	hr, err := c.send(ctx, c.httpClient, http.MethodGet, c.endpoints.TradeBuy(), nil, nil)
	if err != nil {
		return "", err
	}
	matches := validateKeyPattern.FindStringSubmatch(hr.Text())
	if len(matches) < 2 {
		return "", nil
	}
	key := strings.TrimSpace(matches[1])
	if key == "" {
		return "", nil
	}
	c.setValidateKey(key)
	return key, nil
}

func (c *Client) getCaptchaCode(ctx context.Context) (float64, string, error) {
	randomNum := RandomUnit()
	rawURL := c.endpoints.Captcha() + FormatFloat(randomNum)
	hr, err := c.send(ctx, c.captchaHTTP, http.MethodGet, rawURL, nil, nil)
	if err != nil {
		return randomNum, "", err
	}
	solveCtx := ctx
	var cancel context.CancelFunc
	if c.captchaTimeout > 0 {
		solveCtx, cancel = context.WithTimeout(ctx, c.captchaTimeout)
		defer cancel()
	}
	code, err := c.captcha.Solve(solveCtx, hr.Body)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return randomNum, "", invalidInputError("no captcha solver configured (enable the ocr feature or inject one)")
		}
		if errors.Is(err, ErrTransient) {
			return randomNum, "", &Error{Kind: ErrorKindCaptchaUnavailable, Message: "captcha solver unavailable: " + err.Error()}
		}
		if e, ok := err.(*Error); ok {
			return randomNum, "", e
		}
		return randomNum, "", &Error{Kind: ErrorKindCaptcha, Message: "captcha error: " + err.Error()}
	}
	return randomNum, code, nil
}

func loginErrorMessage(e *Error) string {
	if e == nil {
		return ""
	}
	var parsed struct {
		Message optionString `json:"Message"`
	}
	if json.Unmarshal([]byte(e.Response), &parsed) == nil && parsed.Message.Set {
		return parsed.Message.Value
	}
	return e.Message
}

func (c *Client) loginOnce(ctx context.Context, username, password string, duration int) (string, error, bool) {
	if username == "" {
		username = os.Getenv("EM_USERNAME")
	}
	if password == "" {
		password = os.Getenv("EM_PASSWORD")
	}
	c.setUsername(strings.TrimSpace(username))

	randomNum, code, err := c.getCaptchaCode(ctx)
	if err != nil {
		return "", err, false
	}
	encrypted, err := EmtTradeEncrypt(strings.TrimSpace(password))
	if err != nil {
		return "", err, false
	}
	form := FormData{
		{Name: "userId", Value: strings.TrimSpace(username)},
		{Name: "password", Value: encrypted},
		{Name: "randNumber", Value: FormatFloat(randomNum)},
		{Name: "identifyCode", Value: code},
		{Name: "duration", Value: strconv.Itoa(duration)},
		{Name: "authCode", Value: ""},
		{Name: "type", Value: "Z"},
		{Name: "secInfo", Value: ""},
	}
	req, err := c.newRequest(ctx, http.MethodPost, c.endpoints.Login(), form, []headerKV{
		{name: "X-Requested-With", value: "XMLHttpRequest"},
		{name: "Referer", value: c.endpoints.LoginReferer()},
	})
	if err != nil {
		return "", err, false
	}
	posted := true
	resp, err := c.do(c.httpClient, req)
	if err != nil {
		return "", err, posted
	}
	hr, err := readHTTPResponse(resp)
	if err != nil {
		return "", err, posted
	}
	if err := c.checkResp(hr); err != nil {
		if e, ok := err.(*Error); ok && e.Kind == ErrorKindAPI {
			return "", loginError(loginErrorMessage(e)), posted
		}
		return "", err, posted
	}
	key, err := c.getEmValidateKey(ctx)
	if err != nil {
		return "", err, posted
	}
	if key == "" {
		return "", loginError(fmt.Sprintf("Login failed for user '%s'. Please check username, password, and captcha.", username)), posted
	}
	c.rememberCredentials(strings.TrimSpace(username), strings.TrimSpace(password))
	c.bumpEpoch()
	return key, nil, posted
}

func setErrorAttempts(err error, submitted int) error {
	if e, ok := err.(*Error); ok {
		e.LoginAttempts = submitted
	}
	return err
}

func (c *Client) loginWithDurationAttempts(ctx context.Context, username, password string, duration, maxAttempts int) (string, error) {
	if duration < 0 {
		duration = 0
	}
	submitted := 0
	var lastErr *Error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		key, err, posted := c.loginOnce(ctx, username, password, duration)
		if posted {
			submitted++
		}
		if err == nil {
			return key, nil
		}
		if isKind(err, ErrorKindTransport) {
			return "", setErrorAttempts(err, submitted)
		}
		if isKind(err, ErrorKindLogin) {
			if e, ok := err.(*Error); ok {
				lastErr = e
			}
			if sleepErr := c.sleep(ctx, retryDelay); sleepErr != nil {
				return "", setErrorAttempts(transportError("transport error: "+sleepErr.Error()), submitted)
			}
			continue
		}
		return "", setErrorAttempts(err, submitted)
	}
	if lastErr != nil {
		return "", setErrorAttempts(lastErr, submitted)
	}
	err := loginError(fmt.Sprintf("Login failed for user '%s' after %d attempts.", username, maxAttempts))
	return "", setErrorAttempts(err, submitted)
}

func (c *Client) LoginWithDuration(ctx context.Context, username, password string, minutes int) (string, error) {
	return c.loginWithDurationAttempts(ctx, username, password, minutes, c.maxAttempts)
}

func (c *Client) Login(ctx context.Context, username, password string) (string, error) {
	return c.LoginWithDuration(ctx, username, password, defaultSessionMinutes)
}

func (c *Client) LoginWithEnv(ctx context.Context) (string, error) {
	username := os.Getenv("EM_USERNAME")
	password := os.Getenv("EM_PASSWORD")
	if username == "" || password == "" {
		return "", invalidInputError("EM_USERNAME and EM_PASSWORD must both be set")
	}
	return c.Login(ctx, username, password)
}
