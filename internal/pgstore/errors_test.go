package pgstore

import (
	"errors"
	"fmt"
	"testing"
)

// fakePgError mimics pgx's PgError shape (SQLState method) without
// importing the driver.
type fakePgError struct{ code string }

func (e fakePgError) Error() string    { return "postgres error " + e.code }
func (e fakePgError) SQLState() string { return e.code }

func TestSQLStateExtraction(t *testing.T) {
	if code, ok := SQLState(fakePgError{"23505"}); !ok || code != "23505" {
		t.Fatalf("SQLState = %q, %v", code, ok)
	}
	// Wrapped errors must still be recognised: callers wrap with %w.
	wrapped := fmt.Errorf("insert transaction: %w", fakePgError{"23514"})
	if !IsCheckViolation(wrapped) {
		t.Fatal("wrapped check violation not recognised")
	}
	if IsUniqueViolation(wrapped) {
		t.Fatal("check violation misreported as unique violation")
	}
	if _, ok := SQLState(errors.New("boom")); ok {
		t.Fatal("plain error should have no SQLSTATE")
	}
	if _, ok := SQLState(nil); ok {
		t.Fatal("nil should have no SQLSTATE")
	}
}

func TestMapErrorSchemaMissing(t *testing.T) {
	err := MapError(fmt.Errorf("query: %w", fakePgError{"42P01"}))
	if !errors.Is(err, ErrSchemaMissing) {
		t.Fatalf("MapError(42P01) = %v, want ErrSchemaMissing", err)
	}
	other := fakePgError{"23505"}
	if got := MapError(other); got != error(other) {
		t.Fatalf("MapError should pass through unmapped errors, got %v", got)
	}
	if MapError(nil) != nil {
		t.Fatal("MapError(nil) should be nil")
	}
}
