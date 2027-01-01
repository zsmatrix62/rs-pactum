package fake

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestStrictModeFailsOnExhaustedQueues(t *testing.T) {
	f := New(broker.KindFake, broker.Capabilities{})
	f.SetStrict(true)
	ctx := context.Background()
	if _, err := f.Snapshot(ctx); err == nil {
		t.Fatal("Snapshot succeeded without script")
	}
	if _, err := f.Orders(ctx, broker.OrderQuery{}); err == nil {
		t.Fatal("Orders succeeded without script")
	}
	if _, err := f.Trades(ctx, broker.TradeQuery{}); err == nil {
		t.Fatal("Trades succeeded without script")
	}
	if _, err := f.Submit(ctx, broker.OrderRequest{Symbol: "600519.SH"}); err == nil {
		t.Fatal("Submit succeeded without script")
	}
	if _, err := f.Cancel(ctx, broker.OrderRef{ID: "20261208_1"}); err == nil {
		t.Fatal("Cancel succeeded without script")
	}
	if _, err := f.Login(ctx, broker.LoginRequest{}); err == nil {
		t.Fatal("Login succeeded without script")
	}
	if _, err := f.Renew(ctx, broker.RenewRequest{}); err == nil {
		t.Fatal("Renew succeeded without script")
	}
	f.EnqueueSnapshot(SnapshotResp{Snap: broker.AccountSnapshot{CashCents: 42}})
	snap, err := f.Snapshot(ctx)
	if err != nil || snap.CashCents != 42 {
		t.Fatalf("scripted snapshot = %+v, %v", snap, err)
	}
}

func TestDefaultModeRemainsPermissive(t *testing.T) {
	f := New(broker.KindFake, broker.Capabilities{})
	ctx := context.Background()
	if _, err := f.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if res, err := f.Submit(ctx, broker.OrderRequest{Symbol: "600519.SH"}); err != nil || res.Outcome != broker.SubmitAccepted {
		t.Fatalf("Submit = %+v, %v", res, err)
	}
}

func TestCredentialLogValueRedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	cred := broker.Credential{Username: "user-secret", Password: "pass-secret", APIKey: "key-secret"}
	logger.Info("login", slog.Any("cred", cred), slog.String("ptr", cred.String()))
	out := buf.String()
	for _, secret := range []string{"user-secret", "pass-secret", "key-secret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log output leaked %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, `"cred":"***"`) {
		t.Fatalf("log output missing redacted credential: %s", out)
	}
}
