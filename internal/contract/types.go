package contract

import (
	"encoding/json"
	"fmt"
	"time"
)

type CallerID string
type AccountKey string
type ContractID string
type OrderID string
type ClientContractID string
type SignalID string
type Symbol string
type PriceCents int64
type MoneyCents int64
type Shares int64
type TypeVersion uint16
type BrokerType string

const (
	BrokerEMTL      BrokerType = "emtl"
	BrokerMiaoxiang BrokerType = "miaoxiang"
)

func (b BrokerType) Valid() bool { return b == BrokerEMTL || b == BrokerMiaoxiang }

type ContractType string

const (
	ContractBuy        ContractType = "buy"
	ContractSell       ContractType = "sell"
	ContractRepeatBuy  ContractType = "repeat_buy"
	ContractRepeatSell ContractType = "repeat_sell"
)

func (t ContractType) Valid() bool {
	switch t {
	case ContractBuy, ContractSell, ContractRepeatBuy, ContractRepeatSell:
		return true
	}
	return false
}

func (t ContractType) IsRepeat() bool { return t == ContractRepeatBuy || t == ContractRepeatSell }

type Direction string

const (
	DirectionBuy  Direction = "buy"
	DirectionSell Direction = "sell"
)

func (d Direction) Valid() bool { return d == DirectionBuy || d == DirectionSell }

func (t ContractType) Directions() []Direction {
	switch t {
	case ContractBuy, ContractRepeatBuy:
		return []Direction{DirectionBuy}
	case ContractSell, ContractRepeatSell:
		return []Direction{DirectionSell}
	}
	return nil
}

func (t ContractType) CurrentVersion() TypeVersion {
	if t.Valid() {
		return 1
	}
	return 0
}

type ContractStatus string

const (
	ContractActive     ContractStatus = "active"
	ContractPaused     ContractStatus = "paused"
	ContractCompleted  ContractStatus = "completed"
	ContractExpired    ContractStatus = "expired"
	ContractTerminated ContractStatus = "terminated"
)

func (s ContractStatus) Valid() bool {
	switch s {
	case ContractActive, ContractPaused, ContractCompleted, ContractExpired, ContractTerminated:
		return true
	}
	return false
}

func (s ContractStatus) Terminal() bool {
	return s == ContractCompleted || s == ContractExpired || s == ContractTerminated
}

type OrderStatus string

const (
	OrderPendingSubmit   OrderStatus = "pending_submit"
	OrderSubmitted       OrderStatus = "submitted"
	OrderPartiallyFilled OrderStatus = "partially_filled"
	OrderFilled          OrderStatus = "filled"
	OrderCanceled        OrderStatus = "canceled"
	OrderRejected        OrderStatus = "rejected"
	OrderUnknown         OrderStatus = "unknown"
)

func (s OrderStatus) Valid() bool {
	switch s {
	case OrderPendingSubmit, OrderSubmitted, OrderPartiallyFilled, OrderFilled, OrderCanceled, OrderRejected, OrderUnknown:
		return true
	}
	return false
}

func (s OrderStatus) Terminal() bool {
	return s == OrderFilled || s == OrderCanceled || s == OrderRejected
}

func (s OrderStatus) InFlight() bool {
	return s == OrderSubmitted || s == OrderPartiallyFilled
}

type SignalKind string

const (
	SignalBuy  SignalKind = "buy"
	SignalSell SignalKind = "sell"
)

func (k SignalKind) Valid() bool { return k == SignalBuy || k == SignalSell }

type QuantityUnit string

const (
	QuantityShares QuantityUnit = "shares"
	QuantityAmount QuantityUnit = "amount"
)

func (u QuantityUnit) Valid() bool { return u == QuantityShares || u == QuantityAmount }

type PriceMode string

const (
	PriceLimit            PriceMode = "limit"
	PriceOpponent         PriceMode = "opponent"
	PriceMarketProtection PriceMode = "market_protection"
)

func (m PriceMode) Valid() bool {
	return m == PriceLimit || m == PriceOpponent || m == PriceMarketProtection
}

type SlippageType string

const (
	SlippageNone        SlippageType = "none"
	SlippageBps         SlippageType = "bps"
	SlippageAmountCents SlippageType = "amount_cents"
)

func (t SlippageType) Valid() bool {
	return t == SlippageNone || t == SlippageBps || t == SlippageAmountCents
}

type InflightPolicy string

const (
	InflightReject InflightPolicy = "reject"
	InflightQueue  InflightPolicy = "queue"
)

func (p InflightPolicy) Valid() bool { return p == InflightReject || p == InflightQueue }

