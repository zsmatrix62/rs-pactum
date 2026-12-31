package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func TestValidOrderTransition(t *testing.T) {
	okCases := [][2]contract.OrderStatus{
		{contract.OrderPendingSubmit, contract.OrderSubmitted},
		{contract.OrderPendingSubmit, contract.OrderUnknown},
		{contract.OrderSubmitted, contract.OrderPartiallyFilled},
		{contract.OrderSubmitted, contract.OrderFilled},
		{contract.OrderPartiallyFilled, contract.OrderFilled},
		{contract.OrderUnknown, contract.OrderCanceled},
		{contract.OrderFilled, contract.OrderFilled},
	}
	for _, tc := range okCases {
		if !validOrderTransition(tc[0], tc[1]) {
			t.Fatalf("%s -> %s should be valid", tc[0], tc[1])
		}
	}
	badCases := [][2]contract.OrderStatus{
		{contract.OrderFilled, contract.OrderSubmitted},
		{contract.OrderCanceled, contract.OrderSubmitted},
		{contract.OrderRejected, contract.OrderFilled},
		{contract.OrderSubmitted, contract.OrderPendingSubmit},
	}
	for _, tc := range badCases {
		if validOrderTransition(tc[0], tc[1]) {
			t.Fatalf("%s -> %s should be invalid", tc[0], tc[1])
		}
	}
}

func TestAuditRedactionAndTruncationPreservesRequiredFields(t *testing.T) {
	raw := json.RawMessage(`{"reason_code":"QUOTE_STALE","symbol":"600519.SH","password":"pwval","access_token":"tokval94","client_secret":"csval94","nested":{"api_key":"k","cookie":"c"},"long":"` + strings.Repeat("a", 600) + `"}`)
	out, truncated := truncateAudit(raw, 1024)
	if truncated {
		t.Fatal("small redacted payload should not be truncated")
	}
	text := string(out)
	for _, sensitive := range []string{"pwval", "tokval94", "csval94", `"k"`, `"c"`} {
		if strings.Contains(text, sensitive) {
			t.Fatalf("audit leaked %q: %s", sensitive, text)
		}
	}
	if !strings.Contains(text, `"[REDACTED]"`) || !strings.Contains(text, "QUOTE_STALE") || !strings.Contains(text, "600519.SH") {
		t.Fatalf("redacted audit = %s", text)
	}
	// Force truncation; required fields and valid JSON must remain.
	big := json.RawMessage(`{"reason_code":"BIG","symbol":"600519.SH","token":"x","padding":"` + strings.Repeat("b", 4000) + `"}`)
	out2, truncated2 := truncateAudit(big, 512)
	if !truncated2 || len(out2) == 0 || len(out2) > 512 {
		t.Fatalf("truncated len=%d truncated=%v", len(out2), truncated2)
	}
	var dec map[string]json.RawMessage
	if err := json.Unmarshal(out2, &dec); err != nil {
		t.Fatalf("invalid truncated JSON: %v", err)
	}
	if _, ok := dec["reason_code"]; !ok {
		t.Fatalf("required reason_code lost: %s", out2)
	}
	if strings.Contains(string(out2), "token") || strings.Contains(string(out2), "x") {
		t.Fatalf("truncated audit leaked token: %s", out2)
	}
}
