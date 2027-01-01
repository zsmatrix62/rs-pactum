package emtl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

// Config configures one EMTL account adapter instance.
type Config struct {
	BaseURL            string
	HTTPClient         *http.Client
	Timeout            time.Duration
	Captcha            CaptchaSolver
	CaptchaTimeout     time.Duration
	MaxCaptchaAttempts int
	Sleep              func(context.Context, time.Duration) error
}

// ClientConfig is an alias used by the low-level Client constructor.
type ClientConfig = Config

// Adapter implements broker.Broker for an EMTL live account.
type Adapter struct {
	client *Client
	now    func() time.Time
}

var _ broker.Broker = (*Adapter)(nil)

func NewAdapter(cfg Config) *Adapter {
	client := NewClient(cfg)
	client.disableAutoRelogin = true
	return &Adapter{client: client, now: time.Now}
}

func (a *Adapter) Kind() broker.BrokerKind {
	return broker.KindEMTL
}

func (a *Adapter) Capabilities() broker.Capabilities {
	return broker.Capabilities{
		HasSession:           true,
		OddLotSellAllowed:    true,
		CancelIsAsync:        true,
		OrderReportsComplete: true,
		RichSnapshot:         true,
		OrderHistory:         true,
		TradeHistory:         true,
		Fees:                 true,
	}
}

func (a *Adapter) SessionState() broker.SessionState {
	if a.client.ValidateKey() != "" {
		return broker.SessionState{Status: broker.SessionOnline}
	}
	return broker.SessionState{Status: broker.SessionOffline}
}

func clampMaxAttempts(n int) int {
	if n <= 0 {
		return 8
	}
	if n > 8 {
		return 8
	}
	return n
}

func truncate(raw string, max int) string {
	if len(raw) <= max {
		return raw
	}
	return raw[:max]
}

func brokerErrorWithMaybe(err error, maybeSent bool) *broker.BrokerError {
	e := asError(err)
	be := &broker.BrokerError{
		Kind:          broker.ErrOther,
		MaybeSent:     maybeSent,
		LoginAttempts: e.LoginAttempts,
		RawSummary:    truncate(e.Message, 512),
	}
	switch e.Kind {
	case ErrorKindLogin, ErrorKindCaptcha:
		be.Kind = broker.ErrCaptchaFailed
		be.MaybeSent = false
	case ErrorKindCaptchaUnavailable:
		be.Kind = broker.ErrCaptchaUnavailable
		be.MaybeSent = false
	case ErrorKindSession:
		be.Kind = broker.ErrSessionExpired
		be.MaybeSent = false
	case ErrorKindAPI:
		if e.StatusCode == http.StatusTooManyRequests {
			be.Kind = broker.ErrRateLimited
			be.RetryAfter = e.RetryAfter
		} else {
			be.Kind = broker.ErrBrokerAPI
		}
	case ErrorKindTransport:
		be.Kind = broker.ErrTransport
	case ErrorKindDecode:
		be.Kind = broker.ErrDecode
	case ErrorKindInvalidInput:
		be.Kind = broker.ErrInvalidInput
		be.MaybeSent = false
	case ErrorKindCrypto:
		be.Kind = broker.ErrCrypto
		be.MaybeSent = false
	case ErrorKindUnsupported:
		be.Kind = broker.ErrUnsupported
		be.MaybeSent = false
	default:
		be.Kind = broker.ErrOther
	}
	return be
}

func brokerError(err error, maybeSent bool) *broker.BrokerError {
	return brokerErrorWithMaybe(err, maybeSent)
}

func invalidInputBroker(msg string) *broker.BrokerError {
	return &broker.BrokerError{Kind: broker.ErrInvalidInput, MaybeSent: false, RawSummary: msg}
}

func postSendMaybeSent(err error) bool {
	e := asError(err)
	switch e.Kind {
	case ErrorKindTransport, ErrorKindDecode, ErrorKindAPI, ErrorKindOther:
		return true
	default:
		return false
	}
}

func (a *Adapter) Login(ctx context.Context, req broker.LoginRequest) (broker.SessionState, error) {
	username := strings.TrimSpace(req.Credential.Username)
	password := req.Credential.Password
	offline := broker.SessionState{Status: broker.SessionOffline}
	// Drop any previous session before a new login attempt so a failure can
	// never resurrect the old validate key or stored credentials.
	a.client.clearCredentials()
	if username == "" || password == "" {
		return offline, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: "missing username or password"}
	}
	if err := ValidateUsername(username); err != nil {
		return offline, &broker.BrokerError{Kind: broker.ErrAuthFailed, MaybeSent: false, RawSummary: err.Error()}
	}
	_, err := a.client.loginWithDurationAttempts(ctx, username, password, 180, clampMaxAttempts(req.MaxAttempts))
	if err != nil {
		return offline, brokerError(err, false)
	}
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func (a *Adapter) Renew(ctx context.Context, req broker.RenewRequest) (broker.SessionState, error) {
	epoch := a.client.sessionEpoch()
	err := a.client.CheckSession(ctx)
	if err == nil {
		return a.SessionState(), nil
	}
	if !isKind(err, ErrorKindSession) {
		return a.SessionState(), brokerError(err, false)
	}
	if _, loginErr := a.client.reLoginWithAttempts(ctx, epoch, clampMaxAttempts(req.MaxAttempts)); loginErr != nil {
		return broker.SessionState{Status: broker.SessionOffline}, brokerError(loginErr, false)
	}
	return broker.SessionState{Status: broker.SessionOnline}, nil
}

