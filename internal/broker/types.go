package broker

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

type BrokerKind string

const (
	KindEMTL      BrokerKind = "emtl"
	KindMiaoxiang BrokerKind = "miaoxiang"
	KindFake      BrokerKind = "fake"
)

type Side string

const (
	SideBuy   Side = "buy"
	SideSell  Side = "sell"
	SideOther Side = "other"
)

type Symbol string

type Qty int64
type PriceCents int64

// PriceMicros is a price in 1e-6 yuan units (preserves broker decimal precision).
type PriceMicros int64

type OrderStatus string

const (
	StatusPendingSubmit   OrderStatus = "pending_submit"
	StatusSubmitted       OrderStatus = "submitted"
	StatusPartiallyFilled OrderStatus = "partially_filled"
	StatusFilled          OrderStatus = "filled"
	StatusCanceled        OrderStatus = "canceled"
	StatusRejected        OrderStatus = "rejected"
	StatusUnknown         OrderStatus = "unknown"
)

func (s OrderStatus) Terminal() bool {
	return s == StatusFilled || s == StatusCanceled || s == StatusRejected
}

func (s OrderStatus) Open() bool {
	return s == StatusSubmitted || s == StatusPartiallyFilled || s == StatusUnknown || s == StatusPendingSubmit
}

type Capabilities struct {
	HasSession           bool
	OddLotSellAllowed    bool
	CancelIsAsync        bool
	OrderReportsComplete bool
	// Gate P read-only data capabilities.
	RichSnapshot bool
	OrderHistory bool
	TradeHistory bool
	Fees         bool
}

type Credential struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
}

func (c Credential) String() string   { return "***" }
func (c Credential) GoString() string { return "***" }

// LogValue redacts credentials in structured logs.
func (c Credential) LogValue() slog.Value { return slog.StringValue("***") }

type LoginRequest struct {
	Credential  Credential
	MaxAttempts int
}

type RenewRequest struct {
	MaxAttempts int
}

type SessionStatus string

const (
	SessionOnline  SessionStatus = "online"
	SessionOffline SessionStatus = "offline"
)

type OfflineReason string

const (
	OfflineAuthFailed        OfflineReason = "auth_failed"
	OfflineCaptchaFailed     OfflineReason = "captcha_failed"
	OfflineNetwork           OfflineReason = "network"
	OfflineRateLimited       OfflineReason = "rate_limited"
	OfflineDecryptFailed     OfflineReason = "decrypt_failed"
	OfflineConfigError       OfflineReason = "config_error"
	OfflineSolverUnavailable OfflineReason = "solver_unavailable"
)

type SessionState struct {
	Status        SessionStatus
	OfflineReason OfflineReason
	NextRetryAt   *time.Time
}

type ErrorKind string

const (
	ErrAuthFailed         ErrorKind = "AuthFailed"
	ErrCaptchaFailed      ErrorKind = "CaptchaFailed"
	ErrCaptchaUnavailable ErrorKind = "CaptchaUnavailable"
	ErrSessionExpired     ErrorKind = "SessionExpired"
	ErrRateLimited        ErrorKind = "RateLimited"
	ErrInvalidInput       ErrorKind = "InvalidInput"
	ErrDecode             ErrorKind = "Decode"
	ErrTransport          ErrorKind = "Transport"
	ErrBrokerAPI          ErrorKind = "BrokerAPI"
	ErrCrypto             ErrorKind = "Crypto"
	ErrUnsupported        ErrorKind = "Unsupported"
	ErrOther              ErrorKind = "Other"
)

type BrokerError struct {
	Kind          ErrorKind
	MaybeSent     bool
	RetryAfter    time.Duration
	LoginAttempts int
	RawSummary    string
}

func (e *BrokerError) Error() string {
	msg := string(e.Kind)
	if msg == "" {
		msg = "BrokerError"
	}
	return fmt.Sprintf("broker error: %s", msg)
}

func (e *BrokerError) IsKind(k ErrorKind) bool { return e != nil && e.Kind == k }

type OrderRef struct {
	ID      string
	ShortID string
	Date    string
	Symbol  Symbol
}

type OrderRequest struct {
	Symbol     Symbol
	Side       Side
	Qty        Qty
	PriceCents PriceCents
	TradeDate  string // Beijing trade date YYYY-MM-DD
}

type SubmitOutcome string

const (
	SubmitAccepted SubmitOutcome = "accepted"
	SubmitRejected SubmitOutcome = "rejected"
)

type SubmitResult struct {
	Outcome      SubmitOutcome
	Ref          OrderRef
	RejectReason string
	RawSummary   string
}

type CancelOutcome string

const (
	CancelSubmitted CancelOutcome = "submitted"
	CancelRejected  CancelOutcome = "rejected"
)

type CancelResult struct {
	Outcome      CancelOutcome
	RejectReason string
	RawSummary   string
}

type OrderQuery struct {
	From     *time.Time
	To       *time.Time
	Symbol   Symbol
	Ref      *OrderRef
	OpenOnly bool
	Limit    int
}

type TradeQuery struct {
	From   *time.Time
	To     *time.Time
	Symbol Symbol
	Ref    *OrderRef
	Limit  int
}

type RemoteOrder struct {
	Ref              OrderRef
	Symbol           Symbol
	Name             string
	Side             Side
	Qty              Qty
	FilledQty        Qty
	LimitPriceCents  *PriceCents
	LimitPriceMicros *PriceMicros
	AvgPriceCents    *PriceCents
	AvgPriceMicros   *PriceMicros
	Status           OrderStatus
	RawStatus        string
	RejectReason     string
	OrderTime        time.Time
	UpdatedAt        *time.Time
}

type OrderList struct {
	Items    []RemoteOrder
	Complete bool
}

type RemoteFill struct {
	Ref           OrderRef
	TradeID       string
	BrokerTradeNo string
	Symbol        Symbol
	Name          string
	Side          Side
	PriceCents    PriceCents
	PriceMicros   PriceMicros
	Qty           Qty
	AmountCents   *int64
	TradedAt      time.Time
	Fees          *FillFees
}

// FillFees holds broker-reported per-fill fees. Nil fields mean the broker did
// not provide that component (never silently treated as zero).
type FillFees struct {
	CommissionCents  *int64
	StampTaxCents    *int64
	TransferFeeCents *int64
	OtherFeeCents    *int64
	TotalCents       *int64
}

type TradeList struct {
	Items    []RemoteFill
	Complete bool
}

type AccountSnapshot struct {
	CashCents        int64
	TotalAssetsCents *int64
	MarketValueCents *int64
	TodayPnLCents    *int64
	FloatingPnLCents *int64
	Positions        []Position
	ObservedAt       time.Time
}

type Position struct {
	Symbol           Symbol
	Name             string
	TotalQty         Qty
	SellableQty      Qty
	MarketValueCents *int64
	LastPriceMicros  *PriceMicros
	CostPriceMicros  *PriceMicros
	PositionPnLCents *int64
	TodayPnLCents    *int64
}

type Broker interface {
	Kind() BrokerKind
	Capabilities() Capabilities
	Login(ctx context.Context, req LoginRequest) (SessionState, error)
	Renew(ctx context.Context, req RenewRequest) (SessionState, error)
	SessionState() SessionState
	Snapshot(ctx context.Context) (AccountSnapshot, error)
	Orders(ctx context.Context, q OrderQuery) (OrderList, error)
	Trades(ctx context.Context, q TradeQuery) (TradeList, error)
	Submit(ctx context.Context, req OrderRequest) (SubmitResult, error)
	Cancel(ctx context.Context, ref OrderRef) (CancelResult, error)
}
