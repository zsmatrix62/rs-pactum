package engine

import (
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func controlStrPtr(s string) *string { return &s }

func TestFindRemoteOrderNormalizesShortIDDate(t *testing.T) {
	items := []broker.RemoteOrder{{
		Ref: broker.OrderRef{ID: "full-1", ShortID: "abc", Date: "20261231"},
	}}
	if ro := findRemoteOrder(items, "missing", store.OrderRow{
		BrokerOrderNo:   controlStrPtr("abc"),
		BrokerOrderDate: controlStrPtr("2026-12-31"),
	}); ro == nil || ro.Ref.ID != "full-1" {
		t.Fatalf("normalized date match failed: %+v", ro)
	}
	if ro := findRemoteOrder(items, "missing", store.OrderRow{
		BrokerOrderNo:   controlStrPtr("abc"),
		BrokerOrderDate: controlStrPtr("20261231"),
	}); ro == nil || ro.Ref.ID != "full-1" {
		t.Fatalf("raw date match failed: %+v", ro)
	}
	if ro := findRemoteOrder(items, "missing", store.OrderRow{
		BrokerOrderNo:   controlStrPtr("abc"),
		BrokerOrderDate: controlStrPtr("2026-12-30"),
	}); ro != nil {
		t.Fatalf("expected date mismatch to reject, got %+v", ro)
	}
}
