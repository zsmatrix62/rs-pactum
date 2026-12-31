package pricing

import (
	"math"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

// LimitBps returns the daily price-limit coefficient in basis points.
func LimitBps(board Board, isST bool) int64 {
	switch board {
	case BoardMain:
		if isST {
			return 500
		}
		return 1000
	case BoardGEM:
		return 2000
	case BoardSTAR:
		return 2000
	case BoardBSE:
		return 3000
	}
	return 0
}

func cageEligible(board Board) bool { return board == BoardSTAR || board == BoardGEM }

// PriceLimits computes half-up limit up/down cents.
func PriceLimits(meta SecurityMeta) (up, down contract.PriceCents, ok bool) {
	if meta.PreCloseCents <= 0 {
		return 0, 0, false
	}
	bps := LimitBps(meta.Board, meta.IsST)
	if bps <= 0 {
		return 0, 0, false
	}
	pre := int64(meta.PreCloseCents)
	if pre > (math.MaxInt64-5000)/(10000+bps) || pre > (math.MaxInt64-5000)/(10000-bps) {
		return 0, 0, false
	}
	up = contract.PriceCents((pre*(10000+bps) + 5000) / 10000)
	down = contract.PriceCents((pre*(10000-bps) + 5000) / 10000)
	if up <= 0 || down < 0 || down > up {
		return 0, 0, false
	}
	return up, down, true
}

// LotRule describes board quantity constraints.
type LotRule struct {
	BuyMin   int64
	BuyStep  int64 // 0 means 1-share increments above minimum
	SellMin  int64
	SellStep int64
}

func RuleFor(board Board) LotRule {
	switch board {
	case BoardSTAR:
		return LotRule{BuyMin: 200, BuyStep: 0, SellMin: 200, SellStep: 0}
	case BoardBSE:
		return LotRule{BuyMin: 100, BuyStep: 0, SellMin: 100, SellStep: 0}
	default: // Main / GEM
		return LotRule{BuyMin: 100, BuyStep: 100, SellMin: 100, SellStep: 100}
	}
}

func validStandardQty(board Board, side contract.Direction, qty int64) bool {
	if qty <= 0 {
		return false
	}
	r := RuleFor(board)
	if side == contract.DirectionBuy {
		if qty < r.BuyMin {
			return false
		}
		if r.BuyStep > 0 && qty%r.BuyStep != 0 {
			return false
		}
		return true
	}
	if qty < r.SellMin {
		return false
	}
	if r.SellStep > 0 && qty%r.SellStep != 0 {
		return false
	}
	return true
}