func parsePositionSymbol(code, market string) (broker.Symbol, bool) {
	if len(code) != 6 || !allDigits(code) {
		return "", false
	}
	switch strings.ToUpper(strings.TrimSpace(market)) {
	case "HA", "SH":
		return broker.Symbol(code + ".SH"), true
	case "SA", "SZ":
		return broker.Symbol(code + ".SZ"), true
	case "B", "BJ":
		return broker.Symbol(code + ".BJ"), true
	}
	switch code[0] {
	case '6':
		return broker.Symbol(code + ".SH"), true
	case '0', '3':
		return broker.Symbol(code + ".SZ"), true
	case '4', '8':
		return broker.Symbol(code + ".BJ"), true
	case '9':
		if strings.HasPrefix(code, "920") {
			return broker.Symbol(code + ".BJ"), true
		}
		return broker.Symbol(code + ".SH"), true
	default:
		return "", false
	}
}

func parsePositionRow(pr PositionRow) (broker.Position, bool) {
	code := pr.Zqdm.Trim()
	symbol, ok := parsePositionSymbol(code, pr.Market.Trim())
	if !ok {
		return broker.Position{}, false
	}
	total, ok := ParseIntString(pr.Zqsl.Trim())
	if !ok {
		return broker.Position{}, false
	}
	if total < 0 {
		return broker.Position{}, false
	}
	sellable := int64(0)
	usedKysl := false
	if pr.Kysl != nil {
		s := strings.TrimSpace(string(*pr.Kysl))
		if s != "" {
			usedKysl = true
			v, ok := ParseIntString(s)
			if !ok {
				return broker.Position{}, false
			}
			sellable = v
		}
	}
	if !usedKysl {
		if pr.Sssl != nil {
			s := strings.TrimSpace(string(*pr.Sssl))
			if s != "" {
				v, ok := ParseIntString(s)
				if !ok {
					return broker.Position{}, false
				}
				sellable = v
			}
		}
	}
	if sellable < 0 {
		sellable = 0
	}
	if sellable > total {
		sellable = total
	}
	pos := broker.Position{
		Symbol:           symbol,
		Name:             pr.Zqmc.Trim(),
		TotalQty:         broker.Qty(total),
		SellableQty:      broker.Qty(sellable),
		MarketValueCents: optionalCents(pr.Zxsz.Trim()),
		LastPriceMicros:  optionalMicros(pr.Zxjg.Trim()),
		PositionPnLCents: optionalCents(pr.Ckyk.Trim()),
		TodayPnLCents:    optionalCents(pr.Dryk.Trim()),
	}
	costRaw := pr.Cbjg.Trim()
	if costRaw == "" {
		costRaw = pr.Ckcbj.Trim()
	}
	pos.CostPriceMicros = optionalMicros(costRaw)
	return pos, true
}

func (a *Adapter) Snapshot(ctx context.Context) (broker.AccountSnapshot, error) {
	resp, err := a.client.QueryAssetAndPosition(ctx)
	if err != nil {
		return broker.AccountSnapshot{}, brokerError(err, false)
	}
	if resp.Count != nil && resp.Count.Valid && resp.Count.Value > int64(len(resp.Data)) {
		return broker.AccountSnapshot{}, brokerError(decodeError("asset response Count exceeds Data length"), false)
	}
	if len(resp.Data) == 0 {
		return broker.AccountSnapshot{}, brokerError(decodeError("asset response missing Data[0]"), false)
	}
	var asset AssetRow
	if err := json.Unmarshal(resp.Data[0], &asset); err != nil {
		return broker.AccountSnapshot{}, brokerError(decodeError("invalid asset row: "+err.Error()), false)
	}
	cash, ok := ParseDecimalCents(asset.Kyzj.Trim())
	if !ok {
		return broker.AccountSnapshot{}, brokerError(decodeError("asset row missing or invalid Kyzj"), false)
	}
	if cash < 0 {
		return broker.AccountSnapshot{}, brokerError(decodeError("negative available cash Kyzj"), false)
	}
	positions := make([]broker.Position, 0, len(asset.Positions))
	var floatingSum int64
	floatingComplete := len(asset.Positions) > 0
	var marketSum int64
	marketComplete := len(asset.Positions) > 0
	for _, raw := range asset.Positions {
		var pr PositionRow
		if err := json.Unmarshal(raw, &pr); err != nil {
			return broker.AccountSnapshot{}, brokerError(decodeError("invalid position row: "+err.Error()), false)
		}
		pos, ok := parsePositionRow(pr)
		if !ok {
			return broker.AccountSnapshot{}, brokerError(decodeError("invalid or incomplete position row"), false)
		}
		if pos.PositionPnLCents != nil {
			floatingSum += *pos.PositionPnLCents
		} else {
			floatingComplete = false
		}
		if pos.MarketValueCents != nil {
			marketSum += *pos.MarketValueCents
		} else {
			marketComplete = false
		}
		positions = append(positions, pos)
	}
	totalAssets := optionalCents(asset.RMBZzc.Trim())
	if totalAssets == nil {
		totalAssets = optionalCents(asset.Zzc.Trim())
	}
	marketValue := optionalCents(asset.TotalSecMkval.Trim())
	if marketValue == nil && marketComplete {
		v := marketSum
		marketValue = &v
	}
	todayPnL := optionalCents(asset.Dryk.Trim())
	var floatingPnL *int64
	if floatingComplete {
		v := floatingSum
		floatingPnL = &v
	} else if v := optionalCents(asset.Ljyk.Trim()); v != nil {
		floatingPnL = v
	}
	return broker.AccountSnapshot{
		CashCents:        cash,
		TotalAssetsCents: totalAssets,
		MarketValueCents: marketValue,
		TodayPnLCents:    todayPnL,
		FloatingPnLCents: floatingPnL,
		Positions:        positions,
		ObservedAt:       a.now(),
	}, nil
}

