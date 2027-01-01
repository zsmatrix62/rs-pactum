package portfolio

import (
	"errors"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func TestLinkIndexLookupAndCursor(t *testing.T) {
	links := []store.BrokerOrderLink{
		{ContractID: "ctr_a", OrderID: "ord_a", BrokerOrderID: "20261231_1", BrokerOrderNo: "1", BrokerOrderDate: "20261231"},
		{ContractID: "ctr_b", OrderID: "ord_b", BrokerOrderID: "20261231_2", BrokerOrderNo: "2", BrokerOrderDate: "20261231"},
	}
	idx := newLinkIndex(links)
	if cid := idx.lookup(broker.OrderRef{ID: "20261231_1"}); cid == nil || *cid != "ctr_a" {
		t.Fatalf("id lookup = %v", cid)
	}
	if cid := idx.lookup(broker.OrderRef{ID: "unknown", ShortID: "2", Date: "20261231"}); cid == nil || *cid != "ctr_b" {
		t.Fatalf("no/date lookup = %v", cid)
	}
	if cid := idx.lookup(broker.OrderRef{ID: "external"}); cid != nil {
		t.Fatalf("external must be nil, got %v", *cid)
	}
	now := time.Date(2026, 12, 31, 10, 0, 0, 123, time.UTC)
	cur := encodeCursor(now, "id-1")
	gotTime, gotID, err := decodeCursor(cur)
	if err != nil || !gotTime.Equal(now) || gotID != "id-1" {
		t.Fatalf("decode = %v %q %v", gotTime, gotID, err)
	}
	for _, bad := range []string{"!!!", "e30", "notbase64"} {
		if _, _, err := decodeCursor(bad); !errors.Is(err, store.ErrInvalidCursor) {
			t.Fatalf("bad cursor %q err = %v", bad, err)
		}
	}
}
