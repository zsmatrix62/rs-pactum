package pricing

import (
	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

// Plan is the single exported entry point for quote validation, protected price,
// quantity and account-limit checks.
func Plan(in PlanInput) (OrderPlan, *Reject) {
	meta := in.Meta
	if meta.TickCents != 1 {
		return OrderPlan{}, &Reject{Code: contract.ReasonUnsupportedTickSize}
	}
	if in.Quote.Suspended == nil {
		return OrderPlan{}, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "suspended flag missing"}
	}
	if *in.Quote.Suspended {
		return OrderPlan{}, &Reject{Code: contract.ReasonSuspended}
	}
	if in.Quote.Last <= 0 {
		return OrderPlan{}, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "last price missing"}
	}
	limitUp, limitDown, ok := PriceLimits(meta)
	if !ok {
		return OrderPlan{}, &Reject{Code: contract.ReasonQuoteUnavailable, Detail: "limit prices unavailable"}
	}
	// Fixed limit-up no chase / limit-down no sell protection.
	if in.Side == contract.DirectionBuy && in.Quote.Last >= limitUp {
		return OrderPlan{}, &Reject{Code: contract.ReasonLimitUpNoChase}
	}
	if in.Side == contract.DirectionSell && in.Quote.Last <= limitDown {
		return OrderPlan{}, &Reject{Code: contract.ReasonLimitDownNoSell}
	}
	plan, rej := protectedPrice(in, limitUp, limitDown)
	if rej != nil {
		return OrderPlan{}, rej
	}
	qty, rej := resolveQuantity(in, plan.LimitPrice)
	if rej != nil {
		return OrderPlan{}, rej
	}
	plan.Qty = qty
	if rej := checkLimits(in, &plan); rej != nil {
		return OrderPlan{}, rej
	}
	return plan, nil
}
