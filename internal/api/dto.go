package api

import (
	"encoding/json"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

type accountCreateRequest struct {
	BrokerType      contract.BrokerType
	ClientAccountID string
	Credential      broker.Credential
}

func parseAccountCreate(raw []byte) (accountCreateRequest, error) {
	var (
		req                        accountCreateRequest
		brokerType, clientID       string
		username, password, apikey string
		hasUser, hasPass, hasKey   bool
	)
	d := contract.NewStrictDecoder(raw)
	handlers := map[string]func(*contract.StrictDecoder, string) error{
		"broker_type": func(d *contract.StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if !contract.BrokerType(v).Valid() {
				return contract.FieldErrorf(path, "must be emtl or miaoxiang")
			}
			brokerType = v
			return nil
		},
		"client_account_id": func(d *contract.StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if len(v) == 0 || len(v) > 64 {
				return contract.FieldErrorf(path, "must be 1-64 characters")
			}
			clientID = v
			return nil
		},
		"credentials": func(d *contract.StrictDecoder, path string) error {
			credHandlers := map[string]func(*contract.StrictDecoder, string) error{
				"username": func(d *contract.StrictDecoder, p string) error {
					v, err := d.String(p)
					if err != nil {
						return err
					}
					hasUser = true
					username = v
					return nil
				},
				"password": func(d *contract.StrictDecoder, p string) error {
					v, err := d.String(p)
					if err != nil {
						return err
					}
					hasPass = true
					password = v
					return nil
				},
				"api_key": func(d *contract.StrictDecoder, p string) error {
					v, err := d.String(p)
					if err != nil {
						return err
					}
					hasKey = true
					apikey = v
					return nil
				},
			}
			return d.Object(path, nil, credHandlers)
		},
	}
	if err := d.Object("", []string{"broker_type", "client_account_id", "credentials"}, handlers); err != nil {
		return accountCreateRequest{}, err
	}
	if err := d.End(); err != nil {
		return accountCreateRequest{}, err
	}
	req.BrokerType = contract.BrokerType(brokerType)
	req.ClientAccountID = clientID
	switch req.BrokerType {
	case contract.BrokerEMTL:
		if !hasUser || username == "" || !hasPass || password == "" || hasKey {
			return accountCreateRequest{}, contract.FieldErrorf("credentials", "emtl requires username and password only")
		}
		req.Credential = broker.Credential{Username: username, Password: password}
	case contract.BrokerMiaoxiang:
		if !hasKey || apikey == "" || hasUser || hasPass {
			return accountCreateRequest{}, contract.FieldErrorf("credentials.api_key", "miaoxiang requires api_key only")
		}
		req.Credential = broker.Credential{APIKey: apikey}
	}
	return req, nil
}

func fmtTime(t time.Time) string {
	return t.In(market.BeijingLocation()).Format(time.RFC3339)
}

func fmtTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := fmtTime(*t)
	return &v
}

type accountDTO struct {
	AccountKey      contract.AccountKey `json:"account_key"`
	BrokerType      contract.BrokerType `json:"broker_type"`
	ClientAccountID string              `json:"client_account_id"`
	Status          string              `json:"status"`
	CreatedAt       string              `json:"created_at"`
	UpdatedAt       string              `json:"updated_at"`
}

func toAccountDTO(row store.AccountRow, status broker.SessionState) accountDTO {
	st := "online"
	if status.Status != broker.SessionOnline {
		st = "offline"
	}
	return accountDTO{AccountKey: row.AccountKey, BrokerType: row.BrokerType, ClientAccountID: row.ClientAccountID, Status: st, CreatedAt: fmtTime(row.CreatedAt), UpdatedAt: fmtTime(row.UpdatedAt)}
}

type contractDTO struct {
	ContractID         contract.ContractID       `json:"contract_id"`
	ClientContractID   contract.ClientContractID `json:"client_contract_id"`
	Type               contract.ContractType     `json:"type"`
	TypeVersion        contract.TypeVersion      `json:"type_version"`
	AccountKey         contract.AccountKey       `json:"account_key"`
	Symbol             contract.Symbol           `json:"symbol"`
	Status             contract.ContractStatus   `json:"status"`
	PauseReason        *string                   `json:"pause_reason"`
	ValidUntil         string                    `json:"valid_until"`
	Quantity           contract.Quantity         `json:"quantity"`
	Price              contract.Price            `json:"price"`
	Params             contract.Params           `json:"params"`
	CancelAfterSeconds *int64                    `json:"cancel_after_seconds"`
	CreatedAt          string                    `json:"created_at"`
	UpdatedAt          string                    `json:"updated_at"`
	EndedAt            *string                   `json:"ended_at"`
}

