package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

func TestMigrateAndValidateSchema(t *testing.T) {
	dsn := testkit.TestDSN(t)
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
