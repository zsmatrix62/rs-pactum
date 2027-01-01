package miaoxiang

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

var _ broker.Broker = (*Adapter)(nil)

var beijingLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

const quoteCacheTTL = 2 * time.Second

type positionsCacheEntry struct {
	at  time.Time
	key string
	env *Envelope[PositionsData]
}

type ordersCacheEntry struct {
	at  time.Time
	key string
	env *Envelope[OrdersData]
}

type Adapter struct {
	mu             sync.Mutex
	client         *client
	apiKey         string
	orderCodes     map[string]string
	positionsCache *positionsCacheEntry
	ordersCache    *ordersCacheEntry
}

func NewAdapter(cfg Config) *Adapter {
	return &Adapter{client: newClient(cfg), orderCodes: map[string]string{}}
}

func (a *Adapter) Kind() broker.BrokerKind { return broker.KindMiaoxiang }

func (a *Adapter) Capabilities() broker.Capabilities {
	return broker.Capabilities{
		HasSession:           false,
		OddLotSellAllowed:    false,
		CancelIsAsync:        true,
		OrderReportsComplete: false,
		RichSnapshot:         true,
		OrderHistory:         false,
		TradeHistory:         false,
		Fees:                 false,
	}
}

func (a *Adapter) SessionState() broker.SessionState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionStateLocked()
}

func (a *Adapter) sessionStateLocked() broker.SessionState {
	if a.apiKey != "" {
		return broker.SessionState{Status: broker.SessionOnline}
	}
	return broker.SessionState{Status: broker.SessionOffline}
}

func mapSecCode(secCode string) (broker.Symbol, bool) {
	secCode = strings.TrimSpace(secCode)
	if len(secCode) != 6 {
		return "", false
	}
	for i := 0; i < len(secCode); i++ {
		if secCode[i] < '0' || secCode[i] > '9' {
			return "", false
		}
	}
	var suffix string
	switch secCode[0] {
	case '6':
		suffix = ".SH"
	case '0', '3':
		suffix = ".SZ"
	default:
		return "", false
	}
	return broker.Symbol(secCode + suffix), true
}

func parseSymbol(symbol broker.Symbol) (stockCode string, canonical broker.Symbol, ok bool) {
	s := string(symbol)
	if len(s) != 9 {
		return "", "", false
	}
	code := s[:6]
	suffix := strings.ToUpper(s[6:])
	canonical, ok = mapSecCode(code)
	if !ok {
		return "", "", false
	}
	if string(canonical)[6:] != suffix {
		return "", "", false
	}
	return code, canonical, true
}

var positionsPayload = []byte(`{"moneyUnit":1}`)

func cacheFresh(at, now time.Time) bool {
	if now.Before(at) {
		return false
	}
	return now.Sub(at) < quoteCacheTTL
}

func (a *Adapter) invalidateQuoteCache() {
	a.positionsCache = nil
	a.ordersCache = nil
}

func (a *Adapter) clearStateCaches() {
	a.invalidateQuoteCache()
	a.orderCodes = map[string]string{}
}

func (a *Adapter) positionsReply(ctx context.Context) (*Envelope[PositionsData], *broker.BrokerError) {
	key := a.apiKey
	now := a.client.clock.Now()
	if e := a.positionsCache; e != nil && e.key == key && cacheFresh(e.at, now) {
		return e.env, nil
	}
	a.positionsCache = nil
	env, err := post[PositionsData](a.client, ctx, "positions", key, positionsPayload, false)
	if err != nil {
		return nil, err
	}
	if env.success() {
		a.positionsCache = &positionsCacheEntry{at: now, key: key, env: env}
	}
	return env, nil
}

func (a *Adapter) ordersReply(ctx context.Context) (*Envelope[OrdersData], *broker.BrokerError) {
	key := a.apiKey
	now := a.client.clock.Now()
	if e := a.ordersCache; e != nil && e.key == key && cacheFresh(e.at, now) {
		return e.env, nil
	}
	a.ordersCache = nil
	env, err := post[OrdersData](a.client, ctx, "orders", key, ordersPayload, false)
	if err != nil {
		return nil, err
	}
	if env.success() {
		a.ordersCache = &ordersCacheEntry{at: now, key: key, env: env}
	}
	return env, nil
}

