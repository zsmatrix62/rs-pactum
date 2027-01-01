package portfolio

import (
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

var (
	ErrUnsupported         = errors.New("capability unsupported")
	ErrDataIncomplete      = errors.New("broker data incomplete")
	ErrCalendarUnavailable = errors.New("trading calendar unavailable")
)

type Snapshot struct {
	AccountKey       contract.AccountKey
	AsOf             time.Time
	TotalAssetsCents *int64
	CashCents        int64
	MarketValueCents *int64
	TodayPnLCents    *int64
	FloatingPnLCents *int64
	Positions        []Position
}

type Position struct {
	Symbol           broker.Symbol
	Name             string
	TotalQty         broker.Qty
	SellableQty      broker.Qty
	MarketValueCents *int64
	LastPriceMicros  *broker.PriceMicros
	CostPriceMicros  *broker.PriceMicros
	PositionPnLCents *int64
	TodayPnLCents    *int64
}

type Order struct {
	BrokerOrderID    string
	BrokerOrderNo    string
	ContractID       *contract.ContractID
	Symbol           broker.Symbol
	Name             string
	Side             broker.Side
	LimitPriceMicros *broker.PriceMicros
	Qty              broker.Qty
	FilledQty        broker.Qty
	AvgPriceMicros   *broker.PriceMicros
	Status           broker.OrderStatus
	RawStatus        string
	RejectReason     string
	OrderTime        time.Time
	UpdatedAt        time.Time
	TradeDate        string
}

type Trade struct {
	TradeID       string
	BrokerTradeNo string
	BrokerOrderID string
	BrokerOrderNo string
	ContractID    *contract.ContractID
	Symbol        broker.Symbol
	Name          string
	Side          broker.Side
	PriceMicros   broker.PriceMicros
	Qty           broker.Qty
	AmountCents   *int64
	TradedAt      time.Time
	TradeDate     string
	Fees          *broker.FillFees
}

type OrderQuery struct {
	From   time.Time
	To     time.Time
	Symbol broker.Symbol
	Cursor string
	Limit  int
}

type TradeQuery struct {
	From   time.Time
	To     time.Time
	Symbol broker.Symbol
	Cursor string
	Limit  int
}

type StatsQuery struct {
	Days int
	All  bool
}

type Stats struct {
	AccountKey            contract.AccountKey
	AsOf                  time.Time
	Window                string
	RangeStart            string
	RangeEnd              string
	TradingDays           int
	RealizedPnLCents      int64
	Wins                  int
	Losses                int
	WinRatePct            *float64
	FeesCents             *int64
	BuyCount              int
	SellCount             int
	MaxDrawdownCents      int64
	CumulativeBeforeCents int64
	Daily                 []DailyStat
	Curve                 []CurvePoint
}

type DailyStat struct {
	Date             string
	RealizedPnLCents int64
	Wins             int
	Losses           int
	Buys             int
	Sells            int
	FeesCents        *int64
	CumulativeCents  int64
}

type CurvePoint struct {
	Date            string
	CumulativeCents int64
}

type OrderPage struct {
	AsOf       time.Time
	Items      []Order
	NextCursor string
}

type TradePage struct {
	AsOf       time.Time
	Items      []Trade
	NextCursor string
}