// historyQueryMaxRows is the upstream per-request row cap for history endpoints.
const historyQueryMaxRows = 999

// maxHistoryRequests bounds recursive range splitting so a misbehaving upstream
// cannot exceed the route timeout.
const maxHistoryRequests = 48

func splitHistoryRange(startRaw, endRaw string) (historyWindow, historyWindow, bool) {
	start, ok1 := parseYMD(startRaw)
	end, ok2 := parseYMD(endRaw)
	if !ok1 || !ok2 || ymdCompare(start, end) >= 0 {
		return historyWindow{}, historyWindow{}, false
	}
	st := time.Date(start.y, time.Month(start.m), start.d, 0, 0, 0, 0, time.UTC)
	en := time.Date(end.y, time.Month(end.m), end.d, 0, 0, 0, 0, time.UTC)
	days := int(en.Sub(st)/(24*time.Hour)) + 1
	if days < 2 {
		return historyWindow{}, historyWindow{}, false
	}
	half := days / 2
	mid := st.AddDate(0, 0, half-1)
	older := historyWindow{start: startRaw, end: formatYMD(ymd{y: mid.Year(), m: int(mid.Month()), d: mid.Day()})}
	after := mid.AddDate(0, 0, 1)
	newer := historyWindow{start: formatYMD(ymd{y: after.Year(), m: int(after.Month()), d: after.Day()}), end: endRaw}
	return newer, older, true
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	if limit > 10000 {
		return 10000
	}
	return limit
}

func mapOrderStatus(raw string) broker.OrderStatus {
	switch raw {
	case "已成", "已成交", "全部成交":
		return broker.StatusFilled
	case "部成", "部分成交":
		return broker.StatusPartiallyFilled
	case "已撤", "已撤销":
		return broker.StatusCanceled
	case "废单", "已废单", "拒单", "已拒绝":
		return broker.StatusRejected
	case "已报", "已提交":
		return broker.StatusSubmitted
	default:
		return broker.StatusUnknown
	}
}

func deriveSymbol(code, market string) (broker.Symbol, bool) {
	if len(code) != 6 || !allDigits(code) {
		return "", false
	}
	switch strings.ToUpper(strings.TrimSpace(market)) {
	case "HA", "SH":
		return broker.Symbol(code + ".SH"), true
	case "SA", "SZ":
		return broker.Symbol(code + ".SZ"), true
	case "B", "BJ":
		return broker.Symbol(code + ".BJ"), true
	}
	switch code[0] {
	case '6':
		return broker.Symbol(code + ".SH"), true
	case '0', '3':
		return broker.Symbol(code + ".SZ"), true
	case '4', '8':
		return broker.Symbol(code + ".BJ"), true
	case '9':
		if strings.HasPrefix(code, "920") {
			return broker.Symbol(code + ".BJ"), true
		}
		return broker.Symbol(code + ".SH"), true
	default:
		return "", false
	}
}

func sideFromRaw(raw string) (broker.Side, bool) {
	r := strings.ToUpper(strings.TrimSpace(raw))
	switch r {
	case "B":
		return broker.SideBuy, true
	case "S":
		return broker.SideSell, true
	}
	if len(r) <= 2 {
		if strings.HasSuffix(r, "B") {
			return broker.SideBuy, true
		}
		if strings.HasSuffix(r, "S") {
			return broker.SideSell, true
		}
	}
	return "", false
}

func sideFromDesc(desc string) (broker.Side, bool) {
	if strings.Contains(desc, "买") {
		return broker.SideBuy, true
	}
	if strings.Contains(desc, "卖") {
		return broker.SideSell, true
	}
	return "", false
}

func parseSide(row OrderRow) (broker.Side, bool) {
	for _, raw := range []string{string(row.MmlbBS), string(row.Mmlb)} {
		if side, ok := sideFromRaw(raw); ok {
			return side, true
		}
	}
	if side, ok := sideFromDesc(row.Mmsm.Trim()); ok {
		return side, true
	}
	return "", false
}

func parseTradeSide(row TradeRow) (broker.Side, bool) {
	for _, raw := range []string{string(row.MmlbBS), string(row.Mmlb)} {
		if side, ok := sideFromRaw(raw); ok {
			return side, true
		}
	}
	if side, ok := sideFromDesc(row.Mmsm.Trim()); ok {
		return side, true
	}
	return "", false
}

func optionalCents(raw string) *int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	v, ok := ParseDecimalCents(s)
	if !ok {
		return nil
	}
	return &v
}

