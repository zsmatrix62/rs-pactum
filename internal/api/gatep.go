package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/portfolio"
)

func parseQueryDate(field, raw string) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02", raw, market.BeijingLocation())
	if err != nil || t.Format("2006-01-02") != raw {
		return time.Time{}, contract.FieldErrorf("query."+field, "must be YYYY-MM-DD")
	}
	return t, nil
}

func (s *Server) parseAccountRange(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	fromRaw, toRaw := q.Get("from"), q.Get("to")
	if fromRaw == "" && toRaw == "" {
		today := market.DateOnly(s.clk.Now())
		return today, today, nil
	}
	if fromRaw == "" {
		return time.Time{}, time.Time{}, contract.FieldErrorf("query.from", "required when query.to is set")
	}
	if toRaw == "" {
		return time.Time{}, time.Time{}, contract.FieldErrorf("query.to", "required when query.from is set")
	}
	from, err := parseQueryDate("from", fromRaw)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parseQueryDate("to", toRaw)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if from.After(to) {
		return time.Time{}, time.Time{}, contract.FieldErrorf("query.from", "must not be after query.to")
	}
	if int(to.Sub(from).Hours()/24) > 15000 {
		return time.Time{}, time.Time{}, contract.FieldErrorf("query.to", "date range too large")
	}
	return from, to, nil
}

func parseSymbolQuery(r *http.Request) (broker.Symbol, error) {
	raw := r.URL.Query().Get("symbol")
	if raw == "" {
		return "", nil
	}
	sym := contract.Symbol(raw)
	if !contract.ValidSymbol(sym) {
		return "", contract.FieldErrorf("query.symbol", "must match 000000.SH|SZ|BJ")
	}
	return broker.Symbol(sym), nil
}

func (s *Server) handleAccountSnapshot(w http.ResponseWriter, r *http.Request, key string) error {
	if err := rejectUnknownQuery(r); err != nil {
		return err
	}
	item, err := s.pf.Snapshot(r.Context(), callerIDFrom(r), contract.AccountKey(key))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toSnapshotDTO(item))
	return nil
}

