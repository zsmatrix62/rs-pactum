package testkit

import (
	"testing"
)

func TestIsolateDBNames(t *testing.T) {
	const (
		runID = "ci123"
		unix  = int64(1700000000)
		pid   = 4321
	)
	tpl, child := testDBNames(runID, unix, pid)
	if tpl != "pactum_test_t1700000000_tpl_ci123" {
		t.Fatalf("unexpected template name %q", tpl)
	}
	if child != "pactum_test_t1700000000_ci123_w4321" {
		t.Fatalf("unexpected child name %q", child)
	}
	for _, name := range []string{tpl, child} {
		ts, ok := testDBTimestamp(name)
		if !ok || ts != unix {
			t.Fatalf("parse timestamp %s: got (%d, %v), want (%d, true)", name, ts, ok, unix)
		}
		if !isCurrentRunDatabase(name, runID) {
			t.Fatalf("expected %s to belong to current run %s", name, runID)
		}
		if isCurrentRunDatabase(name, "ci12") || isCurrentRunDatabase(name, "ci1230") {
			t.Fatalf("prefix run ID must not match %s", name)
		}
	}
}

func TestIsolateDBTimestampParsing(t *testing.T) {
	cases := []struct {
		name string
		ts   int64
		ok   bool
	}{
		{"pactum_test_t1700000001_tpl_nightly7", 1700000001, true},
		{"pactum_test_t1700000002_e2e9_w99", 1700000002, true},
		{"pactum_test_tpl_1700000003", 1700000003, true},
		{"pactum_test_1700000004_w12", 1700000004, true},
		// Legacy untimestamped CI names cannot be aged safely.
		{"pactum_test_ci123_w42", 0, false},
		{"pactum_test_tpl_ci123", 0, false},
		{"pactum_test_fixture", 0, false},
		{"pactum_test_other_123", 0, false},
		{"pactum_test2_t1700000000_w1", 0, false},
		{"pactum_prod_t1700000000_w1", 0, false},
	}
	for _, tc := range cases {
		ts, ok := testDBTimestamp(tc.name)
		if ok != tc.ok || (ok && ts != tc.ts) {
			t.Fatalf("testDBTimestamp(%q) = (%d, %v), want (%d, %v)", tc.name, ts, ok, tc.ts, tc.ok)
		}
	}
}

func TestShouldDropStaleTestDatabase(t *testing.T) {
	const cutoff = int64(1700000100)
	cases := []struct {
		name    string
		runID   string
		cutoff  int64
		dropped bool
	}{
		{"pactum_test_t1699999999_ci1_w1", "ci2", cutoff, true},
		{"pactum_test_t1699999999_tpl_ci1", "ci2", cutoff, true},
		{"pactum_test_tpl_1699999999", "ci2", cutoff, true},
		{"pactum_test_1699999999_w1", "ci2", cutoff, true},
		{"pactum_test_t1700000200_ci1_w1", "ci2", cutoff, false},
		// Same run ID is preserved even if its timestamp is past the TTL.
		{"pactum_test_t1699999999_ci1_w1", "ci1", cutoff, false},
		{"pactum_test_t1699999999_tpl_ci1", "ci1", cutoff, false},
		// Old untimestamped names and unrelated databases are never dropped.
		{"pactum_test_ci1_w1", "ci2", cutoff, false},
		{"pactum_test_tpl_ci1", "ci2", cutoff, false},
		{"pactum_test_fixture", "ci2", cutoff, false},
		{"pactum_test2_t1699999999_w1", "ci2", cutoff, false},
		{"pactum_other_t1699999999_w1", "ci2", cutoff, false},
	}
	for _, tc := range cases {
		if got := shouldDropTestDatabase(tc.name, tc.runID, tc.cutoff); got != tc.dropped {
			t.Fatalf("shouldDropTestDatabase(%q, %q, %d) = %v, want %v", tc.name, tc.runID, tc.cutoff, got, tc.dropped)
		}
	}
	if got := showTestDatabasesSQL; got != "SHOW DATABASES LIKE 'pactum\\_test\\_%'" {
		t.Fatalf("unexpected database listing query %q", got)
	}
}