func optionalMicros(raw string) *broker.PriceMicros {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	v, ok := ParseDecimalMicros(s)
	if !ok {
		return nil
	}
	p := broker.PriceMicros(v)
	return &p
}

func remoteOrderFromRow(row OrderRow) (broker.RemoteOrder, bool) {
	orderNo := row.Wtbh.Trim()
	if orderNo == "" {
		return broker.RemoteOrder{}, false
	}
	orderDate, ok := NormalizeDate(row.Wtrq.Trim())
	if !ok {
		return broker.RemoteOrder{}, false
	}
	qty, ok := ParseIntString(row.Wtsl.Trim())
	if !ok || qty <= 0 {
		return broker.RemoteOrder{}, false
	}
	filled := int64(0)
	if raw := row.Cjsl.Trim(); raw != "" {
		v, ok := ParseIntString(raw)
		if !ok || v < 0 || v > qty {
			return broker.RemoteOrder{}, false
		}
		filled = v
	}
	side, ok := parseSide(row)
	if !ok {
		// Non-trading broker records (e.g. designated-trading orders) have no
		// buy/sell side; keep them visible with side=other.
		side = broker.SideOther
	}
	code := row.Zqdm.Trim()
	if code == "" {
		return broker.RemoteOrder{}, false
	}
	symbol, ok := deriveSymbol(code, row.Market.Trim())
	if !ok {
		return broker.RemoteOrder{}, false
	}
	clock := row.Wtsj.Trim()
	if clock == "" {
		clock = row.Wtsj2.Trim()
	}
	if clock == "" {
		return broker.RemoteOrder{}, false
	}
	orderTime, ok := parseMarketTime(orderDate, clock)
	if !ok {
		return broker.RemoteOrder{}, false
	}
	rawStatus := row.Wtzt.Trim()
	status := mapOrderStatus(rawStatus)
	rejectReason := ""
	if status == broker.StatusRejected {
		rejectReason = row.Bzxx.Trim()
		if rejectReason == "" {
			rejectReason = rawStatus
		}
	}
	var avgPrice *broker.PriceCents
	var avgMicros *broker.PriceMicros
	if raw := row.Cjjg.Trim(); raw != "" {
		cents, ok := ParseDecimalCents(raw)
		if !ok {
			return broker.RemoteOrder{}, false
		}
		if cents > 0 {
			v := broker.PriceCents(cents)
			avgPrice = &v
			if micros, ok := ParseDecimalMicros(raw); ok && micros > 0 {
				m := broker.PriceMicros(micros)
				avgMicros = &m
			}
		}
	}
	var limitPrice *broker.PriceCents
	var limitMicros *broker.PriceMicros
	if raw := row.Wtjg.Trim(); raw != "" {
		cents, ok := ParseDecimalCents(raw)
		if !ok {
			return broker.RemoteOrder{}, false
		}
		if cents > 0 {
			v := broker.PriceCents(cents)
			limitPrice = &v
			if micros, ok := ParseDecimalMicros(raw); ok && micros > 0 {
				m := broker.PriceMicros(micros)
				limitMicros = &m
			}
		}
	}
	updatedAt := orderTime
	if raw := row.Wtsj2.Trim(); raw != "" && raw != clock {
		if t, ok := parseMarketTime(orderDate, raw); ok && t.After(updatedAt) {
			updatedAt = t
		}
	}
	return broker.RemoteOrder{
		Ref: broker.OrderRef{
			ID:      orderDate + "_" + orderNo,
			ShortID: orderNo,
			Date:    orderDate,
			Symbol:  symbol,
		},
		Symbol:           symbol,
		Name:             row.Zqmc.Trim(),
		Side:             side,
		Qty:              broker.Qty(qty),
		FilledQty:        broker.Qty(filled),
		LimitPriceCents:  limitPrice,
		LimitPriceMicros: limitMicros,
		AvgPriceCents:    avgPrice,
		AvgPriceMicros:   avgMicros,
		Status:           status,
		RawStatus:        rawStatus,
		RejectReason:     rejectReason,
		OrderTime:        orderTime,
		UpdatedAt:        &updatedAt,
	}, true
}

func parseTradeFees(row TradeRow) *broker.FillFees {
	commission, okC := parseOptionalFee(row.Sxf)
	stamp, okS := parseOptionalFee(row.Yhs)
	transfer, okT := parseOptionalFee(row.Ghf)
	if !okC || !okS || !okT {
		return nil
	}
	var other *int64
	otherRawPresent := false
	var otherSum int64
	otherFields := []StringLike{row.Jygf, row.Zgf, row.Jsf, row.Qsf, row.Qtfy}
	if strings.TrimSpace(string(row.Qtfy)) == "" {
		otherFields[4] = row.Qtf
	}
	for _, f := range otherFields {
		raw := strings.TrimSpace(string(f))
		if raw == "" {
			continue
		}
		v, ok := ParseDecimalCents(raw)
		if !ok {
			return nil
		}
		otherRawPresent = true
		otherSum += v
	}
	if otherRawPresent {
		other = &otherSum
	}
	if commission == nil && stamp == nil && transfer == nil && other == nil {
		return nil
	}
	fees := &broker.FillFees{CommissionCents: commission, StampTaxCents: stamp, TransferFeeCents: transfer, OtherFeeCents: other}
	if commission != nil && stamp != nil && transfer != nil && other != nil {
		total := *commission + *stamp + *transfer + *other
		fees.TotalCents = &total
	}
	return fees
}