func (a *Adapter) rememberOrderCodes(data *OrdersData) {
	if data == nil {
		return
	}
	if a.orderCodes == nil {
		a.orderCodes = map[string]string{}
	}
	for _, o := range data.Orders {
		id := strings.TrimSpace(string(o.ID))
		code := strings.TrimSpace(string(o.SecCode))
		if id != "" && code != "" {
			a.orderCodes[id] = code
		}
	}
}

func businessReplyError[T any](env *Envelope[T], apiKey, defaultMsg string) *broker.BrokerError {
	msg := env.message()
	summary := envelopeSummary(env.codeValue(), msg)
	if strings.TrimSpace(msg) == "" {
		summary = defaultMsg
	}
	return &broker.BrokerError{
		Kind:       broker.ErrBrokerAPI,
		MaybeSent:  false,
		RawSummary: sanitizeRaw(summary, apiKey),
	}
}

func (a *Adapter) ordersData(ctx context.Context) (*OrdersData, *broker.BrokerError) {
	env, err := a.ordersReply(ctx)
	if err != nil {
		return nil, err
	}
	if !env.success() {
		return nil, businessReplyError(env, a.apiKey, "妙想委托查询失败")
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return nil, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  false,
			RawSummary: sanitizeRaw("decode orders: "+decErr.Error(), a.apiKey),
		}
	}
	a.rememberOrderCodes(data)
	return data, nil
}