type SignalResult string

const (
	SignalAccepted SignalResult = "accepted"
	SignalRejected SignalResult = "rejected"
	SignalQueued   SignalResult = "queued"
)

func (r SignalResult) Valid() bool {
	return r == SignalAccepted || r == SignalRejected || r == SignalQueued
}

type QueueStatus string

const (
	QueueQueued    QueueStatus = "queued"
	QueueProcessed QueueStatus = "processed"
	QueueRejected  QueueStatus = "rejected"
	QueueDropped   QueueStatus = "dropped"
)

func (s QueueStatus) Valid() bool {
	return s == QueueQueued || s == QueueProcessed || s == QueueRejected || s == QueueDropped
}

type ReasonCode string

const (
	ReasonContractNotActive    ReasonCode = "CONTRACT_NOT_ACTIVE"
	ReasonDirectionMismatch    ReasonCode = "DIRECTION_MISMATCH"
	ReasonNonTradingTime       ReasonCode = "NON_TRADING_TIME"
	ReasonCalendarUnavailable  ReasonCode = "CALENDAR_UNAVAILABLE"
	ReasonAccountOffline       ReasonCode = "ACCOUNT_OFFLINE"
	ReasonBrokerUnavailable    ReasonCode = "BROKER_UNAVAILABLE"
	ReasonQuoteUnavailable     ReasonCode = "QUOTE_UNAVAILABLE"
	ReasonSuspended            ReasonCode = "SUSPENDED"
	ReasonLimitUpNoChase       ReasonCode = "LIMIT_UP_NO_CHASE"
	ReasonLimitDownNoSell      ReasonCode = "LIMIT_DOWN_NO_SELL"
	ReasonPriceOutOfLimit      ReasonCode = "PRICE_OUT_OF_LIMIT"
	ReasonUnsupportedTickSize  ReasonCode = "UNSUPPORTED_TICK_SIZE"
	ReasonUnsupportedSymbol    ReasonCode = "UNSUPPORTED_SYMBOL"
	ReasonInvalidQuantity      ReasonCode = "INVALID_QUANTITY"
	ReasonInsufficientFunds    ReasonCode = "INSUFFICIENT_FUNDS"
	ReasonInsufficientSellable ReasonCode = "INSUFFICIENT_SELLABLE"
	ReasonOrderConflict        ReasonCode = "ORDER_CONFLICT"
	ReasonInflightExists       ReasonCode = "INFLIGHT_EXISTS"
	ReasonDailyLimitReached    ReasonCode = "DAILY_LIMIT_REACHED"
	ReasonQuotaExhausted       ReasonCode = "QUOTA_EXHAUSTED"
)

func (c ReasonCode) Valid() bool {
	switch c {
	case ReasonContractNotActive, ReasonDirectionMismatch, ReasonNonTradingTime, ReasonCalendarUnavailable,
		ReasonAccountOffline, ReasonBrokerUnavailable, ReasonQuoteUnavailable, ReasonSuspended,
		ReasonLimitUpNoChase, ReasonLimitDownNoSell, ReasonPriceOutOfLimit, ReasonUnsupportedTickSize,
		ReasonUnsupportedSymbol, ReasonInvalidQuantity, ReasonInsufficientFunds, ReasonInsufficientSellable,
		ReasonOrderConflict, ReasonInflightExists, ReasonDailyLimitReached, ReasonQuotaExhausted:
		return true
	}
	return false
}

func (c ReasonCode) Message() string {
	switch c {
	case ReasonContractNotActive:
		return "contract is not active"
	case ReasonDirectionMismatch:
		return "signal kind does not match contract direction"
	case ReasonNonTradingTime:
		return "non-trading time"
	case ReasonCalendarUnavailable:
		return "trading calendar unavailable"
	case ReasonAccountOffline:
		return "account is offline"
	case ReasonBrokerUnavailable:
		return "broker unavailable"
	case ReasonQuoteUnavailable:
		return "quote unavailable"
	case ReasonSuspended:
		return "security is suspended"
	case ReasonLimitUpNoChase:
		return "limit-up no chase"
	case ReasonLimitDownNoSell:
		return "limit-down no sell"
	case ReasonPriceOutOfLimit:
		return "price out of daily limit"
	case ReasonUnsupportedTickSize:
		return "unsupported tick size"
	case ReasonUnsupportedSymbol:
		return "unsupported symbol"
	case ReasonInvalidQuantity:
		return "invalid quantity"
	case ReasonInsufficientFunds:
		return "insufficient funds"
	case ReasonInsufficientSellable:
		return "insufficient sellable quantity"
	case ReasonOrderConflict:
		return "conflicting open order"
	case ReasonInflightExists:
		return "contract has an inflight order"
	case ReasonDailyLimitReached:
		return "daily limit reached"
	case ReasonQuotaExhausted:
		return "contract quota exhausted"
	}
	return "rejected"
}

