package emtl

import (
	"context"
	"net/http"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestCancelOrderStrNormalizesDates(t *testing.T) {
	cases := []struct {
		name    string
		ref     broker.OrderRef
		want    string
		wantErr bool
	}{
		{"iso-date-with-compact-id", broker.OrderRef{ID: "20261208_264445", Date: "2026-12-08"}, "20261208_264445", false},
		{"iso-date-only", broker.OrderRef{Date: "2026-12-08", ShortID: "264445"}, "20261208_264445", false},
		{"compact-date-only", broker.OrderRef{Date: "20261208", ShortID: "264445"}, "20261208_264445", false},
		{"iso-id-date", broker.OrderRef{ID: "2026-12-08_264445"}, "20261208_264445", false},
		{"date-id-mismatch", broker.OrderRef{ID: "20261208_264445", Date: "2026-12-09"}, "", true},
		{"invalid-date", broker.OrderRef{Date: "2026-02-30", ShortID: "1"}, "", true},
		{"invalid-id-date", broker.OrderRef{ID: "20261301_1"}, "", true},
		{"invalid-id", broker.OrderRef{ID: "bad"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cancelOrderStr(tc.ref)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("cancelOrderStr(%+v) = %q, want error", tc.ref, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("cancelOrderStr(%+v): %v", tc.ref, err)
			}
			if got != tc.want {
				t.Fatalf("cancelOrderStr(%+v) = %q, want %q", tc.ref, got, tc.want)
			}
		})
	}
}

func TestAdapterSessionExpiryDoesNotRelogin(t *testing.T) {
	cases := []struct {
		name string
		call func(context.Context, *Adapter) error
	}{
		{"snapshot", func(ctx context.Context, a *Adapter) error {
			_, err := a.Snapshot(ctx)
			return err
		}},
		{"orders", func(ctx context.Context, a *Adapter) error {
			_, err := a.Orders(ctx, broker.OrderQuery{})
			return err
		}},
		{"submit", func(ctx context.Context, a *Adapter) error {
			_, err := a.Submit(ctx, broker.OrderRequest{Symbol: "600519.SH", Side: broker.SideBuy, Qty: 100, PriceCents: 1000})
			return err
		}},
		{"cancel", func(ctx context.Context, a *Adapter) error {
			_, err := a.Cancel(ctx, broker.OrderRef{ID: "20261208_1"})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, log := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/Login/YZM" {
					t.Errorf("unexpected captcha request")
					return
				}
				if r.URL.Path == "/Login/Authentication" {
					t.Errorf("unexpected login request")
					return
				}
				writeJSON(w, `{"Status":-2}`)
			}, "K1")
			a.client.rememberCredentials("u", "p")
			err := tc.call(context.Background(), a)
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != broker.ErrSessionExpired || be.MaybeSent {
				t.Fatalf("err = %#v, want SessionExpired not maybe-sent", err)
			}
			if log.countPath("/Login/Authentication") != 0 || log.countPath("/Login/YZM") != 0 {
				t.Fatalf("adapter performed login: %+v", log.all())
			}
			if log.countPath("/Login/Authentication") != 0 {
				t.Fatal("login posted")
			}
		})
	}
}

func TestAdapterLoginFailureClearsPreviousSession(t *testing.T) {
	png := tinyPNG(t)
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Login/YZM":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/Login/Authentication":
			writeJSON(w, `{"Status":"-1","Message":"bad credentials"}`)
		default:
			http.NotFound(w, r)
		}
	})
	a := newAdapterForServer(t, srv.URL, "OLDKEY")
	a.client.rememberCredentials("old", "oldpass")
	_, err := a.Login(context.Background(), broker.LoginRequest{
		Credential:  broker.Credential{Username: "u", Password: "p"},
		MaxAttempts: 1,
	})
	if err == nil {
		t.Fatal("login unexpectedly succeeded")
	}
	if a.client.ValidateKey() != "" {
		t.Fatalf("validate key survived failed login: %q", a.client.ValidateKey())
	}
	if _, _, ok := a.client.credentials(); ok {
		t.Fatal("stored credentials survived failed login")
	}
	if a.SessionState().Status != broker.SessionOffline {
		t.Fatalf("session state = %+v", a.SessionState())
	}
}
