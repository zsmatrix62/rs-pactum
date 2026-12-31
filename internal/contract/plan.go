package contract

import (
	"encoding/json"
	"time"
)

type SignalAction string

const (
	SignalActionAccept SignalAction = "accept"
	SignalActionReject SignalAction = "reject"
	SignalActionQueue  SignalAction = "queue"
	SignalActionKeep   SignalAction = "keep"
	SignalActionDrop   SignalAction = "drop"
)

type OrderDraft struct {
	OrderID         OrderID
	Qty             Shares
	LimitPriceCents PriceCents
	PriceMode       PriceMode
	TradeDate       string
	ParamsJSON      json.RawMessage
}

type SignalPlan struct {
	Action         SignalAction
	ReasonCode     ReasonCode
	Reason         string
	Order          *OrderDraft
	QueueExpiresAt *time.Time
	AuditPayload   json.RawMessage
}

type SignalFacts struct {
	Contract     Contract
	Accepted     int64
	Daily        int64
	Inflight     int64
	Unknown      int64
	ExecutedDays int64
	QueueLen     int64
	Now          time.Time
	TradeDate    string
}

// ReachedMaxDays reports whether the contract has reached its max_days execution-day limit.
func (c Contract) ReachedMaxDays(executedDays int64, today string, lastExecTradeDate string) bool {
	if c.Spec.Params.MaxDays == nil {
		return false
	}
	if executedDays < *c.Spec.Params.MaxDays {
		return false
	}
	// On the last execution day the contract can still execute; it ends after that day closes.
	return executedDays >= *c.Spec.Params.MaxDays && lastExecTradeDate != "" && lastExecTradeDate != today
}

// QuotaExhausted reports whether max_count or daily_max_count is exhausted.
func (c Contract) QuotaExhausted(accepted, daily int64) (bool, ReasonCode) {
	if c.Spec.Type.IsRepeat() {
		if c.Spec.Params.DailyMaxCount != nil && daily >= *c.Spec.Params.DailyMaxCount {
			return true, ReasonDailyLimitReached
		}
		if accepted >= c.Spec.Params.MaxCount {
			return true, ReasonQuotaExhausted
		}
		return false, ""
	}
	if accepted >= 1 {
		return true, ReasonQuotaExhausted
	}
	return false, ""
}
