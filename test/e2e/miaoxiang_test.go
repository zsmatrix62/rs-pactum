//go:build integration

package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/broker/miaoxiang"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
)

// TestMiaoxiangReadOnlyLogin validates a real API key only when explicitly provided.
// It performs a read-only positions query (login validation) and never submits orders.
func TestMiaoxiangReadOnlyLogin(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("PACTUM_MIAOXIANG_API_KEY"))
	if apiKey == "" {
		if os.Getenv("PACTUM_TEST_REQUIRE_E2E") == "1" {
			t.Fatal("integration: PACTUM_MIAOXIANG_API_KEY is required")
		}
		t.Skip("integration: PACTUM_MIAOXIANG_API_KEY not set")
	}
	base := os.Getenv("PACTUM_MIAOXIANG_BASE_URL")
	adapter := miaoxiang.NewAdapter(miaoxiang.Config{BaseURL: base, Timeout: 15 * time.Second, Clock: clock.System()})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	state, err := adapter.Login(ctx, broker.LoginRequest{Credential: broker.Credential{APIKey: apiKey}, MaxAttempts: 1})
	if err != nil {
		t.Fatalf("miaoxiang login failed: %v", err)
	}
	if state.Status != broker.SessionOnline {
		t.Fatalf("unexpected state: %+v", state)
	}
	snap, err := adapter.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	if snap.ObservedAt.IsZero() {
		t.Fatalf("snapshot missing observed_at")
	}
	caps := adapter.Capabilities()
	if caps.HasSession || caps.OrderReportsComplete || caps.OddLotSellAllowed || !caps.CancelIsAsync {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if _, err := adapter.Orders(ctx, broker.OrderQuery{}); err != nil {
		t.Fatalf("orders query failed: %v", err)
	}
}
