package emtl

import (
	"context"
	"net/http"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestTradesMissingDataIsError(t *testing.T) {
	for _, body := range []string{`{"Status":0}`, `{"Status":0,"Data":null}`} {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, body)
		}, "K1")
		if _, err := a.Trades(context.Background(), broker.TradeQuery{}); err == nil {
			t.Fatalf("missing Data must fail: %s", body)
		} else if be, ok := err.(*broker.BrokerError); !ok || be.Kind != broker.ErrDecode {
			t.Fatalf("err = %#v", err)
		}
	}
}