func toContractDTO(c contract.Contract) contractDTO {
	var pr *string
	if c.Status == contract.ContractPaused {
		v := c.PauseReason()
		pr = &v
	}
	return contractDTO{
		ContractID: c.ContractID, ClientContractID: c.Spec.ClientContractID, Type: c.Spec.Type,
		TypeVersion: c.Spec.TypeVersion, AccountKey: c.Spec.AccountKey, Symbol: c.Spec.Symbol,
		Status: c.Status, PauseReason: pr, ValidUntil: fmtTime(c.Spec.ValidUntil),
		Quantity: c.Spec.Quantity, Price: c.Spec.Price, Params: c.Spec.Params,
		CancelAfterSeconds: c.Spec.CancelAfterSeconds, CreatedAt: fmtTime(c.CreatedAt),
		UpdatedAt: fmtTime(c.UpdatedAt), EndedAt: fmtTimePtr(c.EndedAt),
	}
}

type orderDTO struct {
	OrderID       contract.OrderID     `json:"order_id"`
	ContractID    contract.ContractID  `json:"contract_id"`
	Seq           uint32               `json:"seq"`
	Symbol        contract.Symbol      `json:"symbol"`
	Side          contract.Direction   `json:"side"`
	Qty           contract.Shares      `json:"qty"`
	LimitPrice    json.Number          `json:"limit_price"`
	Status        contract.OrderStatus `json:"status"`
	FilledQty     contract.Shares      `json:"filled_qty"`
	BrokerOrderID *string              `json:"broker_order_id"`
	RejectReason  *string              `json:"reject_reason"`
	CreatedAt     string               `json:"created_at"`
	SubmittedAt   *string              `json:"submitted_at"`
	UpdatedAt     string               `json:"updated_at"`
}

func toOrderDTO(o store.OrderRow) orderDTO {
	return orderDTO{
		OrderID: o.OrderID, ContractID: o.ContractID, Seq: o.Seq, Symbol: o.Symbol, Side: o.Side,
		Qty: o.Qty, LimitPrice: json.Number(contract.FormatYuan(o.LimitPriceCents)), Status: o.Status,
		FilledQty: o.FilledQty, BrokerOrderID: o.BrokerOrderID, RejectReason: o.RejectReason,
		CreatedAt: fmtTime(o.CreatedAt), SubmittedAt: fmtTimePtr(o.SubmittedAt), UpdatedAt: fmtTime(o.UpdatedAt),
	}
}

type signalReceiptDTO struct {
	SignalID   contract.SignalID     `json:"signal_id"`
	ContractID contract.ContractID   `json:"contract_id"`
	Result     contract.SignalResult `json:"result"`
	OrderID    *contract.OrderID     `json:"order_id,omitempty"`
	ReasonCode *contract.ReasonCode  `json:"reason_code,omitempty"`
	Reason     *string               `json:"reason,omitempty"`
	ExpiresAt  *string               `json:"expires_at,omitempty"`
}

func toSignalReceipt(r store.SignalRow) signalReceiptDTO {
	return signalReceiptDTO{SignalID: r.SignalID, ContractID: r.ContractID, Result: r.Result, OrderID: r.OrderID, ReasonCode: r.ReasonCode, Reason: r.Reason, ExpiresAt: fmtTimePtr(r.ExpiresAt)}
}

type eventDTO struct {
	Cursor     string              `json:"cursor"`
	Type       contract.EventType  `json:"type"`
	OccurredAt string              `json:"occurred_at"`
	AccountKey contract.AccountKey `json:"account_key"`
	ContractID contract.ContractID `json:"contract_id"`
	Data       json.RawMessage     `json:"data"`
}

func toEventDTO(e store.EventRow) eventDTO {
	return eventDTO{Cursor: store.FormatEventCursor(e.Seq), Type: e.Type, OccurredAt: fmtTime(e.CreatedAt), AccountKey: e.AccountKey, ContractID: e.ContractID, Data: e.Data}
}
