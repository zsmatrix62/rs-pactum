package contract

import (
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/gowebpki/jcs"
)

const FingerprintVersion1 uint16 = 1

type fpQuantity struct {
	Unit  QuantityUnit `json:"unit"`
	Value int64        `json:"value"`
}

type fpSlippage struct {
	Type  SlippageType `json:"type"`
	Value *int64       `json:"value"`
}

type fpPrice struct {
	Mode            PriceMode   `json:"mode"`
	LimitPriceCents *int64      `json:"limit_price_cents"`
	Slippage        *fpSlippage `json:"slippage"`
}

type fpParamsRepeat struct {
	MaxCount       int64          `json:"max_count"`
	DailyMaxCount  *int64         `json:"daily_max_count"`
	MaxDays        *int64         `json:"max_days"`
	InflightPolicy InflightPolicy `json:"inflight_policy"`
}

type fpPayload struct {
	AccountKey         AccountKey       `json:"account_key"`
	CancelAfterSeconds *int64           `json:"cancel_after_seconds"`
	ClientContractID   ClientContractID `json:"client_contract_id"`
	Params             json.RawMessage  `json:"params"`
	Price              fpPrice          `json:"price"`
	Quantity           fpQuantity       `json:"quantity"`
	Symbol             Symbol           `json:"symbol"`
	Type               ContractType     `json:"type"`
	ValidUntil         string           `json:"valid_until"`
}

// ComputeFingerprint computes the content fingerprint defined in docs/design/03.
func ComputeFingerprint(spec Spec, version uint16) ([32]byte, error) {
	if version == 0 {
		version = FingerprintVersion1
	}
	var params []byte
	var err error
	if spec.Type.IsRepeat() {
		params, err = json.Marshal(fpParamsRepeat{
			MaxCount:       spec.Params.MaxCount,
			DailyMaxCount:  spec.Params.DailyMaxCount,
			MaxDays:        spec.Params.MaxDays,
			InflightPolicy: spec.Params.InflightPolicy,
		})
	} else {
		params = []byte("{}")
	}
	if err != nil {
		return [32]byte{}, err
	}
	price := fpPrice{Mode: spec.Price.Mode}
	if spec.Price.Mode == PriceLimit {
		v := int64(spec.Price.LimitPriceCents)
		price.LimitPriceCents = &v
	}
	if spec.Price.Mode == PriceOpponent {
		var v *int64
		typ := SlippageNone
		if spec.Price.Slippage != nil {
			typ = spec.Price.Slippage.Type
			if typ != SlippageNone {
				sv := spec.Price.Slippage.Value
				v = &sv
			}
		}
		price.Slippage = &fpSlippage{Type: typ, Value: v}
	}
	payload := fpPayload{
		AccountKey:         spec.AccountKey,
		CancelAfterSeconds: spec.CancelAfterSeconds,
		ClientContractID:   spec.ClientContractID,
		Params:             params,
		Price:              price,
		Quantity:           fpQuantity{Unit: spec.Quantity.Unit, Value: spec.Quantity.Value},
		Symbol:             spec.Symbol,
		Type:               spec.Type,
		ValidUntil:         spec.ValidUntil.UTC().Format(time.RFC3339Nano),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [32]byte{}, err
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	h.Write([]byte("pactum.contract.v" + itoa(int(version)) + "\x00"))
	h.Write(canonical)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ValidateCreateTime checks valid_until is in the future relative to creation time.
func ValidateCreateTime(spec Spec, now time.Time) error {
	if !spec.ValidUntil.After(now) {
		return FieldErrorf("valid_until", "must be later than creation time")
	}
	return nil
}
