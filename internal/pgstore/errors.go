package pgstore

import (
	"errors"
	"fmt"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// Store-level errors. Domain errors (unbalanced, unknown account,
// currency mismatch, ...) are the ledger package's, so callers handle
// one vocabulary whichever store is underneath.
var (
	// ErrSchemaMissing means the tables are not there yet: migrations
	// have not been run against this database.
	ErrSchemaMissing = errors.New("postgres schema missing: run payledger-migrate first")
	// ErrMigrationDrift means an already-applied migration file no
	// longer matches the checksum recorded when it was applied.
	// Editing applied migrations rewrites history; add a new one.
	ErrMigrationDrift = errors.New("applied migration checksum does not match the embedded file")
	// ErrTransactionExists means a transaction ID is already taken by a
	// different idempotency key (only reachable via journal import,
	// where IDs are preserved from the journal).
	ErrTransactionExists = errors.New("transaction id already exists")
	// ErrEmptyIdempotencyKey mirrors the HTTP layer's requirement: a
	// posting without a key cannot be made exactly-once, so it is
	// refused rather than applied best-effort.
	ErrEmptyIdempotencyKey = ledger.ErrEmptyIdempotencyKey
	// ErrAmountOverflow means the entries' running sum overflowed
	// int64 minor units. Checked explicitly: a wrapped sum could
	// accidentally read as zero and pass the balance check.
	ErrAmountOverflow = errors.New("entry amounts overflow int64 minor units")
)

// Postgres SQLSTATE codes this package maps. Kept as constants so the
// mapping is auditable against the Postgres documentation.
const (
	sqlStateUniqueViolation     = "23505"
	sqlStateForeignKeyViolation = "23503"
	sqlStateCheckViolation      = "23514"
	sqlStateUndefinedTable      = "42P01"
)

// SQLState extracts the Postgres SQLSTATE from a driver error without
// importing any driver. pgx's PgError implements SQLState() string;
// other drivers expose equivalent shapes. We deliberately do not parse
// error message text: messages are localised and version-dependent,
// SQLSTATEs are the stable contract.
func SQLState(err error) (string, bool) {
	var st interface{ SQLState() string }
	if errors.As(err, &st) {
		if code := st.SQLState(); code != "" {
			return code, true
		}
	}
	var coded interface{ Code() string }
	if errors.As(err, &coded) {
		if code := coded.Code(); len(code) == 5 {
			return code, true
		}
	}
	return "", false
}

// IsUniqueViolation reports whether err is a Postgres UNIQUE violation
// (23505) — the idempotency-key and account-ID collisions land here.
func IsUniqueViolation(err error) bool {
	code, ok := SQLState(err)
	return ok && code == sqlStateUniqueViolation
}

// IsCheckViolation reports whether err is a CHECK/constraint-trigger
// violation (23514) — including the deferred balanced-entries trigger.
func IsCheckViolation(err error) bool {
	code, ok := SQLState(err)
	return ok && code == sqlStateCheckViolation
}

// MapError translates driver errors with a stable meaning into store
// errors, and wraps everything else unchanged so no diagnostic detail
// is lost.
func MapError(err error) error {
	if err == nil {
		return nil
	}
	if code, ok := SQLState(err); ok && code == sqlStateUndefinedTable {
		return fmt.Errorf("%w (sqlstate %s)", ErrSchemaMissing, code)
	}
	return err
}
