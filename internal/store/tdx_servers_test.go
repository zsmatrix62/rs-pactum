package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/market/tdx"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestTDXServersPersistence(t *testing.T) {
	st := testkit.OpenTestStore(t)
	testkit.TruncateAll(t, st)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	seeds := []tdx.EndpointSeed{
		{Name: "主节点", Address: "10.0.0.1:7709", Priority: 0},
		{Name: "备用", Address: "10.0.0.2:7709", Priority: 1},
	}
	if err := st.EnsureTDXServers(ctx, seeds, now); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Existing rows are never overwritten by a later seed attempt.
	if err := st.EnsureTDXServers(ctx, []tdx.EndpointSeed{{Name: "other", Address: "10.0.0.3:7709", Priority: 0}}, now.Add(time.Minute)); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	rows, err := st.ListTDXServers(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%+v", rows)
	}
	if rows[0].Address != "10.0.0.1:7709" || rows[0].Name != "主节点" || rows[0].Priority != 0 || !rows[0].Enabled || rows[0].Status != string(tdx.EndpointUnknown) {
		t.Fatalf("row0=%+v", rows[0])
	}
	if rows[1].Address != "10.0.0.2:7709" || rows[1].Priority != 1 {
		t.Fatalf("row1=%+v", rows[1])
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE pctm_tdx_servers SET enabled=FALSE WHERE address=?`, "10.0.0.2:7709"); err != nil {
		t.Fatal(err)
	}
	successAt := now.Add(5 * time.Second)
	if err := st.RecordTDXServerSuccess(ctx, "10.0.0.1:7709", 25, successAt); err != nil {
		t.Fatalf("success: %v", err)
	}
	cooldown := now.Add(60 * time.Second)
	longErr := "dial failed\n" + strings.Repeat("错误", 200)
	if err := st.RecordTDXServerFailure(ctx, "10.0.0.2:7709", longErr, cooldown, successAt); err != nil {
		t.Fatalf("failure: %v", err)
	}
	rows, err = st.ListTDXServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ok := rows[0]
	if ok.Status != string(tdx.EndpointAvailable) || ok.ConsecutiveFailures != 0 || ok.CooldownUntil != nil || ok.LastSuccessAt == nil || !ok.LastSuccessAt.Equal(successAt) || ok.LatencyMS == nil || *ok.LatencyMS != 25 || ok.LastError != "" {
		t.Fatalf("success row=%+v", ok)
	}
	bad := rows[1]
	if bad.Enabled || bad.Status != string(tdx.EndpointUnavailable) || bad.ConsecutiveFailures != 1 || bad.CooldownUntil == nil || !bad.CooldownUntil.Equal(cooldown) || bad.LastFailureAt == nil {
		t.Fatalf("failure row=%+v", bad)
	}
	if strings.ContainsAny(bad.LastError, "\n\r") || len([]rune(bad.LastError)) > 240 || !strings.Contains(bad.LastError, "dial failed") {
		t.Fatalf("last_error=%q", bad.LastError)
	}
	if err := st.RecordTDXServerFailure(ctx, "10.0.0.2:7709", "again", cooldown.Add(time.Second), successAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ListTDXServers(ctx)
	if rows[1].ConsecutiveFailures != 2 {
		t.Fatalf("failure count=%d", rows[1].ConsecutiveFailures)
	}
}