type EventType string

const (
	EventContractCreated      EventType = "contract.created"
	EventContractPaused       EventType = "contract.paused"
	EventContractResumed      EventType = "contract.resumed"
	EventContractCompleted    EventType = "contract.completed"
	EventContractExpired      EventType = "contract.expired"
	EventContractTerminated   EventType = "contract.terminated"
	EventSignalAccepted       EventType = "signal.accepted"
	EventSignalRejected       EventType = "signal.rejected"
	EventSignalQueued         EventType = "signal.queued"
	EventSignalDropped        EventType = "signal.dropped"
	EventOrderSubmitted       EventType = "order.submitted"
	EventOrderPartiallyFilled EventType = "order.partially_filled"
	EventOrderFilled          EventType = "order.filled"
	EventOrderCanceled        EventType = "order.canceled"
	EventOrderRejected        EventType = "order.rejected"
	EventOrderUnknown         EventType = "order.unknown"
)

func (e EventType) Valid() bool {
	switch e {
	case EventContractCreated, EventContractPaused, EventContractResumed, EventContractCompleted,
		EventContractExpired, EventContractTerminated, EventSignalAccepted, EventSignalRejected,
		EventSignalQueued, EventSignalDropped, EventOrderSubmitted, EventOrderPartiallyFilled,
		EventOrderFilled, EventOrderCanceled, EventOrderRejected, EventOrderUnknown:
		return true
	}
	return false
}

type AuditKind string

const (
	AuditAccountCreated     AuditKind = "account.created"
	AuditLoginFailed        AuditKind = "account.login_failed"
	AuditLoginLocked        AuditKind = "account.login_locked"
	AuditContractCreated    AuditKind = "contract.created"
	AuditContractControl    AuditKind = "contract.control"
	AuditSignalRejected     AuditKind = "signal.rejected"
	AuditSignalAccepted     AuditKind = "signal.accepted"
	AuditSignalQueued       AuditKind = "signal.queued"
	AuditOrderSubmitStarted AuditKind = "order.submit_started"
	AuditOrderSubmitResult  AuditKind = "order.submit_result"
	AuditOrderUpdate        AuditKind = "order.update"
	AuditOrderCancelAttempt AuditKind = "order.cancel_attempt"
	AuditOrderCancelResult  AuditKind = "order.cancel_result"
	AuditOrderUnknownClaim  AuditKind = "order.unknown_claim"
	AuditOrderClosing       AuditKind = "order.closing_reconcile"
	AuditOrderReclaimed     AuditKind = "order.pending_submit_reclaimed"
	AuditOrderQuoteCheck    AuditKind = "order.quote_check"
	AuditCallerCreated      AuditKind = "caller.created"
	AuditCallerRotated      AuditKind = "caller.rotated"
	AuditSecretReencrypted  AuditKind = "account.secret_reencrypted"
)

type FieldError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	if len(e.Fields) == 0 {
		return "validation failed"
	}
	return fmt.Sprintf("validation failed: %s: %s", e.Fields[0].Field, e.Fields[0].Reason)
}

func FieldErrorf(field, reason string) *ValidationError {
	return &ValidationError{Fields: []FieldError{{Field: field, Reason: reason}}}
}

type Quantity struct {
	Unit  QuantityUnit `json:"unit"`
	Value int64        `json:"value"`
}

type Slippage struct {
	Type  SlippageType `json:"type"`
	Value int64        `json:"value,omitempty"`
}

type Price struct {
	Mode            PriceMode  `json:"mode"`
	LimitPriceCents PriceCents `json:"limit_price_cents,omitempty"`
	Slippage        *Slippage  `json:"slippage,omitempty"`
}

type Params struct {
	MaxCount       int64          `json:"max_count,omitempty"`
	DailyMaxCount  *int64         `json:"daily_max_count,omitempty"`
	MaxDays        *int64         `json:"max_days,omitempty"`
	InflightPolicy InflightPolicy `json:"inflight_policy,omitempty"`
}

