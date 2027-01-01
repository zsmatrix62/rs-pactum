package emtl

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestSnapshotAssetsPositionsFallbackAndClamp(t *testing.T) {
	body := `{"Status":0,"Count":1,"Data":[{"Kyzj":"20180.75","positions":[{"Zqdm":"001390","Zqsl":"1500","Sssl":"1000"},{"Zqdm":"002398","Zqsl":"8000","Sssl":"0","Kysl":"8000"},{"Zqdm":"600519","Zqsl":"100","Kysl":"","Sssl":"150"},{"Zqdm":"600000","Zqsl":"50","Kysl":"-5","Sssl":"10"}]}]}`
	a, _, log := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, body)
	}, "K1")
	snap, err := a.Snapshot(context.Background())
	requireNoError(t, err)
	if snap.CashCents != 2018075 || snap.ObservedAt.IsZero() {
		t.Fatalf("snap = %+v", snap)
	}
	if len(snap.Positions) != 4 {
		t.Fatalf("positions = %+v", snap.Positions)
	}
	if snap.Positions[0].Symbol != "001390.SZ" || snap.Positions[0].TotalQty != 1500 || snap.Positions[0].SellableQty != 1000 {
		t.Fatalf("pos0 = %+v", snap.Positions[0])
	}
	if snap.Positions[1].SellableQty != 8000 {
		t.Fatalf("pos1 = %+v", snap.Positions[1])
	}
	if snap.Positions[2].SellableQty != 100 || snap.Positions[2].Symbol != "600519.SH" {
		t.Fatalf("Kysl empty fallback Sssl clamp: %+v", snap.Positions[2])
	}
	if snap.Positions[3].SellableQty != 0 {
		t.Fatalf("negative sellable clamp: %+v", snap.Positions[3])
	}
	req := log.all()[0]
	if req.Path != "/Com/queryAssetAndPositionV1" || req.RawBody != "qqhs=100&dwc=" {
		t.Fatalf("asset request = %+v", req)
	}
}

func TestSnapshotZeroCashEmptyPositionsLegal(t *testing.T) {
	for _, body := range []string{
		`{"Status":0,"Data":[{"Kyzj":"0.00","positions":[]}]}`,
		`{"Status":0,"Data":[{"Kyzj":"0"}]}`,
		`{"Status":0,"Data":[{"Kyzj":".00","positions":null}]}`,
	} {
		a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, body)
		}, "K1")
		snap, err := a.Snapshot(context.Background())
		requireNoError(t, err)
		if snap.CashCents != 0 || len(snap.Positions) != 0 {
			t.Fatalf("snap = %+v", snap)
		}
	}
}

func TestSnapshotErrors(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		status   int
		wantKind broker.ErrorKind
	}{
		{"missing-kyzj", `{"Status":0,"Data":[{"positions":[]}]}`, 200, broker.ErrDecode},
		{"empty-kyzj", `{"Status":0,"Data":[{"Kyzj":"","positions":[]}]}`, 200, broker.ErrDecode},
		{"negative-cash", `{"Status":0,"Data":[{"Kyzj":"-1.00","positions":[]}]}`, 200, broker.ErrDecode},
		{"bad-cash", `{"Status":0,"Data":[{"Kyzj":"abc","positions":[]}]}`, 200, broker.ErrDecode},
		{"count-gt-len", `{"Status":0,"Count":2,"Data":[{"Kyzj":"1.00","positions":[]}]}`, 200, broker.ErrDecode},
		{"no-data", `{"Status":0,"Data":[]}`, 200, broker.ErrDecode},
		{"non-json", `not json`, 200, broker.ErrDecode},
		{"status-minus1", `{"Status":-1,"Message":"bad"}`, 200, broker.ErrBrokerAPI},
		{"status-minus2", `{"Status":-2}`, 200, broker.ErrSessionExpired},
		{"http500", "oops", 500, broker.ErrBrokerAPI},
		{"bad-position-symbol", `{"Status":0,"Data":[{"Kyzj":"1.00","positions":[{"Zqdm":"bad","Zqsl":"10","Kysl":"10"}]}]}`, 200, broker.ErrDecode},
		{"invalid-sellable", `{"Status":0,"Data":[{"Kyzj":"1.00","positions":[{"Zqdm":"600519","Zqsl":"10","Kysl":"abc"}]}]}`, 200, broker.ErrDecode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newSeededAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "K1")
			_, err := a.Snapshot(context.Background())
			be, ok := err.(*broker.BrokerError)
			if !ok || be.Kind != tc.wantKind || be.MaybeSent {
				t.Fatalf("err = %#v want %s", err, tc.wantKind)
			}
			if tc.wantKind == broker.ErrSessionExpired && a.client.ValidateKey() != "K1" {
				t.Fatalf("session expired without credentials preserves key, got %q", a.client.ValidateKey())
			}
		})
	}
}
