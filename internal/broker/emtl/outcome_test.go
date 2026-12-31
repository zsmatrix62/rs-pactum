package emtl

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestOrderOutcomeConflictingStatusRetcodeRejected(t *testing.T) {
	cases := []string{
		`{"Status":-1,"retcode":0,"Data":[{"Wtbh":"1"}]}`,
		`{"Status":0,"retcode":-1,"Data":[{"Wtbh":"1"}]}`,
		`{"Status":0,"Errcode":1,"Data":[{"Wtbh":"1"}]}`,
	}
	for _, body := range cases {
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
