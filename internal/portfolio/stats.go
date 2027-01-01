package portfolio

import (
	"math"
	"sort"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
)

type lot struct {
	qty         int64
	priceMicros int64
}

type dayAgg struct {
	realizedMicros int64
	wins           int
	losses         int
	buys           int
	sells          int
	feesCents      int64
	feeMissing     bool
	hasFills       bool
}

func microsToCents(micros int64) int64 {
	if micros >= 0 {
		return (micros + 5000) / 10000
	}
	return -((-micros + 5000) / 10000)
}

func fillDate(fill Trade) string {
	if fill.TradeDate != "" {
		return fill.TradeDate
	}
	return market.BeijingDate(fill.TradedAt)
}

func fillUniqueID(fill Trade) string {
	return fill.BrokerOrderID + "|" + fill.TradeID
}

// computeStats applies FIFO matching over all fills up to the range end and
// returns statistics for the requested range. Realized PnL is gross of fees;
// fees are reported separately per trading day and for the whole range.
func computeStats(accountKey contract.AccountKey, asOf time.Time, fills []Trade, calendarDays []string, query StatsQuery, feesAvailable bool) (Stats, error) {
	if len(calendarDays) == 0 {
		return Stats{}, ErrCalendarUnavailable
	}
	days := append([]string(nil), calendarDays...)
	sort.Strings(days)
	end := days[len(days)-1]

	var rangeDays []string
	if query.All {
		start := end
		for _, f := range fills {
			d := fillDate(f)
			if d != "" && d <= end && d < start {
				start = d
			}
		}
		set := map[string]struct{}{}
		for _, d := range days {
			if d >= start && d <= end {
				set[d] = struct{}{}
			}
		}
		for _, f := range fills {
			d := fillDate(f)
			if d >= start && d <= end {
				set[d] = struct{}{}
			}
		}
		for d := range set {
			rangeDays = append(rangeDays, d)
		}
		sort.Strings(rangeDays)
		if len(rangeDays) == 0 {
			rangeDays = []string{end}
		}
	} else {
		n := query.Days
		if n <= 0 {
			n = 10
		}
		if len(days) < n {
			return Stats{}, ErrCalendarUnavailable
		}
		rangeDays = append([]string(nil), days[len(days)-n:]...)
	}
	if len(rangeDays) == 0 {
		return Stats{}, ErrCalendarUnavailable
	}
	rangeStart := rangeDays[0]
	rangeEnd := rangeDays[len(rangeDays)-1]

	ordered := append([]Trade(nil), fills...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti, tj := ordered[i].TradedAt, ordered[j].TradedAt
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return fillUniqueID(ordered[i]) < fillUniqueID(ordered[j])
	})

	aggs := map[string]*dayAgg{}
	lots := map[broker.Symbol][]lot{}
	for _, f := range ordered {
		if f.Qty <= 0 {
			continue
		}
		d := fillDate(f)
		if d == "" || d > rangeEnd {
			continue
		}
		if f.Side != broker.SideBuy && f.Side != broker.SideSell {
			return Stats{}, ErrDataIncomplete
		}
		agg := aggs[d]
		if agg == nil {
			agg = &dayAgg{}
			aggs[d] = agg
		}
		agg.hasFills = true
		if feesAvailable {
			if f.Fees != nil && f.Fees.TotalCents != nil {
				agg.feesCents += *f.Fees.TotalCents
			} else {
				agg.feeMissing = true
			}
		}
		sellPrice := int64(f.PriceMicros)
		switch f.Side {
		case broker.SideBuy:
			agg.buys++
			lots[f.Symbol] = append(lots[f.Symbol], lot{qty: int64(f.Qty), priceMicros: sellPrice})
		case broker.SideSell:
			agg.sells++
			queue := lots[f.Symbol]
			remaining := int64(f.Qty)
			var realizedMicros int64
			var matched int64
			for remaining > 0 && len(queue) > 0 {
				head := &queue[0]
				take := remaining
				if head.qty < take {
					take = head.qty
				}
				realizedMicros += (sellPrice - head.priceMicros) * take
				matched += take
				remaining -= take
				head.qty -= take
				if head.qty == 0 {
					queue = queue[1:]
				}
			}
			if len(queue) == 0 {
				delete(lots, f.Symbol)
			} else {
				lots[f.Symbol] = queue
			}
			if matched > 0 {
				agg.realizedMicros += realizedMicros
				if realizedMicros > 0 {
					agg.wins++
				} else if realizedMicros < 0 {
					agg.losses++
				}
			}
		}
	}

	dayRealized := make(map[string]int64, len(aggs))
	for d, agg := range aggs {
		dayRealized[d] = microsToCents(agg.realizedMicros)
	}
	var before int64
	for d, v := range dayRealized {
		if d < rangeStart {
			before += v
		}
	}

	stats := Stats{
		AccountKey:            accountKey,
		AsOf:                  asOf,
		RangeStart:            rangeStart,
		RangeEnd:              rangeEnd,
		TradingDays:           len(rangeDays),
		CumulativeBeforeCents: before,
		Daily:                 make([]DailyStat, 0, len(rangeDays)),
		Curve:                 make([]CurvePoint, 0, len(rangeDays)),
	}
	if query.All {
		stats.Window = "all"
	} else {
		n := query.Days
		if n <= 0 {
			n = 10
		}
		stats.Window = intString(n)
	}
	cumulative := before
	peak := before
	maxDrawdown := int64(0)
	rangeFeesPresent := feesAvailable
	var rangeFees int64
	for _, d := range rangeDays {
		agg := aggs[d]
		realized := int64(0)
		if agg != nil {
			realized = microsToCents(agg.realizedMicros)
		}
		cumulative += realized
		if cumulative > peak {
			peak = cumulative
		}
		if dd := cumulative - peak; dd < maxDrawdown {
			maxDrawdown = dd
		}
		row := DailyStat{
			Date:             d,
			RealizedPnLCents: realized,
			CumulativeCents:  cumulative,
		}
		if agg != nil {
			row.Wins = agg.wins
			row.Losses = agg.losses
			row.Buys = agg.buys
			row.Sells = agg.sells
		}
		stats.RealizedPnLCents += realized
		stats.Wins += row.Wins
		stats.Losses += row.Losses
		stats.BuyCount += row.Buys
		stats.SellCount += row.Sells
		if feesAvailable {
			if agg != nil && agg.feeMissing {
				rangeFeesPresent = false
			} else {
				fee := int64(0)
				if agg != nil {
					fee = agg.feesCents
				}
				row.FeesCents = &fee
				rangeFees += fee
			}
		}
		stats.Daily = append(stats.Daily, row)
		stats.Curve = append(stats.Curve, CurvePoint{Date: d, CumulativeCents: cumulative})
	}
	stats.MaxDrawdownCents = maxDrawdown
	if rangeFeesPresent {
		stats.FeesCents = &rangeFees
	}
	decided := stats.Wins + stats.Losses
	if decided > 0 {
		rate := math.Round(float64(stats.Wins)/float64(decided)*10000) / 100
		stats.WinRatePct = &rate
	}
	return stats, nil
}

func intString(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
