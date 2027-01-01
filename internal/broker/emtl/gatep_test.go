package emtl

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestSnapshotRichMetadata(t *testing.T) {
	body := `{"Status":0,"Data":[{"RMBZzc":"105144.69","Zzc":"105144.69","Kyzj":"43533.91","Zxsz":"105144.57","totalSecMkval":"61610.68","Dryk":"","Ljyk":"13989.13","positions":[{"Zqdm":"002935","Zqmc":"天奥电子","Market":"SA","Zqsl":"1300","Kysl":"1300","Zxsz":"21736.00","Zxjg":"16.720","Cbjg":"16.076","Ckyk":"837.00","Dryk":""},{"Zqdm":"920019","Zqmc":"铜冠矿建","Market":"B","Zqsl":"100","Kysl":"100","Zxsz":"1000.00","Zxjg":"10.000","Cbjg":"9.000","Ckyk":"100.00"}]}]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	snap, err := a.Snapshot(context.Background())
	requireNoError(t, err)
	if snap.CashCents != 4353391 {
		t.Fatalf("cash = %d", snap.CashCents)
	}
	if snap.TotalAssetsCents == nil || *snap.TotalAssetsCents != 10514469 {
		t.Fatalf("total assets = %v", snap.TotalAssetsCents)
	}
	if snap.MarketValueCents == nil || *snap.MarketValueCents != 6161068 {
		t.Fatalf("market value = %v", snap.MarketValueCents)
	}
	if snap.TodayPnLCents != nil {
		t.Fatalf("empty Dryk must be nil, got %d", *snap.TodayPnLCents)
	}
	if snap.FloatingPnLCents == nil || *snap.FloatingPnLCents != 93700 {
		t.Fatalf("floating pnl = %v", snap.FloatingPnLCents)
	}
	if len(snap.Positions) != 2 {
		t.Fatalf("positions = %d", len(snap.Positions))
	}
	p := snap.Positions[0]
	if p.Symbol != "002935.SZ" || p.Name != "天奥电子" || p.MarketValueCents == nil || *p.MarketValueCents != 2173600 {
		t.Fatalf("pos0 = %+v", p)
	}
	if p.CostPriceMicros == nil || *p.CostPriceMicros != 16076000 {
		t.Fatalf("cost = %v", p.CostPriceMicros)
	}
	if p.LastPriceMicros == nil || *p.LastPriceMicros != 16720000 {
		t.Fatalf("last = %v", p.LastPriceMicros)
	}
	if p.PositionPnLCents == nil || *p.PositionPnLCents != 83700 || p.TodayPnLCents != nil {
		t.Fatalf("pnl = %+v", p)
	}
	if snap.Positions[1].Symbol != "920019.BJ" {
		t.Fatalf("BJ symbol = %q", snap.Positions[1].Symbol)
	}
}

func TestHistoryOrdersSidesBJAndLimitMicros(t *testing.T) {
	rows := []string{
		`{"Wtrq":"20261231","Wtsj":"14454220","Wtsj2":"144542","Wtbh":"1137401","Zqdm":"920019","Zqmc":"铜冠矿建","Market":"B","Mmlb":"3m","Mmlb_bs":"B","Mmsm":"盘后定价买","Wtjg":"10.500","Wtsl":"300","Wtzt":"已成","Cjsl":"300","Cjjg":"10.500"}`,
		`{"Wtrq":"20261231","Wtsj":"144600","Wtbh":"9","Zqdm":"601088","Zqmc":"中国神华","Market":"HA","Mmlb":"U","Mmsm":"指定交易","Wtjg":"0","Wtsl":"1","Wtzt":"已成"}`,
	}
	body := `{"Status":0,"Data":[` + strings.Join(rows, ",") + `]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	from := time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local)
	to := from
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 2 {
		t.Fatalf("list = %+v", list)
	}
	first := list.Items[0]
	if first.Side != broker.SideBuy || first.Symbol != "920019.BJ" || first.Name != "铜冠矿建" {
		t.Fatalf("first = %+v", first)
	}
	if first.LimitPriceMicros == nil || *first.LimitPriceMicros != 10500000 {
		t.Fatalf("limit micros = %v", first.LimitPriceMicros)
	}
	if first.AvgPriceMicros == nil || *first.AvgPriceMicros != 10500000 {
		t.Fatalf("avg micros = %v", first.AvgPriceMicros)
	}
	if first.UpdatedAt == nil || !first.UpdatedAt.Equal(first.OrderTime) {
		t.Fatalf("updatedAt = %v orderTime = %v", first.UpdatedAt, first.OrderTime)
	}
	if list.Items[1].Side != broker.SideOther {
		t.Fatalf("designated trade side = %q", list.Items[1].Side)
	}
}