type Spec struct {
	ClientContractID   ClientContractID `json:"client_contract_id"`
	Type               ContractType     `json:"type"`
	TypeVersion        TypeVersion      `json:"type_version"`
	AccountKey         AccountKey       `json:"account_key"`
	Symbol             Symbol           `json:"symbol"`
	Quantity           Quantity         `json:"quantity"`
	Price              Price            `json:"price"`
	Params             Params           `json:"params"`
	CancelAfterSeconds *int64           `json:"cancel_after_seconds"`
	ValidUntil         time.Time        `json:"valid_until"`
}

// SignalInput is a validated signal request.
type SignalInput struct {
	CallerID   CallerID
	SignalID   SignalID
	ContractID ContractID
	Kind       SignalKind
	OccurredAt time.Time
	ExpiresAt  *time.Time
}

type Contract struct {
	ContractID         ContractID     `json:"contract_id"`
	CallerID           CallerID       `json:"caller_id"`
	Spec               Spec           `json:"spec"`
	Status             ContractStatus `json:"status"`
	PausedByUser       bool           `json:"paused_by_user"`
	Fingerprint        [32]byte       `json:"-"`
	FingerprintVersion uint16         `json:"-"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	EndedAt            *time.Time     `json:"ended_at"`
	HasUnknownOrder    bool           `json:"-"`
	AcceptedCount      int64          `json:"-"`
	DailyCount         int64          `json:"-"`
	ExecutedDays       int64          `json:"-"`
	LastExecTradeDate  string         `json:"-"`
	InflightCount      int64          `json:"-"`
}

func (c *Contract) PauseReason() string {
	if c.Status != ContractPaused {
		return ""
	}
	if c.PausedByUser && c.HasUnknownOrder {
		return "both"
	}
	if c.HasUnknownOrder {
		return "unknown"
	}
	if c.PausedByUser {
		return "user"
	}
	return "unknown"
}

// MarshalJSON for Price outputs API shape: limit_price in yuan number.
func (p Price) MarshalJSON() ([]byte, error) {
	type limitPrice struct {
		Mode       PriceMode   `json:"mode"`
		LimitPrice json.Number `json:"limit_price"`
	}
	type opponentPrice struct {
		Mode     PriceMode `json:"mode"`
		Slippage Slippage  `json:"slippage"`
	}
	type modeOnly struct {
		Mode PriceMode `json:"mode"`
	}
	switch p.Mode {
	case PriceLimit:
		return json.Marshal(limitPrice{Mode: p.Mode, LimitPrice: json.Number(FormatYuan(p.LimitPriceCents))})
	case PriceOpponent:
		s := Slippage{Type: SlippageNone}
		if p.Slippage != nil {
			s = *p.Slippage
		}
		return json.Marshal(opponentPrice{Mode: p.Mode, Slippage: s})
	case PriceMarketProtection:
		return json.Marshal(modeOnly{Mode: p.Mode})
	default:
		return nil, fmt.Errorf("invalid price mode %q", p.Mode)
	}
}

func FormatYuan(cents PriceCents) string {
	if cents < 0 {
		return "-" + FormatYuan(-cents)
	}
	whole := int64(cents) / 100
	frac := int64(cents) % 100
	if frac == 0 {
		return fmt.Sprintf("%d", whole)
	}
	if frac%10 == 0 {
		return fmt.Sprintf("%d.%d", whole, frac/10)
	}
	return fmt.Sprintf("%d.%02d", whole, frac)
}

type SlippageJSON struct {
	Type  SlippageType `json:"type"`
	Value *int64       `json:"value,omitempty"`
}

func (s Slippage) MarshalJSON() ([]byte, error) {
	if s.Type == SlippageNone {
		return json.Marshal(struct {
			Type SlippageType `json:"type"`
		}{Type: s.Type})
	}
	return json.Marshal(SlippageJSON{Type: s.Type, Value: &s.Value})
}

type repeatParamsJSON struct {
	MaxCount       int64          `json:"max_count"`
	DailyMaxCount  *int64         `json:"daily_max_count"`
	MaxDays        *int64         `json:"max_days"`
	InflightPolicy InflightPolicy `json:"inflight_policy"`
}

func (p Params) MarshalJSON() ([]byte, error) {
	// Base contracts have zero max_count and no inflight policy: normalized {}.
	if p.MaxCount == 0 && p.DailyMaxCount == nil && p.MaxDays == nil && p.InflightPolicy == "" {
		return []byte("{}"), nil
	}
	policy := p.InflightPolicy
	if policy == "" {
		policy = InflightReject
	}
	return json.Marshal(repeatParamsJSON{MaxCount: p.MaxCount, DailyMaxCount: p.DailyMaxCount, MaxDays: p.MaxDays, InflightPolicy: policy})
}