func (a *Adapter) Login(ctx context.Context, req broker.LoginRequest) (broker.SessionState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := strings.TrimSpace(req.Credential.APIKey)
	if key == "" {
		return a.sessionStateLocked(), &broker.BrokerError{
			Kind:          broker.ErrInvalidInput,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    "妙想 API Key 不能为空",
		}
	}
	if a.apiKey != key {
		a.clearStateCaches()
	}
	a.apiKey = key
	env, err := a.positionsReply(ctx)
	if err != nil {
		a.apiKey = ""
		a.clearStateCaches()
		return a.sessionStateLocked(), addLoginAttempt(err)
	}
	if !env.success() {
		rawMsg := env.message()
		a.apiKey = ""
		a.clearStateCaches()
		kind := broker.ErrBrokerAPI
		summary := envelopeSummary(env.codeValue(), rawMsg)
		if strings.TrimSpace(rawMsg) == "" {
			kind = broker.ErrAuthFailed
			summary = "妙想 API Key 无效"
		} else if hasAuthKeyword(rawMsg) {
			kind = broker.ErrAuthFailed
		}
		return a.sessionStateLocked(), &broker.BrokerError{
			Kind:          kind,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw(summary, key),
		}
	}
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func (a *Adapter) Renew(ctx context.Context, req broker.RenewRequest) (broker.SessionState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := a.apiKey
	if key == "" {
		return a.sessionStateLocked(), &broker.BrokerError{
			Kind:          broker.ErrAuthFailed,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    errMissingKey.Error(),
		}
	}
	env, err := a.positionsReply(ctx)
	if err != nil {
		return a.sessionStateLocked(), addLoginAttempt(err)
	}
	if !env.success() {
		rawMsg := env.message()
		kind := broker.ErrBrokerAPI
		if hasAuthKeyword(rawMsg) {
			kind = broker.ErrAuthFailed
		}
		summary := envelopeSummary(env.codeValue(), rawMsg)
		if strings.TrimSpace(rawMsg) == "" {
			summary = "妙想会话校验失败"
		}
		return a.sessionStateLocked(), &broker.BrokerError{
			Kind:          kind,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw(summary, key),
		}
	}
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func (a *Adapter) snapshotFromData(data *PositionsData) (broker.AccountSnapshot, error) {
	if data == nil {
		data = &PositionsData{}
	}
	cash, err := data.AvailBalance.Cents()
	if err != nil {
		cash = 0
	}
	if cash < 0 {
		return broker.AccountSnapshot{}, errors.New("negative availBalance")
	}
	positions := make([]broker.Position, 0, len(data.PosList))
	var daySum int64
	dayComplete := len(data.PosList) > 0
	for _, p := range data.PosList {
		sym, ok := mapSecCode(string(p.SecCode))
		if !ok {
			dayComplete = false
			continue
		}
		var total, avail int64
		if p.Count != nil {
			total = int64(*p.Count)
		}
		if p.AvailCount != nil {
			avail = int64(*p.AvailCount)
		}
		if total < 0 {
			total = 0
		}
		if avail < 0 {
			avail = 0
		}
		if avail > total {
			avail = total
		}
		pos := broker.Position{
			Symbol:      sym,
			Name:        strings.TrimSpace(string(p.SecName)),
			TotalQty:    broker.Qty(total),
			SellableQty: broker.Qty(avail),
		}
		if p.Price != nil {
			priceDec := int64(2)
			if p.PriceDec != nil {
				priceDec = int64(*p.PriceDec)
			}
			if micros, err := scaledPriceToMicros(int64(*p.Price), priceDec); err == nil && micros > 0 {
				m := broker.PriceMicros(micros)
				pos.LastPriceMicros = &m
				if total > 0 {
					mv := (micros*total + 5000) / 10000
					pos.MarketValueCents = &mv
				}
			}
		}
		if raw := strings.TrimSpace(string(p.DayProfit)); raw != "" {
			if v, err := p.DayProfit.Cents(); err == nil {
				pos.TodayPnLCents = &v
				daySum += v
			} else {
				dayComplete = false
			}
		} else {
			dayComplete = false
		}
		positions = append(positions, pos)
	}
	snap := broker.AccountSnapshot{
		CashCents:  cash,
		Positions:  positions,
		ObservedAt: a.client.clock.Now(),
	}
	if data.TotalAssets != "" {
		if v, err := data.TotalAssets.Cents(); err == nil {
			snap.TotalAssetsCents = &v
		}
	}
	if data.TotalPosValue != "" {
		if v, err := data.TotalPosValue.Cents(); err == nil {
			snap.MarketValueCents = &v
		}
	}
	if data.TotalProfit != "" {
		if v, err := data.TotalProfit.Cents(); err == nil {
			snap.FloatingPnLCents = &v
		}
	}
	if dayComplete {
		v := daySum
		snap.TodayPnLCents = &v
	}
	return snap, nil
}

func (a *Adapter) Snapshot(ctx context.Context) (broker.AccountSnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.apiKey == "" {
		return broker.AccountSnapshot{}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	env, err := a.positionsReply(ctx)
	if err != nil {
		return broker.AccountSnapshot{}, err
	}
	if !env.success() {
		return broker.AccountSnapshot{}, businessReplyError(env, a.apiKey, "妙想持仓查询失败")
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return broker.AccountSnapshot{}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  false,
			RawSummary: sanitizeRaw("decode positions: "+decErr.Error(), a.apiKey),
		}
	}
	snap, parseErr := a.snapshotFromData(data)
	if parseErr != nil {
		return broker.AccountSnapshot{}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  false,
			RawSummary: sanitizeRaw("invalid positions: "+parseErr.Error(), a.apiKey),
		}
	}
	return snap, nil
}

func formatYuanCents(cents int64) string {
	if cents < 0 {
		return "-" + formatYuanCents(-cents)
	}
	whole := cents / 100
	frac := cents % 100
	if frac == 0 {
		return strconv.FormatInt(whole, 10)
	}
	if frac%10 == 0 {
		return strconv.FormatInt(whole, 10) + "." + strconv.FormatInt(frac/10, 10)
	}
	return fmt.Sprintf("%d.%02d", whole, frac)
}

var ordersPayload = []byte(`{"fltOrderDrt":0,"fltOrderStatus":0}`)

func validateTimeRange(from, to *time.Time) *broker.BrokerError {
	if (from == nil) != (to == nil) {
		return &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "only one of From/To set"}
	}
	if from != nil {
		fd := from.In(beijingLocation).Format("2006-01-02")
		td := to.In(beijingLocation).Format("2006-01-02")
		if fd > td {
			return &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "From must not be after To"}
		}
	}
	return nil
}

func validateOrderQuery(q broker.OrderQuery) (symbolFilter broker.Symbol, refSymbol broker.Symbol, err error) {
	if rErr := validateTimeRange(q.From, q.To); rErr != nil {
		return "", "", rErr
	}
	if q.Symbol != "" {
		_, canonical, ok := parseSymbol(q.Symbol)
		if !ok {
			return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Symbol filter"}
		}
		symbolFilter = canonical
	}
	if q.Ref != nil {
		if strings.TrimSpace(q.Ref.ID) == "" {
			return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "Ref.ID required"}
		}
		if q.Ref.Symbol != "" {
			_, canonical, ok := parseSymbol(q.Ref.Symbol)
			if !ok {
				return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Ref.Symbol"}
			}
			refSymbol = canonical
		}
	}
	return symbolFilter, refSymbol, nil
}