func parseOptionalFee(v StringLike) (*int64, bool) {
	raw := strings.TrimSpace(string(v))
	if raw == "" {
		return nil, true
	}
	parsed, ok := ParseDecimalCents(raw)
	if !ok {
		return nil, false
	}
	return &parsed, true
}

func remoteFillFromRow(row TradeRow) (broker.RemoteFill, bool) {
	wtbh := row.Wtbh.Trim()
	if wtbh == "" {
		return broker.RemoteFill{}, false
	}
	cjbh := row.Cjbh.Trim()
	tradeDate, ok := NormalizeDate(row.Cjrq.Trim())
	if !ok {
		return broker.RemoteFill{}, false
	}
	orderDate, ok := NormalizeDate(row.Wtrq.Trim())
	if !ok {
		// History trades omit Wtrq; A-share orders execute on their trade date.
		orderDate = tradeDate
	}
	clock := row.Cjsj.Trim()
	if clock == "" {
		clock = row.Cjsj2.Trim()
	}
	if clock == "" {
		return broker.RemoteFill{}, false
	}
	tradedAt, ok := parseMarketTime(tradeDate, clock)
	if !ok {
		return broker.RemoteFill{}, false
	}
	priceRaw := row.Cjjg.Trim()
	if priceRaw == "" {
		priceRaw = row.Wtjg.Trim()
	}
	price, ok := ParseDecimalCents(priceRaw)
	if !ok || price <= 0 {
		return broker.RemoteFill{}, false
	}
	priceMicros, ok := ParseDecimalMicros(priceRaw)
	if !ok || priceMicros <= 0 {
		return broker.RemoteFill{}, false
	}
	qtyRaw := row.Cjsl.Trim()
	if qtyRaw == "" {
		return broker.RemoteFill{}, false
	}
	qty, ok := ParseIntString(qtyRaw)
	if !ok || qty <= 0 {
		return broker.RemoteFill{}, false
	}
	code := row.Zqdm.Trim()
	if code == "" {
		return broker.RemoteFill{}, false
	}
	symbol, ok := deriveSymbol(code, row.Market.Trim())
	if !ok {
		return broker.RemoteFill{}, false
	}
	tradeID := cjbh
	if tradeID == "" {
		if xh := row.Cjxh.Trim(); xh != "" {
			tradeID = "~" + orderDate + "_" + wtbh + "_" + xh
		} else {
			tradeID = fmt.Sprintf("~%s_%s_%s_%s_%s", orderDate, wtbh, clock, qtyRaw, priceRaw)
		}
	}
	var amount *int64
	if raw := row.Cjje.Trim(); raw != "" {
		v, ok := ParseDecimalCents(raw)
		if !ok {
			return broker.RemoteFill{}, false
		}
		amount = &v
	}
	side, ok := parseTradeSide(row)
	if !ok {
		side = broker.SideOther
	}
	return broker.RemoteFill{
		Ref: broker.OrderRef{
			ID:      orderDate + "_" + wtbh,
			ShortID: wtbh,
			Date:    orderDate,
			Symbol:  symbol,
		},
		TradeID:       tradeID,
		BrokerTradeNo: cjbh,
		Symbol:        symbol,
		Name:          row.Zqmc.Trim(),
		Side:          side,
		PriceCents:    broker.PriceCents(price),
		PriceMicros:   broker.PriceMicros(priceMicros),
		Qty:           broker.Qty(qty),
		AmountCents:   amount,
		TradedAt:      tradedAt,
		Fees:          parseTradeFees(row),
	}, true
}

func dateForRef(raw string) string {
	if normalized, ok := NormalizeDate(strings.TrimSpace(raw)); ok {
		return normalized
	}
	return strings.TrimSpace(raw)
}

func matchRefFilter(filter *broker.OrderRef, ref broker.OrderRef) bool {
	if filter == nil {
		return true
	}
	if filter.ID != "" && ref.ID != filter.ID {
		return false
	}
	if filter.Date != "" && ref.Date != dateForRef(filter.Date) {
		return false
	}
	if filter.ShortID != "" && ref.ShortID != filter.ShortID {
		return false
	}
	if filter.Symbol != "" && ref.Symbol != filter.Symbol {
		return false
	}
	return true
}

func matchOrderFilter(order broker.RemoteOrder, q broker.OrderQuery) bool {
	if q.Symbol != "" && order.Symbol != q.Symbol {
		return false
	}
	if q.OpenOnly && !order.Status.Open() {
		return false
	}
	return matchRefFilter(q.Ref, order.Ref)
}

func matchTradeFilter(fill broker.RemoteFill, q broker.TradeQuery) bool {
	if q.Symbol != "" && fill.Ref.Symbol != q.Symbol {
		return false
	}
	return matchRefFilter(q.Ref, fill.Ref)
}

