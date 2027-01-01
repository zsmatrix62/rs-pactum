package portfolio

import (
	"errors"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func testFees(total int64) *broker.FillFees {
	return &broker.FillFees{TotalCents: &total}
}

func testFill(orderID, tradeID string, side broker.Side, symbol broker.Symbol, priceMicros int64, qty int64, date string, fees *broker.FillFees) Trade {
	t, _ := time.ParseInLocation("2006-01-02 15:04", date+" 10:00", time.FixedZone("CST", 8*3600))
	return Trade{
		TradeID:       tradeID,
		BrokerTradeNo: tradeID,
		BrokerOrderID: orderID,
		Symbol:        symbol,
		Side:          side,
		PriceMicros:   broker.PriceMicros(priceMicros),
		Qty:           broker.Qty(qty),
		AmountCents:   nil,
		TradedAt:      t,
		TradeDate:     date,
		Fees:          fees,
	}
}

func TestComputeStatsFIFOAndRange(t *testing.T) {
	cal := []string{"2026-12-28", "2026-12-29", "2026-12-30", "2026-12-31", "2027-01-04"}
	fills := []Trade{
		testFill("o1", "t1", broker.SideBuy, "600519.SH", 10_000_000, 100, "2026-12-28", testFees(500)),
		testFill("o2", "t2", broker.SideBuy, "600519.SH", 11_000_000, 100, "2026-12-29", testFees(500)),
		testFill("o3", "t3", broker.SideSell, "600519.SH", 12_000_000, 150, "2026-12-29", testFees(900)),
		testFill("o4", "t4", broker.SideSell, "600519.SH", 10_500_000, 100, "2026-12-30", testFees(500)),
		testFill("o5", "t5", broker.SideSell, "000001.SZ", 9_000_000, 100, "2026-12-30", testFees(500)),
		testFill("o6", "t6", broker.SideBuy, "600519.SH", 8_000_000, 100, "2026-12-31", testFees(500)),
		testFill("o7", "t7", broker.SideSell, "600519.SH", 9_000_000, 100, "2026-12-31", testFees(500)),
	}
	asOf := time.Date(2027, 1, 4, 15, 0, 0, 0, time.FixedZone("CST", 8*3600))
	st, err := computeStats(contract.AccountKey("acc_test"), asOf, fills, cal, StatsQuery{Days: 3}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.RangeStart != "2026-12-30" || st.RangeEnd != "2027-01-04" || st.TradingDays != 3 {
		t.Fatalf("range = %+v", st)
	}
	if st.CumulativeBeforeCents != 25000 {
		t.Fatalf("before = %d, want 25000", st.CumulativeBeforeCents)
	}
	// d3: -2500 (partial matched sell) + unmatched sell ignored; d4: +10000; d5: 0.
	if st.RealizedPnLCents != 7500 {
		t.Fatalf("realized = %d, want 7500", st.RealizedPnLCents)
	}
	if st.Wins != 1 || st.Losses != 1 || st.BuyCount != 1 || st.SellCount != 3 {
		t.Fatalf("counts wins=%d losses=%d buys=%d sells=%d", st.Wins, st.Losses, st.BuyCount, st.SellCount)
	}
	if st.WinRatePct == nil || *st.WinRatePct != 50 {
		t.Fatalf("win rate = %v", st.WinRatePct)
	}
	if st.FeesCents == nil || *st.FeesCents != 2000 {
		t.Fatalf("fees = %v, want 2000", st.FeesCents)
	}
	if st.MaxDrawdownCents != -2500 {
		t.Fatalf("max drawdown = %d, want -2500", st.MaxDrawdownCents)
	}
	if len(st.Daily) != 3 || len(st.Curve) != 3 {
		t.Fatalf("daily=%d curve=%d", len(st.Daily), len(st.Curve))
	}
	if st.Daily[0].Date != "2026-12-30" || st.Daily[0].RealizedPnLCents != -2500 || st.Daily[0].CumulativeCents != 22500 {
		t.Fatalf("daily[0] = %+v", st.Daily[0])
	}
	if st.Daily[0].Wins != 0 || st.Daily[0].Losses != 1 || st.Daily[0].Sells != 2 || st.Daily[0].Buys != 0 {
		t.Fatalf("daily[0] counts = %+v", st.Daily[0])
	}
	if st.Daily[0].FeesCents == nil || *st.Daily[0].FeesCents != 1000 {
		t.Fatalf("daily[0] fees = %v", st.Daily[0].FeesCents)
	}
	if st.Daily[1].RealizedPnLCents != 10000 || st.Daily[1].CumulativeCents != 32500 {
		t.Fatalf("daily[1] = %+v", st.Daily[1])
	}
	if st.Daily[2].RealizedPnLCents != 0 || st.Daily[2].CumulativeCents != 32500 || st.Daily[2].FeesCents == nil || *st.Daily[2].FeesCents != 0 {
		t.Fatalf("daily[2] = %+v", st.Daily[2])
	}
	if st.Curve[0].Date != "2026-12-30" || st.Curve[2].CumulativeCents != 32500 {
		t.Fatalf("curve = %+v", st.Curve)
	}
}

func TestComputeStatsAllAndFeesUnavailable(t *testing.T) {
	cal := []string{"2026-12-28", "2026-12-29", "2026-12-30"}
	fills := []Trade{
		testFill("o1", "t1", broker.SideBuy, "600519.SH", 10_000_000, 100, "2026-12-28", nil),
		testFill("o2", "t2", broker.SideSell, "600519.SH", 11_000_000, 100, "2026-12-29", nil),
	}
	asOf := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	st, err := computeStats(contract.AccountKey("acc_test"), asOf, fills, cal, StatsQuery{All: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Window != "all" || st.RangeStart != "2026-12-28" || st.RangeEnd != "2026-12-30" || st.TradingDays != 3 {
		t.Fatalf("all range = %+v", st)
	}
	if st.RealizedPnLCents != 10000 || st.Wins != 1 || st.FeesCents != nil {
		t.Fatalf("all stats = %+v", st)
	}
	for _, d := range st.Daily[:2] {
		if d.FeesCents != nil {
			t.Fatalf("daily fee must be nil when a fill lacks fees: %+v", d)
		}
	}
	if st.Daily[2].FeesCents == nil || *st.Daily[2].FeesCents != 0 {
		t.Fatalf("empty day fee should be zero: %+v", st.Daily[2])
	}
	st2, err := computeStats(contract.AccountKey("acc_test"), asOf, fills, cal, StatsQuery{All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if st2.FeesCents != nil {
		t.Fatalf("fees must be nil when capability unsupported: %v", *st2.FeesCents)
	}
}

func TestComputeStatsCalendarInsufficient(t *testing.T) {
	fills := []Trade{testFill("o1", "t1", broker.SideBuy, "600519.SH", 1_000_000, 100, "2026-12-28", testFees(0))}
	_, err := computeStats(contract.AccountKey("acc_test"), time.Now(), fills, []string{"2026-12-28"}, StatsQuery{Days: 2}, true)
	if !errors.Is(err, ErrCalendarUnavailable) {
		t.Fatalf("err = %v, want ErrCalendarUnavailable", err)
	}
	_, err = computeStats(contract.AccountKey("acc_test"), time.Now(), fills, nil, StatsQuery{Days: 1}, true)
	if !errors.Is(err, ErrCalendarUnavailable) {
		t.Fatalf("err = %v, want ErrCalendarUnavailable", err)
	}
}

func TestComputeStatsUnknownSideFailsClosed(t *testing.T) {
	cal := []string{"2026-12-28", "2026-12-29", "2026-12-30"}
	row := testFill("o1", "t1", broker.SideOther, "600519.SH", 10_000_000, 100, "2026-12-28", testFees(0))
	_, err := computeStats(contract.AccountKey("acc_test"), time.Now(), []Trade{row}, cal, StatsQuery{Days: 1}, true)
	if !errors.Is(err, ErrDataIncomplete) {
		t.Fatalf("err = %v, want ErrDataIncomplete", err)
	}
}
