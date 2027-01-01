package emtl

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestOrderOutcomeRustSuccessRules(t *testing.T) {
	// Rust success rule: Status == 0 || retcode == 0 (Errcode is ignored by
	// OrderOutcome::from_response; check_resp handles upstream Status:-1/-2).
	successes := []string{
		`{"Status":-1,"retcode":0,"Data":[{"Wtbh":"1"}]}`,
		`{"Status":0,"retcode":-1,"Data":[{"Wtbh":"1"}]}`,
		`{"Status":0,"Errcode":1,"Data":[{"Wtbh":"1"}]}`,
	}
	for _, body := range successes {
		out, err := parseOrderOutcome([]byte(body))
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", body, err)
		}
		if !out.Success {
			t.Fatalf("expected success outcome for %s", body)
		}
	}
	rejections := []string{
		`{"Status":-1,"error":"bad"}`,
		`{"retcode":-1,"error":"bad"}`,
		`{"Status":0,"retcode":-1}`,
		`{}`,
	}
	// Status 0 + retcode -1 succeeds by Rust rule; remove it from rejections.
	rejections = append(rejections[:2], rejections[3:]...)
	for _, body := range rejections {
		out, err := parseOrderOutcome([]byte(body))
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", body, err)
		}
		if out.Success {
			t.Fatalf("expected rejected outcome for %s", body)
		}
	}
}

func TestOrdersMissingDataIsError(t *testing.T) {
	a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0}`)
	}, "K1")
	_, err := a.Orders(context.Background(), broker.OrderQuery{})
	var be *broker.BrokerError
	if !errors.As(err, &be) || be.Kind != broker.ErrDecode {
		t.Fatalf("expected Decode error, got %v", err)
	}
}

func TestParseSideMissingIsInvalid(t *testing.T) {
	if side, ok := parseSide(OrderRow{}); ok || side != "" {
		t.Fatalf("missing side must be invalid: side=%q ok=%v", side, ok)
	}
}
