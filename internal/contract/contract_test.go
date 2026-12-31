package contract

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validContractJSON() string {
	return `{"client_contract_id":"ct-1","type":"buy","account_key":"acc_1","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":1650.50}}`
}

func TestParseCreateContractOK(t *testing.T) {
	spec, err := ParseCreateContract([]byte(validContractJSON()))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Type != ContractBuy || spec.TypeVersion != 1 || spec.Price.LimitPriceCents != 165050 || spec.Symbol != "600519.SH" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if !spec.ValidUntil.Equal(time.Date(2026, 12, 31, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("valid_until not normalized UTC: %v", spec.ValidUntil)
	}
	if spec.Params.InflightPolicy != "" {
		t.Fatalf("base params should be empty: %+v", spec.Params)
	}
}

func TestParseCreateContractStrictErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		path string
	}{
		{"unknown", strings.Replace(validContractJSON(), `"type"`, `"extra":1,"type"`, 1), "extra"},
		{"duplicate", strings.Replace(validContractJSON(), `"type":"buy"`, `"type":"buy","type":"buy"`, 1), "type"},
		{"case-sensitive", strings.Replace(validContractJSON(), `"type":"buy"`, `"Type":"buy"`, 1), "Type"},
		{"null", strings.Replace(validContractJSON(), `"price"`, `"cancel_after_seconds":null,"price"`, 1), "cancel_after_seconds"},
		{"trailing", validContractJSON() + ` {}`, "$"},
		{"bj", strings.Replace(validContractJSON(), "600519.SH", "430001.BJ", 1), "symbol"},
		{"bad price precision", strings.Replace(validContractJSON(), "1650.50", "1650.501", 1), "price.limit_price"},
		{"limit extra slippage", strings.Replace(validContractJSON(), `"mode":"limit"`, `"mode":"limit","slippage":{"type":"none"}`, 1), "price.slippage"},
		{"signal mismatch", `{"signal_id":"s1","kind":"buy","occurred_at":"2026-12-30T10:15:00+08:00","expires_at":"2026-12-30T10:14:00+08:00"}`, "expires_at"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.name == "signal mismatch" {
				_, err = ParseSignal([]byte(tc.body))
			} else {
				_, err = ParseCreateContract([]byte(tc.body))
			}
			ve, ok := err.(*ValidationError)
			if !ok || len(ve.Fields) == 0 {
				t.Fatalf("expected validation error, got %v", err)
			}
			if ve.Fields[0].Field != tc.path {
				t.Fatalf("expected path %q got %q (%v)", tc.path, ve.Fields[0].Field, ve.Fields)
			}
		})
	}
}

func TestRepeatParams(t *testing.T) {
	body := `{"client_contract_id":"ct-2","type":"repeat_buy","account_key":"acc_1","symbol":"600519.SH","quantity":{"unit":"amount","value":100000},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"opponent","slippage":{"type":"bps","value":10}},"params":{"max_count":3,"daily_max_count":2}}`
	spec, err := ParseCreateContract([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Params.MaxCount != 3 || spec.Params.DailyMaxCount == nil || *spec.Params.DailyMaxCount != 2 || spec.Params.InflightPolicy != InflightReject {
		t.Fatalf("unexpected params: %+v", spec.Params)
	}
	bad := strings.Replace(body, `"daily_max_count":2`, `"daily_max_count":4`, 1)
	if _, err := ParseCreateContract([]byte(bad)); err == nil {
		t.Fatal("expected daily_max_count > max_count error")
	}
	baseWithParams := `{"client_contract_id":"ct-3","type":"buy","account_key":"acc_1","symbol":"600519.SH","quantity":{"unit":"shares","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"limit","limit_price":10},"params":{"max_count":1}}`
	if _, err := ParseCreateContract([]byte(baseWithParams)); err == nil {
		t.Fatal("expected base params error")
	}
}

func TestFingerprintStableAndPriceShape(t *testing.T) {
	spec, err := ParseCreateContract([]byte(validContractJSON()))
	if err != nil {
		t.Fatal(err)
	}
	fp1, err := ComputeFingerprint(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := ComputeFingerprint(spec, 1)
	if err != nil || fp1 != fp2 {
		t.Fatal("fingerprint not deterministic")
	}
	spec2 := spec
	spec2.TypeVersion = 99
	fp3, _ := ComputeFingerprint(spec2, 1)
	if fp1 != fp3 {
		t.Fatal("fingerprint must not include type_version")
	}
	// Round-trip stored JSON spec.
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Price.LimitPriceCents != spec.Price.LimitPriceCents || !back.ValidUntil.Equal(spec.ValidUntil) {
		t.Fatalf("roundtrip failed: %+v", back)
	}
}

func TestHysteresisPauseReason(t *testing.T) {
	c := Contract{Status: ContractPaused, PausedByUser: true, HasUnknownOrder: false}
	if c.PauseReason() != "user" {
		t.Fatal("want user")
	}
	c.HasUnknownOrder = true
	if c.PauseReason() != "both" {
		t.Fatal("want both")
	}
	c.PausedByUser = false
	if c.PauseReason() != "unknown" {
		t.Fatal("want unknown")
	}
	c.Status = ContractActive
	if c.PauseReason() != "" {
		t.Fatal("want empty")
	}
}

func FuzzParseCreateContract(f *testing.F) {
	f.Add([]byte(validContractJSON()))
	f.Add([]byte(`{"client_contract_id":"ct","type":"repeat_buy","account_key":"a","symbol":"600519.SH","quantity":{"unit":"amount","value":100},"valid_until":"2026-12-31T15:00:00+08:00","price":{"mode":"opponent","slippage":{"type":"none"}},"params":{"max_count":1}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseCreateContract(data)
	})
}
