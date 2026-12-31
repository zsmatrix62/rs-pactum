package pricing

import (
	"math"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func ceilMulDiv(a, b, d int64) (int64, bool) {
	if a < 0 || b < 0 || d <= 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > (math.MaxInt64-(d-1))/b {
		return 0, false
	}
	return (a*b + d - 1) / d, true
}

func floorMulDiv(a, b, d int64) (int64, bool) {
	if a < 0 || b < 0 || d <= 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > math.MaxInt64/b {
		return 0, false
	}
	return (a * b) / d, true
}

func checkPriceRange(price, limitDown, limitUp contract.PriceCents) bool {
	return price >= 1 && price >= limitDown && price <= limitUp
}

// protectedPrice computes the final limit price and audit inputs.
// It returns a Reject for invalid quote/meta/price; it does not check quantity/limits.
func protectedPrice(in PlanInput, limitUp, limitDown contract.PriceCents) (OrderPlan, *Reject) {
	out := OrderPlan{LimitUp: limitUp, LimitDown: limitDown}
	last := in.Quote.Last
	side := in.Side

	switch in.Price.Mode {
	case contract.PriceLimit:
		p := in.Price.LimitPriceCents
		if p <= 0 {
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "limit_price must be positive"}
		}
		if !checkPriceRange(p, limitDown, limitUp) {
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit}
		}
		out.LimitPrice = p
		return out, nil

	case contract.PriceOpponent:
		var anchor contract.PriceCents
		if side == contract.DirectionBuy {
			anchor = in.Quote.Ask1
		} else {
			anchor = in.Quote.Bid1
		}
		if anchor <= 0 {
			return out, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "opponent anchor missing"}
		}
		out.ReferencePrice = anchor
		var delta contract.PriceCents
		if in.Price.Slippage == nil {
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "slippage missing"}
		}
		switch in.Price.Slippage.Type {
		case contract.SlippageNone:
			delta = 0
		case contract.SlippageBps:
			d, ok := ceilMulDiv(int64(anchor), in.Price.Slippage.Value, 10000)
			if !ok {
				return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "bps overflow"}
			}
			if d < 1 {
				d = 1
			}
			delta = contract.PriceCents(d)
		case contract.SlippageAmountCents:
			delta = contract.PriceCents(in.Price.Slippage.Value)
		default:
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "invalid slippage"}
		}
		out.DeltaCents = delta
		var raw contract.PriceCents
		if side == contract.DirectionBuy {
			if int64(anchor) > math.MaxInt64-int64(delta) {
				return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "price overflow"}
			}
			raw = anchor + delta
		} else {
			if int64(anchor)-int64(delta) < 1 {
				raw = 1
			} else {
				raw = anchor - delta
			}
		}
		price := raw
		if cageEligible(in.Meta.Board) {
			if side == contract.DirectionBuy {
				upper, ok := floorMulDiv(int64(anchor), 10200, 10000)
				if !ok || upper <= 0 {
					return out, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "cage overflow"}
				}
				cu := contract.PriceCents(upper)
				out.CageUpper = &cu
				if price > cu {
					price = cu
				}
			} else {
				lower, ok := ceilMulDiv(int64(anchor), 9800, 10000)
				if !ok || lower <= 0 {
					return out, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "cage overflow"}
				}
				cl := contract.PriceCents(lower)
				out.CageLower = &cl
				if price < cl {
					price = cl
				}
			}
		}
		if side == contract.DirectionBuy {
			if price > limitUp {
				price = limitUp
			}
		} else {
			if price < limitDown {
				price = limitDown
			}
		}
		if !checkPriceRange(price, limitDown, limitUp) {
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit}
		}
		out.LimitPrice = price
		return out, nil

	case contract.PriceMarketProtection:
		price := limitUp
		if side == contract.DirectionBuy {
			if cageEligible(in.Meta.Board) {
				ref := in.Quote.Ask1
				if ref <= 0 {
					ref = last
				}
				upper, ok := floorMulDiv(int64(ref), 10200, 10000)
				if !ok || upper <= 0 {
					return out, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "cage overflow"}
				}
				cu := contract.PriceCents(upper)
				out.CageUpper = &cu
				if cu < price {
					price = cu
				}
			}
		} else {
			price = limitDown
			if cageEligible(in.Meta.Board) {
				ref := in.Quote.Bid1
				if ref <= 0 {
					ref = last
				}
				lower, ok := ceilMulDiv(int64(ref), 9800, 10000)
				if !ok || lower <= 0 {
					return out, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "cage overflow"}
				}
				cl := contract.PriceCents(lower)
				out.CageLower = &cl
				if cl > price {
					price = cl
				}
			}
		}
		if !checkPriceRange(price, limitDown, limitUp) {
			return out, &Reject{Code: contract.ReasonPriceOutOfLimit}
		}
		out.LimitPrice = price
		return out, nil

	default:
		return out, &Reject{Code: contract.ReasonPriceOutOfLimit, Detail: "invalid price mode"}
	}
}