func TestHistoryTradesWtrqFallbackFeesAndMissingCjbh(t *testing.T) {
	rows := []string{
		`{"Cjrq":"20261231","Cjsj":"145224","Cjbh":"0102000055073565","Wtbh":"1137401","Zqdm":"002935","Zqmc":"天奥电子","Market":"SA","Mmlb":"B","Mmlb_bs":"B","Mmsm":"证券买入","Cjjg":"16.7300","Cjsl":"300","Cjje":"5019.00","Sxf":"5.00","Yhs":"0.00","Ghf":"0.00","Jygf":"0.00","Zgf":"0.00","Jsf":"0.00","Qsf":"0.00","Qtf":"0.00","Qtfy":"0.00"}`,
		`{"Cjrq":"20261231","Cjsj":"150000","Wtbh":"0","Zqdm":"920076","Zqmc":"某北交","Market":"B","Mmlb":"8B","Mmlb_bs":"B","Cjjg":"10.7600","Cjsl":"100","Cjje":"1076.00","Sxf":"5.00","Yhs":"0.54","Ghf":"0.01","Jygf":"0.00","Zgf":"0.00","Jsf":"0.00","Qsf":"0.00","Qtfy":"0.00"}`,
	}
	body := `{"Status":0,"Data":[` + strings.Join(rows, ",") + `]}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	from := time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local)
	to := from
	list, err := a.Trades(context.Background(), broker.TradeQuery{From: &from, To: &to})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 2 {
		t.Fatalf("list = %+v", list)
	}
	f1 := list.Items[0]
	if f1.Ref.ID != "20261231_1137401" || f1.TradeID != "0102000055073565" || f1.BrokerTradeNo != "0102000055073565" {
		t.Fatalf("f1 = %+v", f1)
	}
	if f1.Symbol != "002935.SZ" || f1.Name != "天奥电子" || f1.Side != broker.SideBuy {
		t.Fatalf("f1 meta = %+v", f1)
	}
	if f1.PriceMicros != 16730000 || f1.Qty != 300 || f1.AmountCents == nil || *f1.AmountCents != 501900 {
		t.Fatalf("f1 values = %+v", f1)
	}
	if f1.Fees == nil || f1.Fees.TotalCents == nil || *f1.Fees.TotalCents != 500 || f1.Fees.CommissionCents == nil || *f1.Fees.CommissionCents != 500 {
		t.Fatalf("f1 fees = %+v", f1.Fees)
	}
	f2 := list.Items[1]
	if f2.Symbol != "920076.BJ" || f2.BrokerTradeNo != "" || !strings.HasPrefix(f2.TradeID, "~") {
		t.Fatalf("f2 = %+v", f2)
	}
	if f2.Fees == nil || f2.Fees.TotalCents == nil || *f2.Fees.TotalCents != 555 {
		t.Fatalf("f2 fees = %+v", f2.Fees)
	}
	if f2.Fees.StampTaxCents == nil || *f2.Fees.StampTaxCents != 54 || f2.Fees.TransferFeeCents == nil || *f2.Fees.TransferFeeCents != 1 {
		t.Fatalf("f2 fee parts = %+v", f2.Fees)
	}
}

func historyRowsForDay(date string, start, count int) []string {
	rows := make([]string, 0, count)
	for i := start; i < start+count; i++ {
		rows = append(rows, fmt.Sprintf(`{"Wtrq":"%s","Wtsj":"100000","Wtbh":"%d","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已成"}`, date, i))
	}
	return rows
}

func TestHistoryOrdersRecursiveSplitAtUpstreamCap(t *testing.T) {
	day1 := historyRowsForDay("20260101", 0, 600)
	day2 := historyRowsForDay("20260102", 600, 600)
	all := append(append([]string{}, day1...), day2...)
	handler := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		st, et := r.Form.Get("st"), r.Form.Get("et")
		max, _ := strconv.Atoi(r.Form.Get("qqhs"))
		var rows []string
		switch {
		case st == "2026-01-01" && et == "2026-01-02":
			rows = all
		case st == "2026-01-01" && et == "2026-01-01":
			rows = day1
		case st == "2026-01-02" && et == "2026-01-02":
			rows = day2
		}
		if len(rows) > max {
			rows = rows[:max]
		}
		writeJSON(w, `{"Status":0,"Data":[`+strings.Join(rows, ",")+`]}`)
	}
	a, _, log := newSeededAdapter(t, handler, "K1")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to, Limit: 10000})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 1200 {
		t.Fatalf("len=%d complete=%v", len(list.Items), list.Complete)
	}
	if len(log.all()) < 3 {
		t.Fatalf("expected split requests, got %d", len(log.all()))
	}
	seen := map[string]struct{}{}
	for _, it := range list.Items {
		seen[it.Ref.ID] = struct{}{}
	}
	if len(seen) != 1200 {
		t.Fatalf("unique = %d", len(seen))
	}
}

func TestHistoryOrdersCountTruncationRecoversBySplitting(t *testing.T) {
	day1 := historyRowsForDay("20260101", 0, 5)
	day2 := historyRowsForDay("20260102", 5, 5)
	all := append(append([]string{}, day1...), day2...)
	handler := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		st, et := r.Form.Get("st"), r.Form.Get("et")
		switch {
		case st == "2026-01-01" && et == "2026-01-02":
			writeJSON(w, `{"Status":0,"Count":10,"Data":[`+strings.Join(all[:3], ",")+`]}`)
		case st == "2026-01-01" && et == "2026-01-01":
			writeJSON(w, `{"Status":0,"Count":5,"Data":[`+strings.Join(day1, ",")+`]}`)
		case st == "2026-01-02" && et == "2026-01-02":
			writeJSON(w, `{"Status":0,"Count":5,"Data":[`+strings.Join(day2, ",")+`]}`)
		default:
			writeJSON(w, `{"Status":0,"Data":[]}`)
		}
	}
	a, _, _ := newSeededAdapter(t, handler, "K1")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &to, Limit: 10000})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 10 {
		t.Fatalf("len=%d complete=%v", len(list.Items), list.Complete)
	}
}

func TestHistoryOrdersLeafCountTruncationStaysIncomplete(t *testing.T) {
	row := `{"Wtrq":"20260101","Wtsj":"100000","Wtbh":"1","Zqdm":"002398","Mmlb":"B","Wtsl":"100","Wtzt":"已成"}`
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0,"Count":10,"Data":[`+row+`]}`)
	}, "K1")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	list, err := a.Orders(context.Background(), broker.OrderQuery{From: &from, To: &from, Limit: 10000})
	requireNoError(t, err)
	if list.Complete || len(list.Items) != 1 {
		t.Fatalf("leaf truncation must stay incomplete: %+v", list)
	}
}

