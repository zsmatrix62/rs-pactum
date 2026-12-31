package market

import (
	"context"
	"time"
)

type Board string

const (
	BoardMain Board = "main"
	BoardGEM  Board = "gem"
	BoardSTAR Board = "star"
	BoardBSE  Board = "bse"
)

type Quote struct {
	Symbol     string
	TradeDate  string // Beijing trading date YYYY-MM-DD
	Last       int64  // cents
	Ask1       int64
	Bid1       int64
	Suspended  *bool
	ObservedAt time.Time
}

type SecurityInfo struct {
	Symbol        string
	Board         Board
	TickCents     int64
	IsST          bool
	PreCloseCents int64
	Name          string
}

type QuoteSource interface {
	Quote(ctx context.Context, symbol string) (Quote, error)
	SecurityInfo(ctx context.Context, symbol string) (SecurityInfo, error)
}

type CalendarSource interface {
	TradingDays(ctx context.Context, start, end time.Time) ([]time.Time, error)
}
