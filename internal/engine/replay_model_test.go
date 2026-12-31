package engine_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

type replayScenario struct {
	SchemaVersion int          `json:"schema_version"`
	ScenarioID    string       `json:"scenario_id"`
	Now           string       `json:"now,omitempty"`
	Steps         []replayStep `json:"steps"`
}

type replayStep struct {
	Kind           string
	CreateAccount  *replayCreateAccountStep
	CreateContract *replayCreateContractStep
	Signal         *replaySignalStep
	Control        *replayControlStep
	AdvanceClock   *replayAdvanceClockStep
	SetQuote       *replaySetQuoteStep
	BrokerScript   *replayBrokerScriptStep
	Cancel         *replayCancelStep
	Restart        *replayRestartStep
	Crash          *replayCrashStep
	Assert         *replayAssertStep
}

func (s *replayStep) UnmarshalJSON(data []byte) error {
	var head struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	if head.Kind == "" {
		return errors.New("step.kind is required")
	}
	s.Kind = head.Kind
	switch head.Kind {
	case "create_account":
		var v replayCreateAccountStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.CredentialRef == "" {
			v.CredentialRef = "test_emtl"
		}
		if v.ClientAccountID == "" {
			v.ClientAccountID = "acct-1"
		}
		s.CreateAccount = &v
	case "create_contract":
		var v replayCreateContractStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.ClientContractID == "" {
			return errors.New("create_contract.client_contract_id is required")
		}
		s.CreateContract = &v
	case "signal":
		var v replaySignalStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.SignalID == "" {
			return errors.New("signal.signal_id is required")
		}
		s.Signal = &v
	case "pause", "resume", "terminate":
		var v replayControlStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		v.Action = head.Kind
		s.Control = &v
	case "advance_clock":
		var v replayAdvanceClockStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.Seconds <= 0 {
			return errors.New("advance_clock.seconds must be positive")
		}
		s.AdvanceClock = &v
	case "set_quote":
		var v replaySetQuoteStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.Symbol == "" {
			v.Symbol = "600519.SH"
		}
		s.SetQuote = &v
	case "broker_script":
		var v replayBrokerScriptStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.Method == "" {
			return errors.New("broker_script.method is required")
		}
		s.BrokerScript = &v
	case "cancel":
		var v replayCancelStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		s.Cancel = &v
	case "restart":
		var v replayRestartStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		s.Restart = &v
	case "crash":
		var v replayCrashStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.At == "" {
			return errors.New("crash.at is required")
		}
		s.Crash = &v
	case "assert":
		var v replayAssertStep
		if err := decodeStrictJSON(data, &v); err != nil {
			return err
		}
		if v.Invariant == "" {
			return errors.New("assert.invariant is required")
		}
		s.Assert = &v
	default:
		return fmt.Errorf("unknown step kind %q", head.Kind)
	}
	return nil
}

type replayCreateAccountStep struct {
	Kind            string `json:"kind"`
	CredentialRef   string `json:"credential_ref,omitempty"`
	ClientAccountID string `json:"client_account_id,omitempty"`
}

type replayCreateContractStep struct {
	Kind               string         `json:"kind"`
	ClientContractID   string         `json:"client_contract_id"`
	Type               string         `json:"type,omitempty"`
	Symbol             string         `json:"symbol,omitempty"`
	Quantity           replayQuantity `json:"quantity,omitempty"`
	Price              replayPrice    `json:"price,omitempty"`
	Params             replayParams   `json:"params,omitempty"`
	ValidUntil         string         `json:"valid_until,omitempty"`
	CancelAfterSeconds *int64         `json:"cancel_after_seconds,omitempty"`
}

type replayQuantity struct {
	Unit  string `json:"unit,omitempty"`
	Value int64  `json:"value,omitempty"`
}

type replayPrice struct {
	Mode            string `json:"mode,omitempty"`
	LimitPriceCents int64  `json:"limit_price_cents,omitempty"`
}

type replayParams struct {
	MaxCount       int64  `json:"max_count,omitempty"`
	DailyMaxCount  *int64 `json:"daily_max_count,omitempty"`
	MaxDays        *int64 `json:"max_days,omitempty"`
	InflightPolicy string `json:"inflight_policy,omitempty"`
}

type replaySignalStep struct {
	Kind             string `json:"kind"`
	SignalID         string `json:"signal_id"`
	SignalKind       string `json:"signal_kind,omitempty"`
	ClientContractID string `json:"client_contract_id,omitempty"`
	ExpiresAt        string `json:"expires_at,omitempty"`
}

