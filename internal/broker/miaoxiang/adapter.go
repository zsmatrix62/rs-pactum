package miaoxiang

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

var _ broker.Broker = (*Adapter)(nil)

var beijingLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

type Adapter struct {
	client *client
	apiKey string
}

func NewAdapter(cfg Config) *Adapter {
	return &Adapter{client: newClient(cfg)}
}

func (a *Adapter) Kind() broker.BrokerKind { return broker.KindMiaoxiang }

func (a *Adapter) Capabilities() broker.Capabilities {
	return broker.Capabilities{
		HasSession:           false,
		OddLotSellAllowed:    false,
		CancelIsAsync:        true,
		OrderReportsComplete: false,
	}
}

func (a *Adapter) SessionState() broker.SessionState {
	if a.apiKey != "" {
		return broker.SessionState{Status: broker.SessionOnline}
	}
	return broker.SessionState{Status: broker.SessionOffline}
}

func mapSecCode(secCode string) (broker.Symbol, bool) {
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

func (a *Adapter) Login(ctx context.Context, req broker.LoginRequest) (broker.SessionState, error) {
	key := strings.TrimSpace(req.Credential.APIKey)
	if key == "" {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrInvalidInput,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    errMissingKey.Error(),
		}
	}
	env, err := post[PositionsData](a.client, ctx, "positions", key, positionsPayload, false)
	if err != nil {
		return a.SessionState(), addLoginAttempt(err)
	}
	if !env.success() {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrBrokerAPI,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw(envelopeSummary(env.codeValue(), env.message()), key),
		}
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrDecode,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw("decode positions: "+decErr.Error(), key),
		}
	}
	if _, err := a.snapshotFromData(data); err != nil {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrDecode,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw("invalid positions: "+err.Error(), key),
		}
	}
	a.apiKey = key
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func (a *Adapter) Renew(ctx context.Context, req broker.RenewRequest) (broker.SessionState, error) {
	key := a.apiKey
	if key == "" {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrAuthFailed,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    errMissingKey.Error(),
		}
	}
	env, err := post[PositionsData](a.client, ctx, "positions", key, positionsPayload, false)
	if err != nil {
		if err.Kind == broker.ErrAuthFailed {
			a.apiKey = ""
		}
		return a.SessionState(), addLoginAttempt(err)
	}
	if !env.success() {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrBrokerAPI,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw(envelopeSummary(env.codeValue(), env.message()), key),
		}
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrDecode,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw("decode positions: "+decErr.Error(), key),
		}
	}
	if _, err := a.snapshotFromData(data); err != nil {
		return a.SessionState(), &broker.BrokerError{
			Kind:          broker.ErrDecode,
			MaybeSent:     false,
			LoginAttempts: 1,
			RawSummary:    sanitizeRaw("invalid positions: "+err.Error(), key),
		}
	}
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func (a *Adapter) snapshotFromData(data *PositionsData) (broker.AccountSnapshot, error) {
	if data == nil {
		return broker.AccountSnapshot{}, errors.New("nil positions data")
	}
	cash, err := data.AvailBalance.Cents()
	if err != nil {
		return broker.AccountSnapshot{}, fmt.Errorf("availBalance: %w", err)
	}
	if cash < 0 {
		return broker.AccountSnapshot{}, errors.New("negative availBalance")
	}
	if data.PosList == nil {
		return broker.AccountSnapshot{}, errors.New("missing posList")
	}
	positions := make([]broker.Position, 0, len(data.PosList))
	seen := make(map[broker.Symbol]struct{}, len(data.PosList))
	for _, p := range data.PosList {
		sym, ok := mapSecCode(string(p.SecCode))
		if !ok {
			return broker.AccountSnapshot{}, fmt.Errorf("invalid secCode %q", string(p.SecCode))
		}
		if p.Count == nil || p.AvailCount == nil {
			return broker.AccountSnapshot{}, errors.New("missing count or availCount")
		}
		total := int64(*p.Count)
		avail := int64(*p.AvailCount)
		if total < 0 || avail < 0 {
			return broker.AccountSnapshot{}, errors.New("negative position quantity")
		}
		if _, dup := seen[sym]; dup {
			return broker.AccountSnapshot{}, fmt.Errorf("duplicate position %s", sym)
		}
		seen[sym] = struct{}{}
		sellable := avail
		if sellable > total {
			sellable = total
		}
		if sellable < 0 {
			sellable = 0
		}
		positions = append(positions, broker.Position{
			Symbol:      sym,
			TotalQty:    broker.Qty(total),
			SellableQty: broker.Qty(sellable),
		})
	}
	return broker.AccountSnapshot{
		CashCents:  cash,
		Positions:  positions,
		ObservedAt: a.client.clock.Now(),
	}, nil
}

