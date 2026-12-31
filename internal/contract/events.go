package contract

import "time"

type ContractEventData struct {
	ContractID  ContractID     `json:"contract_id"`
	Status      ContractStatus `json:"status"`
	TypeVersion TypeVersion    `json:"type_version"`
	PauseReason *string        `json:"pause_reason,omitempty"`
	EndedAt     *time.Time     `json:"ended_at,omitempty"`
}

type SignalEventData struct {
	SignalID   SignalID     `json:"signal_id"`
	ContractID ContractID   `json:"contract_id"`
	Kind       SignalKind   `json:"kind"`
	Result     SignalResult `json:"result"`
	ReasonCode *ReasonCode  `json:"reason_code,omitempty"`
	Reason     *string      `json:"reason,omitempty"`
	OrderID    *OrderID     `json:"order_id,omitempty"`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
}

type OrderEventData struct {
	OrderID       OrderID     `json:"order_id"`
	ContractID    ContractID  `json:"contract_id"`
	Status        OrderStatus `json:"status"`
	FilledQty     Shares      `json:"filled_qty"`
	BrokerOrderID *string     `json:"broker_order_id,omitempty"`
	BrokerOrderNo *string     `json:"broker_order_no,omitempty"`
	RejectReason  *string     `json:"reject_reason,omitempty"`
	TradeDate     string      `json:"trade_date,omitempty"`
}