func validateTradeQuery(q broker.TradeQuery) (symbolFilter broker.Symbol, refSymbol broker.Symbol, err error) {
	if rErr := validateTimeRange(q.From, q.To); rErr != nil {
		return "", "", rErr
	}
	if q.Symbol != "" {
		_, canonical, ok := parseSymbol(q.Symbol)
		if !ok {
			return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Symbol filter"}
		}
		symbolFilter = canonical
	}
	if q.Ref != nil {
		if strings.TrimSpace(q.Ref.ID) == "" {
			return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "Ref.ID required"}
		}
		if q.Ref.Symbol != "" {
			_, canonical, ok := parseSymbol(q.Ref.Symbol)
			if !ok {
				return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Ref.Symbol"}
			}
			refSymbol = canonical
		}
	}
	return symbolFilter, refSymbol, nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

func beijingTimeParts(t time.Time) (string, string) {
	bt := t.In(beijingLocation)
	return bt.Format("20060102"), bt.Format("150405")
}

func orderInRange(orderTime, from, to time.Time) bool {
	date, clock := beijingTimeParts(orderTime)
	stamp := date + clock
	fromDate, fromClock := beijingTimeParts(from)
	start := fromDate + fromClock
	toBT := to.In(beijingLocation)
	end := toBT.Format("20060102") + toBT.Format("150405")
	if toBT.Hour() == 0 && toBT.Minute() == 0 && toBT.Second() == 0 && toBT.Nanosecond() == 0 {
		end = toBT.Format("20060102") + "235959"
	}
	return stamp >= start && stamp <= end
}

func mapOrder(o Order) (broker.RemoteOrder, bool) {
	sym, ok := mapSecCode(string(o.SecCode))
	if !ok {
		return broker.RemoteOrder{}, false
	}
	side := broker.SideBuy
	if int64(o.Drt) == 2 {
		side = broker.SideSell
	}
	rawStatus := int64(o.Status)
	var status broker.OrderStatus
	switch rawStatus {
	case 3, 5, 6:
		status = broker.StatusPartiallyFilled
	case 4:
		status = broker.StatusFilled
	case 7, 8:
		status = broker.StatusCanceled
	case 9:
		status = broker.StatusRejected
	default:
		status = broker.StatusSubmitted
	}
	count := int64(o.Count)
	if count < 0 {
		count = 0
	}
	filled := int64(o.TradeCount)
	if filled < 0 {
		filled = 0
	}
	reason := ""
	if status == broker.StatusRejected {
		reason = "废单"
	}
	var limit *broker.PriceCents
	var limitMicros *broker.PriceMicros
	if price := int64(o.Price); price > 0 {
		if cents, err := scaledPriceToCents(price, int64(o.PriceDec)); err == nil && cents > 0 {
			v := broker.PriceCents(cents)
			limit = &v
		}
		if micros, err := scaledPriceToMicros(price, int64(o.PriceDec)); err == nil && micros > 0 {
			m := broker.PriceMicros(micros)
			limitMicros = &m
		}
	}
	var avg *broker.PriceCents
	var avgMicros *broker.PriceMicros
	if filled > 0 {
		effective := int64(o.TradePrice)
		if effective <= 0 {
			effective = int64(o.Price)
		}
		if effective > 0 {
			if cents, err := scaledPriceToCents(effective, int64(o.PriceDec)); err == nil && cents > 0 {
				v := broker.PriceCents(cents)
				avg = &v
			}
			if micros, err := scaledPriceToMicros(effective, int64(o.PriceDec)); err == nil && micros > 0 {
				m := broker.PriceMicros(micros)
				avgMicros = &m
			}
		}
	}
	orderTime := time.Unix(int64(o.Time), 0).In(beijingLocation)
	return broker.RemoteOrder{
		Ref:              broker.OrderRef{ID: strings.TrimSpace(string(o.ID)), Symbol: sym},
		Symbol:           sym,
		Name:             strings.TrimSpace(string(o.SecName)),
		Side:             side,
		Qty:              broker.Qty(count),
		FilledQty:        broker.Qty(filled),
		LimitPriceCents:  limit,
		LimitPriceMicros: limitMicros,
		AvgPriceCents:    avg,
		AvgPriceMicros:   avgMicros,
		Status:           status,
		RawStatus:        mxStatusLabel(rawStatus),
		RejectReason:     reason,
		OrderTime:        orderTime,
		UpdatedAt:        &orderTime,
	}, true
}