type replayControlStep struct {
	Kind             string `json:"kind"`
	Action           string `json:"-"`
	ClientContractID string `json:"client_contract_id,omitempty"`
}

type replayAdvanceClockStep struct {
	Kind    string `json:"kind"`
	Seconds int64  `json:"seconds"`
}

type replaySetQuoteStep struct {
	Kind      string `json:"kind"`
	Symbol    string `json:"symbol,omitempty"`
	LastCents int64  `json:"last_cents"`
	Bid1Cents int64  `json:"bid1_cents"`
	Ask1Cents int64  `json:"ask1_cents"`
	Suspended *bool  `json:"suspended,omitempty"`
	TradeDate string `json:"trade_date,omitempty"`
}

type replayBrokerScriptStep struct {
	Kind              string              `json:"kind"`
	Method            string              `json:"method"`
	ErrorKind         string              `json:"error_kind,omitempty"`
	ErrorMessage      string              `json:"error_message,omitempty"`
	MaybeSent         bool                `json:"maybe_sent,omitempty"`
	RetryAfterSeconds int64               `json:"retry_after_seconds,omitempty"`
	Online            *bool               `json:"online,omitempty"`
	CashCents         *int64              `json:"cash_cents,omitempty"`
	Positions         []replayPosition    `json:"positions,omitempty"`
	Complete          *bool               `json:"complete,omitempty"`
	Orders            []replayRemoteOrder `json:"orders,omitempty"`
	Trades            []replayRemoteFill  `json:"trades,omitempty"`
	Outcome           string              `json:"outcome,omitempty"`
	Ref               replayOrderRef      `json:"ref,omitempty"`
	RejectReason      string              `json:"reject_reason,omitempty"`
}

type replayPosition struct {
	Symbol      string `json:"symbol"`
	Qty         int64  `json:"qty"`
	SellableQty int64  `json:"sellable_qty"`
}

type replayOrderRef struct {
	ID      string `json:"id,omitempty"`
	ShortID string `json:"short_id,omitempty"`
	Date    string `json:"date,omitempty"`
	Symbol  string `json:"symbol,omitempty"`
}

type replayRemoteOrder struct {
	Ref             replayOrderRef `json:"ref,omitempty"`
	Symbol          string         `json:"symbol,omitempty"`
	Side            string         `json:"side,omitempty"`
	Qty             int64          `json:"qty,omitempty"`
	FilledQty       int64          `json:"filled_qty,omitempty"`
	LimitPriceCents *int64         `json:"limit_price_cents,omitempty"`
	AvgPriceCents   *int64         `json:"avg_price_cents,omitempty"`
	Status          string         `json:"status,omitempty"`
	RawStatus       string         `json:"raw_status,omitempty"`
	RejectReason    string         `json:"reject_reason,omitempty"`
	OrderTime       string         `json:"order_time,omitempty"`
}

type replayRemoteFill struct {
	Ref        replayOrderRef `json:"ref,omitempty"`
	TradeID    string         `json:"trade_id"`
	PriceCents int64          `json:"price_cents"`
	Qty        int64          `json:"qty"`
	TradedAt   string         `json:"traded_at,omitempty"`
}

type replayCancelStep struct {
	Kind             string `json:"kind"`
	ClientContractID string `json:"client_contract_id,omitempty"`
}

type replayRestartStep struct {
	Kind string `json:"kind"`
}

type replayCrashStep struct {
	Kind string `json:"kind"`
	At   string `json:"at"`
}

type replayAssertStep struct {
	Kind             string `json:"kind"`
	Invariant        string `json:"invariant"`
	ClientContractID string `json:"client_contract_id,omitempty"`
	Status           string `json:"status,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Count            *int   `json:"count,omitempty"`
	OrderIndex       *int   `json:"order_index,omitempty"`
}

func decodeStrictJSON(data []byte, out any) error {
	if err := checkNoDuplicateJSONKeys(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing replay data")
	}
	return nil
}

func checkNoDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := kt.(string)
				if !ok {
					return errors.New("object key must be string")
				}
				if seen[key] {
					return fmt.Errorf("duplicate JSON key %q", key)
				}
				seen[key] = true
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		default:
			return errors.New("unexpected JSON delimiter")
		}
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON data")
		}
		return err
	}
	return nil
}

func (v replayBrokerScriptStep) methodName() string { return strings.ToLower(v.Method) }
