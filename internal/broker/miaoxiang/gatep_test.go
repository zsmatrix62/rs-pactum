package miaoxiang

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestSnapshotRichMetadata(t *testing.T) {
	raw := `{"availBalance":43533.91,"totalAssets":105144.69,"totalPosValue":61610.68,"totalProfit":13989.13,"posCount":1,"posList":[{"secCode":"002935","secName":"天奥电子","count":1300,"availCount":100,"priceDec":2,"price":1672,"dayProfit":12.34}]}`
	var data PositionsData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	a := NewAdapter(Config{})
	snap, err := a.snapshotFromData(&data)
	if err != nil {
		t.Fatal(err)
	}
	if snap.CashCents != 4353391 {
		t.Fatalf("cash = %d", snap.CashCents)
	}
	if snap.TotalAssetsCents == nil || *snap.TotalAssetsCents != 10514469 {
		t.Fatalf("total assets = %v", snap.TotalAssetsCents)
	}
	if snap.MarketValueCents == nil || *snap.MarketValueCents != 6161068 {
		t.Fatalf("market value = %v", snap.MarketValueCents)
	}
	if snap.FloatingPnLCents == nil || *snap.FloatingPnLCents != 1398913 {
		t.Fatalf("floating = %v", snap.FloatingPnLCents)
	}
	if snap.TodayPnLCents == nil || *snap.TodayPnLCents != 1234 {
		t.Fatalf("today = %v", snap.TodayPnLCents)
	}
	if len(snap.Positions) != 1 {
		t.Fatalf("positions = %d", len(snap.Positions))
	}
	p := snap.Positions[0]
	if p.Symbol != "002935.SZ" || p.Name != "天奥电子" || p.TotalQty != 1300 || p.SellableQty != 100 {
		t.Fatalf("pos = %+v", p)
	}
	if p.LastPriceMicros == nil || *p.LastPriceMicros != 16720000 {
		t.Fatalf("last = %v", p.LastPriceMicros)
	}
	if p.MarketValueCents == nil || *p.MarketValueCents != 2173600 {
		t.Fatalf("market value = %v", p.MarketValueCents)
	}
	if p.TodayPnLCents == nil || *p.TodayPnLCents != 1234 {
		t.Fatalf("day pnl = %v", p.TodayPnLCents)
	}
	if p.CostPriceMicros != nil || p.PositionPnLCents != nil {
		t.Fatalf("unsupported fields must be nil: %+v", p)
	}
}

func TestMapOrderEnrichedFields(t *testing.T) {
	raw := `{"id":"ORD-1","secCode":"002935","secName":"天奥电子","status":4,"drt":1,"priceDec":2,"price":1673,"count":300,"tradeCount":300,"tradePrice":1672,"time":1798690000}`
	var o Order
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatal(err)
	}
	ro, ok := mapOrder(o)
	if !ok {
		t.Fatal("mapOrder failed")
	}
	if ro.Name != "天奥电子" || ro.Side != broker.SideBuy || ro.Status != broker.StatusFilled {
		t.Fatalf("ro = %+v", ro)
	}
	if ro.LimitPriceMicros == nil || *ro.LimitPriceMicros != 16730000 {
		t.Fatalf("limit micros = %v", ro.LimitPriceMicros)
	}
	if ro.AvgPriceMicros == nil || *ro.AvgPriceMicros != 16720000 {
		t.Fatalf("avg micros = %v", ro.AvgPriceMicros)
	}
	if ro.UpdatedAt == nil || !ro.UpdatedAt.Equal(time.Unix(1798690000, 0).In(beijingLocation)) {
		t.Fatalf("updated = %v", ro.UpdatedAt)
	}
}

func TestSnapshotDayPnLPartialMissingIsNull(t *testing.T) {
	raw := `{"availBalance":1,"posList":[{"secCode":"600000","secName":"甲","count":100,"availCount":100,"priceDec":2,"price":1000,"dayProfit":1.23},{"secCode":"000001","secName":"乙","count":100,"availCount":100,"priceDec":2,"price":1000}]}`
	var data PositionsData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	a := NewAdapter(Config{})
	snap, err := a.snapshotFromData(&data)
	if err != nil {
		t.Fatal(err)
	}
	if snap.TodayPnLCents != nil {
		t.Fatalf("partial dayProfit must not be summed as total: %d", *snap.TodayPnLCents)
	}
	if len(snap.Positions) != 2 || snap.Positions[0].TodayPnLCents == nil || *snap.Positions[0].TodayPnLCents != 123 {
		t.Fatalf("positions = %+v", snap.Positions)
	}
}