func (a *Adapter) Orders(ctx context.Context, q broker.OrderQuery) (broker.OrderList, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	symbolFilter, refSymbol, qErr := validateOrderQuery(q)
	if qErr != nil {
		return broker.OrderList{Complete: false}, qErr
	}
	if a.apiKey == "" {
		return broker.OrderList{Complete: false}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	data, err := a.ordersData(ctx)
	if err != nil {
		return broker.OrderList{Complete: false}, err
	}
	complete := data.InvalidRows == 0
	today := a.client.clock.Now().In(beijingLocation).Format("2006-01-02")
	items := make([]broker.RemoteOrder, 0, len(data.Orders))
	for _, o := range data.Orders {
		ro, ok := mapOrder(o)
		if !ok {
			complete = false
			continue
		}
		if q.From != nil && q.To != nil {
			if !orderInRange(ro.OrderTime, *q.From, *q.To) {
				continue
			}
		} else if ro.OrderTime.In(beijingLocation).Format("2006-01-02") != today {
			continue
		}
		if symbolFilter != "" && ro.Symbol != symbolFilter {
			continue
		}
		if q.Ref != nil {
			if ro.Ref.ID != strings.TrimSpace(q.Ref.ID) {
				continue
			}
			if refSymbol != "" && ro.Symbol != refSymbol {
				continue
			}
		}
		if q.OpenOnly && !ro.Status.Open() {
			continue
		}
		items = append(items, ro)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].OrderTime.Equal(items[j].OrderTime) {
			return items[i].OrderTime.Before(items[j].OrderTime)
		}
		return items[i].Ref.ID < items[j].Ref.ID
	})
	limit := normalizeLimit(q.Limit)
	if len(items) > limit {
		items = items[:limit]
		complete = false
	}
	return broker.OrderList{Items: items, Complete: complete}, nil
}

func (a *Adapter) Trades(ctx context.Context, q broker.TradeQuery) (broker.TradeList, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	symbolFilter, refSymbol, qErr := validateTradeQuery(q)
	if qErr != nil {
		return broker.TradeList{Complete: false}, qErr
	}
	if a.apiKey == "" {
		return broker.TradeList{Complete: false}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	data, err := a.ordersData(ctx)
	if err != nil {
		return broker.TradeList{Complete: false}, err
	}
	complete := data.InvalidRows == 0
	hasRange := q.From != nil && q.To != nil
	items := make([]broker.RemoteFill, 0, len(data.Orders))
	for _, o := range data.Orders {
		filled := int64(o.TradeCount)
		if filled <= 0 {
			continue
		}
		sym, ok := mapSecCode(string(o.SecCode))
		if !ok {
			complete = false
			continue
		}
		id := strings.TrimSpace(string(o.ID))
		effective := int64(o.TradePrice)
		if effective <= 0 {
			effective = int64(o.Price)
		}
		if effective <= 0 {
			continue
		}
		priceCents, convErr := scaledPriceToCents(effective, int64(o.PriceDec))
		if convErr != nil || priceCents <= 0 {
			continue
		}
		tradedAt := time.Unix(int64(o.Time), 0).In(beijingLocation)
		if hasRange && !orderInRange(tradedAt, *q.From, *q.To) {
			continue
		}
		if symbolFilter != "" && sym != symbolFilter {
			continue
		}
		if q.Ref != nil {
			if id != strings.TrimSpace(q.Ref.ID) {
				continue
			}
			if refSymbol != "" && sym != refSymbol {
				continue
			}
		}
		items = append(items, broker.RemoteFill{
			Ref:        broker.OrderRef{ID: id, Symbol: sym},
			TradeID:    fmt.Sprintf("%s-%d", id, filled),
			PriceCents: broker.PriceCents(priceCents),
			Qty:        broker.Qty(filled),
			TradedAt:   tradedAt,
		})
	}
	limit := normalizeLimit(q.Limit)
	if len(items) > limit {
		items = items[:limit]
		complete = false
	}
	return broker.TradeList{Items: items, Complete: complete}, nil
}

type tradePayload struct {
	Type           string      `json:"type"`
	StockCode      string      `json:"stockCode"`
	Quantity       broker.Qty  `json:"quantity"`
	UseMarketPrice bool        `json:"useMarketPrice"`
	Price          json.Number `json:"price"`
}

func validateSubmit(req broker.OrderRequest) (side string, stockCode string, canonical broker.Symbol, err error) {
	switch req.Side {
	case broker.SideBuy:
		side = "buy"
	case broker.SideSell:
		side = "sell"
	default:
		return "", "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Side"}
	}
	if req.Qty <= 0 {
		return "", "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "Qty must be positive"}
	}
	if req.PriceCents <= 0 {
		return "", "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "PriceCents must be positive"}
	}
	code, canonical, ok := parseSymbol(req.Symbol)
	if !ok {
		return "", "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Symbol"}
	}
	return side, code, canonical, nil
}