func (a *Adapter) Snapshot(ctx context.Context) (broker.AccountSnapshot, error) {
	if a.apiKey == "" {
		return broker.AccountSnapshot{}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	env, err := post[PositionsData](a.client, ctx, "positions", a.apiKey, positionsPayload, false)
	if err != nil {
		return broker.AccountSnapshot{}, err
	}
	if !env.success() {
		return broker.AccountSnapshot{}, &broker.BrokerError{
			Kind:       broker.ErrBrokerAPI,
			MaybeSent:  false,
			RawSummary: sanitizeRaw(envelopeSummary(env.codeValue(), env.message()), a.apiKey),
		}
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

func validateOrderQuery(q broker.OrderQuery) (symbolFilter broker.Symbol, refSymbol broker.Symbol, err error) {
	if (q.From == nil) != (q.To == nil) {
		return "", "", &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "only one of From/To set"}
	}
	if q.From != nil && q.To != nil {
		return "", "", &broker.BrokerError{Kind: broker.ErrUnsupported, MaybeSent: false, RawSummary: "historical order range unsupported"}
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

func mapOrder(o Order) (broker.RemoteOrder, bool) {
	sym, ok := mapSecCode(string(o.SecCode))
	if !ok {
		return broker.RemoteOrder{}, false
	}
	var side broker.Side
	switch int64(o.Drt) {
	case 1:
		side = broker.SideBuy
	case 2:
		side = broker.SideSell
	default:
		return broker.RemoteOrder{}, false
	}
	rawStatus := int64(o.Status)
	count := int64(o.Count)
	filled := int64(o.TradeCount)
	if filled > count {
		return broker.RemoteOrder{}, false
	}
	var status broker.OrderStatus
	switch rawStatus {
	case 1, 2:
		status = broker.StatusSubmitted
	case 6:
		if filled == 0 {
			status = broker.StatusSubmitted
		} else {
			status = broker.StatusPartiallyFilled
		}
	case 3, 5:
		if filled == 0 {
			status = broker.StatusSubmitted
		} else {
			status = broker.StatusPartiallyFilled
		}
	case 4:
		if filled < count {
			return broker.RemoteOrder{}, false
		}
		status = broker.StatusFilled
	case 7, 8:
		status = broker.StatusCanceled
	case 9:
		status = broker.StatusRejected
	case 10:
		switch {
		case filled == count:
			status = broker.StatusFilled
		case filled > 0:
			status = broker.StatusPartiallyFilled
		default:
			status = broker.StatusSubmitted
		}
	default:
		status = broker.StatusUnknown
	}
	reason := ""
	if status == broker.StatusRejected {
		reason = "废单"
	}
	var avg *broker.PriceCents
	if filled > 0 && int64(o.TradePrice) > 0 && o.AvgPriceCents != nil {
		v := *o.AvgPriceCents
		avg = &v
	}
	var limit *broker.PriceCents
	if int64(o.Price) < 0 {
		return broker.RemoteOrder{}, false
	}
	if int64(o.Price) > 0 {
		cents, err := scaledPriceToCents(int64(o.Price), int64(o.PriceDec))
		if err != nil || cents <= 0 {
			return broker.RemoteOrder{}, false
		}
		v := broker.PriceCents(cents)
		limit = &v
	}
	return broker.RemoteOrder{
		Ref:             broker.OrderRef{ID: strings.TrimSpace(string(o.ID)), Symbol: sym},
		Symbol:          sym,
		Side:            side,
		Qty:             broker.Qty(count),
		FilledQty:       broker.Qty(filled),
		LimitPriceCents: limit,
		AvgPriceCents:   avg,
		Status:          status,
		RawStatus:       strconv.FormatInt(rawStatus, 10),
		RejectReason:    reason,
		OrderTime:       time.Unix(int64(o.Time), 0).In(beijingLocation),
	}, true
}

func (a *Adapter) Orders(ctx context.Context, q broker.OrderQuery) (broker.OrderList, error) {
	symbolFilter, refSymbol, qErr := validateOrderQuery(q)
	if qErr != nil {
		return broker.OrderList{Complete: false}, qErr
	}
	if a.apiKey == "" {
		return broker.OrderList{Complete: false}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	env, err := post[OrdersData](a.client, ctx, "orders", a.apiKey, ordersPayload, false)
	if err != nil {
		return broker.OrderList{Complete: false}, err
	}
	if !env.success() {
		return broker.OrderList{Complete: false}, &broker.BrokerError{
			Kind:       broker.ErrBrokerAPI,
			MaybeSent:  false,
			RawSummary: sanitizeRaw(envelopeSummary(env.codeValue(), env.message()), a.apiKey),
		}
	}
	data, decErr := env.decodeData()
	if decErr != nil {
		return broker.OrderList{Complete: false}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  false,
			RawSummary: sanitizeRaw("decode orders: "+decErr.Error(), a.apiKey),
		}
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
		if q.From == nil && q.To == nil {
			if ro.OrderTime.In(beijingLocation).Format("2006-01-02") != today {
				continue
			}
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
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	if len(items) > limit {
		items = items[:limit]
		complete = false
	}
	return broker.OrderList{Items: items, Complete: complete}, nil
}

func (a *Adapter) Trades(ctx context.Context, q broker.TradeQuery) (broker.TradeList, error) {
	return broker.TradeList{Complete: false}, &broker.BrokerError{Kind: broker.ErrUnsupported, MaybeSent: false, RawSummary: "trades unsupported"}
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
	env, err := post[TradeData](a.client, ctx, "trade", a.apiKey, payload, true)
	if err != nil {
		return broker.SubmitResult{}, err
	}
	if !env.success() {
		msg := env.message()
		reason := sanitizeRaw(msg, a.apiKey)
		summary := sanitizeRaw(envelopeSummary(env.codeValue(), msg), a.apiKey)
		if reason == "" {
			reason = summary
		}
		return broker.SubmitResult{
			Outcome:      broker.SubmitRejected,
			RejectReason: reason,
			RawSummary:   summary,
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
	if id == "" {
		return broker.SubmitResult{}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  true,
			RawSummary: "trade response missing order id",
		}
	}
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

func (a *Adapter) Cancel(ctx context.Context, ref broker.OrderRef) (broker.CancelResult, error) {
	orderID := strings.TrimSpace(ref.ID)
	if orderID == "" {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "Ref.ID required"}
	}
	stockCode, _, ok := parseSymbol(ref.Symbol)
	if !ok {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: "invalid Ref.Symbol"}
	}
	if a.apiKey == "" {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: errMissingKey.Error()}
	}
	payload, marshalErr := json.Marshal(cancelPayload{Type: "order", OrderID: orderID, StockCode: stockCode})
	if marshalErr != nil {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: sanitizeRaw("encode cancel: "+marshalErr.Error(), a.apiKey)}
	}
	env, err := post[CancelData](a.client, ctx, "cancel", a.apiKey, payload, true)
	if err != nil {
		return broker.CancelResult{}, err
	}
	if !env.success() {
		msg := env.message()
		rmsg := ""
		if len(env.Data) > 0 && !strings.EqualFold(strings.TrimSpace(string(env.Data)), "null") {
			var cd CancelData
			if decErr := json.Unmarshal(env.Data, &cd); decErr == nil {
				rmsg = string(cd.Rmsg)
			}
		}
		rawReason := strings.TrimSpace(rmsg)
		if rawReason == "" {
			rawReason = strings.TrimSpace(msg)
		}
		summary := sanitizeRaw(envelopeSummary(env.codeValue(), msg), a.apiKey)
		reason := sanitizeRaw(rawReason, a.apiKey)
		if reason == "" {
			reason = summary
		}
		return broker.CancelResult{
			Outcome:      broker.CancelRejected,
			RejectReason: reason,
			RawSummary:   summary,
		}, nil
	}
	if _, decErr := env.decodeData(); decErr != nil {
		return broker.CancelResult{}, &broker.BrokerError{
			Kind:       broker.ErrDecode,
			MaybeSent:  true,
			RawSummary: sanitizeRaw("decode cancel response: "+decErr.Error(), a.apiKey),
		}
	}
	return broker.CancelResult{Outcome: broker.CancelSubmitted}, nil
}
