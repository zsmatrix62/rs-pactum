package pricing

import (
	"math"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

// resolveQuantity computes the order quantity for shares/amount and validates board lot rules.
func resolveQuantity(in PlanInput, limitPrice contract.PriceCents) (contract.Shares, *Reject) {
	if limitPrice <= 0 {
		return 0, &Reject{Code: contract.ReasonInvalidQuantity, Detail: "non-positive limit price"}
	}
	if in.Quantity.Value <= 0 {
		return 0, &Reject{Code: contract.ReasonInvalidQuantity}
	}
	var qty int64
	switch in.Quantity.Unit {
	case contract.QuantityShares:
		qty = in.Quantity.Value
	case contract.QuantityAmount:
		raw := in.Quantity.Value / int64(limitPrice)
		switch in.Meta.Board {
		case BoardMain, BoardGEM:
			qty = (raw / 100) * 100
		case BoardSTAR:
			if raw < 200 {
				return 0, &Reject{Code: contract.ReasonInvalidQuantity}
			}
			qty = raw
		case BoardBSE:
			if raw < 100 {
				return 0, &Reject{Code: contract.ReasonInvalidQuantity}
			}
			qty = raw
		default:
			return 0, &Reject{Code: contract.ReasonInvalidQuantity}
		}
	default:
		return 0, &Reject{Code: contract.ReasonInvalidQuantity}
	}
	if qty <= 0 {
		return 0, &Reject{Code: contract.ReasonInvalidQuantity}
	}
	if in.Side == contract.DirectionBuy {
		if !validStandardQty(in.Meta.Board, contract.DirectionBuy, qty) {
			return 0, &Reject{Code: contract.ReasonInvalidQuantity}
		}
	} else {
		if !validStandardQty(in.Meta.Board, contract.DirectionSell, qty) {
			// Odd-lot sell is allowed only for the entire sellable balance and capability.
			if !(in.Limits.OddLotSellAllowed && int64(in.Limits.Sellable) == qty) {
				return 0, &Reject{Code: contract.ReasonInvalidQuantity}
			}
		}
	}
	if qty > math.MaxInt64 || qty > int64(math.MaxInt64) {
		return 0, &Reject{Code: contract.ReasonInvalidQuantity}
	}
	return contract.Shares(qty), nil
}

func checkLimits(in PlanInput, plan *OrderPlan) *Reject {
	qty := int64(plan.Qty)
	price := int64(plan.LimitPrice)
	if qty <= 0 || price <= 0 {
		return &Reject{Code: contract.ReasonInvalidQuantity}
	}
	if qty > math.MaxInt64/price {
		return &Reject{Code: contract.ReasonInvalidQuantity, Detail: "estimated amount overflow"}
	}
	est := qty * price
	plan.EstAmountCents = contract.MoneyCents(est)
	if in.Side == contract.DirectionBuy {
		if in.Limits.CashCents < 0 {
			return &Reject{Code: contract.ReasonInsufficientFunds}
		}
		if int64(in.Limits.CashCents) < est {
			return &Reject{Code: contract.ReasonInsufficientFunds}
		}
	} else {
		if in.Limits.Sellable < 0 || int64(in.Limits.Sellable) < qty {
			return &Reject{Code: contract.ReasonInsufficientSellable}
		}
	}
	return nil
}