func historyTradeRowsForDay(date string, start, count int) []string {
	rows := make([]string, 0, count)
	for i := start; i < start+count; i++ {
		rows = append(rows, fmt.Sprintf(`{"Cjrq":"%s","Cjsj":"100000","Cjbh":"T%d","Wtbh":"%d","Zqdm":"002398","Market":"SA","Mmlb":"B","Cjjg":"3.720","Cjsl":"100"}`, date, i, i))
	}
	return rows
}

func TestHistoryTradesRecursiveSplitAtUpstreamCap(t *testing.T) {
	day1 := historyTradeRowsForDay("20260101", 0, 550)
	day2 := historyTradeRowsForDay("20260102", 550, 550)
	all := append(append([]string{}, day1...), day2...)
	handler := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		st, et := r.Form.Get("st"), r.Form.Get("et")
		max, _ := strconv.Atoi(r.Form.Get("qqhs"))
		var rows []string
		switch {
		case st == "2026-01-01" && et == "2026-01-02":
			rows = all
		case st == "2026-01-01" && et == "2026-01-01":
			rows = day1
		case st == "2026-01-02" && et == "2026-01-02":
			rows = day2
		}
		if len(rows) > max {
			rows = rows[:max]
		}
		writeJSON(w, `{"Status":0,"Data":[`+strings.Join(rows, ",")+`]}`)
	}
	a, _, _ := newSeededAdapter(t, handler, "K1")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	list, err := a.Trades(context.Background(), broker.TradeQuery{From: &from, To: &to, Limit: 10000})
	requireNoError(t, err)
	if !list.Complete || len(list.Items) != 1100 {
		t.Fatalf("len=%d complete=%v", len(list.Items), list.Complete)
	}
}

func TestTradeFeesMissingOtherKeepsTotalNull(t *testing.T) {
	row := TradeRow{
		Cjrq: StringLike("20261231"), Cjsj: StringLike("145224"), Cjbh: StringLike("T1"),
		Wtbh: StringLike("1"), Zqdm: StringLike("002398"), Market: StringLike("SA"),
		Mmlb: StringLike("B"), Cjjg: StringLike("3.720"), Cjsl: StringLike("100"),
		Sxf: StringLike("5.00"), Yhs: StringLike("0.00"), Ghf: StringLike("0.00"),
	}
	fill, ok := remoteFillFromRow(row)
	if !ok {
		t.Fatal("row should parse")
	}
	if fill.Fees == nil || fill.Fees.CommissionCents == nil || *fill.Fees.CommissionCents != 500 {
		t.Fatalf("fees = %+v", fill.Fees)
	}
	if fill.Fees.OtherFeeCents != nil || fill.Fees.TotalCents != nil {
		t.Fatalf("missing optional other fees must not fabricate total: %+v", fill.Fees)
	}
}

func TestDeriveSymbolBJAndShanghaiBFallback(t *testing.T) {
	if s, ok := deriveSymbol("920019", ""); !ok || s != "920019.BJ" {
		t.Fatalf("920019 = %q %v", s, ok)
	}
	if s, ok := deriveSymbol("900901", ""); !ok || s != "900901.SH" {
		t.Fatalf("900901 = %q %v", s, ok)
	}
	if s, ok := deriveSymbol("900901", "B"); !ok || s != "900901.BJ" {
		t.Fatalf("market B override = %q %v", s, ok)
	}
}
