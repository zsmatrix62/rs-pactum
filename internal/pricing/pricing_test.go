package pricing

import (
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func ptrBool(v bool) *bool { return &v }

func baseInput() PlanInput {
	return PlanInput{
		Side:     contract.DirectionBuy,
		Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: 100},
		Price:    contract.Price{Mode: contract.PriceLimit, LimitPriceCents: 1000},
		Meta:     SecurityMeta{Board: BoardMain, TickCents: 1, PreCloseCents: 1000},
		Quote:    Quote{Last: 1000, Ask1: 1001, Bid1: 999, Suspended: ptrBool(false)},
		Limits:   AccountLimits{CashCents: 1000000, Sellable: 1000, OddLotSellAllowed: true},
	}
}

func TestLimitsAndPriceModes(t *testing.T) {
	// Limit mode accepted inside limit range; PreClose 10.00 -> up 11.00/down 9.00.
	in := baseInput()
	plan, rej := Plan(in)
	if rej != nil || plan.LimitPrice != 1000 || plan.LimitUp != 1100 || plan.LimitDown != 900 {
		t.Fatalf("limit plan=%+v rej=%+v", plan, rej)
	}
	// Limit above limit up rejected.
	in.Price.LimitPriceCents = 1101
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonPriceOutOfLimit {
		t.Fatalf("expected price out of limit, got %+v", rej)
	}
	// Last at limit up blocks buy.
	in = baseInput()
	in.Quote.Last = 1100
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonLimitUpNoChase {
		t.Fatalf("expected limit-up no chase, got %+v", rej)
	}
	// Sell at limit down blocked.
	in = baseInput()
	in.Side = contract.DirectionSell
	in.Quote.Last = 900
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonLimitDownNoSell {
		t.Fatalf("expected limit-down no sell, got %+v", rej)
	}
	// Opponent with bps and STAR cage.
	in = baseInput()
	in.Meta.Board = BoardSTAR
	in.Quantity.Value = 200
	in.Price = contract.Price{Mode: contract.PriceOpponent, Slippage: &contract.Slippage{Type: contract.SlippageBps, Value: 100}}
	in.Quote.Ask1 = 1000
	plan, rej = Plan(in)
	if rej != nil || plan.LimitPrice != 1010 {
		t.Fatalf("opponent star plan=%+v rej=%+v", plan, rej)
	}
	// market_protection STAR buy uses min(limitUp, cage upper based on ask).
	in = baseInput()
	in.Meta.Board = BoardSTAR
	in.Quantity.Value = 200
	in.Price = contract.Price{Mode: contract.PriceMarketProtection}
	in.Quote.Ask1 = 1000
	plan, rej = Plan(in)
	if rej != nil || plan.LimitPrice != 1020 {
		t.Fatalf("market protection plan=%+v rej=%+v", plan, rej)
	}
}

func TestTickAndQuoteAndSuspended(t *testing.T) {
	in := baseInput()
	in.Meta.TickCents = 10
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonUnsupportedTickSize {
		t.Fatal("expected unsupported tick")
	}
	in = baseInput()
	in.Quote.Suspended = nil
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonQuoteUnavailable {
		t.Fatal("expected quote unavailable")
	}
	in = baseInput()
	in.Quote.Suspended = ptrBool(true)
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonSuspended {
		t.Fatal("expected suspended")
	}
}

func TestQuantityRules(t *testing.T) {
	in := baseInput()
	// Main board 150 shares invalid.
	in.Quantity.Value = 150
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonInvalidQuantity {
		t.Fatal("expected invalid qty")
	}
	// Odd lot sell allowed only when OddLotSellAllowed and full sellable.
	in = baseInput()
	in.Side = contract.DirectionSell
	in.Quantity.Value = 150
	in.Limits.Sellable = 150
	if _, rej := Plan(in); rej != nil {
		t.Fatalf("odd lot sell should pass: %+v", rej)
	}
	in.Limits.OddLotSellAllowed = false
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonInvalidQuantity {
		t.Fatal("odd lot disabled should reject")
	}
	// Amount converted at final price, main board floors to 100 shares.
	in = baseInput()
	in.Quantity = contract.Quantity{Unit: contract.QuantityAmount, Value: 100000} // 1000.00 yuan / 10.00 = 100 shares
	plan, rej := Plan(in)
	if rej != nil || plan.Qty != 100 {
		t.Fatalf("amount plan=%+v rej=%+v", plan, rej)
	}
	// Insufficient funds / sellable.
	in = baseInput()
	in.Limits.CashCents = 99999
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonInsufficientFunds {
		t.Fatal("expected insufficient funds")
	}
	in = baseInput()
	in.Side = contract.DirectionSell
	in.Limits.Sellable = 99
	if _, rej := Plan(in); rej == nil || rej.Code != contract.ReasonInsufficientSellable {
		t.Fatal("expected insufficient sellable")
	}
}

func FuzzPlan(f *testing.F) {
	f.Add(int64(1000), int64(1000), int64(100), int64(100), int64(1000000), int64(1000), uint8(0))
	f.Add(int64(1000), int64(0), int64(200), int64(100000), int64(0), int64(0), uint8(3))
	f.Fuzz(func(t *testing.T, last, ask, qty, preclose, cash, sellable int64, mode uint8) {
		if preclose <= 0 || preclose > 1_000_000_000 || last < 0 || last > 1_000_000_000 || ask < 0 || ask > 1_000_000_000 {
			return
		}
		if qty < -1000 || qty > 1_000_000_000 {
			return
		}
		in := PlanInput{
			Side:     contract.DirectionBuy,
			Quantity: contract.Quantity{Unit: contract.QuantityShares, Value: qty},
			Price:    contract.Price{Mode: contract.PriceLimit, LimitPriceCents: contract.PriceCents(last)},
			Meta:     SecurityMeta{Board: BoardMain, TickCents: 1, PreCloseCents: contract.PriceCents(preclose)},
			Quote:    Quote{Last: contract.PriceCents(last), Ask1: contract.PriceCents(ask), Bid1: contract.PriceCents(ask), Suspended: ptrBool(false)},
			Limits:   AccountLimits{CashCents: contract.MoneyCents(cash), Sellable: contract.Shares(sellable), OddLotSellAllowed: true},
		}
		if mode%3 == 1 {
			in.Price = contract.Price{Mode: contract.PriceOpponent, Slippage: &contract.Slippage{Type: contract.SlippageBps, Value: int64(mode)*10 + 1}}
		} else if mode%3 == 2 {
			in.Price = contract.Price{Mode: contract.PriceMarketProtection}
		}
		plan, rej := Plan(in)
		if rej == nil {
			if plan.LimitPrice < plan.LimitDown || plan.LimitPrice > plan.LimitUp || plan.LimitPrice < 1 {
				t.Fatalf("invalid plan price: %+v", plan)
			}
			if plan.Qty <= 0 {
				t.Fatalf("non-positive qty: %+v", plan)
			}
		}
	})
}