func (a *Adapter) Submit(ctx context.Context, req broker.OrderRequest) (broker.SubmitResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	side, stockCode, canonical, vErr := validateSubmit(req)
	if vErr != nil {
		return broker.SubmitResult{}, vErr
	}
	if a.apiKey == "" {
		return broker.SubmitResult{}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	payload, marshalErr := json.Marshal(tradePayload{
		Type:           side,
		StockCode:      stockCode,
		Quantity:       req.Qty,
		UseMarketPrice: false,
		Price:          json.Number(formatYuanCents(int64(req.PriceCents))),
	})
	if marshalErr != nil {
		return broker.SubmitResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: sanitizeRaw("encode trade: "+marshalErr.Error(), a.apiKey)}
	}
	a.invalidateQuoteCache()
	env, err := post[TradeData](a.client, ctx, "trade", a.apiKey, payload, true)
	if err != nil {
		return broker.SubmitResult{}, err
	}
	a.invalidateQuoteCache()
	if !env.success() {
		msg := env.message()
		reason := strings.TrimSpace(msg)
		if reason == "" {
			reason = "妙想下单失败"
		}
		return broker.SubmitResult{
			Outcome:      broker.SubmitRejected,
			RejectReason: sanitizeRaw(reason, a.apiKey),
			RawSummary:   sanitizeRaw(envelopeSummary(env.codeValue(), msg), a.apiKey),
		}, nil
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return broker.SubmitResult{}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  true,
			RawSummary: sanitizeRaw("decode trade response: "+decErr.Error(), a.apiKey),
		}
	}
	id := strings.TrimSpace(data.ID)
	return broker.SubmitResult{
		Outcome: broker.SubmitAccepted,
		Ref:     broker.OrderRef{ID: id, Symbol: canonical},
	}, nil
}

type cancelPayload struct {
	Type      string `json:"type"`
	OrderID   string `json:"orderId"`
	StockCode string `json:"stockCode"`
}

func (a *Adapter) resolveCancelCode(ctx context.Context, orderID string, ref broker.OrderRef) (string, *broker.BrokerError) {
	if ref.Symbol != "" {
		code, _, ok := parseSymbol(ref.Symbol)
		if !ok {
			return "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Ref.Symbol"}
		}
		return code, nil
	}
	if code := strings.TrimSpace(a.orderCodes[orderID]); code != "" {
		return code, nil
	}
	if _, err := a.ordersData(ctx); err != nil {
		return "", err
	}
	code := strings.TrimSpace(a.orderCodes[orderID])
	if code == "" {
		return "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "妙想委托不存在，无法确定证券代码"}
	}
	return code, nil
}

func (a *Adapter) Cancel(ctx context.Context, ref broker.OrderRef) (broker.CancelResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	orderID := strings.TrimSpace(ref.ID)
	if orderID == "" {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "Ref.ID required"}
	}
	if a.apiKey == "" {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	stockCode, resErr := a.resolveCancelCode(ctx, orderID, ref)
	if resErr != nil {
		return broker.CancelResult{}, resErr
	}
	payload, marshalErr := json.Marshal(cancelPayload{Type: "order", OrderID: orderID, StockCode: stockCode})
	if marshalErr != nil {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: sanitizeRaw("encode cancel: "+marshalErr.Error(), a.apiKey)}
	}
	a.invalidateQuoteCache()
	env, err := post[CancelData](a.client, ctx, "cancel", a.apiKey, payload, true)
	if err != nil {
		return broker.CancelResult{}, err
	}
	if !env.success() {
		var cd CancelData
		if len(env.Data) > 0 {
			_ = json.Unmarshal(env.Data, &cd)
		}
		rawReason := strings.TrimSpace(string(cd.Rmsg))
		if rawReason == "" {
			rawReason = env.message()
		}
		return broker.CancelResult{
			Outcome:      broker.CancelRejected,
			RejectReason: sanitizeRaw(rawReason, a.apiKey),
			RawSummary:   sanitizeRaw(envelopeSummary(env.codeValue(), env.message()), a.apiKey),
		}, nil
	}
	return broker.CancelResult{Outcome: broker.CancelSubmitted}, nil
}