func (a *Adapter) Orders(ctx context.Context, q broker.OrderQuery) (broker.OrderList, error) {
	limit := normalizeLimit(q.Limit)
	if q.From != nil || q.To != nil {
		if q.From == nil || q.To == nil {
			return broker.OrderList{}, invalidInputBroker("历史查询需要同时提供 From 和 To")
		}
		start := BeijingDate(*q.From).Format("2006-01-02")
		end := BeijingDate(*q.To).Format("2006-01-02")
		if start > end {
			return broker.OrderList{}, invalidInputBroker("起始日期不能晚于结束日期")
		}
		windows, err := historyWindows(start, end)
		if err != nil {
			return broker.OrderList{}, brokerError(err, false)
		}
		return a.queryHistoryOrders(ctx, q, limit, windows)
	}
	resp, err := a.client.QueryOrders(ctx)
	if err != nil {
		return broker.OrderList{}, brokerError(err, false)
	}
	if !resp.DataPresent {
		return broker.OrderList{}, brokerError(decodeError("orders response missing Data"), false)
	}
	rawCount := len(resp.Data)
	complete := true
	if resp.Count != nil && resp.Count.Valid && resp.Count.Value > int64(rawCount) {
		complete = false
	}
	if rawCount >= 100 || rawCount >= limit {
		complete = false
	}
	items := make([]broker.RemoteOrder, 0, rawCount)
	seen := make(map[string]struct{}, rawCount)
	for _, raw := range resp.Data {
		var row OrderRow
		if err := json.Unmarshal(raw, &row); err != nil {
			complete = false
			continue
		}
		order, ok := remoteOrderFromRow(row)
		if !ok {
			complete = false
			continue
		}
		key := order.Ref.ID
		if key == "" {
			key = order.Ref.Date + "_" + order.Ref.ShortID
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if !matchOrderFilter(order, q) {
			continue
		}
		items = append(items, order)
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return broker.OrderList{Items: items, Complete: complete}, nil
}

func (a *Adapter) queryHistoryOrders(ctx context.Context, q broker.OrderQuery, limit int, windows []historyWindow) (broker.OrderList, error) {
	items := make([]broker.RemoteOrder, 0)
	seen := make(map[string]struct{})
	complete := true
	requests := 0
	var fetch func(startRaw, endRaw string) error
	fetch = func(startRaw, endRaw string) error {
		if len(items) >= limit {
			complete = false
			return nil
		}
		if requests >= maxHistoryRequests {
			complete = false
			return nil
		}
		remaining := limit - len(items)
		want := remaining
		if want > historyQueryMaxRows {
			want = historyQueryMaxRows
		}
		requests++
		resp, err := a.client.QueryHistoryOrders(ctx, int64(want), startRaw, endRaw)
		if err != nil {
			return brokerError(err, false)
		}
		if !resp.DataPresent {
			return brokerError(decodeError("history orders response missing Data"), false)
		}
		rawCount := len(resp.Data)
		countTruncated := resp.Count != nil && resp.Count.Valid && resp.Count.Value > int64(rawCount)
		limitReached := rawCount >= want && want == remaining
		capTruncated := rawCount >= want && want < remaining
		reachedLimit := false
		for _, raw := range resp.Data {
			var row OrderRow
			if err := json.Unmarshal(raw, &row); err != nil {
				complete = false
				continue
			}
			order, ok := remoteOrderFromRow(row)
			if !ok {
				complete = false
				continue
			}
			key := order.Ref.ID
			if key == "" {
				key = order.Ref.Date + "_" + order.Ref.ShortID
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if !matchOrderFilter(order, q) {
				continue
			}
			items = append(items, order)
			if len(items) >= limit {
				complete = false
				reachedLimit = true
				break
			}
		}
		if reachedLimit {
			return nil
		}
		if countTruncated || capTruncated {
			if !limitReached {
				if newer, older, ok := splitHistoryRange(startRaw, endRaw); ok {
					if err := fetch(newer.start, newer.end); err != nil {
						return err
					}
					if len(items) >= limit {
						complete = false
						return nil
					}
					return fetch(older.start, older.end)
				}
			}
			complete = false
		} else if limitReached {
			complete = false
		}
		return nil
	}
	for _, w := range windows {
		remaining := limit - len(items)
		if remaining <= 0 {
			complete = false
			break
		}
		if err := fetch(w.start, w.end); err != nil {
			return broker.OrderList{}, err
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return broker.OrderList{Items: items, Complete: complete}, nil
}

func (a *Adapter) Trades(ctx context.Context, q broker.TradeQuery) (broker.TradeList, error) {
	limit := normalizeLimit(q.Limit)
	if q.From != nil || q.To != nil {
		if q.From == nil || q.To == nil {
			return broker.TradeList{}, invalidInputBroker("历史查询需要同时提供 From 和 To")
		}
		start := BeijingDate(*q.From).Format("2006-01-02")
		end := BeijingDate(*q.To).Format("2006-01-02")
		if start > end {
			return broker.TradeList{}, invalidInputBroker("起始日期不能晚于结束日期")
		}
		windows, err := historyWindows(start, end)
		if err != nil {
			return broker.TradeList{}, brokerError(err, false)
		}
		return a.queryHistoryTrades(ctx, q, limit, windows)
	}
	resp, err := a.client.QueryTrades(ctx)
	if err != nil {
		return broker.TradeList{}, brokerError(err, false)
	}
	if !resp.DataPresent {
		return broker.TradeList{}, &broker.BrokerError{Kind: broker.ErrDecode, MaybeSent: false, RawSummary: "trades response missing Data"}
	}
	rawCount := len(resp.Data)
	complete := true
	if resp.Count != nil && resp.Count.Valid && resp.Count.Value > int64(rawCount) {
		complete = false
	}
	if rawCount >= 100 || rawCount >= limit {
		complete = false
	}
	items := make([]broker.RemoteFill, 0, rawCount)
	seen := make(map[string]struct{}, rawCount)
	for _, raw := range resp.Data {
		var row TradeRow
		if err := json.Unmarshal(raw, &row); err != nil {
			complete = false
			continue
		}
		fill, ok := remoteFillFromRow(row)
		if !ok {
			complete = false
			continue
		}
		key := fill.Ref.ID + "|" + fill.TradeID
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if !matchTradeFilter(fill, q) {
			continue
		}
		items = append(items, fill)
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return broker.TradeList{Items: items, Complete: complete}, nil
}

func (a *Adapter) queryHistoryTrades(ctx context.Context, q broker.TradeQuery, limit int, windows []historyWindow) (broker.TradeList, error) {
	items := make([]broker.RemoteFill, 0)
	seen := make(map[string]struct{})
	complete := true
	requests := 0
	var fetch func(startRaw, endRaw string) error
	fetch = func(startRaw, endRaw string) error {
		if len(items) >= limit {
			complete = false
			return nil
		}
		if requests >= maxHistoryRequests {
			complete = false
			return nil
		}
		remaining := limit - len(items)
		want := remaining
		if want > historyQueryMaxRows {
			want = historyQueryMaxRows
		}
		requests++
		resp, err := a.client.QueryHistoryTrades(ctx, int64(want), startRaw, endRaw)
		if err != nil {
			return brokerError(err, false)
		}
		if !resp.DataPresent {
			return &broker.BrokerError{Kind: broker.ErrDecode, MaybeSent: false, RawSummary: "history trades response missing Data"}
		}
		rawCount := len(resp.Data)
		countTruncated := resp.Count != nil && resp.Count.Valid && resp.Count.Value > int64(rawCount)
		limitReached := rawCount >= want && want == remaining
		capTruncated := rawCount >= want && want < remaining
		reachedLimit := false
		for _, raw := range resp.Data {
			var row TradeRow
			if err := json.Unmarshal(raw, &row); err != nil {
				complete = false
				continue
			}
			fill, ok := remoteFillFromRow(row)
			if !ok {
				complete = false
				continue
			}
			key := fill.Ref.ID + "|" + fill.TradeID
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if !matchTradeFilter(fill, q) {
				continue
			}
			items = append(items, fill)
			if len(items) >= limit {
				complete = false
				reachedLimit = true
				break
			}
		}
		if reachedLimit {
			return nil
		}
		if countTruncated || capTruncated {
			if !limitReached {
				if newer, older, ok := splitHistoryRange(startRaw, endRaw); ok {
					if err := fetch(newer.start, newer.end); err != nil {
						return err
					}
					if len(items) >= limit {
						complete = false
						return nil
					}
					return fetch(older.start, older.end)
				}
			}
			complete = false
		} else if limitReached {
			complete = false
		}
		return nil
	}
	for _, w := range windows {
		remaining := limit - len(items)
		if remaining <= 0 {
			complete = false
			break
		}
		if err := fetch(w.start, w.end); err != nil {
			return broker.TradeList{}, err
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return broker.TradeList{Items: items, Complete: complete}, nil
}

func (a *Adapter) Submit(ctx context.Context, req broker.OrderRequest) (broker.SubmitResult, error) {
	stockCode, market, err := ParseSymbol(string(req.Symbol))
	if err != nil {
		return broker.SubmitResult{}, brokerError(err, false)
	}
	tradeType := ""
	switch req.Side {
	case broker.SideBuy:
		tradeType = "B"
	case broker.SideSell:
		tradeType = "S"
	default:
		return broker.SubmitResult{}, brokerError(invalidInputError("买卖方向不合法，只能是 buy 或 sell"), false)
	}
	if err := CheckAmount(int64(req.Qty)); err != nil {
		return broker.SubmitResult{}, brokerError(err, false)
	}
	if err := CheckPriceCents(int64(req.PriceCents)); err != nil {
		return broker.SubmitResult{}, brokerError(err, false)
	}
	priceText := PriceCentsToYuan(int64(req.PriceCents))
	outcome, err := a.client.createOrderOutcomePrice(ctx, stockCode, tradeType, market, priceText, int64(req.Qty))
	if err != nil {
		return broker.SubmitResult{}, brokerErrorWithMaybe(err, postSendMaybeSent(err))
	}
	if !outcome.Success {
		return broker.SubmitResult{
			Outcome:      broker.SubmitRejected,
			RejectReason: outcome.Message,
			RawSummary:   outcome.Message,
		}, nil
	}
	if outcome.OrderNo == "" {
		return broker.SubmitResult{}, brokerErrorWithMaybe(decodeError("create-order response missing Wtbh"), true)
	}
	return broker.SubmitResult{
		Outcome: broker.SubmitAccepted,
		Ref: broker.OrderRef{
			ID:      outcome.OrderID,
			ShortID: outcome.OrderNo,
			Date:    outcome.OrderDate,
			Symbol:  req.Symbol,
		},
		RawSummary: outcome.Message,
	}, nil
}

func cancelOrderStr(ref broker.OrderRef) (string, error) {
	id := strings.TrimSpace(ref.ID)
	date := strings.TrimSpace(ref.Date)
	short := strings.TrimSpace(ref.ShortID)
	if id != "" {
		idDate, idShort, ok := strings.Cut(id, "_")
		if !ok {
			return "", invalidInputError("OrderRef 需要形如 YYYYMMDD_编号 的 ID")
		}
		normIDDate, ok := NormalizeDate(idDate)
		if !ok {
			return "", invalidInputError("OrderRef ID 日期不合法")
		}
		if date == "" {
			date = normIDDate
		} else {
			normDate, ok := NormalizeDate(date)
			if !ok {
				return "", invalidInputError("OrderRef Date 不合法")
			}
			if normDate != normIDDate {
				return "", invalidInputError("OrderRef ID 与 Date 不一致")
			}
			date = normDate
		}
		if short == "" {
			short = idShort
		} else if short != idShort {
			return "", invalidInputError("OrderRef ID 与 ShortID 不一致")
		}
	} else {
		if date == "" || short == "" {
			return "", invalidInputError("OrderRef 需要 Date+ShortID 或 ID")
		}
		normDate, ok := NormalizeDate(date)
		if !ok {
			return "", invalidInputError("OrderRef Date 不合法")
		}
		date = normDate
	}
	orderStr := date + "_" + short
	if err := CheckOrderStr(orderStr); err != nil {
		return "", err
	}
	return orderStr, nil
}

func (a *Adapter) Cancel(ctx context.Context, ref broker.OrderRef) (broker.CancelResult, error) {
	orderStr, err := cancelOrderStr(ref)
	if err != nil {
		return broker.CancelResult{}, brokerError(err, false)
	}
	outcome, err := a.client.CancelOrderOutcome(ctx, orderStr)
	if err != nil {
		return broker.CancelResult{}, brokerErrorWithMaybe(err, postSendMaybeSent(err))
	}
	if outcome.Success {
		return broker.CancelResult{Outcome: broker.CancelSubmitted, RawSummary: outcome.Message}, nil
	}
	return broker.CancelResult{
		Outcome:      broker.CancelRejected,
		RejectReason: outcome.Message,
		RawSummary:   outcome.Message,
	}, nil
}

// ----------------------------------------------------------------- history windows

type ymd struct {
	y, m, d int
}

type historyWindow struct {
	start string
	end   string
}

func parseYMD(raw string) (ymd, bool) {
	s := strings.TrimSpace(raw)
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return ymd{}, false
	}
	norm, ok := NormalizeDate(s)
	if !ok {
		return ymd{}, false
	}
	y, m, d, ok := parseMarketDate(norm)
	if !ok {
		return ymd{}, false
	}
	return ymd{y: y, m: m, d: d}, true
}

func formatYMD(date ymd) string {
	return fmt.Sprintf("%04d-%02d-%02d", date.y, date.m, date.d)
}

func ymdCompare(a, b ymd) int {
	if a.y != b.y {
		if a.y < b.y {
			return -1
		}
		return 1
	}
	if a.m != b.m {
		if a.m < b.m {
			return -1
		}
		return 1
	}
	if a.d != b.d {
		if a.d < b.d {
			return -1
		}
		return 1
	}
	return 0
}

func nextDay(date ymd) ymd {
	last := daysInMonth(date.y, date.m)
	if date.d < last {
		return ymd{y: date.y, m: date.m, d: date.d + 1}
	}
	if date.m < 12 {
		return ymd{y: date.y, m: date.m + 1, d: 1}
	}
	return ymd{y: date.y + 1, m: 1, d: 1}
}

func previousDay(date ymd) (ymd, bool) {
	if date.d > 1 {
		return ymd{y: date.y, m: date.m, d: date.d - 1}, true
	}
	if date.m > 1 {
		month := date.m - 1
		return ymd{y: date.y, m: month, d: daysInMonth(date.y, month)}, true
	}
	if date.y <= 1 {
		return ymd{}, false
	}
	return ymd{y: date.y - 1, m: 12, d: 31}, true
}

// historyWindows splits a Beijing-date inclusive range into non-overlapping
// windows of at most 730 days, ordered newest first.
func historyWindows(startRaw, endRaw string) ([]historyWindow, error) {
	start, ok := parseYMD(startRaw)
	if !ok {
		return nil, invalidInputError("历史查询起始日期格式须为 YYYY-MM-DD")
	}
	end, ok := parseYMD(endRaw)
	if !ok {
		return nil, invalidInputError("历史查询结束日期格式须为 YYYY-MM-DD")
	}
	if ymdCompare(start, end) > 0 {
		return nil, invalidInputError("历史查询起始日期不能晚于结束日期")
	}
	const maxHistoryDays = 730
	windows := make([]historyWindow, 0, 4)
	cursorEnd := end
	for {
		earliest := cursorEnd
		for i := 1; i < maxHistoryDays; i++ {
			prev, ok := previousDay(earliest)
			if !ok {
				break
			}
			earliest = prev
		}
		windowStart := earliest
		if ymdCompare(earliest, start) < 0 {
			windowStart = start
		}
		windows = append(windows, historyWindow{start: formatYMD(windowStart), end: formatYMD(cursorEnd)})
		if ymdCompare(windowStart, start) <= 0 {
			break
		}
		before, ok := previousDay(windowStart)
		if !ok {
			break
		}
		cursorEnd = before
	}
	return windows, nil
}
