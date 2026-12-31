package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func TestMigrateAndValidateSchema(t *testing.T) {
	dsn := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PACTUM_TEST_MYSQL_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	plans, err := store.Migrate(ctx, dsn, false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(plans) == 0 {
		t.Fatal("no migration plans")
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	if _, err := st.AssertSession(ctx); err != nil {
		t.Fatalf("assert session: %v", err)
	}
	if err := st.ValidateSchema(ctx); err != nil {
		t.Fatalf("validate schema: %v", err)
	}
	if _, err := store.Migrate(ctx, dsn, true); err != nil {
		t.Fatalf("dry run: %v", err)
	}
}
