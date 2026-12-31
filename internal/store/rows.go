package store

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

type CallerRow struct {
	CallerID       contract.CallerID
	APIKeyHash     [32]byte
	APIKeyHashAlgo string
	LastEventSeq   uint64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type AccountRow struct {
	AccountKey               contract.AccountKey
	CallerID                 contract.CallerID
	BrokerType               contract.BrokerType
	IdentityFingerprint      [32]byte
	IdentityFingerprintKeyID string
	ClientAccountID          string
	LoginFailedAttempts      uint64
	LoginLockedAt            *time.Time
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

type AccountSecretRow struct {
	AccountKey contract.AccountKey
	Ciphertext []byte
	KeyID      string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type OrderRow struct {
	OrderID             contract.OrderID
	ContractID          contract.ContractID
	Seq                 uint32
	AccountKey          contract.AccountKey
	Symbol              contract.Symbol
	Side                contract.Direction
	Qty                 contract.Shares
	LimitPriceCents     contract.PriceCents
	PriceMode           contract.PriceMode
	ParamsJSON          json.RawMessage
	TradeDate           string
	Status              contract.OrderStatus
	FilledQty           contract.Shares
	BrokerOrderID       *string
	BrokerOrderNo       *string
	BrokerOrderDate     *string
	BrokerRawStatus     *string
	RejectReason        *string
	CancelLastAttemptAt *time.Time
	SubmitStartedAt     *time.Time
	SubmitEndedAt       *time.Time
	CreatedAt           time.Time
	SubmittedAt         *time.Time
	UpdatedAt           time.Time
}

type SignalRow struct {
	ID          uint64
	CallerID    contract.CallerID
	SignalID    contract.SignalID
	ContractID  contract.ContractID
	Kind        contract.SignalKind
	OccurredAt  time.Time
	ExpiresAt   *time.Time
	Result      contract.SignalResult
	ReasonCode  *contract.ReasonCode
	Reason      *string
	OrderID     *contract.OrderID
	QueueSeq    *uint64
	QueueStatus *contract.QueueStatus
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type EventRow struct {
	CallerID   contract.CallerID
	Seq        uint64
	Type       contract.EventType
	AccountKey contract.AccountKey
	ContractID contract.ContractID
	Data       json.RawMessage
	CreatedAt  time.Time
}

type AuditRow struct {
	ID         uint64
	CallerID   *contract.CallerID
	AccountKey *contract.AccountKey
	ContractID *contract.ContractID
	OrderID    *contract.OrderID
	SignalID   *string
	Kind       contract.AuditKind
	Data       json.RawMessage
	Truncated  bool
	CreatedAt  time.Time
}

type CalendarMetaRow struct {
	RangeStart  string
	RangeEnd    string
	RefreshedAt time.Time
}

// EventRowPage is returned by ListEvents.
type EventRowPage struct {
	Items      []EventRow
	NextCursor string
}

type EventFilter struct {
	ContractID *contract.ContractID
	AccountKey *contract.AccountKey
}

func ns(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

func nt(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

func dateStr(t sql.NullTime) *string {
	if !t.Valid {
		return nil
	}
	v := t.Time.Format("2006-01-02")
	return &v
}

func ptrStr(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func ptrTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
