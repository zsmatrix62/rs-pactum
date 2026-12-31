package pricing

import "github.com/zsmatrix62/rs-pactum/internal/contract"

type Board string

const (
	BoardMain Board = "main"
	BoardGEM  Board = "gem"
	BoardSTAR Board = "star"
	BoardBSE  Board = "bse"
)

type SecurityMeta struct {
	Board         Board
	TickCents     contract.PriceCents
	IsST          bool
	PreCloseCents contract.PriceCents
}

type Quote struct {
	Last      contract.PriceCents
	Ask1      contract.PriceCents
	Bid1      contract.PriceCents
	Suspended *bool
}

type AccountLimits struct {
	CashCents         contract.MoneyCents
	Sellable          contract.Shares
	OddLotSellAllowed bool
}

type PlanInput struct {
	Side     contract.Direction
	Quantity contract.Quantity
	Price    contract.Price
	Meta     SecurityMeta
	Quote    Quote
	Limits   AccountLimits
}

type OrderPlan struct {
	Qty            contract.Shares
	LimitPrice     contract.PriceCents
	ReferencePrice contract.PriceCents
	DeltaCents     contract.PriceCents
	CageLower      *contract.PriceCents
	CageUpper      *contract.PriceCents
	LimitUp        contract.PriceCents
	LimitDown      contract.PriceCents
	EstAmountCents contract.MoneyCents
}

type Reject struct {
	Code   contract.ReasonCode
	Detail string
}