func (s *Server) handleAccountOrders(w http.ResponseWriter, r *http.Request, key string) error {
	if err := rejectUnknownQuery(r, "from", "to", "symbol", "cursor", "limit"); err != nil {
		return err
	}
	from, to, err := s.parseAccountRange(r)
	if err != nil {
		return err
	}
	sym, err := parseSymbolQuery(r)
	if err != nil {
		return err
	}
	limit, err := parseLimit(r, 50, 200)
	if err != nil {
		return err
	}
	page, err := s.pf.Orders(r.Context(), callerIDFrom(r), contract.AccountKey(key), portfolio.OrderQuery{
		From: from, To: to, Symbol: sym, Cursor: r.URL.Query().Get("cursor"), Limit: limit,
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toOrderPageDTO(page))
	return nil
}

func (s *Server) handleAccountTrades(w http.ResponseWriter, r *http.Request, key string) error {
	if err := rejectUnknownQuery(r, "from", "to", "symbol", "cursor", "limit"); err != nil {
		return err
	}
	from, to, err := s.parseAccountRange(r)
	if err != nil {
		return err
	}
	sym, err := parseSymbolQuery(r)
	if err != nil {
		return err
	}
	limit, err := parseLimit(r, 50, 200)
	if err != nil {
		return err
	}
	page, err := s.pf.Trades(r.Context(), callerIDFrom(r), contract.AccountKey(key), portfolio.TradeQuery{
		From: from, To: to, Symbol: sym, Cursor: r.URL.Query().Get("cursor"), Limit: limit,
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toTradePageDTO(page))
	return nil
}

func (s *Server) handleAccountStats(w http.ResponseWriter, r *http.Request, key string) error {
	if err := rejectUnknownQuery(r, "range"); err != nil {
		return err
	}
	var q portfolio.StatsQuery
	raw := r.URL.Query().Get("range")
	switch {
	case raw == "":
		q.Days = 10
	case raw == "all":
		q.All = true
	default:
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 500 {
			return contract.FieldErrorf("query.range", "must be an integer in 1..500 or all")
		}
		q.Days = n
	}
	stats, err := s.pf.Stats(r.Context(), callerIDFrom(r), contract.AccountKey(key), q)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toStatsDTO(stats))
	return nil
}

func formatMicros(v broker.PriceMicros) string {
	neg := v < 0
	if neg {
		v = -v
	}
	whole := int64(v) / 1_000_000
	frac := int64(v) % 1_000_000
	if frac == 0 {
		if neg {
			return "-" + strconv.FormatInt(whole, 10)
		}
		return strconv.FormatInt(whole, 10)
	}
	fs := fmt.Sprintf("%06d", frac)
	fs = strings.TrimRight(fs, "0")
	out := strconv.FormatInt(whole, 10) + "." + fs
	if neg {
		return "-" + out
	}
	return out
}

func microsNumber(p *broker.PriceMicros) *json.Number {
	if p == nil {
		return nil
	}
	n := json.Number(formatMicros(*p))
	return &n
}

func nonEmptyPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type snapshotDTO struct {
	AccountKey       contract.AccountKey `json:"account_key"`
	AsOf             string              `json:"as_of"`
	TotalAssetsCents *int64              `json:"total_assets_cents"`
	CashCents        int64               `json:"cash_cents"`
	MarketValueCents *int64              `json:"market_value_cents"`
	TodayPnLCents    *int64              `json:"today_pnl_cents"`
	FloatingPnLCents *int64              `json:"floating_pnl_cents"`
	Positions        []positionDTO       `json:"positions"`
}

type positionDTO struct {
	Symbol           broker.Symbol `json:"symbol"`
	Name             string        `json:"name"`
	TotalQty         broker.Qty    `json:"total_qty"`
	SellableQty      broker.Qty    `json:"sellable_qty"`
	MarketValueCents *int64        `json:"market_value_cents"`
	LastPrice        *json.Number  `json:"last_price"`
	CostPrice        *json.Number  `json:"cost_price"`
	PositionPnLCents *int64        `json:"position_pnl_cents"`
	TodayPnLCents    *int64        `json:"today_pnl_cents"`
}

func toSnapshotDTO(s portfolio.Snapshot) snapshotDTO {
	out := snapshotDTO{
		AccountKey:       s.AccountKey,
		AsOf:             fmtTime(s.AsOf),
		TotalAssetsCents: s.TotalAssetsCents,
		CashCents:        s.CashCents,
		MarketValueCents: s.MarketValueCents,
		TodayPnLCents:    s.TodayPnLCents,
		FloatingPnLCents: s.FloatingPnLCents,
		Positions:        make([]positionDTO, 0, len(s.Positions)),
	}
	for _, p := range s.Positions {
		out.Positions = append(out.Positions, positionDTO{
			Symbol:           p.Symbol,
			Name:             p.Name,
			TotalQty:         p.TotalQty,
			SellableQty:      p.SellableQty,
			MarketValueCents: p.MarketValueCents,
			LastPrice:        microsNumber(p.LastPriceMicros),
			CostPrice:        microsNumber(p.CostPriceMicros),
			PositionPnLCents: p.PositionPnLCents,
			TodayPnLCents:    p.TodayPnLCents,
		})
	}
	return out
}

type brokerOrderPageDTO struct {
	AsOf       string           `json:"as_of"`
	Items      []brokerOrderDTO `json:"items"`
	NextCursor *string          `json:"next_cursor,omitempty"`
}

type brokerOrderDTO struct {
	BrokerOrderID string               `json:"broker_order_id"`
	BrokerOrderNo *string              `json:"broker_order_no"`
	ContractID    *contract.ContractID `json:"contract_id"`
	Symbol        broker.Symbol        `json:"symbol"`
	Name          string               `json:"name"`
	Side          broker.Side          `json:"side"`
	LimitPrice    *json.Number         `json:"limit_price"`
	Qty           broker.Qty           `json:"qty"`
	FilledQty     broker.Qty           `json:"filled_qty"`
	AvgPrice      *json.Number         `json:"avg_price"`
	Status        broker.OrderStatus   `json:"status"`
	RawStatus     string               `json:"raw_status"`
	RejectReason  *string              `json:"reject_reason"`
	OrderTime     string               `json:"order_time"`
	UpdatedAt     string               `json:"updated_at"`
	TradeDate     string               `json:"trade_date"`
}

func toOrderPageDTO(p portfolio.OrderPage) brokerOrderPageDTO {
	out := brokerOrderPageDTO{AsOf: fmtTime(p.AsOf), Items: make([]brokerOrderDTO, 0, len(p.Items))}
	for _, o := range p.Items {
		out.Items = append(out.Items, brokerOrderDTO{
			BrokerOrderID: o.BrokerOrderID,
			BrokerOrderNo: nonEmptyPtr(o.BrokerOrderNo),
			ContractID:    o.ContractID,
			Symbol:        o.Symbol,
			Name:          o.Name,
			Side:          o.Side,
			LimitPrice:    microsNumber(o.LimitPriceMicros),
			Qty:           o.Qty,
			FilledQty:     o.FilledQty,
			AvgPrice:      microsNumber(o.AvgPriceMicros),
			Status:        o.Status,
			RawStatus:     o.RawStatus,
			RejectReason:  nonEmptyPtr(o.RejectReason),
			OrderTime:     fmtTime(o.OrderTime),
			UpdatedAt:     fmtTime(o.UpdatedAt),
			TradeDate:     o.TradeDate,
		})
	}
	if p.NextCursor != "" {
		c := p.NextCursor
		out.NextCursor = &c
	}
	return out
}

type brokerTradePageDTO struct {
	AsOf       string           `json:"as_of"`
	Items      []brokerTradeDTO `json:"items"`
	NextCursor *string          `json:"next_cursor,omitempty"`
}

type feesDTO struct {
	CommissionCents  *int64 `json:"commission_cents"`
	StampTaxCents    *int64 `json:"stamp_tax_cents"`
	TransferFeeCents *int64 `json:"transfer_fee_cents"`
	OtherFeeCents    *int64 `json:"other_fee_cents"`
	TotalCents       *int64 `json:"total_cents"`
}

func toFeesDTO(f *broker.FillFees) *feesDTO {
	if f == nil {
		return nil
	}
	return &feesDTO{
		CommissionCents:  f.CommissionCents,
		StampTaxCents:    f.StampTaxCents,
		TransferFeeCents: f.TransferFeeCents,
		OtherFeeCents:    f.OtherFeeCents,
		TotalCents:       f.TotalCents,
	}
}

type brokerTradeDTO struct {
	TradeID       string               `json:"trade_id"`
	BrokerTradeNo *string              `json:"broker_trade_no"`
	BrokerOrderID string               `json:"broker_order_id"`
	BrokerOrderNo *string              `json:"broker_order_no"`
	ContractID    *contract.ContractID `json:"contract_id"`
	Symbol        broker.Symbol        `json:"symbol"`
	Name          string               `json:"name"`
	Side          broker.Side          `json:"side"`
	Price         *json.Number         `json:"price"`
	Qty           broker.Qty           `json:"qty"`
	AmountCents   *int64               `json:"amount_cents"`
	TradedAt      string               `json:"traded_at"`
	TradeDate     string               `json:"trade_date"`
	Fees          *feesDTO             `json:"fees"`
}

func toTradePageDTO(p portfolio.TradePage) brokerTradePageDTO {
	out := brokerTradePageDTO{AsOf: fmtTime(p.AsOf), Items: make([]brokerTradeDTO, 0, len(p.Items))}
	for _, t := range p.Items {
		price := t.PriceMicros
		out.Items = append(out.Items, brokerTradeDTO{
			TradeID:       t.TradeID,
			BrokerTradeNo: nonEmptyPtr(t.BrokerTradeNo),
			BrokerOrderID: t.BrokerOrderID,
			BrokerOrderNo: nonEmptyPtr(t.BrokerOrderNo),
			ContractID:    t.ContractID,
			Symbol:        t.Symbol,
			Name:          t.Name,
			Side:          t.Side,
			Price:         microsNumber(&price),
			Qty:           t.Qty,
			AmountCents:   t.AmountCents,
			TradedAt:      fmtTime(t.TradedAt),
			TradeDate:     t.TradeDate,
			Fees:          toFeesDTO(t.Fees),
		})
	}
	if p.NextCursor != "" {
		c := p.NextCursor
		out.NextCursor = &c
	}
	return out
}

type statsDTO struct {
	AccountKey            contract.AccountKey `json:"account_key"`
	AsOf                  string              `json:"as_of"`
	Window                string              `json:"window"`
	Range                 statsRangeDTO       `json:"range"`
	RealizedPnLCents      int64               `json:"realized_pnl_cents"`
	Wins                  int                 `json:"wins"`
	Losses                int                 `json:"losses"`
	WinRatePct            *float64            `json:"win_rate_pct"`
	FeesCents             *int64              `json:"fees_cents"`
	BuyCount              int                 `json:"buy_count"`
	SellCount             int                 `json:"sell_count"`
	MaxDrawdownCents      int64               `json:"max_drawdown_cents"`
	CumulativeBeforeCents int64               `json:"cumulative_before_cents"`
	Daily                 []dailyStatDTO      `json:"daily"`
	CumulativeCurve       []curvePointDTO     `json:"cumulative_curve"`
}

type statsRangeDTO struct {
	From        string `json:"from"`
	To          string `json:"to"`
	TradingDays int    `json:"trading_days"`
}

type dailyStatDTO struct {
	Date             string `json:"date"`
	RealizedPnLCents int64  `json:"realized_pnl_cents"`
	Wins             int    `json:"wins"`
	Losses           int    `json:"losses"`
	Buys             int    `json:"buys"`
	Sells            int    `json:"sells"`
	FeesCents        *int64 `json:"fees_cents"`
	CumulativeCents  int64  `json:"cumulative_cents"`
}

type curvePointDTO struct {
	Date            string `json:"date"`
	CumulativeCents int64  `json:"cumulative_cents"`
}

func toStatsDTO(s portfolio.Stats) statsDTO {
	out := statsDTO{
		AccountKey:            s.AccountKey,
		AsOf:                  fmtTime(s.AsOf),
		Window:                s.Window,
		Range:                 statsRangeDTO{From: s.RangeStart, To: s.RangeEnd, TradingDays: s.TradingDays},
		RealizedPnLCents:      s.RealizedPnLCents,
		Wins:                  s.Wins,
		Losses:                s.Losses,
		WinRatePct:            s.WinRatePct,
		FeesCents:             s.FeesCents,
		BuyCount:              s.BuyCount,
		SellCount:             s.SellCount,
		MaxDrawdownCents:      s.MaxDrawdownCents,
		CumulativeBeforeCents: s.CumulativeBeforeCents,
		Daily:                 make([]dailyStatDTO, 0, len(s.Daily)),
		CumulativeCurve:       make([]curvePointDTO, 0, len(s.Curve)),
	}
	for _, d := range s.Daily {
		out.Daily = append(out.Daily, dailyStatDTO{
			Date:             d.Date,
			RealizedPnLCents: d.RealizedPnLCents,
			Wins:             d.Wins,
			Losses:           d.Losses,
			Buys:             d.Buys,
			Sells:            d.Sells,
			FeesCents:        d.FeesCents,
			CumulativeCents:  d.CumulativeCents,
		})
	}
	for _, c := range s.Curve {
		out.CumulativeCurve = append(out.CumulativeCurve, curvePointDTO{Date: c.Date, CumulativeCents: c.CumulativeCents})
	}
	return out
}
