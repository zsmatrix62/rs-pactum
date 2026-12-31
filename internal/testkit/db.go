package testkit

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/store"
)

// OpenTestStore opens the test MySQL database from PACTUM_TEST_MYSQL_DSN.
// Tests skip unless -short is set or the env var is present (local dev requires explicit opt-in).
func OpenTestStore(t *testing.T) *store.Store {
	t.Helper()
	if testing.Short() {
		t.Skip("integration: -short")
	}
	dsn := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if dsn == "" {
		if os.Getenv("PACTUM_TEST_REQUIRE_DB") == "1" {
			t.Fatal("PACTUM_TEST_MYSQL_DSN is required in this environment")
		}
		t.Skip("integration: PACTUM_TEST_MYSQL_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open test mysql: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := store.Migrate(ctx, dsn, false); err != nil {
		t.Fatalf("migrate test mysql: %v", err)
	}
	st, err = store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("reopen test mysql: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TruncateAll clears only the pctm_ tables (never touches other projects' tables).
func TruncateAll(t *testing.T, st *store.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rows, err := st.DB().QueryContext(ctx, `SHOW TABLES LIKE 'pctm\_%'`)
	if err != nil {
		t.Fatalf("list pctm tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan table: %v", err)
		}
		if name == "pctm_schema_migrations" {
			continue
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("list pctm tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatal("no pctm tables found; run migrations first")
	}
	for _, tbl := range tables {
		if !strings.HasPrefix(tbl, "pctm_") || strings.ContainsAny(tbl, "`; ") {
			t.Fatalf("unexpected table name %q", tbl)
		}
		if _, err := st.DB().ExecContext(ctx, "DELETE FROM `"+tbl+"`"); err != nil {
			t.Fatalf("truncate %s: %v", tbl, err)
		}
	}
}
