package portfolio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

const (
	snapshotCacheTTL = 3 * time.Second
	fetchLimit       = 10000
)

type snapshotCacheEntry struct {
	snap    Snapshot
	expires time.Time
}

type Service struct {
	st   *store.Store
	acct *account.Service
	clk  clock.Clock
	log  *slog.Logger
	mu   sync.Mutex
	snap map[contract.AccountKey]snapshotCacheEntry
}

func NewService(st *store.Store, acct *account.Service, clk clock.Clock, log *slog.Logger) *Service {
	if clk == nil {
		clk = clock.System()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, acct: acct, clk: clk, log: log, snap: map[contract.AccountKey]snapshotCacheEntry{}}
}

func (s *Service) verifyAccount(ctx context.Context, caller contract.CallerID, key contract.AccountKey) error {
	_, err := s.acct.GetAccountRow(ctx, caller, key)
	return err
}

func (s *Service) Snapshot(ctx context.Context, caller contract.CallerID, key contract.AccountKey) (Snapshot, error) {
	if err := s.verifyAccount(ctx, caller, key); err != nil {
		return Snapshot{}, err
	}
	now := s.clk.Now().UTC()
	s.mu.Lock()
	if entry, ok := s.snap[key]; ok && now.Before(entry.expires) {
		s.mu.Unlock()
		return entry.snap, nil
	}
	s.mu.Unlock()
	b, err := s.acct.BrokerForRead(ctx, key)
	if err != nil {
		return Snapshot{}, err
	}
	bs, err := b.Snapshot(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{
		AccountKey:       key,
		AsOf:             bs.ObservedAt,
		TotalAssetsCents: bs.TotalAssetsCents,
		CashCents:        bs.CashCents,
		MarketValueCents: bs.MarketValueCents,
		TodayPnLCents:    bs.TodayPnLCents,
		FloatingPnLCents: bs.FloatingPnLCents,
	}
	if out.AsOf.IsZero() {
		out.AsOf = now
	}
	out.Positions = make([]Position, 0, len(bs.Positions))
	for _, p := range bs.Positions {
		out.Positions = append(out.Positions, Position{
			Symbol:           p.Symbol,
			Name:             p.Name,
			TotalQty:         p.TotalQty,
			SellableQty:      p.SellableQty,
			MarketValueCents: p.MarketValueCents,
			LastPriceMicros:  p.LastPriceMicros,
			CostPriceMicros:  p.CostPriceMicros,
			PositionPnLCents: p.PositionPnLCents,
			TodayPnLCents:    p.TodayPnLCents,
		})
	}
	s.mu.Lock()
	s.snap[key] = snapshotCacheEntry{snap: out, expires: now.Add(snapshotCacheTTL)}
	s.mu.Unlock()
	return out, nil
}

type cursorPayload struct {
	Time string `json:"t"`
	ID   string `json:"i"`
}

func encodeCursor(t time.Time, id string) string {
	b, _ := json.Marshal(cursorPayload{Time: t.UTC().Format(time.RFC3339Nano), ID: id})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(raw string) (time.Time, string, error) {
	if raw == "" {
		return time.Time{}, "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, "", store.ErrInvalidCursor
	}
	var p cursorPayload
	if err := json.Unmarshal(b, &p); err != nil || p.ID == "" {
		return time.Time{}, "", store.ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, p.Time)
	if err != nil {
		return time.Time{}, "", store.ErrInvalidCursor
	}
	return t, p.ID, nil
}

type linkIndex struct {
	byID map[string]contract.ContractID
	byNo map[string]contract.ContractID
}

func normalizeDate8(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		return s[:4] + s[5:7] + s[8:]
	}
	return s
}

func newLinkIndex(links []store.BrokerOrderLink) linkIndex {
	idx := linkIndex{byID: map[string]contract.ContractID{}, byNo: map[string]contract.ContractID{}}
	for _, l := range links {
		if l.BrokerOrderID != "" {
			idx.byID[l.BrokerOrderID] = l.ContractID
		}
		if l.BrokerOrderNo != "" {
			idx.byNo[normalizeDate8(l.BrokerOrderDate)+"|"+l.BrokerOrderNo] = l.ContractID
		}
	}
	return idx
}

func (idx linkIndex) lookup(ref broker.OrderRef) *contract.ContractID {
	if ref.ID != "" {
		if cid, ok := idx.byID[ref.ID]; ok {
			v := cid
			return &v
		}
	}
	if ref.ShortID != "" {
		if cid, ok := idx.byNo[normalizeDate8(ref.Date)+"|"+ref.ShortID]; ok {
			v := cid
			return &v
		}
	}
	return nil
}

func microsFromCents(c *broker.PriceCents) *broker.PriceMicros {
	if c == nil {
		return nil
	}
	v := broker.PriceMicros(int64(*c) * 10000)
	return &v
}

func (s *Service) Orders(ctx context.Context, caller contract.CallerID, key contract.AccountKey, q OrderQuery) (OrderPage, error) {
	if err := s.verifyAccount(ctx, caller, key); err != nil {
		return OrderPage{}, err
	}
	cursorTime, cursorID, err := decodeCursor(q.Cursor)
	if err != nil {
		return OrderPage{}, err
	}
	b, err := s.acct.BrokerForRead(ctx, key)
	if err != nil {
		return OrderPage{}, err
	}
	caps := b.Capabilities()
	fromDate := market.BeijingDate(q.From)
	toDate := market.BeijingDate(q.To)
	today := market.BeijingDate(s.clk.Now())
	if !caps.OrderHistory && (fromDate != today || toDate != today) {
		return OrderPage{}, ErrUnsupported
	}
	list, err := b.Orders(ctx, broker.OrderQuery{From: &q.From, To: &q.To, Symbol: q.Symbol, Limit: fetchLimit})
	if err != nil {
		return OrderPage{}, err
	}
	if !list.Complete {
		return OrderPage{}, ErrDataIncomplete
	}
	links, err := s.st.ListBrokerOrderLinks(ctx, key)
	if err != nil {
		return OrderPage{}, err
	}
	idx := newLinkIndex(links)
	seen := map[string]struct{}{}
	items := make([]Order, 0, len(list.Items))
	for _, ro := range list.Items {
		id := ro.Ref.ID
		if id == "" {
			id = ro.Ref.ShortID
		}
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if ro.Symbol == "" || (q.Symbol != "" && ro.Symbol != q.Symbol) {
			continue
		}
		tradeDate := market.BeijingDate(ro.OrderTime)
		if tradeDate == "" || tradeDate < fromDate || tradeDate > toDate {
			continue
		}
		limitMicros := ro.LimitPriceMicros
		if limitMicros == nil {
			limitMicros = microsFromCents(ro.LimitPriceCents)
		}
		avgMicros := ro.AvgPriceMicros
		if avgMicros == nil {
			avgMicros = microsFromCents(ro.AvgPriceCents)
		}
		updated := ro.OrderTime
		if ro.UpdatedAt != nil && !ro.UpdatedAt.IsZero() {
			updated = *ro.UpdatedAt
		}
		items = append(items, Order{
			BrokerOrderID:    id,
			BrokerOrderNo:    ro.Ref.ShortID,
			ContractID:       idx.lookup(ro.Ref),
			Symbol:           ro.Symbol,
			Name:             ro.Name,
			Side:             ro.Side,
			LimitPriceMicros: limitMicros,
			Qty:              ro.Qty,
			FilledQty:        ro.FilledQty,
			AvgPriceMicros:   avgMicros,
			Status:           ro.Status,
			RawStatus:        ro.RawStatus,
			RejectReason:     ro.RejectReason,
			OrderTime:        ro.OrderTime,
			UpdatedAt:        updated,
			TradeDate:        tradeDate,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].OrderTime.Equal(items[j].OrderTime) {
			return items[i].OrderTime.After(items[j].OrderTime)
		}
		return items[i].BrokerOrderID > items[j].BrokerOrderID
	})
	filtered := items[:0]
	for _, it := range items {
		if !cursorTime.IsZero() {
			if it.OrderTime.After(cursorTime) {
				continue
			}
			if it.OrderTime.Equal(cursorTime) && it.BrokerOrderID >= cursorID {
				continue
			}
		}
		filtered = append(filtered, it)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	next := ""
	if len(filtered) > limit {
		last := filtered[limit-1]
		next = encodeCursor(last.OrderTime, last.BrokerOrderID)
		filtered = filtered[:limit]
	}
	return OrderPage{AsOf: s.clk.Now().UTC(), Items: filtered, NextCursor: next}, nil
}

func (s *Service) Trades(ctx context.Context, caller contract.CallerID, key contract.AccountKey, q TradeQuery) (TradePage, error) {
	if err := s.verifyAccount(ctx, caller, key); err != nil {
		return TradePage{}, err
	}
	cursorTime, cursorID, err := decodeCursor(q.Cursor)
	if err != nil {
		return TradePage{}, err
	}
	b, err := s.acct.BrokerForRead(ctx, key)
	if err != nil {
		return TradePage{}, err
	}
	if !b.Capabilities().TradeHistory {
		return TradePage{}, ErrUnsupported
	}
	list, err := b.Trades(ctx, broker.TradeQuery{From: &q.From, To: &q.To, Symbol: q.Symbol, Limit: fetchLimit})
	if err != nil {
		return TradePage{}, err
	}
	if !list.Complete {
		return TradePage{}, ErrDataIncomplete
	}
	links, err := s.st.ListBrokerOrderLinks(ctx, key)
	if err != nil {
		return TradePage{}, err
	}
	idx := newLinkIndex(links)
	fromDate := market.BeijingDate(q.From)
	toDate := market.BeijingDate(q.To)
	seen := map[string]struct{}{}
	items := make([]Trade, 0, len(list.Items))
	for _, rf := range list.Items {
		uid := fillUniqueID(Trade{BrokerOrderID: rf.Ref.ID, TradeID: rf.TradeID})
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		sym := rf.Symbol
		if sym == "" {
			sym = rf.Ref.Symbol
		}
		if sym == "" || (q.Symbol != "" && sym != q.Symbol) {
			continue
		}
		tradeDate := market.BeijingDate(rf.TradedAt)
		if tradeDate == "" || tradeDate < fromDate || tradeDate > toDate {
			continue
		}
		if rf.Side != broker.SideBuy && rf.Side != broker.SideSell {
			return TradePage{}, ErrDataIncomplete
		}
		price := rf.PriceMicros
		if price <= 0 {
			price = broker.PriceMicros(int64(rf.PriceCents) * 10000)
		}
		items = append(items, Trade{
			TradeID:       rf.TradeID,
			BrokerTradeNo: rf.BrokerTradeNo,
			BrokerOrderID: rf.Ref.ID,
			BrokerOrderNo: rf.Ref.ShortID,
			ContractID:    idx.lookup(rf.Ref),
			Symbol:        sym,
			Name:          rf.Name,
			Side:          rf.Side,
			PriceMicros:   price,
			Qty:           rf.Qty,
			AmountCents:   rf.AmountCents,
			TradedAt:      rf.TradedAt,
			TradeDate:     tradeDate,
			Fees:          rf.Fees,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].TradedAt.Equal(items[j].TradedAt) {
			return items[i].TradedAt.After(items[j].TradedAt)
		}
		return fillUniqueID(items[i]) > fillUniqueID(items[j])
	})
	filtered := items[:0]
	for _, it := range items {
		if !cursorTime.IsZero() {
			if it.TradedAt.After(cursorTime) {
				continue
			}
			if it.TradedAt.Equal(cursorTime) && fillUniqueID(it) >= cursorID {
				continue
			}
		}
		filtered = append(filtered, it)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	next := ""
	if len(filtered) > limit {
		last := filtered[limit-1]
		next = encodeCursor(last.TradedAt, fillUniqueID(last))
		filtered = filtered[:limit]
	}
	return TradePage{AsOf: s.clk.Now().UTC(), Items: filtered, NextCursor: next}, nil
}

func (s *Service) Stats(ctx context.Context, caller contract.CallerID, key contract.AccountKey, q StatsQuery) (Stats, error) {
	if err := s.verifyAccount(ctx, caller, key); err != nil {
		return Stats{}, err
	}
	b, err := s.acct.BrokerForRead(ctx, key)
	if err != nil {
		return Stats{}, err
	}
	caps := b.Capabilities()
	if !caps.TradeHistory {
		return Stats{}, ErrUnsupported
	}
	now := s.clk.Now()
	meta, err := s.st.CalendarMeta(ctx)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return Stats{}, ErrCalendarUnavailable
		}
		return Stats{}, err
	}
	calStart, err := market.ParseBeijingDate(meta.RangeStart)
	if err != nil {
		return Stats{}, ErrCalendarUnavailable
	}
	nowDate := market.DateOnly(now)
	if _, err := market.ParseBeijingDate(meta.RangeEnd); err != nil {
		return Stats{}, ErrCalendarUnavailable
	}
	if market.BeijingDate(nowDate.AddDate(0, 0, 1)) > meta.RangeEnd {
		// Match engine coverage semantics: a truncated/stale calendar must fail closed.
		return Stats{}, ErrCalendarUnavailable
	}
	rawDays, err := s.st.ListTradingDays(ctx, calStart, nowDate)
	if err != nil {
		return Stats{}, err
	}
	todayStr := market.BeijingDate(now)
	calendarDays := make([]string, 0, len(rawDays))
	for _, d := range rawDays {
		ds := d.Format("2006-01-02")
		if ds <= todayStr {
			calendarDays = append(calendarDays, ds)
		}
	}
	if len(calendarDays) == 0 {
		return Stats{}, ErrCalendarUnavailable
	}
	sort.Strings(calendarDays)
	endDayStr := calendarDays[len(calendarDays)-1]
	endDay, err := market.ParseBeijingDate(endDayStr)
	if err != nil {
		return Stats{}, ErrCalendarUnavailable
	}
	historyStart, err := market.ParseBeijingDate("2000-01-01")
	if err != nil {
		return Stats{}, ErrCalendarUnavailable
	}
	list, err := b.Trades(ctx, broker.TradeQuery{From: &historyStart, To: &endDay, Limit: fetchLimit})
	if err != nil {
		return Stats{}, err
	}
	if !list.Complete {
		return Stats{}, ErrDataIncomplete
	}
	links, err := s.st.ListBrokerOrderLinks(ctx, key)
	if err != nil {
		return Stats{}, err
	}
	idx := newLinkIndex(links)
	seen := map[string]struct{}{}
	fills := make([]Trade, 0, len(list.Items))
	for _, rf := range list.Items {
		uid := fillUniqueID(Trade{BrokerOrderID: rf.Ref.ID, TradeID: rf.TradeID})
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		sym := rf.Symbol
		if sym == "" {
			sym = rf.Ref.Symbol
		}
		price := rf.PriceMicros
		if price <= 0 {
			price = broker.PriceMicros(int64(rf.PriceCents) * 10000)
		}
		d := market.BeijingDate(rf.TradedAt)
		fills = append(fills, Trade{
			TradeID:       rf.TradeID,
			BrokerTradeNo: rf.BrokerTradeNo,
			BrokerOrderID: rf.Ref.ID,
			BrokerOrderNo: rf.Ref.ShortID,
			ContractID:    idx.lookup(rf.Ref),
			Symbol:        sym,
			Name:          rf.Name,
			Side:          rf.Side,
			PriceMicros:   price,
			Qty:           rf.Qty,
			AmountCents:   rf.AmountCents,
			TradedAt:      rf.TradedAt,
			TradeDate:     d,
			Fees:          rf.Fees,
		})
	}
	return computeStats(key, now.UTC(), fills, calendarDays, q, caps.Fees)
}
